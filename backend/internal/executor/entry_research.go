package executor

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
)

// A read-only table of entryStockFacts, not a lookup of current market data.
// Any added field or authorization requires a new adapter version.
func entryResearchTool(day, phase string, cutoff time.Time, t manualTarget, stock manualStock, f manualStockFacts) llm.RegisteredTool {
	wantCode := t.Code
	return llm.RegisteredTool{Version: "entry-research.v1", Kind: llm.ToolKindEvidence, FrozenProjection: true,
		Spec: llm.ToolSpec{Name: "read_entry_research", Description: "查询已核的同股冻结行情表或已授权的冻结指标。一次只读一种，无其他参数；缺项留空，不复用今日数据。", Parameters: marketObject(map[string]any{"kind": marketEnum("bars", "indicators")}, "kind")},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			// The bridge recognizes the original source shape: rows of named
			// columns, not a precomputed summary or arbitrary nested objects.
			return entryResearchEvidence(day, phase, cutoff, wantCode, t.Tools, stock, f, ctx, raw)
		}}
}

func entryResearchEvidence(day, phase string, cutoff time.Time, wantCode string, tools []string, stock manualStock, f manualStockFacts, ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var req struct {
		Kind string `json:"kind"`
	}
	if decodeMarketSubmission(raw, &req) != nil || (req.Kind != "bars" && req.Kind != "indicators") {
		return nil, llm.InvalidQuery
	}
	// Check again at the private handler, not just when the toolset was built.
	checked, err := entryStockFacts(day, phase, cutoff, manualTarget{Code: wantCode, Tools: tools}, stock)
	if err != nil || checked.Phase != f.Phase || checked.Price == nil || checked.Price.Code != wantCode {
		return nil, llm.OutsideScope
	}
	var rows []map[string]any
	asOf := checked.Price.At
	if req.Kind == "bars" {
		at := func(v *time.Time) any {
			if v == nil {
				return nil
			}
			return v.UTC().Format(time.RFC3339Nano)
		}
		bar := func(b marketBar, adjustment, source, unit string, vol *float64) map[string]any {
			return map[string]any{
				"code": b.Code, "date": b.Date, "bar_time": b.At.UTC(), "freq": b.Freq,
				"open": b.Open, "high": b.High, "low": b.Low, "close": b.Close,
				"prev_close": b.PrevClose, "volume": vol, "turnover": b.Turnover,
				"available_at": at(b.AvailableAt), "adjustment": adjustment, "source": source, "volume_unit": unit,
			}
		}
		rows = append(rows, bar(*checked.Price, "none", "", checked.VolumeUnit, checked.Volume))
		for _, list := range [][]manualBar{checked.History, checked.Intervals} {
			for _, b := range list {
				rows = append(rows, bar(b.marketBar, b.Adjustment, b.Source, b.VolumeUnit, b.Volume))
			}
		}
	} else if !slices.Contains(tools, "indicator") {
		rows = []map[string]any{}
	} else {
		for _, entry := range []struct {
			label string
			value *indicators.IndicatorPoint
		}{{"completed_day", checked.Indicators}, {"provisional", checked.Temporary}} {
			if entry.value != nil {
				rows = append(rows, entryResearchIndicator(entry.label, entry.value))
			}
		}
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if len(data) > 31<<20 {
		return nil, llm.OutsideScope
	}
	// At most 63 bars or two indicator rows; if wide values still exceed
	// the loop budget, drop oldest supplied rows and say so explicitly.
	included, truncated := rows, false
	for {
		payload := map[string]any{"rows": included, "total_rows": len(rows), "truncated": truncated}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		if len(encoded) <= 128<<10 {
			payload["as_of"], payload["available_at"] = asOf.UTC().Format(time.RFC3339Nano), cutoff.UTC().Format(time.RFC3339Nano)
			return payload, nil
		}
		if len(included) == 0 {
			return nil, llm.OutsideScope
		}
		included, truncated = included[:len(included)-1], true
	}

}

func entryResearchIndicator(label string, p *indicators.IndicatorPoint) map[string]any {
	return map[string]any{"label": label, "ma5": p.MA5, "ma10": p.MA10, "ma20": p.MA20, "ma60": p.MA60, "dif": p.DIF, "dea": p.DEA, "macd_hist": p.MACDHist, "rsi14": p.RSI14}
}
