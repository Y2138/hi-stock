package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestResponsesForcesSingleRequiredSubmission(t *testing.T) {
	const name = "submit_market_conclusion"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data struct {
			Choice    struct{ Type, Name string } `json:"tool_choice"`
			Reasoning map[string]string           `json:"reasoning"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Choice.Type != "function" || data.Choice.Name != name || data.Reasoning["effort"] != "none" {
			t.Errorf("unexpected tool choice: %+v %v", data, err)
		}
		_, _ = w.Write([]byte(`{"status":"completed","output":[{"type":"function_call","name":"submit_market_conclusion","call_id":"fixture","arguments":"{}"}],"usage":{"input_tokens":70,"output_tokens":40,"total_tokens":110}}`))
	}))
	defer server.Close()
	tool := RegisteredTool{Spec: ToolSpec{Name: name, Parameters: map[string]any{"type": "object"}}, Handler: func(_ context.Context, _ json.RawMessage) (any, error) { return "accepted", nil }}
	result, err := RunAgentLoopWithOptions(t.Context(), NewClient(time.Second), &ModelConfig{ProviderKey: "bigmodel", BaseURL: server.URL, APIProtocol: "openai-responses", ModelKey: "fixture"}, "", "fixture", []RegisteredTool{tool}, LoopOptions{ForceRequiredTool: true, RequiredSubmission: name, TokenBudget: 100})
	if err != nil || result.FinalText != `"accepted"` {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}
