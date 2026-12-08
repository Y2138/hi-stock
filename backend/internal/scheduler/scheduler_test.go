package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCronScheduleMatches(t *testing.T) {
	sched, err := ParseCron("30 15 * * 1-5")
	if err != nil {
		t.Fatalf("parse cron: %v", err)
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	wed1530 := time.Date(2026, 4, 8, 15, 30, 0, 0, loc) // Wednesday
	sat1530 := time.Date(2026, 4, 11, 15, 30, 0, 0, loc)
	if !sched.Matches(wed1530) {
		t.Fatal("expected Wed 15:30 to match")
	}
	if sched.Matches(sat1530) {
		t.Fatal("expected Sat 15:30 not to match")
	}

	stepSched, err := ParseCron("*/15 9-15 * * 1-5")
	if err != nil {
		t.Fatalf("parse step cron: %v", err)
	}
	if !stepSched.Matches(time.Date(2026, 4, 8, 10, 45, 0, 0, loc)) {
		t.Fatal("expected 10:45 to match */15")
	}
}

func TestSchedulerTriggerAndRecord(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	_, err = store.OLTP.Exec(ctx, `
		INSERT INTO job_definition (id, code, name, cron, enabled) VALUES (1, 'daily_sync', 'Daily Sync', '30 15 * * 1-5', 1)
	`)
	if err != nil {
		t.Fatalf("insert job_definition: %v", err)
	}

	s := New(store)
	s.Register("daily_sync", func(ctx context.Context, runID int64, input map[string]any) (string, error) {
		return "# Daily Sync OK", nil
	})

	res, err := s.Trigger(ctx, "daily_sync", map[string]any{"trigger_kind": "manual"})
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if res["status"] != "succeeded" {
		t.Fatalf("expected succeeded, got %+v", res)
	}

	var runCount, outCount int
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run`).Scan(&runCount)
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run_output`).Scan(&outCount)
	if runCount != 1 || outCount != 1 {
		t.Fatalf("expected 1 run and 1 output, got runs=%d outs=%d", runCount, outCount)
	}
}

func TestSendFeishuWebhookSigned(t *testing.T) {
	var gotSign, gotTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotSign, _ = body["sign"].(string)
		gotTS, _ = body["timestamp"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
	}))
	defer srv.Close()

	err := SendFeishuWebhook(context.Background(), srv.Client(), srv.URL, "secret-123", "Alert", "Body")
	if err != nil {
		t.Fatalf("feishu webhook failed: %v", err)
	}
	if gotSign == "" || gotTS == "" {
		t.Fatalf("expected signed payload, got ts=%q sign=%q", gotTS, gotSign)
	}
}
