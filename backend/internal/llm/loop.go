package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ToolHandler executes a registered domain tool.
type ToolHandler func(ctx context.Context, args json.RawMessage) (any, error)

// ToolKind classifies how a tool interacts with middleware such as EvidenceHook.
type ToolKind string

const (
	// ToolKindEvidence (default when empty) is a read-only fact tool returning EvidenceResult.
	ToolKindEvidence ToolKind = "evidence"
	// ToolKindAction is a domain read/write helper (e.g. search_experiences, propose_*)
	// that returns a plain JSON payload and is audited without evidence-blob replay.
	ToolKindAction ToolKind = "action"
	// ToolKindSubmit is a terminal submission tool.
	ToolKindSubmit ToolKind = "submit"
)

type RegisteredTool struct {
	Version string
	Kind    ToolKind
	Spec    ToolSpec
	Handler ToolHandler
	// FrozenProjection is only for pure reads of the run's immutable input.
	// It must never access mutable data or an external service during replay.
	FrozenProjection bool
	// NativeSource marks read-only tabular evidence tools whose authorized
	// responses may be captured into the isolated calculation session.
	NativeSource bool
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
	return RunAgentLoopWithOptions(ctx, client, cfg, systemPrompt, userPrompt, tools, LoopOptions{MaxSteps: maxSteps})
}

type LoopOptions struct {
	MaxSteps           int
	Timeout            time.Duration
	ModelTurnTimeout   time.Duration // Bounds the provider request, excluding quota wait.
	ForceRequiredTool  bool
	ModelOutputLimit   int // Optional per-turn output cap below the configured model limit.
	OnModelTurn        func(step int, elapsed time.Duration, usage Usage, err error)
	OnToolCall         func(step int, call ToolCall, elapsed time.Duration, resultBytes int, err error)
	OnToolTrip         func(toolName string, err error)
	RequiredSubmission string
	SubmissionComplete func() bool               // Optional completion predicate for multi-stage submissions.
	PlanSubmission     func() (ToolSpec, string) // Next incomplete stage and its scoped prompt.
	PlanResearchTools  []string                  // Optional registered non-submission tools co-exposed with the planned submission.
	PlanSubmitSteps    int                       // Submission-only tail of a planned research stage (default one).
	BeforeModel        func(context.Context) (release func(), err error)
	Invoke             func(context.Context, RegisteredTool, json.RawMessage) (any, error)
}

