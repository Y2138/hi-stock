package research

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

func trialFixture() (LessonPlan, []LessonPair) {
	start := marketDay("2026-01-01")
	plan := LessonPlan{LessonID: "locked-v1", LockedAt: start, Start: start, HoldoutStart: start.AddDate(0, 0, 10), End: start.AddDate(0, 0, 20)}
	var pairs []LessonPair
	for i := range 20 {
		d := start.AddDate(0, 0, i)
		pairs = append(pairs, LessonPair{LessonID: plan.LessonID, ClusterID: d.Format(time.DateOnly), FactVersion: "v1", DecidedAt: d.Add(9 * time.Hour), RealizedAt: d.Add(15 * time.Hour), BaselinePct: 45, ShadowPct: 70, ActualPct: 1})
	}
	return plan, pairs
}

func TestLessonValidation(t *testing.T) {
	plan, pairs := trialFixture()
	result := ValidateLesson(plan, pairs, plan.End)
	if result.State != "validated" || result.Independent != 20 || result.Lower95 == nil || math.Abs(*result.Lower95-.2125) > 1e-10 || result.Windows[1].RiskIncrease != -1 {
		t.Fatal(result)
	}
	pairs = append(pairs, pairs[0])
	slices.Reverse(pairs)
	repeated := ValidateLesson(plan, pairs, plan.End)
	result.Duplicates++
	if !reflect.DeepEqual(result, repeated) {
		t.Fatal(repeated)
	}
}
func TestLessonGuardrails(t *testing.T) {
	plan, pairs := trialFixture()
	check := func(p LessonPlan, x []LessonPair, at time.Time, state, reason string) {
		t.Helper()
		got := ValidateLesson(p, x, at)
		if got.State != state || got.Reason != reason {
			t.Fatalf("want %s/%s, got %+v", state, reason, got)
		}
	}
	check(plan, pairs, plan.End.Add(-time.Minute), "shadow", "incomplete_windows")
	check(plan, pairs[:10], plan.End, "shadow", "missing_window")
	check(plan, append(slices.Clone(pairs[:19]), pairs[0]), plan.End, "shadow", "insufficient_clusters")
	late := plan
	late.LockedAt = plan.Start.Add(time.Second)
	check(late, pairs, plan.End, "suspended", "invalid_plan")
	for _, change := range []func(*LessonPair){func(x *LessonPair) { x.Revoked = true }, func(x *LessonPair) { x.Contaminated = true }} {
		x := slices.Clone(pairs)
		change(&x[0])
		check(plan, x, plan.End, "suspended", "withdrawn_or_contaminated")
	}
	for _, change := range []func(*LessonPair){func(x *LessonPair) { x.FactVersion = "" }, func(x *LessonPair) { x.ActualPct = math.NaN() }, func(x *LessonPair) { x.RealizedAt = x.DecidedAt }, func(x *LessonPair) { x.RealizedAt = plan.HoldoutStart }} {
		x := slices.Clone(pairs)
		change(&x[0])
		check(plan, x, plan.End, "suspended", "invalid_observation")
	}
	for _, change := range []func(*LessonPair){func(x *LessonPair) { x.LessonID = "other" }, func(x *LessonPair) { x.BaselinePct = 101 }, func(x *LessonPair) { x.ShadowPct = math.NaN() }, func(x *LessonPair) { x.ClusterID = "" }} {
		x := slices.Clone(pairs)
		change(&x[0])
		check(plan, x, plan.End, "suspended", "invalid_pair")
	}
	x := slices.Clone(pairs)
	x[0].RealizedAt = time.Time{}
	check(plan, x, plan.End, "shadow", "incomplete_windows")
	x[0] = pairs[0]
	x[0].FactVersion = "revised"
	check(plan, append(x, pairs[0]), plan.End, "suspended", "cluster_conflict")
	for i := range x {
		x[i].ActualPct = 0
	}
	check(plan, x, plan.End, "downgraded", "both_windows_worse")
	check(plan, append(slices.Clone(pairs[:10]), x[10:]...), plan.End, "shadow", "window_not_improved")
}
func TestLessonRiskAndCounterexample(t *testing.T) {
	plan, pairs := trialFixture()
	for i := range pairs {
		pairs[i].BaselinePct = 51
		pairs[i].ShadowPct = 90
	}
	pairs[0].ShadowPct = 50
	v := ValidateLesson(plan, pairs, plan.End)
	if v.State != "shadow" || v.Reason != "risk_increased" || v.Counterexamples != 1 || v.Windows[0].RiskIncrease != .1 {
		t.Fatal(v)
	}
	plan.RiskTolerance = .1
	v = ValidateLesson(plan, pairs, plan.End)
	if v.State != "validated" {
		t.Fatal(v)
	}
	// Both windows improve but one adverse cluster makes the gain uncertain.
	for i := range pairs {
		pairs[i].BaselinePct = 60
		pairs[i].ShadowPct = 63
	}
	pairs[0].ShadowPct = 45
	v = ValidateLesson(plan, pairs, plan.End)
	if v.Reason != "uncertain_improvement" || v.Lower95 == nil || *v.Lower95 >= 0 || v.Windows[0].BrierImprovement <= 0 {
		t.Fatal(v)
	}
}
