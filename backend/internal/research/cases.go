package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
)

// Only public market claims from the same decision phase are comparable.
// No free-text material, scope ids, or outcome labels enter the ranking.
type Neighbor struct {
	ID          string         `json:"claim_id"`
	Day         string         `json:"for_date"`
	Point       float64        `json:"point_pct"`
	Probability float64        `json:"probability_pct"`
	Distance    float64        `json:"distance"`
	SameVersion bool           `json:"same_version"`
	Status      string         `json:"status"`
	Revision    int            `json:"revision,omitempty"`
	Result      *MarketOutcome `json:"outcome,omitempty"`
}
type CaseSet struct {
	Lesson            *LessonHint `json:"validated_reference,omitempty"`
	Anchor            string      `json:"anchor"`
	AnchorPoint       float64     `json:"anchor_point_pct"`
	AnchorProbability float64     `json:"anchor_probability_pct"`
	Cutoff            time.Time   `json:"cutoff"`
	Selection         string      `json:"selection_digest"`
	Cases             []Neighbor  `json:"cases"`
}

// FindCases is a replay of what was *recorded* by cutoff. A recovered old
// claim can be a candidate but cannot acquire a retroactive outcome timestamp.
func FindCases(ctx context.Context, db *sql.DB, anchor string, cutoff time.Time) (CaseSet, error) {
	return findCases(ctx, db, anchor, cutoff, false)
}

// The selected forecast is known now, but the outcomes shown alongside it
// must have been recorded before its evidence cutoff, not when it finished.
func OriginalCases(ctx context.Context, db *sql.DB, anchor string) (CaseSet, error) {
	return findCases(ctx, db, anchor, time.Now().UTC(), true)
}

func findCases(ctx context.Context, db *sql.DB, anchor string, cutoff time.Time, original bool) (CaseSet, error) {
	var set CaseSet
	if cutoff.IsZero() || cutoff.After(time.Now()) {
		return set, errors.New("INVALID_CUTOFF")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return set, err
	}
	defer tx.Rollback()
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT c.body FROM research_claim c JOIN job_run r ON r.id=c.run_id WHERE c.claim_id=? AND c.domain='market' AND r.formal=1 AND r.status IN ('success','partial')`, anchor).Scan(&raw); err != nil {
		return set, err
	}
	var a MarketClaim
	if json.Unmarshal([]byte(raw), &a) != nil || a.ID != anchor || a.FinishedAt.After(cutoff) {
		return set, errors.New("ANCHOR_NOT_VISIBLE")
	}
	if original {
		if a.CutoffAt.IsZero() || a.CutoffAt.After(a.FinishedAt) {
			return set, errors.New("INVALID_CUTOFF")
		}
		cutoff = a.CutoffAt
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.body FROM research_claim c JOIN job_run r ON r.id=c.run_id WHERE c.domain='market' AND c.for_date<? AND r.formal=1 AND r.status IN ('success','partial') AND json_extract(c.body,'$.code')=? AND json_extract(c.body,'$.kind')=? ORDER BY c.for_date DESC,c.published_at,c.claim_id`, a.ForDate, a.Code, a.Kind)
	if err != nil {
		return set, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	set = CaseSet{Anchor: anchor, AnchorPoint: a.PointPct, AnchorProbability: a.UpProbabilityPct, Cutoff: cutoff, Cases: []Neighbor{}}
	for rows.Next() {
		var c MarketClaim
		if err := rows.Scan(&raw); err != nil {
			return set, err
		}
		if json.Unmarshal([]byte(raw), &c) != nil || c.FinishedAt.After(a.CutoffAt) || seen[c.ForDate] || c.Code != a.Code || c.Kind != a.Kind {
			continue
		}
		seen[c.ForDate] = true
		distance := math.Abs(c.PointPct-a.PointPct) + math.Abs(c.UpProbabilityPct-a.UpProbabilityPct)/100 + math.Abs((c.HighPct-c.LowPct)-(a.HighPct-a.LowPct))/2
		set.Cases = append(set.Cases, Neighbor{ID: c.ID, Day: c.ForDate, Point: c.PointPct, Probability: c.UpProbabilityPct, Distance: distance, SameVersion: c.ModelID == a.ModelID && c.AgentVersionID == a.AgentVersionID, Status: "not_visible"})
	}
	if err := rows.Err(); err != nil {
		return set, err
	}
	slices.SortStableFunc(set.Cases, func(i, j Neighbor) int {
		if i.Distance < j.Distance {
			return -1
		}
		if i.Distance > j.Distance {
			return 1
		}
		return 0
	})
	set.Cases = set.Cases[:min(5, len(set.Cases))]
	locked, _ := json.Marshal([]any{"forecast-distance.v1", anchor, set.Cases})
	set.Selection = digest(locked)
	for i := range set.Cases {
		n := &set.Cases[i]
		var status, stamp string
		var revision int
		// SQLite datetime arithmetic loses microseconds; compare full RFC3339 in Go.
		history, err := tx.QueryContext(ctx, `SELECT revision,status,observed_at,body FROM research_outcome WHERE claim_id=? ORDER BY revision DESC`, n.ID)
		if err != nil {
			return set, err
		}
		for history.Next() {
			if err := history.Scan(&revision, &status, &stamp, &raw); err != nil {
				history.Close()
				return set, err
			}
			t, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || t.After(cutoff) {
				continue
			}
			var o MarketOutcome
			if json.Unmarshal([]byte(raw), &o) == nil && o.Status == status && !o.AvailableAt.After(cutoff) {
				n.Status = status
				n.Revision = revision
				n.Result = &o
			}
			break
		}
		history.Close()
		if err := history.Err(); err != nil {
			return set, err
		}
	}
	return set, nil
}
