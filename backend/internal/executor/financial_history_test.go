package executor

import (
	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestAppendFinancialVersion(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := datasource.FundamentalQuote{AsOfDate: "2025-03-20", ReportPeriod: "2024-12-31", RawSummary: `{}`}
	db := s.OLAP.DB
	for i, expect := range []bool{true, false, true, false} {
		if i == 2 {
			q.RawSummary = `{"inventory":5}`
		}
		if i == 3 {
			q.AsOfDate = "2025-03-19"
		}
		got, err := appendFinancialVersion(ctx, db, 1, &q, time.Now())
		if err != nil || got != expect {
			t.Fatal(i, got, err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM fundamental_snapshot`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
