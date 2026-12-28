package research

import (
	"testing"
	"time"
)

func TestComparisonNeverPromotesBacktest(t *testing.T) {
	at := marketDay("2026-01-05").Add(10 * time.Hour)
	day := "2026-01-05"
	code := "000001.SH"
	sh := Shadow{Scope: Scope{Grant: MarketGrant, At: at, RunID: 3}, Reassessment: &Reassessment{Day: day, Source: 2, Cutoff: at, Anchor: at, Handle: "a", Baseline: map[string]float64{code: -0.25}}, Evidence: map[string]Evidence{"b": {Analysis: &Analysis{}, Sources: map[string]string{"a": "source"}}}, Finding: &Finding{Handles: []string{"b"}, Revision: &RevisionDecision{Choice: "adjust", Point: new(-0.3), Code: code, Reason: "test"}}}
	r := IntradayReport{RunID: 2, Day: day, AnchorAt: at, Indices: []IntradayIndex{{Code: code, ActualPct: new(-0.68), PointPct: new(-0.42)}}}
	for _, tc := range []struct{ original, history, eligible bool }{{true, false, true}, {true, true, false}, {false, false, false}} {
		x := IntradayComparison{RunID: 3, Source: 2, Day: day, First: tc.original, Historical: tc.history}
		evalIntradayComparison(&x, sh, r, at.Add(6*time.Hour))
		if x.Status != "compared" || x.Eligible != tc.eligible || *x.Improvement >= 0 {
			t.Fatal(x)
		}
	}
	x := IntradayComparison{RunID: 3, Source: 2, Day: day, First: true}
	evalIntradayComparison(&x, sh, r, at)
	if x.Eligible || x.Actual != nil || x.Status != "pending" {
		t.Fatal(x)
	}
	sh.Reassessment.Cutoff = at.Add(time.Second)
	evalIntradayComparison(&x, sh, r, at.Add(6*time.Hour))
	if x.Status != "source_mismatch" || x.Eligible {
		t.Fatal(x)
	}
}
