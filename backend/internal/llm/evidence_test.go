package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func newEvidenceTestStore(t *testing.T) (*storage.Store, EvidenceScope, func(string, ...any)) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_run(id,status,attempt_count,session_id) VALUES (1,'running',1,17),(2,'running',1,18)`)
	anchor := time.Date(2026, 1, 2, 7, 0, 0, 0, time.UTC)
	return store, EvidenceScope{RunID: 1, SessionID: 17, BranchID: "market", ScopeKey: "2026-01-02:close", Attempt: 1, AnchorAt: anchor, CutoffAt: anchor.Add(time.Hour)}, exec
}

func TestEvidenceReadThrough(t *testing.T) {
	store, scope, exec := newEvidenceTestStore(t)
	ctx := context.Background()
	calls := 0
	payload := strings.Repeat("fixture", 800)
	tool := RegisteredTool{Spec: ToolSpec{Name: "bars"}, Version: "v2", Handler: func(context.Context, json.RawMessage) (any, error) {
		calls++
		return EvidenceResult{AsOf: scope.AnchorAt.Add(-time.Hour), AvailableAt: scope.CutoffAt, DataKind: "historical_bar",
			Source: "fixture", DataVersion: "load-1", Payload: map[string]any{"payload": payload}, Gaps: []string{"missing-volume"}}, nil
	}}
	const args = `{"z":[1,2],"a":"test-private-argument"}`
	first, err := EvidenceHook(store, scope, "")(ctx, tool, json.RawMessage(args))
	if err != nil || calls != 1 || !strings.Contains(string(first.(json.RawMessage)), payload) {
		t.Fatalf("first read: calls=%d err=%v", calls, err)
	}
	var ref, gaps, binding, anchor, cutoff string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT payload_json,gaps_json FROM agent_tool_evidence`).Scan(&ref, &gaps); err != nil || !strings.HasPrefix(ref, storage.BlobPrefix) || gaps != `["missing-volume"]` {
		t.Fatalf("payload not offloaded or gaps lost: ref prefix %q gaps=%q err=%v", ref[:min(len(ref), 12)], gaps, err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT evidence_scope_key,evidence_anchor_at,evidence_cutoff_at FROM job_run WHERE id=1`).Scan(&binding, &anchor, &cutoff); err != nil || binding != scope.ScopeKey || anchor != evidenceTime(scope.AnchorAt) || cutoff != evidenceTime(scope.CutoffAt) {
		t.Fatalf("binding=%q/%q/%q err=%v", binding, anchor, cutoff, err)
	}
	exec(`UPDATE job_run SET evidence_replay_only=1, attempt_count=2 WHERE id=1`)
	scope.Attempt = 2
	payload = "must never fetch"
	replayed, err := EvidenceHook(store, scope, "")(ctx, tool, json.RawMessage(` { "a":"test-private-argument", "z":[1,2] } `))
	if err != nil || calls != 1 || string(first.(json.RawMessage)) != string(replayed.(json.RawMessage)) {
		t.Fatalf("replay must return committed bytes without handler: calls=%d err=%v", calls, err)
	}
	var status, meta, digest string
	var session int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT session_id,args,result_sha256,status FROM agent_tool_audit ORDER BY id DESC LIMIT 1`).Scan(&session, &meta, &digest, &status); err != nil || session != 17 || status != "replayed" || digest != evidenceDigest(first.(json.RawMessage)) || strings.Contains(meta, "test-private-argument") {
		t.Fatalf("audit session=%d meta=%s digest=%s status=%s err=%v", session, meta, digest, status, err)
	}
	for _, tc := range []struct {
		name, want string
		change     func(*EvidenceScope, *RegisteredTool, *string)
	}{
		{"request", "EVIDENCE_NOT_FOUND", func(_ *EvidenceScope, _ *RegisteredTool, a *string) { *a = `{"z":[2,1],"a":"test-private-argument"}` }},
		{"branch", "EVIDENCE_NOT_FOUND", func(s *EvidenceScope, _ *RegisteredTool, _ *string) { s.BranchID = "other" }},
		{"tool", "EVIDENCE_NOT_FOUND", func(_ *EvidenceScope, t *RegisteredTool, _ *string) { t.Spec.Name = "other" }},
		{"tool version", "EVIDENCE_NOT_FOUND", func(_ *EvidenceScope, t *RegisteredTool, _ *string) { t.Version = "other" }},
		{"algorithm version", "EVIDENCE_NOT_FOUND", func(s *EvidenceScope, _ *RegisteredTool, _ *string) { s.AlgoVersion = "other" }},
		{"run", "EVIDENCE_NOT_FOUND", func(s *EvidenceScope, _ *RegisteredTool, _ *string) {
			s.RunID, s.SessionID, s.Attempt, s.ReplayOnly = 2, 18, 1, true
		}},
		{"scope", "CROSS_SECTION_MISMATCH", func(s *EvidenceScope, _ *RegisteredTool, _ *string) { s.ScopeKey = "other" }},
		{"cutoff", "CROSS_SECTION_MISMATCH", func(s *EvidenceScope, _ *RegisteredTool, _ *string) { s.CutoffAt = s.CutoffAt.Add(time.Hour) }},
		{"stale", "STALE_ATTEMPT", func(s *EvidenceScope, _ *RegisteredTool, _ *string) { s.Attempt = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rt, a := scope, tool, args
			tc.change(&s, &rt, &a)
			out, err := EvidenceHook(store, s, "")(ctx, rt, json.RawMessage(a))
			if out != nil || !errors.Is(err, evidenceError(tc.want)) || calls != 1 {
				t.Fatalf("wanted %s and zero new handler calls; out=%v err=%v calls=%d", tc.want, out, err, calls)
			}
		})
	}
	// A broken stored blob cannot turn a storage error into a live fetch.
	exec(`UPDATE job_run SET evidence_replay_only=0 WHERE id=1`)
	exec(`UPDATE agent_tool_evidence SET payload_json=?`, storage.BlobPrefix+strings.Repeat("0", 64))
	if out, err := EvidenceHook(store, scope, "")(ctx, tool, json.RawMessage(args)); out != nil || !errors.Is(err, evidenceError("EVIDENCE_READ_FAILED")) || calls != 1 {
		t.Fatalf("corrupt replay returned %v %v, calls=%d", out, err, calls)
	}
}

