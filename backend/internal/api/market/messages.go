package market

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"hi-stock/backend/internal/httpserver"
)

type scheduledTask struct {
	Code string
	Name string
}

var scheduledTasks = []scheduledTask{
	{"data_market_catalog", "标的、板块目录与交易日历"},
	{"data_board_membership", "板块成分（行业与概念）"},
	{"workbench_collect_daily", "股票/指数/板块日线与 30 分钟线"},
	{"data_market_structure", "市场结构（涨跌停、龙虎榜）"},
	{"data_futures_daily", "期货日更（合约、主连、仓单）"},
	{"workbench_indicators_refresh", "行情指标刷新"},
	{"data_full_indicators", "全市场指标周度重算"},
	{"data_value_candidate", "价值候选数据（成分、行情、财报、估值）"},
	{"market_news_preopen", "盘前消息采集"},
	{"market_preopen_adjust", "盘前预期调整"},
	{"market_postclose_review", "盘后复盘"},
	{"market_postclose_expectation", "盘后大盘预期"},
	{"workbench_sector_analysis", "板块分析与筛选"},
	{"workbench_pool_review", "系统关注池每日复核"},
	{"workbench_watch_daily", "自选研究每日复核"},
	{"ops_private_backup", "私有备份"},
	{"workbench_memory_cleanup", "记忆清理建议"},
}

var conclusionTaskCodes = map[string]bool{
	"market_news_preopen": true, "market_preopen_adjust": true,
	"market_postclose_review": true, "market_postclose_expectation": true,
	"workbench_sector_analysis": true,
}

var scheduledTaskCodes = func() map[string]bool {
	result := map[string]bool{}
	for _, task := range scheduledTasks {
		result[task.Code] = true
	}
	return result
}()

var subscriptionCandidates = map[string]struct {
	NewCode string
	Note    string
}{
	"pre_market_news_scan": {
		NewCode: "market_news_preopen", Note: "新任务仍待接入，语义待核",
	},
	"nightly_sector_opportunity_scan": {
		NewCode: "workbench_sector_analysis", Note: "机制不同（策略扫描 vs Agent 板块结论），待核",
	},
}

type subscriptionStatus struct {
	OldCode string  `json:"old_code"`
	Status  string  `json:"status"`
	NewCode *string `json:"new_code"`
	Note    *string `json:"note"`
}

type channelStatus struct {
	Enabled    bool   `json:"enabled"`
	Revision   int64  `json:"revision"`
	Configured bool   `json:"configured"`
	UpdatedAt  string `json:"updated_at"`
}

type availableTask struct {
	Code                string `json:"code"`
	Name                string `json:"name"`
	Subscribed          bool   `json:"subscribed"`
	Alert               bool   `json:"alert"`
	ConclusionSupported bool   `json:"conclusion_supported"`
}

type feishuSettingsView struct {
	Main          channelStatus        `json:"main"`
	Personal      channelStatus        `json:"personal"`
	Strategy      channelStatus        `json:"strategy"`
	Subscriptions []subscriptionStatus `json:"subscriptions"`
	Alerts        []string             `json:"alerts"`
	Available     []availableTask      `json:"available"`
}

type emailSettingsView struct {
	Enabled       bool                 `json:"enabled"`
	Revision      int64                `json:"revision"`
	Configured    bool                 `json:"configured"`
	SMTPHost      *string              `json:"smtp_host"`
	SMTPPort      *int64               `json:"smtp_port"`
	SMTPSecure    bool                 `json:"smtp_secure"`
	SMTPUser      *string              `json:"smtp_user"`
	FromAddress   *string              `json:"from_address"`
	Recipients    []string             `json:"recipients"`
	Subscriptions []subscriptionStatus `json:"subscriptions"`
	Alerts        []string             `json:"alerts"`
	UpdatedAt     string               `json:"updated_at"`
	Available     []availableTask      `json:"available"`
}

func subscriptionStatuses(codes []string) []subscriptionStatus {
	result := make([]subscriptionStatus, 0, len(codes))
	for _, code := range codes {
		switch {
		case scheduledTaskCodes[code]:
			newCode := code
			note := "新任务订阅"
			result = append(result, subscriptionStatus{
				OldCode: code, Status: "mapped", NewCode: &newCode, Note: &note,
			})
		default:
			if candidate, ok := subscriptionCandidates[code]; ok {
				newCode := candidate.NewCode
				note := candidate.Note
				result = append(result, subscriptionStatus{
					OldCode: code, Status: "candidate", NewCode: &newCode, Note: &note,
				})
			} else {
				note := "无等价新任务，保留历史、不迁移也不发送"
				result = append(result, subscriptionStatus{
					OldCode: code, Status: "paused", NewCode: nil, Note: &note,
				})
			}
		}
	}
	return result
}

func availableTasksFor(subscriptions []subscriptionStatus, alerts []string) []availableTask {
	subscribed := map[string]bool{}
	for _, item := range subscriptions {
		if item.Status == "mapped" {
			subscribed[item.OldCode] = true
		}
	}
	alertSet := map[string]bool{}
	for _, code := range alerts {
		alertSet[code] = true
	}
	result := make([]availableTask, 0, len(scheduledTasks))
	for _, task := range scheduledTasks {
		result = append(result, availableTask{
			Code: task.Code, Name: task.Name,
			Subscribed: subscribed[task.Code], Alert: alertSet[task.Code],
			ConclusionSupported: conclusionTaskCodes[task.Code],
		})
	}
	chinese := collate.New(language.Chinese)
	sort.SliceStable(result, func(left, right int) bool {
		return chinese.CompareString(result[left].Name, result[right].Name) < 0
	})
	return result
}

