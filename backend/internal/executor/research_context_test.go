package executor

import (
	"testing"
	"time"
)

func TestResearchContext(t *testing.T) {
	day := time.Date(2026, 12, 11, 0, 0, 0, 0, marketTZ)
	for _, tc := range []struct {
		phase              string
		offset, quote, cut int
		valid              bool
	}{
		{"preopen", 3, 900, 3*1440 + 545, true}, {"preopen", 3, 900, 3*1440 + 571, false},
		{"intraday", 0, 569, 569, false}, {"intraday", 0, 570, 571, true}, {"intraday", 0, 690, 750, true}, {"intraday", 0, 689, 750, false}, {"intraday", 0, 690, 780, false}, {"intraday", 0, 780, 781, true}, {"intraday", 0, 899, 900, false},
		{"postclose", 3, 900, 1020, true}, {"postclose", 0, 899, 1020, false}, {"postclose", 0, 900, 899, false},
	} {
		c := researchContext{"research.v1", tc.phase, day.Format(time.DateOnly), day.AddDate(0, 0, tc.offset).Format(time.DateOnly), day.Add(time.Duration(tc.quote) * time.Minute), day.Add(time.Duration(tc.cut) * time.Minute), day.AddDate(0, 0, 4)}
		if (c.validate() == nil) != tc.valid {
			t.Errorf("%+v", tc)
		}
	}
	if (researchContext{}).validate() == nil {
		t.Fatal("unknown context accepted")
	}
}
