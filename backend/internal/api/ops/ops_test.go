package ops

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

type testAPI struct {
	store *storage.Store
	mux   *http.ServeMux
}

func newTestAPI(t *testing.T, hooks Hooks) *testAPI {
	t.Helper()
	store, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	mux := http.NewServeMux()
	Register(mux, store, hooks)
	return &testAPI{store: store, mux: mux}
}

func TestValueResearchTrialOnly(t *testing.T) {
	const code = "workbench_value_research"
	const path = "/api/jobs/" + code
	day := time.Now().In(shanghaiLocation()).Format(time.DateOnly)
	calls := 0
	h := newTestAPI(t, Hooks{TriggerJob: func(_ context.Context, job string, input map[string]any) (any, error) {
		calls++
		if job != code || input["target_date"] != day || input["formal"] != false || input["side_effect_policy"] != "none" || input["trigger_kind"] != "manual" {
			t.Fatalf("unexpected trial %s: %v", job, input)
		}
		if (calls == 2) != (input["planned"] == true) {
			t.Fatal(input)
		}
		return map[string]any{"run_id": 1}, nil
	}})
	status, raw := requestJSON(t, h.mux, "POST", "/api/tasks/register", nil)
	requireStatus(t, status, http.StatusCreated, raw)
	_, raw = requestJSON(t, h.mux, "GET", "/api/jobs?group=realtime", nil)
	job := findByCode(t, asSlice(t, raw), code)
	if job["category"] != "value" || job["manual_only"] != true || job["enabled"] != false || job["historical_run"] != false || job["cron"] != "" {
		t.Fatal(job)
	}
	for endpoint, body := range map[string]map[string]any{"agents": {"agent_ids": []string{"7"}}, "control": {"enabled": true}, "schedule": {"cron": "* * * * *", "base_updated_at": job["updated_at"]}} {
		status, raw = requestJSON(t, h.mux, "PATCH", path+"/"+endpoint, body)
		if status != 400 && status != 409 {
			t.Fatalf("%s: %d %v", endpoint, status, raw)
		}
	}
	for _, body := range []map[string]any{{"formal": true}, {"target_date": "2000-01-01"}, {"rerun": true}, {"source_run_id": "1"}, {"agent_ids": []string{"7"}}, {"planned": "true"}, {"planned": true, "value_presets": []string{"A股-价值派"}}} {
		status, raw = requestJSON(t, h.mux, "POST", path+"/trigger", body)
		requireStatus(t, status, http.StatusBadRequest, raw)
	}
	status, raw = requestJSON(t, h.mux, "POST", path+"/trigger", map[string]any{})
	requireStatus(t, status, http.StatusAccepted, raw)
	status, raw = requestJSON(t, h.mux, "POST", path+"/trigger", map[string]any{"planned": true})
	requireStatus(t, status, http.StatusAccepted, raw)
	if calls != 2 {
		t.Fatal(calls)
	}
	execSQL(t, h.store, `INSERT INTO job_run(id, job_id, scope_key, status, formal) SELECT 123, id, 'global', 'failed', 0 FROM job_definition WHERE code='workbench_value_research'`)
	_, detail := requestJSON(t, h.mux, "GET", "/api/job-runs/123", nil)
	_, runs := requestJSON(t, h.mux, "GET", path+"/runs", nil)
	if asMap(t, detail)["can_backfill"] != false || asMap(t, asSlice(t, runs)[0])["can_backfill"] != false {
		t.Fatal(detail, runs)
	}
}

func TestRunCoverageCountsPhysicalRetriesAndPriorAttempts(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	api := &API{store: h.store}
	ctx := t.Context()
	for _, sql := range []string{`INSERT INTO run_timeline_event(run_id,branch_id,attempt,kind,payload) VALUES (96,'agent:2',1,'model','{}'),(96,'agent:2',2,'model_call','{"input_tokens":10}')`, `INSERT INTO agent_run_metric(run_key,status,input_tokens) VALUES ('job_run:96:agent:2:turn:r1:2','failed',NULL),('job_run:96:agent:2:turn:r2:2','complete',10)`} {
		if _, err := h.store.OLTP.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	got, err := api.readRunMetrics(ctx, 96)
	if err != nil {
		t.Fatal(err)
	}
	c := got["coverage"].(map[string]any)
	groups := c["by_branch"].([]map[string]any)
	if c["model_calls"] != int64(3) || c["unknown_calls"] != int64(2) || len(groups) != 2 || groups[1]["branch_id"] != "agent:2" || groups[1]["attempt"] != int64(2) || groups[1]["model_calls"] != int64(2) {
		t.Fatal(c)
	}
}

func requestJSON(t *testing.T, mux *http.ServeMux, method, path string, body any) (int, any) {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var decoded any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s returned invalid json: %v\n%s", method, path, err, rec.Body.String())
		}
	}
	return rec.Code, decoded
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected JSON object, got %T (%v)", value, value)
	}
	return object
}

func asSlice(t *testing.T, value any) []any {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("expected JSON array, got %T (%v)", value, value)
	}
	return items
}

func section(t *testing.T, object map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := object[key]
	if !ok {
		t.Fatalf("missing %q in %v", key, object)
	}
	return asMap(t, value)
}

func findByCode(t *testing.T, items []any, code string) map[string]any {
	t.Helper()
	for _, raw := range items {
		object := asMap(t, raw)
		if object["code"] == code {
			return object
		}
	}
	t.Fatalf("code %q not found in %v", code, items)
	return nil
}

func requireStatus(t *testing.T, got, want int, body any) {
	t.Helper()
	if got != want {
		t.Fatalf("status = %d, want %d, body = %v", got, want, body)
	}
}

func errorCode(t *testing.T, value any) string {
	t.Helper()
	object := asMap(t, value)
	errObj := section(t, object, "error")
	code, _ := errObj["code"].(string)
	return code
}

func execSQL(t *testing.T, store *storage.Store, query string, args ...any) sql.Result {
	t.Helper()
	result, err := store.OLTP.Writer.ExecContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
	return result
}

