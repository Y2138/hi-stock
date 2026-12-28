package research

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestValidatedReference(t *testing.T) {
	plan, pairs := trialFixture()
	plan.HoldoutStart = plan.Start.AddDate(0, 0, 35)
	plan.End = plan.Start.AddDate(0, 0, 70)
	for i := range pairs {
		p := &pairs[i]
		p.ShadowPct = 55
		if i >= 10 {
			p.DecidedAt = p.DecidedAt.AddDate(0, 0, 25)
			p.RealizedAt = p.RealizedAt.AddDate(0, 0, 25)
			p.ClusterID = p.DecidedAt.Format(time.DateOnly)
		}
	}
	v := ValidateLesson(plan, pairs, plan.End)
	c := MarketClaim{Code: "000001.SH", AgentVersionID: 29, ModelID: 14, Kind: "postclose", CutoffAt: plan.End.Add(time.Hour), FinishedAt: plan.End.Add(2 * time.Hour), UpProbabilityPct: 45}
	tr := Trial{Plan: plan, Scope: trialScope(c), Origin: 4, Method: conditionalMethod, Validation: v, Rule: &Hypothesis{Code: c.Code, Protocol: TrialProtocol, Field: "probability", Min: new(40.0), Max: new(50.0), Delta: new(10.0), Boundary: "private", Refutation: "private", Rationale: "private"}, History: []TrialEvent{{Revision: 2, ChangedAt: plan.End, Validation: v}}}
	h := lessonHint(tr, c, c.FinishedAt)
	if h == nil || h.Independent != 20 || h.Delta != 10 {
		t.Fatal(h, v)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "private") {
		t.Fatal("leaked prose")
	}
	for _, mutate := range []func(*MarketClaim){func(x *MarketClaim) { x.AgentVersionID++ }, func(x *MarketClaim) { x.ModelID++ }, func(x *MarketClaim) { x.UpProbabilityPct = 70 }, func(x *MarketClaim) { x.CutoffAt = plan.End.Add(-time.Second) }} {
		x := c
		mutate(&x)
		if lessonHint(tr, x, c.FinishedAt) != nil {
			t.Fatal(x)
		}
	}
	tr.History[0].Validation.State = "withdrawn"
	if lessonHint(tr, c, c.FinishedAt) != nil {
		t.Fatal("withdrawn hint")
	}
	if hint, err := recallHint(t.Context(), nil, &Shadow{Scope: Scope{Grant: MarketGrant}, ModelID: 14, AgentVersion: 29}, c); hint != nil || err != nil {
		t.Fatal("memory denied")
	}
}

func TestRecallHintEarlyExit(t *testing.T) {
	anchor := MarketClaim{Code: "000001.SH", ModelID: 14, AgentVersionID: 29, Kind: "postclose"}
	base := Shadow{AllowHints: true, Scope: Scope{Grant: MarketGrant}, ModelID: 14, AgentVersion: 29}
	for name, tc := range map[string]struct {
		mutate func(*Shadow, *MarketClaim)
		envKey string
	}{
		"hints disabled":   {mutate: func(s *Shadow, _ *MarketClaim) { s.AllowHints = false }},
		"cross role":       {mutate: func(s *Shadow, _ *MarketClaim) { s.Scope.Grant = TrendGrant }},
		"model mismatch":   {mutate: func(s *Shadow, _ *MarketClaim) { s.ModelID++ }},
		"agent mismatch":   {mutate: func(s *Shadow, _ *MarketClaim) { s.AgentVersion++ }},
		"cross domain":     {mutate: func(_ *Shadow, c *MarketClaim) { c.Kind = "intraday" }},
		"reassessment":     {mutate: func(s *Shadow, _ *MarketClaim) { s.Reassessment = &Reassessment{} }},
		"frozen origin":    {mutate: func(s *Shadow, _ *MarketClaim) { s.Origin = &FrozenOrigin{} }},
		"observe off":      {envKey: "HISTOCK_DISABLE_OBSERVE"},
		"lesson hints off": {envKey: "HISTOCK_DISABLE_LESSON_HINTS"},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := base, anchor
			if tc.mutate != nil {
				tc.mutate(&s, &c)
			}
			if tc.envKey != "" {
				t.Setenv(tc.envKey, "1")
			}
			if hint, err := recallHint(t.Context(), nil, &s, c); hint != nil || err != nil {
				t.Fatal("expected early exit without DB access", hint, err)
			}
		})
	}
}
