package research

import (
	"math"
	"testing"
)

func TestQualityChange(t *testing.T) {
	p := HandoverItem{RunID: 1, Code: "X", Kind: "postclose", ForDate: "2026-01-06", State: "mapped", claim: &MarketClaim{PointPct: 0.2, UpProbabilityPct: 50, HighPct: 0.5}, result: &MarketOutcome{ActualPct: new(1.0), FactVersion: "same", IntervalHit: new(false)}}
	c := p
	c.RunID = 2
	c.Kind = "preopen"
	c.claim = &MarketClaim{ParentRunID: 1, PointPct: 0, UpProbabilityPct: 60, HighPct: 1.5}
	c.result = &MarketOutcome{ActualPct: new(1.0), FactVersion: "same", IntervalHit: new(true)}
	v := compareForecasts(p, c)
	if v.State != "compared" || *v.ErrorGain >= 0 || *v.BrierGain <= 0 || *v.WidthChange != 1 || *v.PriorCovered || !*v.Covered {
		t.Fatal(v)
	}
	c.result.FactVersion = "other"
	if compareForecasts(p, c).ErrorGain != nil {
		t.Fatal("different actual revision")
	}
	c.result.Status = "pending"
	p.result.Status = "pending"
	if compareForecasts(p, c).State != "pending" {
		t.Fatal("premature score")
	}
	c.claim.ModelID = 42
	if compareForecasts(p, c).State != "version_changed" {
		t.Fatal("changed model")
	}
	c.claim.ParentRunID = 3
	if compareForecasts(p, c).State != "unverified" {
		t.Fatal("wrong parent")
	}
}

func TestMarketQualityFirstAttempt(t *testing.T) {
	item := func(id int64, day string, actual float64) HandoverItem {
		return HandoverItem{RunID: id, ForDate: day, Kind: "preopen", Code: "000001.SH", State: "mapped", claim: &MarketClaim{ModelID: 14, AgentVersionID: 29, UpProbabilityPct: 60, PointPct: 0.5, LowPct: -1, HighPct: 1}, result: &MarketOutcome{Status: "mixed", ActualPct: &actual, IntervalHit: new(math.Abs(actual) <= 1), DirectionHit: new(actual > 0)}}
	}
	old := item(1, "2026-01-01", 1)
	old.claim = nil
	old.State = "excluded"
	pending := item(6, "2026-01-04", 0)
	pending.result = &MarketOutcome{Status: "pending"}
	pending.Kind = "postclose"
	again := item(5, "2026-01-03", 0.5)
	again.claim.ModelID = 15
	q := HandoverReport{Items: []HandoverItem{old, item(2, "2026-01-01", 0.5), item(3, "2026-01-02", 1), item(4, "2026-01-03", -2), again, pending, {Reason: "unexpected_claim"}}}.Quality()
	if q.Slots != 6 || q.Unverified != 1 || q.Scored != 2 || q.Repeated != 2 || q.Pending != 1 || q.Unexpected != 1 || q.Dates != 2 || len(q.Groups) != 2 {
		t.Fatal(q)
	}
	g := q.Groups[0]
	if math.Abs(*g.Brier-0.26) > 1e-10 || *g.MAE != 1.5 || *g.Width != 2 || *g.Coverage != 0.5 || *g.Direction != 0.5 || q.Groups[1].Brier != nil {
		t.Fatal(g)
	}
}
