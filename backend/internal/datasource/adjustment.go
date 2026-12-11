package datasource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"

	"hi-stock/backend/internal/storage"
)

// AdjustmentEvent describes a single corporate action on ex_date (YYYY-MM-DD).
type AdjustmentEvent struct {
	ExDate      string
	Dividend    float64
	Bonus       float64
	RightsRatio float64
	RightsPrice float64
}

// RawPoint holds an unadjusted close price on a trading date (YYYY-MM-DD).
type RawPoint struct {
	Date  string
	Close float64
}

// OHLCPoint holds unadjusted or forward-adjusted OHLC prices on a trading date.
type OHLCPoint struct {
	Date  string
	Open  float64
	High  float64
	Low   float64
	Close float64
}

// ComputeForwardCloses computes forward-adjusted close prices anchored on `anchor` (YYYY-MM-DD).
// Formula:
//
//	P_0 = 1, P_j = Π_{i<j} (1 + bonus_i + rights_ratio_i)
//	cash_i = dividend_i - rights_ratio_i * rights_price_i
//	forward(d) = (raw(d) * P_k - Σ_{i>=k} cash_i * P_i) / P_n
//
// where k is the first event index with ex_date > d.
func ComputeForwardCloses(raw []RawPoint, events []AdjustmentEvent, anchor string) map[string]float64 {
	evs := make([]AdjustmentEvent, 0, len(events))
	for _, ev := range events {
		if ev.ExDate <= anchor {
			evs = append(evs, ev)
		}
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].ExDate < evs[j].ExDate })

	n := len(evs)
	prefix := make([]float64, n+1)
	prefix[0] = 1
	for i := 0; i < n; i++ {
		prefix[i+1] = prefix[i] * (1 + evs[i].Bonus + evs[i].RightsRatio)
	}
	suffix := make([]float64, n+1)
	for i := n - 1; i >= 0; i-- {
		cash := evs[i].Dividend - evs[i].RightsRatio*evs[i].RightsPrice
		suffix[i] = suffix[i+1] + cash*prefix[i]
	}
	totalFactor := prefix[n]

	points := make([]RawPoint, len(raw))
	copy(points, raw)
	sort.Slice(points, func(i, j int) bool { return points[i].Date < points[j].Date })

	result := make(map[string]float64, len(points))
	k := 0
	for _, pt := range points {
		for k < n && evs[k].ExDate <= pt.Date {
			k++
		}
		adj := (pt.Close*prefix[k] - suffix[k]) / totalFactor
		if math.IsNaN(adj) || math.IsInf(adj, 0) {
			result[pt.Date] = pt.Close
		} else {
			result[pt.Date] = math.Round(adj*1e6) / 1e6
		}
	}
	return result
}

// ComputeForwardOHLC applies the same positive-slope affine transform to O/H/L/C
// (never scaling by close ratio, since forward close may be negative).
func ComputeForwardOHLC(raw []OHLCPoint, events []AdjustmentEvent, anchor string) map[string]OHLCPoint {
	pick := func(fn func(OHLCPoint) float64) map[string]float64 {
		pts := make([]RawPoint, len(raw))
		for i, r := range raw {
			pts[i] = RawPoint{Date: r.Date, Close: fn(r)}
		}
		return ComputeForwardCloses(pts, events, anchor)
	}
	opens := pick(func(p OHLCPoint) float64 { return p.Open })
	highs := pick(func(p OHLCPoint) float64 { return p.High })
	lows := pick(func(p OHLCPoint) float64 { return p.Low })
	closes := pick(func(p OHLCPoint) float64 { return p.Close })

	out := make(map[string]OHLCPoint, len(raw))
	for _, r := range raw {
		out[r.Date] = OHLCPoint{
			Date:  r.Date,
			Open:  opens[r.Date],
			High:  highs[r.Date],
			Low:   lows[r.Date],
			Close: closes[r.Date],
		}
	}
	return out
}

