package ops

import (
	"net/http"
	"testing"
)

func TestJobsGroupFilterAndTaskGroups(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/jobs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	all := asSlice(t, raw)
	groups := map[string]int{}
	for _, item := range all {
		view := asMap(t, item)
		group, _ := view["task_group"].(string)
		if group == "" {
			t.Fatalf("job %v has no task_group", view["code"])
		}
		groups[group]++
	}
	for _, want := range []string{"scheduled", "realtime", "data", "ops"} {
		if groups[want] == 0 {
			t.Fatalf("group %q is empty: %v", want, groups)
		}
	}
	for _, code := range []string{"realtime_market_analysis", "realtime_sector_analysis", "workbench_pool_review", "workbench_watch_research", "workbench_experience_distill"} {
		if got := findByCode(t, all, code)["task_group"]; got != "realtime" {
			t.Fatalf("%s task_group = %v, want realtime", code, got)
		}
	}
	for code := range map[string]struct{}{"workbench_pool_review": {}, "workbench_watch_research": {}, "workbench_experience_distill": {}} {
		view := findByCode(t, all, code)
		if cron, _ := view["cron"].(string); cron != "" {
			t.Fatalf("%s still exposes a cron: %v", code, view["cron"])
		}
	}

	for group, wantCount := range map[string]int{"realtime": len(realtimeTasks), "data": groups["data"], "scheduled": groups["scheduled"]} {
		status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs?group="+group, nil)
		requireStatus(t, status, http.StatusOK, raw)
		items := asSlice(t, raw)
		if len(items) != wantCount {
			t.Fatalf("group %s returned %d jobs, want %d", group, len(items), wantCount)
		}
		for _, item := range items {
			if got := asMap(t, item)["task_group"]; got != group {
				t.Fatalf("group %s returned %v", group, got)
			}
		}
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs?group=bogus", nil)
	requireStatus(t, status, http.StatusBadRequest, raw)
}

func TestDataJobRunsAPIAndRunRouting(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	execSQL(t, api.store, `
		INSERT INTO job_definition(id, code, name, cron, job_type, enabled)
		VALUES (11, 'data_fixture', '数据夹具', '10 7 * * 1-5', 'datasource', 1)`)
	execSQL(t, api.store, `
		INSERT INTO job_definition(id, code, name, cron, job_type, enabled)
		VALUES (12, 'agent_fixture', 'Agent 夹具', '45 17 * * 1-5', 'analysis', 1)`)
	for i := 0; i < 3; i++ {
		execSQL(t, api.store, `
			INSERT INTO data_job_run(job_id, job_code, target_date, trigger_kind, status, attempt_count, created_at, updated_at)
			VALUES (11, 'data_fixture', '2026-12-08', 'scheduled', 'success', 1, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z')`)
	}
	execSQL(t, api.store, `
		INSERT INTO data_job_run(job_id, job_code, target_date, trigger_kind, status, attempt_count, triggered_by_agent_run_id, created_at, updated_at)
		VALUES (11, 'data_fixture', '2026-12-09', 'dependency', 'failed', 1, 7, '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z')`)
	execSQL(t, api.store, `
		INSERT INTO job_run(job_id, target_date, trigger_kind, status, attempt_count, created_at)
		VALUES (12, '2026-12-08', 'cron', 'success', 1, '2026-12-08T00:00:00Z')`)

	// Data pulls are numbered inside data_job_run and never leak into job_run.
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/data-job-runs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	body := asMap(t, raw)
	items := asSlice(t, body["items"])
	if len(items) != 4 {
		t.Fatalf("data-job-runs returned %d rows, want 4", len(items))
	}
	first := asMap(t, items[0])
	if first["id"] != "4" || first["status"] != "failed" || first["triggered_by_agent_run_id"] != "7" {
		t.Fatalf("newest data run = %v", first)
	}
	if body["next_cursor"] != nil {
		t.Fatalf("next_cursor = %v, want nil for a short page", body["next_cursor"])
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/data-job-runs?before_id=4", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if got := len(asSlice(t, asMap(t, raw)["items"])); got != 3 {
		t.Fatalf("before_id page has %d rows, want 3", got)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/data-job-runs?before_id=0", nil)
	requireStatus(t, status, http.StatusBadRequest, raw)

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/data-job-runs/4", nil)
	requireStatus(t, status, http.StatusOK, raw)
	detail := asMap(t, raw)
	if detail["task_code"] != "data_fixture" || detail["trigger_kind"] != "dependency" {
		t.Fatalf("data run detail = %v", detail)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/data-job-runs/99", nil)
	requireStatus(t, status, http.StatusNotFound, raw)

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/job-runs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	jobRuns := asSlice(t, asMap(t, raw)["items"])
	for _, item := range jobRuns {
		if asMap(t, item)["task_code"] == "data_fixture" {
			t.Fatalf("datasource run leaked into /api/job-runs: %v", item)
		}
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/data_fixture/runs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if got := len(asSlice(t, raw)); got != 4 {
		t.Fatalf("/api/jobs/{code}/runs for datasource returned %d rows, want 4", got)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/agent_fixture/runs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if got := len(asSlice(t, raw)); got != 1 {
		t.Fatalf("/api/jobs/{code}/runs for agent returned %d rows, want 1", got)
	}
}

func TestRealtimeTasksRejectSchedules(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/tasks/register", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)

	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/realtime_market_analysis/schedule", map[string]any{
		"cron": "0 10 * * 1-5", "base_updated_at": findJobUpdatedAt(t, api, "realtime_market_analysis"),
	})
	requireStatus(t, status, http.StatusConflict, raw)
	if errorCode(t, raw) != "MANUAL_ONLY_TASK" {
		t.Fatalf("realtime schedule error = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/realtime_sector_analysis/prompt?detail=1", nil)
	requireStatus(t, status, http.StatusOK, raw)
	detail := asMap(t, raw)
	if _, ok := detail["instruction"].(string); !ok {
		t.Fatalf("realtime prompt detail missing instruction: %v", detail)
	}
}
