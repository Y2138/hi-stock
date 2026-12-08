package market

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

var llmProviderKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

var llmProtocols = []string{"openai-completions", "openai-responses", "anthropic-messages"}

type systemSettingsView struct {
	HithinkAPIKeyConfigured bool   `json:"hithink_api_key_configured"`
	UpdatedAt               string `json:"updated_at"`
}

func (a *API) systemSettings(r *http.Request) (any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(r.Context(), `
		SELECT (hithink_api_key IS NOT NULL AND length(hithink_api_key) > 0), updated_at
		  FROM system_setting WHERE singleton = 1`)
	var configured any
	var updated sql.NullString
	if err := row.Scan(&configured, &updated); err != nil {
		if err == sql.ErrNoRows {
			return systemSettingsView{HithinkAPIKeyConfigured: false, UpdatedAt: epochISO}, nil
		}
		return nil, err
	}
	updatedAt := epochISO
	if value := asISOTime(updated.String); value != nil {
		updatedAt = *value
	}
	return systemSettingsView{HithinkAPIKeyConfigured: asBool(configured), UpdatedAt: updatedAt}, nil
}

func (a *API) updateSystemSettings(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	unknown := make([]string, 0)
	for key := range body {
		if key != "hithink_api_key" {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		return 0, nil, httpserver.BadRequest("包含未知字段：" + strings.Join(unknown, ","))
	}
	raw, ok := body["hithink_api_key"]
	if !ok {
		return 0, nil, httpserver.BadRequest("hithink_api_key 必须是字符串")
	}
	value, ok := raw.(string)
	if !ok {
		return 0, nil, httpserver.BadRequest("hithink_api_key 必须是字符串")
	}
	value = strings.TrimSpace(value)
	if len(value) > 4096 {
		return 0, nil, httpserver.BadRequest("hithink_api_key 过长")
	}
	var stored any
	if value == "" {
		stored = nil
	} else {
		stored = value
	}
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	if _, err := db.ExecContext(r.Context(), `
		INSERT INTO system_setting (singleton, hithink_api_key, updated_at, memory_policy)
		VALUES (1, ?, ?, '{}')
		ON CONFLICT(singleton) DO UPDATE SET
		  hithink_api_key = excluded.hithink_api_key,
		  updated_at = excluded.updated_at`, stored, nowISO()); err != nil {
		return 0, nil, err
	}
	payload, err := a.systemSettings(r)
	return http.StatusOK, payload, err
}

func readObjectBody(r *http.Request) (map[string]any, error) {
	var body map[string]any
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, httpserver.BadRequest("请求体必须是对象")
	}
	return body, nil
}

func requiredBodyString(body map[string]any, key string) (string, error) {
	raw, ok := body[key]
	if !ok {
		return "", httpserver.BadRequest(key + " 必须是非空字符串")
	}
	value, ok := raw.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", httpserver.BadRequest(key + " 必须是非空字符串")
	}
	return strings.TrimSpace(value), nil
}

func optionalBodyString(body map[string]any, key string) (*string, bool, error) {
	raw, exists := body[key]
	if !exists {
		return nil, false, nil
	}
	value, ok := raw.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return nil, true, httpserver.BadRequest(key + " 必须是非空字符串")
	}
	trimmed := strings.TrimSpace(value)
	return &trimmed, true, nil
}

func optionalBool(body map[string]any, key string) (*bool, error) {
	raw, exists := body[key]
	if !exists {
		return nil, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return nil, httpserver.BadRequest(key + " 必须是布尔值")
	}
	return &value, nil
}

func optionalPositiveInt(body map[string]any, key string) (*int64, error) {
	raw, exists := body[key]
	if !exists {
		return nil, nil
	}
	number, ok := raw.(float64)
	if !ok || number != float64(int64(number)) || int64(number) <= 0 {
		return nil, httpserver.BadRequest(key + " 必须是正整数")
	}
	value := int64(number)
	return &value, nil
}

