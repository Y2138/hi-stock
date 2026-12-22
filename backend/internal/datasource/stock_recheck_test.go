package datasource

import (
	"testing"
	"time"
)

func TestFreshStockRecheck(t *testing.T) {
	for _, tc := range []struct {
		now, quote string
		want       bool
	}{
		{"09:30:00", "09:29:59", false}, {"10:30:00", "10:27:00", true}, {"10:30:00", "10:26:59", false},
		{"12:30:00", "11:30:00", true}, {"12:30:00", "11:29:59", false}, {"12:30:00", "12:30:00", false},
		{"13:00:00", "11:30:00", false}, {"13:00:00", "12:59:59", false}, {"13:00:00", "13:00:01", false},
		{"14:07:00", "14:06:59", true}, {"15:00:00", "14:59:59", false},
	} {
		now, _ := time.Parse(time.RFC3339, "2026-12-14T"+tc.now+"+08:00")
		if FreshStockRecheck("2026-12-14T"+tc.quote+"+08:00", now.UTC()) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}