func (a *API) getFeishuSettings(r *http.Request) (any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(r.Context(), `
		SELECT enabled,
		       (webhook IS NOT NULL AND length(webhook) > 0),
		       (sign_secret IS NOT NULL AND length(sign_secret) > 0),
		       revision, updated_at,
		       personal_enabled,
		       (personal_webhook IS NOT NULL AND length(personal_webhook) > 0),
		       (personal_sign_secret IS NOT NULL AND length(personal_sign_secret) > 0),
		       personal_revision,
		       strategy_enabled,
		       (strategy_webhook IS NOT NULL AND length(strategy_webhook) > 0),
		       (strategy_sign_secret IS NOT NULL AND length(strategy_sign_secret) > 0),
		       strategy_revision, job_codes, alert_codes
		  FROM notification_setting WHERE singleton = 1`)
	var enabled, configured, secret, personalEnabled, personalConfigured, personalSecret any
	var strategyEnabled, strategyConfigured, strategySecret any
	var revision, personalRevision, strategyRevision sql.NullInt64
	var updated, jobCodes, alertCodes sql.NullString
	if err := row.Scan(
		&enabled, &configured, &secret, &revision, &updated,
		&personalEnabled, &personalConfigured, &personalSecret, &personalRevision,
		&strategyEnabled, &strategyConfigured, &strategySecret, &strategyRevision,
		&jobCodes, &alertCodes,
	); err != nil {
		if err == sql.ErrNoRows {
			empty := channelStatus{Enabled: false, Revision: 0, Configured: false, UpdatedAt: epochISO}
			return feishuSettingsView{
				Main: empty, Personal: empty, Strategy: empty,
				Subscriptions: []subscriptionStatus{}, Alerts: []string{},
				Available: availableTasksFor(nil, nil),
			}, nil
		}
		return nil, err
	}
	subscriptionCodes, err := a.stringArray(r.Context(), jobCodes)
	if err != nil {
		return nil, err
	}
	alerts, err := a.stringArray(r.Context(), alertCodes)
	if err != nil {
		return nil, err
	}
	updatedAt := epochISO
	if value := asISOTime(updated.String); value != nil {
		updatedAt = *value
	}
	subscriptions := subscriptionStatuses(subscriptionCodes)
	return feishuSettingsView{
		Main: channelStatus{
			Enabled: asBool(enabled), Revision: revision.Int64,
			Configured: asBool(configured), UpdatedAt: updatedAt,
		},
		Personal: channelStatus{
			Enabled: asBool(personalEnabled), Revision: personalRevision.Int64,
			Configured: asBool(personalConfigured), UpdatedAt: updatedAt,
		},
		Strategy: channelStatus{
			Enabled: asBool(strategyEnabled), Revision: strategyRevision.Int64,
			Configured: asBool(strategyConfigured), UpdatedAt: updatedAt,
		},
		Subscriptions: subscriptions,
		Alerts:        alerts,
		Available:     availableTasksFor(subscriptions, alerts),
	}, nil
}

func (a *API) getEmailSettings(r *http.Request) (any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(r.Context(), `
		SELECT enabled, revision, updated_at, smtp_host, smtp_port, smtp_secure,
		       smtp_user, from_address, recipients, job_codes, alert_codes,
		       (smtp_password IS NOT NULL AND length(smtp_password) > 0)
		  FROM email_notification_setting WHERE singleton = 1`)
	var enabled, secure, configured any
	var revision, port sql.NullInt64
	var updated, host, user, from, recipients, jobCodes, alertCodes sql.NullString
	if err := row.Scan(
		&enabled, &revision, &updated, &host, &port, &secure,
		&user, &from, &recipients, &jobCodes, &alertCodes, &configured,
	); err != nil {
		if err == sql.ErrNoRows {
			return emailSettingsView{
				Enabled: false, Revision: 0, Configured: false, SMTPHost: nil,
				SMTPPort: nil, SMTPSecure: true, SMTPUser: nil, FromAddress: nil,
				Recipients: []string{}, Subscriptions: []subscriptionStatus{},
				Alerts: []string{}, UpdatedAt: epochISO, Available: availableTasksFor(nil, nil),
			}, nil
		}
		return nil, err
	}
	recipientList, err := a.stringArray(r.Context(), recipients)
	if err != nil {
		return nil, err
	}
	subscriptionCodes, err := a.stringArray(r.Context(), jobCodes)
	if err != nil {
		return nil, err
	}
	alerts, err := a.stringArray(r.Context(), alertCodes)
	if err != nil {
		return nil, err
	}
	updatedAt := epochISO
	if value := asISOTime(updated.String); value != nil {
		updatedAt = *value
	}
	var portValue *int64
	if port.Valid {
		portValue = &port.Int64
	}
	subscriptions := subscriptionStatuses(subscriptionCodes)
	return emailSettingsView{
		Enabled: asBool(enabled), Revision: revision.Int64, Configured: asBool(configured),
		SMTPHost: nullStringPointer(host), SMTPPort: portValue, SMTPSecure: asBool(secure),
		SMTPUser: nullStringPointer(user), FromAddress: nullStringPointer(from),
		Recipients: recipientList, Subscriptions: subscriptions, Alerts: alerts,
		UpdatedAt: updatedAt, Available: availableTasksFor(subscriptions, alerts),
	}, nil
}

type feishuCurrent struct {
	enabled, personalEnabled, strategyEnabled    bool
	webhook, signSecret                          sql.NullString
	personalWebhook, personalSecret              sql.NullString
	strategyWebhook, strategySecret              sql.NullString
	revision, personalRevision, strategyRevision int64
}

