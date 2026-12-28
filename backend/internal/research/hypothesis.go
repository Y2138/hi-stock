package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

// A testable calibration rule, not executable model text. Conditions use
// only fields frozen before the target open. No post-hoc parameter fitting.
type Hypothesis struct {
	Protocol   string   `json:"protocol"`
	Code       string   `json:"code"`
	Rationale  string   `json:"rationale"`
	Boundary   string   `json:"boundary"`
	Refutation string   `json:"refutation"`
	Field      string   `json:"field"`
	Min        *float64 `json:"min"`
	Max        *float64 `json:"max"`
	Delta      *float64 `json:"delta_pp"`
}

const conditionalMethod = "conditional_probability_shift.v2"
const TrialProtocol = "paired_brier_35d_35d_min20.v1"

type trialSource struct {
	ID        string         `json:"id"`
	Version   string         `json:"version"`
	RunID     int64          `json:"run_id,omitempty"`
	Rule      *Hypothesis    `json:"rule,omitempty"`
	Revisions map[string]int `json:"revisions,omitempty"`
}

func (h Hypothesis) valid() bool {
	if h.Protocol != TrialProtocol {
		return false
	}
	if h.Min == nil || h.Max == nil || h.Delta == nil || !(*h.Min < *h.Max && math.Abs(*h.Delta) > 0 && math.Abs(*h.Delta) <= 15) {
		return false
	}
	for _, s := range []string{h.Rationale, h.Boundary, h.Refutation} {
		if strings.TrimSpace(s) == "" || len(s) > 1000 {
			return false
		}
	}
	switch h.Field {
	case "probability":
		return *h.Min >= 0 && *h.Max <= 100
	case "point":
		return *h.Min >= -100 && *h.Max <= 100
	case "width":
		return *h.Min >= 0 && *h.Max <= 200
	}
	return false
}
func (h Hypothesis) apply(c MarketClaim) (float64, bool) {
	if !h.valid() || h.Code != c.Code || c.Kind != "postclose" {
		return 0, false
	}
	v := c.UpProbabilityPct
	switch h.Field {
	case "point":
		v = c.PointPct
	case "width":
		v = c.HighPct - c.LowPct
	}
	shifted := max(0.0, min(100.0, c.UpProbabilityPct+*h.Delta))
	return shifted, v >= *h.Min && v <= *h.Max
}
func (sh Shadow) hypothesisSource(h *Hypothesis) (trialSource, error) {
	var source trialSource
	if h == nil {
		return source, nil
	}
	set, ok := sh.Recalled[h.Code]
	if sh.Scope.Grant != MarketGrant || !ok || !h.valid() || set.Selection == "" {
		return source, errors.New("SUBMISSION_REJECTED: 假设需来自同指数已核案例，条件上下界有效，概率调整不超过15个百分点；无依据请填 null")
	}
	source = trialSource{RunID: sh.Scope.RunID, Rule: h, Revisions: map[string]int{}}
	for _, c := range set.Cases {
		if c.Result == nil || c.Result.ActualPct == nil || c.Result.FactVersion == "" || c.Revision < 1 {
			continue
		}
		source.Revisions[c.ID] = c.Revision
		if source.ID == "" && c.Status == "refuted" {
			source.ID = c.ID
			source.Version = c.Result.FactVersion
		}
	}
	if source.ID == "" || len(source.Revisions) < 2 {
		return source, errors.New("SUBMISSION_REJECTED: 需两个不同日期案例且含反例，否则假设填 null")
	}
	return source, nil
}

// A single method is admitted for each role/version/index. A later proposal
// cannot silently replace the first method, move the holdout or restart it.
func (sh Shadow) registerTrial(ctx context.Context, tx *sql.Tx, at time.Time) error {
	source, err := sh.hypothesisSource(sh.Finding.Hypothesis)
	if err != nil {
		return err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT body FROM research_claim WHERE claim_id=? AND domain='market'`, sh.Recalled[source.Rule.Code].Anchor).Scan(&raw); err != nil {
		return err
	}
	var c MarketClaim
	if json.Unmarshal([]byte(raw), &c) != nil || c.Code != source.Rule.Code || c.Kind != "postclose" || c.ForDate != sh.ForDate || c.FinishedAt.After(sh.Scope.At) || c.AgentVersionID != sh.AgentVersion || c.ModelID != sh.ModelID {
		return errors.New("TRIAL_ANCHOR_MISMATCH")
	}
	return createTrial(ctx, tx, trialScope(c), conditionalMethod, source, at)
}
func createTrial(ctx context.Context, tx *sql.Tx, scope, method string, source trialSource, at time.Time) error {
	id := digest([]byte(scope + "|" + method))
	start := marketDay(at.In(barZone).Format(time.DateOnly)).AddDate(0, 0, 1)
	plan := LessonPlan{LessonID: id, LockedAt: at.UTC(), Start: start, HoldoutStart: start.AddDate(0, 0, 35), End: start.AddDate(0, 0, 70)}
	planRaw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	src, err := json.Marshal(source)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO research_trial(lesson_id,locked_at,plan_json,source_json,scope,method) SELECT ?1,?2,?3,?4,?5,?6 WHERE NOT EXISTS (SELECT 1 FROM research_trial WHERE scope=?5 AND method<>'conditional_probability_shift.v1')`, id, at.UTC().Format(time.RFC3339Nano), string(planRaw), string(src), scope, method)
	return err
}
func sourceCurrent(ctx context.Context, tx *sql.Tx, s trialSource) (bool, error) {
	if s.Rule != nil {
		if !s.Rule.valid() || len(s.Revisions) < 2 || s.Revisions[s.ID] == 0 {
			return false, nil
		}
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run r JOIN research_shadow m ON m.run_id=r.id WHERE r.id=? AND r.scope_key='market_shadow' AND r.formal=0 AND r.status='success')`, s.RunID).Scan(&live); err != nil || !live {
			return false, err
		}
	} else {
		s.Revisions = map[string]int{s.ID: 0}
	}
	for id, rev := range s.Revisions {
		var current string
		var n int
		err := tx.QueryRowContext(ctx, `SELECT o.fact_version,o.revision FROM research_outcome o JOIN research_claim c ON c.claim_id=o.claim_id JOIN job_run r ON r.id=c.run_id WHERE o.claim_id=? AND r.formal=1 AND r.status IN ('success','partial') ORDER BY revision DESC LIMIT 1`, id).Scan(&current, &n)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if current == "" || id == s.ID && current != s.Version || rev > 0 && n != rev {
			return false, nil
		}
	}
	return true, nil
}
