package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type weeklyBarRow struct {
	WeekStart   string   `json:"week_start"`
	WeekEnd     string   `json:"week_end"`
	TradingDays int      `json:"trading_days"`
	Open        float64  `json:"open"`
	High        float64  `json:"high"`
	Low         float64  `json:"low"`
	Close       float64  `json:"close"`
	Volume      float64  `json:"volume"`
	Turnover    float64  `json:"turnover"`
	ChangePct   *float64 `json:"change_pct,omitempty"`
	MA5         *float64 `json:"ma5,omitempty"`
	MA10        *float64 `json:"ma10,omitempty"`
	MA20        *float64 `json:"ma20,omitempty"`
	MACDDIF     *float64 `json:"macd_dif,omitempty"`
	MACDDEA     *float64 `json:"macd_dea,omitempty"`
	MACDHist    *float64 `json:"macd_hist,omitempty"`
	RSI14       *float64 `json:"rsi14,omitempty"`
}

func truncateDistillText(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return string(runes[:maxRunes]) + "…"
}

func roundWeekly(v float64) float64 { return math.Round(v*1000) / 1000 }

func ptrRoundWeekly(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	r := roundWeekly(*v)
	return &r
}

// distillWeeklyBarsTool aggregates DuckDB daily bars into ISO-week OHLCV bars
// with weekly MA5/10/20, MACD, and RSI14 so weekly experience distillation can
// evaluate multi-week trend and regime patterns.
func distillWeeklyBarsTool(store *storage.Store, run distillRun) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_weekly_technicals@v1",
		Kind:    llm.ToolKindEvidence,
		Spec: llm.ToolSpec{
			Name: "read_weekly_technicals",
			Description: "按自然周聚合指数、个股或板块截至目标日的周线 OHLCV 与周线 MA5/10/20、MACD、RSI14。" +
				"codes 省略时默认读取四大核心指数；weeks 默认 20（4–60）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"codes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 10},
					"weeks": map[string]any{"type": "integer", "minimum": 4, "maximum": 60},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Codes []string `json:"codes"`
				Weeks int      `json:"weeks"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
			}
			if args.Weeks <= 0 {
				args.Weeks = 20
			}
			if args.Weeks < 4 {
				args.Weeks = 4
			}
			if args.Weeks > 60 {
				args.Weeks = 60
			}
			codes := make([]string, 0, len(args.Codes))
			for _, c := range args.Codes {
				c = strings.ToUpper(strings.TrimSpace(c))
				if c != "" {
					codes = append(codes, c)
				}
			}
			if len(codes) == 0 {
				codes = append(codes, marketCore...)
			}
			if len(codes) > 10 {
				codes = codes[:10]
			}
			targetDate, err := time.Parse(time.DateOnly, run.day)
			if err != nil {
				return nil, llm.InvalidQuery
			}
			// Pull enough daily bars for weekly MACD/MA20 warmup.
			startDate := targetDate.AddDate(0, 0, -(args.Weeks*7 + 220)).Format(time.DateOnly)
			results := make(map[string][]weeklyBarRow, len(codes))
			var gaps []string
			for _, code := range codes {
				series, gap, err := loadWeeklySeries(ctx, store, code, startDate, run.day, run.cutoff, args.Weeks)
				if err != nil {
					return nil, err
				}
				if gap != "" {
					gaps = append(gaps, gap)
				}
				if len(series) > 0 {
					results[code] = series
				}
			}
			payload := map[string]any{
				"as_of_date": run.day,
				"weeks":      args.Weeks,
				"series":     results,
				"gaps":       gaps,
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			return llm.EvidenceResult{
				Payload:     payload,
				AsOf:        run.cutoff,
				AvailableAt: run.cutoff,
				DataKind:    "weekly_bar",
				Source:      "duckdb.market_bar",
				DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)),
				Gaps:        gaps,
			}, nil
		},
	}
}

func loadWeeklySeries(ctx context.Context, store *storage.Store, code, startDate, endDate string, cutoff time.Time, maxWeeks int) ([]weeklyBarRow, string, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT i.kind, b.bar_date::VARCHAR, b.open, b.high, b.low, b.close,
		       COALESCE(b.volume, 0), COALESCE(b.turnover, 0)
		  FROM market_bar b
		  JOIN market_instrument i ON i.id = b.instrument_id
		 WHERE i.code = ?
		   AND b.freq = 'day'
		   AND b.bar_date >= ?::DATE
		   AND b.bar_date <= ?::DATE
		   AND b.fetched_at <= ?
		   AND b.close > 0 AND b.low > 0 AND b.high >= b.low
		   AND ((i.kind = 'index' AND COALESCE(b.adjustment, 'none') = 'none')
		        OR (i.kind != 'index' AND b.adjustment = 'forward'))
		 QUALIFY row_number() OVER (PARTITION BY b.bar_date ORDER BY b.fetched_at DESC, b.channel ASC) = 1
		 ORDER BY b.bar_date ASC`,
		code, startDate, endDate, cutoff,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	type weekKey struct{ year, week int }
	var keys []weekKey
	byWeek := map[weekKey]*weeklyBarRow{}
	for rows.Next() {
		var kind, d string
		var o, h, l, c, vol, turn float64
		if err := rows.Scan(&kind, &d, &o, &h, &l, &c, &vol, &turn); err != nil {
			return nil, "", err
		}
		_ = kind
		parsed, err := time.Parse(time.DateOnly, d)
		if err != nil {
			continue
		}
		yr, wk := parsed.ISOWeek()
		k := weekKey{yr, wk}
		cur, ok := byWeek[k]
		if !ok {
			if o <= 0 {
				o = c
			}
			cur = &weeklyBarRow{
				WeekStart: d, WeekEnd: d, TradingDays: 1,
				Open: roundWeekly(o), High: roundWeekly(h), Low: roundWeekly(l), Close: roundWeekly(c),
				Volume: vol, Turnover: turn,
			}
			byWeek[k] = cur
			keys = append(keys, k)
			continue
		}
		cur.WeekEnd = d
		cur.TradingDays++
		if h > cur.High {
			cur.High = roundWeekly(h)
		}
		if l < cur.Low {
			cur.Low = roundWeekly(l)
		}
		cur.Close = roundWeekly(c)
		cur.Volume += vol
		cur.Turnover += turn
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(keys) == 0 {
		return nil, code + " 缺少可用日线以聚合周线", nil
	}
	all := make([]weeklyBarRow, 0, len(keys))
	closes := make([]float64, 0, len(keys))
	for i, k := range keys {
		row := *byWeek[k]
		if i > 0 && all[i-1].Close > 0 {
			pct := roundWeekly((row.Close - all[i-1].Close) / all[i-1].Close * 100)
			row.ChangePct = &pct
		}
		all = append(all, row)
		closes = append(closes, row.Close)
	}
	if pts, err := indicators.CalculateIndicators(closes); err == nil && len(pts) == len(all) {
		for i := range all {
			all[i].MA5 = ptrRoundWeekly(pts[i].MA5)
			all[i].MA10 = ptrRoundWeekly(pts[i].MA10)
			all[i].MA20 = ptrRoundWeekly(pts[i].MA20)
			all[i].MACDDIF = ptrRoundWeekly(pts[i].DIF)
			all[i].MACDDEA = ptrRoundWeekly(pts[i].DEA)
			all[i].MACDHist = ptrRoundWeekly(pts[i].MACDHist)
			all[i].RSI14 = ptrRoundWeekly(pts[i].RSI14)
		}
	}
	if len(all) > maxWeeks {
		all = all[len(all)-maxWeeks:]
	}
	gap := ""
	if len(all) < maxWeeks {
		gap = fmt.Sprintf("%s 仅聚合成 %d/%d 周线", code, len(all), maxWeeks)
	}
	return all, gap, nil
}

