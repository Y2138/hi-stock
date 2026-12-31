package scheduler

import (
	"context"
	"errors"
	"testing"
)

func TestRetryBranchArchivesOnlyTargetBranch(t *testing.T) {
	ctx := t.Context()
	store, s := openSchedulerFixture(t)
	const code = "workbench_sector_analysis"
	delete(s.deps, code)

	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES (1,?), (2,'market_postclose_expectation')`, code); err != nil {
		t.Fatal(err)
	}
	snapshot := `{"agents":[{"branch_id":"agent:4","agent_id":4,"agent_version_id":40,"model_id":9},{"branch_id":"agent:5","agent_id":5,"agent_version_id":50,"model_id":9}]}`
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,session_phase,scope_key,formal,side_effect_policy,pipeline_protocol,run_snapshot) VALUES
		(419,1,'2026-12-30','cron','success',2,'postclose','global',1,'full',?,?),
		(420,2,'2026-12-30','cron','success',1,'postclose','market',1,'full',?,'{}'),
		(421,1,'2026-12-30','cron','running',1,'postclose','active',0,'none',?,?)`, EvidenceProtocol, snapshot, EvidenceProtocol, EvidenceProtocol, snapshot); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES (419,'workbench_sector_analysis','agent:4','sector_complete','v1',1,4,40,9,'{}')`,
		`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES (419,'workbench_sector_analysis','agent:5','sector_boards','v1',1,5,50,9,'{}')`,
		`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES (419,'workbench_sector_analysis','agent:5','sector_complete','v1',1,5,50,9,'{"empty_reason":"old"}')`,
	} {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := s.RetryBranch(ctx, "market_postclose_expectation", 420, "agent:5"); !errors.Is(err, ErrRunNotRetryable) {
		t.Fatalf("expected non-sector rejected, got %v", err)
	}
	if _, err := s.RetryBranch(ctx, code, 419, "agent:99"); !errors.Is(err, ErrRunNotRetryable) {
		t.Fatalf("expected unknown branch rejected, got %v", err)
	}
	if _, err := s.RetryBranch(ctx, code, 421, "agent:5"); err == nil {
		t.Fatal("expected running run rejected")
	}

	var gotBranch any
	var gotReplay any
	done := make(chan struct{})
	s.Register(code, func(_ context.Context, _ int64, input map[string]any) (string, error) {
		gotBranch = input["retry_branch_id"]
		gotReplay = input["replay_only"]
		close(done)
		return "ok", nil
	})
	res, err := s.RetryBranch(ctx, code, 419, "agent:5")
	if err != nil {
		t.Fatalf("RetryBranch failed: %v", err)
	}
	if res["branch_id"] != "agent:5" || res["attempt"] != 3 {
		t.Fatalf("unexpected retry response: %+v", res)
	}
	<-done
	if gotBranch != "agent:5" || gotReplay != false {
		t.Fatalf("handler received retry_branch_id=%v replay_only=%v", gotBranch, gotReplay)
	}

	var a4v1, a5v1, a5sup, replayFlag int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM task_submission WHERE run_id=419 AND branch_id='agent:4' AND schema_version='v1'),
		(SELECT count(*) FROM task_submission WHERE run_id=419 AND branch_id='agent:5' AND schema_version='v1'),
		(SELECT count(*) FROM task_submission WHERE run_id=419 AND branch_id='agent:5' AND schema_version='superseded.v1.a2'),
		(SELECT COALESCE(evidence_replay_only, 0) FROM job_run WHERE id=419)`).Scan(&a4v1, &a5v1, &a5sup, &replayFlag); err != nil {
		t.Fatal(err)
	}
	if a4v1 != 1 || a5v1 != 0 || a5sup != 2 || replayFlag != 0 {
		t.Fatalf("unexpected archival/replay state: agent4_v1=%d agent5_v1=%d agent5_superseded=%d replayFlag=%d", a4v1, a5v1, a5sup, replayFlag)
	}
}
