package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCronOccurrenceNotReplayedAfterRestart(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES(1,'fixture')`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	handler := func(context.Context, int64, map[string]any) (string, error) { calls++; return "", nil }
	input := map[string]any{"trigger_kind": "cron", "target_date": "2026-12-08", "scheduled_for": "2026-12-08T10:10:00Z"}
	first := New(store)
	first.Register("fixture", handler)
	if _, err := first.Trigger(ctx, "fixture", input); err != nil {
		t.Fatal(err)
	}
	first.Stop()
	second := New(store)
	defer second.Stop()
	second.Register("fixture", handler)
	input["scheduled_for"] = "2026-12-08T18:10:00+08:00"
	if _, err := second.Trigger(ctx, "fixture", input); !errors.Is(err, errCronAlreadyClaimed) {
		t.Fatalf("duplicate claim: %v", err)
	}
	input["scheduled_for"] = "2026-12-08T20:10:00+08:00"
	if _, err := second.Trigger(ctx, "fixture", input); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("handler called %d times", calls)
	}
}

func TestSectorFormalRerunClaimsOnlyTodaysFailedCronOnce(t *testing.T) {
	ctx := t.Context()
	store, s := openSchedulerFixture(t)
	const code = "workbench_sector_analysis"
	delete(s.deps, code)
	// Put the test exchange in its post-close window even on a morning CI run.
	s.loc = time.FixedZone("fixture", (18-time.Now().UTC().Hour())*3600)
	now := time.Now().In(s.loc)
	day := now.Format(time.DateOnly)
	scheduled := time.Date(now.Year(), now.Month(), now.Day(), 17, 55, 0, 0, s.loc).UTC().Format(time.RFC3339)
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES (44,?)`, code); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,scheduled_for,trigger_kind,status,session_phase,scope_key,formal,side_effect_policy) VALUES
		(43,44,?,?,'cron','failed','postclose','global',1,'full'),
		(44,44,?,NULL,'manual','success','postclose','global',1,NULL)`, day, scheduled, day); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{now.Add(-5 * time.Hour), now.Add(-2 * time.Hour), now.Add(24 * time.Hour)} {
		if _, _, err := SectorRerunSource(ctx, store.OLTP.Reader, at); !errors.Is(err, ErrSectorRerunUnavailable) {
			t.Fatalf("source at %v: %v", at, err)
		}
	}
	id, occurrence, err := SectorRerunSource(ctx, store.OLTP.Reader, now)
	if err != nil || id != 43 || occurrence != scheduled {
		t.Fatalf("source=%d occurrence=%q err=%v", id, occurrence, err)
	}
	var calls int
	s.Register(code, func(_ context.Context, _ int64, input map[string]any) (string, error) {
		calls++
		if input["formal"] != true || input["side_effect_policy"] != "full" || input["session_phase"] != "postclose" || input["force_refresh"] != false {
			t.Errorf("not eligible to publish: %v", input)
		}
		return "", nil
	})
	input := map[string]any{"trigger_kind": "cron", "target_date": day, "scheduled_for": scheduled, "source_run_id": "44"}
	if _, err := s.Trigger(ctx, code, input); !errors.Is(err, ErrSectorRerunUnavailable) {
		t.Fatalf("accepted manual source: %v", err)
	}
	input["source_run_id"] = "43"
	result, err := s.Trigger(ctx, code, input)
	if err != nil || result["status"] != StatusSuccess {
		t.Fatalf("rerun=%v err=%v", result, err)
	}
	if _, err := s.Trigger(ctx, code, input); !errors.Is(err, ErrSectorRerunUnavailable) || calls != 1 {
		t.Fatalf("duplicate err=%v calls=%d", err, calls)
	}
	var recorded int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_run WHERE id=? AND trigger_kind='cron' AND scheduled_for=? AND supersedes_run_id=43 AND formal=1 AND side_effect_policy='full'`, result["run_id"], scheduled).Scan(&recorded); err != nil || recorded != 1 {
		t.Fatalf("recorded=%d err=%v", recorded, err)
	}
}

func TestFundsMorningAndCatchupClaimPreviousOpenDay(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,cron,enabled,job_type,trading_day_only) VALUES(1,'data_market_funds','30 8,17 * * 1-5',1,'datasource',1)`,
		`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2026-12-11',1),('2026-12-13',0),('2026-12-14',1),('2026-12-15',1)`,
	} {
		if _, err = store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s := New(store)
	defer s.Stop()
	claimed := make(chan string, 3)
	s.Register("data_market_funds", func(_ context.Context, _ int64, input map[string]any) (string, error) {
		claimed <- input["target_date"].(string)
		return "", nil
	})
	for _, tc := range []struct {
		day, hour int
		want      string
	}{{14, 8, "2026-12-11"}, {14, 17, "2026-12-11"}, {15, 8, "2026-12-14"}} {
		now := time.Date(2026, 12, tc.day, tc.hour, 30, 0, 0, s.loc)
		s.tick(ctx, now)
		select {
		case got := <-claimed:
			if got != tc.want {
				t.Fatal(now, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no claim", now)
		}
		var status string
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
			err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM data_job_run WHERE scheduled_for=? AND target_date=?`, now.UTC().Format(time.RFC3339), tc.want).Scan(&status)
			if err == nil && status == StatusSuccess {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if status != StatusSuccess {
			t.Fatal(now, status, err)
		}
	}
}

func TestCloseJobClaimsOriginalOccurrenceWhenDataReady(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code,cron,enabled) VALUES(1,'market_postclose_expectation','45 17 * * 1-5',1)`); err != nil {
		t.Fatal(err)
	}
	s := New(store)
	defer s.Stop()
	claimed := make(chan struct{}, 1)
	s.Register("market_postclose_expectation", func(context.Context, int64, map[string]any) (string, error) { claimed <- struct{}{}; return "", nil })
	now := time.Date(2026, 12, 9, 17, 45, 0, 0, s.loc)
	// The occurrence is claimed as soon as it is due; the run itself waits in
	// prechecking until the facts it needs are published.
	s.tick(ctx, now)
	select {
	case <-claimed:
		t.Fatal("executed without facts")
	case <-time.After(200 * time.Millisecond):
	}
	var status string
	if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE job_id=1`).Scan(&status); err != nil {
		t.Fatalf("expected a prechecking run: %v", err)
	}
	if status != StatusPrechecking {
		t.Fatalf("status=%q, want %q", status, StatusPrechecking)
	}
	if err = PublishDataReadiness(ctx, store, "2026-12-09", "facts", true, 5, nil, nil, 0, "fixture"); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx, now.Add(2*time.Minute))
	select {
	case <-claimed:
	case <-time.After(3 * time.Second):
		t.Fatal("not executed after facts arrived")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM job_run WHERE job_id=1`).Scan(&status); err == nil && status == StatusSuccess {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || status != StatusSuccess {
		t.Fatalf("status=%q err=%v, want success", status, err)
	}
	var scheduled string
	if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT scheduled_for FROM job_run WHERE job_id=1`).Scan(&scheduled); err != nil || scheduled != now.UTC().Format(time.RFC3339) {
		t.Fatalf("scheduled_for=%q err=%v", scheduled, err)
	}
}
