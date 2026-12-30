package executor

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestResearchSources(t *testing.T) {
	cutoff := time.Date(2026, 1, 5, 18, 0, 0, 0, marketTZ)
	const source = "https://www.sse.com.cn/"
	const fundRef = "fund:margin_balance:SH:2026-01-05"
	fund := map[string]any{"metric": "margin_balance", "series": "SH", "trade_date": "2026-01-05", "value": 0.0, "unit": "CNY", "source_url": source, "available_at": cutoff, "ref": fundRef, "valuation": "hidden"}
	f := marketFacts{AsOf: cutoff.Add(-3 * time.Hour), Cutoff: cutoff, TradeDate: "2026-01-05", Indices: []marketBar{{Code: "index"}}, Funds: []map[string]any{fund}, Messages: []marketMessage{
		{Ref: "news:1", Title: "已发布", SourceURL: source, PublishedAt: cutoff.Format(time.RFC3339)},
		{Ref: "news:2", Title: "hidden", SourceURL: source, PublishedAt: cutoff.Add(time.Second).Format(time.RFC3339)},
		{Ref: "news:3", Title: "hidden", SourceURL: source, PublishedAt: cutoff.Add(-37 * time.Hour).Format(time.RFC3339)},
		{Ref: "news:4", Title: "hidden", PublishedAt: cutoff.Format(time.RFC3339)},
	}}
	for _, fields := range []map[string]any{
		{"series": "600000.SH", "ref": "fund:margin_balance:600000.SH:2026-01-05"},
		{"trade_date": "2026-01-02", "ref": "fund:margin_balance:SH:2026-01-02"},
		{"available_at": cutoff.Add(time.Second)}, {"source_url": ""}, {"value": nil}, {"ref": "news:1"},
	} {
		row := maps.Clone(fund)
		maps.Copy(row, fields)
		f.Funds = append(f.Funds, row)
	}
	var replay marketFacts
	if err := json.Unmarshal([]byte(marketJSONString(f)), &replay); err != nil {
		t.Fatal(err)
	}
	for _, facts := range []marketFacts{f, replay} {
		tools := marketSources(facts)
		for i, kind := range []string{"events", "funds"} {
			tool := tools[i]
			if _, err := tool.Handler(t.Context(), json.RawMessage(`{"kind":"`+kind+`","code":"600000.SH"}`)); err == nil {
				t.Fatal("accepted unauthorized stock")
			}
			got, err := tool.Handler(t.Context(), json.RawMessage(`{"kind":"`+kind+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			a := got.(llm.EvidenceResult).Payload.(researchAnswer)
			rows := marketJSONString(a.Rows)
			if !slices.Equal(a.Refs, []string{[]string{"news:1", fundRef}[i]}) || len(a.Gaps) == 0 || strings.Count(rows, `"ref"`) != 1 || strings.Contains(rows, "hidden") || !strings.Contains(rows, source) {
				t.Fatal(a)
			}
		}
	}
}

func TestResearchFundsNextMorning(t *testing.T) {
	at := time.Date(2026, 1, 5, 17, 45, 0, 0, marketTZ)
	f := marketFacts{TradeDate: "2026-01-05", Cutoff: at}
	for _, date := range []string{"2026-01-06", "2026-01-02", "2025-12-31"} {
		f.Funds = append(f.Funds, map[string]any{"metric": "margin_balance", "series": "SH", "unit": "CNY", "value": 10., "source_url": "https://www.sse.com.cn/", "available_at": at, "trade_date": date, "ref": "fund:margin_balance:SH:" + date})
	}
	a := marketSourceFunds(f)
	if !slices.Equal(a.Refs, []string{"fund:margin_balance:SH:2026-01-02"}) || len(a.Gaps) != 1 {
		t.Fatal(a)
	}
}

func TestResearchSourcesMissing(t *testing.T) {
	tools := marketSources(marketFacts{Indices: []marketBar{{Code: "index"}}})
	for _, arg := range []string{`{"kind":"events"}`, `{"kind":"funds"}`, `{"kind":"funds","code":"index"}`, `{"kind":"financials"}`, `{"kind":"valuation"}`} {
		tool := tools[1]
		if strings.Contains(arg, "events") {
			tool = tools[0]
		}
		got, err := tool.Handler(t.Context(), json.RawMessage(arg))
		if err != nil {
			t.Fatal(err)
		}
		a := got.(llm.EvidenceResult).Payload.(researchAnswer)
		if len(a.Refs) != 0 || marketJSONString(a.Rows) != "[]" || len(a.Gaps) == 0 {
			t.Fatal(a)
		}
	}
}
