package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"
)

const TrendEvaluatorVersion = "trend.daily.v1"

type TrendClaim struct {
	Code        string    `json:"code"`
	Benchmark   string    `json:"benchmark"`
	Day         string    `json:"day"`
	ForDate     string    `json:"for_date"`
	Direction   string    `json:"direction"`
	Threshold   float64   `json:"threshold"`
	PublishedAt time.Time `json:"published_at"`
}

// Prices and their actual collection times are retained with the verdict. No
// later lookup of the current price history is necessary to explain it.
type TrendClose struct {
	Day       string    `json:"day"`
	Close     float64   `json:"close"`
	FetchedAt time.Time `json:"fetched_at"`
}

type TrendOutcome struct {
	Status          string       `json:"status"`
	Version         string       `json:"version"`
	Evaluator       string       `json:"evaluator"`
	Reason          string       `json:"reason"`
	StockReturn     *float64     `json:"stock_return"`
	BenchmarkReturn *float64     `json:"benchmark_return"`
	Excess          *float64     `json:"excess"`
	Stock           []TrendClose `json:"stock"`
	Benchmark       []TrendClose `json:"benchmark"`
}

// Validate the fixed post-close forecast window before any observation. A
// missing or subsequently revised calendar is a fact gap, not a new horizon.
func (c TrendClaim) Validate() error {
	day, err := time.ParseInLocation(time.DateOnly, c.Day, barZone)
	target, err2 := time.ParseInLocation(time.DateOnly, c.ForDate, barZone)
	if err != nil || err2 != nil || !target.After(day) || target.Sub(day) > 31*24*time.Hour || c.PublishedAt.Before(day.Add(15*time.Hour)) || !c.PublishedAt.Before(target.Add(9*time.Hour+30*time.Minute)) || !barCode.MatchString(c.Code) || !barCode.MatchString(c.Benchmark) || c.Code == c.Benchmark || (c.Direction != "outperform" && c.Direction != "underperform") || math.IsNaN(c.Threshold) || math.IsInf(c.Threshold, 0) || c.Threshold < 0 {
		return errors.New("INVALID_TREND_CLAIM")
	}
	return nil
}

func (o TrendOutcome) verdict(c TrendClaim, status, reason string) (TrendOutcome, error) {
	o.Status, o.Reason = status, reason
	// A refresh with identical data is not a new economic observation. Retain
	// timestamps for audit, not identity. Keep price changes even at equal returns.
	stock, index := []float64{}, []float64{}
	for _, v := range o.Stock {
		stock = append(stock, v.Close)
	}
	for _, v := range o.Benchmark {
		index = append(index, v.Close)
	}
	data, err := json.Marshal([]any{o.Evaluator, c, status, reason, stock, index})
	if err != nil {
		return TrendOutcome{}, err
	}
	o.Version = digest(data)
	return o, nil
}