type llmModelRow struct {
	ID              string   `json:"id"`
	ProviderID      string   `json:"provider_id"`
	ModelKey        string   `json:"model_key"`
	Name            string   `json:"name"`
	InputModalities []string `json:"input_modalities"`
	Reasoning       bool     `json:"reasoning"`
	ContextWindow   int64    `json:"context_window"`
	MaxTokens       int64    `json:"max_tokens"`
	Enabled         bool     `json:"enabled"`
	CreatedAt       *string  `json:"created_at"`
	UpdatedAt       *string  `json:"updated_at"`
}

type llmProviderRow struct {
	ID               string        `json:"id"`
	ProviderKey      string        `json:"provider_key"`
	Name             string        `json:"name"`
	APIProtocol      string        `json:"api_protocol"`
	BaseURL          string        `json:"base_url"`
	APIKeyConfigured bool          `json:"api_key_configured"`
	Enabled          bool          `json:"enabled"`
	CreatedAt        *string       `json:"created_at"`
	UpdatedAt        *string       `json:"updated_at"`
	Models           []llmModelRow `json:"models"`
}

type llmListPayload struct {
	Providers     []llmProviderRow `json:"providers"`
	ActiveModelID *string          `json:"active_model_id"`
	Protocols     []string         `json:"protocols"`
}

func (a *API) llmProviders(r *http.Request) (any, error) {
	return a.currentLLMList(r.Context())
}

