package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// Only this pre-loop acquisition may contact quote providers. A failed capture
// is frozen as gaps too: a later tool call must not switch sessions or sources.
type distillMarket struct {
	asOf            time.Time
	lunch           bool
	indices, stocks map[string]datasource.BarRecord
	intervals       map[string][]datasource.BarRecord
	rotation        []marketRotation
	breadth         map[string]any
	limits          map[string]any
	gaps            []string
}

func fetchDistillMarket(ctx context.Context, store *storage.Store, day string) (*intradayQuotes, [][]datasource.BarRecord) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	batches := make([][]datasource.BarRecord, len(marketFive))
	var wg sync.WaitGroup
	for i, code := range marketFive {
		wg.Go(func() { batches[i], _ = datasource.FetchSina30mBars(ctx, nil, code, 10) })
	}
	quotes, _ := loadIntradayQuotes(ctx, store, day, false)
	wg.Wait()
	return quotes, batches
}

func (run *distillRun) freezeMarket(ctx context.Context, store *storage.Store, clock func() time.Time, fetch func(context.Context, *storage.Store, string) (*intradayQuotes, [][]datasource.BarRecord)) {
	started := clock().In(marketTZ)
	anchor, lunch, err := marketIntradayWindow(run.cutoff, run.day)
	if err != nil || started.Format(time.DateOnly) != run.day {
		return
	}
	m := &distillMarket{lunch: lunch, intervals: map[string][]datasource.BarRecord{}, gaps: []string{"INTRADAY_UNAVAILABLE"}}
	run.live = m
	// Replays and jobs delayed across a session boundary cannot reacquire.
	var open bool
	if run.attempt > 1 || !quoteFresh(anchor, started, run.day) || store.OLAP == nil || store.OLAP.DB == nil ||
		store.OLAP.DB.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?::DATE`, run.day).Scan(&open) != nil || !open {
		return
	}
	q, batches := fetch(ctx, store, run.day)
	end := clock()
	if !quoteFresh(anchor, end, run.day) {
		return
	}
	m.gaps = nil
	if q != nil && !q.CapturedAt.After(end) && !q.AsOf.After(q.CapturedAt) {
		// A cold batch can arrive after the click. As with market and sector,
		// freeze at the observed source time, never beyond acquisition or lunch.
		quoteEnd := anchor
		if !lunch && q.AsOf.After(anchor) && quoteFresh(q.AsOf, end, run.day) {
			quoteEnd = q.AsOf
		}
		frozen := &intradayQuotes{catalog: q.catalog}
		copyRows := func(src map[string]datasource.BarRecord) map[string]datasource.BarRecord {
			dst := make(map[string]datasource.BarRecord, len(src))
			for code, b := range src {
				at, err := time.Parse(time.RFC3339Nano, b.BarTime)
				if err == nil && b.BarDate == run.day && b.Close > 0 && !at.After(q.AsOf) && !at.After(quoteEnd) && quoteFresh(at, end, run.day) {
					dst[code] = b
					frozen.includeTime(at)
				}
			}
			return dst
		}
		m.indices, m.stocks, frozen.Boards = copyRows(q.Indices), copyRows(q.Stocks), copyRows(q.Boards)
		if stamp, ok := q.breadth["bar_time"].(string); ok {
			if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil && !at.After(quoteEnd) && !at.After(q.AsOf) && quoteFresh(at, end, run.day) {
				m.breadth = maps.Clone(q.breadth)
				frozen.includeTime(at)
			}
		}
		m.asOf = frozen.AsOf
		m.rotation, m.gaps = intradayRotation(ctx, store, frozen, run.day, "")
		m.gaps = append(m.gaps, q.Gaps...)
	}
	if m.asOf.IsZero() {
		m.gaps = append(m.gaps, "NO_FRESH_QUOTES")
	}
	if m.breadth == nil {
		m.gaps = append(m.gaps, "BREADTH_UNAVAILABLE")
	}
	var lastInterval time.Time
	for i, rows := range batches {
		for _, b := range rows {
			at, err := time.Parse(time.RFC3339Nano, b.BarTime)
			if err != nil || b.BarDate != run.day || at.In(marketTZ).Format(time.DateOnly) != run.day || at.After(anchor) || b.Freq != "30m" || dailySlot(at) == 0 || !dailyOHLC(b) {
				continue
			}
			if !m.asOf.IsZero() && at.After(m.asOf) {
				continue
			}
			code := marketFive[i]
			m.intervals[code] = append(m.intervals[code], b)
			if at.After(lastInterval) {
				lastInterval = at.In(marketTZ)
			}
		}
	}
	if m.asOf.IsZero() {
		m.asOf = lastInterval
	}
	// The live limit pool is date-only. Do not label its later state with
	// the time of a cached quote; only already available events qualify.
	if !m.asOf.IsZero() {
		run.cutoff = m.asOf
		m.limits, _ = distillLimitStructure(ctx, store, *run)
	}
}

func (m *distillMarket) payload(day string, gaps ...string) map[string]any {
	out := map[string]any{"trade_date": day, "source": "live_intraday", "lunch": m.lunch, "gaps": append(slices.Clone(m.gaps), gaps...)}
	if !m.asOf.IsZero() {
		out["as_of"] = m.asOf
	}
	return out
}

func distillIndexIntradayTool(run distillRun, fallback llm.RegisteredTool) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_index_intraday@v3",
		Kind:    llm.ToolKindAction,
		Spec: llm.ToolSpec{
			Name: "read_index_intraday",
			Description: "读取目标日核心指数的盘中冻结快照与 30m 分时走势（盘中时段优先走扶摇实时快照 + 新浪 30m 分时，非盘中或历史日回退本地库 30m/60m）。" +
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
			if run.live == nil {
				return fallback.Handler(ctx, raw)
			}
			var gaps []string
			items := make([]map[string]any, 0, len(targets))
			for _, code := range targets {
				entry := map[string]any{"code": code, "trade_date": run.day}
				if q, ok := run.live.indices[code]; ok {
					entry["live_quote"] = map[string]any{
						"open": q.Open, "high": q.High, "low": q.Low, "close": q.Close,
						"volume": q.Volume, "turnover": q.Turnover, "prev_close": q.PrevClose,
						"bar_time": q.BarTime, "ref": "bar:" + code + ":intraday:" + q.BarTime,
					}
				}
				dayBars := make([]map[string]any, 0, len(run.live.intervals[code]))
				for _, b := range run.live.intervals[code] {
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
			result := run.live.payload(run.day, gaps...)
			result["items"] = items
			return result, nil
		},
	}
}

func distillSectorDigestTool(store *storage.Store, run distillRun) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_sector_digest@v2",
		Kind:    llm.ToolKindAction,
		Spec: llm.ToolSpec{
			Name:        "read_sector_digest",
			Description: "读取目标日板块涨跌排行与领涨/领跌摘要（盘中时段读取冻结板块快照，历史日读取本地板块日线）。用于判断资金主线与板块轮动。",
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
			if run.live != nil {
				result := run.live.payload(run.day)
				result["rotation"] = run.live.rotation
				return result, nil
			}
			return distillLocalSectorDigest(ctx, store, run, args.Limit)
		},
	}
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
