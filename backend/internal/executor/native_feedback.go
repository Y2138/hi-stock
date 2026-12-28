package executor

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/storage"
)

// NativeFeedbackState is the frozen decision's original clock, source store
// and full authorized population. Subjects is already-researched input only.
type NativeFeedbackState struct {
	AsOf         time.Time
	Scope        string
	Store        *storage.Store
	Targets      []string
	Subjects     []string
	RunID        int64
	ModelID      int64
	AgentVersion int64
}

type nativeFeedbackHostKey struct{}

type feedbackSnapshot struct {
	prompt  string
	checked []research.NativeFeedbackCase
}

// Only the choice and explanation come from the model. Bind the identity and
// revision to a checked case already delivered in this branch, never a new read.
type caseImpact struct {
	ClaimID  string `json:"claim_id"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	RunID    int64  `json:"run_id,omitempty"`
	Revision int    `json:"revision,omitempty"`
	ForDate  string `json:"for_date,omitempty"`
}

const impactGuide = "若同一标的已核案例影响本次判断，可在对应指数结论或个股候选的 case_impact 填 claim_id、decision（采纳/不采纳/暂缓）和 reason，写明本次证据与原判断相比改变或维持了什么。无关联则省略，不能引用待核记录。"

func impactSpec() map[string]any {
	return marketObject(map[string]any{"claim_id": marketJSONType("string"), "decision": marketEnum("采纳", "不采纳", "暂缓"), "reason": marketJSONType("string")}, "claim_id", "decision", "reason")
}

func bindImpact(ctx context.Context, code string, impact *caseImpact) error {
	if impact == nil {
		return nil
	}
	impact.Reason = strings.TrimSpace(impact.Reason)
	if impact.Reason == "" || utf8.RuneCountInString(impact.Reason) > 240 || (impact.Decision != "采纳" && impact.Decision != "不采纳" && impact.Decision != "暂缓") {
		return errors.New("请说明对历史判断的取舍和影响，最多240字")
	}
	snapshot, _ := ctx.Value(nativeFeedbackHostKey{}).(feedbackSnapshot)
	for _, c := range snapshot.checked {
		if c.ClaimID == impact.ClaimID && c.Code == code && c.Revision > 0 && c.RunID > 0 {
			impact.RunID, impact.Revision, impact.ForDate = c.RunID, c.Revision, c.ForDate
			return nil
		}
	}
	return errors.New("只能引用本轮提供的同标的已核案例；没有对应案例请省略 case_impact")
}

// WithNativeFeedback captures a single immutable, read-only feedback result.
// The original tool grants, submission schemas and model weights are untouched.
// Feedback is not added to native capture or any external store. A missing
// source gives no feedback; unscoped goroutines cannot read another branch.
func WithNativeFeedback(ctx context.Context, state NativeFeedbackState) context.Context {
	req := research.NativeFeedbackRequest{AsOf: state.AsOf, Scope: state.Scope, Targets: append([]string(nil), state.Targets...), Subjects: append([]string(nil), state.Subjects...), RunID: state.RunID, ModelID: state.ModelID, AgentVersion: state.AgentVersion}
	// The immediate original publication is captured before model reasoning;
	// it cannot be replaced with a later assessment on retry or state update.
	if state.Store == nil {
		return ctx
	}
	feedback, err := research.NativeFeedbackFor(ctx, state.Store.OLTP.Reader, req)
	if err != nil {
		return context.WithValue(ctx, nativeFeedbackHostKey{}, "")
	}
	if len(feedback.Blocked) > 0 || len(feedback.Reference)+len(feedback.Pending) == 0 {
		return context.WithValue(ctx, nativeFeedbackHostKey{}, "")
	}
	return context.WithValue(ctx, nativeFeedbackHostKey{}, feedbackSnapshot{prompt: research.NativeFeedbackContext(feedback), checked: feedback.Reference})
}

func NativeFeedbackPrompt(ctx context.Context) string {
	if ctx == nil || ctx.Err() != nil {
		return ""
	}
	value, _ := ctx.Value(nativeFeedbackHostKey{}).(feedbackSnapshot)
	return value.prompt
}
