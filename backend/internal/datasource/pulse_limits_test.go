package datasource

import (
	"os"
	"strings"
	"testing"
)

func TestPulsePool(t *testing.T) {
	const valid = `{"rc":0,"data":{"qdate":20261218,"tc":1,"pool":[{"c":"600000","m":1,"lbc":2}]}}`
	for _, tt := range []struct {
		raw string
		ok  bool
	}{{valid, true}, {strings.Replace(valid, "20261218", "20261217", 1), false}, {strings.Replace(valid, `"tc":1`, `"tc":2`, 1), false}, {strings.Replace(valid, `"rc":0`, `"rc":1`, 1), false}} {
		p, err := decodePulsePool(strings.NewReader(tt.raw), "2026-12-18")
		if (err == nil) != tt.ok || tt.ok && p.Rows[0].Streak != 2 {
			t.Fatal(tt.raw, err)
		}
	}
}
func TestPulseLimitsLive(t *testing.T) {
	day := os.Getenv("PULSE_LIVE_DAY")
	if day == "" {
		t.Skip()
	}
	p := FetchPulseLimits(t.Context(), day)
	if p == nil {
		t.Fatal("行情池不可用")
	}
	t.Log(p.Counts, p.Streak, p.At)
}
