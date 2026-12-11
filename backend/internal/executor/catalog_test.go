package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestCatalogIdentityAndMembership(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	if _, err = s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,name,kind) VALUES (100,'881001.TI','板块','board')`); err != nil {
		t.Fatal(err)
	}
	board := datasource.TickerIdentity{Code: "881001.TI", Name: "板块", Kind: "board", Ticker: "881001"}
	ids, err := storeCatalogIdentities(ctx, s, map[string]datasource.TickerIdentity{board.Code: board}, now)
	if err != nil {
		t.Fatal(err)
	}
	if ids[board.Code] != 100 {
		t.Fatal(ids)
	}
	a := datasource.BoardMember{Code: "000001.SZ", Ticker: "000001", Name: "甲"}
	b := datasource.BoardMember{Code: "000002.SZ", Ticker: "000002", Name: "乙"}
	apply := func(date string, members []datasource.BoardMember, wantOpen, wantClose int) {
		t.Helper()
		for i := range members {
			members[i].SourceUpdatedAt = date + "T00:00:00Z"
		}
		o, c, err := storeBoardMembership(ctx, s, 1, 100, board.Code, date, members, now)
		if err != nil || o != wantOpen || c != wantClose {
			t.Fatalf("%s: %d/%d %v", date, o, c, err)
		}
	}
	apply("2026-12-01", []datasource.BoardMember{a, b}, 2, 0)
	apply("2026-12-02", []datasource.BoardMember{a}, 0, 1)
	apply("2026-12-02", []datasource.BoardMember{a}, 0, 0)
	if _, _, err := storeBoardMembership(ctx, s, 1, 100, board.Code, "2026-12-03", nil, now); err == nil {
		t.Fatal("empty snapshot accepted")
	}
	if _, _, err := storeBoardMembership(ctx, s, 1, 100, board.Code, "2026-12-01", []datasource.BoardMember{a}, now); err == nil {
		t.Fatal("historical overwrite accepted")
	}
	b.Name = "乙新"
	apply("2026-12-03", []datasource.BoardMember{a, b}, 1, 0)
	var n int
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT count(*) FROM market_board_membership WHERE board_instrument_id=100 AND effective_from<=DATE '2026-12-02' AND (effective_to IS NULL OR effective_to>DATE '2026-12-02')`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("PIT count=%d err=%v", n, err)
	}
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM market_instrument_alias WHERE alias='乙'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("alias=%d err=%v", n, err)
	}
	var sid, did int64
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE code=?`, b.Code).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE code=?`, b.Code).Scan(&did); err != nil || sid != did {
		t.Fatalf("id: %d/%d err=%v", sid, did, err)
	}
}

func TestCatalogIncompleteDirectory(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_instrument(id,code,name,kind,lifecycle_status) VALUES (5,'000005.SZ','已有','stock','active')`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/a-share-index/catalog/ths-index-list" {
			fmt.Fprint(w, `{"code":0,"data":{"timestamp":1786000000000,"item":[]}}`)
			return
		}
		t.Errorf("unexpected URL %s", r.URL.Path)
	}))
	defer server.Close()
	if _, err := syncMarketCatalog(ctx, s, datasource.NewHithinkClient(server.URL, "test"), 1, time.Now()); err == nil {
		t.Fatal("empty catalog accepted")
	}
	var state string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT lifecycle_status FROM market_instrument WHERE id=5`).Scan(&state); err != nil || state != "active" {
		t.Fatalf("existing status=%s err=%v", state, err)
	}
}