func (a *API) currentLLMList(ctx context.Context) (llmListPayload, error) {
	db, err := a.oltp()
	if err != nil {
		return llmListPayload{}, err
	}
	providers := make([]llmProviderRow, 0)
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(id AS TEXT), provider_key, name, api_protocol, base_url,
		       (api_key IS NOT NULL AND length(api_key) > 0), enabled, created_at, updated_at
		  FROM llm_provider ORDER BY created_at, id`)
	if err != nil {
		return llmListPayload{}, err
	}
	byID := map[string]int{}
	for rows.Next() {
		var item llmProviderRow
		var configured any
		var enabled any
		var created, updated sql.NullString
		if err := rows.Scan(
			&item.ID, &item.ProviderKey, &item.Name, &item.APIProtocol, &item.BaseURL,
			&configured, &enabled, &created, &updated,
		); err != nil {
			_ = rows.Close()
			return llmListPayload{}, err
		}
		item.APIKeyConfigured = asBool(configured)
		item.Enabled = asBool(enabled)
		item.CreatedAt = asISOTime(created.String)
		item.UpdatedAt = asISOTime(updated.String)
		item.Models = []llmModelRow{}
		providers = append(providers, item)
		byID[item.ID] = len(providers) - 1
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return llmListPayload{}, err
	}
	modelRows, err := db.QueryContext(ctx, `
		SELECT CAST(id AS TEXT), CAST(provider_id AS TEXT), model_key, name, input_modalities,
		       reasoning, context_window, max_tokens, enabled, created_at, updated_at
		  FROM llm_model ORDER BY provider_id, created_at, id`)
	if err != nil {
		return llmListPayload{}, err
	}
	defer modelRows.Close()
	for modelRows.Next() {
		var item llmModelRow
		var modalities sql.NullString
		var reasoning, enabled any
		var created, updated sql.NullString
		if err := modelRows.Scan(
			&item.ID, &item.ProviderID, &item.ModelKey, &item.Name, &modalities,
			&reasoning, &item.ContextWindow, &item.MaxTokens, &enabled,
			&created, &updated,
		); err != nil {
			return llmListPayload{}, err
		}
		item.InputModalities, err = a.stringArray(ctx, modalities)
		if err != nil {
			return llmListPayload{}, err
		}
		item.Reasoning = asBool(reasoning)
		item.Enabled = asBool(enabled)
		item.CreatedAt = asISOTime(created.String)
		item.UpdatedAt = asISOTime(updated.String)
		if index, ok := byID[item.ProviderID]; ok {
			providers[index].Models = append(providers[index].Models, item)
		}
	}
	if err := modelRows.Err(); err != nil {
		return llmListPayload{}, err
	}
	var active sql.NullString
	err = db.QueryRowContext(ctx, `SELECT CAST(active_model_id AS TEXT) FROM llm_setting WHERE singleton = 1`).Scan(&active)
	if err != nil && err != sql.ErrNoRows {
		return llmListPayload{}, err
	}
	return llmListPayload{
		Providers: providers, ActiveModelID: nullStringPointer(active), Protocols: llmProtocols,
	}, nil
}

func (a *API) createLLMProvider(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	providerKey, err := requiredBodyString(body, "provider_key")
	if err != nil {
		return 0, nil, err
	}
	providerKey = strings.ToLower(providerKey)
	if !llmProviderKeyPattern.MatchString(providerKey) {
		return 0, nil, httpserver.BadRequest("provider_key 只允许小写字母、数字、点、下划线与连字符")
	}
	name, err := requiredBodyString(body, "name")
	if err != nil {
		return 0, nil, err
	}
	protocol, err := requiredBodyString(body, "api_protocol")
	if err != nil || !containsString(llmProtocols, protocol) {
		return 0, nil, httpserver.BadRequest("api_protocol 必须是 openai-completions / openai-responses / anthropic-messages")
	}
	baseURL, err := requiredBodyString(body, "base_url")
	if err != nil {
		return 0, nil, err
	}
	baseURL, err = normalizeBaseURL(baseURL)
	if err != nil {
		return 0, nil, err
	}
	var APIKey any
	if raw, exists := body["api_key"]; exists {
		if raw != nil {
			text, ok := raw.(string)
			if !ok {
				return 0, nil, httpserver.BadRequest("api_key 必须是字符串")
			}
			text = strings.TrimSpace(text)
			if text != "" {
				APIKey = text
			}
		}
	}
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	var id int64
	err = db.QueryRowContext(r.Context(), `
		INSERT INTO llm_provider (provider_key, name, api_protocol, base_url, api_key, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?) RETURNING id`,
		providerKey, name, protocol, baseURL, APIKey, nowISO(), nowISO()).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, nil, httpserver.Conflict("唯一约束冲突：记录已存在")
		}
		return 0, nil, err
	}
	payload, err := a.currentLLMList(r.Context())
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{"id": fmt.Sprint(id), "providers": payload.Providers,
		"active_model_id": payload.ActiveModelID, "protocols": payload.Protocols}, nil
}

func normalizeBaseURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", httpserver.BadRequest("base_url 必须是完整 URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", httpserver.BadRequest("base_url 只支持 http/https")
	}
	return strings.TrimRight(value, "/"), nil
}

func (a *API) updateLLMProvider(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	id := strings.TrimSpace(r.PathValue("id"))
	sets := make([]string, 0, 6)
	args := make([]any, 0, 8)
	if value, exists, err := optionalBodyString(body, "name"); err != nil {
		return 0, nil, err
	} else if exists {
		sets = append(sets, "name = ?")
		args = append(args, *value)
	}
	if raw, exists := body["api_protocol"]; exists {
		value, ok := raw.(string)
		if !ok || !containsString(llmProtocols, value) {
			return 0, nil, httpserver.BadRequest("api_protocol 必须是 openai-completions / openai-responses / anthropic-messages")
		}
		sets = append(sets, "api_protocol = ?")
		args = append(args, value)
	}
	if value, exists, err := optionalBodyString(body, "base_url"); err != nil {
		return 0, nil, err
	} else if exists {
		normalized, err := normalizeBaseURL(*value)
		if err != nil {
			return 0, nil, err
		}
		sets = append(sets, "base_url = ?")
		args = append(args, normalized)
	}
	if raw, exists := body["api_key"]; exists {
		text, ok := raw.(string)
		if !ok {
			return 0, nil, httpserver.BadRequest("api_key 必须是字符串")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			sets = append(sets, "api_key = NULL")
		} else {
			sets = append(sets, "api_key = ?")
			args = append(args, text)
		}
	}
	if value, err := optionalBool(body, "enabled"); err != nil {
		return 0, nil, err
	} else if value != nil {
		sets = append(sets, "enabled = ?")
		args = append(args, *value)
	}
	if len(sets) == 0 {
		return 0, nil, httpserver.BadRequest("缺少可更新字段")
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, nowISO(), id)
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	result, err := db.ExecContext(r.Context(),
		`UPDATE llm_provider SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return 0, nil, err
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return 0, nil, httpserver.NotFound("模型厂商不存在：" + id)
	}
	payload, err := a.currentLLMList(r.Context())
	return http.StatusOK, payload, err
}

