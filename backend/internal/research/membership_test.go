package research

import (
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestIndustrySnapshot(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	oltp := func(q string) {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	olap := func(q string) {
		if _, err := s.OLAP.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	oltp(`INSERT INTO market_instrument(id,code,kind) VALUES(1,'881146.TI','board');INSERT INTO market_board(instrument_id,board_type,source,created_at) VALUES(1,'industry','hithink','2025-01-01T00:00:00Z');INSERT INTO market_fetch_run(id,scope,channel,rows_written,finished_at) VALUES(8,'{"board_code":"881146.TI","effective_date":"2025-01-02","pipeline":"board_membership_sync"}','hithink',1,'2025-01-02T01:00:00Z'),(9,'{"board_code":"881146.TI","effective_date":"2025-01-03","pipeline":"board_membership_sync"}','hithink',1,'2025-01-03T01:00:00Z')`)
	olap(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'881146.TI','board','2025-01-01'),(2,'600000.SH','stock','2025-01-01'),(3,'600001.SH','stock','2025-01-01');INSERT INTO market_board_membership VALUES(1,2,'2025-01-02','2025-01-03',8,9,'2025-01-02T00:50:00Z'),(1,3,'2025-01-03',NULL,9,NULL,'2025-01-03T00:58:00Z')`)
	check := func(hour int, want, status string) {
		t.Helper()
		day := "2025-01-03"
		m, e := IndustrySnapshot(ctx, s, "881146.TI", day, marketDay(day).Add(time.Duration(hour)*time.Hour))
		if e != nil || m.Status != status || want != "" && (len(m.Members) != 1 || m.Members[0] != want) || want == "" && len(m.Members) > 0 {
			t.Fatal(m, e)
		}
	}
	check(8, "600000.SH", "last_observed")
	check(10, "600001.SH", "last_observed")
	oltp(`INSERT INTO market_fetch_run(id,scope,channel,rows_written,finished_at) SELECT 10,scope,channel,rows_written,finished_at FROM market_fetch_run WHERE id=9`)
	check(10, "", "batch_conflict")
	oltp(`DELETE FROM market_fetch_run WHERE id=10`)
	olap(`UPDATE market_instrument SET updated_at='2025-01-04' WHERE id=3`)
	check(10, "", "incomplete_snapshot")
	oltp(`UPDATE market_board SET updated_at='2025-01-04T00:00:00Z'`)
	check(10, "", "identity_unverified")
}
