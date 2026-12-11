package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

// NotifyScheduledIssue queues a status-only alert. Diagnostic content remains
// local: upstream errors, model inputs, and instrument lists are not sent.
func NotifyScheduledIssue(ctx context.Context, store *storage.Store, code string, runID int64, day, status string, input map[string]any) error {
	if status != "failed" && status != "partial" {
		return nil
	}
	if input["trigger_kind"] != "cron" || input["formal"] != true || input["simulation"] == true || input["replay_only"] == true {
		return nil
	}
	var title, log, gaps string
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(d.name,''),d.code),COALESCE(r.log,''),COALESCE(r.data_gaps,'[]') FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE r.id=? AND d.code=? AND r.target_date=? AND r.status=? AND r.trigger_kind='cron'`, runID, code, day, status).Scan(&title, &log, &gaps)
	if err != nil {
		return err
	}
	if status == "partial" && log == "" && gaps == "[]" {
		return nil
	}
	digest := sha256.Sum256([]byte(log + "\x00" + gaps))
	event := fmt.Sprintf("alert:%s:%s:%s:%x", code, day, status, digest)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	body := fmt.Sprintf("%s\n目标日：%s\n运行 #%d：%s\n请在本机工作台查看执行记录。", title, day, runID, status)
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO notification_delivery(kind,channel,channel_revision,content,status,attempts,next_attempt_at,created_at,event_key)
   SELECT ?, 'strategy', COALESCE(s.strategy_revision,s.revision,0),?, 'pending',0,?,?,? FROM notification_setting s
   WHERE s.singleton=1 AND COALESCE(s.strategy_enabled,s.enabled,0)=1 AND COALESCE(s.strategy_webhook,s.webhook,'')<>''
   AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(s.alert_codes) THEN s.alert_codes ELSE '[]' END) WHERE value=?)`, "alert:"+code, body, now, now, event+":feishu", code)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO email_delivery(kind,subject,content,status,attempts,next_attempt_at,channel_revision,created_at,event_key,task_code,target_date)
   SELECT 'alert',?,?, 'pending',0,?,COALESCE(s.revision,0),?,?,?,? FROM email_notification_setting s
   WHERE s.singleton=1 AND s.enabled=1 AND COALESCE(s.smtp_host,'')<>''
   AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(s.alert_codes) THEN s.alert_codes ELSE '[]' END) WHERE value=?)`, "任务告警："+title, body, now, now, event+":email", code, day, code)
		return err
	})
}
