package ops

import (
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
	"strings"
	"testing"
	"time"
)

func TestResearchReadiness(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	ctx := t.Context()
	read := func() map[string]any {
		status, v := requestJSON(t, h.mux, "GET", researchPath+"readiness", nil)
		if status != 200 || strings.Contains(marshalJSON(v), "fixture-secret") || strings.Contains(marshalJSON(v), "private-url") {
			t.Fatal(status, v)
		}
		m := asMap(t, v)
		if m["can_switch"] != false || m["publisher"] != "legacy" {
			t.Fatal(m)
		}
		return m
	}
	read()
	exec := func(q string, args ...any) {
		if _, err := h.store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO agent(id,status) VALUES(901,'enabled');INSERT INTO agent_version(id,agent_id,version_no,model_id) VALUES(901,901,1,901);INSERT INTO llm_provider(id,provider_key,api_protocol,api_key,base_url) VALUES(901,'fixture','openai','fixture-secret','private-url');INSERT INTO llm_model(id,provider_id,model_key) VALUES(901,901,'test');INSERT INTO job_run(id,status,scope_key,formal,side_effect_policy) VALUES(901,'success','market_shadow',0,'none');INSERT INTO job_run_output(run_id) VALUES(901);`)
	m := read()
	api := API{store: h.store}
	cfg, err := llm.ResolveActiveModel(ctx, h.store, 901)
	if err != nil {
		t.Fatal(err)
	}
	admit := func() int64 { return api.ShadowAdmission(ctx, 901, 901, cfg) }
	if admit() != 0 {
		t.Fatal("untested model admitted")
	}
	if m["missing_manifests"] != float64(1) || m["shadow_write_anomalies"] != float64(1) {
		t.Fatal(m)
	}
	now := time.Now().UTC()
	report := map[string]any{"checked_at": now, "expires_at": now.Add(time.Hour), "provider_id": 901, "model_id": 901, "score": research.EvalScore{Passed: true, Model: "test", Route: "fixture", Reasoning: "false", Protocol: "openai/submit_evaluation.v1"}, "challenge": map[string]any{"digest": challengeDigest(), "protocol": challengeProtocol, "trials": []challengeTrial{{Round: 1, Initial: true, Corrected: true, Reviewed: true}, {Round: 2, Initial: true, Corrected: true, Reviewed: true}, {Round: 3, Initial: true, Corrected: true, Reviewed: true}}}}
	insert := func() {
		exec(`INSERT INTO research_evaluation(model_id,suite_hash,checked_at,report_json) VALUES(901,?,?,?)`, research.EvaluationSuite().SuiteHash, now.Format(time.RFC3339Nano), marshalJSON(report))
	}
	check := func(want string) {
		for _, v := range asSlice(t, read()["models"]) {
			x := asMap(t, v)
			if x["model_id"] == float64(901) {
				if x["status"] != want {
					t.Fatal(x, want)
				}
				return
			}
		}
		t.Fatal("missing model")
	}
	insert()
	check("diagnostic_only")
	if admit() == 0 || api.ShadowAdmission(ctx, 901, 902, cfg) != 0 {
		t.Fatal("version mismatch")
	}
	copy := *cfg
	copy.BaseURL = "changed"
	if api.ShadowAdmission(ctx, 901, 901, &copy) != 0 {
		t.Fatal("route drift")
	}
	challenge := report["challenge"]
	report["challenge"] = map[string]any{"digest": challengeDigest(), "protocol": challengeProtocol}
	insert()
	if admit() != 0 {
		t.Fatal("reading only")
	}
	report["challenge"] = challenge
	insert()
	exec(`UPDATE llm_model SET reasoning=1 WHERE id=901`)
	check("configuration_changed")
	if admit() != 0 {
		t.Fatal("reasoning changed")
	}
	exec(`UPDATE llm_model SET reasoning=0 WHERE id=901`)
	report["expires_at"] = now.Add(-time.Second)
	insert()
	check("expired")
	if admit() != 0 {
		t.Fatal("expired model admitted")
	}
}
