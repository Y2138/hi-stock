package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAIAgentLoopMultiStep(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"content": "",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "echo_price",
								"arguments": `{"code":"600519.SH"}`,
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"content": "600519.SH latest close is 1500.0",
				},
			}},
			"usage": map[string]any{"prompt_tokens": 150, "completion_tokens": 30, "total_tokens": 180},
		})
	}))
	defer srv.Close()

	cfg := &ModelConfig{
		APIProtocol: "openai",
		BaseURL:     srv.URL,
		APIKey:      "test-secret",
		ModelKey:    "gpt-test",
		MaxTokens:   1024,
	}
	tools := []RegisteredTool{{
		Spec: ToolSpec{Name: "echo_price", Description: "test", Parameters: map[string]any{"type": "object"}},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			return map[string]any{"code": "600519.SH", "close": 1500.0}, nil
		},
	}}

	res, err := RunAgentLoop(context.Background(), NewClient(5*time.Second), cfg, "sys", "check 600519.SH", tools, 4)
	if err != nil {
		t.Fatalf("RunAgentLoop failed: %v", err)
	}
	if res.FinalText != "600519.SH latest close is 1500.0" {
		t.Fatalf("unexpected FinalText: %q", res.FinalText)
	}
	if len(res.Steps) != 2 || res.Usage.TotalTokens != 300 {
		t.Fatalf("unexpected steps/usage: %+v", res)
	}
}

func TestAnthropicAgentLoop(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "ant-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type":  "tool_use",
					"id":    "tu_1",
					"name":  "ping",
					"input": map[string]any{"x": 1},
				}},
				"usage": map[string]any{"input_tokens": 50, "output_tokens": 10},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "pong confirmed"}},
			"usage":       map[string]any{"input_tokens": 80, "output_tokens": 12},
		})
	}))
	defer srv.Close()

	cfg := &ModelConfig{
		APIProtocol: "anthropic",
		BaseURL:     srv.URL,
		APIKey:      "ant-key",
		ModelKey:    "claude-test",
		MaxTokens:   1024,
	}
	tools := []RegisteredTool{{
		Spec: ToolSpec{Name: "ping", Description: "ping", Parameters: map[string]any{"type": "object"}},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	res, err := RunAgentLoop(context.Background(), NewClient(5*time.Second), cfg, "sys", "ping", tools, 4)
	if err != nil {
		t.Fatalf("anthropic loop failed: %v", err)
	}
	if res.FinalText != "pong confirmed" || res.Usage.TotalTokens != 152 {
		t.Fatalf("unexpected result: %+v", res)
	}
}
