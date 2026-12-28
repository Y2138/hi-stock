package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

// Trial calibration is never fed into the production forecast. A prediction
// on the wrong side of 50% suggests a test, not a new trading rule.
const shrinkMethod = "probability_halfway_to_neutral.v1"

type Trial struct {
	History    []TrialEvent     `json:"history"`
	Plan       LessonPlan       `json:"plan"`
	Scope      string           `json:"scope"`
	Method     string           `json:"method"`
	Source     string           `json:"source"`
	Version    string           `json:"source_version"`
	Validation LessonValidation `json:"validation"`
	Rule       *Hypothesis      `json:"rule,omitempty"`
	Origin     int64            `json:"origin_run,omitempty"`
}

func trialScope(c MarketClaim) string {
	return fmt.Sprintf("market:%s:%s:agent-%d:model-%d", c.Kind, c.Code, c.AgentVersionID, c.ModelID)
}

func validRegistration(plan LessonPlan, id, scope, method, locked string) bool {
	stamp, err := time.Parse(time.RFC3339Nano, locked)
	start := marketDay(plan.LockedAt.In(barZone).Format(time.DateOnly)).AddDate(0, 0, 1)
	return err == nil && !stamp.IsZero() && stamp.Equal(plan.LockedAt) && plan.LessonID == id && digest([]byte(scope+"|"+method)) == id && plan.RiskTolerance == 0 && plan.Start.Equal(start) && plan.HoldoutStart.Equal(start.AddDate(0, 0, 35)) && plan.End.Equal(start.AddDate(0, 0, 70))
}

