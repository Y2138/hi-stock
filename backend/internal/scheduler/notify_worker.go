package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

const (
	maxDeliveryAttempts = 3
	deliveryLeaseSec    = 60
)

var deliveryRetryDelays = []time.Duration{60 * time.Second, 300 * time.Second}

// NotificationWorker drains pending Feishu (`notification_delivery`) and SMTP
// (`email_delivery`) deliveries in the background with lease + retry semantics.
type NotificationWorker struct {
	store        *storage.Store
	httpClient   *http.Client
	feishuSender func(ctx context.Context, webhookURL, signSecret, title, content string) error
	emailSender  func(cfg SMTPConfig, recipients []string, subject, body string) error
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

func NewNotificationWorker(store *storage.Store) *NotificationWorker {
	hc := &http.Client{Timeout: 15 * time.Second}
	return &NotificationWorker{
		store:      store,
		httpClient: hc,
		feishuSender: func(ctx context.Context, webhookURL, signSecret, title, content string) error {
			return SendFeishuWebhook(ctx, hc, webhookURL, signSecret, title, content)
		},
		emailSender: SendEmail,
	}
}

func (w *NotificationWorker) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		// Initial drain shortly after startup
		w.DrainOnce(runCtx)
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				w.DrainOnce(runCtx)
			}
		}
	}()
}

func (w *NotificationWorker) Stop() {
	if w.cancel != nil {
		w.cancel()
	}
	w.wg.Wait()
}

// DrainOnce processes currently due Feishu and Email deliveries.
func (w *NotificationWorker) DrainOnce(ctx context.Context) (feishuProcessed, emailProcessed int) {
	if w.store == nil || w.store.OLTP == nil {
		return 0, 0
	}
	feishuProcessed = w.drainFeishu(ctx)
	emailProcessed = w.drainEmail(ctx)
	if feishuProcessed > 0 || emailProcessed > 0 {
		RecordHeartbeat(ctx, w.store, "notifications", "ok",
			fmt.Sprintf("feishu=%d email=%d", feishuProcessed, emailProcessed), "")
	}
	return feishuProcessed, emailProcessed
}

type feishuChannelCfg struct {
	enabled  bool
	webhook  string
	secret   string
	revision int64
}