// ComputeOfficialPrevCloses computes the exchange reference previous close for each trading day.
// The first day has nil; ex-dividend days adjust previous raw close by same-day corporate actions.
func ComputeOfficialPrevCloses(raw []RawPoint, events []AdjustmentEvent) map[string]*float64 {
	points := make([]RawPoint, len(raw))
	copy(points, raw)
	sort.Slice(points, func(i, j int) bool { return points[i].Date < points[j].Date })

	byDate := make(map[string][]AdjustmentEvent)
	for _, ev := range events {
		byDate[ev.ExDate] = append(byDate[ev.ExDate], ev)
	}

	result := make(map[string]*float64, len(points))
	for i, pt := range points {
		if i == 0 {
			result[pt.Date] = nil
			continue
		}
		prevRaw := points[i-1].Close
		sameDay := byDate[pt.Date]
		if len(sameDay) == 0 {
			v := prevRaw
			result[pt.Date] = &v
			continue
		}
		var cash float64
		factor := 1.0
		for _, ev := range sameDay {
			cash += ev.Dividend - ev.RightsRatio*ev.RightsPrice
			factor *= 1 + ev.Bonus + ev.RightsRatio
		}
		ref := (prevRaw - cash) / factor
		if math.IsNaN(ref) || math.IsInf(ref, 0) {
			v := prevRaw
			result[pt.Date] = &v
		} else {
			v := math.Round(ref*1e6) / 1e6
			result[pt.Date] = &v
		}
	}
	return result
}

var repairStockCodeRe = regexp.MustCompile(`^(?:00|60)\d{4}\.(?:SZ|SH)$`)

// ForwardOHLCRepairSource pairs a stock code with its full corporate action events.
type ForwardOHLCRepairSource struct {
	Code   string
	Events []AdjustmentEvent
}

// ForwardOHLCRepairResult reports how many inverted forward OHLC bars were repaired for a code.
type ForwardOHLCRepairResult struct {
	Code     string
	Repaired int
}

