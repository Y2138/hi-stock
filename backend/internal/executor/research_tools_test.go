package executor

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestResearchToolScope(t *testing.T) {
	calls := 0
	tool := marketResearchTool(marketFacts{}, "query_market", "", []string{"breadth"}, func(string, string) researchAnswer { calls++; return researchAnswer{Refs: []string{"invented"}} })
	for _, arg := range []string{`{"kind":"other"}`, `{"kind":"breadth","code":"outside"}`, `{"kind":"breadth","cutoff":"later"}`, `{"kind":"breadth"}`} {
		if _, err := tool.Handler(t.Context(), json.RawMessage(arg)); err == nil {
			t.Fatal(arg)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestMarketStudyScope(t *testing.T) {
	f := marketFacts{History: []marketBar{{Code: "A", Ref: "a"}, {Code: "B", Ref: "b"}}, Previous: []marketPrior{{Indices: json.RawMessage(`[{"index_code":"A","facts_refs":["hidden"]},{"index_code":"B"}]`)}}}
	branch := FrozenJobBranch{}
	if len(marketStudyTools("postclose", branch, f)) != 0 {
		t.Fatal("unauthorized branch")
	}
	branch.Tools = []string{"market"}
	tools := marketStudyTools("intraday", branch, f)
	if len(tools) != 3 || tools[2].Spec.Name != "query_events" {
		t.Fatal("intraday scope")
	}
	if _, err := tools[1].Handler(t.Context(), json.RawMessage(`{"kind":"memory"}`)); err == nil {
		t.Fatal("memory bypass")
	}
	if room := marketStudyRoom("postclose", branch, f, marketResult{}, 4096); room > 0 {
		t.Fatal("research crowded out submission")
	}
	if room := marketStudyRoom("postclose", branch, marketFacts{Gaps: []string{strings.Repeat("a", 72000)}}, marketResult{}, 128000); room <= 0 {
		t.Fatal("independent receipts incorrectly consumed a shared allowance")
	}
	stage := marketStageFacts(f, "intraday", "A")
	refs := marketFactRefs(stage)
	if refs["b"] || !refs["a"] || strings.Contains(marketJSONString(stage), "hidden") || !marketFactRefs(f)["b"] {
		t.Fatal("wrong evidence scope")
	}
}

func TestMarketPreopenDelta(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, marketTZ)
	base := marketPrior{Ref: "postclose:run:1", RunID: 1, PublishedAt: at.Add(-16 * time.Hour), Indices: json.RawMessage(`[{"index_code":"A","scenarios":[{"key":"bull","probability":20},{"key":"bear","probability":30},{"key":"base","probability":50}]}]`)}
	f := marketFacts{Previous: []marketPrior{base}, Messages: []marketMessage{{Ref: "old", PublishedAt: base.PublishedAt.Format(time.RFC3339Nano)}, {Ref: "new", PublishedAt: at.Format(time.RFC3339Nano)}}, samples: &breadthEvidence{Samples: []breadthSample{{ID: 1, Close: 2, Previous: 1}, {ID: 3}}}}
	if err := freezeMarketDelta(ctx, s, &f); err != nil {
		t.Fatal(err)
	}
	if f.Delta.Comparable || !slices.Equal(f.Delta.Events, []string{"new"}) {
		t.Fatal(f.Delta)
	}
	f.Delta.compare(breadthEvidence{Samples: []breadthSample{{ID: 1, Close: 1, Previous: 1}, {ID: 2}}}, nil, f)
	if f.Delta.Common != 1 || f.Delta.Added != 1 || f.Delta.Removed != 1 || f.Delta.Revised != 1 {
		t.Fatal(f.Delta)
	}
	c := marketConclusion{Decision: "adjust", IndexCode: "A", EvidenceRefs: []string{base.Ref, "old"}}
	if validateMarketDelta(c, f) == nil {
		t.Fatal("old event accepted")
	}
	c.EvidenceRefs[1] = "new"
	if err := validateMarketDelta(c, f); err != nil {
		t.Fatal(err)
	}
	p := 25.0
	c.Decision = "maintain"
	c.Scenarios = []marketScenario{{Key: "bull", Probability: &p}}
	if validateMarketDelta(c, f) == nil {
		t.Fatal("changed probabilities accepted")
	}
	p = 20
	if err := validateMarketDelta(c, f); err != nil {
		t.Fatal(err)
	}
}

func TestPreopenIndependentDrivers(t *testing.T) {
	s := maintenanceTestStore(t)
	at := time.Date(2026, 12, 17, 9, 5, 0, 0, marketTZ)
	base := marketPrior{Ref: "postclose:run:1", RunID: 1, PublishedAt: at.Add(-15 * time.Hour)}
	f := marketFacts{Previous: []marketPrior{base}, Cutoff: at, TradeDate: "2026-12-16", Overseas: []datasource.OverseasIndex{{Code: "N225", TradeDate: "2026-12-17", AsOf: at}}}
	if _, err := s.OLAP.DB.ExecContext(t.Context(), `INSERT INTO market_fund_daily VALUES
	('2026-12-15','margin_balance','SH',10,'CNY','fixture','2026-12-17T00:00:00Z'),
	('2026-12-16','margin_balance','SH',11,'CNY','fixture','2026-12-17T00:00:00Z'),
	('2026-12-16','margin_balance','SZ',10,'CNY','fixture','2026-12-16T09:00:00Z'),
	('2026-12-16','margin_balance','SZ',11,'CNY','fixture','2026-12-17T00:00:00Z'),
	('2026-12-16','etf_shares','510300.SH',10,'shares','fixture','2026-12-16T09:00:00Z'),
	('2026-12-16','etf_shares','510300.SH',10,'shares','fixture','2026-12-17T00:00:00Z'),
	('2026-12-16','etf_shares','510500.SH',10,'shares','fixture','2026-12-17T01:06:00Z')`); err != nil {
		t.Fatal(err)
	}
	var err error
	f.Funds, err = llm.ReadMarketFunds(t.Context(), s, f.TradeDate, at, "", "", 12)
	if err != nil {
		t.Fatal(err)
	}
	if err := freezeMarketDelta(t.Context(), s, &f); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Delta.Funds, []string{"fund:margin_balance:SH:2026-12-16", "fund:margin_balance:SZ:2026-12-16"}) {
		t.Fatal(f.Delta)
	}
	for _, ref := range append(f.Delta.Funds, "overseas:N225:2026-12-17") {
		c := marketConclusion{IndexCode: marketCore[0], TrendSummary: "低开", Decision: "adjust", AdjustReason: "开盘承压", FactsRefs: []string{"bar"}, EvidenceRefs: []string{base.Ref, ref}}
		f.Indices = []marketBar{{Code: c.IndexCode, Ref: "bar"}}
		for key, p := range map[string]float64{"base": 50, "bull": 20, "bear": 30} {
			var scenario marketScenario
			if err := json.Unmarshal([]byte(marketJSONString(testMarketScenario(key, p))), &scenario); err != nil {
				t.Fatal(err)
			}
			c.Scenarios = append(c.Scenarios, scenario)
		}
		if !marketFactRefs(marketStageFacts(f, "preopen", c.IndexCode))[ref] {
			t.Fatal(ref)
		}
		c.Opening = "外盘偏弱，预计低开"
		if err := c.validate("preopen", f, func([]string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		c.AdjustReason = "placeholder"
		if c.validate("preopen", f, func([]string) error { return nil }) == nil {
			t.Fatal("占位理由被接受")
		}
	}
}
