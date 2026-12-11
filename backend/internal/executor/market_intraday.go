package executor

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// marketIntradayWindow uses the actual collection time. The lunch freeze is
// the last completed morning interval, even when obtained during the break.
func marketIntradayWindow(now time.Time, date string) (time.Time, bool, error) {
	day, err := time.ParseInLocation(time.DateOnly, date, marketTZ)
	if err != nil || now.Before(day.Add(9*time.Hour+30*time.Minute)) || !now.Before(day.Add(15*time.Hour)) {
		return time.Time{}, false, fmt.Errorf("不在目标日盘中窗口，无法冻结实时行情")
	}
	lunch := day.Add(11*time.Hour + 30*time.Minute)
	if !now.Before(lunch) && now.Before(day.Add(13*time.Hour)) {
		return lunch, true, nil
	}
	return now, false, nil
}

func acquireMarketIntraday(ctx context.Context, store *storage.Store, run *marketRun, facts *marketFacts, previousDay string) error {
	now := time.Now()
	cutoff, lunch, err := marketIntradayWindow(now, run.date)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	client, clientErr := datasource.NewHithinkClientFromStore(ctx, store)
	var quotes map[string]datasource.BarRecord
	var quoteErr error
	var rotation []marketRotation
	var rotationGaps []string
	var structure []marketStructureFact
	var structureGaps []string
	batches := make([][]datasource.BarRecord, len(marketFive))
	var calls sync.WaitGroup
	if !lunch {
		calls.Go(func() {
			if clientErr != nil {
				quoteErr = clientErr
				return
			}
			quotes, quoteErr = client.FetchIntradayIndexSnapshot(ctx, marketFive, run.date, now)
		})
	}
	calls.Go(func() {
		if clientErr != nil {
			rotationGaps = []string{"盘中板块横截面采集失败：" + clientErr.Error()}
			return
		}
		rotation, rotationGaps = acquireIntradayRotation(ctx, store, client, run.date, previousDay, cutoff, now)
	})
	calls.Go(func() {
		if clientErr != nil {
			structureGaps = []string{"盘中涨跌停数据采集失败：" + clientErr.Error()}
			return
		}
		structure, structureGaps = acquireIntradayStructure(ctx, client, run.date)
	})
	for i, code := range marketFive {
		calls.Go(func() { batches[i], _ = datasource.FetchSina30mBars(ctx, nil, code, 10) })
	}
	calls.Wait()
	latestCutoff, reachedLunch, err := marketIntradayWindow(time.Now(), run.date)
	if err != nil {
		return err
	}
	if reachedLunch != lunch {
		return fmt.Errorf("取数期间交易时段已切换，请重新发起盘中分析")
	}
	if !lunch {
		cutoff = latestCutoff
	}
	run.cutoff, run.evidenceCutoff = cutoff, cutoff
	if quoteErr != nil {
		return fmt.Errorf("指数实时快照读取失败：%w", quoteErr)
	}
	for i, code := range marketFive {
		byTime := map[time.Time]marketBar{}
		for _, b := range facts.Intraday {
			if b.Code == code && b.Freq == "30m" && !b.At.After(cutoff) {
				byTime[b.At.UTC()] = b
			}
		}
		for _, row := range batches[i] {
			at, err := time.Parse(time.RFC3339Nano, row.BarTime)
			if err != nil || row.BarDate != run.date || at.After(cutoff) || dailySlot(at) == 0 || row.Low <= 0 || row.Low > min(row.Open, row.Close) || row.High < max(row.Open, row.Close) {
				continue
			}
			b := liveMarketBar(code, row, at)
			if old, ok := byTime[at.UTC()]; !ok || old.Turnover == nil {
				byTime[at.UTC()] = b
			}
		}
		facts.Intraday = slices.DeleteFunc(facts.Intraday, func(b marketBar) bool { return b.Code == code })
		for _, b := range byTime {
			facts.Intraday = append(facts.Intraday, b)
		}
		var b marketBar
		if lunch {
			b = byTime[cutoff.UTC()]
		} else if quote, ok := quotes[code]; ok {
			at, _ := time.Parse(time.RFC3339Nano, quote.BarTime)
			if !at.After(cutoff) && !at.Before(cutoff.Add(-4*time.Minute)) {
				b = liveMarketBar(code, quote, at)
			}
		}
		if b.Ref == "" {
			continue
		}
		if b.PrevClose == nil {
			for _, h := range facts.History {
				if h.Code == code && h.Date == previousDay {
					v := h.Close
					b.PrevClose = &v
					break
				}
			}
		}
		if b.PrevClose != nil {
			change := 100 * (b.Close / *b.PrevClose - 1)
			b.Return = &change
		}
		facts.Indices = append(facts.Indices, b)
	}
	slices.SortFunc(facts.Intraday, func(a, b marketBar) int { return b.At.Compare(a.At) })
	if !lunch && cutoff.In(marketTZ).Hour() >= 10 {
		for _, code := range marketCore {
			if !slices.ContainsFunc(facts.Intraday, func(b marketBar) bool { return b.Code == code }) {
				facts.Gaps = append(facts.Gaps, "缺截至当前的已完成 30 分钟线："+code)
			}
		}
	}
	if len(rotation) > 0 {
		facts.Rotation = rotation
	}
	facts.Gaps = append(facts.Gaps, rotationGaps...)
	if len(structure) > 0 {
		facts.Structure = structure
	}
	facts.Gaps = append(facts.Gaps, structureGaps...)
	return nil
}

