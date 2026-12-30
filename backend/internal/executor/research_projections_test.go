package executor

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func runProjection(t *testing.T, f marketFacts, name, kind string) researchAnswer {
	t.Helper()
	for _, tool := range marketStudyTools("recap", FrozenJobBranch{Tools: []string{"market"}}, f) {
		if tool.Spec.Name != name {
			continue
		}
		args, _ := json.Marshal(map[string]string{"kind": kind, "code": "000001.SH"})
		raw, err := tool.Handler(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		answer := raw.(llm.EvidenceResult).Payload.(researchAnswer)
		if !answer.AsOf.Equal(f.AsOf) || !tool.FrozenProjection {
			t.Fatal(answer)
		}
		return answer
	}
	t.Fatal(name)
	return researchAnswer{}
}

func TestMarketBoardProjectionScope(t *testing.T) {
	q := make([]marketBoardFact, 9)
	for i := range q {
		q[i] = marketBoardFact{Name: "其他", Ref: "other", Kind: "industry"}
	}
	q[4] = marketBoardFact{Name: "半导体设备", Ref: "board:884229.TI:2026-01-05", Code: "884229.TI", Kind: "industry"}
	g := marketRotation{Kind: "industry", Ref: "group", Comparable: len(q)}
	g.splitRanking(q)
	f := marketFacts{TradeDate: "2026-01-05", BoardQuotes: g.ranking, Rotation: []marketRotation{g}}
	var frozen marketFacts
	if err := json.Unmarshal([]byte(marketJSONString(f)), &frozen); err != nil {
		t.Fatal(err)
	}
	stage := marketStageFacts(frozen, "recap", "")
	if marketFactRefs(stage)[q[4].Ref] || strings.Contains(marketJSONString(stage), "半导体") || strings.Contains(marketJSONString(projectMarket(frozen, "rotation", "")), "半导体") {
		t.Fatal("unrequested board leaked")
	}
	tool := marketProjection(frozen)
	for _, key := range []string{"半导体", "884229.TI"} {
		out, err := tool.Handler(t.Context(), json.RawMessage(`{"kind":"board","code":"`+key+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		a := out.(llm.EvidenceResult).Payload.(researchAnswer)
		if !slices.Equal(a.Refs, []string{q[4].Ref}) || !strings.Contains(marketJSONString(a.Rows), `"rank":5`) {
			t.Fatal(a)
		}
	}
	for _, bad := range []string{`{"kind":"board"}`, `{"kind":"board","code":"半导体","date":"2026-01-06"}`, `{"kind":"history","code":"884229.TI"}`} {
		if _, err := tool.Handler(t.Context(), json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestMarketProjectionIntervalsAndHistory(t *testing.T) {
	const code = "000001.SH"
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, marketTZ)
	today, prior, zero := 150., 100., 0.
	f := marketFacts{TradeDate: "2026-12-15", AsOf: at.Add(32 * time.Minute), Indices: []marketBar{{Code: code}}, History: []marketBar{
		{Code: code, Freq: "day", Date: "2026-12-14", Close: 125, Ref: "last"},
		{Code: code, Freq: "day", Date: "2026-12-11", Close: 100, Ref: "first"},
	}, Intraday: []marketBar{
		{Code: code, Date: "2026-12-15", Freq: "30m", At: at, Turnover: &today, PriorTurnover: &prior, Ref: "valid"},
		{Code: code, Date: "2026-12-15", Freq: "30m", At: at.Add(time.Hour), Turnover: &today, PriorTurnover: &prior, Ref: "future"},
		{Code: code, Date: "2026-12-15", Freq: "30m", At: at.Add(30 * time.Minute), Turnover: &today, PriorTurnover: &zero, Ref: "invalid"},
		{Code: code, Date: "2026-12-15", Freq: "60m", At: at.Add(30 * time.Minute), Turnover: &today, PriorTurnover: &prior, Ref: "overlap"},
	}}
	before := marketJSONString(f)
	a := runProjection(t, f, "query_market", "intervals")
	if !slices.Equal(a.Refs, []string{"valid"}) || len(a.Gaps) != 1 || !strings.Contains(a.Gaps[0], "10:30") || !strings.Contains(marketJSONString(a.Rows), `"change_pct":50`) {
		t.Fatal(a)
	}
	a = runProjection(t, f, "query_market", "history")
	if !slices.Equal(a.Refs, []string{"first", "last"}) || !strings.Contains(marketJSONString(a.Rows), `"change_pct":25`) || marketJSONString(f) != before {
		t.Fatal(a)
	}
}

func TestMarketProjectionForecasts(t *testing.T) {
	f := marketFacts{AsOf: time.Date(2026, 12, 15, 15, 0, 0, 0, marketTZ), Indices: []marketBar{{Code: "000001.SH"}}, Previous: []marketPrior{
		{Kind: "postclose", Ref: "post", Version: "v1", Indices: json.RawMessage(`[{"index_code":"000001.SH","facts_refs":["foreign"],"scenarios":[{"key":"bull","probability":30},{"key":"base","probability":50},{"key":"bear","probability":20}]}]`)},
		{Kind: "preopen", Ref: "pre", Version: "v2", Indices: json.RawMessage(`[{"index_code":"000300.SH","adjust_reason":"foreign"},{"index_code":"000001.SH","decision":"adjust","adjust_reason":"开盘前\n风险升高","scenarios":[{"key":"base","probability":40},{"key":"bull","probability":40},{"key":"bear","probability":20}]}]`)},
	}}
	a := runProjection(t, f, "query_research", "forecasts")
	raw := marketJSONString(a.Rows)
	if !slices.Equal(a.Refs, []string{"post", "pre"}) || strings.Contains(raw, "foreign") || !strings.Contains(raw, `"preopen_change":{"adjust_reason":"开盘前 风险升高","decision":"adjust"}`) || !strings.Contains(raw, `"preopen_minus_postclose_pp":{"base":-10,"bear":0,"bull":10}`) {
		t.Fatal(a)
	}
	f.Previous[1].Indices = json.RawMessage(`[{"index_code":"000001.SH","scenarios":[{"key":"bull"}]}]`)
	a = runProjection(t, f, "query_research", "forecasts")
	if !slices.Equal(a.Refs, []string{"post"}) || len(a.Gaps) != 1 || strings.Contains(marketJSONString(a.Rows), "preopen_") {
		t.Fatal(a)
	}
	f.Previous = nil
	a = runProjection(t, f, "query_research", "forecasts")
	if len(a.Refs) != 0 || len(a.Gaps) != 2 || marketJSONString(a.Rows) != "[]" {
		t.Fatal(a)
	}
}
