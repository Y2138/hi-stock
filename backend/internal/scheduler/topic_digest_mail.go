package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// SendTopicDigestEmail 用系统已配置的 SMTP 与默认收件人发送主题研究晚间汇总。
//
// 口径见 specs/主题研究/评审说明.md 第 1 节：复用既有邮件配置，同日幂等不重复发送
// 由 research_daily_digest.mail_status 控制，这里只负责按配置真实发信。
// 返回的错误不含主机名、账号与密码，只保留稳定的失败原因。
func SendTopicDigestEmail(ctx context.Context, store *storage.Store, subject, body string) error {
	if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
		return errors.New("邮件配置不可用")
	}
	var enabled, port, secure, revision sql.NullInt64
	var host, user, pass, from, recipientsRaw sql.NullString
	err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(enabled, 0), COALESCE(smtp_host, ''), COALESCE(smtp_port, 587),
		       COALESCE(smtp_secure, 0), COALESCE(smtp_user, ''), COALESCE(smtp_password, ''),
		       COALESCE(from_address, ''), COALESCE(recipients, '[]'), COALESCE(revision, 0)
		  FROM email_notification_setting WHERE singleton = 1
	`).Scan(&enabled, &host, &port, &secure, &user, &pass, &from, &recipientsRaw, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("未配置邮件通道")
	}
	if err != nil {
		return errors.New("读取邮件配置失败")
	}
	recipients := parseRecipients(recipientsRaw.String)
	if strings.TrimSpace(host.String) == "" || len(recipients) == 0 {
		return errors.New("邮件配置不完整：缺少 SMTP 主机或收件人")
	}
	cfg := SMTPConfig{
		Host:        strings.TrimSpace(host.String),
		Port:        int(port.Int64),
		Secure:      secure.Int64 != 0,
		User:        strings.TrimSpace(user.String),
		Password:    pass.String,
		FromAddress: strings.TrimSpace(from.String),
	}
	return SendEmail(cfg, recipients, subject, body)
}

// parseRecipients 解析 email_notification_setting.recipients（JSON 数组或 {a,b}）。
func parseRecipients(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err == nil {
		cleaned := make([]string, 0, len(out))
		for _, item := range out {
			if v := strings.TrimSpace(item); v != "" {
				cleaned = append(cleaned, v)
			}
		}
		return cleaned
	}
	trimmed := strings.Trim(raw, "{}")
	if trimmed == "" {
		return nil
	}
	for _, part := range strings.Split(trimmed, ",") {
		if v := strings.Trim(strings.TrimSpace(part), `"`); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// TopicDigestSkipped 判断当日汇总是否已经发过邮件（幂等跳过）。
func TopicDigestSkipped(ctx context.Context, store *storage.Store, day string) (bool, error) {
	var status string
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(mail_status, 'pending') FROM research_daily_digest WHERE trade_date = ?`, day).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == "sent", nil
}

// RecordTopicDigestFailure 在汇总任务失败时把原因写进当日汇总行，便于前端展示。
func RecordTopicDigestFailure(ctx context.Context, store *storage.Store, runID int64, day, reason string) {
	if store == nil || store.OLTP == nil {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = store.OLTP.Exec(ctx, `
		INSERT INTO research_daily_digest (trade_date, run_id, title, mail_status, mail_error, created_at, updated_at)
		VALUES (?, NULLIF(?, 0), '主题研究晚间汇总 ' || ?, 'failed', ?, ?, ?)
		ON CONFLICT(trade_date) DO UPDATE SET
		  mail_error = excluded.mail_error,
		  run_id = COALESCE(excluded.run_id, research_daily_digest.run_id),
		  updated_at = excluded.updated_at
		  WHERE research_daily_digest.mail_status != 'sent'
	`, day, runID, day, reason, now, now)
}