func TestReplayProjectsOnlyBoundFrozenInput(t *testing.T) {
	store, scope, exec := newEvidenceTestStore(t)
	exec(`UPDATE job_run SET evidence_replay_only=1 WHERE id=1`)
	calls := 0
	tool := RegisteredTool{Spec: ToolSpec{Name: "members"}, Version: "v1", FrozenProjection: true, Handler: func(context.Context, json.RawMessage) (any, error) {
		calls++
		return EvidenceResult{AsOf: scope.AnchorAt, AvailableAt: scope.CutoffAt, DataKind: "quote", Source: "frozen", DataVersion: "v1", Payload: []int{1}}, nil
	}}
	read := EvidenceHook(store, scope, "")
	args := json.RawMessage(`{"page":2}`)
	if _, err := read(context.Background(), tool, args); !errors.Is(err, evidenceError("EVIDENCE_NOT_FOUND")) || calls != 0 {
		t.Fatalf("unbound projection: calls=%d err=%v", calls, err)
	}
	exec(`UPDATE job_run SET evidence_scope_key=?, evidence_anchor_at=?, evidence_cutoff_at=? WHERE id=1`, scope.ScopeKey, evidenceTime(scope.AnchorAt), evidenceTime(scope.CutoffAt))
	for range 2 {
		if _, err := read(context.Background(), tool, args); err != nil || calls != 1 {
			t.Fatalf("frozen projection: calls=%d err=%v", calls, err)
		}
	}
}

