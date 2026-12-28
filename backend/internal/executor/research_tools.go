package executor

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
)

type researchAnswer struct {
	AsOf time.Time `json:"as_of"`
	Rows any       `json:"rows"`
	Refs []string  `json:"refs"`
	Gaps []string  `json:"gaps,omitempty"`
}

func marketStudyTools(kind string, branch FrozenJobBranch, f marketFacts) []llm.RegisteredTool {
	if !slices.Contains(branch.Tools, "market") {
		return nil
	}
	tools := marketNativeTables(f)
	if len(tools) == 0 {
		return nil
	}
	kinds := []string{}
	if kind == "intraday" || kind == "recap" {
		kinds = append(kinds, "forecasts")
	}
	if kind != "intraday" {
		kinds = append(kinds, "recaps")
	}
	if slices.Contains(branch.Tools, "memory") {
		kinds = append(kinds, "memory")
	}
	tools = append(tools, marketResearchTool(f, "query_research", "按可用类型取正式预测对比、近期复盘或有效经验，仅作背景。", kinds, func(kind, code string) researchAnswer { return projectResearch(f, kind, code) }))
	sources := marketSources(f)
	if kind == "recap" {
		tools = append(tools, hypothesisTool(f))
	}
	if kind == "intraday" { // No same-day closing fund disclosures.
		sources = sources[:1]
	}
	return append(tools, sources...)
}

// Only the server supplies the frozen inputs; requests cannot set dates or scope.
func marketResearchTool(f marketFacts, name, description string, kinds []string, project func(kind, code string) researchAnswer) llm.RegisteredTool {
	return llm.RegisteredTool{Version: "research.v1", FrozenProjection: true, Spec: llm.ToolSpec{Name: name, Description: description, Parameters: map[string]any{"type": "object", "properties": map[string]any{"kind": map[string]any{"type": "string", "enum": kinds}, "code": map[string]any{"type": "string"}}, "required": []string{"kind"}, "additionalProperties": false}}, Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Kind string `json:"kind"`
			Code string `json:"code"`
		}
		if decodeMarketSubmission(raw, &a) != nil || !slices.Contains(kinds, a.Kind) || a.Code != "" && !slices.ContainsFunc(f.Indices, func(b marketBar) bool { return b.Code == a.Code }) {
			return nil, errors.New("RESEARCH_OUT_OF_SCOPE")
		}
		result := project(a.Kind, a.Code)
		result.AsOf = f.AsOf
		allowed := marketFactRefs(f)
		for _, ref := range result.Refs {
			if !allowed[ref] {
				return nil, errors.New("RESEARCH_REFERENCE_INVALID")
			}
		}
		available := f.Cutoff
		if available.IsZero() {
			available = f.AsOf
		}
		return llm.EvidenceResult{Payload: result, AsOf: f.AsOf, AvailableAt: available, DataKind: "historical_bar", Source: "frozen.market_facts", DataVersion: "research.v1", Gaps: result.Gaps}, nil
	}}
}

// Native research sees a read-only SQL form of the same frozen market input;
// these adapters do not fetch current data, read accounts, or grant memories.
func marketNativeTables(f marketFacts) []llm.RegisteredTool {
	cutoff := f.Cutoff
	if cutoff.IsZero() {
		cutoff = f.AsOf
	}
	if cutoff.IsZero() || f.AsOf.IsZero() || cutoff.After(time.Now()) {
		return nil
	}
	out := []llm.RegisteredTool{marketProjection(f)}
	if bars := marketNativeHistory(f, cutoff); bars.Spec.Name != "" {
		out = append(out, bars)
	}
	return out
}

func marketNativeHistory(f marketFacts, cutoff time.Time) llm.RegisteredTool {
	rows := []map[string]any{}
	for _, b := range f.History {
		if b.Freq != "day" || !slices.Contains(marketFive, b.Code) || b.Ref == "" || b.Close <= 0 || b.Date >= f.TradeDate || b.At.IsZero() ||
			b.At.After(f.AsOf) || b.At.After(cutoff) || b.AvailableAt != nil && b.AvailableAt.After(cutoff) {
			continue
		}
		point := func(p *float64) any {
			if p == nil {
				return nil
			}
			return *p
		}
		rows = append(rows, map[string]any{"code": b.Code, "bar_date": b.Date, "bar_time": b.At.UTC().Format(time.RFC3339Nano), "open": point(b.Open), "high": point(b.High), "low": point(b.Low), "close": b.Close, "prev_close": point(b.PrevClose), "turnover": point(b.Turnover), "ref": b.Ref})
	}
	slices.SortStableFunc(rows, func(a, b map[string]any) int { return strings.Compare(b["bar_date"].(string), a["bar_date"].(string)) })
	if len(rows) == 0 {
		return llm.RegisteredTool{}
	}
	return llm.RegisteredTool{Version: "market.frozen-bars.v1", FrozenProjection: true, Spec: llm.ToolSpec{Name: "read_market_bars", Description: "只读本轮冻结指数历史日线；codes 可选授权指数，days 为1到250。", Parameters: marketObject(map[string]any{"codes": map[string]any{"type": "array", "items": marketJSONType("string")}, "days": map[string]any{"type": "integer", "minimum": 1, "maximum": 250}})}, Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Codes []string `json:"codes"`
			Days  int      `json:"days"`
		}
		if decodeMarketSubmission(raw, &a) != nil || a.Days > 250 || a.Days < 0 {
			return nil, llm.InvalidQuery
		}
		if a.Days == 0 {
			a.Days = 30
		}
		codes := a.Codes
		if len(codes) == 0 {
			codes = marketFive
		}
		if len(codes) > 20 {
			return nil, llm.InvalidQuery
		}
		got := []map[string]any{}
		gaps := []string{}
		for i, code := range codes {
			if !slices.Contains(marketFive, code) {
				return nil, llm.OutsideScope
			}
			if slices.Contains(codes[:i], code) {
				return nil, llm.InvalidQuery
			}
			n := 0
			for _, row := range rows {
				if n < a.Days && row["code"] == code {
					got = append(got, row)
					n++
				}
			}
			if n == 0 {
				gaps = append(gaps, code+" 无可核历史日线")
			}
		}
		return llm.EvidenceResult{Payload: map[string]any{"rows": got, "gaps": gaps}, AsOf: f.AsOf, AvailableAt: cutoff, DataKind: "historical_bar", Source: "frozen.market_facts", DataVersion: "market.frozen-bars.v1", Gaps: gaps}, nil
	}}
}
