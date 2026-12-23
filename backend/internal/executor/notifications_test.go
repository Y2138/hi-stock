package executor

import (
	"context"
	"strings"
	"testing"

	"hi-stock/backend/internal/storage"
)

func TestNotifyPublishedConclusionRequiresFormalPublication(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES(1,'market_postclose_expectation')`,
		`INSERT INTO notification_setting(singleton,strategy_enabled,strategy_webhook,strategy_revision,job_codes) VALUES(1,1,'https://open.feishu.cn/open-apis/bot/v2/hook/test-placeholder-only',1,'["market_postclose_expectation"]')`,
		`INSERT INTO job_run(id,job_id,target_date,status,formal) VALUES(1,1,'2026-12-08','success',1),(2,1,'2026-12-08','success',0),(3,1,'2026-12-08','success',1)`,
		`INSERT INTO analysis_run_index(run_id,domain,formal,headline_json) VALUES(1,'market',1,'{"title":"预期","summary":"可投递摘要"}'),(2,'market',1,'{"title":"预期","summary":"非正式"}')`,
	} {
		if _, err = store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{1, 1, 2, 3} {
		NotifyPublishedConclusion(ctx, store, "market_postclose_expectation", id, "2026-12-08", "success")
	}
	var n int
	var content string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),COALESCE(max(content),'') FROM notification_delivery`).Scan(&n, &content); err != nil || n != 1 || content != "预期（2026-12-08）\n\n可投递摘要\n\n详情请在 hi-stock 本机工作台查看。" {
		t.Fatalf("count=%d content=%q err=%v", n, content, err)
	}
}

func TestNotifyPublishedConclusionSupportsFormalSector(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES(1,'workbench_sector_analysis')`,
		`INSERT INTO notification_setting(singleton,strategy_enabled,strategy_webhook,strategy_revision,job_codes) VALUES(1,1,'https://open.feishu.cn/open-apis/bot/v2/hook/test-placeholder-only',1,'["workbench_sector_analysis"]')`,
		`INSERT INTO email_notification_setting (singleton, enabled, smtp_host, smtp_port, smtp_secure, smtp_user, smtp_password, from_address, recipients, job_codes, revision) VALUES (1, 1, 'smtp.example.com', 465, 1, 'bot@example.com', 'test-placeholder-password', 'bot@example.com', '["user@example.com"]', '["workbench_sector_analysis"]', 1)`,
		`INSERT INTO job_run(id,job_id,target_date,status,formal) VALUES(10,1,'2026-12-08','success',1),(11,1,'2026-12-08','partial',1)`,
		// pooled 按 sector_publish 真实写出的结构：对象，键为 added / idempotent / rejected / dropped
		`INSERT INTO analysis_run_index(run_id,domain,formal,status,headline_json) VALUES(10,'sector',1,'complete','{"branches":2,"submissions":4,"formal":true,"formal_ineligible_reason":null,"pooled":{"added":1,"idempotent":2,"rejected":0,"dropped":0},"gaps":[]}'),(11,'sector',1,'partial','{"branches":2,"submissions":1,"formal":true,"formal_ineligible_reason":null,"pooled":{"added":0,"idempotent":1,"rejected":0,"dropped":0},"gaps":[]}')`,
	} {
		if _, err = store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = store.OLTP.Exec(ctx, `UPDATE analysis_run_index SET for_date='2026-12-09' WHERE run_id=10`); err != nil {
		t.Fatal(err)
	}
	if _, err = store.OLTP.Exec(ctx, `UPDATE job_run SET artifacts='[{"kind":"agent_branches","review":{"status":"complete","items":[{"rank":0,"code":"拒绝项"},{"rank":1,"code":"600001.SH","condition":"早盘缩量后企稳","risk":"失效条件","plan":{"window":"早盘","low":10,"high":11,"entry_score":72,"stop":9}}]}}]' WHERE id=10`); err != nil {
		t.Fatal(err)
	}
	NotifyPublishedConclusion(ctx, store, "workbench_sector_analysis", 10, "2026-12-08", "success")
	NotifyPublishedConclusion(ctx, store, "workbench_sector_analysis", 10, "2026-12-08", "success")
	NotifyPublishedConclusion(ctx, store, "workbench_sector_analysis", 11, "2026-12-08", "partial")
	var n int
	var content string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),COALESCE(max(content),'') FROM notification_delivery`).Scan(&n, &content); err != nil || n != 1 || !strings.Contains(content, "10.00–11.00") || !strings.Contains(content, "早盘缩量后企稳") || strings.Contains(content, "拒绝项") {
		t.Fatalf("count=%d content=%q err=%v", n, content, err)
	}
	// 邮件和飞书走同一份正式结论：板块正式成功同样要入队邮件，并按运行号幂等
	var mailN int
	var mailSubject, mailTask string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),COALESCE(max(subject),''),COALESCE(max(task_code),'') FROM email_delivery`).Scan(&mailN, &mailSubject, &mailTask); err != nil || mailN != 1 || mailSubject != "板块分析与筛选" || mailTask != "workbench_sector_analysis" {
		t.Fatalf("email count=%d subject=%q task=%q err=%v", mailN, mailSubject, mailTask, err)
	}
}
