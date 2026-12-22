package executor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

var manualShareCode = regexp.MustCompile(`^[0-9]{6}\.(SH|SZ|BJ)$`)

type manualStockFacts struct {
	ForwardCheckedAt *time.Time                 `json:"forward_checked_at,omitempty"`
	ForwardDays      int                        `json:"forward_days,omitempty"`
	Phase            string                     `json:"phase"`
	Price            *marketBar                 `json:"current,omitempty"`
	Volume           *float64                   `json:"volume"`
	VolumeUnit       string                     `json:"volume_unit,omitempty"`
	History          []manualBar                `json:"completed_days"`
	Indicators       *indicators.IndicatorPoint `json:"completed_day_indicators,omitempty"`
	Temporary        *indicators.IndicatorPoint `json:"provisional_indicators,omitempty"`
	Resistance       float64                    `json:"resistance,omitempty"`
	Basis            string                     `json:"resistance_basis,omitempty"`
	Evidence         string                     `json:"resistance_evidence,omitempty"`
	Intervals        []manualBar                `json:"completed_30m"`
	Industries       []marketBar                `json:"industry"`
}

type manualBar struct {
	marketBar
	Adjustment string   `json:"adjustment"`
	Source     string   `json:"source"`
	Volume     *float64 `json:"volume"`
	VolumeUnit string   `json:"volume_unit,omitempty"`
	RawClose   *float64 `json:"raw_close,omitempty"`
}

func manualStocks(ctx context.Context, s *storage.Store, r manualRequest, codes []string) (map[string]manualStock, error) {
	return manualStockBatch(ctx, s, r, codes, time.Now, loadIntradayQuotes, func(ctx context.Context, code string) ([]datasource.BarRecord, error) {
		return datasource.FetchSina30mBars(ctx, nil, code, len(dailySlots))
	})
}