func insertModel(t *testing.T, store *storage.Store) {
	t.Helper()
	now := nowISO()
	execSQL(t, store,
		`INSERT INTO llm_provider
		   (id, provider_key, name, api_protocol, base_url, api_key, enabled, created_at, updated_at)
		 VALUES (1, 'test-provider', '测试厂商', 'openai', 'https://example.invalid', 'test-placeholder', 1, ?, ?)`,
		now, now,
	)
	execSQL(t, store,
		`INSERT INTO llm_model
		   (id, provider_id, model_key, name, input_modalities, reasoning, context_window, max_tokens, enabled, created_at, updated_at)
		 VALUES (1, 1, 'test-model', '测试模型', 'text', 0, 128000, 8192, 1, ?, ?)`,
		now, now,
	)
	execSQL(t, store,
		"INSERT INTO llm_setting (singleton, active_model_id, updated_at) VALUES (1, 1, ?)", now,
	)
}

func TestAgentsAndAgentTasks(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	insertModel(t, api.store)

	largePrompt := strings.Repeat("先核对目标交易日与证据，再给出结论。", 500)
	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/agents", map[string]any{
		"name": "测试研究员", "tools": []string{"market", "indicator"},
		"prompt_content": largePrompt, "model_id": "1", "change_summary": "初版",
	})
	requireStatus(t, status, http.StatusCreated, raw)
	created := asMap(t, raw)
	agentID, _ := created["id"].(string)
	if agentID == "" {
		t.Fatalf("agent id missing: %v", created)
	}
	if created["run_ready"] != true {
		t.Fatalf("created agent should be runnable: %v", created)
	}
	current := section(t, created, "current")
	if current["prompt_content"] != strings.TrimSpace(largePrompt) {
		t.Fatal("large prompt was not resolved back from the blob store")
	}
	if current["model_key"] != "test-model" {
		t.Fatalf("model_key = %v", current["model_key"])
	}
	if current["prompt_revision_no"].(float64) != 1 {
		t.Fatalf("prompt_revision_no = %v", current["prompt_revision_no"])
	}

	var storedPrompt string
	if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT r.content FROM job_prompt_revision r
		  JOIN agent_version v ON v.prompt_revision_id = r.id
		 WHERE v.agent_id = ? ORDER BY v.version_no DESC, r.revision_no DESC LIMIT 1`,
		agentID,
	).Scan(&storedPrompt); err != nil {
		t.Fatalf("read stored prompt: %v", err)
	}
	if !strings.HasPrefix(storedPrompt, storage.BlobPrefix) {
		t.Fatalf("large prompt was not offloaded: %.30s", storedPrompt)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents", nil)
	requireStatus(t, status, http.StatusOK, raw)
	// The list also carries the two built-in topic research agents seeded on open.
	if len(asSlice(t, raw)) != 1+len(storage.TopicAgentSeeds()) {
		t.Fatalf("agent list = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/"+agentID, nil)
	requireStatus(t, status, http.StatusOK, raw)
	detail := asMap(t, raw)
	if len(asSlice(t, detail["versions"])) != 1 {
		t.Fatalf("versions = %v", detail["versions"])
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/versions", map[string]any{
		"expected_version_no": 1, "tools": []string{"market", "indicator", "memory"},
		"prompt_content": "第二版流程", "model_id": "1", "change_summary": "追加指标",
	})
	requireStatus(t, status, http.StatusOK, raw)
	updated := asMap(t, raw)
	updatedCurrent := section(t, updated, "current")
	if updatedCurrent["version_no"].(float64) != 2 {
		t.Fatalf("version_no = %v", updatedCurrent["version_no"])
	}
	if len(asSlice(t, updated["versions"])) != 2 {
		t.Fatalf("versions = %v", updated["versions"])
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/versions", map[string]any{"expected_version_no": 2, "model_only": true, "model_id": "1", "tools": []string{"market"}})
	requireStatus(t, status, http.StatusBadRequest, raw)
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/versions", map[string]any{"expected_version_no": 2, "model_only": true, "model_id": "1"})
	requireStatus(t, status, http.StatusOK, raw)
	kept := section(t, asMap(t, raw), "current")
	if kept["prompt_revision_id"] != updatedCurrent["prompt_revision_id"] || len(asSlice(t, kept["tools"])) != 3 {
		t.Fatal("model change lost role or tools")
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/status", map[string]any{"status": "disabled"})
	requireStatus(t, status, http.StatusOK, raw)
	disabled := asMap(t, raw)
	if disabled["run_ready"] != false || len(asSlice(t, disabled["not_runnable_reasons"])) == 0 {
		t.Fatalf("disabled agent should not be runnable: %v", disabled)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/status", map[string]any{"status": "enabled"})
	requireStatus(t, status, http.StatusOK, raw)

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/options", nil)
	requireStatus(t, status, http.StatusOK, raw)
	options := asMap(t, raw)
	if len(asSlice(t, options["templates"])) != 7 || len(asSlice(t, options["tools"])) != 12 {
		t.Fatalf("unexpected options: %v", options)
	}
	templates := asSlice(t, options["templates"])
	if asMap(t, templates[0])["key"] != "A股-价值派" || asMap(t, templates[0])["name"] != "价值派" {
		t.Fatalf("template display name = %v", templates[0])
	}
	if asMap(t, templates[6])["name"] != "每日板块找标的" {
		t.Fatalf("generic template = %v", templates[6])
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/presets", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, raw)) != 6 {
		t.Fatalf("presets = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/presets/subagents", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	presetResult := asMap(t, raw)
	if len(asSlice(t, presetResult["created"])) != 6 {
		t.Fatalf("created presets = %v", presetResult["created"])
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/presets/subagents", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	if len(asSlice(t, asMap(t, raw)["skipped"])) != 6 {
		t.Fatalf("second preset run should skip all: %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/main/preset", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	mainResult := asMap(t, raw)
	if mainResult["created"] != true {
		t.Fatalf("main preset should be created: %v", mainResult)
	}
	mainAgent := section(t, mainResult, "agent")
	if mainAgent["is_main"] != true {
		t.Fatalf("main agent flag = %v", mainAgent["is_main"])
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/main", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["agent"] == nil {
		t.Fatalf("main agent missing: %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/"+agentID+"/main", map[string]any{})
	requireStatus(t, status, http.StatusConflict, raw)
	if errorCode(t, raw) != "AGENT_MAIN_FIXED" {
		t.Fatalf("unexpected error: %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agent-tasks", map[string]any{
		"name": "测试多 Agent 任务", "agents": []string{agentID}, "cron": "0 18 * * *", "enabled": true,
	})
	requireStatus(t, status, http.StatusCreated, raw)
	task := asMap(t, raw)
	taskID, _ := task["id"].(string)
	taskCode, _ := task["code"].(string)
	if task["run_ready"] != true {
		t.Fatalf("task should be runnable: %v", task)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agent-tasks", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, raw)) != 1 {
		t.Fatalf("agent tasks = %v", raw)
	}

	now := nowISO()
	var promptID int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO job_prompt (code, name, status, created_at, updated_at)
		 VALUES ('task_workflow_test', '任务工作流', 'active', ?, ?) RETURNING id`, now, now,
	).Scan(&promptID); err != nil {
		t.Fatalf("insert task prompt: %v", err)
	}
	var revisionID int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO job_prompt_revision
		   (prompt_id, revision_no, content, sha256, source, created_at)
		 VALUES (?, 1, '任务继承工作流', ?, 'user', ?) RETURNING id`,
		promptID, hashText("任务继承工作流"), now,
	).Scan(&revisionID); err != nil {
		t.Fatalf("insert task revision: %v", err)
	}
	execSQL(t, api.store, "UPDATE job_prompt SET current_revision_id = ? WHERE id = ?", revisionID, promptID)
	execSQL(t, api.store, "UPDATE job_definition SET prompt_id = ? WHERE id = ?", promptID, taskID)

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/"+agentID+"/task-prompts/"+taskCode, nil)
	requireStatus(t, status, http.StatusOK, raw)
	effective := section(t, asMap(t, raw), "effective")
	if effective["source"] != "inherit" {
		t.Fatalf("expected inherited workflow: %v", effective)
	}
	inheritToken, _ := effective["version_token"].(string)
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/agents/"+agentID+"/task-prompts/"+taskCode, map[string]any{
		"mode": "custom", "expected_revision_id": inheritToken,
		"content": "该 Agent 的自定义流程", "change_summary": "自定义",
	})
	requireStatus(t, status, http.StatusOK, raw)
	effective = section(t, asMap(t, raw), "effective")
	if effective["source"] != "agent" || effective["content"] != "该 Agent 的自定义流程" {
		t.Fatalf("custom workflow = %v", effective)
	}
	agentToken, _ := effective["version_token"].(string)
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/agents/"+agentID+"/task-prompts/"+taskCode, map[string]any{
		"mode": "reset_inherit", "expected_revision_id": agentToken,
	})
	requireStatus(t, status, http.StatusOK, raw)
	if section(t, asMap(t, raw), "effective")["source"] != "inherit" {
		t.Fatalf("reset did not inherit: %v", raw)
	}

	var runID int64
	artifacts := `[{"kind":"agent_branches","business_key":"` + taskCode + `:2026-12-08","slots":{"1":{"agent_id":"` + agentID + `","agent_version_id":"1","status":"success","attempts":1,"output":{"ok":true},"error":null,"updated_at":"2026-12-08T10:00:00Z"}}}]`
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, created_at)
		 VALUES (?, '2026-12-08', 'manual', 'success', 1, ?, '[]', '', ?, ?) RETURNING id`,
		taskID, artifacts, now, now,
	).Scan(&runID); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/agent-tasks/runs/%d", runID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	runView := asMap(t, raw)
	if runView["status"] != "success" || len(asSlice(t, runView["artifacts"])) != 1 {
		t.Fatalf("run detail = %v", runView)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, fmt.Sprintf("/api/agent-tasks/runs/%d/retry-failed", runID), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["reused"] != true {
		t.Fatalf("retry without failed slots should be reused: %v", raw)
	}

	hookMux := http.NewServeMux()
	Register(hookMux, api.store, Hooks{
		RunAgentTask: func(ctx context.Context, taskID int64, date string, force bool) (any, error) {
			return map[string]any{"run_id": "99", "task_id": idString(taskID), "status": "running", "date": date, "force": force}, nil
		},
		RetryAgentTask: func(ctx context.Context, id int64) (any, error) {
			return map[string]any{"run_id": idString(id)}, nil
		},
	})
	status, raw = requestJSON(t, hookMux, http.MethodPost, "/api/agent-tasks/"+taskID+"/run", map[string]any{"date": "2026-12-08", "force": true})
	requireStatus(t, status, http.StatusCreated, raw)
	if data := asMap(t, raw); data["run_id"] != "99" || data["date"] != "2026-12-08" || data["force"] != true {
		t.Fatalf("run hook result = %v", raw)
	}
	status, raw = requestJSON(t, hookMux, http.MethodPost, fmt.Sprintf("/api/agent-tasks/runs/%d/retry-failed", runID), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["run_id"] != idString(runID) {
		t.Fatalf("retry hook result = %v", raw)
	}
}

func insertMemory(t *testing.T, api *testAPI, title, content, status, kind, reviewRef, lastVerified string) int64 {
	t.Helper()
	storedContent, _, err := api.store.Blobs.MaybeOffload(content, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload memory content: %v", err)
	}
	tags := `["测试"]`
	applies := marshalJSON(map[string]any{"kind": kind})
	var id int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO agent_memory_artifact
		   (title, category, summary, content, tags, scope, source_run_type, review_ref,
		    applies_to, memory_version, evidence, status, last_verified_at, created_at, updated_at)
		 VALUES (?, 'research_method', ?, ?, ?, '测试范围', 'job', ?, ?, 1, '证据引用', ?, ?, ?, ?)
		 RETURNING id`,
		title, title+" 摘要", storedContent, tags, reviewRef, applies, status,
		lastVerified, lastVerified, lastVerified,
	).Scan(&id); err != nil {
		t.Fatalf("insert memory: %v", err)
	}
	return id
}

func TestMemoryPolicyListApplicableArchive(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	now := nowISO()
	activeID := insertMemory(t, api, "大盘宽度先验", strings.Repeat("广度修复需要成交确认。", 500),
		"active", "market", "recap:1:2", now)
	insertMemory(t, api, "活跃但不注入", "没有可核来源", "active", "market", "", now)
	insertMemory(t, api, "被反例暂停", "暂停引用", "active", "market", "recap:3:4", now)
	execSQL(t, api.store, "UPDATE agent_memory_artifact SET refuted_by_ref = 'recap:3:4#x' WHERE title = '被反例暂停'")
	staleID := insertMemory(t, api, "陈旧待核", "正文相同", "review_required", "market", "recap:5:6", "2020-01-01T00:00:00Z")
	insertMemory(t, api, "重复待核", "正文相同", "review_required", "market", "recap:5:6", "2020-01-02T00:00:00Z")

	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/memory/policy", nil)
	requireStatus(t, status, http.StatusOK, raw)
	policy := asMap(t, raw)
	if policy["validity_days"].(float64) != 90 || policy["inject_limit"].(float64) != 6 {
		t.Fatalf("default policy = %v", policy)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/memory/policy", map[string]any{
		"validity_days": 60, "stale_days": 10, "inject_limit": 2,
	})
	requireStatus(t, status, http.StatusOK, raw)
	policy = asMap(t, raw)
	if policy["validity_days"].(float64) != 60 || policy["stale_days"].(float64) != 10 || policy["inject_limit"].(float64) != 2 {
		t.Fatalf("saved policy = %v", policy)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/memory?status=active&kind=market&limit=20", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, raw)) != 3 {
		t.Fatalf("memory list = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/memory/%d", activeID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	detail := asMap(t, raw)
	if detail["content"] != strings.Repeat("广度修复需要成交确认。", 500) {
		t.Fatal("memory detail did not resolve offloaded content")
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/memory/applicable?kind=market", nil)
	requireStatus(t, status, http.StatusOK, raw)
	applicable := asSlice(t, raw)
	if len(applicable) != 1 {
		t.Fatalf("applicable memories = %v", raw)
	}
	if asMap(t, applicable[0])["id"] != idString(activeID) {
		t.Fatalf("unexpected applicable memory: %v", applicable[0])
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/memory/archive-candidates?limit=20", nil)
	requireStatus(t, status, http.StatusOK, raw)
	candidates := asSlice(t, raw)
	if len(candidates) < 2 {
		t.Fatalf("archive candidates = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/memory/archive", map[string]any{
		"reason": "核实后不再适用", "items": []any{map[string]any{"id": idString(staleID)}},
	})
	requireStatus(t, status, http.StatusOK, raw)
	results := asSlice(t, asMap(t, raw)["results"])
	if asMap(t, results[0])["ok"] != true {
		t.Fatalf("archive result = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/memory/%d", staleID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["status"] != "deprecated" {
		t.Fatalf("memory was not archived: %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/memory/archive", map[string]any{
		"reason": "api_key: should-not-be-saved", "items": []any{map[string]any{"id": idString(activeID)}},
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "MEMORY_TEXT_FORBIDDEN" {
		t.Fatalf("unexpected safety error: %v", raw)
	}
}

func TestJobsRunsOutputsTimelineAndScheduler(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	now := nowISO()
	execSQL(t, api.store,
		`INSERT INTO job_definition
		   (code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
		 VALUES ('test_job', '测试作业', '0 18 * * *', 'analysis', '{}', 0, ?, ?, 0, 'global')`,
		now, now,
	)

	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/jobs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	jobs := asSlice(t, raw)
	if len(jobs) != len(allTaskSpecs) {
		t.Fatalf("jobs count = %d, want %d", len(jobs), len(allTaskSpecs))
	}
	catalogJob := findByCode(t, jobs, "workbench_sector_analysis")
	if catalogJob["registered"] != false || catalogJob["enabled"] != false {
		t.Fatalf("unregistered catalog job = %v", catalogJob)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/legacy", nil)
	requireStatus(t, status, http.StatusOK, raw)
	legacyJobs := asSlice(t, raw)
	if len(legacyJobs) != 1 {
		t.Fatalf("legacy jobs = %v", raw)
	}
	legacyJob := findByCode(t, legacyJobs, "test_job")
	if legacyJob["unsupported"] != true {
		t.Fatalf("legacy job = %v", legacyJob)
	}
	baseUpdated, _ := legacyJob["updated_at"].(string)
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/test_job/control", map[string]any{
		"enabled": true, "base_updated_at": baseUpdated,
	})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["enabled"] != true {
		t.Fatalf("control did not enable job: %v", raw)
	}
	baseUpdated, _ = asMap(t, raw)["updated_at"].(string)
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/test_job/schedule", map[string]any{
		"cron": "5 9 * * 1-5", "trading_day_only": false, "base_updated_at": baseUpdated,
	})
	requireStatus(t, status, http.StatusOK, raw)
	scheduled := asMap(t, raw)
	if scheduled["cron"] != "5 9 * * 1-5" || scheduled["trading_day_only"] != false {
		t.Fatalf("schedule update = %v", scheduled)
	}

	var jobID int64
	if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
		"SELECT id FROM job_definition WHERE code = 'test_job'",
	).Scan(&jobID); err != nil {
		t.Fatalf("read test job id: %v", err)
	}
	logText := strings.Repeat("运行日志。", 700)
	storedLog, _, err := api.store.Blobs.MaybeOffload(logText, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload log: %v", err)
	}
	snapshotText := marshalJSON(map[string]any{
		"shadow_product": false, "backfill_of": "11",
		"note": strings.Repeat("快照", 2000),
	})
	storedSnapshot, _, err := api.store.Blobs.MaybeOffload(snapshotText, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload snapshot: %v", err)
	}
	if !strings.HasPrefix(storedSnapshot, storage.BlobPrefix) {
		t.Fatal("large run_snapshot was not offloaded")
	}
	artifactsText := marshalJSON([]any{
		map[string]any{"kind": "agent_branches", "business_key": "test_job:2026-12-08", "slots": map[string]any{}},
		map[string]any{"kind": "market_facts_pack", "schema": "market_facts_pack.v1", "digest": "abc", "coverage": map[string]any{"facts": 5}},
	})
	runIDValue := execSQL(t, api.store,
		`INSERT INTO job_run
		   (job_id, target_date, trigger_kind, status, attempt_count, log, artifacts,
		    data_gaps, started_at, finished_at, created_at, scope_key, run_snapshot)
		 VALUES (?, '2026-12-08', 'manual', 'failed', 1, ?, ?, '[]', ?, ?, ?, 'global', ?)`,
		jobID, storedLog, artifactsText, now, now, now, storedSnapshot,
	)
	runID, _ := runIDValue.LastInsertId()
	shadowSnapshot := marshalJSON(map[string]any{"shadow_product": true})
	execSQL(t, api.store,
		`INSERT INTO job_run
		   (job_id, target_date, trigger_kind, status, attempt_count, data_gaps, started_at, finished_at, created_at, scope_key, run_snapshot)
		 VALUES (?, '2026-12-08', 'manual', 'success', 1, '[]', ?, ?, ?, 'global', ?)`,
		jobID, now, now, now, shadowSnapshot,
	)
	outputText := strings.Repeat("任务结论。", 800)
	storedOutput, _, err := api.store.Blobs.MaybeOffload(outputText, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload output: %v", err)
	}
	outputResult := execSQL(t, api.store,
		`INSERT INTO job_run_output
		   (job_id, run_id, output_type, target_date, markdown, sha256, status, source, created_at)
		 VALUES (?, ?, 'analysis', '2026-12-08', ?, ?, 'generated', 'agent_flow', ?)`,
		jobID, runID, storedOutput, hashText(outputText), now,
	)
	outputID, _ := outputResult.LastInsertId()
	eventPayloadText := marshalJSON(map[string]any{
		"input_tokens": 10, "output_tokens": 4,
		"note": strings.Repeat("事件负载", 2000),
	})
	storedEventPayload, _, err := api.store.Blobs.MaybeOffload(eventPayloadText, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload timeline payload: %v", err)
	}
	if !strings.HasPrefix(storedEventPayload, storage.BlobPrefix) {
		t.Fatal("large timeline payload was not offloaded")
	}
	execSQL(t, api.store,
		`INSERT INTO run_timeline_event
		   (run_id, branch_id, stage, attempt, seq, kind, name, status, duration_ms, payload, occurred_at)
		 VALUES (?, 'main', 'analysis', 1, 1, 'model', '测试调用', 'success', 120, ?, ?)`,
		runID, storedEventPayload, now,
	)
	execSQL(t, api.store,
		`INSERT INTO agent_run_metric
		   (run_key, session_id, model_id, input_tokens, output_tokens, total_ms, status, started_at, created_at)
		 VALUES (?, 1, 1, 10, 4, 120, 'success', ?, ?)`,
		fmt.Sprintf("job_run:%d:1", runID), now, now,
	)

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/legacy", nil)
	requireStatus(t, status, http.StatusOK, raw)
	legacyAfterRuns := findByCode(t, asSlice(t, raw), "test_job")
	if latest, ok := legacyAfterRuns["latest_run"].(map[string]any); !ok || latest["id"] != idString(runID) {
		t.Fatalf("latest_run should skip shadow run: %v", legacyAfterRuns["latest_run"])
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/test_job/runs?limit=10", nil)
	requireStatus(t, status, http.StatusOK, raw)
	runs := asSlice(t, raw)
	if len(runs) != 1 {
		t.Fatalf("job runs = %v", raw)
	}
	runSummary := asMap(t, runs[0])
	if runSummary["can_backfill"] != true {
		t.Fatalf("can_backfill = %v", runSummary["can_backfill"])
	}
	if log, _ := runSummary["log"].(string); !strings.HasPrefix(log, "运行日志。") {
		t.Fatal("run log was not resolved")
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/job-runs?limit=10", nil)
	requireStatus(t, status, http.StatusOK, raw)
	allRuns := asMap(t, raw)
	if len(asSlice(t, allRuns["items"])) != 1 || allRuns["next_cursor"] != nil {
		t.Fatalf("all runs = %v", allRuns)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/job-runs/%d", runID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	runDetail := asMap(t, raw)
	if runDetail["job"].(map[string]any)["code"] != "test_job" {
		t.Fatalf("run job = %v", runDetail["job"])
	}
	if runDetail["backfill_of"] != "11" {
		t.Fatalf("backfill_of = %v", runDetail["backfill_of"])
	}
	if len(asSlice(t, runDetail["outputs"])) != 1 {
		t.Fatalf("run outputs = %v", runDetail["outputs"])
	}
	pack := asMap(t, asSlice(t, runDetail["artifacts"])[1])
	if pack["frozen"] != true || pack["digest"] != "abc" {
		t.Fatalf("facts pack summary = %v", pack)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/job-runs/%d/timeline?limit=10", runID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	timeline := asMap(t, raw)
	if len(asSlice(t, timeline["events"])) != 1 {
		t.Fatalf("timeline = %v", timeline)
	}
	if section(t, timeline, "metrics")["totals"].(map[string]any)["input_tokens"].(float64) != 10 {
		t.Fatalf("timeline metrics = %v", timeline["metrics"])
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/job-outputs/%d", outputID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	output := asMap(t, raw)
	if output["markdown"] != outputText {
		t.Fatal("output markdown was not resolved")
	}
	if output["job"].(map[string]any)["code"] != "test_job" {
		t.Fatalf("output job = %v", output["job"])
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/tasks/register", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	registered := asMap(t, raw)
	if len(asSlice(t, registered["created"])) != len(scheduledTasks) {
		t.Fatalf("registered tasks = %v", registered)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	registeredJob := findByCode(t, asSlice(t, raw), "workbench_sector_analysis")
	if registeredJob["registered"] != true {
		t.Fatalf("registered catalog job = %v", registeredJob)
	}
	execSQL(t, api.store,
		`INSERT INTO job_definition
		   (code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
		 VALUES ('first_board_intraday_scan', '旧扫描', '0 9 * * *', 'analysis', '{}', 0, ?, ?, 0, 'global')`,
		now, now,
	)
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/tasks/retire", map[string]any{"scope": "retired"})
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, asMap(t, raw)["removed"])) != 1 {
		t.Fatalf("retire result = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/workbench_sector_analysis/agents", nil)
	requireStatus(t, status, http.StatusOK, raw)
	binding := asMap(t, raw)
	if binding["category"] != "sector" || len(asSlice(t, binding["agent_ids"])) != 0 {
		t.Fatalf("task binding = %v", binding)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/workbench_sector_analysis/agents", map[string]any{
		"agent_ids": []string{}, "base_updated_at": now,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)

	var promptID int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO job_prompt (code, name, status, created_at, updated_at)
		 VALUES ('test_job_prompt', '测试作业提示词', 'active', ?, ?) RETURNING id`, now, now,
	).Scan(&promptID); err != nil {
		t.Fatalf("insert job prompt: %v", err)
	}
	var revisionID int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO job_prompt_revision
		   (prompt_id, revision_no, content, sha256, source, created_at)
		 VALUES (?, 1, '作业工作流正文', ?, 'user', ?) RETURNING id`,
		promptID, hashText("作业工作流正文"), now,
	).Scan(&revisionID); err != nil {
		t.Fatalf("insert job revision: %v", err)
	}
	execSQL(t, api.store, "UPDATE job_prompt SET current_revision_id = ? WHERE id = ?", revisionID, promptID)
	execSQL(t, api.store, "UPDATE job_definition SET prompt_id = ? WHERE code = 'test_job'", promptID)
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/test_job/prompt", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["content"] != "作业工作流正文" {
		t.Fatalf("job prompt = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/test_job/prompt?detail=1", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if section(t, asMap(t, raw), "base")["content"] != "作业工作流正文" {
		t.Fatalf("job prompt detail = %v", raw)
	}

	hookMux := http.NewServeMux()
	var receivedInput map[string]any
	Register(hookMux, api.store, Hooks{
		TriggerJob: func(ctx context.Context, code string, input map[string]any) (any, error) {
			receivedInput = input
			return map[string]any{"id": "123", "status": "queued", "reused": false}, nil
		},
	})
	status, raw = requestJSON(t, hookMux, http.MethodPost, "/api/jobs/test_job/trigger", map[string]any{
		"target_date": "2026-12-08", "simulation": true, "rerun": false, "source_run_id": "12",
	})
	requireStatus(t, status, http.StatusAccepted, raw)
	if receivedInput["target_date"] != "2026-12-08" || receivedInput["simulation"] != true {
		t.Fatalf("trigger input = %v", receivedInput)
	}
}

func TestVolumeExportListAndRestoreSafety(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	ctx := context.Background()
	now := nowISO()
	// Drop the built-in topic research agents before snapshotting, so the
	// snapshot holds exactly one agent and the post-snapshot insert (plus the
	// agents every boot re-seeds) is what the restore must remove.
	for _, seed := range storage.TopicAgentSeeds() {
		if _, err := api.store.OLTP.Writer.ExecContext(ctx, `DELETE FROM agent WHERE lower(name) = lower(?)`, seed.Name); err != nil {
			t.Fatalf("remove seeded agent %s: %v", seed.Name, err)
		}
	}
	execSQL(t, api.store,
		`INSERT INTO agent (name, status, created_at, updated_at, is_main) VALUES ('快照验证', 'enabled', ?, ?, 0)`,
		now, now,
	)
	if _, err := api.store.OLAP.DB.ExecContext(ctx,
		`INSERT INTO market_instrument (id, code, name, kind) VALUES (1, '000001.SZ', '平安银行', 'stock')`,
	); err != nil {
		t.Fatalf("insert duckdb row: %v", err)
	}

	var promptID int64
	if err := api.store.OLTP.Writer.QueryRowContext(ctx, `
		INSERT INTO job_prompt (code, name, status, created_at, updated_at)
		VALUES ('test_restore_prompt', '恢复验证提示词', 'active', ?, ?) RETURNING id`, now, now,
	).Scan(&promptID); err != nil {
		t.Fatalf("insert job prompt: %v", err)
	}
	if _, err := api.store.OLTP.Writer.ExecContext(ctx, `
		INSERT INTO job_prompt_revision (prompt_id, revision_no, content, sha256, source, created_at)
		VALUES (?, 1, '恢复前后的提示词不得被种子改写', ?, 'user', ?)`,
		promptID, hashText("恢复前后的提示词不得被种子改写"), now,
	); err != nil {
		t.Fatalf("insert job prompt revision: %v", err)
	}

	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/volume/export", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	info := asMap(t, raw)
	filename, _ := info["filename"].(string)
	if !strings.HasPrefix(filename, "snapshot-") || !strings.HasSuffix(filename, ".tar.zst") {
		t.Fatalf("snapshot filename = %v", filename)
	}
	if info["size_bytes"].(float64) <= 0 || len(info["sha256"].(string)) != 64 {
		t.Fatalf("snapshot info = %v", info)
	}
	snapshotPath := filepath.Join(api.store.DataDir, "snapshots", filename)
	if _, err := os.Stat(snapshotPath); err != nil {
		t.Fatalf("snapshot file missing: %v", err)
	}
	if _, err := os.Stat(snapshotPath + ".sha256"); err != nil {
		t.Fatalf("checksum sidecar missing: %v", err)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/volume/snapshots", nil)
	requireStatus(t, status, http.StatusOK, raw)
	snapshots := asSlice(t, raw)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %v", raw)
	}
	listed := asMap(t, snapshots[0])
	if listed["filename"] != filename || listed["sha256"] != info["sha256"] {
		t.Fatalf("listed snapshot = %v", listed)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/volume/restore", map[string]any{
		"filename": filename,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "CONFIRM_REQUIRED" {
		t.Fatalf("unexpected confirm error: %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/volume/restore", map[string]any{
		"confirm": true, "filename": "../" + filename,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "BAD_REQUEST" {
		t.Fatalf("unexpected traversal error: %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/volume/restore", map[string]any{
		"confirm": true, "filename": "missing.tar.zst",
	})
	requireStatus(t, status, http.StatusNotFound, raw)

	execSQL(t, api.store,
		`INSERT INTO agent (name, status, created_at, updated_at, is_main) VALUES ('快照后新增', 'enabled', ?, ?, 0)`,
		now, now,
	)
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/volume/restore", map[string]any{
		"confirm": true, "filename": filename,
	})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["restored"] != true {
		t.Fatalf("restore result = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents", nil)
	requireStatus(t, status, http.StatusOK, raw)
	restoredAgents := map[string]bool{}
	for _, item := range asSlice(t, raw) {
		name, _ := asMap(t, item)["name"].(string)
		restoredAgents[name] = true
	}
	if !restoredAgents["快照验证"] {
		t.Fatalf("restored database lost the snapshot agent: %v", raw)
	}
	// Every open re-seeds the built-in topic research agents and their prompts,
	// so a restored database gets one copy each; none from the discarded state survives.
	var topicAgents int
	if err := api.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agent WHERE name = '主题研究员' AND status = 'enabled'`,
	).Scan(&topicAgents); err != nil {
		t.Fatalf("count topic agents: %v", err)
	}
	if topicAgents != 1 {
		t.Fatalf("built-in topic agents after restore = %d, want 1", topicAgents)
	}
	var promptRevisions int
	if err := api.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM job_prompt_revision WHERE prompt_id = ?`, promptID,
	).Scan(&promptRevisions); err != nil {
		t.Fatalf("count restored prompt revisions: %v", err)
	}
	if promptRevisions != 1 {
		t.Fatalf("restored prompt revisions = %d, want the snapshot's single revision", promptRevisions)
	}
	var restoredName string
	if err := api.store.OLAP.DB.QueryRowContext(context.Background(),
		"SELECT name FROM market_instrument WHERE id = 1",
	).Scan(&restoredName); err != nil {
		t.Fatalf("query restored duckdb: %v", err)
	}
	if restoredName != "平安银行" {
		t.Fatalf("restored duckdb name = %q", restoredName)
	}
}

func TestCronHelpers(t *testing.T) {
	times, err := nextCronTimes("5 9 * * 1-5", 3, time.Date(2026, 12, 4, 10, 0, 0, 0, shanghaiLocation()))
	if err != nil {
		t.Fatalf("nextCronTimes: %v", err)
	}
	if len(times) != 3 {
		t.Fatalf("times = %v", times)
	}
	if got := times[0].In(shanghaiLocation()).Format("2006-01-02 15:04"); got != "2026-12-07 09:05" {
		t.Fatalf("next weekday run = %s", got)
	}
	if text := describeCron("5 9 * * 1-5", true, "analysis"); !strings.Contains(text, "09:05") {
		t.Fatalf("describeCron = %q", text)
	}
	if err := assertCronDeadline("35 10 * * 1-5", "09:30", "盘前预期调整"); err == nil {
		t.Fatal("expected deadline validation error")
	}
	if !sameTimestamp("2026-12-08T10:00:00.123456Z", "2026-12-08T10:00:00.123Z") {
		t.Fatal("millisecond baselines should compare at millisecond precision")
	}
	if sameTimestamp("2026-12-08T10:00:00.123456Z", "2026-12-08T10:00:00.123999Z") {
		t.Fatal("microsecond baselines must compare exactly")
	}
}

func TestPresetUpgradeWhenDefaultModelAppears(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/agents/presets/subagents", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	first := asMap(t, raw)
	if len(asSlice(t, first["created"])) != 6 {
		t.Fatalf("initial preset creation = %v", first)
	}
	if section(t, first, "model")["id"] != nil {
		t.Fatalf("model should be absent initially: %v", first["model"])
	}

	insertModel(t, api.store)
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/presets/subagents", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	second := asMap(t, raw)
	if len(asSlice(t, second["upgraded"])) != 6 || len(asSlice(t, second["skipped"])) != 0 {
		t.Fatalf("preset upgrade = %v", second)
	}
	upgradedID := asMap(t, asSlice(t, second["upgraded"])[0])["id"].(string)
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/agents/"+upgradedID, nil)
	requireStatus(t, status, http.StatusOK, raw)
	current := section(t, asMap(t, raw), "current")
	if current["model_key"] != "test-model" || current["version_no"].(float64) != 2 {
		t.Fatalf("upgraded preset current = %v", current)
	}
}

func TestTaskAgentBindingRules(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	insertModel(t, api.store)
	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/agents", map[string]any{
		"name": "可运行子 Agent", "tools": []string{"market", "board"},
		"prompt_content": "研究流程", "model_id": "1",
	})
	requireStatus(t, status, http.StatusCreated, raw)
	agentID := asMap(t, raw)["id"].(string)

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/agents/main/preset", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	mainID := section(t, asMap(t, raw), "agent")["id"].(string)

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/tasks/register", map[string]any{})
	requireStatus(t, status, http.StatusCreated, raw)
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	catalog := asSlice(t, raw)
	sectorBase := findByCode(t, catalog, "workbench_sector_analysis")["updated_at"].(string)
	marketBase := findByCode(t, catalog, "market_news_preopen")["updated_at"].(string)
	dataBase := findByCode(t, catalog, "data_market_catalog")["updated_at"].(string)
	// workbench_pool_review is now manual-only and never gets a cron definition,
	// so an owner-resolved task is exercised through workbench_watch_research.
	if entry := findByCode(t, catalog, "workbench_watch_research"); entry["id"] == nil {
		t.Fatalf("watch research should be registered, got %v", entry)
	}
	ownerBase := findByCode(t, catalog, "workbench_watch_research")["updated_at"].(string)
	if _, err := api.store.OLTP.Exec(t.Context(), `UPDATE job_definition SET config=json_set(COALESCE(config,'{}'),'$.sector_limits',json('{"2":{"boards":3,"stocks":2}}')) WHERE code='workbench_sector_analysis'`); err != nil {
		t.Fatal(err)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/workbench_sector_analysis/agents", map[string]any{
		"agent_ids": []string{agentID}, "base_updated_at": sectorBase,
	})
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, asMap(t, raw)["agent_ids"])) != 1 {
		t.Fatalf("sector binding = %v", raw)
	}
	var boards int
	if err := api.store.OLTP.Reader.QueryRow(`SELECT json_extract(config,'$.sector_limits."2".boards') FROM job_definition WHERE code='workbench_sector_analysis'`).Scan(&boards); err != nil || boards != 3 {
		t.Fatalf("binding lost sector limits: boards=%d err=%v", boards, err)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/workbench_sector_analysis/agents", map[string]any{
		"agent_ids": []string{}, "base_updated_at": findJobUpdatedAt(t, api, "workbench_sector_analysis"),
	})
	requireStatus(t, status, http.StatusBadRequest, raw)

	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/market_news_preopen/agents", map[string]any{
		"agent_ids": []string{agentID}, "base_updated_at": marketBase,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "MARKET_AGENT_MUST_BE_MAIN" {
		t.Fatalf("market binding error = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/market_news_preopen/agents", map[string]any{
		"agent_ids": []string{mainID}, "base_updated_at": marketBase,
	})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["main_agent_id"] != mainID {
		t.Fatalf("market binding = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/data_market_catalog/agents", map[string]any{
		"agent_ids": []string{agentID}, "base_updated_at": dataBase,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "AGENT_BINDING_NOT_APPLICABLE" {
		t.Fatalf("data binding error = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPatch, "/api/jobs/workbench_watch_research/agents", map[string]any{
		"agent_ids": []string{agentID}, "base_updated_at": ownerBase,
	})
	requireStatus(t, status, http.StatusBadRequest, raw)
	if errorCode(t, raw) != "AGENT_BINDING_BY_OWNER" {
		t.Fatalf("owner binding error = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/jobs/workbench_watch_research/prompt?detail=1", nil)
	requireStatus(t, status, http.StatusOK, raw)
	promptDetail := asMap(t, raw)
	if promptDetail["base"] != nil {
		t.Fatalf("owner task base should be null: %v", promptDetail["base"])
	}
	// Two agents created here plus the built-in topic research agents seeded on open.
	if want := 2 + len(storage.TopicAgentSeeds()); len(asSlice(t, promptDetail["agents"])) != want {
		t.Fatalf("owner prompt should list all %d enabled agents: %v", want, promptDetail["agents"])
	}
}

func findJobUpdatedAt(t *testing.T, api *testAPI, code string) string {
	t.Helper()
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/jobs", nil)
	requireStatus(t, status, http.StatusOK, raw)
	value := findByCode(t, asSlice(t, raw), code)["updated_at"]
	text, ok := value.(string)
	if !ok || text == "" {
		t.Fatalf("updated_at for %s = %v", code, value)
	}
	return text
}

func TestJobRunTimelineSessionSteps(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	now := nowISO()
	execSQL(t, api.store,
		`INSERT INTO job_definition (id, code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
		 VALUES (99, 'workbench_sector_analysis', '板块分析', '0 18 * * 1-5', 'analysis', '{}', 1, ?, ?, 1, 'global')`,
		now, now,
	)
	execSQL(t, api.store,
		`INSERT INTO job_run (id, job_id, status, target_date, attempt_count, created_at)
		 VALUES (501, 99, 'success', '2026-12-25', 1, ?),
		        (502, 99, 'success', '2026-12-25', 1, ?)`,
		now, now,
	)
	execSQL(t, api.store,
		`INSERT INTO agent_run_metric (id, run_key, status, input_tokens, output_tokens, total_ms, created_at)
		 VALUES (1, 'job_run:501:agent:4:turn:T1:1', 'complete', 12000, 600, 3200, ?),
		        (2, 'job_run:501:sector:review:turn:T2:1', 'complete', 8000, 900, 2100, ?)`,
		now, now,
	)
	execSQL(t, api.store,
		`INSERT INTO agent_tool_metric (run_metric_id, tool_call_id, tool_name, sequence_no, duration_ms, status, args_bytes, result_bytes, started_at, finished_at)
		 VALUES (1, 'c1', 'read_board_members', 1, 15, 'success', 40, 8192, ?, ?),
		        (1, 'c2', 'read_sector_history', 2, 1, 'failed', 64, 210, ?, ?),
		        (2, 'c1', 'submit_sector_review', 1, 5, 'success', 1200, 128, ?, ?)`,
		now, now, now, now, now, now,
	)
	execSQL(t, api.store,
		`INSERT INTO agent_tool_evidence (run_id, branch_id, tool_name, tool_version, request_hash, request_json, gaps_json, attempt, created_at)
		 VALUES (501, 'agent:4', 'read_board_members', 'v1', 'h1', '{"board_code":"884153.TI"}', '["样本仅覆盖部分成分"]', 1, ?)`,
		now,
	)

	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/job-runs/501/timeline", nil)
	requireStatus(t, status, http.StatusOK, raw)
	body := asMap(t, raw)

	steps := asSlice(t, body["session_steps"])
	if len(steps) != 2 {
		t.Fatalf("session_steps count = %d, want 2: %v", len(steps), steps)
	}
	firstBranch := asMap(t, steps[0])
	if firstBranch["branch_id"] != "agent:4" {
		t.Fatalf("first branch = %v", firstBranch["branch_id"])
	}
	firstTurn := asMap(t, asSlice(t, firstBranch["turns"])[0])
	tools := asSlice(t, firstTurn["tools"])
	if len(tools) != 2 {
		t.Fatalf("agent:4 turn 1 tools = %v", tools)
	}
	okTool := asMap(t, tools[0])
	if okTool["tool_name"] != "read_board_members" || okTool["request_preview"] != `{"board_code":"884153.TI"}` || len(asSlice(t, okTool["gaps"])) != 1 {
		t.Fatalf("unexpected success tool summary: %v", okTool)
	}
	failTool := asMap(t, tools[1])
	if failTool["status"] != "failed" || failTool["request_preview"] != nil {
		t.Fatalf("unexpected failed tool summary: %v", failTool)
	}
	metricTools := asSlice(t, section(t, body, "metrics")["tools"])
	if len(metricTools) != 3 {
		t.Fatalf("metrics.tools = %v", metricTools)
	}

	// Older runs without agent_run_metric return empty session_steps cleanly.
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/job-runs/502/timeline", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, asMap(t, raw)["session_steps"])) != 0 {
		t.Fatalf("expected empty session_steps for run 502: %v", raw)
	}
}
