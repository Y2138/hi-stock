package executor

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestCollectionGapsNeverOverwriteSameNumberedAgent(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	now := time.Now()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES (901,'workbench_collect_daily'),(902,'data_market_catalog'),(903,'workbench_watch_daily')`,
		`INSERT INTO job_run(id,job_id,data_gaps) VALUES(901,903,'["original"]'),(902,903,'["original"]')`,
		`INSERT INTO data_job_run(id,job_id,job_code,target_date,status,created_at,updated_at) SELECT id,id,code,'2026-12-16','running','2026-12-16','2026-12-16' FROM job_definition WHERE id IN (901,902)`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := recordDailyCollection(ctx, s, 901, "2026-12-16", now, nil, nil, 0, 0, []dailyGap{{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := recordCatalogFetch(ctx, s, 902, map[string]any{"pipeline": "market_catalog_sync"}, 1, []catalogGap{{"fund", "conflict"}}, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run a JOIN data_job_run d ON d.id=a.id WHERE a.id IN (901,902) AND a.data_gaps='["original"]' AND json_array_length(d.data_gaps)=1`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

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

func TestCatalogKeepsExistingETFOnOTCConflict(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	now := time.Now()
	f := datasource.TickerIdentity{Code: "159999.SZ", Name: "测试ETF", Kind: "etf", AssetType: "fund-etf"}
	old, err := storeCatalogIdentities(ctx, s, map[string]datasource.TickerIdentity{f.Code: f}, now)
	if err != nil {
		t.Fatal(err)
	}
	f.Kind, f.AssetType = "fund", "fund-otc"
	input := map[string]datasource.TickerIdentity{f.Code: f, "600001.SH": {Code: "600001.SH", Name: "测试股票", Kind: "stock"}}
	var gaps []catalogGap
	ids, err := storeCatalogWithGaps(ctx, s, input, now, &gaps)
	if err != nil || len(ids) != 1 || ids["600001.SH"] == 0 || len(gaps) != 1 || gaps[0].Code != f.Code {
		t.Fatal(ids, gaps, err)
	}
	for _, db := range []*sql.DB{s.OLTP.Reader, s.OLAP.DB} {
		var kind string
		if err := db.QueryRowContext(ctx, `SELECT kind FROM market_instrument WHERE code=? AND id=?`, f.Code, old[f.Code]).Scan(&kind); err != nil || kind != "etf" {
			t.Fatal(kind, err)
		}
	}
	if _, err = storeCatalogIdentities(ctx, s, input, now); err == nil {
		t.Fatal("silent non-directory conflict")
	}
	reverse := f
	reverse.Code = "159998.SZ"
	if _, err = storeCatalogIdentities(ctx, s, map[string]datasource.TickerIdentity{reverse.Code: reverse}, now); err != nil {
		t.Fatal(err)
	}
	reverse.Kind, reverse.AssetType = "etf", "fund-etf"
	reverse.Name = "改名后的ETF"
	var reverseGaps []catalogGap
	if got, err := storeCatalogWithGaps(ctx, s, map[string]datasource.TickerIdentity{reverse.Code: reverse}, now, &reverseGaps); err != nil || len(got) != 0 || len(reverseGaps) != 1 {
		t.Fatal(got, reverseGaps, err)
	}
	var unchanged bool
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT name=? AND kind='fund' AND NOT EXISTS(SELECT 1 FROM market_instrument_alias WHERE instrument_id=i.id) FROM market_instrument i WHERE code=?`, f.Name, reverse.Code).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal(unchanged, err)
	}
	f.Kind, f.AssetType = "stock", "a-share"
	input[f.Code] = f
	if _, err = storeCatalogWithGaps(ctx, s, input, now, &gaps); err == nil {
		t.Fatal("stock conflict ignored")
	}
}

func TestWeeklyConceptRefreshPreservesFailedAndUnchanged(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	now := time.Now()
	day := now.In(marketTZ).Format(time.DateOnly)
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(101,'885001.TI','甲','board'),(102,'885002.TI','乙','board')`,
		`INSERT INTO market_board(instrument_id,board_type,source,active) VALUES(101,'concept','hithink',1),(102,'concept','hithink',1)`,
		`INSERT INTO data_job_run(id,job_id,job_code,status,created_at,updated_at) VALUES(101,1,'data_board_membership','running','2026-01-01','2026-01-01')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := `[{"thscode":"000001.SZ","name":"样本"},{"thscode":"834683.NQ","name":"非 A 股"}]`
		if r.URL.Query().Get("thscode") == "885002.TI" {
			items = `[{"thscode":"834683.NQ","name":"非 A 股"}]`
		}
		fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":%s}}`, now.UnixMilli(), items)
	}))
	defer server.Close()
	client := datasource.NewHithinkClient(server.URL, "fixture")
	for range 2 {
		if _, err := syncConceptMemberships(ctx, s, client, 101, day); err != nil {
			t.Fatal(err)
		}
	}
	var count, gaps int
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT (SELECT sum(member_count) FROM market_concept_snapshot),json_array_length(data_gaps) FROM data_job_run WHERE id=101`).Scan(&count, &gaps); err != nil || count != 1 || gaps != 1 {
		t.Fatal(count, gaps, err)
	}
	due, err := dueSectorMemberships(ctx, s, time.Now())
	if err != nil || len(due) != 1 || due[0].code != "885002.TI" {
		t.Fatal(due, err)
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
