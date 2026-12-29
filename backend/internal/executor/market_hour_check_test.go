package executor

import (
	"testing"
	"time"
)

func TestFirstHourAndPointClaims(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, marketTZ)
	f := marketFacts{TradeDate: "2026-12-25", AsOf: at, Cutoff: at}
	prev, high := 3583.72, 3600.39
	for _, code := range marketCore {
		f.Indices = append(f.Indices, marketBar{Code: code, PrevClose: &prev})
		f.Intraday = append(f.Intraday, marketBar{Code: code, Freq: "30m", At: at, High: &high})
	}
	for _, s := range []string{"修复失败，首小时冲高未过前收、午后回落", "上证指数首小时冲高未过前收", "早盘首小时冲高未过前收"} {
		if validateFirstHour(f, s) == nil {
			t.Fatal(s)
		}
	}
	f.Intraday = f.Intraday[:1]
	for _, s := range []string{"首小时冲高未过前收", "若上证指数首小时冲高未过前收", "上证指数首小时未能站稳前收"} {
		if validateFirstHour(f, s) != nil {
			t.Fatal(s)
		}
	}
	p := 50.
	c := marketConclusion{Judgement: &marketJudgement{Outlook: "综合点估计-0.3%（约3547）落在主情景收盘区间内。"}, Scenarios: []marketScenario{{Key: "base", Probability: &p, Path: &scenarioPath{CloseLow: 3548, CloseHigh: 3575}}}}
	if c.checkMainPoint(3547.07) == nil || c.checkMainPoint(3550) != nil {
		t.Fatal("incorrect point classification")
	}
}

func TestValidatePostclosePathRounding(t *testing.T) {
	p1, p2, p3 := 25.0, 50.0, 25.0
	makeConc := func(open, low, high, closeLow, closeHigh float64) marketConclusion {
		return marketConclusion{
			Scenarios: []marketScenario{
				{Key: "bear", Probability: &p1, Path: &scenarioPath{Open: 2180, Low: 2130, High: 2190, CloseLow: 2140, CloseHigh: 2165}},
				{Key: "base", Probability: &p2, Path: &scenarioPath{Open: open, Low: low, High: high, CloseLow: closeLow, CloseHigh: closeHigh}},
				{Key: "bull", Probability: &p3, Path: &scenarioPath{Open: 2195, Low: 2185, High: 2240, CloseLow: 2210, CloseHigh: 2235}},
			},
		}
	}
	// Tiny <=0.15% envelope rounding slip (2189 * 0.0015 ≈ 3.28) is normalized cleanly.
	minor := makeConc(2189, 2191, 2205, 2170, 2207)
	// Note: CloseLow 2170 is >0.15% below Low 2191, so test a true <=0.15% slip (2 points).
	minor = makeConc(2189, 2191, 2205, 2189.5, 2207)
	if err := minor.validatePostclosePath(); err != nil {
		t.Fatalf("expected minor rounding slip to normalize, got: %v", err)
	}
	if minor.Scenarios[1].Path.Low != 2189 || minor.Scenarios[1].Path.High != 2207 {
		t.Fatalf("unexpected normalized bounds: %+v", minor.Scenarios[1].Path)
	}
	// Large >0.15% violation (20 points) must still be rejected.
	major := makeConc(2189, 2209, 2220, 2210, 2218)
	if err := major.validatePostclosePath(); err == nil {
		t.Fatal("expected large envelope violation to fail")
	}
}
