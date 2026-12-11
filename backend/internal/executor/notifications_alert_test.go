package executor

import (
	"hi-stock/backend/internal/storage"
	"strings"
	"testing"
)

func TestScheduledIssueSubscriptionAndDeduplication(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES(1,'data_futures_daily')`,
		`INSERT INTO job_run(id,job_id,target_date,status,trigger_kind,log) VALUES(1,1,'2026-12-08','partial','cron','fixture-sensitive-debug')`,
		`INSERT INTO notification_setting(singleton,strategy_enabled,strategy_webhook,strategy_revision,alert_codes) VALUES(1,1,'placeholder',2,'["data_futures_daily"]')`,
		`INSERT INTO email_notification_setting(singleton,enabled,smtp_host,revision,alert_codes) VALUES(1,1,'example.invalid',3,'["data_futures_daily"]')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, input := range []map[string]any{
		{"trigger_kind": "cron", "formal": true, "simulation": true},
		{"trigger_kind": "cron", "formal": true, "replay_only": true},
		{"trigger_kind": "manual", "formal": true},
		{"trigger_kind": "cron", "formal": true},
		{"trigger_kind": "cron", "formal": true},
	} {
		if err := NotifyScheduledIssue(ctx, s, "data_futures_daily", 1, "2026-12-08", "partial", input); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{`SELECT count(*),max(content) FROM notification_delivery WHERE kind='alert:data_futures_daily'`, `SELECT count(*),max(content) FROM email_delivery WHERE kind='alert'`} {
		var count int
		var body string
		if err := s.OLTP.Reader.QueryRowContext(ctx, q).Scan(&count, &body); err != nil || count != 1 || !strings.Contains(body, "#1") || strings.Contains(body, "fixture-sensitive-debug") {
			t.Fatalf("count=%d body=%q err=%v", count, body, err)
		}
	}
}
