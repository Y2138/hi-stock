package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPartialUsageDoesNotInventTokens(t *testing.T) {
	for _, raw := range []string{`{"prompt_tokens":0}`, `{"input_tokens":0}`} {
		var parsed providerUsage
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatal(err)
		}
		u := parsed.usage()
		if !u.Reported() || !u.InputReported() || u.OutputReported() {
			t.Fatalf("usage=%+v", u)
		}
	}
}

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

func TestLoopBoundsModelTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	var observed error
	_, err := RunAgentLoopWithOptions(context.Background(), NewClient(time.Second), &ModelConfig{BaseURL: srv.URL, ModelKey: "fixture"}, "", "ping", nil, LoopOptions{ModelTurnTimeout: 20 * time.Millisecond, OnModelTurn: func(step int, _ time.Duration, _ Usage, err error) {
		if step == 1 {
			observed = err
		}
	}})
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(observed, context.DeadlineExceeded) {
		t.Fatalf("loop err=%v observed=%v", err, observed)
	}
}

func TestInsufficientBalance402NoRetryAndProbeDetail(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":"insufficient_balance"}`))
	}))
	defer srv.Close()

	cfg := &ModelConfig{
		APIProtocol: "openai-completions",
		BaseURL:     srv.URL,
		APIKey:      "sk-test-secret",
		ModelKey:    "glm-test",
		MaxTokens:   128,
	}
	_, err := NewClient(5*time.Second).Chat(context.Background(), cfg, []Message{{Role: "user", Content: "hi"}}, nil)
	if hits != 1 {
		t.Fatalf("expected 1 attempt without retry on 402, got %d", hits)
	}
	if msg := InsufficientBalanceMessage(err); msg == "" {
		t.Fatalf("expected insufficient balance message, got err=%v", err)
	}
	if err != nil && (err.Error() == "" || strings.Contains(err.Error(), "sk-test-secret")) {
		t.Fatalf("unexpected error or key leak: %v", err)
	}
	probe := ProbeConfig(context.Background(), NewClient(5*time.Second), cfg, 5*time.Second)
	if probe.OK || probe.HTTPStatus != http.StatusPaymentRequired || probe.Detail == "" {
		t.Fatalf("unexpected 402 probe result: %+v", probe)
	}
}

func TestLoopOnToolCallAndProviderErrorFinishReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "error",
				"message":       map[string]any{"role": "assistant", "content": ""},
			}},
		})
	}))
	defer srv.Close()

	cfg := &ModelConfig{APIProtocol: "openai", BaseURL: srv.URL, ModelKey: "test"}
	_, err := RunAgentLoopWithOptions(context.Background(), NewClient(5*time.Second), cfg, "", "hi", nil, LoopOptions{MaxSteps: 3})
	if err == nil || !strings.Contains(err.Error(), "finish_reason=error") {
		t.Fatalf("expected immediate failure on finish_reason=error, got %v", err)
	}
}

func TestCompactStaleToolMessages(t *testing.T) {
	bigArgs := `{"payload":"` + strings.Repeat("a", 4000) + `"}`
	bigTool := `{"rows":"` + strings.Repeat("b", 30000) + `"}`
	recentArgs := `{"payload":"` + strings.Repeat("c", 3000) + `"}`
	recentTool := `{"error":"retry me"}`

	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "prompt"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "submit_market_conclusion", Arguments: bigArgs}}},
		{Role: "tool", ToolCallID: "1", Content: bigTool},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "2", Name: "submit_market_conclusion", Arguments: recentArgs}}},
		{Role: "tool", ToolCallID: "2", Content: recentTool},
	}

	compactStaleToolMessages(msgs, 1)

	if !strings.Contains(msgs[2].ToolCalls[0].Arguments, `"compacted":true`) {
		t.Fatalf("expected older oversized tool call arguments to be compacted, got len=%d", len(msgs[2].ToolCalls[0].Arguments))
	}
	if !strings.Contains(msgs[3].Content, `"compacted":true`) {
		t.Fatalf("expected older large tool response to be compacted, got len=%d", len(msgs[3].Content))
	}
	if msgs[4].ToolCalls[0].Arguments != recentArgs {
		t.Fatalf("expected most recent assistant turn arguments to stay verbatim")
	}
	if msgs[5].Content != recentTool {
		t.Fatalf("expected most recent tool response to stay verbatim")
	}
}