// EvaluateTrend compares percentages, not fractional returns. Explicit days
// keep a late correction pinned to the original event even after newer closes.
func EvaluateTrend(ctx context.Context, db *sql.DB, claim TrendClaim, asOf time.Time) (TrendOutcome, error) {
	if err := claim.Validate(); err != nil {
		return TrendOutcome{}, err
	}
	if db == nil || asOf.IsZero() || asOf.Before(claim.PublishedAt) {
		return TrendOutcome{}, errors.New("INVALID_TREND_CUTOFF")
	}
	if err := ctx.Err(); err != nil {
		return TrendOutcome{}, err
	}
	claim.PublishedAt = claim.PublishedAt.UTC()
	o := TrendOutcome{Evaluator: TrendEvaluatorVersion}
	end, _ := time.ParseInLocation(time.DateOnly, claim.ForDate, barZone)
	if asOf.Before(end.Add(15 * time.Hour)) {
		return o.verdict(claim, "pending", "awaiting_close")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return TrendOutcome{}, err
	}
	defer tx.Rollback()
	var adjacent bool
	err = tx.QueryRowContext(ctx, `SELECT bool_and(CASE WHEN d IN ($1::DATE,$2::DATE) THEN coalesce(t.is_open,false)
 WHEN isodow(d)<=5 THEN NOT coalesce(t.is_open,true) ELSE NOT coalesce(t.is_open,false) END)
 FROM generate_series($1::DATE,$2::DATE,INTERVAL 1 DAY) days(d)
 LEFT JOIN market_trading_day t ON t.trade_date=d AND t.fetched_at<=$3`, claim.Day, claim.ForDate, asOf).Scan(&adjacent)
	if err != nil {
		return TrendOutcome{}, err
	}
	if !adjacent {
		return o.verdict(claim, "unknown", "calendar_not_adjacent_or_missing")
	}
	o.Benchmark, o.BenchmarkReturn, err = trendPair(ctx, tx, claim, asOf, false)
	if err != nil {
		return TrendOutcome{}, err
	}
	if o.BenchmarkReturn == nil {
		return o.verdict(claim, "unknown", "benchmark_not_comparable")
	}
	// Avoid promoting float noise at a strict threshold (e.g. 101/100-1).
	const epsilon = 1e-10
	if *o.BenchmarkReturn-claim.Threshold <= epsilon {
		return o.verdict(claim, "not_triggered", "benchmark_not_above_threshold")
	}
	o.Stock, o.StockReturn, err = trendPair(ctx, tx, claim, asOf, true)
	if err != nil {
		return TrendOutcome{}, err
	}
	if o.StockReturn == nil {
		return o.verdict(claim, "unknown", "stock_not_comparable")
	}
	diff := *o.StockReturn - *o.BenchmarkReturn
	if math.Abs(diff) <= epsilon {
		diff = 0
	}
	o.Excess = &diff
	if claim.Direction == "outperform" && diff > 0 || claim.Direction == "underperform" && diff < 0 {
		return o.verdict(claim, "supported", "strict_direction_matched")
	}
	return o.verdict(claim, "refuted", "strict_direction_not_met")
}

func trendPair(ctx context.Context, tx *sql.Tx, c TrendClaim, asOf time.Time, stock bool) ([]TrendClose, *float64, error) {
	kind, code, adjustment := "index", c.Benchmark, "none"
	if stock {
		kind, code, adjustment = "stock", c.Code, "forward"
	}
	rows, err := tx.QueryContext(ctx, projectBarSQL, kind, asOf, false, []string{code}, []string{c.Day, c.ForDate}, "day", "hithink", adjustment)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	pair := []TrendClose{}
	comparable := true
	for rows.Next() {
		var b TrendClose
		var unused, vol any
		var ex bool
		if err := rows.Scan(&unused, &b.Day, &unused, &unused, &unused, &unused, &b.Close, &vol, &unused, &unused, &b.FetchedAt, &ex, &unused); err != nil {
			return nil, nil, err
		}
		b.FetchedAt = b.FetchedAt.UTC()
		if stock && (vol == nil || ex && b.Day == c.ForDate) {
			comparable = false
		}
		pair = append(pair, b)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if !comparable || len(pair) != 2 || pair[0].Day != c.Day || pair[1].Day != c.ForDate {
		return pair, nil, nil
	}
	if stock {
		// Never splice a forward-adjusted backfill onto a different price basis.
		// A late joint replacement can be used only without a later ex-date.
		a, b := pair[0].FetchedAt, pair[1].FetchedAt
		if !a.Equal(b) && (a.In(barZone).Format(time.DateOnly) != c.Day || b.In(barZone).Format(time.DateOnly) != c.ForDate) {
			return pair, nil, nil
		}
		if through := b.In(barZone).Format(time.DateOnly); through > c.ForDate {
			var laterAction bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_corporate_action a JOIN market_instrument i ON a.instrument_id=i.id WHERE i.code=? AND i.kind='stock' AND a.ex_date>?::DATE AND a.ex_date<=?::DATE AND a.fetched_at<=?)`, c.Code, c.ForDate, through, asOf).Scan(&laterAction)
			if err != nil {
				return nil, nil, err
			}
			if laterAction {
				return pair, nil, nil
			}
		}
	}
	ret := 100 * (pair[1].Close/pair[0].Close - 1)
	if math.IsInf(ret, 0) || math.IsNaN(ret) {
		return pair, nil, nil
	}
	return pair, &ret, nil
}