func RunAgentLoopWithOptions(ctx context.Context, client *Client, cfg *ModelConfig, systemPrompt, userPrompt string, tools []RegisteredTool, opts LoopOptions) (*LoopResult, error) {
	if client == nil || cfg == nil {
		return nil, fmt.Errorf("agent model is not configured")
	}
	maxSteps := opts.MaxSteps
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	if maxSteps <= 0 {
		maxSteps = 200
	}
	specs := make([]ToolSpec, 0, len(tools))
	handlers := make(map[string]RegisteredTool, len(tools))
	for _, t := range tools {
		specs = append(specs, t.Spec)
		handlers[t.Spec.Name] = t
	}

	if opts.RequiredSubmission != "" && handlers[opts.RequiredSubmission].Handler == nil {
		return nil, fmt.Errorf("required submission tool is not registered")
	}
	planResearchTools := make(map[string]RegisteredTool, len(opts.PlanResearchTools))
	for _, name := range opts.PlanResearchTools {
		tool, registered := handlers[name]
		if _, duplicate := planResearchTools[name]; !registered || name == "" || tool.Handler == nil ||
			(tool.Kind != "" && tool.Kind != ToolKindEvidence && tool.Kind != ToolKindAction) || name == opts.RequiredSubmission || duplicate {
			return nil, fmt.Errorf("planned research tool %q is not an allowed registered non-submission tool", name)
		}
		planResearchTools[name] = tool
	}
	if len(opts.PlanResearchTools) > 0 && opts.PlanSubmission == nil {
		return nil, fmt.Errorf("planned research tools require a planned submission")
	}

	messages := make([]Message, 0, 16)
	if systemPrompt != "" {
		messages = append(messages, Message{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, Message{Role: "user", Content: userPrompt})

	result := &LoopResult{}
	var lastFeedback string
	var lastRejection error
	lastResearchStep := maxSteps - max(1, opts.PlanSubmitSteps)
	resetPlanStage := true
	consecutiveFail := map[string]int{}
	tripped := map[string]bool{}
	for step := 1; step <= maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		t0 := time.Now()
		turnSpecs := specs
		required := opts.RequiredSubmission
		researchAllowed := false
		if opts.PlanSubmission != nil {
			spec, prompt := opts.PlanSubmission()
			if handlers[spec.Name].Handler == nil {
				return result, fmt.Errorf("planned submission tool is not registered")
			}
			required, turnSpecs = spec.Name, []ToolSpec{spec}
			research := len(opts.PlanResearchTools) > 0
			if !research || resetPlanStage {
				messages = messages[:0]
				if systemPrompt != "" {
					messages = append(messages, Message{Role: "system", Content: systemPrompt})
				}
				messages = append(messages, Message{Role: "user", Content: prompt + lastFeedback})
			}
			resetPlanStage = false
			researchAllowed = research && step <= lastResearchStep && required != ""
			if researchAllowed {
				for _, tool := range tools {
					research, allowed := planResearchTools[tool.Spec.Name]
					if allowed && research.Handler != nil && tool.Spec.Name != spec.Name {
						turnSpecs = append(turnSpecs, tool.Spec)
					}
				}
			}
			if researchAllowed && maxSteps >= 5 && step == lastResearchStep {
				if _, hasDiscard := planResearchTools["discard_research"]; hasDiscard {
					messages = append(messages, Message{Role: "user", Content: "最后一轮研究：停止新增计算，立即完成 verify_research 或调用 discard_research 舍弃未复核结果。之后只能提交 " + required + "。"})
				}
			}
			if step > 2 {
				keep := 2
				if lastFeedback != "" {
					keep = 1
				}
				compactStaleToolMessages(messages, keep)
			}
		} else if required != "" && step == maxSteps {
			turnSpecs = []ToolSpec{handlers[required].Spec}
			messages = append(messages, Message{Role: "user", Content: "现在仅能调用指定的提交工具。请用已有证据完成结构化提交，明确写出缺项。"})
		} else {
			if required != "" && maxSteps >= 5 && step == maxSteps-2 {
				messages = append(messages, Message{Role: "user", Content: "剩余步数仅剩 3 步，请停止新增取证或计算，尽快调用 " + required + " 完成提交；若有未复核计算请先复核或弃用。"})
			} else if required != "" && maxSteps >= 5 && opts.SubmissionComplete != nil && step == maxSteps-1 {
				closing := []ToolSpec{handlers[required].Spec}
				if discard, ok := handlers["discard_research"]; ok && discard.Handler != nil {
					closing = append(closing, discard.Spec)
				}
				turnSpecs = closing
				messages = append(messages, Message{Role: "user", Content: "倒数第 2 步：当前仅允许提交或弃用未复核计算，请立即调用 " + required + "，为最终收尾预留最后 1 步。"})
			}
			if step > 2 {
				keep := 2
				if lastFeedback != "" {
					keep = 1
				}
				compactStaleToolMessages(messages, keep)
			}
		}
		limit := resolveMaxTokens(cfg, ChatOptions{})
		if cfg.ContextWindow > 0 {
			input, err := json.Marshal(messages)
			if err != nil {
				return result, err
			}
			toolInput, err := json.Marshal(turnSpecs)
			if err != nil {
				return result, err
			}
			limit = min(limit, cfg.ContextWindow-(len(input)+len(toolInput))/2-256)
			if limit <= 0 {
				return result, fmt.Errorf("current request exceeds model context window")
			}
		}
		resp, err := func() (*ChatResponse, error) {
			if opts.BeforeModel != nil {
				release, err := opts.BeforeModel(ctx)
				if err != nil {
					return nil, err
				}
				defer release()
			}
			turnCtx := ctx
			if opts.ModelOutputLimit > 0 {
				limit = min(limit, opts.ModelOutputLimit)
			}
			chat := ChatOptions{MaxTokens: limit}
			if opts.ForceRequiredTool && len(turnSpecs) == 1 && turnSpecs[0].Name == required {
				chat.ForceTool = required
			}
			if opts.ModelTurnTimeout > 0 {
				var cancel context.CancelFunc
				turnCtx, cancel = context.WithTimeout(turnCtx, opts.ModelTurnTimeout)
				defer cancel()
			}
			return client.ChatWithOptions(turnCtx, cfg, messages, turnSpecs, chat)
		}()
		if opts.OnModelTurn != nil {
			var usage Usage
			if resp != nil {
				usage = resp.Usage
			}
			opts.OnModelTurn(step, time.Since(t0), usage, err)
		}
		if err != nil {
			return result, fmt.Errorf("agent loop step %d: %w", step, err)
		}
		result.Usage.PromptTokens += resp.Usage.PromptTokens
		result.Usage.CompletionTokens += resp.Usage.CompletionTokens
		result.Usage.TotalTokens += max(resp.Usage.TotalTokens, resp.Usage.PromptTokens+resp.Usage.CompletionTokens)
		result.Steps = append(result.Steps, StepTrace{
			Step:       step,
			DurationMs: time.Since(t0).Milliseconds(),
			ToolCalls:  resp.ToolCalls,
			Usage:      resp.Usage,
		})

		if len(resp.ToolCalls) == 0 {
			if resp.FinishReason == "error" || resp.FinishReason == "failed" || resp.FinishReason == "aborted" {
				return result, fmt.Errorf("agent loop step %d: provider returned finish_reason=%s", step, resp.FinishReason)
			}
			if required == "" {
				if strings.TrimSpace(resp.Content) == "" {
					return result, fmt.Errorf("model returned no final answer")
				}
				result.FinalText = resp.Content
				return result, nil
			}
			lastFeedback = "\n上一轮未收到有效调用。直接提交，不输出分析正文。"
			messages = append(messages, Message{Role: "assistant", Content: resp.Content})
			messages = append(messages, Message{Role: "user", Content: "尚未收到有效提交，请调用 " + required})
			continue
		}

		messages = append(messages, Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		if len(resp.ToolCalls) > 24 {
			return result, fmt.Errorf("too many tool calls in one turn")
		}
		lastFeedback = ""
		for ordinal, tc := range resp.ToolCalls {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			toolStart := time.Now()
			tool, ok := handlers[tc.Name]
			var out any
			var callErr error
			executed := false
			args := json.RawMessage(tc.Arguments)
			_, isResearch := planResearchTools[tc.Name]
			switch {
			case tripped[tc.Name] && tc.Name != required:
				callErr = fmt.Errorf("TOOL_CIRCUIT_OPEN: tool %s tripped after repeated failures", tc.Name)
			case !ok || tool.Handler == nil || ((opts.PlanSubmission != nil || step == maxSteps) && required != "" && tc.Name != required && !(researchAllowed && isResearch)):
				callErr = fmt.Errorf("tool unavailable")
			case len(args) > 65536 || !json.Valid(args) || !strings.HasPrefix(strings.TrimSpace(string(args)), "{"):
				callErr = fmt.Errorf("tool arguments must be a JSON object within 64 KiB")
			case opts.Invoke != nil:
				executed = true
				out, callErr = opts.Invoke(ctx, tool, args)
			default:
				executed = true
				out, callErr = tool.Handler(ctx, args)
			}
			if callErr != nil {
				env := classifyToolError(tc.Name, callErr)
				if tc.Name != required {
					consecutiveFail[tc.Name]++
					if (!env.Retryable && consecutiveFail[tc.Name] >= 2) || consecutiveFail[tc.Name] >= 4 {
						if !tripped[tc.Name] {
							tripped[tc.Name] = true
							if opts.OnToolTrip != nil {
								opts.OnToolTrip(tc.Name, callErr)
							}
						}
					}
				}
				out = env
				if tc.Name == required {
					lastRejection = callErr
					lastFeedback = "\n上一轮提交失败：" + callErr.Error() + "。请修正并直接提交。"
				}
			} else {
				consecutiveFail[tc.Name] = 0
			}
			payload, err := json.Marshal(out)
			if executed && resp.RecordTool != nil {
				resp.RecordTool(ordinal+1, tool.Spec.Name, toolStart, len(args), len(payload), callErr == nil && err == nil && len(payload) <= 256<<10)
			}
			if err != nil || len(payload) > 256<<10 {
				payload = []byte(`{"error":"tool response invalid or too large; narrow the request"}`)
			}
			if opts.OnToolCall != nil {
				opts.OnToolCall(step, tc, time.Since(toolStart), len(payload), callErr)
			}
			if err == nil && len(payload) <= 256<<10 && callErr == nil && tc.Name == required && (opts.SubmissionComplete == nil || opts.SubmissionComplete()) {
				result.FinalText = string(payload)
				return result, nil
			}
			messages = append(messages, Message{Role: "tool", ToolCallID: tc.ID, Content: string(payload)})
			if callErr == nil && !resetPlanStage && opts.PlanSubmission != nil && tc.Name == required {
				lastRejection = nil
				resetPlanStage = true
				break
			}
		}

	}

	if opts.PlanSubmitSteps > 1 && lastRejection != nil {
		return result, fmt.Errorf("agent loop reached max steps (%d) without final answer; 最后一次提交失败：%w", maxSteps, lastRejection)
	}
	return result, fmt.Errorf("agent loop reached max steps (%d) without final answer", maxSteps)
}

type toolErrorEnvelope struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Hint      string `json:"hint"`
}

func classifyToolError(toolName string, err error) toolErrorEnvelope {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "TOOL_CIRCUIT_OPEN"):
		return toolErrorEnvelope{
			Error:     msg,
			Code:      "TOOL_CIRCUIT_OPEN",
			Retryable: false,
			Hint:      "该工具已连续多次失败并熔断，禁止继续调用或试探，请基于已有信息完成任务。",
		}
	case strings.HasPrefix(msg, "EVIDENCE_PROVENANCE_REQUIRED"),
		strings.HasPrefix(msg, "EVIDENCE_SCOPE_INVALID"),
		strings.HasPrefix(msg, "EVIDENCE_PERSIST_FAILED"),
		strings.HasPrefix(msg, "EVIDENCE_READ_FAILED"):
		code := strings.SplitN(msg, ":", 2)[0]
		return toolErrorEnvelope{
			Error:     msg,
			Code:      code,
			Retryable: false,
			Hint:      "系统内部工具契约或存储异常，请勿重复试探调用此工具；请改用其他可用工具或在缺数说明中如实标注。",
		}
	case strings.HasPrefix(msg, "EVIDENCE_NOT_FOUND"):
		return toolErrorEnvelope{
			Error:     msg,
			Code:      "EVIDENCE_NOT_FOUND",
			Retryable: false,
			Hint:      "回放模式下无该条证据记录，请勿重复调用相同参数。",
		}
	case strings.HasPrefix(msg, "SUBMISSION_REJECTED"), strings.HasPrefix(msg, "TOOL_ACTION_FAILED"):
		code := strings.SplitN(msg, ":", 2)[0]
		return toolErrorEnvelope{
			Error:     msg,
			Code:      code,
			Retryable: true,
			Hint:      "参数或业务校验未通过，请根据 error 中的具体原因修正后重试；若提示重复或超限则勿重复提交。",
		}
	case strings.Contains(msg, "tool arguments must be a JSON object"):
		return toolErrorEnvelope{
			Error:     msg,
			Code:      "INVALID_ARGS",
			Retryable: true,
			Hint:      "请传入合法的 JSON 对象作为工具参数。",
		}
	case msg == "tool unavailable":
		return toolErrorEnvelope{
			Error:     msg,
			Code:      "TOOL_UNAVAILABLE",
			Retryable: false,
			Hint:      "当前阶段该工具不可用，请直接调用最终提交工具收口。",
		}
	default:
		return toolErrorEnvelope{
			Error:     msg,
			Code:      "TOOL_ERROR",
			Retryable: true,
			Hint:      "工具执行失败，可调整参数重试一次；若连续失败请改用其他工具或如实说明缺数，切勿发送测试载荷。",
		}
	}
}

