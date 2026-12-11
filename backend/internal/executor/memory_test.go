package executor

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/storage"
)

func TestMemoryCleanupLegacyRecommendations(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Writer.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO system_setting(singleton, memory_policy) VALUES (1, '{"validity_days":"10.4","stale_days":5,"inject_limit":0,"pending_confirmation":true}')`)
	const body = "完全相同的测试正文"
	stored, _, err := store.Blobs.MaybeOffload(body, 1)
	if err != nil || stored == body {
		t.Fatalf("offload test content: %q %v", stored, err)
	}
	add := func(id int, status, verified, content string, refuted, pending any) {
		t.Helper()
		exec(`INSERT INTO agent_memory_artifact(id, title, status, last_verified_at, updated_at, content, refuted_by_ref, refutation_pending_ref)
		      VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, fmt.Sprint(id), status, verified, "2026-12-07 16:30:01.123456+08", content, refuted, pending)
	}
	add(1, "active", "2026-11-20T01:00:00Z", "年龄只提醒复验", nil, nil)
	add(2, "review_required", "2026-11-28T08:00:00+08:00", stored, "verified:1", "pending:ignore")
	add(3, "active", "2026-11-28T00:00:00Z", "复验阈值恰好相等", nil, nil)
	add(4, "review_required", "2026-12-03T00:00:00Z", "归档阈值恰好相等", nil, nil)
	add(5, "active", "2026-12-05T00:00:00Z", "待核反例", nil, "pending:1")
	add(6, "deprecated", "2026-11-01T00:00:00Z", "不参与", "verified:unused", nil)
	// The legacy duplicate search covers all live memories, not just the first 100.
	for id := 7; id <= 101; id++ {
		add(id, "active", "2026-12-06T00:00:00Z", fmt.Sprint(id), nil, nil)
	}
	add(102, "active", "2026-12-07T00:00:00Z", body, nil, nil)

	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	handler := memoryCleanup(store, func() time.Time { return now })
	input := map[string]any{"target_date": "2026-12-06", "simulation": true}
	md, err := handler(ctx, 1, input)
	if err != nil {
		t.Fatal(err)
	}
	_, fenced, ok := strings.Cut(md, "```json\n")
	if !ok || !strings.HasSuffix(fenced, "\n```\n") {
		t.Fatalf("missing task artifact: %s", md)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSuffix(fenced, "\n```\n")), &got); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	expected := `{
		"schema":"workbench.task_run.v1","namespace":"workbench","output_type":"task_run",
		"task_code":"workbench_memory_cleanup","target_date":"2026-12-06",
		"status":"success","gaps":[],"created_at":"2026-12-08T00:00:00.000Z",
		"policy":{"validity_days":10,"stale_days":5,"inject_limit":1,"pending_confirmation":true},
		"suggestions":[
			{"id":"2","title":"2","status":"review_required","review_ref":null,"last_verified_at":"2026-11-28T00:00:00.000000Z","updated_at":"2026-12-07T08:30:01.123456Z","reasons":["待核：超过 5 天未补证","重复：与另一条正文完全相同","反例已核实、已暂停引用，待你归档：verified:1"]},
			{"id":"5","title":"5","status":"active","review_ref":null,"last_verified_at":"2026-12-05T00:00:00.000000Z","updated_at":"2026-12-07T08:30:01.123456Z","reasons":["反例待核（未核实，仍在引用）：pending:1"]}
		],
		"reverify":[{"id":"1","title":"1","last_verified_at":"2026-11-20T01:00:00.000000Z","days_since_verified":17}],
		"auto_archived":0,"note":"本任务只生成归档建议与复验提醒，归档需用户确认"
	}`
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected legacy envelope: %s", md)
	}
	input["simulation"] = false
	if formal, err := handler(ctx, 2, input); err != nil || formal != md {
		t.Fatalf("formal recommendation differs from simulation: %v, %s", err, formal)
	}
	var altered, outputs int
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT count(*) FROM agent_memory_artifact WHERE status NOT IN ('active','review_required')`).Scan(&altered); err != nil || altered != 1 {
		t.Fatalf("executor changed memory statuses: %d %v", altered, err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run_output`).Scan(&outputs); err != nil || outputs != 0 {
		t.Fatalf("executor wrote scheduler outputs: %d %v", outputs, err)
	}
	// Missing offloaded text must fail the whole task, not emit a partial artifact.
	exec(`UPDATE agent_memory_artifact SET content = ? WHERE id = 2`, storage.BlobPrefix+strings.Repeat("a", 64))
	if output, err := handler(ctx, 3, input); err == nil || output != "" {
		t.Fatalf("corrupt text returned a result: %q %v", output, err)
	}
}

func TestMemoryCleanupReverifyLimit(t *testing.T) {
	store := maintenanceTestStore(t)
	_, err := store.OLTP.Writer.ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS
		(SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<51)
		INSERT INTO agent_memory_artifact (id,title,status,last_verified_at,updated_at,content,refuted_by_ref)
		SELECT n,n,'active','2020-01-01','2020-01-01',n,'refuted' FROM ids`)
	if err != nil {
		t.Fatal(err)
	}
	policy, suggestions, reverify, err := ops.MemoryCleanupRecommendations(t.Context(), store, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	if err != nil || policy.ValidityDays != 90 || len(suggestions) != 51 || len(reverify) != 50 || reverify[49]["id"] != "50" {
		t.Fatalf("recommendation limits/policy: %+v archive=%d reverify=%d err=%v", policy, len(suggestions), len(reverify), err)
	}
}