func (a *API) deleteLLMProvider(w http.ResponseWriter, r *http.Request) (int, any, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	var exists int
	if err := db.QueryRowContext(r.Context(), `SELECT 1 FROM llm_provider WHERE id = ?`, id).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil, httpserver.NotFound("模型厂商不存在：" + id)
		}
		return 0, nil, err
	}
	var active int
	err = db.QueryRowContext(r.Context(), `
		SELECT 1 FROM llm_setting setting JOIN llm_model model ON model.id = setting.active_model_id
		 WHERE setting.singleton = 1 AND model.provider_id = ?`, id).Scan(&active)
	if err == nil {
		return 0, nil, httpserver.Conflict("当前启用模型属于该厂商，请先切换模型再删除")
	}
	if err != sql.ErrNoRows {
		return 0, nil, err
	}
	err = a.tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM llm_model WHERE provider_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), `DELETE FROM llm_provider WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	payload, err := a.currentLLMList(r.Context())
	return http.StatusOK, payload, err
}

func (a *API) createLLMModel(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	providerID := strings.TrimSpace(r.PathValue("id"))
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	var exists int
	if err := db.QueryRowContext(r.Context(), `SELECT 1 FROM llm_provider WHERE id = ?`, providerID).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil, httpserver.NotFound("模型厂商不存在：" + providerID)
		}
		return 0, nil, err
	}
	modelKey, err := requiredBodyString(body, "model_key")
	if err != nil {
		return 0, nil, err
	}
	name, err := requiredBodyString(body, "name")
	if err != nil {
		return 0, nil, err
	}
	modalities := []string{"text"}
	if raw, exists := body["input_modalities"]; exists {
		modalities, err = modalitiesFromBody(raw)
		if err != nil {
			return 0, nil, err
		}
	}
	reasoning := false
	if value, err := optionalBool(body, "reasoning"); err != nil {
		return 0, nil, err
	} else if value != nil {
		reasoning = *value
	}
	contextWindow := int64(128000)
	if value, err := optionalPositiveInt(body, "context_window"); err != nil {
		return 0, nil, err
	} else if value != nil {
		contextWindow = *value
	}
	maxTokens := int64(8192)
	if value, err := optionalPositiveInt(body, "max_tokens"); err != nil {
		return 0, nil, err
	} else if value != nil {
		maxTokens = *value
	}
	modalitiesJSON, err := json.Marshal(modalities)
	if err != nil {
		return 0, nil, err
	}
	var id int64
	err = db.QueryRowContext(r.Context(), `
		INSERT INTO llm_model (
		  provider_id, model_key, name, input_modalities, reasoning, context_window,
		  max_tokens, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?) RETURNING id`,
		providerID, modelKey, name, string(modalitiesJSON), reasoning, contextWindow,
		maxTokens, nowISO(), nowISO()).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, nil, httpserver.Conflict("唯一约束冲突：记录已存在")
		}
		return 0, nil, err
	}
	payload, err := a.currentLLMList(r.Context())
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{"id": fmt.Sprint(id), "providers": payload.Providers,
		"active_model_id": payload.ActiveModelID, "protocols": payload.Protocols}, nil
}

func modalitiesFromBody(raw any) ([]string, error) {
	if raw == nil {
		return nil, httpserver.BadRequest("input_modalities 必须是包含 text 的 text/image 数组")
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, httpserver.BadRequest("input_modalities 必须是包含 text 的 text/image 数组")
	}
	result := make([]string, 0, len(values))
	seen := map[string]bool{}
	hasText := false
	for _, rawValue := range values {
		value, ok := rawValue.(string)
		if !ok || (value != "text" && value != "image") {
			return nil, httpserver.BadRequest("input_modalities 必须是包含 text 的 text/image 数组")
		}
		if value == "text" {
			hasText = true
		}
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	if !hasText {
		return nil, httpserver.BadRequest("input_modalities 必须是包含 text 的 text/image 数组")
	}
	return result, nil
}

func (a *API) updateLLMModel(w http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	id := strings.TrimSpace(r.PathValue("id"))
	sets := make([]string, 0, 8)
	args := make([]any, 0, 10)
	for _, key := range []string{"model_key", "name"} {
		if value, exists, err := optionalBodyString(body, key); err != nil {
			return 0, nil, err
		} else if exists {
			sets = append(sets, key+" = ?")
			args = append(args, *value)
		}
	}
	if raw, exists := body["input_modalities"]; exists {
		modalities, err := modalitiesFromBody(raw)
		if err != nil {
			return 0, nil, err
		}
		encoded, err := json.Marshal(modalities)
		if err != nil {
			return 0, nil, err
		}
		sets = append(sets, "input_modalities = ?")
		args = append(args, string(encoded))
	}
	for _, key := range []string{"reasoning", "enabled"} {
		if value, err := optionalBool(body, key); err != nil {
			return 0, nil, err
		} else if value != nil {
			sets = append(sets, key+" = ?")
			args = append(args, *value)
		}
	}
	for _, key := range []string{"context_window", "max_tokens"} {
		if value, err := optionalPositiveInt(body, key); err != nil {
			return 0, nil, err
		} else if value != nil {
			sets = append(sets, key+" = ?")
			args = append(args, *value)
		}
	}
	if len(sets) == 0 {
		return 0, nil, httpserver.BadRequest("缺少可更新字段")
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, nowISO(), id)
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	result, err := db.ExecContext(r.Context(),
		`UPDATE llm_model SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, nil, httpserver.Conflict("唯一约束冲突：记录已存在")
		}
		return 0, nil, err
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return 0, nil, httpserver.NotFound("模型不存在：" + id)
	}
	payload, err := a.currentLLMList(r.Context())
	return http.StatusOK, payload, err
}

