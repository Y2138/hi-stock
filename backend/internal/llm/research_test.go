package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type researchMeter func(context.Context, *ModelConfig, []Message, []ToolSpec, ChatOptions) (*ChatResponse, error)

func (m researchMeter) NextTurn(context.Context, *CallOwner, string, int64) error {
	panic("research must use the bound turn")
}
func (m researchMeter) Call(ctx context.Context, cfg *ModelConfig, msgs []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	return m(ctx, cfg, msgs, tools, opts)
}

func TestPlannedSubmissionsKeepUsageAcrossIndependentRequests(t *testing.T) {
	accepted := 0
	tool := RegisteredTool{Spec: ToolSpec{Name: "submit"}, Handler: func(context.Context, json.RawMessage) (any, error) { accepted++; return "ok", nil }}
	meter := researchMeter(func(_ context.Context, _ *ModelConfig, _ []Message, _ []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
		if opts.MaxTokens != 4096 {
			t.Fatalf("output cap changed: %d", opts.MaxTokens)
		}
		return &ChatResponse{Usage: Usage{PromptTokens: 700000, CompletionTokens: 100}, ToolCalls: []ToolCall{{Name: "submit", Arguments: `{}`}}}, nil
	})
	ctx := WithMeter(t.Context(), meter, CallOwner{})
	cfg := &ModelConfig{BaseURL: "https://example.invalid", ContextWindow: 1048576, MaxTokens: 4096}
	opts := LoopOptions{MaxSteps: 4, PlanSubmission: func() (ToolSpec, string) { return tool.Spec, "next index" }, SubmissionComplete: func() bool { return accepted == 4 }}
	result, err := RunAgentLoopWithOptions(ctx, NewClient(0), cfg, "", "", []RegisteredTool{tool}, opts)
	if err != nil || accepted != 4 || result.Usage.TotalTokens != 2800400 {
		t.Fatal(accepted, result, err)
	}
	cfg.ContextWindow = 1
	if _, err = RunAgentLoopWithOptions(ctx, NewClient(0), cfg, "", "", []RegisteredTool{tool}, opts); err == nil || accepted != 4 {
		t.Fatal("context window not enforced")
	}
}

func TestPlanResearchToolsKeepStageHistory(t *testing.T) {
	tool := func(name string, kind ToolKind) RegisteredTool {
		return RegisteredTool{Spec: ToolSpec{Name: name}, Kind: kind, Handler: func(context.Context, json.RawMessage) (any, error) {
			panic("bypassed Invoke")
		}}
	}
	read, action, submit := tool("read", ""), tool("action", ToolKindAction), tool("submit", ToolKindSubmit)
	var turn, attempts, accepted int
	opts := LoopOptions{MaxSteps: 5, PlanResearchTools: []string{"read", "action"}, ForceRequiredTool: true,
		PlanSubmission:     func() (ToolSpec, string) { return submit.Spec, "submit" },
		SubmissionComplete: func() bool { return accepted == 2 },
		Invoke: func(_ context.Context, t RegisteredTool, args json.RawMessage) (any, error) {
			if t.Spec.Name == "read" && string(args) == `{"fail":true}` {
				return nil, errors.New("research unavailable")
			}
			if t.Spec.Name == "submit" {
				if attempts == 0 {
					attempts++
					return nil, errors.New("SUBMISSION_REJECTED: invalid report")
				}
				accepted++
			}
			return t.Spec.Name, nil
		},
	}
	meter := researchMeter(func(_ context.Context, _ *ModelConfig, msgs []Message, specs []ToolSpec, chat ChatOptions) (*ChatResponse, error) {
		turn++
		if len(specs) != map[bool]int{true: 3, false: 1}[turn < 5] || specs[0].Name != submit.Spec.Name || (chat.ForceTool != "") != (turn == 5) {
			t.Fatalf("turn %d specs=%v force=%q", turn, specs, chat.ForceTool)
		}
		want := []int{1, 3, 5, 7, 1}[turn-1]
		if len(msgs) != want {
			t.Fatalf("turn %d messages=%+v", turn, msgs)
		}
		if turn == 2 && msgs[2].Content != `"read"` {
			t.Fatalf("turn %d read=%+v", turn, msgs[2])
		}
		if turn == 3 && (!strings.Contains(msgs[4].Content, "SUBMISSION_REJECTED") || msgs[2].Content != `"read"`) {
			t.Fatalf("turn %d rejected/multi result history=%+v", turn, msgs)
		}
		if turn == 5 && (msgs[0].Role != "user" || len(msgs) != 1) {
			t.Fatalf("turn %d history=%+v", turn, msgs)
		}
		next := []ToolCall{{"1", "read", "{}"}, {"2", "submit", `{"bad":true}`}, {"3", "action", "{}"}, {"4", "submit", "{}"}, {"5", "submit", "{}"}}[turn-1]
		return &ChatResponse{ToolCalls: []ToolCall{next}}, nil
	})
	result, err := RunAgentLoopWithOptions(WithMeter(t.Context(), meter, CallOwner{}), NewClient(0), &ModelConfig{BaseURL: "https://example.invalid"}, "", "", []RegisteredTool{read, action, submit}, opts)
	if err != nil || turn != 5 || accepted != 2 || result.FinalText != `"submit"` {
		t.Fatal(turn, accepted, result, err)
	}
}