func (a *API) updateFeishuSettings(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	allowed := map[string]bool{
		"enabled": true, "job_codes": true, "base_revision": true,
		"webhook": true, "sign_secret": true,
		"personal_enabled": true, "personal_webhook": true, "personal_sign_secret": true,
		"strategy_enabled": true, "strategy_webhook": true, "strategy_sign_secret": true,
	}
	unknown := []string{}
	for key := range body {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return 0, nil, httpserver.BadRequest("包含未知字段：" + strings.Join(unknown, ","))
	}
	if _, exists := body["job_codes"]; exists {
		return 0, nil, httpserver.BadRequest("订阅迁移需逐项核对，暂不接受直接改 job_codes")
	}
	enabled, err := optionalBool(body, "enabled")
	if err != nil {
		return 0, nil, err
	}
	personalEnabled, err := optionalBool(body, "personal_enabled")
	if err != nil {
		return 0, nil, err
	}
	strategyEnabled, err := optionalBool(body, "strategy_enabled")
	if err != nil {
		return 0, nil, err
	}
	var baseRevision *int64
	if raw, exists := body["base_revision"]; exists {
		number, ok := raw.(float64)
		if !ok || number != float64(int64(number)) {
			return 0, nil, httpserver.BadRequest("base_revision 必须是数字")
		}
		value := int64(number)
		baseRevision = &value
	}
	type secretPatch struct {
		set   bool
		value any
	}
	secretPatches := map[string]secretPatch{}
	for _, key := range []string{
		"webhook", "sign_secret", "personal_webhook", "personal_sign_secret",
		"strategy_webhook", "strategy_sign_secret",
	} {
		raw, exists := body[key]
		if !exists {
			continue
		}
		if raw == nil {
			secretPatches[key] = secretPatch{set: true, value: nil}
			continue
		}
		text, ok := raw.(string)
		if !ok {
			return 0, nil, httpserver.BadRequest(key + " 必须是字符串或 null")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		secretPatches[key] = secretPatch{set: true, value: text}
	}

	err = a.tx(r.Context(), func(tx *sql.Tx) error {
		var current feishuCurrent
		var enabledValue, personalEnabledValue, strategyEnabledValue any
		var revision, personalRevision, strategyRevision sql.NullInt64
		err := tx.QueryRowContext(r.Context(), `
			SELECT enabled, webhook, sign_secret, personal_enabled, personal_webhook,
			       personal_sign_secret, strategy_enabled, strategy_webhook, strategy_sign_secret,
			       revision, personal_revision, strategy_revision
			  FROM notification_setting WHERE singleton = 1`).Scan(
			&enabledValue, &current.webhook, &current.signSecret,
			&personalEnabledValue, &current.personalWebhook, &current.personalSecret,
			&strategyEnabledValue, &current.strategyWebhook, &current.strategySecret,
			&revision, &personalRevision, &strategyRevision,
		)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		current.enabled = asBool(enabledValue)
		current.personalEnabled = asBool(personalEnabledValue)
		current.strategyEnabled = asBool(strategyEnabledValue)
		current.revision = revision.Int64
		current.personalRevision = personalRevision.Int64
		current.strategyRevision = strategyRevision.Int64
		if baseRevision != nil && current.revision != *baseRevision {
			return &httpserver.APIError{
				HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT",
				Message: "飞书设置已被修改（当前 revision " + strconv.FormatInt(current.revision, 10) + "），请刷新后重试",
			}
		}
		if enabled != nil {
			current.enabled = *enabled
		}
		if personalEnabled != nil {
			current.personalEnabled = *personalEnabled
		}
		if strategyEnabled != nil {
			current.strategyEnabled = *strategyEnabled
		}
		applySecret := func(name string, target *sql.NullString) {
			patch, exists := secretPatches[name]
			if !exists {
				return
			}
			if patch.value == nil {
				*target = sql.NullString{}
			} else {
				*target = sql.NullString{String: patch.value.(string), Valid: true}
			}
		}
		applySecret("webhook", &current.webhook)
		applySecret("sign_secret", &current.signSecret)
		applySecret("personal_webhook", &current.personalWebhook)
		applySecret("personal_sign_secret", &current.personalSecret)
		applySecret("strategy_webhook", &current.strategyWebhook)
		applySecret("strategy_sign_secret", &current.strategySecret)

		var previous feishuCurrent
		var oldEnabled, oldPersonal, oldStrategy any
		var oldRevision, oldPersonalRevision, oldStrategyRevision sql.NullInt64
		_ = tx.QueryRowContext(r.Context(), `
			SELECT enabled, webhook, sign_secret, personal_enabled, personal_webhook,
			       personal_sign_secret, strategy_enabled, strategy_webhook, strategy_sign_secret,
			       revision, personal_revision, strategy_revision
			  FROM notification_setting WHERE singleton = 1`).Scan(
			&oldEnabled, &previous.webhook, &previous.signSecret,
			&oldPersonal, &previous.personalWebhook, &previous.personalSecret,
			&oldStrategy, &previous.strategyWebhook, &previous.strategySecret,
			&oldRevision, &oldPersonalRevision, &oldStrategyRevision,
		)
		previous.enabled = asBool(oldEnabled)
		previous.personalEnabled = asBool(oldPersonal)
		previous.strategyEnabled = asBool(oldStrategy)
		previous.revision = oldRevision.Int64
		previous.personalRevision = oldPersonalRevision.Int64
		previous.strategyRevision = oldStrategyRevision.Int64
		rowExisted := oldRevision.Valid

		mainChanged := current.enabled != previous.enabled ||
			!nullStringEqual(current.webhook, previous.webhook) ||
			!nullStringEqual(current.signSecret, previous.signSecret)
		personalChanged := current.personalEnabled != previous.personalEnabled ||
			!nullStringEqual(current.personalWebhook, previous.personalWebhook) ||
			!nullStringEqual(current.personalSecret, previous.personalSecret)
		strategyChanged := current.strategyEnabled != previous.strategyEnabled ||
			!nullStringEqual(current.strategyWebhook, previous.strategyWebhook) ||
			!nullStringEqual(current.strategySecret, previous.strategySecret)
		if !mainChanged && !personalChanged && !strategyChanged {
			return nil
		}
		newRevision := previous.revision
		newPersonalRevision := previous.personalRevision
		newStrategyRevision := previous.strategyRevision
		if !rowExisted {
			newRevision = 1
			newPersonalRevision = 1
			newStrategyRevision = 1
		} else if mainChanged {
			newRevision++
		}
		if rowExisted && personalChanged {
			newPersonalRevision++
		}
		if rowExisted && strategyChanged {
			newStrategyRevision++
		}
		jobCodes, err := a.storeJSON([]string{})
		if err != nil {
			return err
		}
		alertCodes, err := a.storeJSON([]string{})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `
			INSERT INTO notification_setting
			  (singleton, enabled, webhook, sign_secret, revision, updated_at, job_codes,
			   personal_enabled, personal_webhook, personal_sign_secret, strategy_enabled,
			   strategy_webhook, strategy_sign_secret, personal_revision, strategy_revision, alert_codes)
			VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(singleton) DO UPDATE SET
			  enabled = excluded.enabled,
			  webhook = excluded.webhook,
			  sign_secret = excluded.sign_secret,
			  revision = excluded.revision,
			  updated_at = excluded.updated_at,
			  personal_enabled = excluded.personal_enabled,
			  personal_webhook = excluded.personal_webhook,
			  personal_sign_secret = excluded.personal_sign_secret,
			  strategy_enabled = excluded.strategy_enabled,
			  strategy_webhook = excluded.strategy_webhook,
			  strategy_sign_secret = excluded.strategy_sign_secret,
			  personal_revision = excluded.personal_revision,
			  strategy_revision = excluded.strategy_revision`,
			current.enabled, nullableString(current.webhook), nullableString(current.signSecret),
			newRevision, nowISO(), jobCodes,
			current.personalEnabled, nullableString(current.personalWebhook), nullableString(current.personalSecret),
			current.strategyEnabled, nullableString(current.strategyWebhook), nullableString(current.strategySecret),
			newPersonalRevision, newStrategyRevision, alertCodes)
		if err != nil {
			return err
		}
		if personalChanged {
			if _, err := tx.ExecContext(r.Context(), `
				UPDATE notification_delivery SET status='cancelled', lease_until=NULL,
				  error='个人消息凭据已变更，请等待新的结果'
				 WHERE channel='personal' AND status IN ('pending','failed')`); err != nil {
				return err
			}
		}
		if strategyChanged {
			if _, err := tx.ExecContext(r.Context(), `
				UPDATE notification_delivery SET status='cancelled', lease_until=NULL,
				  error='策略通道凭据已变更，请等待新的任务结果'
				 WHERE channel='strategy' AND status IN ('pending','failed')`); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	payload, err := a.getFeishuSettings(r)
	return http.StatusOK, payload, err
}

func nullableString(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}

func nullStringEqual(left, right sql.NullString) bool {
	if left.Valid != right.Valid {
		return false
	}
	return !left.Valid || left.String == right.String
}

type emailCurrent struct {
	enabled    bool
	revision   int64
	host       sql.NullString
	port       sql.NullInt64
	secure     bool
	user       sql.NullString
	password   sql.NullString
	from       sql.NullString
	recipients []string
}

func (a *API) updateEmailSettings(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	allowed := map[string]bool{
		"enabled": true, "smtp_host": true, "smtp_port": true, "smtp_secure": true,
		"smtp_user": true, "smtp_password": true, "from_address": true,
		"recipients": true, "base_revision": true,
	}
	unknown := []string{}
	for key := range body {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return 0, nil, httpserver.BadRequest("包含未知字段：" + strings.Join(unknown, ","))
	}
	enabled, err := optionalBool(body, "enabled")
	if err != nil {
		return 0, nil, err
	}
	secure, err := optionalBool(body, "smtp_secure")
	if err != nil {
		return 0, nil, err
	}
	var baseRevision *int64
	if raw, exists := body["base_revision"]; exists {
		number, ok := raw.(float64)
		if !ok || number != float64(int64(number)) {
			return 0, nil, httpserver.BadRequest("base_revision 必须是数字")
		}
		value := int64(number)
		baseRevision = &value
	}
	textPatches := map[string]struct {
		set   bool
		value any
	}{}
	for _, key := range []string{"smtp_host", "smtp_user", "from_address"} {
		raw, exists := body[key]
		if !exists {
			continue
		}
		if raw == nil {
			textPatches[key] = struct {
				set   bool
				value any
			}{set: true, value: nil}
			continue
		}
		text, ok := raw.(string)
		if !ok {
			return 0, nil, httpserver.BadRequest(key + " 必须是字符串或 null")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		textPatches[key] = struct {
			set   bool
			value any
		}{set: true, value: text}
	}
	var passwordPatch struct {
		set   bool
		value any
	}
	if raw, exists := body["smtp_password"]; exists {
		passwordPatch.set = true
		if raw == nil {
			passwordPatch.value = nil
		} else {
			text, ok := raw.(string)
			if !ok {
				return 0, nil, httpserver.BadRequest("smtp_password 必须是字符串或 null")
			}
			text = strings.TrimSpace(text)
			if text != "" {
				passwordPatch.value = text
			} else {
				passwordPatch.set = false
			}
		}
	}
	var portPatch struct {
		set   bool
		value *int64
	}
	if raw, exists := body["smtp_port"]; exists {
		portPatch.set = true
		if raw != nil {
			number, ok := raw.(float64)
			if !ok || number != float64(int64(number)) || int64(number) <= 0 || int64(number) > 65535 {
				return 0, nil, httpserver.BadRequest("smtp_port 必须是 1–65535 的整数")
			}
			value := int64(number)
			portPatch.value = &value
		}
	}
	var recipientsPatch struct {
		set   bool
		value []string
	}
	if raw, exists := body["recipients"]; exists {
		recipientsPatch.set = true
		values, ok := raw.([]any)
		if !ok {
			return 0, nil, httpserver.BadRequest("recipients 必须是字符串数组")
		}
		seen := map[string]bool{}
		for _, rawValue := range values {
			value, ok := rawValue.(string)
			if !ok {
				return 0, nil, httpserver.BadRequest("recipients 必须是字符串数组")
			}
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if !emailAddressPattern.MatchString(value) {
				return 0, nil, httpserver.BadRequest("收件人地址不合法：" + value)
			}
			if !seen[value] {
				seen[value] = true
				recipientsPatch.value = append(recipientsPatch.value, value)
			}
		}
	}

	err = a.tx(r.Context(), func(tx *sql.Tx) error {
		var previous emailCurrent
		var oldEnabled, oldSecure any
		var oldRevision sql.NullInt64
		var oldRecipients sql.NullString
		err := tx.QueryRowContext(r.Context(), `
			SELECT enabled, revision, smtp_host, smtp_port, smtp_secure, smtp_user,
			       smtp_password, from_address, recipients
			  FROM email_notification_setting WHERE singleton = 1`).Scan(
			&oldEnabled, &oldRevision, &previous.host, &previous.port, &oldSecure,
			&previous.user, &previous.password, &previous.from, &oldRecipients,
		)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		previous.enabled = asBool(oldEnabled)
		previous.secure = true
		if oldSecure != nil {
			previous.secure = asBool(oldSecure)
		}
		previous.revision = oldRevision.Int64
		previous.recipients, err = a.stringArray(r.Context(), oldRecipients)
		if err != nil {
			return err
		}
		if baseRevision != nil && previous.revision != *baseRevision {
			return &httpserver.APIError{
				HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT",
				Message: "邮件设置已被修改（当前 revision " + strconv.FormatInt(previous.revision, 10) + "），请刷新后重试",
			}
		}
		next := previous
		if enabled != nil {
			next.enabled = *enabled
		}
		if secure != nil {
			next.secure = *secure
		}
		applyText := func(name string, target *sql.NullString) {
			patch, exists := textPatches[name]
			if !exists {
				return
			}
			if patch.value == nil {
				*target = sql.NullString{}
			} else {
				*target = sql.NullString{String: patch.value.(string), Valid: true}
			}
		}
		applyText("smtp_host", &next.host)
		applyText("smtp_user", &next.user)
		applyText("from_address", &next.from)
		if portPatch.set {
			if portPatch.value == nil {
				next.port = sql.NullInt64{}
			} else {
				next.port = sql.NullInt64{Int64: *portPatch.value, Valid: true}
			}
		}
		if passwordPatch.set {
			if passwordPatch.value == nil {
				next.password = sql.NullString{}
			} else {
				next.password = sql.NullString{String: passwordPatch.value.(string), Valid: true}
			}
		}
		if recipientsPatch.set {
			next.recipients = recipientsPatch.value
		}
		changed := next.enabled != previous.enabled || next.secure != previous.secure ||
			!nullStringEqual(next.host, previous.host) || next.port.Valid != previous.port.Valid ||
			(next.port.Valid && next.port.Int64 != previous.port.Int64) ||
			!nullStringEqual(next.user, previous.user) || !nullStringEqual(next.password, previous.password) ||
			!nullStringEqual(next.from, previous.from) || !equalStrings(next.recipients, previous.recipients)
		if !changed {
			return nil
		}
		recipients, err := a.storeJSON(next.recipients)
		if err != nil {
			return err
		}
		jobCodes, err := a.storeJSON([]string{})
		if err != nil {
			return err
		}
		alertCodes, err := a.storeJSON([]string{})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `
			INSERT INTO email_notification_setting
			  (singleton, enabled, smtp_host, smtp_port, smtp_secure, smtp_user, smtp_password,
			   from_address, recipients, job_codes, revision, updated_at, alert_codes)
			VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(singleton) DO UPDATE SET
			  enabled = excluded.enabled, smtp_host = excluded.smtp_host,
			  smtp_port = excluded.smtp_port, smtp_secure = excluded.smtp_secure,
			  smtp_user = excluded.smtp_user, smtp_password = excluded.smtp_password,
			  from_address = excluded.from_address, recipients = excluded.recipients,
			  revision = excluded.revision, updated_at = excluded.updated_at`,
			next.enabled, nullableString(next.host), nullableInt64(next.port), next.secure,
			nullableString(next.user), nullableString(next.password), nullableString(next.from),
			recipients, jobCodes, previous.revision+1, nowISO(), alertCodes)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	payload, err := a.getEmailSettings(r)
	return http.StatusOK, payload, err
}

var emailAddressPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

func nullableInt64(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

type subscriptionUpdateResult struct {
	Added         []string             `json:"added"`
	Removed       []string             `json:"removed"`
	Skipped       []map[string]string  `json:"skipped"`
	Subscriptions []subscriptionStatus `json:"subscriptions"`
	Alerts        []string             `json:"alerts"`
}

func (a *API) updateSubscriptions(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	allowed := map[string]bool{"add": true, "remove": true, "channel": true, "event": true}
	unknown := []string{}
	for key := range body {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return 0, nil, httpserver.BadRequest("包含未知字段：" + strings.Join(unknown, ","))
	}
	readList := func(key string) ([]string, error) {
		raw, exists := body[key]
		if !exists {
			return []string{}, nil
		}
		values, ok := raw.([]any)
		if !ok {
			return nil, httpserver.BadRequest(key + " 必须是字符串数组")
		}
		result := make([]string, 0, len(values))
		for _, rawValue := range values {
			value, ok := rawValue.(string)
			if !ok {
				return nil, httpserver.BadRequest(key + " 必须是字符串数组")
			}
			result = append(result, value)
		}
		return result, nil
	}
	add, err := readList("add")
	if err != nil {
		return 0, nil, err
	}
	remove, err := readList("remove")
	if err != nil {
		return 0, nil, err
	}
	channel := "feishu"
	if raw, exists := body["channel"]; exists {
		text, ok := raw.(string)
		if !ok || (text != "feishu" && text != "email") {
			return 0, nil, httpserver.BadRequest("channel 只能是 feishu 或 email")
		}
		channel = text
	}
	event := "conclusion"
	if raw, exists := body["event"]; exists {
		text, ok := raw.(string)
		if !ok || (text != "conclusion" && text != "alert") {
			return 0, nil, httpserver.BadRequest("event 只能是 conclusion 或 alert")
		}
		event = text
	}
	table := "notification_setting"
	if channel == "email" {
		table = "email_notification_setting"
	}
	column := "job_codes"
	if event == "alert" {
		column = "alert_codes"
	}
	result := subscriptionUpdateResult{
		Added: []string{}, Removed: []string{}, Skipped: []map[string]string{},
		Subscriptions: []subscriptionStatus{}, Alerts: []string{},
	}
	err = a.tx(r.Context(), func(tx *sql.Tx) error {
		var jobCodes, alertCodes sql.NullString
		err := tx.QueryRowContext(r.Context(),
			`SELECT job_codes, alert_codes FROM `+table+` WHERE singleton = 1`).Scan(&jobCodes, &alertCodes)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		currentCodes, err := a.stringArray(r.Context(), jobCodes)
		if err != nil {
			return err
		}
		currentAlerts, err := a.stringArray(r.Context(), alertCodes)
		if err != nil {
			return err
		}
		existing := currentCodes
		if event == "alert" {
			existing = currentAlerts
		}
		addSet := map[string]bool{}
		for _, rawCode := range add {
			code := strings.TrimSpace(rawCode)
			if code == "" {
				continue
			}
			if !scheduledTaskCodes[code] {
				result.Skipped = append(result.Skipped, map[string]string{
					"code": code, "reason": "不是已登记的新任务，不能订阅",
				})
				continue
			}
			if containsString(existing, code) || addSet[code] {
				continue
			}
			addSet[code] = true
			result.Added = append(result.Added, code)
		}
		removeSet := map[string]bool{}
		removedReported := map[string]bool{}
		for _, rawCode := range remove {
			code := strings.TrimSpace(rawCode)
			if code == "" {
				continue
			}
			removeSet[code] = true
			if containsString(existing, code) && !removedReported[code] {
				removedReported[code] = true
				result.Removed = append(result.Removed, code)
			}
		}
		preserved := make([]string, 0, len(existing)+len(result.Added))
		for _, code := range existing {
			if !scheduledTaskCodes[code] || !removeSet[code] {
				preserved = append(preserved, code)
			}
		}
		next := append([]string{}, preserved...)
		seen := map[string]bool{}
		for _, code := range next {
			seen[code] = true
		}
		for _, code := range result.Added {
			if !seen[code] {
				seen[code] = true
				next = append(next, code)
			}
		}
		nextJSON, err := a.storeJSON(next)
		if err != nil {
			return err
		}
		var exists int
		existsErr := tx.QueryRowContext(r.Context(),
			`SELECT 1 FROM `+table+` WHERE singleton = 1`).Scan(&exists)
		if existsErr == sql.ErrNoRows {
			emptyJSON, err := a.storeJSON([]string{})
			if err != nil {
				return err
			}
			if channel == "email" {
				_, err = tx.ExecContext(r.Context(), `
					INSERT INTO email_notification_setting
					  (singleton, enabled, smtp_secure, recipients, job_codes, alert_codes, revision, updated_at)
					VALUES (1, 0, 1, ?, ?, ?, 0, ?)`,
					emptyJSON, emptyJSON, emptyJSON, nowISO())
			} else {
				_, err = tx.ExecContext(r.Context(), `
					INSERT INTO notification_setting
					  (singleton, enabled, job_codes, alert_codes, revision, personal_revision, strategy_revision, updated_at)
					VALUES (1, 0, ?, ?, 0, 0, 0, ?)`,
					emptyJSON, emptyJSON, nowISO())
			}
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(r.Context(),
			`UPDATE `+table+` SET `+column+` = ?, updated_at = ? WHERE singleton = 1`,
			nextJSON, nowISO()); err != nil {
			return err
		}
		if len(result.Removed) > 0 {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(result.Removed)), ",")
			args := make([]any, 0, len(result.Removed)+2)
			for _, code := range result.Removed {
				args = append(args, code)
			}
			if channel == "email" {
				kind := "agent_result"
				if event == "alert" {
					kind = "alert"
				}
				execArgs := []any{"已取消该任务的邮件订阅"}
				execArgs = append(execArgs, args...)
				execArgs = append(execArgs, kind)
				_, err = tx.ExecContext(r.Context(), `
					UPDATE email_delivery SET status = 'cancelled', lease_until = NULL, error = ?
					 WHERE status IN ('pending','failed') AND task_code IN (`+placeholders+`) AND kind = ?`,
					execArgs...)
			} else {
				if event == "alert" {
					_, err = tx.ExecContext(r.Context(), `
						UPDATE notification_delivery SET status = 'cancelled', lease_until = NULL,
						  error = '已取消该任务的消息订阅'
						 WHERE status IN ('pending','failed') AND kind LIKE 'alert:%'
						   AND substr(kind, 7) IN (`+placeholders+`)`, args...)
				} else {
					_, err = tx.ExecContext(r.Context(), `
						UPDATE notification_delivery SET status = 'cancelled', lease_until = NULL,
						  error = '已取消该任务的消息订阅'
						 WHERE status IN ('pending','failed') AND kind IN (`+placeholders+`)`, args...)
				}
			}
			if err != nil {
				return err
			}
		}
		if event == "alert" {
			result.Alerts = next
		} else {
			result.Subscriptions = subscriptionStatuses(next)
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]any{
		"added": result.Added, "removed": result.Removed, "skipped": result.Skipped,
		"subscriptions": result.Subscriptions, "alerts": result.Alerts,
		"channel": channel, "event": event,
	}, nil
}

type deliveryHistoryRecord struct {
	Channel  string  `json:"channel"`
	Status   string  `json:"status"`
	SentAt   *string `json:"sent_at"`
	OutputID *string `json:"output_id"`
	Subject  *string `json:"subject"`
	sortAt   string
}

func (a *API) messageHistory(r *http.Request) (any, error) {
	limit := looseQueryInt(firstQuery(queryMap(r), "limit"), 20)
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	feishuRows, err := db.QueryContext(r.Context(), `
		SELECT channel, status, sent_at, output_id, created_at
		  FROM notification_delivery ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer feishuRows.Close()
	merged := make([]deliveryHistoryRecord, 0)
	labels := map[string]string{"main": "feishu_main", "personal": "feishu_personal", "strategy": "feishu_strategy"}
	for feishuRows.Next() {
		var channel, status, sent, output, created sql.NullString
		if err := feishuRows.Scan(&channel, &status, &sent, &output, &created); err != nil {
			return nil, err
		}
		label := labels[channel.String]
		if label == "" {
			label = "feishu_main"
		}
		sortAt := created.String
		if sent.Valid {
			sortAt = sent.String
		}
		merged = append(merged, deliveryHistoryRecord{
			Channel: label, Status: status.String, SentAt: asISOTime(sent.String),
			OutputID: nullStringPointer(output), Subject: nil, sortAt: sortAt,
		})
	}
	if err := feishuRows.Err(); err != nil {
		return nil, err
	}
	emailRows, err := db.QueryContext(r.Context(), `
		SELECT status, sent_at, output_id, subject, created_at
		  FROM email_delivery ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer emailRows.Close()
	for emailRows.Next() {
		var status, sent, output, subject, created sql.NullString
		if err := emailRows.Scan(&status, &sent, &output, &subject, &created); err != nil {
			return nil, err
		}
		sortAt := created.String
		if sent.Valid {
			sortAt = sent.String
		}
		merged = append(merged, deliveryHistoryRecord{
			Channel: "email", Status: status.String, SentAt: asISOTime(sent.String),
			OutputID: nullStringPointer(output), Subject: nullStringPointer(subject), sortAt: sortAt,
		})
	}
	if err := emailRows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(merged, func(left, right int) bool {
		leftTime, leftOK := parseStoredTime(merged[left].sortAt)
		rightTime, rightOK := parseStoredTime(merged[right].sortAt)
		if leftOK && rightOK {
			return leftTime.After(rightTime)
		}
		return merged[left].sortAt > merged[right].sortAt
	})
	if len(merged) > limit {
		merged = merged[:limit]
	}
	result := make([]map[string]any, 0, len(merged))
	for _, item := range merged {
		result = append(result, map[string]any{
			"channel": item.Channel, "status": item.Status, "sent_at": item.SentAt,
			"output_id": item.OutputID, "subject": item.Subject,
		})
	}
	return result, nil
}

func looseQueryInt(raw string, fallback int) int {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

type emailDeliveryRow struct {
	ID            string  `json:"id"`
	TaskCode      *string `json:"task_code"`
	EventKey      *string `json:"event_key"`
	Kind          string  `json:"kind"`
	Subject       string  `json:"subject"`
	Status        string  `json:"status"`
	Attempts      int64   `json:"attempts"`
	Error         *string `json:"error"`
	CreatedAt     *string `json:"created_at"`
	SentAt        *string `json:"sent_at"`
	NextAttemptAt *string `json:"next_attempt_at"`
}

func (a *API) emailDeliveries(r *http.Request) (any, error) {
	q := queryMap(r)
	limit := looseQueryInt(firstQuery(q, "limit"), 20)
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	before := strings.TrimSpace(firstQuery(q, "before"))
	if before != "" && !digitsOnly(before) {
		return nil, httpserver.BadRequest("before 必须是数字")
	}
	status := strings.TrimSpace(firstQuery(q, "status"))
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	query := `
		SELECT CAST(id AS TEXT), task_code, event_key, kind, subject, status, attempts,
		       error, created_at, sent_at, next_attempt_at
		  FROM email_delivery WHERE 1 = 1`
	args := []any{}
	if before != "" {
		query += " AND id < ?"
		args = append(args, before)
	}
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]emailDeliveryRow, 0, limit)
	more := false
	for rows.Next() {
		item, err := scanEmailDelivery(rows)
		if err != nil {
			return nil, err
		}
		if len(items) >= limit {
			more = true
			break
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var nextCursor any
	if more && len(items) > 0 {
		nextCursor = items[len(items)-1].ID
	}
	return map[string]any{"items": items, "next_cursor": nextCursor}, nil
}

func scanEmailDelivery(row rowScanner) (emailDeliveryRow, error) {
	var item emailDeliveryRow
	var taskCode, eventKey, subject, errorText, created, sent, next any
	var attempts sql.NullInt64
	if err := row.Scan(
		&item.ID, &taskCode, &eventKey, &item.Kind, &subject, &item.Status,
		&attempts, &errorText, &created, &sent, &next,
	); err != nil {
		return item, err
	}
	item.TaskCode = asStringPtr(taskCode)
	item.EventKey = asStringPtr(eventKey)
	item.Subject = asString(subject)
	item.Attempts = attempts.Int64
	item.Error = asStringPtr(errorText)
	item.CreatedAt = asISOTime(created)
	item.SentAt = asISOTime(sent)
	item.NextAttemptAt = asISOTime(next)
	return item, nil
}

const testEmailSubject = "hi-stock 邮件推送测试"

var testEmailContent = strings.Join([]string{
	"hi-stock 邮件推送测试",
	"这是一条连接验证消息，不包含持仓、标的池或任务内容。",
	"收到此邮件表示当前 SMTP 配置可用。",
}, "\n")

func (a *API) queueTestEmail(w http.ResponseWriter, r *http.Request) (int, any, error) {
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	revision, ready, err := a.emailReady(r.Context(), db)
	if err != nil {
		return 0, nil, err
	}
	if !ready {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusBadRequest, Code: "EMAIL_NOT_CONFIGURED",
			Message: "请先保存完整的 SMTP 邮件配置（主机、端口、账号、密码、发件人、收件人）",
		}
	}
	var id int64
	now := nowISO()
	err = db.QueryRowContext(r.Context(), `
		INSERT INTO email_delivery
		  (kind, subject, content, status, attempts, next_attempt_at, lease_until, error, channel_revision, created_at)
		VALUES ('test', ?, ?, 'pending', 0, ?, NULL, NULL, ?, ?) RETURNING id`,
		testEmailSubject, testEmailContent, now, revision, now).Scan(&id)
	if err != nil {
		return 0, nil, err
	}
	row, err := a.emailDeliveryByID(r.Context(), db, strconv.FormatInt(id, 10))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusAccepted, row, nil
}

func (a *API) retryEmailDelivery(w http.ResponseWriter, r *http.Request) (int, any, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !digitsOnly(id) {
		return 0, nil, httpserver.BadRequest("id 必须是数字")
	}
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	row := db.QueryRowContext(r.Context(), `
		SELECT delivery.kind, delivery.status, delivery.task_code, delivery.created_at,
		       delivery.channel_revision, setting.revision, setting.enabled,
		       setting.job_codes, setting.smtp_host, setting.smtp_port, setting.smtp_user,
		       setting.smtp_password, setting.from_address, setting.recipients
		  FROM email_delivery delivery
		  LEFT JOIN email_notification_setting setting ON setting.singleton = 1
		 WHERE delivery.id = ?`, id)
	var kind, status, taskCode, createdAt, jobCodes, host, user, password, from, recipients sql.NullString
	var channelRevision, revision, port sql.NullInt64
	var enabled any
	if err := row.Scan(
		&kind, &status, &taskCode, &createdAt, &channelRevision, &revision, &enabled,
		&jobCodes, &host, &port, &user, &password, &from, &recipients,
	); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil, &httpserver.APIError{
				HTTPStatus: http.StatusConflict, Code: "EMAIL_RETRY_NOT_ALLOWED",
				Message: "仅可补发一天内、当前配置下仍然订阅的失败邮件；请检查启用状态、任务订阅与配置版本",
			}
		}
		return 0, nil, err
	}
	allowed := false
	if jobCodes.Valid && host.Valid && port.Valid && user.Valid && password.Valid && from.Valid && recipients.Valid {
		recipientList, _ := a.stringArray(r.Context(), recipients)
		ready := host.String != "" && port.Int64 > 0 && user.String != "" && password.String != "" &&
			from.String != "" && len(recipientList) > 0
		sameRevision := channelRevision.Valid && revision.Valid && channelRevision.Int64 == revision.Int64
		recent := false
		if at, ok := parseStoredTime(createdAt.String); ok {
			recent = time.Since(at) <= 24*time.Hour
		}
		switch kind.String {
		case "test":
			allowed = ready && sameRevision && recent
		case "agent_result":
			codes, _ := a.stringArray(r.Context(), jobCodes)
			allowed = ready && sameRevision && recent && asBool(enabled) &&
				taskCode.Valid && containsString(codes, taskCode.String)
		}
	}
	if !allowed || status.String != "failed" {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "EMAIL_RETRY_NOT_ALLOWED",
			Message: "仅可补发一天内、当前配置下仍然订阅的失败邮件；请检查启用状态、任务订阅与配置版本",
		}
	}
	if _, err := db.ExecContext(r.Context(), `
		UPDATE email_delivery SET status = 'pending', attempts = 0, next_attempt_at = ?,
		       lease_until = NULL, error = NULL WHERE id = ? AND status = 'failed'`,
		nowISO(), id); err != nil {
		return 0, nil, err
	}
	payload, err := a.emailDeliveryByID(r.Context(), db, id)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, payload, nil
}

func (a *API) emailReady(ctx context.Context, db *sql.DB) (int64, bool, error) {
	row := db.QueryRowContext(ctx, `
		SELECT revision, smtp_host, smtp_port, smtp_user, smtp_password, from_address, recipients
		  FROM email_notification_setting WHERE singleton = 1`)
	var revision, port sql.NullInt64
	var host, user, password, from, recipients sql.NullString
	if err := row.Scan(&revision, &host, &port, &user, &password, &from, &recipients); err != nil {
		if err == sql.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, err
	}
	recipientList, err := a.stringArray(ctx, recipients)
	if err != nil {
		return 0, false, err
	}
	ready := host.String != "" && port.Int64 > 0 && user.String != "" &&
		password.String != "" && from.String != "" && len(recipientList) > 0
	return revision.Int64, ready, nil
}

func (a *API) emailDeliveryByID(ctx context.Context, db *sql.DB, id string) (emailDeliveryRow, error) {
	row := db.QueryRowContext(ctx, `
		SELECT CAST(id AS TEXT), task_code, event_key, kind, subject, status, attempts,
		       error, created_at, sent_at, next_attempt_at
		  FROM email_delivery WHERE id = ?`, id)
	return scanEmailDelivery(row)
}
