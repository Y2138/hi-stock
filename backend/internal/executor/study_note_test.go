package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestHistoryPageExposesOnlyReadReferences(t *testing.T) {
	var rows []map[string]string
	var refs []string
	for i := 0; i < 9; i++ {
		ref := fmt.Sprintf("bar-%d", i)
		refs = append(refs, ref)
		rows = append(rows, map[string]string{"code": "A", "bar_date": fmt.Sprintf("2026-12-%02d", 20-i), "ref": ref})
	}
	read := llm.RegisteredTool{Spec: llm.ToolSpec{Name: "read_market_bars"}, Version: "market.frozen-bars.v2", Kind: llm.ToolKindEvidence, NativeSource: true, Handler: func(context.Context, json.RawMessage) (any, error) {
		return map[string]any{"requested_per_code": 9, "refs": refs, "rows": rows}, nil
	}}
	opts := llm.LoopOptions{}
	tools := withNativeResearch([]llm.RegisteredTool{read}, time.Now().Add(-time.Hour), &opts)
	out, err := opts.Invoke(t.Context(), read, json.RawMessage(`{}`))
	var reply struct {
		Refs   []string `json:"refs"`
		Tables []struct {
			Handle string
			Rows   int
		} `json:"native_tables"`
	}
	if err != nil || json.Unmarshal(mustNativeJSON(out), &reply) != nil || len(reply.Tables) != 1 || reply.Tables[0].Rows != 9 || len(reply.Refs) != 6 || strings.Contains(marketJSONString(out), "bar-6") {
		t.Fatal(out, err)
	}
	page := nativeTestTool(tools, "read_native_result")
	out, err = opts.Invoke(t.Context(), page, mustNativeJSON(map[string]any{"handle": reply.Tables[0].Handle, "offset": 6, "limit": 2}))
	if err != nil || !strings.Contains(marketJSONString(out), `"refs":["bar-6","bar-7"]`) || strings.Contains(marketJSONString(out), "bar-8") {
		t.Fatal(out, err)
	}
}

func TestStudyContinuityUsesExchangeSessions(t *testing.T) {
	raw := json.RawMessage(`{"requested_per_code":2,"rows":[{"code":"A","bar_date":"2026-12-21","session_age":1},{"code":"A","bar_date":"2026-12-18","session_age":2},{"code":"B","bar_date":"2026-12-21","session_age":1},{"code":"B","bar_date":"2026-12-17","session_age":3},{"code":"C","bar_date":"2026-12-18","session_age":null}]}`)
	got := studyWindows("read_market_bars", raw)
	if got["A"].Continuity != "continuous" || got["B"].Continuity != "gap" || got["C"].Continuity != "unknown" {
		t.Fatal(got)
	}
}

func TestStudyUsesOnlyDeliveredWindow(t *testing.T) {
	for _, source := range []struct{ name, version, basis string }{{"read_market_bars", "market.frozen-bars.v2", "指数未复权日线"}, {"read_sector_history", "sector-history.v1", "个股前复权日线"}} {
		t.Run(source.name, func(t *testing.T) {
			read := llm.RegisteredTool{Spec: llm.ToolSpec{Name: source.name}, Version: source.version, Kind: llm.ToolKindEvidence, NativeSource: true, Handler: func(context.Context, json.RawMessage) (any, error) {
				return json.RawMessage(`{"requested_per_code":3,"rows":[{"code":"A","bar_date":"2026-12-22"},{"code":"A","bar_date":"2026-12-18"},{"code":"B","bar_date":"2026-12-16"}]}`), nil
			}}
			submit := llm.RegisteredTool{Spec: llm.ToolSpec{Name: "submit_fixture"}, Version: "v1", Kind: llm.ToolKindSubmit, Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				var n studyNote
				if err := json.Unmarshal(args, &n); err != nil {
					return nil, err
				}
				return &n, bindStudy(ctx, "A", &n)
			}}
			opts := llm.LoopOptions{}
			tools := withNativeResearch([]llm.RegisteredTool{read, submit}, time.Now().Add(-time.Hour), &opts)
			out, err := opts.Invoke(t.Context(), tools[0], json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			var reply struct {
				Tables []struct {
					ID string `json:"sample_id"`
				} `json:"native_tables"`
			}
			if json.Unmarshal(mustNativeJSON(out), &reply) != nil || len(reply.Tables) != 1 || reply.Tables[0].ID == "" {
				t.Fatal(out)
			}
			n := studyNote{SampleID: reply.Tables[0].ID, Hypothesis: "缩量回踩后反弹", Counter: "样本偏少", Decision: "待核", Reason: "需更多样本"}
			if bindStudy(t.Context(), "A", &n) == nil {
				t.Fatal("sample crossed sessions")
			}
			out, err = opts.Invoke(t.Context(), tools[1], mustNativeJSON(n))
			if err != nil {
				t.Fatal(err)
			}
			saved := out.(*studyNote)
			if saved.Window == nil || saved.Window.Basis != source.basis || saved.Window.First != "2026-12-18" || saved.Window.Last != "2026-12-22" || saved.Window.Rows != 2 || saved.Window.Requested != 3 || strings.Contains(marketJSONString(saved), "sample_id") {
				t.Fatal(saved)
			}
			n.Window = &studyWindow{Rows: 999}
			if _, err := opts.Invoke(t.Context(), tools[1], mustNativeJSON(n)); err == nil {
				t.Fatal("forged window")
			}
			ctx := context.WithValue(t.Context(), studySourceKey{}, studySources{n.SampleID: {"A": *saved.Window}})
			n.Window = nil
			if bindStudy(ctx, "B", &n) == nil {
				t.Fatal("sample crossed instruments")
			}
			n.Counter = " "
			if bindStudy(ctx, "A", &n) == nil {
				t.Fatal("missing counter or limitation")
			}
		})
	}
}
