package research

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"time"
)

// Only a bounded numeric reminder for the original role. No model-authored
// instructions, private content or production probability changes.
type LessonHint struct {
	LessonID        string  `json:"lesson_id"`
	Revision        int     `json:"revision"`
	Field           string  `json:"field"`
	Min             float64 `json:"min"`
	Max             float64 `json:"max"`
	Delta           float64 `json:"delta_pp"`
	Independent     int     `json:"independent"`
	Counterexamples int     `json:"counterexamples"`
	Lower95         float64 `json:"lower_95"`
}

func lessonHint(t Trial, c MarketClaim, cutoff time.Time) *LessonHint {
	if t.Scope != trialScope(c) || t.Method != conditionalMethod || t.Rule == nil || t.Origin <= 0 || len(t.History) == 0 || t.Plan.End.After(c.CutoffAt) || c.FinishedAt.After(cutoff) || !t.Plan.Start.AddDate(0, 0, 35).Equal(t.Plan.HoldoutStart) || !t.Plan.Start.AddDate(0, 0, 70).Equal(t.Plan.End) || t.Plan.RiskTolerance != 0 {
		return nil
	}
	head, v := t.History[0], t.Validation
	if head.ChangedAt.Before(t.Plan.End) || head.ChangedAt.After(c.CutoffAt) || v.State != "validated" || v.Independent < 20 || v.Pending != 0 || v.Lower95 == nil || *v.Lower95 <= 0 || !reflect.DeepEqual(v, head.Validation) {
		return nil
	}
	if _, ok := t.Rule.apply(c); !ok {
		return nil
	}
	return &LessonHint{LessonID: t.Plan.LessonID, Revision: head.Revision, Field: t.Rule.Field, Min: *t.Rule.Min, Max: *t.Rule.Max, Delta: *t.Rule.Delta, Independent: v.Independent, Counterexamples: v.Counterexamples, Lower95: *v.Lower95}
}
func recallHint(ctx context.Context, db *sql.DB, sh *Shadow, anchor MarketClaim) (*LessonHint, error) {
	if !sh.AllowHints || sh.Scope.Grant != MarketGrant || sh.Origin != nil || sh.Reassessment != nil || sh.ModelID != anchor.ModelID || sh.AgentVersion != anchor.AgentVersionID || anchor.Kind != "postclose" || os.Getenv("HISTOCK_DISABLE_OBSERVE") == "1" || os.Getenv("HISTOCK_DISABLE_LESSON_HINTS") == "1" {
		return nil, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ready bool
	if err := tx.QueryRowContext(ctx, `SELECT requested=done AND issue IS NULL AND checked_at IS NOT NULL FROM research_watermark WHERE singleton=1`).Scan(&ready); err != nil || !ready {
		return nil, err
	}
	trials, err := TrialsInSnapshot(ctx, tx, sh.Scope.At)
	if err != nil {
		return nil, err
	}
	for _, t := range trials {
		h := lessonHint(t, anchor, sh.Scope.At)
		if h == nil {
			continue
		}
		// Even a correction that leaves the aggregate unchanged may not be
		// smuggled into an earlier decision. Check all current paired revisions.
		rows, err := tx.QueryContext(ctx, `SELECT o.observed_at FROM research_pair p JOIN research_outcome o ON o.claim_id=p.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=p.claim_id) WHERE p.lesson_id=?`, h.LessonID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var stamp string
			if err := rows.Scan(&stamp); err != nil {
				return nil, err
			}
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || at.After(t.History[0].ChangedAt) {
				return nil, nil
			}
			count++
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if count != h.Independent {
			return nil, nil
		}
		return h, nil
	}
	return nil, nil
}
