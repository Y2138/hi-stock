package scheduler

import (
	"context"
	"encoding/json"
	"errors"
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

func TestValueResearchTrialSingleFlight(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(code, job_type, enabled) VALUES (?, 'analysis', 0)`, ValueResearchJobCode); err != nil {
		t.Fatal(err)
	}
	s := New(store)
	defer s.Stop()
	release := make(chan struct{})
	defer close(release)
	s.Register(ValueResearchJobCode, func(_ context.Context, _ int64, input map[string]any) (string, error) {
		if input["formal"] != false || input["side_effect_policy"] != "none" || input["trigger_kind"] != "manual" {
			t.Error(input)
		}
		<-release
		return "", nil
	})
	for _, input := range []map[string]any{{"trigger_kind": "cron"}, {"target_date": "2000-01-01"}, {"formal": true}, {"side_effect_policy": "full"}, {"scope_key": "other"}, {"agents": []int{1}}, {"planned": "true"}, {"planned": true}, {"value_presets": []string{"A股-价值派"}}, {"value_planned": true}} {
		input["async"] = true
		if _, err := s.Trigger(ctx, ValueResearchJobCode, input); err == nil {
			t.Fatal(input)
		}
	}
	first, err := s.Trigger(ctx, ValueResearchJobCode, map[string]any{"async": true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Trigger(ctx, ValueResearchJobCode, map[string]any{"async": true, "formal": false, "scope_key": "global"})
	if err != nil || second["reused"] != true || first["run_id"] != second["run_id"] {
		t.Fatal(first, second, err)
	}
	var n int
	if err := store.OLTP.Reader.QueryRow(`SELECT count(*) FROM job_run WHERE formal=0 AND trigger_kind='manual' AND side_effect_policy='none' AND target_date=? AND session_phase IN ('intraday','postclose') AND pipeline_protocol=?`, time.Now().In(s.loc).Format(time.DateOnly), EvidenceProtocol).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := s.Retry(ctx, ValueResearchJobCode, first["run_id"].(int64)); !errors.Is(err, ErrRunNotRetryable) {
		t.Fatal(err)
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
	// Unwired job must return ErrExecutorNotWired rather than faking success
	if _, err := s.Trigger(ctx, "daily_sync", nil); !errors.Is(err, ErrExecutorNotWired) {
		t.Fatalf("expected ErrExecutorNotWired, got %v", err)
	}
	if s.HasHandler("daily_sync") {
		t.Fatal("expected HasHandler=false before Register")
	}

	s.Register("daily_sync", func(ctx context.Context, runID int64, input map[string]any) (string, error) {
		if input["target_date"] != "2026-04-17" {
			t.Errorf("expected target_date=2026-04-17, got %v", input["target_date"])
		}
		return "# Daily Sync OK", nil
	})
	if !s.HasHandler("daily_sync") {
		t.Fatal("expected HasHandler=true after Register")
	}

	res, err := s.Trigger(ctx, "daily_sync", map[string]any{
		"trigger_kind": "manual",
		"target_date":  "2026-04-17",
		"simulation":   true,
	})
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if res["status"] != "success" {
		t.Fatalf("expected status=success, got %+v", res)
	}
	if res["id"] == nil || res["run_id"] != res["id"] || res["reused"] != false {
		t.Fatalf("expected id/run_id/reused fields, got %+v", res)
	}

	var runCount, outCount, timelineCount, formal int
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*), COALESCE(MIN(formal), -1) FROM job_run`).Scan(&runCount, &formal)
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run_output`).Scan(&outCount)
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM run_timeline_event`).Scan(&timelineCount)
	if runCount != 1 || outCount != 1 || formal != 0 || timelineCount < 2 {
		t.Fatalf("unexpected rows: runs=%d outs=%d formal=%d timeline=%d", runCount, outCount, formal, timelineCount)
	}

	// PublishDataReadiness & RecoverStaleRuns check
	if err := PublishDataReadiness(ctx, store, "2026-04-17", "daily_bars", true, 5000, nil, nil, 1, "daily_sync"); err != nil {
		t.Fatalf("publish readiness: %v", err)
	}
	_, _ = store.OLTP.Exec(ctx, `INSERT INTO job_run (job_id, target_date, status, created_at) VALUES (1, '2026-04-17', 'running', '2026-04-17T00:00:00Z')`)
	if recovered := s.RecoverStaleRuns(ctx); recovered != 1 {
		t.Fatalf("expected 1 recovered run, got %d", recovered)
	}
}

