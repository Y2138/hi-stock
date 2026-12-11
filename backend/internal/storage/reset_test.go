package storage

import (
	"context"
	"testing"
)

func TestResetTaskRunsClearsRunsAndRestartsNumbering(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO job_definition(id, code, name) VALUES (1, 'agent_task', 'Agent Task')`)
	exec(`INSERT INTO job_definition(id, code, name) VALUES (2, 'data_task', 'Data Task')`)
	for i := 0; i < 3; i++ {
		exec(`INSERT INTO job_run(job_id, target_date, status, created_at) VALUES (1, '2026-12-08', 'success', '2026-12-08T00:00:00Z')`)
	}
	for i := 0; i < 2; i++ {
		exec(`INSERT INTO data_job_run(job_id, job_code, target_date, created_at, updated_at) VALUES (2, 'data_task', '2026-12-08', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z')`)
	}
	exec(`INSERT INTO job_run_output(job_id, run_id, output_type, target_date, markdown, created_at) VALUES (1, 1, 'markdown', '2026-12-08', '#', '2026-12-08T00:00:00Z')`)
	exec(`INSERT INTO run_timeline_event(run_id, seq, kind, occurred_at) VALUES (1, 1, 'lifecycle', '2026-12-08T00:00:00Z')`)
	exec(`INSERT INTO data_readiness(target_date, scope, ready, published_at) VALUES ('2026-12-08', 'facts', 1, '2026-12-08T00:00:00Z')`)
	exec(`INSERT INTO task_submission(run_id, task_code, branch_id, stage, schema_version, version_no, content, received_at) VALUES (1, 'agent_task', 'main', 'stage', 'v1', 1, '{}', '2026-12-08T00:00:00Z')`)
	// Business data outside the run tables must survive the reset.
	exec(`INSERT INTO market_instrument(code, name, kind) VALUES ('600000.SH', '浦发银行', 'stock')`)

	cleared, err := store.ResetTaskRuns(ctx)
	if err != nil {
		t.Fatalf("ResetTaskRuns: %v", err)
	}
	wantCleared := map[string]int64{
		"job_run": 3, "data_job_run": 2, "job_run_output": 1,
		"run_timeline_event": 1, "data_readiness": 1, "task_submission": 1,
	}
	for table, want := range wantCleared {
		if got := cleared[table]; got != want {
			t.Fatalf("cleared[%s] = %d, want %d", table, got, want)
		}
	}
	for _, table := range TaskRunTableResetOrder {
		var count int
		if err := store.OLTP.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s still has %d row(s) after reset", table, count)
		}
	}
	var definitions int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_definition`).Scan(&definitions); err != nil {
		t.Fatalf("count job_definition: %v", err)
	}
	if definitions != 2 {
		t.Fatalf("job_definition rows = %d after reset, want 2", definitions)
	}
	var instruments int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM market_instrument`).Scan(&instruments); err != nil {
		t.Fatalf("count market_instrument: %v", err)
	}
	if instruments != 1 {
		t.Fatalf("market_instrument rows = %d after reset, want 1", instruments)
	}
	var pending []string
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT name FROM scheduler_sequence_next WHERE next_id = 1 ORDER BY name`)
	if err != nil {
		t.Fatalf("read scheduler_sequence_next: %v", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan scheduler_sequence_next: %v", err)
		}
		pending = append(pending, name)
	}
	rows.Close()
	if len(pending) != 2 || pending[0] != "data_job_run" || pending[1] != "job_run" {
		t.Fatalf("scheduler_sequence_next after reset = %v, want both run tables at 1", pending)
	}

	// New runs restart at #1 for both streams.
	for _, table := range TaskRunSequenceTables {
		next, err := store.NextRunID(ctx, table)
		if err != nil {
			t.Fatalf("NextRunID(%s): %v", table, err)
		}
		if next != 1 {
			t.Fatalf("NextRunID(%s) after reset = %d, want 1", table, next)
		}
	}
	exec(`INSERT INTO job_run(id, job_id, target_date, status, created_at) VALUES (1, 1, '2026-12-09', 'running', '2026-12-09T00:00:00Z')`)
	exec(`INSERT INTO data_job_run(job_id, job_code, target_date, created_at, updated_at) VALUES (2, 'data_task', '2026-12-09', '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z')`)
	var runID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM job_run`).Scan(&runID); err != nil {
		t.Fatalf("read new job_run id: %v", err)
	}
	if runID != 1 {
		t.Fatalf("first job_run after reset = #%d, want #1", runID)
	}
	var dataRunID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM data_job_run`).Scan(&dataRunID); err != nil {
		t.Fatalf("read new data_job_run id: %v", err)
	}
	if dataRunID != 1 {
		t.Fatalf("first data_job_run after reset = #%d, want #1", dataRunID)
	}
	if err := store.UseRunSequence(ctx, "job_run"); err != nil {
		t.Fatalf("UseRunSequence: %v", err)
	}
	if next, err := store.NextRunID(ctx, "job_run"); err != nil || next != 0 {
		t.Fatalf("NextRunID after UseRunSequence = %d (err %v), want 0", next, err)
	}
}