func (a *API) deleteLLMModel(w http.ResponseWriter, r *http.Request) (int, any, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	var active sql.NullString
	_ = db.QueryRowContext(r.Context(), `SELECT CAST(active_model_id AS TEXT) FROM llm_setting WHERE singleton = 1`).Scan(&active)
	if active.Valid && active.String == id {
		return 0, nil, httpserver.Conflict("不能删除当前启用模型，请先切换")
	}
	result, err := db.ExecContext(r.Context(), `DELETE FROM llm_model WHERE id = ?`, id)
	if err != nil {
		return 0, nil, err
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return 0, nil, httpserver.NotFound("模型不存在：" + id)
	}
	payload, err := a.currentLLMList(r.Context())
	return http.StatusOK, payload, err
}

func (a *API) activateLLMModel(w http.ResponseWriter, r *http.Request) (int, any, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	db, err := a.oltpWriter()
	if err != nil {
		return 0, nil, err
	}
	var exists int
	err = db.QueryRowContext(r.Context(), `
		SELECT 1 FROM llm_model model JOIN llm_provider provider ON provider.id = model.provider_id
		 WHERE model.id = ? AND model.enabled = 1 AND provider.enabled = 1`, id).Scan(&exists)
	if err == sql.ErrNoRows {
		return 0, nil, httpserver.NotFound("模型不存在、已停用或所属厂商已停用：" + id)
	}
	if err != nil {
		return 0, nil, err
	}
	_, err = db.ExecContext(r.Context(), `
		INSERT INTO llm_setting (singleton, active_model_id, updated_at)
		VALUES (1, ?, ?)
		ON CONFLICT(singleton) DO UPDATE SET
		  active_model_id = excluded.active_model_id, updated_at = excluded.updated_at`,
		id, nowISO())
	if err != nil {
		return 0, nil, err
	}
	payload, err := a.currentLLMList(r.Context())
	return http.StatusOK, payload, err
}