func (w *NotificationWorker) loadFeishuSettings(ctx context.Context) (personal, strategy feishuChannelCfg, err error) {
	var pEn, sEn, legEn sql.NullInt64
	var pHook, pSec, sHook, sSec, legHook, legSec sql.NullString
	var pRev, sRev, legRev sql.NullInt64
	err = w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(personal_enabled, enabled, 0), COALESCE(personal_webhook, webhook, ''), COALESCE(personal_sign_secret, sign_secret, ''), COALESCE(personal_revision, revision, 0),
		       COALESCE(strategy_enabled, enabled, 0), COALESCE(strategy_webhook, webhook, ''), COALESCE(strategy_sign_secret, sign_secret, ''), COALESCE(strategy_revision, revision, 0),
		       COALESCE(enabled, 0), COALESCE(webhook, ''), COALESCE(sign_secret, ''), COALESCE(revision, 0)
		  FROM notification_setting WHERE singleton = 1
	`).Scan(&pEn, &pHook, &pSec, &pRev, &sEn, &sHook, &sSec, &sRev, &legEn, &legHook, &legSec, &legRev)
	if err != nil {
		return personal, strategy, err
	}
	personal = feishuChannelCfg{
		enabled:  pEn.Int64 != 0,
		webhook:  strings.TrimSpace(pHook.String),
		secret:   strings.TrimSpace(pSec.String),
		revision: pRev.Int64,
	}
	if personal.webhook == "" && legHook.String != "" {
		personal.webhook = strings.TrimSpace(legHook.String)
		personal.secret = strings.TrimSpace(legSec.String)
		personal.revision = legRev.Int64
		personal.enabled = legEn.Int64 != 0
	}
	strategy = feishuChannelCfg{
		enabled:  sEn.Int64 != 0,
		webhook:  strings.TrimSpace(sHook.String),
		secret:   strings.TrimSpace(sSec.String),
		revision: sRev.Int64,
	}
	return personal, strategy, nil
}

func (w *NotificationWorker) drainFeishu(ctx context.Context) int {
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)

	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT id, COALESCE(kind, ''), COALESCE(channel, 'strategy'), COALESCE(content, ''),
		       COALESCE(attempts, 0), COALESCE(channel_revision, 0), COALESCE(created_at,''),
		       COALESCE((SELECT j.code FROM job_run_output o JOIN job_definition j ON j.id=o.job_id WHERE o.id=notification_delivery.output_id),kind,'')
		  FROM notification_delivery
		 WHERE (status = 'pending' OR status = 'sending')
		   AND (next_attempt_at IS NULL OR julianday(next_attempt_at) <= julianday(?))
		   AND (lease_until IS NULL OR julianday(lease_until) <= julianday(?))
		 ORDER BY id ASC
		 LIMIT 10
	`, nowISO, nowISO)
	if err != nil {
		return 0
	}
	type item struct {
		id        int64
		kind      string
		channel   string
		createdAt string
		code      string
		content   string
		attempts  int
		rev       int64
	}
	var batch []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.channel, &it.content, &it.attempts, &it.rev, &it.createdAt, &it.code); err == nil {
			batch = append(batch, it)
		}
	}
	rows.Close()
	if len(batch) == 0 {
		return 0
	}

	processed := 0
	for _, it := range batch {
		lease := time.Now().UTC().Add(deliveryLeaseSec * time.Second).Format(time.RFC3339Nano)
		// Claim lease
		res, err := w.store.OLTP.Exec(ctx, `
			UPDATE notification_delivery
			   SET status = 'sending', lease_until = ?, attempts = COALESCE(attempts, 0) + 1
			 WHERE id = ? AND status IN ('pending','sending') AND COALESCE(attempts,0) = ?
			 AND (lease_until IS NULL OR julianday(lease_until) <= julianday(?))
		`, lease, it.id, it.attempts, nowISO)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		processed++
		if it.attempts >= maxDeliveryAttempts {
			w.finishDelivery(ctx, "notification_delivery", it.id, lease, it.attempts, errors.New("上次投递中断且重试次数已用尽"))
			continue
		}

		personalCfg, strategyCfg, cfgErr := w.loadFeishuSettings(ctx)
		chCfg := strategyCfg
		if it.channel == "personal" {
			chCfg = personalCfg
		}
		var sendErr error
		switch {
		case !deliveryFresh(it.createdAt, now) || it.kind == "intraday_risk":
			w.cancelDelivery(ctx, "notification_delivery", it.id, lease, "消息已过期或需重新核验盘中状态")
			continue
		case it.kind != "test" && it.channel != "personal" && !w.subscribed(ctx, false, it.code):
			w.cancelDelivery(ctx, "notification_delivery", it.id, lease, "任务未订阅")
			continue
		case cfgErr != nil || chCfg.webhook == "":
			sendErr = errors.New("feishu webhook not configured")
		case it.rev != chCfg.revision:
			w.cancelDelivery(ctx, "notification_delivery", it.id, lease, "通道配置已变更")
			continue
		case it.kind != "test" && !chCfg.enabled:
			w.cancelDelivery(ctx, "notification_delivery", it.id, lease, "通道已停用")
			continue
		default:
			sendErr = w.feishuSender(ctx, chCfg.webhook, chCfg.secret, "", it.content)
		}
		w.finishDelivery(ctx, "notification_delivery", it.id, lease, it.attempts+1, sendErr)
	}
	return processed
}