// compactStaleToolMessages shrinks large tool responses and older oversized
// tool-call arguments (such as rejected submission payloads) once the
// conversation grows past 32 KiB, preventing O(N^2) prompt token growth
// while keeping the most recent turns verbatim.
func compactStaleToolMessages(messages []Message, keepRecentTurns int) {
	totalChars := 0
	for _, m := range messages {
		totalChars += len(m.Content)
		for _, tc := range m.ToolCalls {
			totalChars += len(tc.Arguments)
		}
	}
	if totalChars <= 32000 {
		return
	}
	// Find the boundary index of the last `keepRecentTurns` assistant turns.
	cutoff := 0
	turnsSeen := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			turnsSeen++
			if turnsSeen >= keepRecentTurns {
				cutoff = i
				break
			}
		}
	}
	for i := 0; i < cutoff; i++ {
		if messages[i].Role == "assistant" && len(messages[i].ToolCalls) > 0 {
			for j := range messages[i].ToolCalls {
				orig := len(messages[i].ToolCalls[j].Arguments)
				if orig <= 1500 {
					continue
				}
				stub, err := json.Marshal(map[string]any{
					"compacted":      true,
					"original_bytes": orig,
					"note":           "older tool call arguments compacted to reduce prompt tokens",
				})
				if err == nil {
					messages[i].ToolCalls[j].Arguments = string(stub)
				}
			}
			continue
		}
		if messages[i].Role != "tool" || len(messages[i].Content) <= 2000 {
			continue
		}
		messages[i].Content = compactToolOutput(messages[i].Content)
	}
}

