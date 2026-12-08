package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// ToolHandler executes a registered read-only domain tool.
type ToolHandler func(ctx context.Context, args json.RawMessage) (any, error)

type RegisteredTool struct {
	Spec    ToolSpec
	Handler ToolHandler
}

type StepTrace struct {
	Step       int        `json:"step"`
	DurationMs int64      `json:"duration_ms"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	Usage      Usage      `json:"usage"`
}

type LoopResult struct {
	FinalText string      `json:"final_text"`
	Steps     []StepTrace `json:"steps"`
	Usage     Usage       `json:"usage"`
}

// RunAgentLoop executes a bounded multi-turn tool loop without giving agents arbitrary SQL write access.
func RunAgentLoop(
	ctx context.Context,
	client *Client,
	cfg *ModelConfig,
	systemPrompt string,
	userPrompt string,
	tools []RegisteredTool,
	maxSteps int,
) (*LoopResult, error) {
	if maxSteps <= 0 {
		maxSteps = 8
	}
	specs := make([]ToolSpec, 0, len(tools))
	handlers := make(map[string]ToolHandler, len(tools))
	for _, t := range tools {
		specs = append(specs, t.Spec)
		handlers[t.Spec.Name] = t.Handler
	}

	messages := make([]Message, 0, 16)
	if systemPrompt != "" {
		messages = append(messages, Message{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, Message{Role: "user", Content: userPrompt})

	result := &LoopResult{}
	for step := 1; step <= maxSteps; step++ {
		t0 := time.Now()
		resp, err := client.Chat(ctx, cfg, messages, specs)
		if err != nil {
			return result, fmt.Errorf("agent loop step %d: %w", step, err)
		}
		result.Usage.PromptTokens += resp.Usage.PromptTokens
		result.Usage.CompletionTokens += resp.Usage.CompletionTokens
		result.Usage.TotalTokens += resp.Usage.TotalTokens
		result.Steps = append(result.Steps, StepTrace{
			Step:       step,
			DurationMs: time.Since(t0).Milliseconds(),
			ToolCalls:  resp.ToolCalls,
			Usage:      resp.Usage,
		})

		if len(resp.ToolCalls) == 0 {
			result.FinalText = resp.Content
			return result, nil
		}

		messages = append(messages, Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		for _, tc := range resp.ToolCalls {
			var toolOutput string
			h, ok := handlers[tc.Name]
			if !ok {
				toolOutput = fmt.Sprintf(`{"error":"unknown tool %s"}`, tc.Name)
			} else {
				out, err := h(ctx, json.RawMessage(tc.Arguments))
				if err != nil {
					b, _ := json.Marshal(map[string]any{"error": err.Error()})
					toolOutput = string(b)
				} else {
					b, err := json.Marshal(out)
					if err != nil {
						toolOutput = fmt.Sprintf(`{"error":"marshal tool result: %v"}`, err)
					} else {
						toolOutput = string(b)
					}
				}
			}
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    toolOutput,
			})
		}
	}

	return result, fmt.Errorf("agent loop reached max steps (%d) without final answer", maxSteps)
}
