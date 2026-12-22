package workbench

import (
	"context"
	"testing"
)

func TestSectorProgressOnlyCompletedFrozenBranches(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	id, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析", JobType: "analysis", TargetDate: "2026-12-14",
		TriggerKind: "manual", SessionPhase: "intraday", Status: "running", PipelineProtocol: evidenceSchema, AttemptCount: 2,
		RunSnapshot: map[string]any{"agents": []any{
			map[string]any{"branch_id": "agent:2", "agent_id": 2, "agent_version_id": 20, "model_id": 3},
			map[string]any{"branch_id": "agent:3", "agent_id": 3, "agent_version_id": 30, "model_id": 3},
		}, "sector_runtime": map[string]any{"gaps": []string{"缺消息"}}},
		Artifacts: []any{map[string]any{"kind": branchArtifactKind, "slots": map[string]any{"30": map[string]any{"status": "success"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt := func(agent, model, version int64, stage, raw string) {
		t.Helper()
		if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content,received_at)
			VALUES (?,'workbench_sector_analysis',?,?,'v1',?,?,?,?,?,?)`, id, "agent:"+strconvFormat(agent), stage, version, agent, agent*10, model, raw, nowISO(w.now())); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/workbench/analysis/sector/runs/" + strconvFormat(id)
	receipt(2, 3, 1, "sector_candidates", `{"candidates":[{"code":"600000.SH"}]}`)
	receipt(2, 3, 2, "sector_candidates", `{"candidates":[{"code":"600001.SH"}]}`)
	receipt(3, 4, 1, "sector_complete", `{"empty_reason":"其他模型"}`)
	if view := h.get(t, path); len(arrayValue(t, mapValue(t, view, "branches"))) != 0 || len(arrayValue(t, mapValue(t, view, "candidates"))) != 0 {
		t.Fatalf("draft or mismatched identity visible: %v", view)
	}
	receipt(2, 3, 1, "sector_complete", `{"candidates_count":1}`)
	view := h.get(t, path)
	branches := arrayValue(t, mapValue(t, view, "branches"))
	picks := arrayValue(t, mapValue(t, view, "candidates"))
	if len(branches) != 1 || mapValue(t, branches[0], "completed") != true || mapValue(t, branches[0], "read_only") != true || len(picks) != 1 || mapValue(t, picks[0], "instrument_code") != "600001.SH" || len(arrayValue(t, mapValue(t, view, "gaps"))) != 1 {
		t.Fatalf("wrong completed preview: %v", view)
	}
	receipt(3, 3, 2, "sector_complete", `{"empty_reason":"没有合适标的"}`)
	branches = arrayValue(t, mapValue(t, h.get(t, path), "branches"))
	if len(branches) != 2 || mapValue(t, branches[1], "empty_reason") != "没有合适标的" {
		t.Fatalf("missing empty result: %v", branches)
	}
	var n int
	if err := h.store.OLTP.Reader.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM analysis_run_index WHERE run_id=?) + (SELECT count(*) FROM sector_analysis_result WHERE run_id=?) + (SELECT count(*) FROM workbench_pool_entry WHERE adopted_from_run_id=?)`, id, id, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("preview published or adopted: %d %v", n, err)
	}
}