func updateTrials(ctx context.Context, store *storage.Store, now time.Time) error {
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT c.body,o.status,o.body,o.fact_version FROM research_claim c JOIN research_outcome o ON o.claim_id=c.claim_id JOIN job_run r ON r.id=c.run_id WHERE c.domain='market' AND r.formal=1 AND r.status IN ('success','partial') AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=c.claim_id) ORDER BY c.for_date,c.run_id,c.claim_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		type input struct {
			claim   MarketClaim
			outcome MarketOutcome
			version string
		}
		var candidates, open []input
		for rows.Next() {
			var raw, status, body string
			var x input
			if err := rows.Scan(&raw, &status, &body, &x.version); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(raw), &x.claim); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(body), &x.outcome); err != nil {
				return err
			}
			if status == "pending" {
				open = append(open, x)
			} else if x.outcome.ActualPct != nil && (x.claim.UpProbabilityPct > 50) != (*x.outcome.ActualPct > 0) {
				candidates = append(candidates, x)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range candidates {
			scope := trialScope(x.claim)
			if err := createTrial(ctx, tx, scope, shrinkMethod, trialSource{ID: x.claim.ID, Version: x.version}, now); err != nil {
				return err
			}
		}
		for _, x := range open {
			c := x.claim
			var raw, method, src, id, locked string
			err := tx.QueryRowContext(ctx, `SELECT plan_json,method,source_json,lesson_id,locked_at FROM research_trial t WHERE scope=? AND method IN (?,?) AND NOT EXISTS(SELECT 1 FROM research_trial_event e WHERE e.lesson_id=t.lesson_id AND e.state IN ('withdrawn','suspended','downgraded'))`, trialScope(c), shrinkMethod, conditionalMethod).Scan(&raw, &method, &src, &id, &locked)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			var plan LessonPlan
			if json.Unmarshal([]byte(raw), &plan) != nil || !validRegistration(plan, id, trialScope(c), method, locked) {
				continue
			}
			if history, err := trialHistory(ctx, tx, id); errors.Is(err, errTrialHistory) || len(history) > 0 && history[len(history)-1].ChangedAt.Before(plan.LockedAt) {
				continue
			} else if err != nil {
				return err
			}
			boundary := plan.HoldoutStart
			if !now.Before(boundary) {
				boundary = plan.End
			}
			day := marketDay(c.ForDate)
			if c.FinishedAt.After(now) || c.FinishedAt.Before(c.CutoffAt) || c.CutoffAt.Before(plan.Start) || now.Before(plan.Start) || !now.Before(day.Add(9*time.Hour+30*time.Minute)) || !day.Before(boundary) || c.CutoffAt.Before(plan.HoldoutStart) && !now.Before(plan.HoldoutStart) {
				continue
			}
			var source trialSource
			if err := json.Unmarshal([]byte(src), &source); err != nil {
				continue
			}
			live, err := sourceCurrent(ctx, tx, source)
			if err != nil {
				return err
			}
			if !live {
				continue
			}
			shadow := 25 + c.UpProbabilityPct/2
			if method == conditionalMethod && source.Rule != nil {
				var matches bool
				shadow, matches = source.Rule.apply(c)
				if !matches {
					continue
				}
			} else if method != shrinkMethod {
				continue
			}
			// No pairing after the observation opens. One immutable slot per target
			// day; subsequent runs cannot replace the first arm after seeing results.
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO research_pair(lesson_id,cluster,claim_id,decided_at,baseline_pct,shadow_pct) VALUES(?,?,?,?,?,?)`, plan.LessonID, c.ForDate, c.ID, now.UTC().Format(time.RFC3339Nano), c.UpProbabilityPct, shadow)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Recompute from the current revision instead of incrementing counters.
// Historical references remain readable if a correction suspends the trial.
func Trials(ctx context.Context, db *sql.DB, now time.Time) ([]Trial, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return TrialsInSnapshot(ctx, tx, now)
}

func TrialsInSnapshot(ctx context.Context, tx *sql.Tx, now time.Time) ([]Trial, error) {
	rows, err := tx.QueryContext(ctx, `SELECT plan_json,scope,method,source_json,lesson_id,locked_at FROM research_trial ORDER BY lesson_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	trials := []Trial{}
	var sources []trialSource
	for rows.Next() {
		var t Trial
		var raw, src, id, locked string
		if err := rows.Scan(&raw, &t.Scope, &t.Method, &src, &id, &locked); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &t.Plan) != nil || !validRegistration(t.Plan, id, t.Scope, t.Method, locked) {
			t.Plan.LessonID = id
			t.Validation = LessonValidation{State: "suspended", Reason: "invalid_registration"}
		}
		var source trialSource
		if err := json.Unmarshal([]byte(src), &source); err != nil {
			t.Validation = LessonValidation{State: "suspended", Reason: "invalid_registration"}
		}
		t.Source, t.Version, t.Origin, t.Rule = source.ID, source.Version, source.RunID, source.Rule
		sources = append(sources, source)
		trials = append(trials, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range trials {
		t := &trials[i]
		if t.Validation.Reason == "invalid_registration" {
			continue
		}
		t.History, err = trialHistory(ctx, tx, t.Plan.LessonID)
		if errors.Is(err, errTrialHistory) || len(t.History) > 0 && t.History[len(t.History)-1].ChangedAt.Before(t.Plan.LockedAt) {
			t.Validation = LessonValidation{State: "suspended", Reason: "invalid_history"}
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(t.History) > 0 && t.History[0].terminal() {
			t.Validation = t.History[0].Validation
			continue
		}
		if t.Method != shrinkMethod && (t.Method != conditionalMethod || t.Rule == nil || t.Rule.Protocol != TrialProtocol) {
			t.Validation = LessonValidation{State: "suspended", Reason: "unconfirmed_protocol"}
			continue
		}
		live, err := sourceCurrent(ctx, tx, sources[i])
		if err != nil {
			return nil, err
		}
		if !live {
			t.Validation = LessonValidation{State: "suspended", Reason: "source_revised"}
			continue
		}
		pairs, err := loadPairs(ctx, tx, *t)
		if err != nil {
			return nil, err
		}
		t.Validation = ValidateLesson(t.Plan, pairs, now)
	}
	return trials, nil
}
func loadPairs(ctx context.Context, tx *sql.Tx, trial Trial) ([]LessonPair, error) {
	id := trial.Plan.LessonID
	rows, err := tx.QueryContext(ctx, `SELECT p.cluster,p.decided_at,p.baseline_pct,p.shadow_pct,coalesce(o.fact_version,''),coalesce(o.body,'{}'),coalesce(o.revision,0),coalesce(r.formal,0),coalesce(r.status,''),p.claim_id,coalesce(c.body,''),coalesce(c.run_id,0),coalesce(o.status,''),coalesce(o.observed_at,'')
 FROM research_pair p LEFT JOIN research_claim c ON c.claim_id=p.claim_id AND c.domain='market' AND c.for_date=p.cluster LEFT JOIN job_run r ON r.id=c.run_id LEFT JOIN research_outcome o ON o.claim_id=p.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=p.claim_id) WHERE p.lesson_id=? ORDER BY p.cluster`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs []LessonPair
	for rows.Next() {
		p := LessonPair{LessonID: id}
		var stamp, raw, status string
		var revision, formal int
		var claimID, body, state, observed string
		var runID int64
		if err := rows.Scan(&p.ClusterID, &stamp, &p.BaselinePct, &p.ShadowPct, &p.FactVersion, &raw, &revision, &formal, &status, &claimID, &body, &runID, &state, &observed); err != nil {
			return nil, err
		}
		p.DecidedAt, err = time.Parse(time.RFC3339Nano, stamp)
		var o MarketOutcome
		var c MarketClaim
		if err != nil || json.Unmarshal([]byte(raw), &o) != nil || json.Unmarshal([]byte(body), &c) != nil || c.ID != claimID || c.RunID != runID || o.Status != state || !matchesTrial(trial, c, p) {
			p.Contaminated = true
		}
		p.Revoked = revision == 0 || formal != 1 || status != "success" && status != "partial"
		if o.ActualPct != nil {
			stamp, err := time.Parse(time.RFC3339Nano, observed)
			if err != nil || stamp.Before(o.AvailableAt) || o.AvailableAt.Before(marketDay(p.ClusterID).Add(15*time.Hour)) || p.FactVersion != o.FactVersion || !reproducesMarketOutcome(c, o) || state != "supported" && state != "mixed" && state != "refuted" {
				p.Contaminated = true
			}
			p.RealizedAt = o.AvailableAt
			p.ActualPct = *o.ActualPct
		} else if state != "pending" && state != "unknown" || state == "unknown" && revision > 2 {
			p.Contaminated = true
		}
		pairs = append(pairs, p)
	}
	return pairs, rows.Err()
}

// Never score a pair merely because its numbers look plausible. Recreate
// the treatment from the locked method, without reading the future return.
func matchesTrial(t Trial, c MarketClaim, p LessonPair) bool {
	day := marketDay(p.ClusterID)
	if day.IsZero() || p.ClusterID != c.ForDate || trialScope(c) != t.Scope || c.UpProbabilityPct != p.BaselinePct || c.CutoffAt.Before(t.Plan.Start) || c.FinishedAt.Before(c.CutoffAt) || p.DecidedAt.Before(c.FinishedAt) || !p.DecidedAt.Before(day.Add(9*time.Hour+30*time.Minute)) || !day.Before(t.Plan.End) || c.CutoffAt.Before(t.Plan.HoldoutStart) != day.Before(t.Plan.HoldoutStart) {
		return false
	}
	if t.Method == shrinkMethod {
		return p.ShadowPct == 25+c.UpProbabilityPct/2
	}
	if t.Method != conditionalMethod || t.Rule == nil {
		return false
	}
	expected, ok := t.Rule.apply(c)
	return ok && p.ShadowPct == expected
}
