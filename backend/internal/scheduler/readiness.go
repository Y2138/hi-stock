package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// PublishDataReadiness records or updates a data_readiness watermark row for (target_date, scope).
func PublishDataReadiness(
	ctx context.Context,
	store *storage.Store,
	targetDate, scope string,
	ready bool,
	readyCount int,
	missing []string,
	gaps []string,
	sourceRunID int64,
	publishedBy string,
) error {
	if store == nil || store.OLTP == nil || strings.TrimSpace(targetDate) == "" || strings.TrimSpace(scope) == "" {
		return nil
	}
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	if missing == nil {
		missing = []string{}
	}
	if gaps == nil {
		gaps = []string{}
	}
	missingJSON, _ := json.Marshal(missing)
	gapsJSON, _ := json.Marshal(gaps)
	readyInt := 0
	if ready {
		readyInt = 1
	}
	var runIDArg any
	if sourceRunID > 0 {
		runIDArg = sourceRunID
	}
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO data_readiness
			  (target_date, scope, ready, ready_count, missing, gaps, source_run_id, published_by, version, checked_at, published_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT(target_date, scope) DO UPDATE SET
			  ready = excluded.ready,
			  ready_count = excluded.ready_count,
			  missing = excluded.missing,
			  gaps = excluded.gaps,
			  source_run_id = COALESCE(excluded.source_run_id, data_readiness.source_run_id),
			  published_by = excluded.published_by,
			  version = COALESCE(data_readiness.version, 0) + 1,
			  checked_at = excluded.checked_at,
			  published_at = excluded.published_at
		`, targetDate, scope, readyInt, readyCount, string(missingJSON), string(gapsJSON), runIDArg, publishedBy, nowISO, nowISO)
		return err
	})
}

// EmitTimelineEvent appends an observable step to run_timeline_event.
func EmitTimelineEvent(
	ctx context.Context,
	store *storage.Store,
	runID int64,
	branchID, stage string,
	attempt, seq int,
	kind, name, status string,
	durationMs int64,
	payload any,
) {
	if store == nil || store.OLTP == nil || runID <= 0 {
		return
	}
	if attempt <= 0 {
		attempt = 1
	}
	var payloadText string
	if payload != nil {
		if raw, err := json.Marshal(payload); err == nil {
			payloadText = string(raw)
		}
	}
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = store.OLTP.Exec(ctx, `
		INSERT INTO run_timeline_event
		  (run_id, branch_id, stage, attempt, seq, kind, name, status, duration_ms, payload, occurred_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, runID, branchID, stage, attempt, seq, kind, name, status, durationMs, payloadText, nowISO)
}

// RecordHeartbeat upserts scheduler_heartbeat for a given scope ("scheduler", "notifications", etc.).
func RecordHeartbeat(ctx context.Context, store *storage.Store, scope, status, summary, errMsg string) {
	if store == nil || store.OLTP == nil || strings.TrimSpace(scope) == "" {
		return
	}
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = store.OLTP.Exec(ctx, `
		INSERT INTO scheduler_heartbeat (scope, status, last_tick_at, last_summary, error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope) DO UPDATE SET
		  status = excluded.status,
		  last_tick_at = excluded.last_tick_at,
		  last_summary = excluded.last_summary,
		  error = excluded.error,
		  updated_at = excluded.updated_at
	`, scope, status, nowISO, summary, errMsg, nowISO)
}
