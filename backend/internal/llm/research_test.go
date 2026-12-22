package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type researchMeter func(context.Context, *ModelConfig, []Message, []ToolSpec, ChatOptions) (*ChatResponse, error)

func (m researchMeter) NextTurn(context.Context, *CallOwner, string, int64) error {
	panic("research must use the bound turn")
}
func (m researchMeter) Call(ctx context.Context, cfg *ModelConfig, msgs []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	return m(ctx, cfg, msgs, tools, opts)
}

func researchTestTools() []RegisteredTool {
	h := func(context.Context, json.RawMessage) (any, error) { panic("bypassed evidence hook") }
	return []RegisteredTool{
		{Spec: ToolSpec{Name: "read"}, FrozenProjection: true, Handler: h},
		{Spec: ToolSpec{Name: "live"}, Kind: ToolKindEvidence, Handler: h},
		{Spec: ToolSpec{Name: "write"}, Kind: ToolKindAction, FrozenProjection: true, Handler: h},
		{Spec: ToolSpec{Name: "submit"}, Kind: ToolKindSubmit, FrozenProjection: true, Handler: h},
	}
}

func TestRunResearchBounded(t *testing.T) {
	for _, tc := range []struct{ rounds, calls, wantTurns, wantReads int }{
		{0, 2, 0, 0}, {1, 0, 0, 0}, {1, 4, 1, 1}, {2, 2, 2, 2}, {3, 4, 3, 3},
	} {
		var turns, reads, reports, events, held int
		meter := researchMeter(func(ctx context.Context, _ *ModelConfig, msgs []Message, specs []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
			turns++
			if held != 1 || len(specs) != 1 || specs[0].Name != "read" || opts.MaxTokens != 100 || opts.ForceTool != "" {
				t.Fatalf("slot=%d specs=%v opts=%v", held, specs, opts)
			}
			if turns > 1 && (msgs[len(msgs)-1].Content != `{"rows":[1]}` || msgs[2].Content != "") {
				t.Fatalf("unexpected history: %+v", msgs)
			}
			resp := &ChatResponse{Content: "fabricated", Usage: Usage{TotalTokens: 20}}
			if turns == 1 {
				resp.ToolCalls = []ToolCall{{ID: "a", Name: "read", Arguments: `{}`}}
			} else if turns == 2 {
				resp.ToolCalls = []ToolCall{{ID: "b", Name: "read", Arguments: `{"k":1}`}, {ID: "c", Name: "read", Arguments: `{"k":2}`}}
			}
			return resp, nil
		})
		opts := LoopOptions{ModelOutputLimit: 100, RequiredSubmission: "submit", ForceRequiredTool: true,
			PlanSubmission: func() (ToolSpec, string) { panic("unexpected submission") },
			BeforeModel:    func(context.Context) (func(), error) { held++; return func() { held-- }, nil },
			OnModelTurn: func(_ int, _ time.Duration, u Usage, err error) {
				if err != nil || u.TotalTokens != 20 || held != 0 {
					t.Fatal(u, err, held)
				}
				reports++
			},
			Invoke: func(_ context.Context, tool RegisteredTool, args json.RawMessage) (any, error) {
				if held != 0 || tool.Spec.Name != "read" {
					t.Fatal(held, tool.Spec.Name)
				}
				reads++
				return EvidenceResult{Payload: json.RawMessage(`{"rows":[1]}`)}, nil
			},
			OnToolCall: func(_ int, _ ToolCall, _ time.Duration, n int, err error) {
				if n != len(`{"rows":[1]}`) || err != nil {
					t.Fatal(n, err)
				}
				events++
			},
		}
		got, err := RunResearch(WithMeter(t.Context(), meter, CallOwner{}), NewClient(0), &ModelConfig{BaseURL: "https://example.invalid"}, "system", "prompt", researchTestTools(), opts, tc.rounds, tc.calls)
		if err != nil || turns != tc.wantTurns || reports != turns || reads != tc.wantReads || events != reads || len(got) != reads {
			t.Fatalf("%+v: turns=%d reports=%d reads=%d events=%d results=%s err=%v", tc, turns, reports, reads, events, got, err)
		}
		for _, raw := range got {
			if string(raw) != `{"rows":[1]}` {
				t.Fatal(string(raw))
			}
		}
	}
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

func TestRunResearchGuardrails(t *testing.T) {
	for _, name := range []string{"submit", "live", "write", "args", "duplicate", "invalid", "oversized", "missing-hook", "context", "overrun", "timeout", "retry"} {
		t.Run(name, func(t *testing.T) {
			var turns, reads int
			meter := researchMeter(func(ctx context.Context, _ *ModelConfig, _ []Message, _ []ToolSpec, _ ChatOptions) (*ChatResponse, error) {
				turns++
				call := ToolCall{Name: "read", Arguments: `{"x":1}`}
				resp := &ChatResponse{Usage: Usage{TotalTokens: 50}}
				switch name {
				case "submit", "live", "write":
					call.Name = name
				case "args":
					call.Arguments = `[]`
				case "duplicate":
					if turns > 1 {
						call.Arguments = `{ "x" : 1 }`
					}
				case "overrun":
					resp.Usage.PromptTokens = 2000001
				case "timeout":
					<-ctx.Done()
					return nil, ctx.Err()
				case "retry":
					return nil, errProviderConnection
				}
				resp.ToolCalls = []ToolCall{call}
				return resp, nil
			})
			cfg := &ModelConfig{BaseURL: "https://example.invalid"}
			opts := LoopOptions{Timeout: time.Second, Invoke: func(context.Context, RegisteredTool, json.RawMessage) (any, error) {
				reads++
				switch name {
				case "invalid":
					return json.RawMessage(`{`), nil
				case "oversized":
					return strings.Repeat("a", 256<<10), nil
				}
				return json.RawMessage(`{}`), nil
			}}
			wantTurns, wantReads, wantResults, wantErr := 1, 0, 0, true
			switch name {
			case "duplicate", "overrun":
				wantTurns, wantReads, wantResults, wantErr = 2, 1, 1, false
			case "invalid", "oversized":
				wantReads = 1
			case "missing-hook":
				opts.Invoke = nil
				wantTurns = 0
			case "context":
				cfg.ContextWindow = 1
				wantTurns, wantErr = 0, false
			case "timeout":
				opts.ModelTurnTimeout = time.Millisecond
			}
			got, err := RunResearch(WithMeter(t.Context(), meter, CallOwner{}), NewClient(0), cfg, "", "prompt", researchTestTools(), opts, 3, 4)
			if (err != nil) != wantErr || turns != wantTurns || reads != wantReads || len(got) != wantResults || name == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("turns=%d reads=%d results=%s err=%v", turns, reads, got, err)
			}
		})
	}
}