type modelCapability struct {
	ProviderKey   string  `json:"provider_key"`
	ModelKey      string  `json:"model_key"`
	ContextWindow *int64  `json:"context_window"`
	MaxTokens     *int64  `json:"max_tokens"`
	Source        string  `json:"source"`
	Verified      bool    `json:"verified"`
	Note          *string `json:"note,omitempty"`
	aliases       []string
}

var modelCapabilities = []modelCapability{
	{
		ProviderKey: "deepseek", ModelKey: "deepseek-flash",
		ContextWindow: int64Pointer(1_000_000), MaxTokens: int64Pointer(384_000),
		Source:   "DeepSeek 官方文档 https://api-docs.deepseek.com/quick_start/pricing/",
		Verified: true, aliases: []string{"deepseek-chat", "deepseek-v3"},
	},
	{
		ProviderKey: "deepseek", ModelKey: "deepseek-v4-pro",
		ContextWindow: int64Pointer(1_000_000), MaxTokens: int64Pointer(384_000),
		Source:   "DeepSeek 官方文档 https://api-docs.deepseek.com/quick_start/pricing/",
		Verified: true, aliases: []string{"deepseek-reasoner", "deepseek-v4"},
	},
	{
		ProviderKey: "anthropic", ModelKey: "claude-opus-5.5",
		ContextWindow: int64Pointer(1_000_000), MaxTokens: nil,
		Source:   "Anthropic 官方模型页（上下文已核，输出上限未核）",
		Verified: false,
		Note:     stringPointer("上下文 1M 已核；最大输出无可靠官方数值，请手填，不要套用通用默认。"),
		aliases:  []string{"claude-opus-5-5", "opus-5.5", "claude-+opus-5.5"},
	},
}

func int64Pointer(value int64) *int64 {
	return &value
}

func (a *API) llmModelCapabilities(r *http.Request) (any, error) {
	q := queryMap(r)
	providerKey := strings.TrimSpace(firstQuery(q, "provider_key"))
	modelKey := strings.TrimSpace(firstQuery(q, "model_key"))
	if modelKey == "" {
		items := make([]map[string]any, 0, len(modelCapabilities))
		for _, item := range modelCapabilities {
			items = append(items, capabilityMap(item, nil, nil))
		}
		return map[string]any{"items": items}, nil
	}
	provider := strings.ToLower(providerKey)
	model := strings.ToLower(modelKey)
	var exact *modelCapability
	for index := range modelCapabilities {
		item := &modelCapabilities[index]
		if strings.ToLower(item.ProviderKey) == provider && modelMatches(item, model) {
			exact = item
			break
		}
	}
	if exact != nil {
		matched := "provider+model"
		return capabilityMap(*exact, boolPointer(true), &matched), nil
	}
	var byModel *modelCapability
	for index := range modelCapabilities {
		item := &modelCapabilities[index]
		if modelMatches(item, model) {
			byModel = item
			break
		}
	}
	if byModel != nil {
		matched := "model"
		result := capabilityMap(*byModel, boolPointer(true), &matched)
		note := "按模型 ID 匹配到 " + byModel.ProviderKey + "/" + byModel.ModelKey + " 的口径，请确认是否为同一模型。"
		result["note"] = note
		return result, nil
	}
	return map[string]any{
		"provider_key": provider, "model_key": model, "context_window": nil,
		"max_tokens": nil, "source": "", "verified": false, "matched": false,
		"matched_by": "none",
		"note":       "未收录该型号的官方口径，请按供应商文档手填；不要套用通用默认值（如 100M）。",
	}, nil
}

