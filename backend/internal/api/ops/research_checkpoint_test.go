package ops

import (
	"strings"
	"testing"
)

func TestResearchCheckpoint(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	exec := func(q string) {
		if _, err := h.store.OLTP.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE research_watermark SET checked_at=CURRENT_TIMESTAMP;INSERT INTO job_definition(id,code,enabled,config,cron) VALUES(999,'paused',0,'private_value','0 7 * * *'); INSERT INTO agent_memory_artifact(id,content,status,memory_version) VALUES(999,'private_value','disabled',1)`)
	path := researchPath + "checkpoint"
	request := func(method, suffix string, v any, want int) map[string]any {
		t.Helper()
		status, out := requestJSON(t, h.mux, method, path+suffix, v)
		if status != want || strings.Contains(marshalJSON(out), "private_value") {
			t.Fatal(status, out)
		}
		return asMap(t, out)
	}
	exec(`INSERT INTO job_run(id,status) VALUES(998,'success');
 INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES('a',998,'market','2026-12-24','t','{}'),('b',998,'intraday_shadow','2026-12-24','t','{}'),('c',998,'market','2026-12-24','t','{}');
 INSERT INTO research_outcome(claim_id,revision,status,fact_version,evaluator,observed_at,body) SELECT claim_id,1,'pending','f1','eval','t','{}' FROM research_claim;
 UPDATE research_watermark SET requested=4,done=4`)
	preview := request("GET", "", nil, 200)
	if preview["recorded"] != false || preview["can_record"] != true {
		t.Fatal(preview)
	}
	digest := preview["digest"].(string)
	post := map[string]any{"digest": digest}
	for range 2 {
		m := request("POST", "", post, 200)
		if m["recorded"] != true || m["can_switch"] != false {
			t.Fatal(m)
		}
	}
	exec(`UPDATE job_definition SET enabled=1 WHERE id=999`)
	request("POST", "", post, 409)
	old := request("GET", "?digest="+digest, nil, 200)
	if old["matches_current"] != false || !strings.Contains(marshalJSON(old), `"enabled":0`) {
		t.Fatal(old)
	}
	d := asMap(t, old["continuity"])
	if d["retained"] != float64(3) || len(asSlice(t, d["reenabled_jobs"])) != 1 {
		t.Fatal(d)
	}
	exec(`UPDATE research_watermark SET requested=2,done=2;
 INSERT INTO research_outcome(claim_id,revision,status,fact_version,evaluator,observed_at,body) VALUES('a',2,'supported','f2','eval','t','{}'),('b',2,'unknown','f2','eval','t','{}');
 DELETE FROM research_outcome WHERE claim_id='c'`)
	d = asMap(t, request("GET", "?digest="+digest, nil, 200)["continuity"])
	if d["settled"] != float64(1) || d["revised_pending"] != float64(1) || d["watermark_regressed"] != true || len(asSlice(t, d["lost_or_changed"])) != 1 {
		t.Fatal(d)
	}
	exec(`UPDATE research_claim SET body='{"point_pct":4}' WHERE claim_id='a'`)
	d = asMap(t, request("GET", "?digest="+digest, nil, 200)["continuity"])
	if d["settled"] != float64(0) || len(asSlice(t, d["lost_or_changed"])) != 2 {
		t.Fatal(d)
	}
	exec(`INSERT INTO job_run(id,status) VALUES(999,'running')`)
	active := request("GET", "", nil, 200)
	request("POST", "", map[string]any{"digest": active["digest"]}, 409)
	var n int
	if err := h.store.OLTP.Reader.QueryRow("SELECT count(*) FROM research_checkpoint").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
