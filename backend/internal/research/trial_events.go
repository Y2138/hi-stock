package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"hi-stock/backend/internal/storage"
)

// A suspended or withdrawn plan is immutable. A later price restoration is
// not a new, independently registered trial and cannot revive this version.
type TrialEvent struct {
	Revision   int              `json:"revision"`
	ChangedAt  time.Time        `json:"changed_at"`
	Validation LessonValidation `json:"validation"`
}

var errTrialHistory = errors.New("TRIAL_HISTORY_INVALID")

func (e TrialEvent) terminal() bool {
	switch e.Validation.State {
	case "suspended", "withdrawn", "downgraded":
		return true
	}
	return false
}
func trialHistory(ctx context.Context, tx *sql.Tx, id string) ([]TrialEvent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT revision,changed_at,validation_json,state,reason FROM research_trial_event WHERE lesson_id=? ORDER BY revision DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []TrialEvent{}
	for rows.Next() {
		var e TrialEvent
		var stamp, raw, state, reason string
		if err := rows.Scan(&e.Revision, &stamp, &raw, &state, &reason); err != nil {
			return nil, err
		}
		e.ChangedAt, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil || e.ChangedAt.IsZero() || e.Revision < 1 || json.Unmarshal([]byte(raw), &e.Validation) != nil || state != e.Validation.State || reason != e.Validation.Reason || !e.terminal() && state != "shadow" && state != "validated" {
			return nil, errTrialHistory
		}
		if n := len(events); n > 0 && (events[n-1].Revision != e.Revision+1 || !events[n-1].ChangedAt.After(e.ChangedAt) || e.terminal()) {
			return nil, errTrialHistory
		}
		events = append(events, e)
	}
	if len(events) > 0 && events[0].Revision != len(events) {
		return nil, errTrialHistory
	}
	return events, rows.Err()
}
func appendTrialEvent(ctx context.Context, tx *sql.Tx, id string, revision int, at time.Time, v LessonValidation) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO research_trial_event(lesson_id,revision,changed_at,state,reason,validation_json) VALUES(?,?,?,?,?,?)`, id, revision, at.UTC().Format(time.RFC3339Nano), v.State, v.Reason, string(raw))
	return err
}
func auditTrials(ctx context.Context, tx *sql.Tx, now time.Time) error {
	trials, err := TrialsInSnapshot(ctx, tx, now)
	if err != nil {
		return err
	}
	for _, t := range trials {
		if t.Plan.LockedAt.After(now) || t.Validation.Reason == "invalid_history" || t.Validation.Reason == "invalid_registration" {
			continue
		}
		if t.Origin > 0 {
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run WHERE id=? AND status IN ('queued','running','acquiring','committing','prechecking'))`, t.Origin).Scan(&active); err != nil {
				return err
			}
			if active {
				continue
			}
		}
		rev := 1
		if len(t.History) > 0 {
			e := t.History[0]
			if e.terminal() || !now.After(e.ChangedAt) || e.Validation.State == t.Validation.State && e.Validation.Reason == t.Validation.Reason {
				continue
			}
			rev = e.Revision + 1
		}
		if err := appendTrialEvent(ctx, tx, t.Plan.LessonID, rev, now, t.Validation); err != nil {
			return err
		}
	}
	return nil
}

var ErrTrialConflict = errors.New("试验状态已变化，请刷新后核对")

func WithdrawTrial(ctx context.Context, store *storage.Store, id string, expected int) error {
	if expected < 1 {
		return ErrTrialConflict
	}
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		events, err := trialHistory(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return sql.ErrNoRows
		}
		last := events[0]
		if last.Validation.State == "withdrawn" && last.Revision == expected+1 {
			return nil
		}
		if last.terminal() || last.Revision != expected {
			return ErrTrialConflict
		}
		now := time.Now().UTC()
		if !now.After(last.ChangedAt) {
			return ErrTrialConflict
		}
		trials, err := TrialsInSnapshot(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, t := range trials {
			if t.Plan.LessonID == id {
				v := t.Validation
				if v.State != last.Validation.State || v.Reason != last.Validation.Reason {
					return ErrTrialConflict
				}
				v.State = "withdrawn"
				v.Reason = "user_withdrawn"
				return appendTrialEvent(ctx, tx, id, expected+1, now, v)
			}
		}
		return sql.ErrNoRows
	})
}
