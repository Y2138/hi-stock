package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RunResearch bounds each request independently by the model context window.
// It never runs a submission plan, retries a request or returns assistant text.
func RunResearch(ctx context.Context, client *Client, cfg *ModelConfig, system, prompt string, tools []RegisteredTool, opts LoopOptions, maxRounds, maxCalls int) ([]json.RawMessage, error) {
	if maxRounds <= 0 || maxCalls <= 0 {
		return nil, nil
	}
	allowed := make(map[string]RegisteredTool)
	var specs []ToolSpec
	for _, tool := range tools {
		if !tool.FrozenProjection || tool.Kind != "" && tool.Kind != ToolKindEvidence || tool.Handler == nil || tool.Spec.Name == "" {
			continue
		}
		if _, exists := allowed[tool.Spec.Name]; exists {
			return nil, errors.New("duplicate research tool")
		}
		allowed[tool.Spec.Name] = tool
		specs = append(specs, tool.Spec)
	}
	if len(specs) == 0 {
		return nil, nil
	}
	if client == nil || cfg == nil || opts.Invoke == nil {
		return nil, errors.New("research requires a model and evidence hook")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	var messages []Message
	if system != "" {
		messages = append(messages, Message{Role: "system", Content: system})
	}
	messages = append(messages, Message{Role: "user", Content: prompt})
	toolInput, err := json.Marshal(specs)
	if err != nil {
		return nil, err
	}
	var results []json.RawMessage
	seen := make(map[string]bool)
	for step := 1; step <= maxRounds && maxCalls > 0; step++ {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		input, err := json.Marshal(messages)
		if err != nil {
			return results, err
		}
		estimate := (len(input)+len(toolInput))/2 + 256
		limit := resolveMaxTokens(cfg, ChatOptions{})
		if cfg.ContextWindow > 0 {
			limit = min(limit, cfg.ContextWindow-estimate)
		}
		if opts.ModelOutputLimit > 0 {
			limit = min(limit, opts.ModelOutputLimit)
		}
		if limit <= 0 {
			break
		}
		start := time.Now()
		resp, err := func() (*ChatResponse, error) {
			if opts.BeforeModel != nil {
				release, err := opts.BeforeModel(ctx)
				if err != nil {
					return nil, err
				}
				defer release()
			}
			turn := ctx
			if opts.ModelTurnTimeout > 0 {
				var stop context.CancelFunc
				turn, stop = context.WithTimeout(ctx, opts.ModelTurnTimeout)
				defer stop()
			}
			return client.ChatWithOptions(turn, cfg, messages, specs, ChatOptions{MaxTokens: limit, NoRetry: true})
		}()
		var usage Usage
		if resp != nil {
			usage = resp.Usage
			switch resp.FinishReason {
			case "error", "failed", "aborted":
				err = errors.New("research model did not finish")
			}
		}
		if opts.OnModelTurn != nil {
			opts.OnModelTurn(step, time.Since(start), usage, err)
		}
		if err != nil {
			return results, fmt.Errorf("research step %d: %w", step, err)
		}
		if len(resp.ToolCalls) == 0 {
			break
		}
		messages = append(messages, Message{Role: "assistant", ToolCalls: resp.ToolCalls})
		for _, call := range resp.ToolCalls {
			if err := ctx.Err(); err != nil {
				return results, err
			}
			maxCalls--
			start := time.Now()
			tool, ok := allowed[call.Name]
			args, err := evidenceRequest(json.RawMessage(call.Arguments))
			key := call.Name + "\x00" + string(args)
			if !ok {
				err = errors.New("research tool unavailable")
			}
			if err == nil && seen[key] {
				return results, nil
			}
			var payload json.RawMessage
			if err == nil {
				var out any
				out, err = opts.Invoke(ctx, tool, args)
				if err == nil {
					payload, err = evidenceJSON(out)
				}
			}
			if err == nil {
				err = ctx.Err()
			}
			if opts.OnToolCall != nil {
				opts.OnToolCall(step, call, time.Since(start), len(payload), err)
			}
			if err != nil {
				return results, err
			}
			seen[key] = true
			results = append(results, payload)
			if maxCalls == 0 {
				return results, nil
			}
			messages = append(messages, Message{Role: "tool", ToolCallID: call.ID, Content: string(payload)})
		}
	}
	return results, nil
}