func TestPlanResearchReservesCorrection(t *testing.T) {
	for _, repair := range []bool{true, false} {
		turn, reads := 0, 0
		read := RegisteredTool{Spec: ToolSpec{Name: "read"}, Handler: func(context.Context, json.RawMessage) (any, error) {
			reads++
			return "evidence", nil
		}}
		submit := RegisteredTool{Spec: ToolSpec{Name: "submit"}, Handler: func(context.Context, json.RawMessage) (any, error) {
			if turn == 9 {
				return nil, errors.New("SUBMISSION_REJECTED: bad board")
			}
			if !repair {
				return nil, errors.New("SUBMISSION_REJECTED: bad ref")
			}
			return "accepted", nil
		}}
		meter := researchMeter(func(_ context.Context, _ *ModelConfig, msgs []Message, specs []ToolSpec, chat ChatOptions) (*ChatResponse, error) {
			turn++
			calls := []ToolCall{{ID: "r", Name: "read", Arguments: `{}`}}
			if turn >= 9 {
				if len(specs) != 1 || chat.ForceTool != "submit" {
					t.Fatal(turn, specs, chat)
				}
				if turn == 10 && !strings.Contains(msgs[len(msgs)-1].Content, "bad board") {
					t.Fatal("lost rejection")
				}
				calls = append(calls, ToolCall{ID: "s", Name: "submit", Arguments: `{}`})
			}
			return &ChatResponse{ToolCalls: calls}, nil
		})
		opts := LoopOptions{MaxSteps: 10, PlanSubmitSteps: 2, ForceRequiredTool: true, PlanResearchTools: []string{"read"}, PlanSubmission: func() (ToolSpec, string) { return submit.Spec, "boards" }}
		result, err := RunAgentLoopWithOptions(WithMeter(t.Context(), meter, CallOwner{}), NewClient(0), &ModelConfig{BaseURL: "https://example.invalid"}, "", "", []RegisteredTool{read, submit}, opts)
		if turn != 10 || reads != 8 || (repair && (err != nil || result.FinalText != `"accepted"`)) || (!repair && (err == nil || !strings.Contains(err.Error(), "bad ref"))) {
			t.Fatal(turn, reads, result, err)
		}
	}
}

func TestPlanResearchToolsStopOnLastStep(t *testing.T) {
	invoke := 0
	research, submit := RegisteredTool{Spec: ToolSpec{Name: "read"}, Handler: func(context.Context, json.RawMessage) (any, error) { invoke++; return "read", nil }},
		RegisteredTool{Spec: ToolSpec{Name: "submit"}, Kind: ToolKindSubmit, Handler: func(context.Context, json.RawMessage) (any, error) { invoke++; return "submit", nil }}
	turn := 0
	meter := researchMeter(func(_ context.Context, _ *ModelConfig, _ []Message, specs []ToolSpec, _ ChatOptions) (*ChatResponse, error) {
		turn++
		if len(specs) != 1 || specs[0].Name != "submit" || turn > 1 {
			t.Fatalf("turn=%d specs=%v", turn, specs)
		}
		return &ChatResponse{ToolCalls: []ToolCall{{ID: "read", Name: "read", Arguments: `{}`}, {ID: "submit", Name: "submit", Arguments: `{}`}}}, nil
	})
	opts := LoopOptions{MaxSteps: 1, ForceRequiredTool: true, PlanResearchTools: []string{"read"}, PlanSubmission: func() (ToolSpec, string) { return submit.Spec, "submit" }, Invoke: func(_ context.Context, tool RegisteredTool, _ json.RawMessage) (any, error) {
		if tool.Spec.Name != "submit" {
			t.Fatal("invoked research on last step")
		}
		invoke++
		return "submit", nil
	}}
	result, err := RunAgentLoopWithOptions(WithMeter(t.Context(), meter, CallOwner{}), NewClient(0), &ModelConfig{BaseURL: "https://example.invalid"}, "", "", []RegisteredTool{research, submit}, opts)
	if err != nil || invoke != 1 || result.FinalText != `"submit"` {
		t.Fatal(err, invoke, result)
	}
}
