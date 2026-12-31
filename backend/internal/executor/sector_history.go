package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"hi-stock/backend/internal/llm"
)

// Reuse the chain checked by forwardPriceBars; never join to a fresh price
// or switch to raw bars to fill a missing session. No new submission refs.
func (run sectorRun) sectorHistoryTool(state *sectorState, visible map[string]bool) llm.RegisteredTool {
	const version = "sector-history.v1"
	spec := llm.ToolSpec{Name: "read_sector_history", Description: "此前最多250个开市日的连续前复权行情，不含事实日。codes 仅限本轮已通过 read_board_members 展开并收到报价的1至4只股票（未展开会拒收）；days 默认30；through 可省略，若填写必须严格早于事实日（不可填事实日当天）。volume_shares 缺失不推作零，按 bar_date 对齐，counts 是各股实际行数。", Parameters: marketObject(map[string]any{
		"codes": map[string]any{"type": "array", "items": marketJSONType("string"), "minItems": 1, "maxItems": 4, "uniqueItems": true}, "days": nativeInt(1, 250), "through": marketJSONType("string"),
	}, "codes")}
	return llm.RegisteredTool{Spec: spec, Version: version, Kind: llm.ToolKindEvidence, FrozenProjection: true, NativeSource: true, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req struct {
			Codes   []string `json:"codes"`
			Days    int      `json:"days"`
			Through string   `json:"through"`
		}
		req.Days = 30
		if decodeMarketSubmission(raw, &req) != nil || len(req.Codes) < 1 || len(req.Codes) > 4 || req.Days < 1 || req.Days > 250 {
			return nil, llm.InvalidQuery
		}
		if !run.discoveryAllowed() || state == nil || state.Completed {
			return nil, llm.OutsideScope
		}
		if req.Through != "" {
			if _, err := time.Parse(time.DateOnly, req.Through); err != nil || req.Through >= run.Day {
				return nil, llm.InvalidQuery
			}
		}
		for i, code := range req.Codes {
			if slices.Contains(req.Codes[:i], code) {
				return nil, llm.InvalidQuery
			}
			ref := "market_bar:" + code + ":" + run.Day
			if !visible[ref] || !slices.ContainsFunc(state.Boards, func(b sectorBoardPick) bool {
				if !visible[b.BoardCode+"/"+ref] {
					return false
				}
				_, err := run.focusedMembers(b.BoardCode, []string{code})
				return err == nil
			}) {
				return nil, llm.OutsideScope
			}
		}
		counts := map[string]int{}
		var gaps []string
		rows := []map[string]any{}
		for _, code := range req.Codes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			series := run.Daily.studyBars[code]
			counts[code] = 0
			last := run.Day
			for i := len(series) - 1; i >= 0 && counts[code] < req.Days; i-- {
				bar := series[i]
				if bar.Date == "" || bar.Date >= last {
					return nil, llm.OutsideScope
				}
				last = bar.Date
				if req.Through != "" && bar.Date > req.Through {
					continue
				}
				var shares any
				if bar.Volume > 0 {
					shares = bar.Volume
				}
				rows = append(rows, map[string]any{"code": code, "bar_date": bar.Date, "session_age": len(series) - i, "high": bar.High, "low": bar.Low, "close": bar.Close, "volume_shares": shares})
				counts[code]++
			}
			if counts[code] < req.Days {
				why := ""
				if reason := run.Daily.studyBreaks[code]; reason != "" {
					why = "，更早样本截断：" + reason
				}
				gaps = append(gaps, fmt.Sprintf("%s 可核连续前复权日线 %d/%d%s，不外推缺失部分", code, counts[code], req.Days, why))
			}
		}
		if len(rows) == 0 {
			return nil, llm.NoQualifiedData
		}
		payload := map[string]any{"rows": rows, "counts": counts, "gaps": gaps, "requested_per_code": req.Days, "through": req.Through, "adjustment": "forward", "anchor_day": run.Day}
		if data, err := json.Marshal(payload); err != nil || len(data) > 240<<10 {
			return nil, llm.InvalidQuery
		}
		return llm.EvidenceResult{Payload: payload, AsOf: run.Anchor, AvailableAt: run.Cutoff, Source: "frozen.sector_forward", DataKind: "historical_bar", DataVersion: version, Gaps: gaps}, nil
	}}
}