func compactToolOutput(content string) string {
	if len(content) <= 2000 {
		return content
	}
	orig := len(content)
	var obj map[string]any
	if json.Unmarshal([]byte(content), &obj) == nil && obj != nil {
		if boardCode, ok := obj["board_code"].(string); ok && strings.TrimSpace(boardCode) != "" {
			rawRows, hasRows := obj["rows"].([]any)
			rawRefs, hasRefs := obj["refs"].([]any)
			if hasRows || hasRefs {
				stub := map[string]any{
					"compacted":      true,
					"original_bytes": orig,
					"board_code":     boardCode,
					"note":           "older board members compacted; preserved board ownership, prices and refs for submission",
				}
				if v, ok := obj["as_of"]; ok {
					stub["as_of"] = v
				}
				if v, ok := obj["total"]; ok {
					stub["total"] = v
				}
				if v, ok := obj["native_tables"]; ok {
					stub["native_tables"] = v
				}
				topRefs := make([]string, 0, len(rawRefs))
				for _, rr := range rawRefs {
					if s, ok := rr.(string); ok {
						topRefs = append(topRefs, s)
					} else {
						topRefs = append(topRefs, "")
					}
				}
				if len(rawRows) > 0 {
					members := make([]map[string]any, 0, len(rawRows))
					for idx, item := range rawRows {
						row, ok := item.(map[string]any)
						if !ok {
							continue
						}
						m := map[string]any{}
						for _, k := range []string{"code", "name", "change_pct"} {
							if v, exists := row[k]; exists && v != nil {
								m[k] = v
							}
						}
						if v, exists := row["price"]; exists && v != nil {
							m["price"] = v
						} else if v, exists := row["close"]; exists && v != nil {
							m["close"] = v
						}
						if v, exists := row["streak"]; exists && v != nil {
							switch n := v.(type) {
							case float64:
								if n != 0 {
									m["streak"] = n
								}
							case int:
								if n != 0 {
									m["streak"] = n
								}
							}
						}
						if ref, ok := row["ref"].(string); ok && ref != "" {
							m["ref"] = ref
						} else if idx < len(topRefs) && topRefs[idx] != "" {
							m["ref"] = topRefs[idx]
						}
						if len(m) > 0 {
							members = append(members, m)
						}
					}
					if len(members) > 0 {
						stub["members"] = members
					} else if hasRefs {
						stub["refs"] = obj["refs"]
					}
				} else if hasRefs {
					stub["refs"] = obj["refs"]
				}
				if encoded, err := json.Marshal(stub); err == nil && len(encoded) < orig {
					return string(encoded)
				}
			}
		}
		_, hasNative := obj["native_tables"]
		_, hasHandle := obj["handle"]
		if hasNative || hasHandle {
			preview := content
			if len(preview) > 400 {
				preview = preview[:400]
			}
			stub := map[string]any{
				"compacted":      true,
				"original_bytes": orig,
				"note":           "older tool output compacted to reduce context size; preserved native table handles",
				"preview":        preview,
			}
			if hasNative {
				stub["native_tables"] = obj["native_tables"]
			}
			if hasHandle {
				stub["handle"] = obj["handle"]
			}
			if encoded, err := json.Marshal(stub); err == nil && len(encoded) < orig {
				return string(encoded)
			}
		}
	}
	preview := content
	if len(preview) > 400 {
		preview = preview[:400]
	}
	stub, err := json.Marshal(map[string]any{
		"compacted":      true,
		"original_bytes": orig,
		"note":           "older tool output compacted to reduce context size; facts already seen in prior turn",
		"preview":        preview,
	})
	if err != nil {
		return content
	}
	return string(stub)
}
