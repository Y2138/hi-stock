package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func openSchedulerFixture(t *testing.T) (*storage.Store, *Scheduler) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	s := New(store)
	t.Cleanup(func() {
		s.Stop()
		store.Close()
	})
	// A modest but real dependency chain: the agent task needs the datasource pull.
	s.mu.Lock()
	s.deps["agent_task"] = []dependency{{code: "data_source_task", maxAgeDays: 1}}
	s.mu.Unlock()
	return store, s
}

func waitFor(t *testing.T, value *atomic.Int32, want int32, label string) {

	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if value.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s = %d, want %d", label, value.Load(), want)
}

func seedJobs(t *testing.T, store *storage.Store, jobs ...struct{ Code, JobType string }) {
	t.Helper()
	for i, job := range jobs {
		_, err := store.OLTP.Exec(context.Background(),
			`INSERT INTO job_definition(id, code, name, job_type, enabled) VALUES (?, ?, ?, ?, 1)`,
			int64(i+1), job.Code, job.Code, job.JobType)
		if err != nil {
			t.Fatalf("seed job %s: %v", job.Code, err)
		}
	}
}

func TestPrecheckTriggersMissingDependencyAndResumes(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)

	pulls := 0
	s.Register("data_source_task", func(context.Context, int64, map[string]any) (string, error) {
		pulls++
		return "pulled", nil
	})
	var precheckStatus string
	s.Register("agent_task", func(ctx context.Context, id int64, input map[string]any) (string, error) {
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE id = ?`, id).Scan(&precheckStatus); err != nil {
			t.Errorf("read agent status: %v", err)
		}
		return "# done", nil
	})

	res, err := s.Trigger(ctx, "agent_task", map[string]any{"target_date": "2026-12-08"})
	if err != nil {
		t.Fatalf("trigger agent task: %v", err)
	}
	if res["status"] != StatusSuccess || res["run_table"] != RunTableAgent {
		t.Fatalf("unexpected agent result: %+v", res)
	}
	if pulls != 1 {
		t.Fatalf("datasource pulls = %d, want 1", pulls)
	}
	if precheckStatus != StatusRunning {
		t.Fatalf("agent run status during execution = %q, want running", precheckStatus)
	}
	var dataRuns int
	var triggeredBy int64
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(triggered_by_agent_run_id), 0) FROM data_job_run`).Scan(&dataRuns, &triggeredBy); err != nil {
		t.Fatalf("count data_job_run: %v", err)
	}
	if dataRuns != 1 || triggeredBy != int64Field(res, "run_id") {
		t.Fatalf("data_job_run rows=%d triggered_by=%d, want 1 and %v", dataRuns, triggeredBy, res["run_id"])
	}
	var agentRuns int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_run`).Scan(&agentRuns); err != nil {
		t.Fatalf("count job_run: %v", err)
	}
	if agentRuns != 1 {
		t.Fatalf("job_run rows = %d, want 1 (datasource pulls must not pollute job_run)", agentRuns)
	}
	ready, _ := s.CheckDependencies(ctx, "agent_task", "2026-12-08")
	if !ready {
		t.Fatal("dependency should be satisfied once the pull succeeded")
	}
}

func TestPrecheckReusesInFlightDependencyPull(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)
	release := make(chan struct{})
	var started atomic.Int32
	s.Register("data_source_task", func(context.Context, int64, map[string]any) (string, error) {
		started.Add(1)
		<-release
		return "pulled", nil
	})
	var executions atomic.Int32
	s.Register("agent_task", func(context.Context, int64, map[string]any) (string, error) {
		executions.Add(1)
		return "# done", nil
	})

	_, err := s.Trigger(ctx, "data_source_task", map[string]any{"target_date": "2026-12-08", "async": true})
	if err != nil {
		t.Fatalf("trigger pull: %v", err)
	}
	t.Cleanup(func() {
		// Unblock the held pull so the fixture can shut down.
		select {
		case <-release:
		default:
			close(release)
		}
	})
	waitFor(t, &started, 1, "pull start")
	joinCh := make(chan map[string]any, 1)
	go func() {
		out, joinErr := s.Trigger(ctx, "data_source_task", map[string]any{"target_date": "2026-12-08", "async": true})
		if joinErr != nil {
			out = map[string]any{"error": joinErr.Error()}
		}
		joinCh <- out
	}()
	// Let the join observe the in-flight pull before the agent path runs.
	joinLookupDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(joinLookupDeadline) {
		s.mu.Lock()
		inflight := s.dataFlights[dataFlightKey("data_source_task", "2026-12-08")] != nil
		s.mu.Unlock()
		if inflight {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.SetPrecheckTimeout(10 * time.Second)
	agentDone := make(chan map[string]any, 1)
	go func() {
		out, err := s.Trigger(ctx, "agent_task", map[string]any{"target_date": "2026-12-08"})
		if err != nil {
			t.Errorf("trigger agent: %v", err)
		}
		agentDone <- out
	}()
	// Give the agent run time to enter prechecking and wait on the shared flight.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE job_id = 2 ORDER BY id DESC LIMIT 1`).Scan(&status)
		if status == StatusPrechecking {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if started.Load() != 1 {
		t.Fatalf("pull restarted during precheck: %d starts", started.Load())
	}
	close(release)
	select {
	case out := <-agentDone:
		if out["status"] != StatusSuccess {
			t.Fatalf("agent run status = %v, want success", out["status"])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent run did not finish")
	}
	var joined map[string]any
	select {
	case joined = <-joinCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("join never returned, started=%d", started.Load())
	}
	if fault, ok := joined["error"]; ok {
		t.Fatalf("join returned an error: %v", fault)
	}
	if joined["reused"] != true || joined["job_code"] != "data_source_task" {
		t.Fatalf("expected the join to reuse the in-flight pull, got %+v", joined)
	}
	if started.Load() != 1 {
		t.Fatalf("pull started %d times, want 1 (shared with precheck)", started.Load())
	}
	if executions.Load() != 1 {
		t.Fatalf("agent executed %d times, want 1", executions.Load())
	}
}

func TestPrecheckTimeoutFailsAgentRun(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	s.SetPrecheckTimeout(150 * time.Millisecond)
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)
	block := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	s.Register("data_source_task", func(context.Context, int64, map[string]any) (string, error) {
		<-block
		return "pulled", nil
	})
	var executed atomic.Int32
	s.Register("agent_task", func(context.Context, int64, map[string]any) (string, error) {
		executed.Add(1)
		return "# done", nil
	})

	// A synchronous trigger hands the run back while it is still prechecking.
	out, err := s.Trigger(ctx, "agent_task", map[string]any{"target_date": "2026-12-08"})
	if err != nil {
		t.Fatalf("trigger should not block on the precheck: %v", err)
	}
	if out["status"] != StatusPrechecking {
		t.Fatalf("status = %v, want prechecking", out["status"])
	}
	runID := int64Field(out, "run_id")
	deadline := time.Now().Add(5 * time.Second)
	var status, logText string
	for time.Now().Before(deadline) {
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status, COALESCE(log,'') FROM job_run WHERE id = ?`, runID).Scan(&status, &logText); err != nil {
			t.Fatalf("read agent run: %v", err)
		}
		if status == StatusFailed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != StatusFailed || logText == "" {
		t.Fatalf("status=%q log=%q, want failed after the precheck timeout", status, logText)
	}
	if executed.Load() != 0 {
		t.Fatal("agent must not execute after a precheck timeout")
	}
	if !strings.Contains(logText, "precheck") {
		t.Fatalf("timeout reason should name the precheck phase: %q", logText)
	}
}

func TestPrecheckFailsWhenDependencyPullFails(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)
	s.Register("data_source_task", func(context.Context, int64, map[string]any) (string, error) {
		return "", errors.New("vendor rejected the pull")
	})
	s.Register("agent_task", func(context.Context, int64, map[string]any) (string, error) {
		t.Fatal("agent must not execute when its input pull failed")
		return "", nil
	})
	if _, err := s.Trigger(ctx, "agent_task", map[string]any{"target_date": "2026-12-08"}); !errors.Is(err, ErrPrecheckFailed) {
		t.Fatalf("expected precheck failure, got %v", err)
	}
	var agentStatus, dataStatus string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run ORDER BY id DESC LIMIT 1`).Scan(&agentStatus); err != nil {
		t.Fatal(err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM data_job_run ORDER BY id DESC LIMIT 1`).Scan(&dataStatus); err != nil {
		t.Fatal(err)
	}
	if agentStatus != StatusFailed || dataStatus != StatusFailed {
		t.Fatalf("agent=%q data=%q, want both failed", agentStatus, dataStatus)
	}
}

func TestLayeredAdmissionBoundsAgentAndDataConcurrency(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	jobs := []struct{ Code, JobType string }{
		{"data_source_a", "datasource"}, {"data_source_b", "datasource"},
		{"data_source_c", "datasource"}, {"data_source_d", "datasource"},
	}
	var agentCodes []string
	for _, code := range []string{"agent_a", "agent_b", "agent_c", "agent_d", "agent_e", "agent_f", "agent_g", "agent_h"} {
		agentCodes = append(agentCodes, code)
		jobs = append(jobs, struct{ Code, JobType string }{code, "analysis"})
	}
	seedJobs(t, store, jobs...)

	probe := func(peak, current *atomic.Int32, delay time.Duration, onDone func()) JobHandler {
		return func(context.Context, int64, map[string]any) (string, error) {
			n := current.Add(1)
			defer func() {
				current.Add(-1)
				if onDone != nil {
					onDone()
				}
			}()
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(delay)
			return "ok", nil
		}
	}

	var dataCurrent, dataPeak, agentCurrent, agentPeak atomic.Int32
	for _, code := range []string{"data_source_a", "data_source_b", "data_source_c", "data_source_d"} {
		s.Register(code, probe(&dataPeak, &dataCurrent, 60*time.Millisecond, nil))
	}
	var agentDone sync.WaitGroup
	agentDone.Add(len(agentCodes))
	for _, code := range agentCodes {
		s.Register(code, probe(&agentPeak, &agentCurrent, 60*time.Millisecond, agentDone.Done))
	}
	s.mu.Lock()
	for _, code := range agentCodes {
		delete(s.deps, code)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, code := range []string{"data_source_a", "data_source_b", "data_source_c", "data_source_d"} {
		wg.Add(1)
		go func(code string) {
			defer wg.Done()
			if _, err := s.Trigger(ctx, code, map[string]any{"target_date": "2026-12-08", "async": true}); err != nil {
				t.Errorf("trigger %s: %v", code, err)
			}
		}(code)
	}
	// Agent triggers arrive asynchronously as well: the ceiling must hold even
	// when several of them are admitted back to back.
	var triggers sync.WaitGroup
	for _, code := range agentCodes {
		triggers.Add(1)
		go func(code string) {
			defer triggers.Done()
			if _, err := s.Trigger(ctx, code, map[string]any{"target_date": "2026-12-08", "async": true}); err != nil {
				t.Errorf("trigger %s: %v", code, err)
			}
		}(code)
	}
	triggers.Wait()
	wg.Wait()
	agentDone.Wait()
	s.wg.Wait()

	if dataPeak.Load() > maxDataConcurrency {
		t.Fatalf("data concurrency peaked at %d, limit %d", dataPeak.Load(), maxDataConcurrency)
	}
	if agentPeak.Load() > maxAgentConcurrency {
		t.Fatalf("agent concurrency peaked at %d, limit %d", agentPeak.Load(), maxAgentConcurrency)
	}
	if dataPeak.Load() < 2 {
		t.Fatalf("data layer never ran concurrently (peak %d)", dataPeak.Load())
	}
	if agentPeak.Load() < 2 {
		t.Fatalf("agent layer never ran concurrently (peak %d)", agentPeak.Load())
	}
}

func TestRecoverStaleRunsCoversBothRunTables(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)
	exec := func(query string) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, query); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	exec(`INSERT INTO job_run(job_id, status, created_at) VALUES (2, 'prechecking', '2026-12-09T00:00:00Z')`)
	exec(`INSERT INTO job_run(job_id, status, created_at) VALUES (2, 'running', '2026-12-09T00:00:00Z')`)
	exec(`INSERT INTO data_job_run(job_id, job_code, status, created_at, updated_at) VALUES (1, 'data_source_task', 'running', '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z')`)
	if recovered := s.RecoverStaleRuns(ctx); recovered != 3 {
		t.Fatalf("recovered = %d, want 3", recovered)
	}
	var open int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM job_run WHERE status IN ('prechecking','running')) + (SELECT COUNT(*) FROM data_job_run WHERE status = 'running')`).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Fatalf("%d stale run(s) left in flight", open)
	}
}

