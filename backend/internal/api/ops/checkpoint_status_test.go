package ops

import (
	"net/http"
	"strings"
	"testing"
)

func TestResearchCheckpointBlocksWithOutstandingDataAndReview(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	execSQL(t, h.store, `
		UPDATE research_watermark
		SET requested=4, done=2, issue='unfinished_review', checked_at=NULL
		WHERE singleton=1;
		INSERT INTO data_job_run(job_id, job_code, status, created_at, updated_at)
		VALUES(1, 'checkpoint_running_data', 'running', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
	`)

	status, raw := requestJSON(t, h.mux, http.MethodGet, "/api/ops/research/checkpoint", nil)
	if status != http.StatusOK {
		t.Fatalf("GET checkpoint: status=%d body=%s", status, marshalJSON(raw))
	}
	out := asMap(t, raw)
	if out["can_record"] != false || out["can_switch"] != false {
		t.Fatalf("expected recording and switching blocked: %s", marshalJSON(out))
	}
	m := asMap(t, out["manifest"])
	if m["requested"] != float64(4) || m["done"] != float64(2) || m["active"] != float64(1) {
		t.Fatalf("unexpected checkpoint counts: %s", marshalJSON(m))
	}
}

func TestCheckpointDeliveryLocks(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	execSQL(t, h.store, `UPDATE research_watermark SET checked_at=CURRENT_TIMESTAMP`)
	path := researchPath + "checkpoint"
	check := func(allow bool) {
		t.Helper()
		status, v := requestJSON(t, h.mux, "GET", path, nil)
		m := asMap(t, v)
		if status != 200 || m["can_record"] != allow || strings.Contains(marshalJSON(v), "sensitive_message") {
			t.Fatal(status, v)
		}
		if !allow {
			if status, _ := requestJSON(t, h.mux, "POST", path, map[string]any{"digest": m["digest"]}); status != 409 {
				t.Fatal(status)
			}
		}
	}
	check(true)
	for _, table := range []string{"notification_delivery", "email_delivery"} {
		execSQL(t, h.store, `INSERT INTO `+table+`(status,content) VALUES('pending','sensitive_message')`)
		check(false)
		execSQL(t, h.store, `UPDATE `+table+` SET status='sending'`)
		check(false)
		execSQL(t, h.store, `UPDATE `+table+` SET status='sent'`)
		check(true)
	}
	execSQL(t, h.store, `INSERT INTO job_run(id,status,scope_key) VALUES(901,'success','chip_shadow'); INSERT INTO analysis_action_intent(run_id,status) VALUES(901,'cancelled')`)
	check(false)
}
