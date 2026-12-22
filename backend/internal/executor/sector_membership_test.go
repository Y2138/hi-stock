package executor

import (
	"context"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestSectorMembershipRefresh(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	day := now.In(marketTZ).Format(time.DateOnly)
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO market_instrument(id,code,name,kind) VALUES(1,'885001.TI','概念','board'),(2,'881001.TI','行业','board')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO market_board(instrument_id,board_type,source,active) VALUES(1,'concept','hithink',1),(2,'industry','hithink',1)`); err != nil {
		t.Fatal(err)
	}
	due := func(n int) []dueMembership {
		t.Helper()
		b, err := dueSectorMemberships(ctx, s, time.Now())
		if err != nil || len(b) != n {
			t.Fatalf("due=%+v, err=%v", b, err)
		}
		return b
	}
	due(2)
	ts := now.UTC().Format(time.RFC3339Nano)
	if _, err = s.OLTP.Exec(ctx, `INSERT INTO data_job_run(id,job_id,job_code,status,created_at,updated_at) VALUES(11,1,'data_board_membership','success',?,?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err = recordCatalogFetch(ctx, s, 11, map[string]any{"board_code": "881001.TI", "pipeline": "board_membership_sync"}, 2, nil, ts); err != nil {
		t.Fatal(err)
	}
	b := due(1)[0]
	members := []datasource.BoardMember{{Code: "000001.SZ", Name: "甲", Ticker: "000001", SourceUpdatedAt: ts}, {Code: "000002.SZ", Name: "乙", Ticker: "000002", SourceUpdatedAt: ts}}
	if err := saveSectorConcept(ctx, s, b, day, members); err != nil {
		t.Fatal(err)
	}
	b = due(1)[0]
	if b.snapshot == 0 {
		t.Fatal("missing snapshot")
	}
	if err := saveSectorConcept(ctx, s, b, day, members); err != nil {
		t.Fatal(err)
	}
	if due(1)[0].snapshot != b.snapshot {
		t.Fatal("unchanged list should reuse version")
	}
	if _, err = s.OLTP.Exec(ctx, `CREATE TRIGGER reject_publication BEFORE INSERT ON market_concept_snapshot BEGIN SELECT raise(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := saveSectorConcept(ctx, s, b, day, members[:1]); err == nil || due(1)[0].snapshot != b.snapshot {
		t.Fatal("failed publication replaced previous snapshot")
	}
	if _, err = s.OLTP.Exec(ctx, `DROP TRIGGER reject_publication`); err != nil {
		t.Fatal(err)
	}
	if err := saveSectorConcept(ctx, s, b, day, members[:1]); err != nil {
		t.Fatal(err)
	}
	if due(1)[0].snapshot == b.snapshot {
		t.Fatal("changed list needs a new version")
	}
	var count int
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT count(*) FROM market_concept_snapshot_member WHERE snapshot_id=?`, due(1)[0].snapshot).Scan(&count); err != nil || count != 1 {
		t.Fatalf("incomplete batch reused after retry: %d %v", count, err)
	}
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT count(*) FROM market_concept_snapshot_member WHERE snapshot_id=?`, b.snapshot).Scan(&count); err != nil || count != 2 {
		t.Fatalf("old snapshot changed: %d %v", count, err)
	}
	scope := map[string]any{"board_code": b.code, "pipeline": "sector_membership_verified"}
	if _, err = recordCatalogFetch(ctx, s, 0, scope, 0, []catalogGap{{b.code, "失败"}}, ts); err != nil {
		t.Fatal(err)
	}
	due(1)
	if _, err = recordCatalogFetch(ctx, s, 0, scope, 1, nil, ts); err != nil {
		t.Fatal(err)
	}
	due(0)
	if stale, err := dueSectorMemberships(ctx, s, time.Now().Add(8*24*time.Hour)); err != nil || len(stale) != 2 {
		t.Fatalf("TTL: %+v %v", stale, err)
	}
	if !sectorMembershipMu.TryLock() {
		t.Fatal("lock busy")
	}
	defer sectorMembershipMu.Unlock()
	if len(refreshSectorMembership(ctx, s, day)) == 0 {
		t.Fatal("no warning on concurrent refresh")
	}
}
