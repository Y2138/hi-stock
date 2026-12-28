package research

import (
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCompareIntradayRetainsFailedAttempts(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	firstDay, nextDay := "2026-01-05", "2026-01-06"
	type attempt struct {
		id    int64
		day   string
		first bool
	}
	want := []attempt{{3, firstDay, true}, {7, firstDay, false}, {11, nextDay, true}}
	for _, a := range want {
		finished := marketDay(a.day).Add(10 * time.Hour)
		if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,target_date,scope_key,session_phase,formal,side_effect_policy,trigger_kind,finished_at) VALUES(?,'failed',?,'market_shadow','intraday',0,'none','manual',?)`, a.id, a.day, finished.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,target_date,scope_key,session_phase,formal,side_effect_policy,trigger_kind) VALUES(1,'failed','2026-01-05','other_shadow','intraday',0,'none','manual'),(2,'failed','2026-01-05','market_shadow','postclose',0,'none','manual'),(4,'failed','2026-01-05','market_shadow','intraday',1,'none','manual')`); err != nil {
		t.Fatal(err)
	}
	report, err := CompareIntraday(ctx, s, marketDay(nextDay).Add(17*time.Hour))
	if err != nil || report.Attempts != 3 || len(report.Items) != 3 || report.Days != 2 || report.Eligible != 0 {
		t.Fatal(report, err)
	}
	for i, x := range report.Items {
		if x.RunID != want[i].id || x.First != want[i].first || x.Eligible || x.Status != "failed" || x.Actual != nil {
			t.Fatal(x)
		}
	}
}
