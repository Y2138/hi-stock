package llm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// EvidenceScope is supplied by the run owner, never by model arguments.
type EvidenceScope struct {
	RunID, SessionID                int64
	BranchID, ScopeKey, AlgoVersion string
	Attempt                         int
	AnchorAt, CutoffAt              time.Time
	ReplayOnly                      bool
}

// EvidenceResult carries source provenance for a scoped, read-only tool.
// Without an evidence hook the tool marshals only its payload, as before.
type EvidenceResult struct {
	Payload                       any
	AsOf, AvailableAt             time.Time
	DataKind, Source, DataVersion string
	Gaps                          []string
}

func (r EvidenceResult) MarshalJSON() ([]byte, error) { return json.Marshal(r.Payload) }

// EvidenceHook plugs into LoopOptions.Invoke. submissionTool is an explicit
// server-side exception for a submission handler, not a source of facts.
func EvidenceHook(store *storage.Store, scope EvidenceScope, submissionTool string) func(context.Context, RegisteredTool, json.RawMessage) (any, error) {
	if scope.AlgoVersion == "" {
		scope.AlgoVersion = "v1"
	}
	return func(ctx context.Context, tool RegisteredTool, args json.RawMessage) (any, error) {
		if store == nil || store.OLTP == nil || store.OLTP.Writer == nil || scope.RunID <= 0 || scope.Attempt <= 0 || scope.BranchID == "" || scope.ScopeKey == "" || scope.AnchorAt.IsZero() || scope.CutoffAt.IsZero() || tool.Spec.Name == "" || tool.Version == "" || tool.Handler == nil {
			return nil, evidenceError("EVIDENCE_SCOPE_INVALID")
		}
		request, err := evidenceRequest(args)
		if err != nil {
			return nil, err
		}
		hash := evidenceDigest(request)
		key := []any{scope.RunID, scope.BranchID, tool.Spec.Name, tool.Version, scope.AlgoVersion, hash, scope.ScopeKey}
		submit := tool.Spec.Name == submissionTool || tool.Kind == ToolKindSubmit
		action := !submit && tool.Kind == ToolKindAction
		bypassEvidence := submit || action
		var result json.RawMessage
		var outcome evidenceError
		var sessionID int64
		record := func(tx *sql.Tx, fresh *EvidenceResult) error {
			run, err := scope.readRun(ctx, tx)
			if err != nil {
				return err
			}
			sessionID = run.sessionID
			if bypassEvidence {
				if fresh != nil {
					return writeEvidenceAudit(ctx, tx, scope, sessionID, tool, hash, "ok", result)
				}
				return nil
			}
			result, err = readEvidencePayload(ctx, tx, store.Blobs, scope, run.bound, key)
			if err == nil {
				return writeEvidenceAudit(ctx, tx, scope, sessionID, tool, hash, "replayed", result)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// An unseen page of an already bound input is not a new acquisition.
			// Keep normal provenance, time checks and audit on its first projection.
			if (scope.ReplayOnly || run.replayOnly) && !(run.bound && tool.FrozenProjection) {
				return evidenceError("EVIDENCE_NOT_FOUND")
			}
			if fresh == nil {
				return nil
			}
			if err := insertEvidence(ctx, tx, store.Blobs, scope, run.bound, key, request, *fresh); err != nil {
				return err
			}
			result, err = readEvidencePayload(ctx, tx, store.Blobs, scope, true, key)
			if err != nil {
				return evidenceError("EVIDENCE_PERSIST_FAILED")
			}
			return writeEvidenceAudit(ctx, tx, scope, sessionID, tool, hash, "ok", result)
		}
		var rejectReason string
		if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return record(tx, nil) }); err != nil {
			outcome = safeEvidenceError(err, "EVIDENCE_READ_FAILED")
		} else if result == nil {
			out, err := tool.Handler(ctx, request)
			if err != nil {
				outcome = safeEvidenceError(err, "TOOL_READ_FAILED")
				if errors.Is(err, context.DeadlineExceeded) {
					outcome = "TOOL_TIMEOUT"
				}
				if submit {
					outcome = "SUBMISSION_REJECTED"
					rejectReason = err.Error()
				} else if action {
					outcome = "TOOL_ACTION_FAILED"
					rejectReason = err.Error()
				}
			} else {
				fresh, ok := out.(EvidenceResult)
				if ptr, isPtr := out.(*EvidenceResult); isPtr && ptr != nil {
					fresh, ok = *ptr, true
				}
				if bypassEvidence {
					result, err = evidenceJSON(out)
					ok = err == nil
				}
				if !ok {
					outcome = "EVIDENCE_PROVENANCE_REQUIRED"
					if submit {
						outcome = "SUBMISSION_REJECTED"
					} else if action {
						outcome = "TOOL_ACTION_FAILED"
					}
				} else if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return record(tx, &fresh) }); err != nil {
					outcome = safeEvidenceError(err, "EVIDENCE_PERSIST_FAILED")
				}
			}
		}
		if outcome != "" {
			// Record the stable failure code, never the raw arguments, error, or result.
			_ = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
				return writeEvidenceAudit(ctx, tx, scope, sessionID, tool, hash, string(outcome), nil)
			})
			if rejectReason != "" {
				return nil, evidenceError(string(outcome) + ": " + rejectReason)
			}
			return nil, outcome
		}
		return result, nil
	}
}

