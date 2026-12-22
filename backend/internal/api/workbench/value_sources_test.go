package workbench

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestValueSourcesLifecycle(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	db := h.store.OLTP
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(831,'workbench_value_research')`)
	add := func(id, agent int, day, role string, formal bool) {
		t.Helper()
		trigger := "manual"
		if formal {
			trigger = "cron"
		}
		artifacts := fmt.Sprintf(`[{"kind":"value_branch","status":"completed","preset":"流派%d","agent_id":%d,"agent_version_id":%d,"conclusions":[{"code":"600001.SH","name":"甲","role":%q,"status":"pending","hypothesis":"修复","counterexample":"应收恶化","watch_reason":"回款改善","next_check":"季报","reason":"数据"}]}]`, agent, agent, id, role)
		exec(`INSERT INTO job_run(id,job_id,target_date,started_at,trigger_kind,status,scope_key,pipeline_protocol,formal,side_effect_policy,run_snapshot,artifacts) VALUES(?,831,?,?,?,'partial','global',?,?,'none','{"value_protocol":"value.v2"}',?)`, id, day, day+"T10:00:00+08:00", trigger, evidenceSchema, formal, artifacts)
	}
	list := func() []valueSource {
		t.Helper()
		w := Workbench{store: h.store}
		got, err := w.valueSources(ctx, db.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	add(901, 15, "2025-01-02", "watch", false)
	add(902, 15, "2025-01-03", "watch", false)
	exec(`UPDATE job_run SET artifacts=json_set(artifacts,'$[0].cutoff_at',started_at,'$[0].conclusions[0].review_on','2025-01-05') WHERE id=902`)
	add(903, 16, "2025-01-03", "watch", false)
	add(904, 15, "2025-01-04", "compare", false)
	exec(`UPDATE job_run SET status='failed' WHERE id=904`)
	add(905, 15, "2025-01-04", "exclude", false)
	exec(`UPDATE job_run SET evidence_replay_only=1 WHERE id=905`)
	add(906, 15, "2025-01-04", "exclude", false)
	exec(`UPDATE job_run SET run_snapshot='{"value_protocol":"value.v2","simulation":true}' WHERE id=906`)
	add(907, 15, "2025-01-04", "exclude", false)
	exec(`UPDATE job_run SET run_snapshot='{"value_protocol":"value.v1"}' WHERE id=907`)
	status, _, raw := h.do(t, "GET", "/api/workbench/value/sources", nil)
	var got struct {
		Sources []valueSource `json:"sources"`
	}
	if status != 200 || json.Unmarshal(raw, &got) != nil || len(got.Sources) != 2 {
		t.Fatal(status, string(raw))
	}
	first := got.Sources[0]
	if !first.ReviewRequired || len(first.ReviewReasons) != 1 || first.ReviewOn != "2025-01-05" || first.ReviewGap != "" || first.History[0].ReviewRequired || got.Sources[1].ReviewGap == "" || got.Sources[1].ReviewRequired {
		t.Fatal(got.Sources)
	}
	if first.RunID != "902" || first.Eligible || !first.Active || len(first.History) != 2 || first.History[1].RunID != "901" || first.PreviousRevision != "901" || first.History[1].SourceRef != first.SourceRef {
		t.Fatal(first)
	}
	add(908, 15, "2025-01-05", "watch", true)
	add(909, 15, "2025-01-05", "compare", false)
	sources := list()
	if len(sources) != 3 || sources[0].Active || !sources[1].Active || !sources[2].Formal || !sources[2].Active {
		t.Fatal(sources)
	}
	exec(`INSERT INTO workbench_pool_entry(pool,instrument_code,source_ref,entry_origin,status,updated_at) VALUES('attention','600001.SH',?,'value_confirmed','invalidated','2025-01-06T11:00:00+08:00')`, sources[2].SourceRef)
	add(910, 15, "2025-01-06", "watch", true)
	add(911, 15, "2025-01-07", "watch", true)
	sources = list()
	if len(sources) != 4 || sources[2].Active || sources[3].SourceRef == sources[2].SourceRef || !sources[3].Active || sources[3].PreviousRevision != "" {
		t.Fatal(sources)
	}
}
