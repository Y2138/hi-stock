package indicators

import (
	"fmt"
	"testing"
)

func TestComputeTermStructureBackAndContango(t *testing.T) {
	back := ComputeTermStructure([]FuturesContractPoint{
		{Code: "CU2701.SHF", ContractMonth: "202701", Close: 82000, OpenInterest: 150000},
		{Code: "CU2702.SHF", ContractMonth: "202702", Close: 81500, OpenInterest: 90000},
		{Code: "CU2704.SHF", ContractMonth: "202704", Close: 80000, OpenInterest: 70000},
	})
	if back.Structure != "backwardation" {
		t.Fatalf("structure = %q, want backwardation", back.Structure)
	}
	if back.NearCode != "CU2701.SHF" || back.FarCode != "CU2704.SHF" || back.MonthsApart != 3 {
		t.Fatalf("unexpected pair: %+v", back)
	}
	if back.RollYieldAnnual == nil || *back.RollYieldAnnual <= 2.0 {
		t.Fatalf("expected positive annual roll yield, got %+v", back.RollYieldAnnual)
	}

	contango := ComputeTermStructure([]FuturesContractPoint{
		{Code: "LC2701.GFE", ContractMonth: "202701", Close: 72000, OpenInterest: 120000},
		{Code: "LC2705.GFE", ContractMonth: "202705", Close: 76000, OpenInterest: 110000},
	})
	if contango.Structure != "contango" {
		t.Fatalf("structure = %q, want contango", contango.Structure)
	}
}

func TestComputeSpreadSeriesSteelMargin(t *testing.T) {
	makeSeries := func(base, step float64) []TopicBar {
		out := make([]TopicBar, 25)
		for i := range out {
			out[i] = TopicBar{
				Date:  fmt.Sprintf("2026-11-%02d", i+1),
				Close: base + float64(i)*step,
			}
		}
		return out
	}
	res := ComputeSpreadSeries("steel_margin", map[string][]TopicBar{
		"RBZL.SHF": makeSeries(3300, 10),
		"IZL.DCE":  makeSeries(800, 1),
		"JZL.DCE":  makeSeries(1800, 2),
	}, "2026-11-25")
	if res.Value == nil || res.Delta20D == nil || res.PctRank == nil {
		t.Fatalf("unexpected nil metrics: %+v", res)
	}
	if res.Trend != "expanding" {
		t.Fatalf("trend = %q, want expanding", res.Trend)
	}
	if *res.PctRank != 100 {
		t.Fatalf("pct_rank = %v, want 100", *res.PctRank)
	}
}

func TestComputeDivergenceBottomAndTop(t *testing.T) {
	stock := make([]TopicBar, 25)
	comm := make([]TopicBar, 25)
	for i := 0; i < 25; i++ {
		d := fmt.Sprintf("2026-11-%02d", i+1)
		stock[i] = TopicBar{Date: d, Close: 10.0 + float64(i)*0.02}
		comm[i] = TopicBar{Date: d, Close: 100.0 - float64(i)*0.5}
	}
	res := ComputeDivergence(stock, comm, "2026-11-25")
	if res.State != "bottom_divergence" {
		t.Fatalf("state = %q, want bottom_divergence (%+v)", res.State, res)
	}

	for i := 0; i < 25; i++ {
		stock[i].Close = 10.0 - float64(i)*0.01
		comm[i].Close = 100.0 + float64(i)*0.6
	}
	top := ComputeDivergence(stock, comm, "2026-11-25")
	if top.State != "top_divergence" {
		t.Fatalf("state = %q, want top_divergence (%+v)", top.State, top)
	}
}

func TestSanitizeTopicRRClearsOverRange(t *testing.T) {
	rr := 124.4
	m := TopicMetricsResult{
		OverRange:     true,
		SupportLevels: []SupportLevel{{Kind: "low20", RR: &rr}},
	}
	SanitizeTopicRR(&m)
	if m.SupportLevels[0].RR != nil {
		t.Fatalf("expected nil RR when over_range=true, got %v", *m.SupportLevels[0].RR)
	}
}