type evidenceError string

const (
	NoQualifiedData  evidenceError = "NO_QUALIFIED_DATA"
	NoTextMatch      evidenceError = "NO_TEXT_MATCH"
	UnverifiedReport evidenceError = "UNVERIFIED_REPORT_DATE"
	OutsideScope     evidenceError = "OUT_OF_SCOPE"
	InvalidQuery     evidenceError = "INVALID_QUERY"
)

func (e evidenceError) Error() string { return string(e) }

func safeEvidenceError(err error, fallback evidenceError) evidenceError {
	var stable evidenceError
	if errors.As(err, &stable) {
		return stable
	}
	return fallback
}

func evidenceRequest(args json.RawMessage) (json.RawMessage, error) {
	var request map[string]any
	d := json.NewDecoder(strings.NewReader(string(args)))
	d.UseNumber() // Never round large identifiers as float64.
	if len(args) > 64<<10 || d.Decode(&request) != nil || request == nil || d.Decode(new(any)) != io.EOF {
		return nil, evidenceError("EVIDENCE_REQUEST_INVALID")
	}
	canonical, err := json.Marshal(request) // Keys are sorted, arrays preserve input order.
	if err != nil {
		return nil, evidenceError("EVIDENCE_REQUEST_INVALID")
	}
	return canonical, nil
}

func evidenceDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func evidenceTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func evidenceJSON(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) > 256<<10 || string(raw) == "null" {
		return nil, evidenceError("EVIDENCE_PAYLOAD_INVALID")
	}
	return raw, nil
}

type evidenceRun struct {
	bound, replayOnly bool
	sessionID         int64
}

