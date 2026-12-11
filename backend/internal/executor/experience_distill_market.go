package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// distillLiveClient resolves the Fuyao client from store settings; tests may
// override it to avoid live network calls.
var distillLiveClient = datasource.NewHithinkClientFromStore

// distillInIntradayWindow reports whether now falls inside the target day's
// A-share trading session (09:30-15:00 CST), reusing marketIntradayWindow.
func distillInIntradayWindow(now time.Time, day string) (time.Time, bool, bool) {
	cutoff, lunch, err := marketIntradayWindow(now.In(marketTZ), day)
	if err != nil {
		return time.Time{}, false, false
	}
	return cutoff, lunch, true
}

// distillIndexIntradayTool provides `read_index_intraday` with live intraday
// index snapshots + Sina 30m bars during trading hours, falling back to local
// DuckDB 30m/60m bars for historical days or offline mode.
func distillIndexIntradayTool(store *storage.Store, run distillRun, fallback llm.RegisteredTool) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_index_intraday@v2",
		Kind:    llm.ToolKindAction,
		Spec: llm.ToolSpec{
			Name: "read_index_intraday",
			Description: "读取目标日核心指数的盘中实时快照与 30m 分时走势（盘中时段优先走扶摇实时快照 + 新浪 30m 分时，非盘中或历史日回退本地库 30m/60m）。" +
				"codes 省略时默认读取五大核心指数（000001.SH/399001.SZ/399006.SZ/000300.SH/000688.SH）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"codes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 20},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Codes []string `json:"codes"`
			}
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &args)
			}
			targets := args.Codes
			if len(targets) == 0 {
				targets = slices.Clone(marketFive)
			}
			now := time.Now().In(marketTZ)
			cutoff, lunch, isLive := distillInIntradayWindow(now, run.day)
			if !isLive {
				if fallback.Handler != nil {
					return fallback.Handler(ctx, raw)
				}
				return map[string]any{"trade_date": run.day, "source": "local_duckdb", "items": []any{}}, nil
			}
			liveCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			client, clientErr := distillLiveClient(liveCtx, store)
			var quotes map[string]datasource.BarRecord
			var quoteErr error
			barsByCode := make([][]datasource.BarRecord, len(targets))
			var wg sync.WaitGroup
			if !lunch && clientErr == nil {
				wg.Go(func() {
					quotes, quoteErr = client.FetchIntradayIndexSnapshot(liveCtx, targets, run.day, now)
				})
			}
			for i, code := range targets {
				wg.Go(func() {
					barsByCode[i], _ = datasource.FetchSina30mBars(liveCtx, nil, code, 10)
				})
			}
			wg.Wait()
			items := make([]map[string]any, 0, len(targets))
			gaps := []string{}
			if clientErr != nil {
				gaps = append(gaps, "LIVE_CLIENT_UNAVAILABLE:"+clientErr.Error())
			} else if quoteErr != nil {
				gaps = append(gaps, "LIVE_INDEX_QUOTE_FAILED:"+quoteErr.Error())
			}
			for i, code := range targets {
				entry := map[string]any{"code": code, "trade_date": run.day}
				if q, ok := quotes[code]; ok {
					entry["live_quote"] = map[string]any{
						"open": q.Open, "high": q.High, "low": q.Low, "close": q.Close,
						"volume": q.Volume, "turnover": q.Turnover, "prev_close": q.PrevClose,
						"bar_time": q.BarTime, "ref": "bar:" + code + ":intraday:" + q.BarTime,
					}
				}
				dayBars := make([]map[string]any, 0, len(barsByCode[i]))
				for _, b := range barsByCode[i] {
					if b.BarDate != run.day {
						continue
					}
					dayBars = append(dayBars, map[string]any{
						"bar_time": b.BarTime, "open": b.Open, "high": b.High, "low": b.Low, "close": b.Close,
						"volume": b.Volume, "turnover": b.Turnover, "ref": "bar:" + code + ":30m:" + b.BarTime,
					})
				}
				if len(dayBars) > 0 {
					entry["bars_30m"] = dayBars
				}
				if entry["live_quote"] == nil && len(dayBars) == 0 {
					entry["gap"] = "NO_LIVE_DATA"
					gaps = append(gaps, "NO_LIVE_DATA:"+code)
				}
				items = append(items, entry)
			}
			return map[string]any{
				"trade_date": run.day,
				"as_of":      cutoff.Format(time.RFC3339),
				"lunch":      lunch,
				"source":     "live_intraday",
				"items":      items,
				"gaps":       gaps,
			}, nil
		},
	}
}

