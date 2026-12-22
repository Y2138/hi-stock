package workbench

import "testing"

func TestMarketPartialReceiptPreview(t *testing.T) {
	h := newHarness(t)
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES(900,'market_preopen_adjust')`,
		`INSERT INTO job_run(id,job_id,target_date,session_phase,formal,status,pipeline_protocol,run_snapshot) VALUES(901,900,'2026-12-17','preopen',1,'partial','analysis_pipeline.tool_evidence.v1','{"agents":[{"agent_id":1,"branch_id":"1","model_id":3,"agent_version_id":2}]}')`,
		`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content,received_at) VALUES
 (901,'market_preopen_adjust','1','market_conclusion','submission.v1',1,1,2,3,'{"index_code":"000001.SH","scenarios":[{},{},{}],"judgement":{"outlook":"震荡"}}','2026-12-17T01:06:00Z'),
 (901,'market_preopen_adjust','1','market_conclusion','submission.v1',2,1,9,3,'{"index_code":"000300.SH","scenarios":[{},{},{}]}','2026-12-17T01:06:00Z')`,
	} {
		if _, err := h.store.OLTP.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	d := h.get(t, "/api/workbench/analysis/market/runs/901").(map[string]any)
	if d["unpublished"] != true || d["run"].(map[string]any)["formal"] != false {
		t.Fatal(d)
	}
	items := d["conclusion"].(map[string]any)["indices"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["index_code"] != "000001.SH" {
		t.Fatal(items)
	}
	tl := h.get(t, "/api/workbench/analysis/market/timeline?date=2026-12-17").(map[string]any)
	if tl["default_run_id"] != nil {
		t.Fatal(tl)
	}
}