func (w *NotificationWorker) drainEmail(ctx context.Context) int {
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)

	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT id, COALESCE(kind, ''), COALESCE(subject, ''), COALESCE(content, ''),
		       COALESCE(attempts, 0), COALESCE(channel_revision, 0), COALESCE(task_code, ''), COALESCE(target_date, ''), COALESCE(created_at,'')
		  FROM email_delivery
		 WHERE (status = 'pending' OR status = 'sending')
		   AND (next_attempt_at IS NULL OR julianday(next_attempt_at) <= julianday(?))
		   AND (lease_until IS NULL OR julianday(lease_until) <= julianday(?))
		 ORDER BY id ASC
		 LIMIT 10
	`, nowISO, nowISO)
	if err != nil {
		return 0
	}
	type item struct {
		id         int64
		kind       string
		subject    string
		content    string
		attempts   int
		rev        int64
		taskCode   string
		targetDate string
		createdAt  string
	}
	var batch []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.subject, &it.content, &it.attempts, &it.rev, &it.taskCode, &it.targetDate, &it.createdAt); err == nil {
			batch = append(batch, it)
		}
	}
	rows.Close()
	if len(batch) == 0 {
		return 0
	}

	processed := 0
	for _, it := range batch {
		lease := time.Now().UTC().Add(deliveryLeaseSec * time.Second).Format(time.RFC3339Nano)
		res, err := w.store.OLTP.Exec(ctx, `
			UPDATE email_delivery
			   SET status = 'sending', lease_until = ?, attempts = COALESCE(attempts, 0) + 1
			 WHERE id = ? AND status IN ('pending','sending') AND COALESCE(attempts,0) = ?
			 AND (lease_until IS NULL OR julianday(lease_until) <= julianday(?))
		`, lease, it.id, it.attempts, nowISO)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		processed++
		if it.attempts >= maxDeliveryAttempts {
			w.finishDelivery(ctx, "email_delivery", it.id, lease, it.attempts, errors.New("上次投递中断且重试次数已用尽"))
			continue
		}

		var enabledInt, portInt, secureInt, revInt sql.NullInt64
		var host, user, pass, from, recipientsRaw sql.NullString
		cfgErr := w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(enabled, 0), COALESCE(smtp_host, ''), COALESCE(smtp_port, 587),
		       COALESCE(smtp_secure, 0), COALESCE(smtp_user, ''), COALESCE(smtp_password, ''),
		       COALESCE(from_address, ''), COALESCE(recipients, '[]'), COALESCE(revision, 0)
		  FROM email_notification_setting WHERE singleton = 1
	`).Scan(&enabledInt, &host, &portInt, &secureInt, &user, &pass, &from, &recipientsRaw, &revInt)

		var recipients []string
		if cfgErr == nil {
			recipients = parseStringList(recipientsRaw.String)
		}
		smtpCfg := SMTPConfig{
			Host:        strings.TrimSpace(host.String),
			Port:        int(portInt.Int64),
			Secure:      secureInt.Int64 != 0,
			User:        strings.TrimSpace(user.String),
			Password:    pass.String,
			FromAddress: strings.TrimSpace(from.String),
		}

		var sendErr error
		switch {
		case !deliveryFresh(it.createdAt, now):
			w.cancelDelivery(ctx, "email_delivery", it.id, lease, "邮件已过期")
			continue
		case it.kind != "test" && !w.subscribed(ctx, true, emailSubscriptionKey(it.kind, it.taskCode)):
			w.cancelDelivery(ctx, "email_delivery", it.id, lease, "任务未订阅")
			continue
		case cfgErr != nil || smtpCfg.Host == "" || len(recipients) == 0:
			sendErr = errors.New("smtp setting incomplete")
		case it.rev != revInt.Int64:
			w.cancelDelivery(ctx, "email_delivery", it.id, lease, "邮件配置已变更")
			continue
		case it.kind != "test" && enabledInt.Int64 == 0:
			w.cancelDelivery(ctx, "email_delivery", it.id, lease, "邮件推送已停用")
			continue
		default:
			body := it.content
			if it.taskCode != "" {
				body += fmt.Sprintf("\n\n——\n本邮件由 hi-stock 工作台自动发送，任务 %s｜目标日 %s｜详情见本机工作台。", it.taskCode, it.targetDate)
			}
			sendErr = w.emailSender(smtpCfg, recipients, it.subject, body)
		}
		w.finishDelivery(ctx, "email_delivery", it.id, lease, it.attempts+1, sendErr)
	}
	return processed
}

func emailSubscriptionKey(kind, code string) string {
	if kind == "alert" {
		return "alert:" + code
	}
	return code
}

func deliveryFresh(raw string, now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && !at.After(now) && now.Sub(at) < 24*time.Hour
}

func (w *NotificationWorker) subscribed(ctx context.Context, email bool, code string) bool {
	query := `SELECT job_codes, alert_codes FROM notification_setting WHERE singleton=1`
	if email {
		query = `SELECT job_codes, alert_codes FROM email_notification_setting WHERE singleton=1`
	}
	var jobs, alerts sql.NullString
	if code == "" || w.store.OLTP.Reader.QueryRowContext(ctx, query).Scan(&jobs, &alerts) != nil {
		return false
	}
	if task, ok := strings.CutPrefix(code, "alert:"); ok {
		return listContains(parseStringList(alerts.String), task)
	}
	return (!email && !jobs.Valid) || listContains(parseStringList(jobs.String), code)
}

func (w *NotificationWorker) cancelDelivery(ctx context.Context, table string, id int64, lease, reason string) {
	_, _ = w.store.OLTP.Exec(ctx,
		fmt.Sprintf(`UPDATE %s SET status = 'cancelled', lease_until = NULL, error = ? WHERE id = ? AND status='sending' AND lease_until=?`, table),
		reason, id, lease,
	)
}

