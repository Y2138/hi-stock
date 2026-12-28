package executor

import (
	"context"
	"encoding/json"
	"hi-stock/backend/internal/research"
	"testing"
	"time"
)

func TestShadowNeverFallsThrough(t *testing.T) {
	legacy := false
	h := WithTrendShadow(nil, func(context.Context, int64, map[string]any) (string, error) { legacy = true; return "", nil }, nil)
	for _, in := range []map[string]any{{"mode": "trend_shadow"}, {"scope_key": "trend_shadow", "formal": true}, {"scope_key": "trend_shadow", "simulation": true, "attempt": 2}} {
		if _, err := h(t.Context(), 1, in); err == nil || legacy {
			t.Fatal(in)
		}
	}
	if _, err := h(t.Context(), 1, map[string]any{}); err != nil || !legacy {
		t.Fatal("legacy lost")
	}
}
func TestShadowToolsScoped(t *testing.T) {
	store := maintenanceTestStore(t)
	scope := research.Scope{RunID: 1, Attempt: 1, Branch: "trend", At: time.Now().UTC(), Grant: research.TrendGrant}
	s, err := research.NewSession(store, scope)
	if err != nil {
		t.Fatal(err)
	}
	sh := research.Shadow{Scope: scope, Evidence: s.Manifest()}
	tools := trendTools(s, &sh)
	if len(tools) != 6 {
		t.Fatal(len(tools))
	}
	for _, tool := range tools {
		if _, err := tool.Handler(t.Context(), json.RawMessage(`{"scope":"other"}`)); err == nil {
			t.Fatal(tool.Spec.Name)
		}
		if tool.Spec.Name == "query_data" {
			if _, err := tool.Handler(t.Context(), json.RawMessage(`{"dataset":"daily_bars","kind":"stock","channel":"hithink","adjustment":"forward","days":5,"codes":null}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(sh.Evidence) != 1 || sh.Finding != nil {
		t.Fatal(sh)
	}
	scope.Grant = research.MarketGrant
	market, err := research.NewSession(store, scope)
	if err != nil {
		t.Fatal(err)
	}
	mt := trendTools(market, &research.Shadow{Scope: scope})
	if len(mt) != 6 {
		t.Fatal(len(mt))
	}
	locked := trendTools(market, &research.Shadow{Scope: scope, Reassessment: &research.Reassessment{}})
	if len(locked) != 3 {
		t.Fatal(locked)
	}
	for _, tool := range locked {
		switch tool.Spec.Name {
		case "run_analysis", "read_analysis_result", "submit_research":
		default:
			t.Fatal("unexpected replay access", tool.Spec.Name)
		}
	}
	for _, tool := range mt {
		if tool.Spec.Name == "query_board_bars" {
			t.Fatal("market exposed to board scope")
		}
		if tool.Spec.Name == "submit_research" {
			p := tool.Spec.Parameters["properties"].(map[string]any)
			if p["forecast"] != nil || p["case_uses"] == nil {
				t.Fatal("wrong grant")
			}
		}
	}
}
