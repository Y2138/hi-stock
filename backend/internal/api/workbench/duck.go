package workbench

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"
)

type marketInstrument struct {
	ID              int64
	Code            string
	Name            string
	Kind            string
	LifecycleStatus string
}

type marketBarRow struct {
	InstrumentID int64
	Code         string
	Date         string
	BarTime      time.Time
	Freq         string
	Close        *float64
	Open         *float64
	High         *float64
	Low          *float64
	Volume       *float64
	Turnover     *float64
	Channel      string
	Adjustment   string
	FetchedAt    string
}

func (w *Workbench) duckInstrumentsByCodes(ctx context.Context, codes []string) (map[string]marketInstrument, error) {
	out := map[string]marketInstrument{}
	codes = uniqueStrings(codes)
	if len(codes) == 0 {
		return out, nil
	}
	query := `SELECT CAST(id AS BIGINT), code, COALESCE(name, ''), COALESCE(kind, ''),
	                 COALESCE(lifecycle_status, '')
	            FROM market_instrument WHERE code IN (` + placeholderList(len(codes)) + `)`
	args := anyArgs(codes)
	rows, err := w.store.OLAP.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item marketInstrument
		if err := rows.Scan(&item.ID, &item.Code, &item.Name, &item.Kind, &item.LifecycleStatus); err != nil {
			return nil, err
		}
		out[item.Code] = item
	}
	return out, rows.Err()
}

func (w *Workbench) duckInstrumentsByIDs(ctx context.Context, ids []int64) (map[int64]marketInstrument, error) {
	out := map[int64]marketInstrument{}
	ids = uniqueInt64s(ids)
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = id
	}
	query := `SELECT CAST(id AS BIGINT), code, COALESCE(name, ''), COALESCE(kind, ''),
	                 COALESCE(lifecycle_status, '')
	            FROM market_instrument WHERE id IN (` + placeholderList(len(ids)) + `)`
	rows, err := w.store.OLAP.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item marketInstrument
		if err := rows.Scan(&item.ID, &item.Code, &item.Name, &item.Kind, &item.LifecycleStatus); err != nil {
			return nil, err
		}
		out[item.ID] = item
	}
	return out, rows.Err()
}