func acquireIntradayRotation(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, date, previousDay string, cutoff, now time.Time) ([]marketRotation, []string) {
	stamp := cutoff.Format(time.RFC3339Nano)
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT b.instrument_id,i.code,COALESCE(i.name,i.code),b.board_type FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active=1 AND b.board_type IN ('industry','concept') AND julianday(b.created_at)<=julianday(?) ORDER BY i.code`, stamp)
	if err != nil {
		return nil, []string{"读取活跃板块目录失败：" + err.Error()}
	}
	groups := []marketRotation{{Ref: "rotation:industry:" + date, Kind: "industry"}, {Ref: "rotation:concept:" + date, Kind: "concept"}}
	byCode := map[string]marketBoardFact{}
	idByCode := map[string]int64{}
	codes := []string{}
	ids := []int64{}
	for rows.Next() {
		var id int64
		var b marketBoardFact
		if err = rows.Scan(&id, &b.Code, &b.Name, &b.Kind); err != nil {
			rows.Close()
			return nil, []string{"扫描活跃板块目录失败：" + err.Error()}
		}
		code := strings.ToUpper(strings.TrimSpace(b.Code))
		b.Code = code
		byCode[code] = b
		idByCode[code] = id
		codes = append(codes, code)
		ids = append(ids, id)
		for i := range groups {
			if groups[i].Kind == b.Kind {
				groups[i].Expected++
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, []string{"读取活跃板块目录异常：" + err.Error()}
	}
	if len(codes) == 0 {
		return groups, []string{"缺活跃板块目录，无法采集盘中板块横截面"}
	}

	// 兜底读取上一交易日收盘价，防止部分板块快照缺少 prev_close。
	prevCloseByID := map[int64]float64{}
	if previousDay != "" && store.OLAP != nil && store.OLAP.DB != nil {
		if pRows, pErr := store.OLAP.DB.QueryContext(ctx, `SELECT instrument_id, close FROM market_bar WHERE instrument_id IN (SELECT unnest(?::BIGINT[])) AND freq='day' AND bar_date=?::DATE AND close>0 AND isfinite(close) AND COALESCE(adjustment,'none') IN ('none','raw','') QUALIFY row_number() OVER(PARTITION BY instrument_id ORDER BY fetched_at DESC,bar_time DESC,channel)=1`, ids, previousDay); pErr == nil {
			for pRows.Next() {
				var id int64
				var c float64
				if pRows.Scan(&id, &c) == nil && c > 0 {
					prevCloseByID[id] = c
				}
			}
			pRows.Close()
		}
	}

	const batchSize = 150
	quotes := map[string][]marketBoardFact{}
	var batchErrs int
	for start := 0; start < len(codes); start += batchSize {
		end := min(start+batchSize, len(codes))
		snap, sErr := client.FetchIntradayIndexSnapshot(ctx, codes[start:end], date, now)
		if sErr != nil {
			batchErrs++
			continue
		}
		for code, rec := range snap {
			b, ok := byCode[code]
			if !ok || rec.Close <= 0 || math.IsNaN(rec.Close) || math.IsInf(rec.Close, 0) {
				continue
			}
			var prev float64
			if rec.PrevClose != nil && *rec.PrevClose > 0 && !math.IsNaN(*rec.PrevClose) && !math.IsInf(*rec.PrevClose, 0) {
				prev = *rec.PrevClose
			} else if p, ok := prevCloseByID[idByCode[code]]; ok && p > 0 {
				prev = p
			}
			if prev <= 0 {
				continue
			}
			b.Close = rec.Close
			b.Change = 100 * (rec.Close/prev - 1)
			b.Turnover = rec.Turnover
			b.Ref = "board:" + b.Code + ":" + date
			quotes[b.Kind] = append(quotes[b.Kind], b)
		}
	}

	gaps := []string{}
	for i := range groups {
		g := &groups[i]
		q := quotes[g.Kind]
		g.Comparable = len(q)
		slices.SortFunc(q, func(a, b marketBoardFact) int {
			if a.Change > b.Change {
				return -1
			}
			if a.Change < b.Change {
				return 1
			}
			return strings.Compare(a.Code, b.Code)
		})
		for _, b := range q {
			if b.Change > 0 {
				g.Rising++
			}
		}
		if len(q) > 0 {
			g.Leaders = q[:min(4, len(q))]
			g.Laggards = q[max(min(4, len(q)), len(q)-4):]
		} else {
			gaps = append(gaps, "缺盘中实时板块横截面："+g.Kind)
		}
	}
	if batchErrs > 0 && len(gaps) == 0 {
		gaps = append(gaps, fmt.Sprintf("盘中板块横截面有 %d 个批次采集失败，覆盖可能不完整", batchErrs))
	}
	return groups, gaps
}

func acquireIntradayStructure(ctx context.Context, client *datasource.HithinkClient, date string) ([]marketStructureFact, []string) {
	datasets := []struct {
		name string
		kind string
	}{
		{"limit_up", "up"},
		{"limit_down", "down"},
		{"limit_break", "break"},
	}
	out := make([]marketStructureFact, len(datasets))
	errs := make([]error, len(datasets))
	var wg sync.WaitGroup
	for i, ds := range datasets {
		wg.Go(func() {
			item := marketStructureFact{
				Ref:     "structure:" + ds.name + ":" + date,
				Dataset: ds.name,
				Date:    date,
				Status:  "missing",
			}
			rows, err := client.FetchLimitPool(ctx, ds.kind, date)
			if err != nil {
				errs[i] = err
				out[i] = item
				return
			}
			item.Status = "success"
			item.Count = int64(len(rows))
			if ds.name == "limit_up" && len(rows) > 0 {
				var maxStreak int64
				for _, row := range rows {
					if n, ok := structureInteger(row["continue_day_cnt"]).(int64); ok && n > maxStreak {
						maxStreak = n
					}
				}
				if maxStreak > 0 {
					item.MaxStreak = &maxStreak
				}
			}
			out[i] = item
		})
	}
	wg.Wait()
	gaps := []string{}
	for i, ds := range datasets {
		if errs[i] != nil {
			gaps = append(gaps, "盘中市场结构采集不足："+ds.name)
		}
	}
	return out, gaps
}

func liveMarketBar(code string, row datasource.BarRecord, at time.Time) marketBar {
	at = at.UTC()
	b := marketBar{Code: code, Name: code, Date: row.BarDate, Freq: row.Freq, At: at, Open: &row.Open, High: &row.High, Low: &row.Low, Close: row.Close, PrevClose: row.PrevClose, Turnover: row.Turnover}
	b.Ref = "market_bar:" + code + ":" + b.Date + ":" + b.Freq + ":" + at.Format(time.RFC3339Nano)
	if b.Freq == "30m" {
		b.Interval = marketBarInterval(at)
	}
	return b
}

func marketBarInterval(at time.Time) string {
	end := at.In(marketTZ)
	return end.Add(-30*time.Minute).Format("15:04") + "–" + end.Format("15:04")
}

func addMarketIntradayContext(ctx context.Context, db *sql.DB, facts *marketFacts, previousDay string, cutoff time.Time) error {
	if len(facts.Intraday) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `WITH bars AS (
 SELECT i.code,b.bar_time,b.close,b.turnover,CAST(b.bar_date AS VARCHAR) AS day
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND b.freq='30m' AND b.bar_date BETWEEN ?::DATE-INTERVAL 25 DAY AND ?::DATE
   AND b.bar_time<=? AND b.fetched_at<=? AND isfinite(b.close) AND b.close>0 AND COALESCE(b.adjustment,'none') IN ('none','raw','')
 QUALIFY row_number() OVER (PARTITION BY i.code,b.bar_date,b.bar_time ORDER BY b.fetched_at DESC,b.channel)=1)
 SELECT code,bar_time,close,turnover,day FROM bars
 QUALIFY row_number() OVER (PARTITION BY code ORDER BY bar_time DESC)<=70 ORDER BY code,bar_time`, append(slices.Clone(marketFive), "000016.SH", "000905.SH", "399001.SZ"), facts.TradeDate, facts.TradeDate, cutoff, cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	closes := map[string][]float64{}
	lastDay := map[string]string{}
	previous := map[string]float64{}
	for rows.Next() {
		var code, day string
		var at time.Time
		var close float64
		var amount *float64
		if err := rows.Scan(&code, &at, &close, &amount, &day); err != nil {
			return err
		}
		if dailySlot(at) == 0 {
			continue
		}
		closes[code] = append(closes[code], close)
		lastDay[code] = day
		if day == previousDay && amount != nil && *amount >= 0 && !math.IsInf(*amount, 0) {
			previous[code+at.In(marketTZ).Format("15:04")] = *amount
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	facts.IntradayIndicators = map[string]indicators.IndicatorPoint{}
	for code, series := range closes {
		if lastDay[code] != facts.TradeDate {
			continue
		}
		result, err := indicators.CalculateIndicators(series)
		if err != nil {
			return err
		}
		facts.IntradayIndicators[code] = result[len(result)-1]
	}
	for i := range facts.Intraday {
		bar := &facts.Intraday[i]
		if bar.Freq != "30m" || dailySlot(bar.At) == 0 {
			continue
		}
		bar.Interval = marketBarInterval(bar.At)
		if amount, ok := previous[bar.Code+bar.At.In(marketTZ).Format("15:04")]; ok {
			bar.PriorTurnover = &amount
		}
	}
	return nil
}