func modelMatches(item *modelCapability, model string) bool {
	if strings.ToLower(item.ModelKey) == model {
		return true
	}
	for _, alias := range item.aliases {
		if strings.ToLower(alias) == model {
			return true
		}
	}
	return false
}

func capabilityMap(item modelCapability, matched *bool, matchedBy *string) map[string]any {
	result := map[string]any{
		"provider_key": item.ProviderKey, "model_key": item.ModelKey,
		"context_window": item.ContextWindow, "max_tokens": item.MaxTokens,
		"source": item.Source, "verified": item.Verified,
	}
	if item.Note != nil {
		result["note"] = *item.Note
	}
	if matched != nil {
		result["matched"] = *matched
	}
	if matchedBy != nil {
		result["matched_by"] = *matchedBy
	}
	return result
}

func (a *API) probeLLMModel(w http.ResponseWriter, r *http.Request) (int, any, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	db, err := a.oltp()
	if err != nil {
		return 0, nil, err
	}
	var modelKey, providerKey, baseURL, protocol sql.NullString
	var apiKey sql.NullString
	var modelEnabled, providerEnabled any
	err = db.QueryRowContext(r.Context(), `
		SELECT model.model_key, provider.provider_key, provider.base_url, provider.api_protocol,
		       provider.api_key, model.enabled, provider.enabled
		  FROM llm_model model JOIN llm_provider provider ON provider.id = model.provider_id
		 WHERE model.id = ?`, id).Scan(
		&modelKey, &providerKey, &baseURL, &protocol, &apiKey, &modelEnabled, &providerEnabled,
	)
	if err == sql.ErrNoRows {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusNotFound, Code: "MODEL_NOT_FOUND", Message: "模型不存在：" + id,
		}
	}
	if err != nil {
		return 0, nil, err
	}
	started := time.Now()
	result := map[string]any{
		"ok": false, "status": "error", "model_key": modelKey.String,
		"provider_key": providerKey.String, "elapsed_ms": 0, "checked_at": nowISO(),
	}
	if !asBool(modelEnabled) || !asBool(providerEnabled) ||
		!apiKey.Valid || strings.TrimSpace(apiKey.String) == "" {
		result["status"] = "no_key"
		result["elapsed_ms"] = time.Since(started).Milliseconds()
		return http.StatusOK, result, nil
	}
	status := probeHTTP(r.Context(), baseURL.String, protocol.String, apiKey.String)
	result["status"] = status
	result["ok"] = status == "ok"
	result["elapsed_ms"] = time.Since(started).Milliseconds()
	return http.StatusOK, result, nil
}

func probeHTTP(ctx context.Context, baseURL, protocol, apiKey string) string {
	if strings.TrimSpace(baseURL) == "" {
		return "unsupported"
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(timeoutCtx, http.MethodGet, baseURL, nil)
	if err != nil {
		return "unsupported"
	}
	if protocol == "anthropic-messages" {
		request.Header.Set("x-api-key", apiKey)
		request.Header.Set("anthropic-version", "2023-06-01")
	} else {
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "timeout"
		}
		return "error"
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return "auth"
	case response.StatusCode == http.StatusTooManyRequests:
		return "rate_limited"
	case response.StatusCode == http.StatusNotFound:
		return "unsupported"
	case response.StatusCode >= 200 && response.StatusCode < 400:
		return "ok"
	case response.StatusCode == http.StatusBadRequest:
		return "unsupported"
	default:
		return "error"
	}
}
