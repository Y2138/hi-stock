package llm

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// ModelConfig represents a resolved LLM provider + model pair.
// APIKey must never be logged or serialized to HTTP responses.
type ModelConfig struct {
	ProviderID    int64
	ProviderKey   string
	ProviderName  string
	APIProtocol   string // "openai" | "openai-completions" | "openai-responses" | "anthropic" | "anthropic-messages"
	BaseURL       string
	APIKey        string `json:"-"`
	ModelID       int64
	ModelKey      string
	ModelName     string
	ContextWindow int
	MaxTokens     int
	Reasoning     bool
}

type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Usage struct {
	PromptTokens                                 int `json:"prompt_tokens"`
	CompletionTokens                             int `json:"completion_tokens"`
	TotalTokens                                  int `json:"total_tokens"`
	inputReported, outputReported, totalReported bool
}

type ChatResponse struct {
	RecordTool   func(int, string, time.Time, int, int, bool) `json:"-"`
	Content      string                                       `json:"content"`
	ToolCalls    []ToolCall                                   `json:"tool_calls,omitempty"`
	FinishReason string                                       `json:"finish_reason"`
	Usage        Usage                                        `json:"usage"`
}

func (u Usage) Reported() bool       { return u.inputReported || u.outputReported || u.totalReported }
func (u Usage) InputReported() bool  { return u.inputReported }
func (u Usage) OutputReported() bool { return u.outputReported }

// A missing counter is unknown, not a reported zero.
type providerUsage struct {
	Prompt     *int `json:"prompt_tokens"`
	Completion *int `json:"completion_tokens"`
	Input      *int `json:"input_tokens"`
	Output     *int `json:"output_tokens"`
	Total      *int `json:"total_tokens"`
}

func (p providerUsage) usage() Usage {
	if p.Input == nil {
		p.Input = p.Prompt
	}
	if p.Output == nil {
		p.Output = p.Completion
	}
	u := Usage{inputReported: p.Input != nil, outputReported: p.Output != nil, totalReported: p.Total != nil}
	if p.Input != nil {
		u.PromptTokens = *p.Input
	}
	if p.Output != nil {
		u.CompletionTokens = *p.Output
	}
	if p.Total != nil {
		u.TotalTokens = *p.Total
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

type ChatOptions struct {
	RespectReasoningSetting bool
	MaxTokens               int
	Temperature             *float64
	NoRetry                 bool
	ForceTool               string
}

var (
	errProviderConnection = errors.New("model provider connection failed")
	// FallbackModelKeys mirrors the Node.js runtime fallback priority.
	FallbackModelKeys = []string{"glm-5.3", "GLM-5.3-Flash"}
)

// HTTPError captures upstream HTTP failure codes without leaking API keys.
type HTTPError struct {
	Protocol    string
	StatusCode  int
	unsupported bool
}

func (e *HTTPError) Error() string {
	if e.StatusCode == http.StatusPaymentRequired {
		return "模型厂商余额不足（HTTP 402），请充值后手动重新运行；本次不自动重试"
	}
	return fmt.Sprintf("%s HTTP %d", e.Protocol, e.StatusCode)
}

// InsufficientBalanceMessage returns a user-facing Chinese hint when the error
// indicates HTTP 402 or insufficient provider balance, or empty string otherwise.
func InsufficientBalanceMessage(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusPaymentRequired {
		return "模型厂商余额不足（HTTP 402），请充值后手动重新运行；本次不自动重试"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "http 402") || strings.Contains(msg, "insufficient_balance") ||
		strings.Contains(msg, "insufficient balance") || strings.Contains(msg, "余额不足") {
		return "模型厂商余额不足（HTTP 402），请充值后手动重新运行；本次不自动重试"
	}
	return ""
}

// Client is a lightweight HTTP client speaking OpenAI Chat Completions,
// OpenAI Responses, and Anthropic Messages protocols.
type Client struct {
	HTTP *http.Client
}

func NewClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	return &Client{HTTP: &http.Client{Timeout: timeout}}
}

// ResolveActiveModel loads the currently active model + provider from SQLite.
func ResolveActiveModel(ctx context.Context, store *storage.Store, modelID int64) (*ModelConfig, error) {
	if modelID <= 0 {
		err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT active_model_id FROM llm_setting WHERE singleton = 1`).Scan(&modelID)
		if err != nil {
			return nil, fmt.Errorf("resolve active_model_id: %w", err)
		}
	}
	var cfg ModelConfig
	var reasoning, providerEnabled, modelEnabled int
	var ctxWin, maxTok sql.NullInt64
	var apiKey sql.NullString
	err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT p.id, COALESCE(p.provider_key,''), COALESCE(p.name,''), COALESCE(p.api_protocol,'openai'),
		       COALESCE(p.base_url,''), p.api_key, COALESCE(p.enabled, 1),
		       m.id, COALESCE(m.model_key,''), COALESCE(m.name,''),
		       m.context_window, m.max_tokens, COALESCE(m.reasoning, 0), COALESCE(m.enabled, 1)
		FROM llm_model m
		JOIN llm_provider p ON p.id = m.provider_id
		WHERE m.id = ?
	`, modelID).Scan(
		&cfg.ProviderID, &cfg.ProviderKey, &cfg.ProviderName, &cfg.APIProtocol,
		&cfg.BaseURL, &apiKey, &providerEnabled,
		&cfg.ModelID, &cfg.ModelKey, &cfg.ModelName,
		&ctxWin, &maxTok, &reasoning, &modelEnabled,
	)
	if err != nil {
		return nil, fmt.Errorf("load model %d: %w", modelID, err)
	}
	if providerEnabled == 0 || modelEnabled == 0 {
		return nil, errors.New("当前模型或模型厂商已停用，请在设置页重新选择")
	}
	cfg.APIKey = strings.TrimSpace(apiKey.String)
	cfg.ContextWindow = int(ctxWin.Int64)
	cfg.MaxTokens = int(maxTok.Int64)
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 4096
	}
	cfg.Reasoning = reasoning != 0
	return &cfg, nil
}