// Caller resolves the authorized codes. Neither the shared pack nor other
// members of the same board may escape into a symbol's evidence.
func manualStockBatch(ctx context.Context, s *storage.Store, r manualRequest, codes []string, clock func() time.Time, load func(context.Context, *storage.Store, string, bool) (*intradayQuotes, error), fetch func(context.Context, string) ([]datasource.BarRecord, error)) (map[string]manualStock, error) {
	out := map[string]manualStock{}
	if len(codes) == 0 {
		return out, nil
	}
	codes = slices.Clone(codes)
	slices.Sort(codes)
	codes = slices.Compact(codes)
	for _, code := range codes {
		if !manualShareCode.MatchString(code) {
			return nil, errors.New("无效的 A 股授权范围")
		}
	}
	now := clock()
	day, err := time.ParseInLocation(time.DateOnly, r.Day, marketTZ)
	if err != nil || r.Cutoff.IsZero() || r.Cutoff.After(now) || (r.Phase != "intraday" && r.Phase != "postclose") {
		return nil, errors.New("无效研究日期、时段或截止时间")
	}
	var open bool
	if err = s.OLAP.DB.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?::DATE AND fetched_at<=?`, r.Day, r.Cutoff).Scan(&open); err != nil || !open {
		return nil, errors.New("无法确认目标日为交易日")
	}
	live := r.Phase == "intraday"
	var q *intradayQuotes
	var lunch bool
	if live {
		_, lunch, err = marketIntradayWindow(r.Cutoff, r.Day)
		_, paused, e := marketIntradayWindow(now, r.Day)
		if err != nil || e != nil || paused != lunch || (!paused && r.Cutoff.In(marketTZ).Hour() < 13 && now.In(marketTZ).Hour() >= 13) {
			return nil, errors.New("盘中任务已跨交易时段，请重新发起")
		}
		q, err = load(ctx, s, r.Day, r.Force)
		if err != nil {
			return nil, err
		}
		now = clock()
		if q == nil || q.CapturedAt.After(now) || q.AsOf.After(q.CapturedAt) || !quoteFresh(q.AsOf, now, r.Day) {
			return nil, errors.New("缺当期可核行情，未用昨收替代")
		}
	} else if r.Cutoff.Before(day.Add(15 * time.Hour)) {
		return nil, errors.New("尚未收盘，无法读取正式日线")
	}
	prev, err := marketAdjacentDay(ctx, s.OLAP.DB, r.Day, r.Cutoff, false)
	if err != nil {
		return nil, err
	}
	boards, err := manualIndustries(ctx, s, r, codes)
	if err != nil {
		return nil, err
	}
	all := slices.Clone(codes)
	for _, list := range boards {
		all = append(all, list...)
	}
	history, intervals, err := manualStockBars(ctx, s, r, all)
	if err != nil {
		return nil, err
	}
	if live && !q.AsOf.Before(day.Add(10*time.Hour)) {
		// One bounded read per authorized symbol; no positions, questions or other
		// private data are sent. A failed interval fetch never replaces a live quote.
		limited, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		jobs := make(chan string, len(codes))
		for _, code := range codes {
			var have uint8
			for _, b := range intervals[code] {
				if !b.At.After(q.AsOf) {
					have |= dailySlot(b.At)
				}
			}
			if _, ok := q.Stocks[code]; ok && have&completedResearchSlots(q.AsOf) != completedResearchSlots(q.AsOf) {
				jobs <- code
			}
		}
		close(jobs)
		var mu sync.Mutex
		for range min(4, len(codes)) {
			wg.Go(func() {
				for code := range jobs {
					if limited.Err() != nil {
						return
					}
					bars, e := fetch(limited, code)
					if e != nil {
						continue
					}
					mu.Lock()
					for _, b := range bars {
						at, e := time.Parse(time.RFC3339Nano, b.BarTime)
						if e != nil || b.BarDate != r.Day || at.In(marketTZ).Format(time.DateOnly) != r.Day || b.Freq != "30m" || dailySlot(at) == 0 || at.After(q.AsOf) || !dailyOHLC(b) {
							continue
						}
						intervals[code] = append(intervals[code], manualBar{marketBar: liveMarketBar(code, b, at), Adjustment: b.Adjustment, Source: b.Channel, Volume: b.Volume, VolumeUnit: b.VolumeUnit})
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	now = clock()
	if live {
		_, paused, e := marketIntradayWindow(now, r.Day)
		if e != nil || paused != lunch {
			return nil, errors.New("取数时跨交易时段，请重新发起")
		}
	}
	quote := func(code string, industry bool) *marketBar {
		if live {
			b, ok := q.Stocks[code]
			if industry {
				b, ok = q.Boards[code]
			}
			at, e := time.Parse(time.RFC3339Nano, b.BarTime)
			if !ok || e != nil || b.BarDate != r.Day || !dailyOHLC(b) || at.After(q.AsOf) || !quoteFresh(at, now, r.Day) {
				return nil
			}
			v := liveMarketBar(code, b, at)
			v.Freq = "quote"
			return &v
		}
		bars := history[code]
		if len(bars) == 0 || bars[0].Date != r.Day {
			return nil
		}
		v := bars[0].marketBar
		if bars[0].Adjustment != "none" {
			if bars[0].RawClose == nil || *bars[0].RawClose != v.Close {
				return nil
			}
		}
		return &v
	}
	var forward map[string][]indicators.TopicBar
	var historyErr error
	if live {
		forward, historyErr = forwardPriceBars(ctx, s, r.Day, r.Cutoff, q.Stocks, codes)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	var vendor *datasource.HithinkClient
	var openDays []string
	if live && historyErr == nil {
		vendor, _ = datasource.NewHithinkClientFromStore(ctx, s)
		if vendor != nil {
			openDays, _ = manualCompletedDays(ctx, s, r)
		}
	}
	checkCtx, cancelCheck := context.WithTimeout(ctx, 8*time.Second)
	defer cancelCheck()
	for _, code := range codes {
		item := manualStock{Code: code}
		p := quote(code, false)
		if p == nil {
			item.Gaps = []string{"缺少该时点可核股票价格，不能判断当前交易条件"}
			out[code] = item
			continue
		}
		item.Price, item.AsOf = p.Close, p.At.In(marketTZ)
		f := manualStockFacts{Phase: r.Phase, Price: p}
		if live {
			f.Volume, f.VolumeUnit = q.Stocks[code].Volume, q.Stocks[code].VolumeUnit
		} else {
			f.Volume, f.VolumeUnit = history[code][0].Volume, history[code][0].VolumeUnit
		}
		if p.PrevClose != nil && *p.PrevClose > 0 {
			pct := 100 * (p.Close / *p.PrevClose - 1)
			p.Return = &pct
		} else {
			item.Gaps = append(item.Gaps, "缺同口径前收，涨跌幅待核")
		}
		for _, board := range boards[code] {
			if b := quote(board, true); b != nil {
				if b.PrevClose != nil && *b.PrevClose > 0 {
					pct := 100 * (b.Close / *b.PrevClose - 1)
					b.Return = &pct
				}
				f.Industries = append(f.Industries, *b)
			}
		}
		if len(f.Industries) == 0 {
			item.Gaps = append(item.Gaps, "缺有效行业或同期行业行情")
		}
		bars := history[code]
		verified := forward[code]
		if vendor != nil && p.PrevClose != nil && len(verified) > 0 && len(verified) < min(len(bars), len(openDays)) && checkCtx.Err() == nil {
			batch, e := vendor.FetchKline(checkCtx, code, openDays[len(openDays)-1], prev, "forward")
			if e == nil {
				checked := clock()
				if !manualWindow(r, checked) || !quoteFresh(p.At, checked, r.Day) {
					return nil, errors.New("核验价格时已跨时段或报价过期，请重新发起")
				}
				if matched := matchedForwardHistory(batch, bars, openDays, *p.PrevClose); len(matched) > len(verified) {
					verified = matched
					f.ForwardCheckedAt = &checked
				}
			}
		}
		f.ForwardDays = len(verified)
		if historyErr != nil {
			item.Gaps = append(item.Gaps, "前复权历史核验失败，未推算强压力")
		}
		if len(verified) > 0 {
			f.Resistance, f.Basis, f.Evidence = indicators.StrongResistance(verified, p.Close)
		}
		var closes []float64
		for i, b := range bars {
			if live && b.Adjustment == "forward" {
				j := len(verified) - 1 - i
				if j < 0 || verified[j].Date != b.Date || !sameSectorPrice(verified[j].Close, b.Close) {
					item.Gaps = append(item.Gaps, "前复权历史衔接无法核实，仅使用已对齐区间")
					break
				}
			}
			if b.Adjustment != bars[0].Adjustment {
				item.Gaps = append(item.Gaps, "日线复权口径变化，已截断指标序列")
				break
			}
			closes = append(closes, b.Close)
		}
		f.History = bars[:min(20, len(closes))]
		if len(closes) < 60 {
			item.Gaps = append(item.Gaps, fmt.Sprintf("同口径历史日线仅 %d 条，未成熟指标留空", len(closes)))
		}
		slices.Reverse(closes)
		if len(closes) > 0 {
			points, e := indicators.CalculateIndicators(closes)
			if e != nil {
				return nil, e
			}
			f.Indicators = &points[len(points)-1]
			if live && bars[0].Date == prev && (bars[0].Adjustment == "none" || bars[0].Adjustment == "forward") && p.PrevClose != nil && sameSectorPrice(bars[0].Close, *p.PrevClose) {
				points, e = indicators.CalculateIndicators(append(closes, p.Close))
				if e != nil {
					return nil, e
				}
				f.Temporary = &points[len(points)-1]
			}
		}
		if live && f.Temporary == nil {
			item.Gaps = append(item.Gaps, "前收或价格基准未对齐，历史指标不拼接实时价")
		}
		seen := map[uint8]bool{}
		for _, b := range intervals[code] {
			slot := dailySlot(b.At)
			if slot == 0 || b.At.After(p.At) || seen[slot] {
				continue
			}
			seen[slot] = true
			b.Interval = marketBarInterval(b.At)
			f.Intervals = append(f.Intervals, b)
		}
		slices.SortFunc(f.Intervals, func(a, b manualBar) int { return a.At.Compare(b.At) })
		for i, slot := range dailySlots {
			if slot <= item.AsOf.Format("15:04") && !seen[1<<i] {
				item.Gaps = append(item.Gaps, "已结束的30分钟分时缺段，不能推算完整日内路径")
				break
			}
		}
		item.Facts = f
		out[code] = item
	}
	return out, nil
}

func manualCompletedDays(ctx context.Context, s *storage.Store, r manualRequest) ([]string, error) {
	rows, err := s.OLAP.DB.QueryContext(ctx, `SELECT trade_date::VARCHAR FROM market_trading_day WHERE is_open AND trade_date<?::DATE AND fetched_at<=? ORDER BY trade_date DESC LIMIT 120`, r.Day, r.Cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var day string
		if err = rows.Scan(&day); err != nil {
			return nil, err
		}
		days = append(days, day)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return days, nil
}

// The vendor batch verifies local closed bars only. Do not import new prices
// into an earlier snapshot or join across a suspended or missing session.
func matchedForwardHistory(batch []datasource.BarRecord, local []manualBar, days []string, prev float64) []indicators.TopicBar {
	var out []indicators.TopicBar
	for i := 0; i < min(len(batch), len(local), len(days)); i++ {
		b, h := batch[len(batch)-1-i], local[i]
		if i+1 < len(batch) && batch[len(batch)-2-i].BarDate >= b.BarDate {
			break
		}
		if b.Adjustment != "forward" || h.Adjustment != "forward" || b.BarDate != days[i] || h.Date != days[i] || i == 0 && !sameSectorPrice(b.Close, prev) || !sameSectorPrice(b.Close, h.Close) || h.High == nil || h.Low == nil || !sameSectorPrice(b.High, *h.High) || !sameSectorPrice(b.Low, *h.Low) {
			break
		}
		v := indicators.TopicBar{Date: h.Date, High: *h.High, Low: *h.Low, Close: h.Close}
		if h.Volume != nil && h.VolumeUnit == "股" {
			v.Volume = *h.Volume
		}
		out = append(out, v)
	}
	slices.Reverse(out)
	return out
}

func manualStockBars(ctx context.Context, s *storage.Store, r manualRequest, codes []string) (map[string][]manualBar, map[string][]manualBar, error) {
	rows, err := s.OLAP.DB.QueryContext(ctx, `WITH picked AS (
 SELECT i.code,coalesce(i.name,''),b.bar_date,b.freq,b.bar_time,b.open,b.high,b.low,b.close,b.prev_close,b.turnover,b.volume,b.volume_unit,b.channel,b.fetched_at,b.close_raw,b.adjustment
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND b.fetched_at<=? AND b.bar_time<=b.fetched_at AND b.close>0 AND isfinite(b.close)
 AND (b.bar_time AT TIME ZONE 'Asia/Shanghai')::DATE=b.bar_date AND (
 (b.freq='day' AND b.bar_date<=?::DATE AND (? OR b.bar_date<?::DATE) AND b.bar_time<=((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND b.fetched_at>=((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')) OR
 (b.freq='30m' AND b.bar_date=?::DATE))
 QUALIFY row_number() OVER(PARTITION BY i.code,b.freq,b.bar_date,CASE WHEN b.freq='30m' THEN b.bar_time END ORDER BY b.fetched_at DESC,b.channel,b.adjustment,b.close)=1)
 SELECT *,bar_date::VARCHAR FROM picked QUALIFY row_number() OVER(PARTITION BY code,freq ORDER BY bar_date DESC,bar_time DESC)<=120 ORDER BY code,bar_date DESC,bar_time DESC`, codes, r.Cutoff, r.Day, r.Phase == "postclose", r.Day, r.Day)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	history, intervals := map[string][]manualBar{}, map[string][]manualBar{}
	for rows.Next() {
		var b manualBar
		var date time.Time
		var unit, source, adj *string
		if err = rows.Scan(&b.Code, &b.Name, &date, &b.Freq, &b.At, &b.Open, &b.High, &b.Low, &b.Close, &b.PrevClose, &b.Turnover, &b.Volume, &unit, &source, &b.AvailableAt, &b.RawClose, &adj, &b.Date); err != nil {
			return nil, nil, err
		}
		for _, v := range []**float64{&b.Open, &b.High, &b.Low, &b.PrevClose, &b.Turnover, &b.Volume, &b.RawClose} {
			if *v != nil && (math.IsNaN(**v) || math.IsInf(**v, 0)) {
				*v = nil
			}
		}
		if unit != nil {
			b.VolumeUnit = *unit
		}
		if source != nil {
			b.Source = *source
		}
		if adj != nil {
			b.Adjustment = *adj
		}
		if b.Adjustment == "raw" || b.Adjustment == "" {
			b.Adjustment = "none"
		}
		b.Ref = "bar:" + b.Code + ":" + b.Date + ":" + b.Adjustment
		if b.Freq == "day" {
			b.At, _ = time.Parse(time.RFC3339, b.Date+"T15:00:00+08:00")
			history[b.Code] = append(history[b.Code], b)
		} else {
			b.Ref = "intraday:" + b.Code + ":" + b.At.Format(time.RFC3339)
			intervals[b.Code] = append(intervals[b.Code], b)
		}
	}
	return history, intervals, rows.Err()
}

func manualIndustries(ctx context.Context, s *storage.Store, r manualRequest, codes []string) (map[string][]string, error) {
	// DuckDB mirrors all THS boards as kind=board; SQLite distinguishes
	// industries from thematic and regional boards.
	active, err := s.OLTP.Reader.QueryContext(ctx, `SELECT i.code FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active AND b.board_type='industry' AND (b.created_at IS NULL OR julianday(b.created_at)<=julianday(?))`, r.Cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	industry := map[string]bool{}
	for active.Next() {
		var code string
		if err = active.Scan(&code); err != nil {
			active.Close()
			return nil, err
		}
		industry[code] = true
	}
	active.Close()
	if err = active.Err(); err != nil {
		return nil, err
	}
	rows, err := s.OLAP.DB.QueryContext(ctx, `SELECT DISTINCT i.code,j.code FROM market_board_membership m JOIN market_instrument i ON i.id=m.member_instrument_id JOIN market_instrument j ON j.id=m.board_instrument_id WHERE i.kind='stock' AND j.kind IN ('board','industry') AND i.code IN (SELECT unnest(?::VARCHAR[])) AND m.effective_from<=?::DATE AND (m.effective_to IS NULL OR m.effective_to>?::DATE) AND m.created_at<=? ORDER BY 1,2`, codes, r.Day, r.Day, r.Cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var code, board string
		if err = rows.Scan(&code, &board); err != nil {
			return nil, err
		}
		if industry[board] {
			out[code] = append(out[code], board)
		}
	}
	return out, rows.Err()
}