// RepairInvalidForwardOHLC repairs inverted forward-adjusted OHLC rows in DuckDB market_bar
// (where high < low || high < open || high < close || low > open || low > close)
// using verified unadjusted raw OHLC and corporate actions, keeping close/raw/volume untouched.
func RepairInvalidForwardOHLC(ctx context.Context, store *storage.Store, sources []ForwardOHLCRepairSource) ([]ForwardOHLCRepairResult, error) {
	if store == nil || store.OLAP == nil || store.OLAP.DB == nil {
		return nil, errors.New("olap store is nil")
	}
	results := make([]ForwardOHLCRepairResult, 0, len(sources))
	for _, src := range sources {
		if !repairStockCodeRe.MatchString(src.Code) || len(src.Events) == 0 {
			return nil, fmt.Errorf("修复输入不完整或不合法：%s", src.Code)
		}
		for _, ev := range src.Events {
			if isBadFloat(ev.Dividend) || isBadFloat(ev.Bonus) || isBadFloat(ev.RightsRatio) || isBadFloat(ev.RightsPrice) ||
				1+ev.Bonus+ev.RightsRatio <= 0 {
				return nil, fmt.Errorf("修复输入不完整或不合法：%s", src.Code)
			}
		}

		var instrumentID int64
		var anchor sql.NullString
		err := store.OLAP.DB.QueryRowContext(ctx,
			`SELECT instrument_id, CAST(MAX(bar_date) AS VARCHAR)
			   FROM market_bar
			  WHERE code = ? AND freq = 'day'
			  GROUP BY instrument_id`, src.Code,
		).Scan(&instrumentID, &anchor)
		if err != nil || !anchor.Valid || anchor.String == "" {
			return nil, fmt.Errorf("标的日线不存在：%s", src.Code)
		}

		rows, err := store.OLAP.DB.QueryContext(ctx,
			`SELECT CAST(bar_date AS VARCHAR), bar_time, open, high, low, close,
			        open_raw, high_raw, low_raw, close_raw
			   FROM market_bar
			  WHERE instrument_id = ? AND freq = 'day' AND channel = 'hithink_dump'
			    AND adjustment = 'forward'
			    AND (high < low OR high < open OR high < close OR low > open OR low > close)
			  ORDER BY bar_date, bar_time`, instrumentID,
		)
		if err != nil {
			return nil, err
		}
		type brokenRow struct {
			barDate, barTime       string
			open, high, low, close float64
			openRaw, highRaw       sql.NullFloat64
			lowRaw, closeRaw       sql.NullFloat64
		}
		var broken []brokenRow
		for rows.Next() {
			var r brokenRow
			if err := rows.Scan(&r.barDate, &r.barTime, &r.open, &r.high, &r.low, &r.close,
				&r.openRaw, &r.highRaw, &r.lowRaw, &r.closeRaw); err != nil {
				rows.Close()
				return nil, err
			}
			broken = append(broken, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(broken) == 0 {
			results = append(results, ForwardOHLCRepairResult{Code: src.Code, Repaired: 0})
			continue
		}

		rawPts := make([]OHLCPoint, 0, len(broken))
		for _, b := range broken {
			if !b.openRaw.Valid || !b.highRaw.Valid || !b.lowRaw.Valid || !b.closeRaw.Valid ||
				b.openRaw.Float64 <= 0 || b.highRaw.Float64 <= 0 || b.lowRaw.Float64 <= 0 || b.closeRaw.Float64 <= 0 ||
				b.highRaw.Float64 < max(b.openRaw.Float64, b.closeRaw.Float64) ||
				b.lowRaw.Float64 > min(b.openRaw.Float64, b.closeRaw.Float64) {
				return nil, fmt.Errorf("%s %s 未复权 OHLC 不可信，拒绝修复", src.Code, b.barDate)
			}
			rawPts = append(rawPts, OHLCPoint{
				Date:  b.barDate,
				Open:  b.openRaw.Float64,
				High:  b.highRaw.Float64,
				Low:   b.lowRaw.Float64,
				Close: b.closeRaw.Float64,
			})
		}

		corrected := ComputeForwardOHLC(rawPts, src.Events, anchor.String)
		type fixRow struct {
			barDate, barTime string
			open, high, low  float64
		}
		fixes := make([]fixRow, 0, len(broken))
		for _, b := range broken {
			fixed := corrected[b.barDate]
			if math.Abs(b.close-fixed.Close) > 0.000005 ||
				fixed.High < max(fixed.Open, b.close) || fixed.Low > min(fixed.Open, b.close) {
				return nil, fmt.Errorf("%s %s 收盘复权口径不匹配，拒绝修复", src.Code, b.barDate)
			}
			fixes = append(fixes, fixRow{
				barDate: b.barDate,
				barTime: b.barTime,
				open:    fixed.Open,
				high:    fixed.High,
				low:     fixed.Low,
			})
		}

		tx, err := store.OLAP.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		for _, f := range fixes {
			res, err := tx.ExecContext(ctx,
				`UPDATE market_bar
				    SET open = ?, high = ?, low = ?
				  WHERE instrument_id = ? AND freq = 'day' AND channel = 'hithink_dump'
				    AND adjustment = 'forward' AND bar_date = CAST(? AS DATE) AND bar_time = ?`,
				f.open, f.high, f.low, instrumentID, f.barDate, f.barTime,
			)
			if err != nil {
				_ = tx.Rollback()
				return nil, err
			}
			if aff, _ := res.RowsAffected(); aff != 1 {
				_ = tx.Rollback()
				return nil, fmt.Errorf("%s 修复行数不一致", src.Code)
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		results = append(results, ForwardOHLCRepairResult{Code: src.Code, Repaired: len(fixes)})
	}
	return results, nil
}

func isBadFloat(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}

var rateLimitMsgRe = regexp.MustCompile(`(?i)429|4001|request limit exceeded|throttl`)

// FetchBatchIsolated binary-splits failing batches to isolate single-symbol errors.
// Rate-limit / throttling errors are propagated immediately without amplifying traffic.
func FetchBatchIsolated[T any](codes []string, fetcher func(batch []string) ([]T, error)) (rows []T, skipped []string, err error) {
	if len(codes) == 0 {
		return nil, nil, nil
	}
	res, fetchErr := fetcher(codes)
	if fetchErr == nil {
		return res, nil, nil
	}
	if IsHithinkRateLimited(fetchErr) || rateLimitMsgRe.MatchString(fetchErr.Error()) {
		return nil, nil, fetchErr
	}
	if len(codes) == 1 {
		return nil, []string{codes[0]}, nil
	}
	half := len(codes) / 2
	leftRows, leftSkipped, err := FetchBatchIsolated(codes[:half], fetcher)
	if err != nil {
		return nil, nil, err
	}
	rightRows, rightSkipped, err := FetchBatchIsolated(codes[half:], fetcher)
	if err != nil {
		return nil, nil, err
	}
	return append(leftRows, rightRows...), append(leftSkipped, rightSkipped...), nil
}
