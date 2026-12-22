package executor

import (
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestDisclosureVersionsAndReadiness(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	day := "2026-10-30"
	item := datasource.Disclosure{Code: "600001.SH", Day: day, ID: "1", Title: "三季报", URL: "https://example.org/1.pdf", Kind: "report", Period: "2026-09-30"}
	save := func(want int64, err error) {
		t.Helper()
		r, e := recordDisclosures(ctx, s, day, time.Now(), []datasource.Disclosure{item}, 1, err)
		if e != nil || r["rows_written"] != want || (r["status"] == "failed") != (err != nil) {
			t.Fatal(r, e)
		}
	}
	save(0, errors.New("incomplete"))
	save(1, nil)
	save(0, nil)
	item.Title = "三季报（修订后）"
	save(1, nil)
	check := func(n int) {
		t.Helper()
		p, e := MatchDisclosures(ctx, s, day, []string{item.Code}, map[string]any{"fetch_run_id": 33})
		if e != nil || len(p) != n {
			t.Fatal(p, e)
		}
	}
	if _, e := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(81,'600001.SH','stock'); INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,source,raw_summary) VALUES(1,81,'2026-09-30','2026-10-29','hithink','{"disclosure_date_basis":"reported","deducted_parent_profit":0}')`); e != nil {
		t.Fatal(e)
	}
	check(2)
	if _, e := s.OLAP.DB.Exec(`UPDATE fundamental_snapshot SET as_of_date='2026-10-30' WHERE id=1`); e != nil {
		t.Fatal(e)
	}
	check(0)
	check(0)
}
