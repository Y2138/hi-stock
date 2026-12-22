package datasource

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestTurnoverPace(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 1, 23, 0, shanghaiLoc)
	const today = "2026-12-18"
	const prev = "2026-12-17"
	sh, err := decodeAmounts(strings.NewReader(`{"code":0,"data":{"sh000002":{"data":[{"date":"20261218","data":["1000 2 300 120","1001 2 400 190"]}]}}}`), "sh000002")
	if err != nil {
		t.Fatal(err)
	}
	sz := dayAmounts{today: {"1000": 180, "1001": 290}}
	for _, day := range []string{prev, "2026-12-16", "2026-12-15"} {
		sh[day] = map[string]float64{"1000": 100, "1130": 200, "1500": 400}
		sz[day] = map[string]float64{"1000": 140, "1130": 300, "1500": 560}
	}
	p := turnoverPace(sh, sz, at, prev)
	if p == nil || p.Time != "10:00" || p.Current != 300 || p.Previous != 240 || p.Estimate == nil || *p.Estimate != 1200 {
		t.Fatal(p)
	}
	if turnoverPace(sh, sz, at.Add(4*time.Minute), prev) != nil {
		t.Fatal("stale data")
	}
	sh[today]["1130"], sz[today]["1130"] = 220, 300
	delete(sz["2026-12-15"], "1500")
	lunch := turnoverPace(sh, sz, at.Add(2*time.Hour), prev)
	if lunch == nil || lunch.Time != "11:30" || lunch.Estimate != nil {
		t.Fatal(lunch)
	}
	delete(sh, prev)
	if turnoverPace(sh, sz, at, prev) != nil {
		t.Fatal("missing previous trading day")
	}
}

func TestTurnoverLive(t *testing.T) {
	previous := os.Getenv("TURNOVER_PREV_DAY")
	if previous == "" {
		t.Skip("live check")
	}
	p := FetchTurnoverPace(t.Context(), time.Now(), previous)
	if p == nil {
		t.Fatal("missing minute amounts")
	}
	t.Log(p)
}