func (w *Workbench) duckBars(ctx context.Context, codes []string, freqs []string, fromDate, toDate string) ([]marketBarRow, error) {
	codes = uniqueStrings(codes)
	freqs = uniqueStrings(freqs)
	if len(codes) == 0 || len(freqs) == 0 {
		return []marketBarRow{}, nil
	}
	args := anyArgs(codes)
	args = append(args, anyArgs(freqs)...)
	query := `SELECT CAST(b.instrument_id AS BIGINT), i.code, b.bar_date, b.bar_time, b.freq,
	                 b.close, b.open, b.high, b.low, b.volume, b.turnover,
	                 COALESCE(b.channel, ''), COALESCE(b.adjustment, ''), b.fetched_at
	            FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
	           WHERE i.code IN (` + placeholderList(len(codes)) + `)
	             AND b.freq IN (` + placeholderList(len(freqs)) + `)`
	if fromDate != "" {
		query += ` AND b.bar_date >= CAST(? AS DATE)`
		args = append(args, fromDate)
	}
	if toDate != "" {
		query += ` AND b.bar_date <= CAST(? AS DATE)`
		args = append(args, toDate)
	}
	query += ` ORDER BY i.code, b.bar_date, b.bar_time`
	rows, err := w.store.OLAP.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []marketBarRow
	for rows.Next() {
		var (
			barDate, barTime, fetched sql.NullTime
			closeValue, openValue     sql.NullFloat64
			highValue, lowValue       sql.NullFloat64
			volumeValue, turnover     sql.NullFloat64
			instrumentID              int64
			code, freq, channel       string
			adjustment                string
		)
		if err := rows.Scan(
			&instrumentID, &code, &barDate, &barTime, &freq,
			&closeValue, &openValue, &highValue, &lowValue, &volumeValue, &turnover,
			&channel, &adjustment, &fetched,
		); err != nil {
			return nil, err
		}
		row := marketBarRow{
			InstrumentID: instrumentID, Code: code, Freq: freq,
			Channel: channel, Adjustment: adjustment,
		}
		if barDate.Valid {
			row.Date = barDate.Time.Format("2006-01-02")
		}
		if barTime.Valid {
			row.BarTime = barTime.Time
		}
		if fetched.Valid {
			row.FetchedAt = nowISO(fetched.Time)
		}
		if closeValue.Valid {
			v := closeValue.Float64
			row.Close = &v
		}
		if openValue.Valid {
			v := openValue.Float64
			row.Open = &v
		}
		if highValue.Valid {
			v := highValue.Float64
			row.High = &v
		}
		if lowValue.Valid {
			v := lowValue.Float64
			row.Low = &v
		}
		if volumeValue.Valid {
			v := volumeValue.Float64
			row.Volume = &v
		}
		if turnover.Valid {
			v := turnover.Float64
			row.Turnover = &v
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (w *Workbench) duckLatestTradingDate(ctx context.Context, requestedDate, today string) (string, error) {
	if requestedDate != "" {
		return requestedDate, nil
	}
	var value sql.NullString
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(trade_date) AS VARCHAR)
		FROM market_trading_day WHERE is_open AND trade_date <= CAST(? AS DATE)`, today).Scan(&value)
	if err != nil {
		return "", err
	}
	return value.String, nil
}

func (w *Workbench) duckPrevOpenDay(ctx context.Context, date string) (string, error) {
	var value sql.NullString
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(trade_date) AS VARCHAR)
		FROM market_trading_day WHERE is_open AND trade_date < CAST(? AS DATE)`, date).Scan(&value)
	return value.String, err
}

func (w *Workbench) duckNextOpenDay(ctx context.Context, date string) (string, error) {
	var value sql.NullString
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MIN(trade_date) AS VARCHAR)
		FROM market_trading_day WHERE is_open AND trade_date > CAST(? AS DATE)`, date).Scan(&value)
	return value.String, err
}

func (w *Workbench) duckTradingDayOpen(ctx context.Context, date string) (*bool, error) {
	var value sql.NullBool
	err := w.store.OLAP.DB.QueryRowContext(ctx,
		"SELECT is_open FROM market_trading_day WHERE trade_date = CAST(? AS DATE)", date,
	).Scan(&value)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !value.Valid {
		return nil, nil
	}
	result := value.Bool
	return &result, nil
}

func (w *Workbench) duckRecentOpenDays(ctx context.Context, through string, limit int) ([]string, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT CAST(trade_date AS VARCHAR)
		FROM market_trading_day
		WHERE is_open AND trade_date <= CAST(? AS DATE)
		ORDER BY trade_date DESC LIMIT ?`, through, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			return nil, err
		}
		dates = append(dates, date)
	}
	for left, right := 0, len(dates)-1; left < right; left, right = left+1, right-1 {
		dates[left], dates[right] = dates[right], dates[left]
	}
	return dates, rows.Err()
}

func uniqueInt64s(values []int64) []int64 {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(values))
	for _, value := range values {
		if value == 0 || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func indexNames(codes []string) map[string]string {
	names := map[string]string{
		"000001.SH": "上证指数",
		"000300.SH": "沪深300",
		"000852.SH": "中证1000",
		"399006.SZ": "创业板指",
		"000688.SH": "科创50",
		"000016.SH": "上证50",
		"000905.SH": "中证500",
		"399001.SZ": "深证成指",
	}
	out := map[string]string{}
	for _, code := range codes {
		if name, ok := names[code]; ok {
			out[code] = name
		} else {
			out[code] = code
		}
	}
	return out
}

func normalizeCode(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

func ensureNonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