func (w *NotificationWorker) finishDelivery(ctx context.Context, table string, id int64, lease string, attempts int, sendErr error) {
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	if sendErr == nil {
		_, _ = w.store.OLTP.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET status = 'sent', attempts = ?, sent_at = ?, lease_until = NULL, error = NULL WHERE id = ? AND status='sending' AND lease_until=?`, table),
			attempts, nowISO, id, lease,
		)
		return
	}
	errMsg := sendErr.Error()
	if len(errMsg) > 240 {
		errMsg = errMsg[:240]
	}
	if attempts >= maxDeliveryAttempts || isNonRetryableDeliveryError(sendErr) {
		_, _ = w.store.OLTP.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET status = 'failed', attempts = ?, lease_until = NULL, error = ? WHERE id = ? AND status='sending' AND lease_until=?`, table),
			attempts, errMsg, id, lease,
		)
		log.Printf("notification %s id=%d failed after %d attempts: %s", table, id, attempts, errMsg)
		return
	}
	delayIdx := attempts - 1
	if delayIdx >= len(deliveryRetryDelays) {
		delayIdx = len(deliveryRetryDelays) - 1
	}
	nextISO := now.Add(deliveryRetryDelays[delayIdx]).Format(time.RFC3339Nano)
	_, _ = w.store.OLTP.Exec(ctx,
		fmt.Sprintf(`UPDATE %s SET status = 'pending', attempts = ?, next_attempt_at = ?, lease_until = NULL, error = ? WHERE id = ? AND status='sending' AND lease_until=?`, table),
		attempts, nextISO, errMsg, id, lease,
	)
}

// EnqueueTaskNotification checks Feishu & Email subscription rules and idempotently
// enqueues conclusion notifications for formal task completions.
func EnqueueTaskNotification(
	ctx context.Context,
	store *storage.Store,
	taskCode, targetDate, eventKey, subject, markdown string,
) {
	if store == nil || store.OLTP == nil || strings.TrimSpace(markdown) == "" {
		return
	}
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = QueueFeishuDigest(ctx, store, taskCode, eventKey, FeishuDigestText(subject, targetDate, markdown), nil)

	// 2. Email email_notification_setting check
	var emailEnabled, emailRev sql.NullInt64
	var smtpHost, emailJobCodes sql.NullString
	if err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(enabled, 0), COALESCE(revision, 0), COALESCE(smtp_host, ''), COALESCE(job_codes, '[]')
		  FROM email_notification_setting WHERE singleton = 1
	`).Scan(&emailEnabled, &emailRev, &smtpHost, &emailJobCodes); err == nil {
		codes := parseStringList(emailJobCodes.String)
		if emailEnabled.Int64 != 0 && strings.TrimSpace(smtpHost.String) != "" && listContains(codes, taskCode) {
			_, _ = store.OLTP.Exec(ctx, `
				INSERT OR IGNORE INTO email_delivery
				  (kind, subject, content, status, attempts, next_attempt_at, channel_revision, created_at, event_key, task_code, target_date)
				VALUES ('agent_result', ?, ?, 'pending', 0, ?, ?, ?, ?, ?, ?)
			`, subject, markdown, nowISO, emailRev.Int64, nowISO, eventKey+":email", taskCode, targetDate)
		}
	}
}

func isNonRetryableDeliveryError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	switch msg {
	case "smtp configuration incomplete",
		"smtp sender address missing",
		"smtp authentication failed",
		"smtp sender rejected",
		"smtp recipient rejected",
		"smtp starttls failed",
		"smtp server does not support STARTTLS":
		return true
	default:
		return false
	}
}

func FeishuDigestText(title, day, body string) string {
	return boundedFeishuText(fmt.Sprintf("%s（%s）\n\n%s\n\n详情请在 hi-stock 本机工作台查看。", title, day, strings.TrimSpace(body)))
}

// Keep the original subscription and channel revision, including on explicit resend.
func QueueFeishuDigest(ctx context.Context, store *storage.Store, code, key, content string, rev *int64) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.OLTP.Exec(ctx, `INSERT OR IGNORE INTO notification_delivery(kind,channel,channel_revision,content,status,attempts,next_attempt_at,created_at,event_key)
 SELECT ?,'strategy',coalesce(strategy_revision,revision,0),?,'pending',0,?,?,? FROM notification_setting WHERE singleton=1
 AND coalesce(strategy_enabled,enabled,0)=1 AND trim(coalesce(strategy_webhook,webhook,''))<>''
 AND (? IS NULL OR coalesce(strategy_revision,revision,0)=?)
 AND EXISTS(SELECT 1 FROM json_each(CASE WHEN json_valid(job_codes) THEN job_codes ELSE '[]' END) WHERE value=?)`, code, content, now, now, key+":feishu", rev, rev, code)
	if err != nil {
		return 0, err
	}
	var id int64
	err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM notification_delivery WHERE event_key=? AND kind=? AND channel='strategy'`, key+":feishu", code).Scan(&id)
	return id, err
}

func parseStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err == nil {
		return out
	}
	// Postgres text[] literal fallback: {a,b}
	trimmed := strings.Trim(raw, "{}")
	if trimmed == "" {
		return nil
	}
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.Trim(strings.TrimSpace(part), `"`)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func listContains(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}
