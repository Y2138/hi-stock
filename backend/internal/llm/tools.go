package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// DefaultReadOnlyTools builds the safe read-only toolset backed directly by DuckDB + Go indicators + SQLite.
func DefaultReadOnlyTools(store *storage.Store) []RegisteredTool {
	return []RegisteredTool{
		{
			Spec: ToolSpec{
				Name:        "get_market_bars",
				Description: "Query recent daily K-line bars and on-the-fly MA5/10/20/60, MACD, RSI14 for a stock/index/ETF code from local DuckDB.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code":  map[string]any{"type": "string", "description": "Instrument code e.g. 600519.SH"},
						"limit": map[string]any{"type": "integer", "description": "Number of latest bars (default 30, max 250)"},
					},
					"required": []string{"code"},
				},
			},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var args struct {
					Code  string `json:"code"`
					Limit int    `json:"limit"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
				if args.Limit <= 0 || args.Limit > 250 {
					args.Limit = 30
				}
				var instID int64
				var name, kind string
				err := store.OLAP.DB.QueryRowContext(ctx,
					`SELECT id, COALESCE(name,''), COALESCE(kind,'stock') FROM market_instrument WHERE code = ? LIMIT 1`,
					args.Code,
				).Scan(&instID, &name, &kind)
				if err != nil {
					return nil, fmt.Errorf("instrument %s not found", args.Code)
				}

				warmup := args.Limit + 80
				rows, err := store.OLAP.DB.QueryContext(ctx, `
					SELECT strftime(bar_date, '%Y-%m-%d'), open, high, low, close, volume
					FROM (
						SELECT bar_date, bar_time, open, high, low, close, volume
						FROM market_bar
						WHERE instrument_id = ? AND freq = 'day'
						ORDER BY bar_date DESC, bar_time DESC
						LIMIT ?
					) sub
					ORDER BY bar_date ASC, bar_time ASC
				`, instID, warmup)
				if err != nil {
					return nil, err
				}
				defer rows.Close()

				type barRow struct {
					Date   string   `json:"bar_date"`
					Open   float64  `json:"open"`
					High   float64  `json:"high"`
					Low    float64  `json:"low"`
					Close  float64  `json:"close"`
					Volume *float64 `json:"volume,omitempty"`
				}
				var bars []barRow
				var closes []float64
				for rows.Next() {
					var b barRow
					var vol sql.NullFloat64
					if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &vol); err != nil {
						return nil, err
					}
					if vol.Valid {
						v := vol.Float64
						b.Volume = &v
					}
					bars = append(bars, b)
					closes = append(closes, b.Close)
				}
				pts, _ := indicators.CalculateIndicators(closes)
				start := 0
				if len(bars) > args.Limit {
					start = len(bars) - args.Limit
				}
				outBars := make([]map[string]any, 0, len(bars)-start)
				for i := start; i < len(bars); i++ {
					row := map[string]any{
						"bar_date": bars[i].Date,
						"open":     bars[i].Open,
						"high":     bars[i].High,
						"low":      bars[i].Low,
						"close":    bars[i].Close,
						"volume":   bars[i].Volume,
					}
					if i < len(pts) {
						row["ma5"] = pts[i].MA5
						row["ma10"] = pts[i].MA10
						row["ma20"] = pts[i].MA20
						row["ma60"] = pts[i].MA60
						row["dif"] = pts[i].DIF
						row["dea"] = pts[i].DEA
						row["macd_hist"] = pts[i].MACDHist
						row["rsi14"] = pts[i].RSI14
					}
					outBars = append(outBars, row)
				}
				return map[string]any{
					"code": args.Code, "name": name, "kind": kind, "bars": outBars,
				}, nil
			},
		},
		{
			Spec: ToolSpec{
				Name:        "get_market_coverage",
				Description: "Summarize local DuckDB market bar coverage across frequencies.",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
				rows, err := store.OLAP.DB.QueryContext(ctx, `
					SELECT freq, count(DISTINCT instrument_id), strftime(min(bar_date), '%Y-%m-%d'), strftime(max(bar_date), '%Y-%m-%d'), count(*)
					FROM market_bar GROUP BY freq ORDER BY freq
				`)
				if err != nil {
					return nil, err
				}
				defer rows.Close()
				var items []map[string]any
				for rows.Next() {
					var freq, minD, maxD string
					var insts, cnt int64
					if err := rows.Scan(&freq, &insts, &minD, &maxD, &cnt); err != nil {
						return nil, err
					}
					items = append(items, map[string]any{
						"freq": freq, "instruments": insts, "min_date": minD, "max_date": maxD, "bar_count": cnt,
					})
				}
				return map[string]any{"coverage": items}, nil
			},
		},
	}
}