func TestPrecheckSyncGraceHandoffKeepsRunActive(t *testing.T) {
	store, s := openSchedulerFixture(t)
	ctx := context.Background()
	s.SetPrecheckTimeout(10 * time.Second)
	seedJobs(t, store,
		struct{ Code, JobType string }{"data_source_task", "datasource"},
		struct{ Code, JobType string }{"agent_task", "analysis"},
	)

	releasePull := make(chan struct{})
	s.Register("data_source_task", func(context.Context, int64, map[string]any) (string, error) {
		<-releasePull
		return "pulled", nil
	})
	var seenStatus atomic.Value
	s.Register("agent_task", func(ctx context.Context, runID int64, _ map[string]any) (string, error) {
		var st string
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE id = ?`, runID).Scan(&st); err != nil {
			return "", err
		}
		seenStatus.Store(st)
		if st != StatusRunning {
			return "", errors.New("RUN_NOT_ACTIVE")
		}
		return "# ok", nil
	})

	// Synchronous trigger hands off to background after syncPrecheckGrace without failing the run.
	out, err := s.Trigger(ctx, "agent_task", map[string]any{"target_date": "2026-12-11"})
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if out["status"] != StatusPrechecking {
		t.Fatalf("status = %v, want %q", out["status"], StatusPrechecking)
	}
	runID := int64Field(out, "run_id")

	// Release the dependency pull after the grace period has elapsed.
	close(releasePull)

	deadline := time.Now().Add(5 * time.Second)
	var finalStatus, logText string
	for time.Now().Before(deadline) {
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status, COALESCE(log,'') FROM job_run WHERE id = ?`, runID).Scan(&finalStatus, &logText); err != nil {
			t.Fatalf("read agent run: %v", err)
		}
		if finalStatus == StatusSuccess || finalStatus == StatusFailed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalStatus != StatusSuccess {
		t.Fatalf("final status=%q log=%q, want %q", finalStatus, logText, StatusSuccess)
	}
	if got, _ := seenStatus.Load().(string); got != StatusRunning {
		t.Fatalf("handler saw status=%q, want %q", got, StatusRunning)
	}
	var falsePrecheckFailures int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_timeline_event WHERE run_id = ? AND stage = 'precheck' AND status = 'failed'`, runID).Scan(&falsePrecheckFailures); err != nil {
		t.Fatalf("count precheck failures: %v", err)
	}
	if falsePrecheckFailures != 0 {
		t.Fatalf("found %d false precheck failed timeline events, want 0", falsePrecheckFailures)
	}
}
