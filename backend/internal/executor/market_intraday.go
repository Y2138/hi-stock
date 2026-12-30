package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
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
	var quotes *intradayQuotes
	var quoteErr error
	var structure []marketStructureFact
	var structureGaps []string
	batches := make([][]datasource.BarRecord, len(marketFive))
	var calls sync.WaitGroup
	calls.Go(func() {
		quotes, quoteErr = loadIntradayQuotes(ctx, store, run.date, run.forceRefresh)
	})
	calls.Go(func() {
		if clientErr != nil {
			structureGaps = []string{"盘中涨跌停数据采集失败：" + clientErr.Error()}
			return
		}
		structure, structureGaps = acquireIntradayStructure(ctx, client, run.date)
	})
	for i, code := range marketFive {
		calls.Go(func() { batches[i], _ = datasource.FetchSina30mBars(ctx, nil, code, 2*len(dailySlots)) })
	}
	calls.Wait()
	captured := time.Now()
	_, reachedLunch, err := marketIntradayWindow(captured, run.date)
	if err != nil {
		return err
	}
	if reachedLunch != lunch {
		return fmt.Errorf("取数期间交易时段已切换，请重新发起盘中分析")
	}
	if quoteErr != nil {
		if !lunch {
			return fmt.Errorf("指数实时快照读取失败：%w", quoteErr)
		}
		quotes = &intradayQuotes{Gaps: []string{"午休快照不可用，采用已完成的指数分时行情"}}
	}
	if !lunch {
		cutoff = quotes.AsOf
		if !quoteFresh(quotes.oldest, captured, run.date) {
			return fmt.Errorf("实时行情缺失或已过期，请重新发起盘中分析")
		}
	}
	run.cutoff, run.evidenceCutoff = cutoff, captured
	facts.AsOf = cutoff
	facts.Gaps = append(facts.Gaps, quotes.Gaps...)
	rotation, rotationGaps := intradayRotation(ctx, store, quotes, run.date, previousDay)
	facts.Breadth = quotes.breadth
	if facts.Breadth == nil {
		facts.Gaps = append(facts.Gaps, "全市场涨跌家数缺失，赚钱效应判断受限")
	}
	// A request sent before a slot ended may contain an unfinished candle even
	// when the other parallel requests returned after the boundary.
	for i, code := range marketFive {
		for _, row := range batches[i] {
			at, err := time.Parse(time.RFC3339Nano, row.BarTime)
			if err != nil || at.After(now) || row.Freq != "30m" || dailySlot(at) == 0 || !dailyOHLC(row) || at.In(marketTZ).Format(time.DateOnly) != row.BarDate {
				continue
			}
			if row.BarDate == previousDay || row.BarDate == run.date {
				facts.Intraday = append(facts.Intraday, liveMarketBar(code, row, at))
			}
		}
	}
	if err := addMarketIntradayContext(ctx, store.OLAP.DB, facts, previousDay, cutoff); err != nil {
		return err
	}
	for _, code := range marketFive {
		var b marketBar
		if lunch {
			b = morningIndex(facts.Intraday, code, cutoff)
			if b.Ref != "" && (b.Open == nil || b.High == nil || b.Low == nil || b.Turnover == nil) {
				facts.Gaps = append(facts.Gaps, code+" 上午分时不全，仅保留可核的午间字段，不以末段代替上午累计")
			}
		} else if quote, ok := quotes.Indices[code]; ok {
			at, _ := time.Parse(time.RFC3339Nano, quote.BarTime)
			b = liveMarketBar(code, quote, at)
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
	if len(rotation) > 0 {
		facts.Rotation = rotation
		for _, group := range rotation {
			facts.BoardQuotes = append(facts.BoardQuotes, group.ranking...)
		}
	}
	facts.Gaps = append(facts.Gaps, rotationGaps...)
	if len(structure) > 0 {
		facts.Structure = structure
	}
	facts.Gaps = append(facts.Gaps, structureGaps...)
	return nil
}

type turnoverComparison struct {
	PreviousDay string  `json:"previous_day"`
	Today       float64 `json:"today_yuan"`
	Previous    float64 `json:"previous_yuan"`
	Change      float64 `json:"change_pct"`
}

// 只在最后一根已完成分时上附累计值；缺段时保留逐段数据，不拼成全时段。
func compareCompletedTurnover(bars map[time.Time]marketBar, prior map[uint8]*float64, previousDay string, cutoff time.Time) bool {
	end := cutoff.In(marketTZ).Format("15:04")
	var latest time.Time
	totals := turnoverComparison{PreviousDay: previousDay}
	complete := true
	for i, slot := range dailySlots {
		if slot > end {
			break
		}
		at, _ := time.ParseInLocation("2006-01-02 15:04", cutoff.In(marketTZ).Format(time.DateOnly)+" "+slot, marketTZ)
		latest = at.UTC()
		bar, ok := bars[latest]
		if !ok {
			complete = false
			continue
		}
		bar.TurnoverComparison = nil
		bar.PriorTurnover = prior[1<<i]
		if !validIntervalAmount(bar.PriorTurnover) {
			bar.PriorTurnover = nil
		}
		bars[latest] = bar
		if !validIntervalAmount(bar.Turnover) || bar.PriorTurnover == nil {
			complete = false
			continue
		}
		totals.Today += *bar.Turnover
		totals.Previous += *bar.PriorTurnover
	}
	if complete && !latest.IsZero() {
		totals.Change = 100 * (totals.Today/totals.Previous - 1)
		bar := bars[latest]
		bar.TurnoverComparison = &totals
		bars[latest] = bar
	}
	return complete
}

func validIntervalAmount(v *float64) bool {
	return v != nil && *v > 0 && !math.IsInf(*v, 0)
}

func intradayBreadth(raw json.RawMessage, cutoff time.Time) map[string]any {
	var p struct {
		Timestamp int64
		Total     int
		Item      []struct {
			Code   string   `json:"thscode"`
			Change *float64 `json:"price_change"`
			Last   *float64 `json:"last_price"`
		}
	}
	if json.Unmarshal(raw, &p) != nil || p.Total == 0 || p.Total != len(p.Item) {
		return nil
	}
	at := time.UnixMilli(p.Timestamp).In(marketTZ)
	day := cutoff.In(marketTZ).Format(time.DateOnly)
	if !quoteFresh(at, cutoff, day) {
		return nil
	}
	seen := make(map[string]bool, p.Total)
	up, down, valid := 0, 0, 0
	for _, row := range p.Item {
		code := strings.ToUpper(strings.TrimSpace(row.Code))
		if code == "" || seen[code] {
			return nil
		}
		seen[code] = true
		if row.Change == nil {
			if row.Last != nil && *row.Last > 0 {
				return nil
			}
			continue // 停牌或尚无报价
		}
		valid++
		if *row.Change > 0 {
			up++
		} else if *row.Change < 0 {
			down++
		}
	}
	if valid == 0 {
		return nil
	}
	return map[string]any{"ref": "breadth:" + day, "bar_time": at.Format(time.RFC3339Nano), "rising": up, "falling": down}
}

func intradayRotation(ctx context.Context, store *storage.Store, pack *intradayQuotes, date, previousDay string) ([]marketRotation, []string) {
	groups := []marketRotation{{Ref: "rotation:industry:" + date, Kind: "industry"}, {Ref: "rotation:concept:" + date, Kind: "concept"}}
	ids := []int64{}
	for _, board := range pack.catalog {
		ids = append(ids, board.id)
		for i := range groups {
			if groups[i].Kind == board.fact.Kind {
				groups[i].Expected++
			}
		}
	}

	// 兜底读取上一交易日收盘价，防止部分板块快照缺少 prev_close。
	prevCloseByID := map[int64]float64{}
	if previousDay != "" && store.OLAP != nil && store.OLAP.DB != nil {
		if pRows, pErr := store.OLAP.DB.QueryContext(ctx, `SELECT instrument_id, close FROM market_bar WHERE instrument_id IN (SELECT unnest(?::BIGINT[])) AND freq='day' AND bar_date=?::DATE AND fetched_at<=? AND bar_time<=? AND close>0 AND isfinite(close) AND COALESCE(adjustment,'none') IN ('none','raw','') QUALIFY row_number() OVER(PARTITION BY instrument_id ORDER BY fetched_at DESC,bar_time DESC,channel)=1`, ids, previousDay, pack.CapturedAt, pack.AsOf); pErr == nil {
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

	quotes := map[string][]marketBoardFact{}
	for _, board := range pack.catalog {
		b := board.fact
		rec, ok := pack.Boards[b.Code]
		if !ok || rec.Close <= 0 || math.IsNaN(rec.Close) || math.IsInf(rec.Close, 0) {
			continue
		}
		var prev float64
		if rec.PrevClose != nil && *rec.PrevClose > 0 && !math.IsNaN(*rec.PrevClose) && !math.IsInf(*rec.PrevClose, 0) {
			prev = *rec.PrevClose
		} else if p, ok := prevCloseByID[board.id]; ok && p > 0 {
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

	gaps := []string{}
	for i := range groups {
		g := &groups[i]
		q := quotes[g.Kind]
		g.Comparable = len(q)
		g.Lunch = pack.compareLunch(q)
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
			g.splitRanking(q)
		} else if g.Kind == "concept" {
			gaps = append(gaps, "概念板块实时涨跌数据缺失，暂无法判断题材强弱")
		} else {
			gaps = append(gaps, "行业板块实时涨跌数据缺失，暂无法判断行业强弱")
		}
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

// The last 30-minute bar establishes the price, not the morning OHLC or turnover.
func morningIndex(rows []marketBar, code string, cutoff time.Time) marketBar {
	end := cutoff.In(marketTZ)
	if end.Format("15:04:05.000000000") != "11:30:00.000000000" {
		return marketBar{}
	}
	day := end.Format(time.DateOnly)
	var bars [4]marketBar
	for _, b := range rows {
		if b.Code != code || b.Freq != "30m" || b.Date != day {
			continue
		}
		delta := end.Sub(b.At)
		if delta < 0 || delta > 90*time.Minute || delta%(30*time.Minute) != 0 {
			continue
		}
		i := 3 - int(delta/(30*time.Minute))
		if bars[i].Ref != "" {
			return marketBar{}
		}
		bars[i] = b
	}
	last := bars[3]
	if last.Ref == "" {
		return marketBar{}
	}
	out := marketBar{Code: code, Name: last.Name, Date: day, Freq: "morning", At: end.UTC(), Close: last.Close, Interval: "09:30–11:30", Ref: "market_bar:" + code + ":" + day + ":morning"}
	var amount, high float64
	low := math.Inf(1)
	prices, amounts := true, true
	for _, b := range bars {
		if b.Ref == "" || b.Open == nil || b.High == nil || b.Low == nil || !(*b.Low > 0 && *b.Low <= min(*b.Open, b.Close) && *b.High >= max(*b.Open, b.Close)) || math.IsInf(*b.High, 0) {
			prices = false
		} else {
			high = max(high, *b.High)
			low = min(low, *b.Low)
		}
		if !validIntervalAmount(b.Turnover) {
			amounts = false
		} else {
			amount += *b.Turnover
		}
	}
	if prices {
		out.Open = bars[0].Open
		out.High = &high
		out.Low = &low
	}
	if amounts {
		out.Turnover = &amount
		out.TurnoverComparison = last.TurnoverComparison
	}
	return out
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

func intradayIntervalNote(at time.Time) string {
	local := at.In(marketTZ)
	minutes := local.Hour()*60 + local.Minute()
	note := "11:30–13:00 为午休，不计入交易区间；30分钟线使用 interval_shanghai，13:30 对应 13:00–13:30。未结束的区间不是缺数，报价不是已完成分时。现价低于均线时不得表述为已站上。"
	if minutes >= 780 && minutes < 810 {
		note += "当前午后首段尚未结束，已完成量能只比较上午四段；13:00 后仅描述报价变化，不能据此还原段内走势。"
	}
	return note
}

func marketBarInterval(at time.Time) string {
	end := at.In(marketTZ)
	return end.Add(-30*time.Minute).Format("15:04") + "–" + end.Format("15:04")
}

func addMarketIntradayContext(ctx context.Context, db *sql.DB, facts *marketFacts, previousDay string, cutoff time.Time) error {
	facts.IntradayIndicators = map[string]indicators.IndicatorPoint{}
	if len(facts.Intraday) == 0 {
		return nil
	}
	day, err := time.ParseInLocation(time.DateOnly, facts.TradeDate, marketTZ)
	if err != nil {
		return err
	}
	end := day.Add(15 * time.Hour)
	if cutoff.Before(end) {
		end = cutoff
	}
	codes := append(slices.Clone(marketFive), "000016.SH", "000905.SH", "399001.SZ")
	rows, err := db.QueryContext(ctx, `WITH bars AS (
 SELECT i.code,b.bar_time,b.close,b.turnover,CAST(b.bar_date AS VARCHAR) AS day
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND b.freq='30m' AND b.bar_date>=?::DATE-INTERVAL 25 DAY AND b.bar_date<?::DATE
   AND b.bar_time<=b.fetched_at AND b.fetched_at<=? AND isfinite(b.close) AND b.close>0 AND COALESCE(b.adjustment,'none') IN ('none','raw','')
 QUALIFY row_number() OVER (PARTITION BY i.code,b.bar_date,b.bar_time ORDER BY b.fetched_at DESC,b.channel)=1)
 SELECT code,bar_time,close,turnover,day FROM bars
 QUALIFY row_number() OVER (PARTITION BY code ORDER BY bar_time DESC)<=70 ORDER BY code,bar_time`, codes, facts.TradeDate, facts.TradeDate, cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	closes := map[string][]float64{}
	previous := map[string]map[uint8]*float64{}
	today := map[string]map[time.Time]marketBar{}
	for _, code := range codes {
		previous[code] = map[uint8]*float64{}
		today[code] = map[time.Time]marketBar{}
	}
	for rows.Next() {
		var code, day string
		var at time.Time
		var close float64
		var amount *float64
		if err := rows.Scan(&code, &at, &close, &amount, &day); err != nil {
			return err
		}
		if dailySlot(at) == 0 || at.In(marketTZ).Format(time.DateOnly) != day {
			continue
		}
		closes[code] = append(closes[code], close)
		if day == previousDay && validIntervalAmount(amount) {
			previous[code][dailySlot(at)] = amount
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Both the indicators and comparisons must use the same completed candles
	// as the frozen evidence, not a second read of today's mutable table.
	input := facts.Intraday
	facts.Intraday = []marketBar{}
	for _, b := range input {
		slot := dailySlot(b.At)
		if slot == 0 || today[b.Code] == nil || b.At.After(end) || b.At.In(marketTZ).Format(time.DateOnly) != b.Date || !(b.Close > 0) || math.IsInf(b.Close, 0) ||
			(b.AvailableAt != nil && (b.AvailableAt.Before(b.At) || b.AvailableAt.After(cutoff))) {
			continue
		}
		if b.Date == previousDay && previousDay < facts.TradeDate && b.Freq == "30m" && previous[b.Code][slot] == nil && validIntervalAmount(b.Turnover) {
			previous[b.Code][slot] = b.Turnover
		}
		if b.Date != facts.TradeDate {
			continue
		}
		if b.Freq == "60m" && slot&0xaa != 0 { // every second half-hour within each session
			facts.Intraday = append(facts.Intraday, b)
		}
		if b.Freq != "30m" {
			continue
		}
		if !validIntervalAmount(b.Turnover) {
			b.Turnover = nil
		}
		b.Interval = marketBarInterval(b.At)
		at := b.At.UTC()
		if old, ok := today[b.Code][at]; !ok || old.Turnover == nil && b.Turnover != nil {
			today[b.Code][at] = b
		}
	}
	for _, code := range codes {
		bars := today[code]
		if len(bars) == 0 && !slices.Contains(marketCore, code) {
			continue
		}
		if !compareCompletedTurnover(bars, previous[code], previousDay, end) {
			facts.Gaps = append(facts.Gaps, code+" 已完成时段成交额或上一交易日同期数据不全，无法比较累计量能")
		}
		series := closes[code]
		for _, at := range slices.SortedFunc(maps.Keys(bars), time.Time.Compare) {
			facts.Intraday = append(facts.Intraday, bars[at])
			series = append(series, bars[at].Close)
		}
		if len(bars) == 0 {
			continue
		}
		series = series[max(0, len(series)-70):]
		result, err := indicators.CalculateIndicators(series)
		if err != nil {
			return err
		}
		facts.IntradayIndicators[code] = result[len(result)-1]
	}
	slices.SortFunc(facts.Intraday, func(a, b marketBar) int {
		if n := b.At.Compare(a.At); n != 0 {
			return n
		}
		if n := strings.Compare(a.Code, b.Code); n != 0 {
			return n
		}
		return strings.Compare(a.Freq, b.Freq)
	})
	return nil
}