// distillNewsTool reads recent macro/policy/market news items up to run.cutoff.
func distillNewsTool(store *storage.Store, run distillRun) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_weekly_news@v1",
		Kind:    llm.ToolKindEvidence,
		Spec: llm.ToolSpec{
			Name:        "read_weekly_news",
			Description: "读取截至目标日近 N 天（默认 14 天，最多 30 天）的市场、政策与宏观消息摘要，可选 keyword 过滤，最多返回 30 条。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"days":    map[string]any{"type": "integer", "minimum": 1, "maximum": 30},
					"keyword": map[string]any{"type": "string"},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Days    int    `json:"days"`
				Keyword string `json:"keyword"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
			}
			if args.Days <= 0 {
				args.Days = 14
			}
			if args.Days > 30 {
				args.Days = 30
			}
			since := run.cutoff.AddDate(0, 0, -args.Days).UTC().Format(time.RFC3339)
			until := run.cutoff.UTC().Format(time.RFC3339)
			kw := strings.TrimSpace(args.Keyword)
			query := `SELECT id, COALESCE(title,''), COALESCE(summary,''), COALESCE(category,''), COALESCE(direction,''), COALESCE(impact_level,''), COALESCE(source_name,''), COALESCE(published_at, created_at, '')
			            FROM market_news_item
			           WHERE COALESCE(published_at, created_at, '') >= ? AND COALESCE(published_at, created_at, '') <= ?`
			params := []any{since, until}
			if kw != "" {
				query += ` AND (title LIKE ? OR summary LIKE ? OR category LIKE ?)`
				like := "%" + kw + "%"
				params = append(params, like, like, like)
			}
			query += ` ORDER BY COALESCE(published_at, created_at, '') DESC, id DESC LIMIT 30`
			rows, err := store.OLTP.Reader.QueryContext(ctx, query, params...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			items := make([]map[string]any, 0)
			for rows.Next() {
				var id int64
				var title, summary, cat, dir, level, src, pub string
				if err := rows.Scan(&id, &title, &summary, &cat, &dir, &level, &src, &pub); err != nil {
					return nil, err
				}
				items = append(items, map[string]any{
					"ref": fmt.Sprintf("news:%d", id), "title": title, "summary": summary,
					"category": cat, "direction": dir, "impact_level": level, "source": src, "published_at": pub,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			var gaps []string
			if len(items) == 0 {
				gaps = append(gaps, fmt.Sprintf("近 %d 天无匹配的市场消息记录", args.Days))
			}
			payload := map[string]any{"days": args.Days, "keyword": kw, "count": len(items), "items": items, "gaps": gaps}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			return llm.EvidenceResult{
				Payload: payload, AsOf: run.cutoff, AvailableAt: run.cutoff,
				DataKind: "news", Source: "sqlite.market_news_item",
				DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)), Gaps: gaps,
			}, nil
		},
	}
}

// distillOutcomesTool reads verified prediction outcomes (research_claim + latest
// research_outcome) over the past N days so weekly distillation can extract
// durable lessons from actual hits and misses.
func distillOutcomesTool(store *storage.Store, run distillRun) llm.RegisteredTool {
	return llm.RegisteredTool{
		Version: "read_weekly_outcomes@v1",
		Kind:    llm.ToolKindEvidence,
		Spec: llm.ToolSpec{
			Name:        "read_weekly_outcomes",
			Description: "读取近 N 天（默认 14 天，最多 60 天）已核验的预测结果（命中/反证/混合），用于跨多日归纳系统性偏差与可复用规律。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"days": map[string]any{"type": "integer", "minimum": 1, "maximum": 60},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Days int `json:"days"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
			}
			if args.Days <= 0 {
				args.Days = 14
			}
			if args.Days > 60 {
				args.Days = 60
			}
			targetDate, err := time.Parse(time.DateOnly, run.day)
			if err != nil {
				return nil, llm.InvalidQuery
			}
			sinceDay := targetDate.AddDate(0, 0, -args.Days).Format(time.DateOnly)
			until := run.cutoff.UTC().Format(time.RFC3339Nano)
			rows, err := store.OLTP.Reader.QueryContext(ctx, `
				SELECT c.claim_id, c.run_id, c.domain, c.for_date, o.status, o.revision, o.observed_at, c.body, o.body
				  FROM research_claim c
				  JOIN research_outcome o ON o.claim_id = c.claim_id
				 WHERE c.for_date >= ? AND c.for_date <= ?
				   AND o.observed_at <= ?
				   AND o.revision = (
				     SELECT MAX(o2.revision) FROM research_outcome o2
				      WHERE o2.claim_id = c.claim_id AND o2.observed_at <= ?
				   )
				 ORDER BY c.for_date DESC, c.run_id DESC
				 LIMIT 40`,
				sinceDay, run.day, until, until,
			)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			items := make([]map[string]any, 0)
			for rows.Next() {
				var claimID, domain, forDate, status, observedAt string
				var runID int64
				var rev int
				var claimBody, outcomeBody sql.NullString
				if err := rows.Scan(&claimID, &runID, &domain, &forDate, &status, &rev, &observedAt, &claimBody, &outcomeBody); err != nil {
					return nil, err
				}
				items = append(items, map[string]any{
					"claim_id": claimID, "run_id": runID, "domain": domain, "for_date": forDate,
					"status": status, "revision": rev, "observed_at": observedAt,
					"claim": truncateDistillText(claimBody.String, 200), "outcome": truncateDistillText(outcomeBody.String, 200),
				})
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			var gaps []string
			if len(items) == 0 {
				gaps = append(gaps, fmt.Sprintf("近 %d 天暂无已核验预测记录", args.Days))
			}
			payload := map[string]any{"days": args.Days, "count": len(items), "items": items, "gaps": gaps}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			return llm.EvidenceResult{
				Payload: payload, AsOf: run.cutoff, AvailableAt: run.cutoff,
				DataKind: "verified_outcome", Source: "sqlite.research_outcome",
				DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)), Gaps: gaps,
			}, nil
		},
	}
}
