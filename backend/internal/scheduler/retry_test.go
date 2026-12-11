package scheduler

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"hi-stock/backend/internal/storage"
)

func TestRetryReusesRunAndForcesReplay(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES(1,'report')`); err != nil {
		t.Fatal(err)
	}
	s := New(store)
	seen := make(chan map[string]any, 2)
	s.Register("report", func(_ context.Context, _ int64, input map[string]any) (string, error) {
		seen <- input
		if input["attempt"] == 1 {
			return "original", fmt.Errorf("failed")
		}
		var cleared bool
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT log IS NULL FROM job_run WHERE status='running'`).Scan(&cleared); err != nil || !cleared {
			t.Errorf("retry exposed prior failure log: cleared=%v err=%v", cleared, err)
		}
		return "replayed", nil
	})
	first, err := s.Trigger(ctx, "report", map[string]any{"target_date": "2026-12-03", "pipeline_protocol": "analysis_pipeline.tool_evidence.v1", "scope_key": "test", "formal": false})
	if err == nil {
		t.Fatal("expected original failure")
	}
	id := first["id"].(int64)
	retry, err := s.Retry(ctx, "report", id)
	if err != nil || retry["id"] != id {
		t.Fatalf("retry=%v err=%v", retry, err)
	}
	<-seen
	second := <-seen
	if second["replay_only"] != true || second["attempt"] != 2 || second["formal"] != false || second["scope_key"] != "test" {
		t.Fatalf("second run input %v", second)
	}
	s.Stop()
	var count, attempt, replay int
	if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),max(attempt_count),max(evidence_replay_only) FROM job_run`).Scan(&count, &attempt, &replay); err != nil || count != 1 || attempt != 2 || replay != 1 {
		t.Fatalf("count=%d attempt=%d replay=%d err=%v", count, attempt, replay, err)
	}
}

func TestCronMarketRetryKeepsFrozenRun(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(1,'market_preopen_adjust')`)
	s := New(store)
	const agents = `{"agents":[{"branch_id":"main","agent_id":1,"agent_version_id":2,"model_id":3}]}`
	const code = "market_preopen_adjust"
	seen := make(chan map[string]any, 2)
	s.Register(code, func(_ context.Context, id int64, input map[string]any) (string, error) {
		seen <- input
		if input["attempt"] == 1 {
			var protocol, phase, policy string
			if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT pipeline_protocol,session_phase,side_effect_policy FROM job_run WHERE id=?`, id).Scan(&protocol, &phase, &policy); err != nil || protocol != EvidenceProtocol || phase != "preopen" || policy != "full" {
				t.Errorf("cron claim missing evidence contract: %q %q %q %v", protocol, phase, policy, err)
			}
			return "", fmt.Errorf("model failed")
		}
		return "recovered", nil
	})
	first, err := s.Trigger(ctx, code, map[string]any{"target_date": "2026-12-09", "trigger_kind": "cron", "scheduled_for": "2026-12-09T01:05:00Z"})
	if err == nil {
		t.Fatal("expected original failure")
	}
	<-seen
	id := first["id"].(int64)
	var anchor string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT analysis_at FROM job_run WHERE id=?`, id).Scan(&anchor); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-fix Go cron claim: the protocol was omitted but the
	// executor froze the model identity and its snapshot before it failed.
	exec(`UPDATE job_run SET pipeline_protocol=NULL,session_phase=NULL,side_effect_policy=NULL,run_snapshot=? WHERE id=?`, agents, id)
	if _, err := s.Retry(ctx, code, id); !errors.Is(err, ErrRunNotRetryable) {
		t.Fatalf("accepted missing facts: %v", err)
	}
	exec(`INSERT INTO analysis_snapshot(id,run_id,domain) VALUES(1,?,'market')`, id)
	exec(`INSERT INTO analysis_snapshot_part(snapshot_id,part_key,algo_version,payload_json) VALUES(1,'market_facts','v1','{}')`)
	exec(`UPDATE job_run SET snapshot_id=1 WHERE id=?`, id)
	res, err := s.Retry(ctx, code, id)
	if err != nil || res["id"] != id || res["attempt"] != 2 {
		t.Fatalf("retry = %v, %v", res, err)
	}
	input := <-seen
	if input["replay_only"] != true || input["side_effect_policy"] != "none" || input["formal"] != true || input["target_date"] != "2026-12-09" {
		t.Fatalf("unsafe replay: %v", input)
	}
	s.Stop()
	var attempt, snapshot int
	var protocol, phase, policy, stamp string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT attempt_count,snapshot_id,pipeline_protocol,session_phase,side_effect_policy,analysis_at FROM job_run WHERE id=?`, id).Scan(&attempt, &snapshot, &protocol, &phase, &policy, &stamp); err != nil || attempt != 2 || snapshot != 1 || protocol != EvidenceProtocol || phase != "preopen" || policy != "none" || stamp != anchor {
		t.Fatalf("changed replay inputs: %d %d %q %q %q %q %v", attempt, snapshot, protocol, phase, policy, stamp, err)
	}
}