// ResolveFallbackModel resolves the first enabled fallback model with a configured
// API key from FallbackModelKeys, skipping primaryModelKey. Returns (nil, nil) if none is available.
func ResolveFallbackModel(ctx context.Context, store *storage.Store, primaryModelKey string) (*ModelConfig, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
		return nil, nil
	}
	for _, key := range FallbackModelKeys {
		if key == primaryModelKey {
			continue
		}
		var modelID int64
		err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT m.id
			FROM llm_model m
			JOIN llm_provider p ON p.id = m.provider_id
			WHERE m.model_key = ? AND COALESCE(m.enabled, 1) <> 0 AND COALESCE(p.enabled, 1) <> 0
			  AND trim(COALESCE(p.api_key, '')) <> ''
			LIMIT 1
		`, key).Scan(&modelID)
		if err != nil {
			continue
		}
		cfg, err := ResolveActiveModel(ctx, store, modelID)
		if err == nil && cfg != nil && strings.TrimSpace(cfg.APIKey) != "" {
			return cfg, nil
		}
	}
	return nil, nil
}

// Chat executes one model turn using the provider's configured wire protocol.
func (c *Client) Chat(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec) (*ChatResponse, error) {
	return c.ChatWithOptions(ctx, cfg, messages, tools, ChatOptions{})
}

// ChatWithOptions executes one model turn with optional overrides and transient retry.
func (c *Client) ChatWithOptions(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	if cfg == nil {
		return nil, errors.New("nil model config")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("model base_url is empty")
	}
	maxAttempts := 3
	if opts.NoRetry {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(attempt) * 1200 * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := c.chatOnce(ctx, cfg, messages, tools, opts)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !isRetryableErr(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	client := http.Client{}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			return nil, context.DeadlineExceeded
		}
		return nil, errProviderConnection
	}
	return resp, nil
}

func (c *Client) chatProtocol(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	proto := strings.ToLower(strings.TrimSpace(cfg.APIProtocol))
	switch {
	case strings.Contains(proto, "anthropic"):
		return c.chatAnthropic(ctx, cfg, messages, tools, opts)
	case strings.Contains(proto, "responses"):
		return c.chatOpenAIResponses(ctx, cfg, messages, tools, opts)
	default:
		return c.chatOpenAI(ctx, cfg, messages, tools, opts)
	}
}

func isRetryableErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, errProviderConnection) {
		return true
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusTooManyRequests ||
			httpErr.StatusCode == http.StatusInternalServerError ||
			httpErr.StatusCode == http.StatusBadGateway ||
			httpErr.StatusCode == http.StatusServiceUnavailable ||
			httpErr.StatusCode == http.StatusGatewayTimeout
	}
	return false
}

func resolveMaxTokens(cfg *ModelConfig, opts ChatOptions) int {
	if opts.MaxTokens > 0 {
		return opts.MaxTokens
	}
	if cfg.MaxTokens > 0 {
		return cfg.MaxTokens
	}
	return 4096
}

func (c *Client) chatOpenAI(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	endpoint := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}

	wireMsgs := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		obj := map[string]any{"role": m.Role, "content": m.Content}
		if m.ToolCallID != "" {
			obj["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": tc.Arguments,
					},
				})
			}
			obj["tool_calls"] = tcs
		}
		wireMsgs = append(wireMsgs, obj)
	}

	payload := map[string]any{
		"model":      cfg.ModelKey,
		"messages":   wireMsgs,
		"max_tokens": resolveMaxTokens(cfg, opts),
	}
	if opts.Temperature != nil {
		payload["temperature"] = *opts.Temperature
	}
	if len(tools) > 0 {
		wireTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			wireTools = append(wireTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			})
		}
		payload["tools"] = wireTools
		if opts.ForceTool != "" {
			payload["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": opts.ForceTool}}
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, errors.New("invalid model endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("openai request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Protocol: "openai", StatusCode: resp.StatusCode, unsupported: unsupportedModel(raw)}
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage providerUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("openai response contained no choices")
	}
	ch := parsed.Choices[0]
	content := ch.Message.Content
	if strings.TrimSpace(content) == "" && strings.TrimSpace(ch.Message.ReasoningContent) != "" {
		content = ch.Message.ReasoningContent
	}
	out := &ChatResponse{
		Content:      content,
		FinishReason: ch.FinishReason,
		Usage:        parsed.Usage.usage(),
	}
	for _, tc := range ch.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return out, nil
}

func (c *Client) chatOpenAIResponses(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	endpoint := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/responses") {
		endpoint += "/responses"
	}

	var instructions []string
	inputItems := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				instructions = append(instructions, m.Content)
			}
		case "tool":
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		case "assistant":
			if strings.TrimSpace(m.Content) != "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "assistant",
					"content": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Name,
					"arguments": tc.Arguments,
				})
			}
		default:
			inputItems = append(inputItems, map[string]any{
				"role":    m.Role,
				"content": m.Content,
			})
		}
	}

	payload := map[string]any{
		"model":             cfg.ModelKey,
		"input":             inputItems,
		"max_output_tokens": resolveMaxTokens(cfg, opts),
	}
	// The BigModel Responses API defaults to maximum reasoning effort even on
	// models configured without reasoning. Respect that setting on exploratory
	// tool turns too, without forcing the model to submit before it has read data.
	if cfg.ProviderKey == "bigmodel" && !cfg.Reasoning && (len(tools) > 0 || opts.ForceTool != "" || opts.RespectReasoningSetting) {
		payload["reasoning"] = map[string]string{"effort": "none"}
	}
	if len(instructions) > 0 {
		payload["instructions"] = strings.Join(instructions, "\n\n")
	}
	if opts.Temperature != nil {
		payload["temperature"] = *opts.Temperature
	}
	if len(tools) > 0 {
		wireTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			wireTools = append(wireTools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			})
		}
		payload["tools"] = wireTools
		if opts.ForceTool != "" {
			payload["tool_choice"] = map[string]any{"type": "function", "name": opts.ForceTool}
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, errors.New("invalid model endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("openai-responses request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Protocol: "openai-responses", StatusCode: resp.StatusCode, unsupported: unsupportedModel(raw)}
	}

	var parsed struct {
		Status     string `json:"status"`
		OutputText string `json:"output_text"`
		Output     []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage providerUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode openai-responses response: %w", err)
	}

	out := &ChatResponse{
		FinishReason: parsed.Status,
		Usage:        parsed.Usage.usage(),
	}
	var textParts []string
	for _, item := range parsed.Output {
		switch item.Type {
		case "message":
			for _, cPart := range item.Content {
				if (cPart.Type == "output_text" || cPart.Type == "text") && cPart.Text != "" {
					textParts = append(textParts, cPart.Text)
				}
			}
		case "function_call":
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			args := item.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        callID,
				Name:      item.Name,
				Arguments: args,
			})
		}
	}
	if len(textParts) > 0 {
		out.Content = strings.Join(textParts, "\n")
	} else {
		out.Content = parsed.OutputText
	}
	return out, nil
}

func (c *Client) chatAnthropic(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	endpoint := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/messages") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/messages"
		} else {
			endpoint += "/v1/messages"
		}
	}

	var sysParts []string
	wireMsgs := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			sysParts = append(sysParts, m.Content)
		case "tool":
			wireMsgs = append(wireMsgs, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				}},
			})
		case "assistant":
			if len(m.ToolCalls) > 0 {
				blocks := make([]map[string]any, 0, len(m.ToolCalls)+1)
				if m.Content != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
				}
				for _, tc := range m.ToolCalls {
					var inputObj any
					if err := json.Unmarshal([]byte(tc.Arguments), &inputObj); err != nil {
						inputObj = map[string]any{}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    tc.ID,
						"name":  tc.Name,
						"input": inputObj,
					})
				}
				wireMsgs = append(wireMsgs, map[string]any{"role": "assistant", "content": blocks})
			} else {
				wireMsgs = append(wireMsgs, map[string]any{"role": "assistant", "content": m.Content})
			}
		default:
			wireMsgs = append(wireMsgs, map[string]any{"role": m.Role, "content": m.Content})
		}
	}

	payload := map[string]any{
		"model":      cfg.ModelKey,
		"max_tokens": resolveMaxTokens(cfg, opts),
		"messages":   wireMsgs,
	}
	if opts.Temperature != nil {
		payload["temperature"] = *opts.Temperature
	}
	if len(sysParts) > 0 {
		payload["system"] = strings.Join(sysParts, "\n\n")
	}
	if len(tools) > 0 {
		wireTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			wireTools = append(wireTools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": t.Parameters,
			})
		}
		payload["tools"] = wireTools
		if opts.ForceTool != "" {
			payload["tool_choice"] = map[string]any{"type": "tool", "name": opts.ForceTool}
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, errors.New("invalid model endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	if cfg.APIKey != "" {
		req.Header.Set("x-api-key", cfg.APIKey)
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{Protocol: "anthropic", StatusCode: resp.StatusCode, unsupported: unsupportedModel(raw)}
	}

	var parsed struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage providerUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode anthropic response: %w", err)
	}
	out := &ChatResponse{
		FinishReason: parsed.StopReason,
		Usage:        parsed.Usage.usage(),
	}
	var textParts []string
	for _, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			textParts = append(textParts, blk.Text)
		case "tool_use":
			args := "{}"
			if len(blk.Input) > 0 {
				args = string(blk.Input)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        blk.ID,
				Name:      blk.Name,
				Arguments: args,
			})
		}
	}
	out.Content = strings.Join(textParts, "\n")
	return out, nil
}

func unsupportedModel(raw []byte) bool {
	text := strings.ToLower(string(raw))
	return strings.Contains(text, "model") || strings.Contains(text, "unsupported") || strings.Contains(text, "invalid_request")
}
