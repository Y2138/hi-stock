package llm

import (
	"context"
	"errors"
)

type MeterKey struct{}
type callOwnerKey struct{}
type inMeterKey struct{}

// CallOwner is fixed by the execution route, never by the currently active task
// or a model-generated id. A turn is one independent invocation of a model
// agent (e.g. symbol); a call is one physical provider request including retry.
type CallOwner struct {
	RunID    int64
	RunKey   string
	BranchID string
	Attempt  int
	ModelID  int64
	Turn     int64
}

// UsageRecorder owns persistence and admission locks. Model requests inside a
// metered execution cannot bypass it, including retry and cancellation paths.
type UsageRecorder interface {
	NextTurn(ctx context.Context, owner *CallOwner, branch string, modelID int64) error
	Call(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error)
}

// WithMeter binds a guard to the real run route. The model client deliberately
// has no database access; only this guard can write its per-request usage.
func WithMeter(ctx context.Context, recorder UsageRecorder, owner CallOwner) context.Context {
	ctx = context.WithValue(ctx, MeterKey{}, recorder)
	return context.WithValue(ctx, callOwnerKey{}, &owner)
}

func BoundOwner(ctx context.Context) (CallOwner, bool) {
	owner, _ := ctx.Value(callOwnerKey{}).(*CallOwner)
	if owner == nil {
		return CallOwner{}, false
	}
	return *owner, true
}

// BoundModelCall executes one request on the original client. Only the outer
// ChatWithOptions loop decides whether to retry and reserve another metric.
func BoundModelCall(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	if client, ok := ctx.Value(inMeterKey{}).(*Client); ok {
		return client.chatProtocol(ctx, cfg, messages, tools, opts)
	}
	return NewClient(0).chatOnce(ctx, cfg, messages, tools, opts)
}

func (c *Client) chatOnce(ctx context.Context, cfg *ModelConfig, messages []Message, tools []ToolSpec, opts ChatOptions) (*ChatResponse, error) {
	if recorder, ok := ctx.Value(MeterKey{}).(UsageRecorder); ok && recorder != nil {
		if _, ok := BoundOwner(ctx); !ok {
			return nil, errors.New("model call has no bound usage owner")
		}
		if client, ok := ctx.Value(inMeterKey{}).(*Client); ok {
			return client.chatProtocol(ctx, cfg, messages, tools, opts)
		}
		inner := context.WithValue(ctx, inMeterKey{}, c)
		opts.NoRetry = true
		resp, err := recorder.Call(inner, cfg, messages, tools, opts)
		if err == nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return resp, err
	}
	return c.chatProtocol(ctx, cfg, messages, tools, opts)
}

// NewTurn fixes a fresh identity for an independent agent invocation in the
// same admitted run (e.g. a subject or a different Agent). No shared mutable
// state is used, and cancelling the returned context only cancels that turn.
func NewTurn(ctx context.Context, branch string, modelID int64) (context.Context, context.CancelFunc, error) {
	recorder, _ := ctx.Value(MeterKey{}).(UsageRecorder)
	if recorder == nil {
		turn, cancel := context.WithCancel(ctx)
		return turn, cancel, nil
	}
	owner, _ := ctx.Value(callOwnerKey{}).(*CallOwner)
	if owner == nil || owner.RunID <= 0 || owner.RunKey == "" {
		return ctx, nil, errors.New("model turn is missing its run identity")
	}
	next := *owner
	if err := recorder.NextTurn(ctx, &next, branch, modelID); err != nil {
		return ctx, nil, err
	}
	turn, cancel := context.WithCancel(WithMeter(ctx, recorder, next))
	return turn, cancel, nil
}

// IsMetered reports whether the model call belongs to an admitted execution.
// UnboundMeter removes a parent run's meter before a child job is admitted.
func UnboundMeter(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, MeterKey{}, (UsageRecorder)(nil))
	return context.WithValue(ctx, callOwnerKey{}, nil)
}

func IsMetered(ctx context.Context) bool {
	_, ok := ctx.Value(MeterKey{}).(UsageRecorder)
	return ok
}
