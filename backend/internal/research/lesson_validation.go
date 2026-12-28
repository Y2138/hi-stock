package research

import (
	"math"
	"slices"
	"strings"
	"time"
)

// LessonPlan is a host-frozen single-method trial. The later window is an
// untouched holdout, not a window chosen after ranking alternative methods.
// Windows are Shanghai calendar dates, start inclusive and end exclusive.
type LessonPlan struct {
	LessonID      string    `json:"lesson_id"`
	LockedAt      time.Time `json:"locked_at"`
	Start         time.Time `json:"start"`
	HoldoutStart  time.Time `json:"holdout_start"`
	End           time.Time `json:"end"`
	RiskTolerance float64   `json:"risk_tolerance"` // permitted error-rate increase, 0..1
}

// LessonPair is built by the service, never decoded from a model submission.
// Each cluster represents one preselected pair on the same role, inputs and
// decision cutoff. The service supplies only the current factual revision.
// An unresolved event has a zero RealizedAt and is NOT a flat return.
type LessonPair struct {
	LessonID     string    `json:"lesson_id"`
	ClusterID    string    `json:"cluster_id"`
	FactVersion  string    `json:"fact_version"`
	DecidedAt    time.Time `json:"decided_at"`
	RealizedAt   time.Time `json:"realized_at"`
	BaselinePct  float64   `json:"baseline_pct"`
	ShadowPct    float64   `json:"shadow_pct"`
	ActualPct    float64   `json:"actual_pct"`
	Revoked      bool      `json:"revoked"`
	Contaminated bool      `json:"contaminated"`
}

type LessonWindow struct {
	Clusters         int     `json:"clusters"`
	BrierImprovement float64 `json:"brier_improvement"`
	BaselineErrors   int     `json:"baseline_errors"`
	ShadowErrors     int     `json:"shadow_errors"`
	RiskIncrease     float64 `json:"risk_increase"`
}

type LessonValidation struct {
	State           string          `json:"state"`
	Reason          string          `json:"reason"`
	Independent     int             `json:"independent"`
	Duplicates      int             `json:"duplicates"`
	Pending         int             `json:"pending"`
	Counterexamples int             `json:"counterexamples"`
	Windows         [2]LessonWindow `json:"windows"`
	Lower95         *float64        `json:"lower_95"`
}

// ValidateLesson only evaluates evidence. Even validated is not a publication
// grant. A revoked or contaminated input invalidates the entire trial, rather
// than silently dropping a potentially unfavorable observation.
func ValidateLesson(plan LessonPlan, pairs []LessonPair, asOf time.Time) LessonValidation {
	var v LessonValidation
	finish := func(state, reason string) LessonValidation { v.State = state; v.Reason = reason; return v }
	midnight := func(t time.Time) bool { return !t.IsZero() && t.Equal(marketDay(t.In(barZone).Format(time.DateOnly))) }
	if strings.TrimSpace(plan.LessonID) == "" || asOf.IsZero() || plan.LockedAt.IsZero() || plan.LockedAt.After(plan.Start) ||
		!midnight(plan.Start) || !midnight(plan.HoldoutStart) || !midnight(plan.End) ||
		!plan.Start.Before(plan.HoldoutStart) || !plan.HoldoutStart.Before(plan.End) ||
		!(plan.RiskTolerance >= 0 && plan.RiskTolerance <= 1) {
		return finish("suspended", "invalid_plan")
	}
	byCluster := map[string]LessonPair{}
	for _, p := range pairs {
		if p.Revoked || p.Contaminated {
			return finish("suspended", "withdrawn_or_contaminated")
		}
		if p.LessonID != plan.LessonID || p.ClusterID == "" || strings.TrimSpace(p.ClusterID) != p.ClusterID ||
			p.DecidedAt.Before(plan.Start) || !p.DecidedAt.Before(plan.End) || p.DecidedAt.After(asOf) ||
			!(p.BaselinePct >= 0 && p.BaselinePct <= 100 && p.ShadowPct >= 0 && p.ShadowPct <= 100) {
			return finish("suspended", "invalid_pair")
		}
		p.DecidedAt = p.DecidedAt.UTC()
		p.RealizedAt = p.RealizedAt.UTC()
		if prev, ok := byCluster[p.ClusterID]; ok {
			if prev != p {
				return finish("suspended", "cluster_conflict")
			}
			v.Duplicates++
			continue
		}
		byCluster[p.ClusterID] = p
	}
	// Canonical order makes even the floating-point results replayable.
	ids := make([]string, 0, len(byCluster))
	for id := range byCluster {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var mean, m2 float64
	const eps = 1e-12
	for _, id := range ids {
		p := byCluster[id]
		if p.RealizedAt.IsZero() || p.RealizedAt.After(asOf) {
			v.Pending++
			continue
		}
		i, end := 0, plan.HoldoutStart
		if !p.DecidedAt.Before(plan.HoldoutStart) {
			i, end = 1, plan.End
		}
		if !p.RealizedAt.After(p.DecidedAt) || !p.RealizedAt.Before(end) || strings.TrimSpace(p.FactVersion) == "" ||
			math.IsNaN(p.ActualPct) || math.IsInf(p.ActualPct, 0) || p.ActualPct < -100 {
			return finish("suspended", "invalid_observation")
		}
		y := 0.0
		if p.ActualPct > 0 {
			y = 1
		}
		a, b := p.BaselinePct/100-y, p.ShadowPct/100-y
		improvement := a*a - b*b
		w := &v.Windows[i]
		w.Clusters++
		w.BrierImprovement += (improvement - w.BrierImprovement) / float64(w.Clusters)
		if (p.BaselinePct > 50) != (y == 1) {
			w.BaselineErrors++
		}
		if (p.ShadowPct > 50) != (y == 1) {
			w.ShadowErrors++
		}
		w.RiskIncrease = float64(w.ShadowErrors-w.BaselineErrors) / float64(w.Clusters)
		if improvement < -eps {
			v.Counterexamples++
		}
		v.Independent++
		delta := improvement - mean
		mean += delta / float64(v.Independent)
		m2 += delta * (improvement - mean)
	}
	if asOf.Before(plan.End) || v.Pending > 0 {
		return finish("shadow", "incomplete_windows")
	}
	a, b := v.Windows[0], v.Windows[1]
	if a.Clusters == 0 || b.Clusters == 0 {
		return finish("shadow", "missing_window")
	}
	if a.BrierImprovement < -eps && b.BrierImprovement < -eps {
		return finish("downgraded", "both_windows_worse")
	}
	if v.Independent < 20 {
		return finish("shadow", "insufficient_clusters")
	}
	// Paired cluster-mean t interval (approximate); 2.094 rounds up the
	// two-sided 95% critical value at 19 df, conservative for larger samples.
	n := float64(v.Independent)
	lower := mean - 2.094*math.Sqrt(math.Max(m2, 0)/(n*(n-1)))
	v.Lower95 = &lower
	if a.BrierImprovement <= eps || b.BrierImprovement <= eps {
		return finish("shadow", "window_not_improved")
	}
	if a.RiskIncrease > plan.RiskTolerance+eps || b.RiskIncrease > plan.RiskTolerance+eps {
		return finish("shadow", "risk_increased")
	}
	if lower <= eps {
		return finish("shadow", "uncertain_improvement")
	}
	return finish("validated", "paired_holdout_passed")
}
