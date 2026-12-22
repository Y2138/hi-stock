package datasource

import (
	"context"
	"time"
)

// FetchStockRecheck bypasses analysis snapshots; keep the original supplier timestamp.
func (c *HithinkClient) FetchStockRecheck(ctx context.Context, codes []string, now time.Time) (map[string]BarRecord, error) {
	return c.fetchStrictSnapshot(ctx, codes, true, now.In(shanghaiLoc).Format(time.DateOnly), now, false)
}

// FreshStockRecheck is checked again at write time, including lunch/session boundaries.
func FreshStockRecheck(stamp string, now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || at.After(now) {
		return false
	}
	now = now.In(shanghaiLoc)
	open := time.Date(now.Year(), now.Month(), now.Day(), 9, 30, 0, 0, shanghaiLoc)
	lunch := open.Add(2 * time.Hour)
	resume := lunch.Add(90 * time.Minute)
	switch {
	case now.Before(open), !now.Before(resume.Add(2 * time.Hour)):
		return false
	case now.Before(lunch):
		return !at.Before(open) && now.Sub(at) <= 3*time.Minute
	case now.Before(resume):
		return at.Truncate(time.Second).Equal(lunch)
	default:
		return !at.Before(resume) && now.Sub(at) <= 3*time.Minute
	}
}
