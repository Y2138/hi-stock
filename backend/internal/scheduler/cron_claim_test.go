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
