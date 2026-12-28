package ops

import (
	"strings"
	"testing"
)

func TestResearchCheckpointDrift(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.store.OLTP.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "sole_config_change_sentinel"
	exec(`UPDATE research_watermark SET checked_at=CURRENT_TIMESTAMP`)
	insert := func(id int, code string) {
		t.Helper()
		exec(`INSERT INTO job_definition(id,code,enabled,config,cron,updated_at) VALUES(?,?,0,?,'0 7 * * *','2026-12-24 00:00:00')`, id, code, `{"marker":"`+secret+`"}`)
	}
	insert(999, "paused_same_schedule")
	insert(1000, "paused_different")
	request := func() map[string]any {
		t.Helper()
		status, out := requestJSON(t, h.mux, "GET", researchPath+"checkpoint", nil)
		raw := marshalJSON(out)
		if status != 200 || strings.Contains(raw, secret) || strings.Contains(raw, "config") {
			t.Fatal(status, raw)
		}
		digest, ok := asMap(t, out)["digest"].(string)
		if !ok || len(digest) != 64 {
			t.Fatal(raw)
		}
		return asMap(t, out)
	}
	initial := request()
	exec(`UPDATE job_definition SET config=? WHERE id=999`, `{"marker":"`+secret+`_changed"}`)
	if after := request(); after["digest"] == initial["digest"] {
		t.Fatalf("digest unchanged after config-only edit: %v", after["digest"])
	}
	configChanged := request()["digest"]
	exec(`DELETE FROM job_definition WHERE id=999`)
	if after := request(); after["digest"] == configChanged {
		t.Fatalf("removing one of two paused jobs on the same schedule did not drift: %v", after["digest"])
	}
	removed := request()
	exec(`UPDATE job_definition SET updated_at='2026-12-24 00:01:00' WHERE id=1000`)
	if after := request(); after["digest"] != removed["digest"] {
		t.Fatalf("updated_at-only edit changed digest: before=%v after=%v", removed["digest"], after["digest"])
	}
}
