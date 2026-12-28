package ops

import (
	"encoding/json"
	"hi-stock/backend/internal/research"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const researchPath = "/api/ops/research/"

func TestReportCoverage(t *testing.T) {
	scope := research.Scope{RunID: 1, Grant: research.TrendGrant}
	e := research.Evidence{Scope: scope, Request: &research.BarRequest{Codes: []string{"private_code"}, Kind: "stock", Dataset: "daily_bars"}, Rows: 8, Projection: &research.BarProjection{Coverage: research.BarCoverage{OpenDays: []string{"2026-12-21", "2026-12-23"}, Instruments: 3}}, Cohort: &research.Membership{Board: "881146.TI", Expected: 4, Effective: "2026-12-21"}}
	other := e
	other.Scope.RunID = 2
	rows := reportCoverage(research.Shadow{Scope: scope, Evidence: map[string]research.Evidence{"a": e, "b": other}})
	if len(rows) != 1 || rows[0]["expected"] != 4 || rows[0]["instruments"] != 3 || strings.Contains(marshalJSON(rows), "private_code") {
		t.Fatal(rows)
	}
}

func TestLatestRunIgnoresShadow(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	ctx := t.Context()
	if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,scope_key,status) VALUES(901,30,NULL,'failed'),(902,30,'relay_shadow','success'),(903,30,'market_shadow','success')`); err != nil {
		t.Fatal(err)
	}
	api := API{store: h.store}
	latest, err := api.latestRunSummary(ctx, 30)
	if err != nil || asMap(t, latest)["id"] != "901" {
		t.Fatal(latest, err)
	}
}

func TestResearchBaseline(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	for _, path := range []string{"baseline", "catalog", "suite"} {
		if status, v := requestJSON(t, h.mux, "GET", researchPath+path, nil); status != 200 {
			t.Fatal(path, status, v)
		}
	}
	for _, path := range []string{"baseline?through=-1", "baseline?limit=101", "catalog?at=2999-01-01T00:00:00Z"} {
		if status, _ := requestJSON(t, h.mux, "GET", researchPath+path, nil); status != 400 {
			t.Fatal(path, status)
		}
	}
	_, err := h.store.OLTP.Exec(t.Context(), `INSERT INTO job_definition(id,code,job_type) VALUES(701,'fixture','analysis');
 INSERT INTO job_run(id,job_id,status,started_at,finished_at) VALUES(7,701,'failed','2026-01-01T01:00:00Z','2026-01-01T01:00:02Z'),(70,701,'success',NULL,NULL),(6,701,'success',NULL,NULL);
 INSERT INTO agent_run_metric(run_key,model_id,input_tokens,status,cost_amount) VALUES('job_run:7:a',1,50,'complete',1),('job_run:7:b',1,NULL,'failed',NULL),('job_run:70:a',1,100,'complete',1);
 INSERT INTO task_submission(run_id,stage,content) VALUES(7,'a','private text'),(7,'b','private text');`)
	if err != nil {
		t.Fatal(err)
	}
	status, v := requestJSON(t, h.mux, "GET", researchPath+"baseline?code=fixture&through=7", nil)
	if status != 200 || strings.Contains(marshalJSON(v), "private text") {
		t.Fatal(status, v)
	}
	root := asMap(t, v)
	runs := asSlice(t, root["runs"])
	if len(runs) != 2 {
		t.Fatal(v)
	}
	first := asMap(t, runs[0])
	arm := asMap(t, asMap(t, root["by_arm"])["fixture//nonformal"])
	if arm["complete_token_runs"] != float64(0) || arm["fully_priced_runs"] != float64(0) || arm["failed"] != float64(1) {
		t.Fatal(arm)
	}
	m := asMap(t, asSlice(t, first["metrics"])[0])
	summary := asMap(t, asMap(t, root["by_task"])["fixture"])
	if len(asSlice(t, first["receipts"])) != 2 || m["calls"] != float64(2) || m["input_tokens"] != float64(50) || m["cost"] != nil || m["missing_input"] != float64(1) || summary["elapsed_p95_ms"] != float64(2000) || summary["without_metrics"] != float64(1) || summary["failed"] != float64(1) {
		t.Fatal(v)
	}
}

func TestResearchEvaluation(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	s := research.EvaluationSuite()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if json.NewDecoder(r.Body).Decode(&req) != nil || !strings.Contains(marshalJSON(req), "submit_evaluation") {
			t.Error("missing tool")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"private completion","tool_calls":[{"id":"x","type":"function","function":{"name":"submit_evaluation","arguments":"{}"}}]}}]}`))
	}))
	defer fake.Close()
	_, err := h.store.OLTP.Exec(t.Context(), `INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(901,'fixture','openai-completions',?,'placeholder',1)`, fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.OLTP.Exec(t.Context(), `INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(901,901,'fixture',1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"score", "evaluations"} {
		if status, _ := requestJSON(t, h.mux, "POST", researchPath+path, map[string]any{"model_id": 901, "suite_hash": "old"}); status != 400 {
			t.Fatal(status)
		}
	}
	status, v := requestJSON(t, h.mux, "POST", researchPath+"evaluations", map[string]any{"model_id": 901, "suite_hash": s.SuiteHash})
	if status != 200 {
		t.Fatal(status, v)
	}
	result := asMap(t, v)
	if asMap(t, result["score"])["passed"] != false || len(asSlice(t, result["calls"])) != 3 || strings.Contains(marshalJSON(v), "private completion") || strings.Contains(marshalJSON(v), "placeholder") {
		t.Fatal(v)
	}
	status, copy := requestJSON(t, h.mux, "GET", researchPath+"evaluations/1", nil)
	if status != 200 || marshalJSON(copy) != marshalJSON(v) {
		t.Fatal(status, copy)
	}
}
