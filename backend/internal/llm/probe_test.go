package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbeConfigOpenAIAndResponsesAndAnthropic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			if r.Header.Get("Authorization") != "Bearer sk-valid" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"bad key"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "pong"},
				}},
				"usage": map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			})
		case strings.HasSuffix(r.URL.Path, "/responses"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":      "completed",
				"output_text": "pong",
				"output": []map[string]any{{
					"type": "message",
					"content": []map[string]any{{
						"type": "output_text",
						"text": "pong",
					}},
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "pong"}},
				"usage":       map[string]any{"input_tokens": 2, "output_tokens": 1},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &Client{HTTP: srv.Client()}

	// 1. OpenAI ok
	r1 := ProbeConfig(context.Background(), client, &ModelConfig{
		ProviderKey: "openai", APIProtocol: "openai-completions", BaseURL: srv.URL, APIKey: "sk-valid", ModelKey: "gpt-4o-mini",
	}, 5*time.Second)
	if !r1.OK || r1.Status != "ok" {
		t.Fatalf("expected openai ok, got %+v", r1)
	}

	// 2. OpenAI auth failure
	r2 := ProbeConfig(context.Background(), client, &ModelConfig{
		ProviderKey: "openai", APIProtocol: "openai-completions", BaseURL: srv.URL, APIKey: "sk-wrong", ModelKey: "gpt-4o-mini",
	}, 5*time.Second)
	if r2.OK || r2.Status != "auth" {
		t.Fatalf("expected auth error, got %+v", r2)
	}

	// 3. OpenAI Responses ok
	r3 := ProbeConfig(context.Background(), client, &ModelConfig{
		ProviderKey: "openai", APIProtocol: "openai-responses", BaseURL: srv.URL, APIKey: "sk-valid", ModelKey: "gpt-5",
	}, 5*time.Second)
	if !r3.OK || r3.Status != "ok" {
		t.Fatalf("expected responses ok, got %+v", r3)
	}

	// 4. Anthropic ok
	r4 := ProbeConfig(context.Background(), client, &ModelConfig{
		ProviderKey: "anthropic", APIProtocol: "anthropic-messages", BaseURL: srv.URL, APIKey: "ak-valid", ModelKey: "claude-sonnet",
	}, 5*time.Second)
	if !r4.OK || r4.Status != "ok" {
		t.Fatalf("expected anthropic ok, got %+v", r4)
	}

	// 5. Missing key
	r5 := ProbeConfig(context.Background(), client, &ModelConfig{
		ProviderKey: "openai", APIProtocol: "openai-completions", BaseURL: srv.URL, APIKey: "", ModelKey: "gpt-4o-mini",
	}, 5*time.Second)
	if r5.Status != "no_key" {
		t.Fatalf("expected no_key, got %+v", r5)
	}
}