func TestEvidenceRejectsUnboundFactsAndRollsBackOnAuditFailure(t *testing.T) {
	store, scope, exec := newEvidenceTestStore(t)
	ctx := context.Background()
	tool := RegisteredTool{Spec: ToolSpec{Name: "market"}, Version: "v1"}
	invoke := EvidenceHook(store, scope, "submit")
	valid := EvidenceResult{Payload: map[string]int{"fact": 1}, AsOf: scope.AnchorAt, AvailableAt: scope.CutoffAt, DataKind: "quote", Source: "fixture", DataVersion: "load-1"}
	late, mismatched := valid, valid
	late.AvailableAt = scope.CutoffAt.Add(time.Nanosecond)
	mismatched.AsOf = scope.AnchorAt.Add(-time.Nanosecond)
	for _, tc := range []struct {
		result any
		err    error
		want   evidenceError
	}{
		{late, nil, "CROSS_SECTION_LATE"},
		{mismatched, nil, "CROSS_SECTION_MISMATCH"},
		{valid.Payload, nil, "EVIDENCE_PROVENANCE_REQUIRED"},
		{nil, errors.New("private driver failure"), "TOOL_READ_FAILED"},
		{nil, NoQualifiedData, "NO_QUALIFIED_DATA"},
		{nil, OutsideScope, "OUT_OF_SCOPE"},
		{nil, context.DeadlineExceeded, "TOOL_TIMEOUT"},
	} {
		tool.Handler = func(context.Context, json.RawMessage) (any, error) { return tc.result, tc.err }
		if out, err := invoke(ctx, tool, json.RawMessage(`{}`)); out != nil || !errors.Is(err, tc.want) {
			t.Fatalf("rejected read returned %v %v, wanted %s", out, err, tc.want)
		}
	}
	exec(`CREATE TRIGGER deny_test_audit BEFORE INSERT ON agent_tool_audit BEGIN SELECT RAISE(ABORT,'private audit failure'); END`)
	tool.Handler = func(context.Context, json.RawMessage) (any, error) { return valid, nil }
	if out, err := invoke(ctx, tool, json.RawMessage(`{}`)); out != nil || !errors.Is(err, evidenceError("TOOL_AUDIT_FAILED")) {
		t.Fatalf("audit failure returned %v %v", out, err)
	}
	var evidenceCount, boundCount int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM agent_tool_evidence), (SELECT count(evidence_scope_key) FROM job_run)`).Scan(&evidenceCount, &boundCount); err != nil || evidenceCount != 0 || boundCount != 0 {
		t.Fatalf("failed calls persisted: evidence=%d bound=%d err=%v", evidenceCount, boundCount, err)
	}
	exec(`DROP TRIGGER deny_test_audit`)
	tool.Handler = func(context.Context, json.RawMessage) (any, error) {
		exec(`UPDATE job_run SET evidence_replay_only=1 WHERE id=1`)
		return valid, nil
	}
	if out, err := invoke(ctx, tool, json.RawMessage(`{}`)); out != nil || !errors.Is(err, evidenceError("EVIDENCE_NOT_FOUND")) {
		t.Fatalf("replay-only changed during fetch: out=%v err=%v", out, err)
	}
	tool.Spec.Name = "submit"
	tool.Handler = func(context.Context, json.RawMessage) (any, error) { return valid.Payload, nil }
	if _, err := invoke(ctx, tool, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("explicit submission is not a live evidence read: %v", err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM agent_tool_evidence`).Scan(&evidenceCount); err != nil || evidenceCount != 0 {
		t.Fatalf("submission became evidence: count=%d err=%v", evidenceCount, err)
	}

	// ToolKindAction bypasses EvidenceResult provenance check, still audits, and surfaces actionable errors.
	actionTool := RegisteredTool{
		Spec:    ToolSpec{Name: "propose_experience_create"},
		Version: "v1",
		Kind:    ToolKindAction,
		Handler: func(context.Context, json.RawMessage) (any, error) { return map[string]any{"proposal_id": 42}, nil },
	}
	if out, err := invoke(ctx, actionTool, json.RawMessage(`{}`)); err != nil || out == nil {
		t.Fatalf("ToolKindAction should succeed with plain JSON payload: out=%v err=%v", out, err)
	}
	actionTool.Handler = func(context.Context, json.RawMessage) (any, error) { return nil, errors.New("duplicate proposal") }
	if _, err := invoke(ctx, actionTool, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "TOOL_ACTION_FAILED") || !strings.Contains(err.Error(), "duplicate proposal") {
		t.Fatalf("ToolKindAction error should preserve reason, got: %v", err)
	}
	env := classifyToolError("propose_experience_create", evidenceError("EVIDENCE_PROVENANCE_REQUIRED"))
	if env.Retryable || env.Code != "EVIDENCE_PROVENANCE_REQUIRED" || env.Hint == "" {
		t.Fatalf("unexpected non-retryable envelope: %+v", env)
	}
	envRetry := classifyToolError("propose_experience_create", errors.New("TOOL_ACTION_FAILED: duplicate"))
	if !envRetry.Retryable || envRetry.Code != "TOOL_ACTION_FAILED" {
		t.Fatalf("unexpected retryable envelope: %+v", envRetry)
	}
}