func TestCompactStaleToolMessagesPreservesBoardMembersAndHandles(t *testing.T) {
	rows := make([]map[string]any, 0, 40)
	refs := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		code := "6000" + strings.Repeat("0", 2-len(strconv.Itoa(i))) + strconv.Itoa(i) + ".SH"
		ref := "market_bar:" + code + ":2026-12-30"
		refs = append(refs, ref)
		rows = append(rows, map[string]any{
			"code":        code,
			"name":        "样本股" + strconv.Itoa(i),
			"price":       10.5 + float64(i)*0.1,
			"change_pct":  1.2,
			"streak":      i % 2,
			"ref":         ref,
			"deep":        strings.Repeat("x", 450),
			"source_time": "2026-12-30T15:00:00+08:00",
		})
	}
	boardPayload, err := json.Marshal(map[string]any{
		"board_code":    "884310.TI",
		"as_of":         "2026-12-30T15:00:00+08:00",
		"total":         40,
		"rows":          rows,
		"refs":          refs,
		"native_tables": []map[string]any{{"handle": "tbl_board_001", "rows": 40}},
	})
	if err != nil {
		t.Fatal(err)
	}
	historyPayload, err := json.Marshal(map[string]any{
		"bars":          strings.Repeat("h", 14000),
		"native_tables": []map[string]any{{"handle": "tbl_hist_002", "rows": 120}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "prompt"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "read_board_members", Arguments: `{"board_code":"884310.TI"}`}}},
		{Role: "tool", ToolCallID: "1", Content: string(boardPayload)},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "2", Name: "read_sector_history", Arguments: `{"codes":["600000.SH"]}`}}},
		{Role: "tool", ToolCallID: "2", Content: string(historyPayload)},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "3", Name: "submit_sector_selection", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "3", Content: `{"ok":true}`},
	}

	compactStaleToolMessages(msgs, 1)

	if len(msgs[3].Content) >= len(boardPayload) || !strings.Contains(msgs[3].Content, `"compacted":true`) {
		t.Fatalf("expected board payload compacted, before=%d after=%d", len(boardPayload), len(msgs[3].Content))
	}
	var compactedBoard struct {
		BoardCode    string           `json:"board_code"`
		Members      []map[string]any `json:"members"`
		NativeTables []map[string]any `json:"native_tables"`
	}
	if err := json.Unmarshal([]byte(msgs[3].Content), &compactedBoard); err != nil {
		t.Fatalf("unmarshal compacted board: %v", err)
	}
	if compactedBoard.BoardCode != "884310.TI" || len(compactedBoard.Members) != 40 || len(compactedBoard.NativeTables) != 1 || compactedBoard.NativeTables[0]["handle"] != "tbl_board_001" {
		t.Fatalf("unexpected compacted board: code=%s members=%d native=%+v", compactedBoard.BoardCode, len(compactedBoard.Members), compactedBoard.NativeTables)
	}
	for i, m := range compactedBoard.Members {
		if m["ref"] != refs[i] {
			t.Fatalf("member %d lost ref: got %v want %s", i, m["ref"], refs[i])
		}
	}
	if !strings.Contains(msgs[5].Content, `"compacted":true`) || !strings.Contains(msgs[5].Content, `"tbl_hist_002"`) {
		t.Fatalf("expected history native_tables preserved, got %s", msgs[5].Content)
	}
}

func TestAgentLoopOnToolTripFiresOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n <= 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id":       "tc_" + strconv.Itoa(int(n)),
							"type":     "function",
							"function": map[string]any{"name": "bad_tool", "arguments": `{}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "done"},
			}},
		})
	}))
	defer srv.Close()

	cfg := &ModelConfig{APIProtocol: "openai", BaseURL: srv.URL, APIKey: "fixture", ModelKey: "test", MaxTokens: 256}
	var tripped []string
	var tripErr error
	tools := []RegisteredTool{{
		Spec: ToolSpec{Name: "bad_tool", Description: "always fails non-retryable", Parameters: map[string]any{"type": "object"}},
		Handler: func(context.Context, json.RawMessage) (any, error) {
			return nil, errors.New("EVIDENCE_READ_FAILED: boom")
		},
	}}
	res, err := RunAgentLoopWithOptions(context.Background(), NewClient(5*time.Second), cfg, "sys", "go", tools, LoopOptions{
		MaxSteps: 5,
		OnToolTrip: func(name string, err error) {
			tripped = append(tripped, name)
			tripErr = err
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.FinalText != "done" || len(tripped) != 1 || tripped[0] != "bad_tool" || tripErr == nil || !strings.Contains(tripErr.Error(), "EVIDENCE_READ_FAILED") {
		t.Fatalf("unexpected trip state: final=%q tripped=%v err=%v", res.FinalText, tripped, tripErr)
	}
}
