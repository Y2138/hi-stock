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
	APIProtocol   string // "openai" | "anthropic" (and compatible variants)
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
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatResponse struct {
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
	Usage        Usage      `json:"usage"`
}

// Client is a lightweight HTTP client speaking both OpenAI Chat Completions and Anthropic Messages.
type Client struct {
	HTTP *http.Client
}

func NewClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 120 * time.Second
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
	var reasoning int
	var ctxWin, maxTok sql.NullInt64
	var apiKey sql.NullString
	err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT p.id, COALESCE(p.provider_key,''), COALESCE(p.name,''), COALESCE(p.api_protocol,'openai'),
		       COALESCE(p.base_url,''), p.api_key,
		       m.id, COALESCE(m.model_key,''), COALESCE(m.name,''),
		       m.context_window, m.max_tokens, COALESCE(m.reasoning, 0)
		FROM llm_model m
		JOIN llm_provider p ON p.id = m.provider_id
		WHERE m.id = ?
	`, modelID).Scan(
		&cfg.ProviderID, &cfg.ProviderKey, &cfg.ProviderName, &cfg.APIProtocol,
		&cfg.BaseURL, &apiKey,
		&cfg.ModelID, &cfg.ModelKey, &cfg.ModelName,
		&ctxWin, &maxTok, &reasoning,
	)
	if err != nil {
		return nil, fmt.Errorf("load model %d: %w", modelID, err)
	}
	cfg.APIKey = apiKey.String
	cfg.ContextWindow = int(ctxWin.Int64)
	cfg.MaxTokens = int(maxTok.Int64)
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 4096
	}
	cfg.Reasoning = reasoning != 0
	return &cfg, nil
}

// Chat executes one model turn using the provider's configured wire protocol.
func (c *Client) Chat(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec) (*ChatResponse, error) {
	if cfg == nil {
		return nil, errors.New("llm: nil model config")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("llm: empty base_url")
	}
	proto := strings.ToLower(strings.TrimSpace(cfg.APIProtocol))
	if strings.Contains(proto, "anthropic") {
		return c.chatAnthropic(ctx, cfg, messages, tools)
	}
	return c.chatOpenAI(ctx, cfg, messages, tools)
}

func (c *Client) chatOpenAI(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec) (*ChatResponse, error) {
	endpoint := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}

	wireMsgs := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		entry := map[string]any{"role": m.Role, "content": m.Content}
		if m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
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
			entry["tool_calls"] = tcs
		}
		wireMsgs = append(wireMsgs, entry)
	}

	payload := map[string]any{
		"model":    cfg.ModelKey,
		"messages": wireMsgs,
	}
	if cfg.MaxTokens > 0 {
		payload["max_tokens"] = cfg.MaxTokens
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
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("openai HTTP %d: %s", resp.StatusCode, sanitizeErrBody(raw))
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("openai response contained no choices")
	}
	ch := parsed.Choices[0]
	out := &ChatResponse{
		Content:      ch.Message.Content,
		FinishReason: ch.FinishReason,
		Usage:        parsed.Usage,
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

func (c *Client) chatAnthropic(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec) (*ChatResponse, error) {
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

	maxTok := cfg.MaxTokens
	if maxTok <= 0 {
		maxTok = 4096
	}
	payload := map[string]any{
		"model":      cfg.ModelKey,
		"max_tokens": maxTok,
		"messages":   wireMsgs,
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
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	if cfg.APIKey != "" {
		req.Header.Set("x-api-key", cfg.APIKey)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("anthropic HTTP %d: %s", resp.StatusCode, sanitizeErrBody(raw))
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
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode anthropic response: %w", err)
	}
	out := &ChatResponse{
		FinishReason: parsed.StopReason,
		Usage: Usage{
			PromptTokens:     parsed.Usage.InputTokens,
			CompletionTokens: parsed.Usage.OutputTokens,
			TotalTokens:      parsed.Usage.InputTokens + parsed.Usage.OutputTokens,
		},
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

func sanitizeErrBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		s = s[:400] + "..."
	}
	return s
}