// distillSectorDigestTool exposes `read_sector_digest`: real-time intraday
// sector leaders/laggards during trading hours, or local DuckDB board bars for
// historical days.
func distillSectorDigestTool(store *storage.Store, run distillRun) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_sector_digest@v1",
		Kind:    llm.ToolKindAction,
		Spec: llm.ToolSpec{
			Name:        "read_sector_digest",
			Description: "读取目标日板块涨跌排行与领涨/领跌摘要（盘中时段自动走扶摇实时板块快照，历史日读取本地板块日线）。用于判断资金主线与板块轮动。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "领涨/领跌各返回条数，默认 6"},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Limit int `json:"limit"`
			}
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &args)
			}
			if args.Limit <= 0 || args.Limit > 20 {
				args.Limit = 6
			}
			now := time.Now().In(marketTZ)
			if cutoff, _, isLive := distillInIntradayWindow(now, run.day); isLive {
				liveCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
				defer cancel()
				if client, err := distillLiveClient(liveCtx, store); err == nil {
					prevDay := previousTradingDayLocal(liveCtx, store, run.day)
					rotation, gaps := acquireIntradayRotation(liveCtx, store, client, run.day, prevDay, cutoff, now)
					if len(rotation) > 0 {
						return map[string]any{
							"trade_date": run.day,
							"as_of":      cutoff.Format(time.RFC3339),
							"source":     "live_intraday",
							"rotation":   rotation,
							"gaps":       gaps,
						}, nil
					}
				}
			}
			return distillLocalSectorDigest(ctx, store, run, args.Limit)
		},
	}
}

func previousTradingDayLocal(ctx context.Context, store *storage.Store, day string) string {
	var prev string
	_ = store.OLAP.DB.QueryRowContext(ctx,
		`SELECT CAST(MAX(bar_date) AS VARCHAR) FROM market_bar WHERE freq='day' AND bar_date < CAST(? AS DATE)`,
		day,
	).Scan(&prev)
	return strings.TrimSpace(prev)
}