func (scope EvidenceScope) readRun(ctx context.Context, tx *sql.Tx) (evidenceRun, error) {
	var run evidenceRun
	var status, anchor, cutoff, scopeKey string
	var attempt int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(status,''), COALESCE(attempt_count,0), COALESCE(evidence_replay_only,0)<>0,
		COALESCE(session_id,0), COALESCE(evidence_scope_key,''), COALESCE(evidence_anchor_at,''), COALESCE(evidence_cutoff_at,'')
		FROM job_run WHERE id=?`, scope.RunID).Scan(&status, &attempt, &run.replayOnly, &run.sessionID, &scopeKey, &anchor, &cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return run, evidenceError("RUN_NOT_FOUND")
	}
	if err != nil {
		return run, err
	}
	if attempt != scope.Attempt {
		return run, evidenceError("STALE_ATTEMPT")
	}
	if status != "acquiring" && status != "running" {
		return run, evidenceError("RUN_NOT_ACTIVE")
	}
	if run.sessionID != 0 && scope.SessionID != 0 && run.sessionID != scope.SessionID {
		return run, evidenceError("EVIDENCE_SCOPE_INVALID")
	}
	if run.sessionID == 0 {
		run.sessionID = scope.SessionID
	}
	run.bound = scopeKey != ""
	if run.bound {
		a, ae := time.Parse(time.RFC3339Nano, anchor)
		c, ce := time.Parse(time.RFC3339Nano, cutoff)
		if ae != nil || ce != nil || scopeKey != scope.ScopeKey || !a.Equal(scope.AnchorAt) || !c.Equal(scope.CutoffAt) {
			return run, evidenceError("CROSS_SECTION_MISMATCH")
		}
	}
	return run, nil
}

func (scope EvidenceScope) checkTimes(r EvidenceResult) error {
	if r.AsOf.IsZero() || r.AvailableAt.IsZero() || strings.TrimSpace(r.Source) == "" || strings.TrimSpace(r.DataVersion) == "" {
		return evidenceError("EVIDENCE_PROVENANCE_REQUIRED")
	}
	if r.AvailableAt.After(scope.CutoffAt) {
		return evidenceError("CROSS_SECTION_LATE")
	}
	switch r.DataKind {
	case "quote":
		if r.AsOf.Equal(scope.AnchorAt) {
			return nil
		}
	case "financial_snapshot", "valuation_snapshot", "company_disclosure", "research_news":
		if !r.AsOf.After(scope.AnchorAt) && !r.AvailableAt.Before(r.AsOf) {
			return nil
		}
	case "historical_bar":
		if !r.AsOf.After(scope.AnchorAt) {
			return nil
		}
	default:
		return evidenceError("EVIDENCE_PROVENANCE_REQUIRED")
	}
	return evidenceError("CROSS_SECTION_MISMATCH")
}

func insertEvidence(ctx context.Context, tx *sql.Tx, blobs *storage.BlobStore, scope EvidenceScope, bound bool, key []any, request json.RawMessage, result EvidenceResult) error {
	if err := scope.checkTimes(result); err != nil {
		return err
	}
	payload, err := evidenceJSON(result.Payload)
	if err != nil {
		return err
	}
	stored := string(payload)
	if blobs != nil {
		stored, _, err = blobs.MaybeOffload(stored, storage.DefaultOffloadThreshold)
		if err != nil {
			return err
		}
	}
	if result.Gaps == nil {
		result.Gaps = []string{}
	}
	gaps, err := evidenceJSON(result.Gaps)
	if err != nil {
		return err
	}
	if !bound {
		if _, err := tx.ExecContext(ctx, `UPDATE job_run SET evidence_scope_key=?, evidence_anchor_at=?, evidence_cutoff_at=?,
			evidence_source=?, evidence_data_version=?, evidence_attempt=? WHERE id=?`, scope.ScopeKey, evidenceTime(scope.AnchorAt),
			evidenceTime(scope.CutoffAt), result.Source, result.DataVersion, scope.Attempt, scope.RunID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_tool_evidence (run_id,branch_id,tool_name,tool_version,algo_version,request_hash,scope_key,
		request_json,as_of,available_at,data_kind,source,data_version,payload_json,gaps_json,attempt,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, append(key, string(request), evidenceTime(result.AsOf), evidenceTime(result.AvailableAt),
		result.DataKind, result.Source, result.DataVersion, stored, string(gaps), scope.Attempt, evidenceTime(time.Now()))...)
	return err
}

func readEvidencePayload(ctx context.Context, tx *sql.Tx, blobs *storage.BlobStore, scope EvidenceScope, bound bool, key []any) (json.RawMessage, error) {
	var row EvidenceResult
	var stored, asOf, availableAt string
	err := tx.QueryRowContext(ctx, `SELECT payload_json,as_of,available_at,data_kind,source,data_version FROM agent_tool_evidence
		WHERE run_id=? AND branch_id=? AND tool_name=? AND tool_version=? AND algo_version=? AND request_hash=? AND scope_key=?`, key...).
		Scan(&stored, &asOf, &availableAt, &row.DataKind, &row.Source, &row.DataVersion)
	if err != nil {
		return nil, err
	}
	row.AsOf, _ = time.Parse(time.RFC3339Nano, asOf)
	row.AvailableAt, _ = time.Parse(time.RFC3339Nano, availableAt)
	if !bound || scope.checkTimes(row) != nil {
		return nil, evidenceError("EVIDENCE_READ_FAILED")
	}
	if hash, offloaded := strings.CutPrefix(stored, storage.BlobPrefix); offloaded {
		stored, err = blobs.Resolve(stored)
		if err != nil || evidenceDigest([]byte(stored)) != hash {
			return nil, evidenceError("EVIDENCE_READ_FAILED")
		}
	}
	if !json.Valid([]byte(stored)) || len(stored) > 256<<10 || strings.TrimSpace(stored) == "null" {
		return nil, evidenceError("EVIDENCE_READ_FAILED")
	}
	return json.RawMessage(stored), nil
}

func writeEvidenceAudit(ctx context.Context, tx *sql.Tx, scope EvidenceScope, sessionID int64, tool RegisteredTool, hash, status string, payload json.RawMessage) error {
	meta, err := json.Marshal(map[string]any{"run_id": scope.RunID, "branch_id": scope.BranchID, "attempt": scope.Attempt, "scope_key": scope.ScopeKey,
		"tool_version": tool.Version, "algo_version": scope.AlgoVersion, "request_hash": hash})
	if err != nil {
		return evidenceError("TOOL_AUDIT_FAILED")
	}
	var resultHash any
	if payload != nil {
		resultHash = evidenceDigest(payload)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_tool_audit (session_id,tool_name,args,result_sha256,status,created_at)
		VALUES (NULLIF(?,0),?,?,?,?,?)`, sessionID, tool.Spec.Name, string(meta), resultHash, status, evidenceTime(time.Now())); err != nil {
		return evidenceError("TOOL_AUDIT_FAILED")
	}
	return nil
}
