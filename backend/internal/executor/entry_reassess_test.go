package executor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const reassessFixture = `{"reviews":[{"entry_id":"2","code":"600001.SH","close":10,"decision":"renew","reason":"收盘10，旧条件需更新","next_check":"核对下一交易日成交量","gaps":[]},{"entry_id":"1","code":"600001.SH","close":10,"decision":"keep","reason":"收盘10，未跌破原假设底线","next_check":"核对回款","gaps":[]}]}`

func TestEntryReassessReadOnly(t *testing.T) {
	ctx, s := t.Context(), maintenanceTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		for _, want := range []string{"原负责人提示", "回款改善", "放量站稳", "plan_bar", "9.81", "2026-12-18", "net_profit", "submit_entry_reassess"} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, bad := range []string{"未授权", "跨股", "超时点", "board_return_pct", "financial_panel", "web_search", "read_financials", "600002.SH"} {
			if strings.Contains(string(raw), bad) {
				t.Errorf("unexpected %s", bad)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"submit_entry_reassess","arguments":%q}}]}}],"usage":{"prompt_tokens":80,"completion_tokens":20,"total_tokens":100}}`, reassessFixture)
	}))
	defer srv.Close()
	for _, q := range []string{
		`INSERT INTO job_run(id,status,attempt_count) VALUES(914,'running',1)`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + srv.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-review',1)`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	const code, day = "600001.SH", "2026-12-22"
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	plan := sectorCandidate{Code: code}
	plan.Entry.Condition = "放量站稳"
	plan.Entry.Date = "2026-12-18"
	a := manualTarget{ID: "1", Code: code, AgentID: 1, VersionID: 1, ModelID: 72, Prompt: "原负责人提示", Tools: []string{"market", "financial"}, Facts: map[string]any{"entry_id": int64(1), "instrument_code": code, "entry_evidence": "回款改善", "private": "未授权"}, Gaps: []string{"缺原回执"}}
	a.Finance = map[string]any{"financial": map[string]any{"rows": []map[string]any{{"code": code, "available_at": at, "net_profit": 100}, {"code": "600002.SH", "available_at": at, "ref": "跨股"}, {"code": code, "available_at": at.Add(time.Hour), "ref": "超时点"}}}, "research_news": map[string]any{"rows": []map[string]any{{"code": code, "available_at": at, "title": "未授权"}}}}
	b := a
	b.ID = "2"
	b.Facts = map[string]any{"entry_id": 2, "instrument_code": code, "original_plan": plan, "plan_day": plan.Entry.Date, "plan_bar": map[string]any{"code": code, "date": plan.Entry.Date, "close": 9.81, "board_return_pct": 1.1}}
	c := a
	c.ID, c.Code = "3", "600002.SH"
	c.Facts = map[string]any{"entry_id": 3, "instrument_code": c.Code}
	stocks := map[string]manualStock{code: {Code: code, Price: 10, AsOf: at, Facts: manualStockFacts{Phase: "postclose", Price: &marketBar{Code: code, Date: day, At: at, Close: 10, Freq: "day"}}}}
	out, err := entryReassess(ctx, s, 914, day, at, []manualTarget{a, b, c}, stocks)
	if err != nil || out["1"]["decision"] != "keep" || out["2"]["decision"] != "renew" || out["3"]["decision"] != "verify" || !slices.Contains(out["1"]["gaps"].([]string), "缺原回执") {
		t.Fatal(out, err)
	}
	var calls, writes int
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM task_submission WHERE run_id=914) FROM agent_run_metric WHERE model_id=72 AND status='complete' AND run_key LIKE 'job_run:914:reassess:1,2:turn:%:1'`).Scan(&calls, &writes)
	if err != nil || calls != 1 || writes != 0 {
		t.Fatal(calls, writes, err)
	}
	b.Tools = []string{"market"}
	for _, batch := range [][]manualTarget{{a, b}, {a, a}, {a, a, a, a, a, a}} {
		if _, err := entryReassess(ctx, nil, 914, day, at, batch, nil); err == nil {
			t.Fatal("accepted invalid batch")
		}
	}
}

func TestEntryReassessRejectsInvalidReview(t *testing.T) {
	pending := map[string]manualTarget{"1": {Code: "600001.SH"}, "2": {Code: "600001.SH"}}
	stocks := map[string]manualStock{"600001.SH": {Price: 10}}
	for _, pair := range [][2]string{{`"2"`, `"1"`}, {`"2"`, `"3"`}, {"600001.SH", "600002.SH"}, {`"close":10`, `"close":11`}, {"renew", "verify"}, {"renew", "buy"}, {"核对回款", "立即买入"}, {"核对回款", "依据600002.SH复核"}, {`"gaps":[]`, `"gaps":null`}} {
		if _, err := reassessResult([]byte(strings.Replace(reassessFixture, pair[0], pair[1], 1)), pending, stocks); err == nil {
			t.Fatal("accepted", pair)
		}
	}
}