func TestSendFeishuWebhookSignedAndSSRF(t *testing.T) {
	// SSRF guard must reject non-official webhook URLs
	if err := SendFeishuWebhook(context.Background(), nil, "http://127.0.0.1:8899/hook", "", "A", "B"); err == nil {
		t.Fatal("expected SSRF guard to reject non-Feishu URL")
	}
	if err := ValidateFeishuWebhook("https://open.feishu.cn/open-apis/bot/v2/hook/1234567890abcdef1234"); err != nil {
		t.Fatalf("expected valid Feishu URL to pass, got %v", err)
	}

	var gotSign, gotTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotSign, _ = body["sign"].(string)
		gotTS, _ = body["timestamp"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
	}))
	defer srv.Close()

	err := sendFeishuWebhookRaw(context.Background(), srv.Client(), srv.URL, "secret-123", "Alert", "Body")
	if err != nil {
		t.Fatalf("feishu webhook failed: %v", err)
	}
	if gotSign == "" || gotTS == "" {
		t.Fatalf("expected signed payload, got ts=%q sign=%q", gotTS, gotSign)
	}
}

func TestNotificationWorkerDrainsFeishuAndEmail(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = store.OLTP.Exec(ctx, `
		INSERT INTO notification_setting (singleton, enabled, webhook, strategy_enabled, strategy_webhook, strategy_revision, job_codes)
		VALUES (1, 1, 'https://open.feishu.cn/open-apis/bot/v2/hook/1234567890abcdef1234', 1, 'https://open.feishu.cn/open-apis/bot/v2/hook/1234567890abcdef1234', 1, '["market_postclose_expectation"]')
	`)
	if err != nil {
		t.Fatalf("insert notification_setting: %v", err)
	}
	_, err = store.OLTP.Exec(ctx, `
		INSERT INTO email_notification_setting (singleton, enabled, smtp_host, smtp_port, smtp_secure, smtp_user, smtp_password, from_address, recipients, job_codes, revision)
		VALUES (1, 1, 'smtp.example.com', 465, 1, 'bot@example.com', 'pw', 'bot@example.com', '["user@example.com"]', '["market_postclose_expectation"]', 1)
	`)
	if err != nil {
		t.Fatalf("insert email_notification_setting: %v", err)
	}

	EnqueueTaskNotification(ctx, store, "market_postclose_expectation", "2026-04-17", "run-1", "盘后大盘预期", "# 结论\n震荡偏强")

	w := NewNotificationWorker(store)
	feishuSent := 0
	emailSent := 0
	w.feishuSender = func(ctx context.Context, webhookURL, signSecret, title, content string) error {
		feishuSent++
		return nil
	}
	w.emailSender = func(cfg SMTPConfig, recipients []string, subject, body string) error {
		emailSent++
		return nil
	}

	fp, ep := w.DrainOnce(ctx)
	if fp != 1 || ep != 1 || feishuSent != 1 || emailSent != 1 {
		t.Fatalf("expected 1 feishu + 1 email sent, got fp=%d ep=%d fs=%d es=%d (now=%s)", fp, ep, feishuSent, emailSent, nowISO)
	}
	var fStatus, eStatus string
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM notification_delivery LIMIT 1`).Scan(&fStatus)
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM email_delivery LIMIT 1`).Scan(&eStatus)
	if fStatus != "sent" || eStatus != "sent" {
		t.Fatalf("expected sent statuses, got feishu=%q email=%q", fStatus, eStatus)
	}

	// Alert subscriptions are independent of conclusion subscriptions.
	if _, err := store.OLTP.Exec(ctx, `UPDATE email_notification_setting SET alert_codes='["data_futures_daily"]' WHERE singleton=1`); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"data_futures_daily", "market_postclose_expectation"} {
		if _, err := store.OLTP.Exec(ctx, `INSERT INTO email_delivery(kind,task_code,status,attempts,channel_revision,created_at) VALUES('alert',?,'pending',0,1,?)`, code, nowISO); err != nil {
			t.Fatal(err)
		}
	}
	_, processed := w.DrainOnce(ctx)
	if processed != 2 || emailSent != 2 {
		t.Fatalf("alert preference mismatch: processed=%d total sent=%d", processed, emailSent)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT status FROM email_delivery WHERE kind='alert' AND task_code='market_postclose_expectation'`).Scan(&eStatus); err != nil || eStatus != "cancelled" {
		t.Fatalf("unsubscribed alert status=%q error=%v", eStatus, err)
	}
}