func distillLocalSectorDigest(ctx context.Context, store *storage.Store, run distillRun, limit int) (any, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT i.code, COALESCE(i.name,''), b.close, b.prev_close, b.turnover
		  FROM market_bar b
		  JOIN market_instrument i ON i.id = b.instrument_id
		 WHERE i.kind = 'board' AND b.freq = 'day' AND b.bar_date = CAST(? AS DATE)
		   AND b.fetched_at <= ? AND b.bar_time <= ?
		   AND b.close IS NOT NULL AND b.prev_close IS NOT NULL AND b.prev_close > 0`,
		run.day, run.cutoff, run.cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type boardRow struct {
		code, name string
		pct        float64
		turnover   any
	}
	all := []boardRow{}
	seen := map[string]struct{}{}
	for rows.Next() {
		var code, name string
		var closeVal, prevVal float64
		var turnover sql.NullFloat64
		if err := rows.Scan(&code, &name, &closeVal, &prevVal, &turnover); err != nil {
			return nil, err
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		pct := math.Round((closeVal-prevVal)/prevVal*10000) / 100
		all = append(all, boardRow{code: code, name: name, pct: pct, turnover: nullableFloat(turnover)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return map[string]any{
			"trade_date": run.day,
			"source":     "local_duckdb",
			"leaders":    []any{},
			"laggards":   []any{},
			"gaps":       []string{"NO_SECTOR_DATA:" + run.day},
		}, nil
	}
	slices.SortFunc(all, func(a, b boardRow) int {
		if a.pct > b.pct {
			return -1
		}
		if a.pct < b.pct {
			return 1
		}
		return strings.Compare(a.code, b.code)
	})
	toMap := func(r boardRow) map[string]any {
		return map[string]any{
			"code": r.code, "name": r.name, "pct_chg": r.pct,
			"turnover": r.turnover, "ref": "sector:" + r.code + ":" + run.day,
		}
	}
	leaders := make([]map[string]any, 0, min(limit, len(all)))
	for i := 0; i < len(all) && i < limit; i++ {
		leaders = append(leaders, toMap(all[i]))
	}
	laggards := make([]map[string]any, 0, min(limit, len(all)))
	for i := len(all) - 1; i >= 0 && len(laggards) < limit; i-- {
		laggards = append(laggards, toMap(all[i]))
	}
	return map[string]any{
		"trade_date":  run.day,
		"source":      "local_duckdb",
		"board_count": len(all),
		"leaders":     leaders,
		"laggards":    laggards,
		"gaps":        []string{},
	}, nil
}

// distillLiveLimitStructure fetches real-time limit-up/down/break and ladder
// counts via Fuyao when inside the intraday window or when local DB is empty.
func distillLiveLimitStructure(ctx context.Context, store *storage.Store, run distillRun) (map[string]any, bool) {
	liveCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := distillLiveClient(liveCtx, store)
	if err != nil {
		return nil, false
	}
	facts, gaps := acquireIntradayStructure(liveCtx, client, run.day)
	if len(facts) == 0 {
		return nil, false
	}
	summary := map[string]any{
		"trade_date": run.day,
		"source":     "live_intraday",
		"as_of":      time.Now().In(marketTZ).Format(time.RFC3339),
		"facts":      facts,
		"gaps":       gaps,
	}
	return summary, true
}

// distillFetchSymbolBarsOnDemand fetches daily K-line bars from Fuyao when
// local DuckDB is missing the symbol or target date, and overlays today's live
// intraday quote during trading hours.
func distillFetchSymbolBarsOnDemand(ctx context.Context, store *storage.Store, code, day string, days int, existing []map[string]any, existingCloses []float64) ([]map[string]any, []float64, string, string) {
	now := time.Now().In(marketTZ)
	_, _, isLive := distillInIntradayWindow(now, day)
	hasTargetDay := false
	for _, b := range existing {
		if b["bar_date"] == day {
			hasTargetDay = true
			break
		}
	}
	needHistory := len(existing) == 0 || (!hasTargetDay && !isLive)
	if !needHistory && !isLive {
		return existing, existingCloses, "local_duckdb", ""
	}
	liveCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := distillLiveClient(liveCtx, store)
	if err != nil {
		if len(existing) > 0 {
			return existing, existingCloses, "local_duckdb", ""
		}
		return existing, existingCloses, "local_duckdb", "LIVE_CLIENT_UNAVAILABLE:" + code
	}
	source := "local_duckdb"
	bars := existing
	closes := existingCloses
	if needHistory {
		endDate, err := time.ParseInLocation(time.DateOnly, day, marketTZ)
		if err != nil {
			endDate = now
		}
		lookback := max(days+80, 120)
		startDate := endDate.AddDate(0, 0, -lookback*2)
		fetched, fetchErr := client.FetchKline(liveCtx, code, startDate.Format(time.DateOnly), day, "qfq")
		if fetchErr != nil || len(fetched) == 0 {
			if len(bars) == 0 {
				msg := "NO_QUALIFIED_DATA:" + code
				if fetchErr != nil {
					msg = fmt.Sprintf("LIVE_KLINE_FAILED:%s:%v", code, fetchErr)
				}
				return bars, closes, source, msg
			}
		} else {
			bars = make([]map[string]any, 0, len(fetched))
			closes = make([]float64, 0, len(fetched))
			seen := map[string]struct{}{}
			for _, rec := range fetched {
				if rec.BarDate == "" || rec.BarDate > day {
					continue
				}
				if _, dup := seen[rec.BarDate]; dup {
					continue
				}
				seen[rec.BarDate] = struct{}{}
				closes = append(closes, rec.Close)
				bars = append(bars, map[string]any{
					"bar_date": rec.BarDate, "open": rec.Open, "high": rec.High, "low": rec.Low,
					"close": rec.Close, "volume": rec.Volume, "turnover": rec.Turnover,
					"prev_close": rec.PrevClose, "ref": "bar:" + code + ":day:" + rec.BarDate,
				})
			}
			source = "live_kline"
		}
	}
	if isLive {
		if snaps, snapErr := client.FetchCollectionSnapshot(liveCtx, []string{code}, true, day, now); snapErr == nil {
			if q, ok := snaps[code]; ok && q.Close > 0 {
				liveRow := map[string]any{
					"bar_date": day, "open": q.Open, "high": q.High, "low": q.Low,
					"close": q.Close, "volume": q.Volume, "turnover": q.Turnover,
					"prev_close": q.PrevClose, "as_of": q.BarTime,
					"ref": "bar:" + code + ":intraday:" + q.BarTime,
				}
				replaced := false
				for i := range bars {
					if bars[i]["bar_date"] == day {
						bars[i] = liveRow
						closes[i] = q.Close
						replaced = true
						break
					}
				}
				if !replaced {
					bars = append(bars, liveRow)
					closes = append(closes, q.Close)
				}
				source = "live_intraday"
			}
		}
	}
	return bars, closes, source, ""
}
