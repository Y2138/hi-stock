package executor

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestMarketStructureFixture(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const date = "2025-01-02"
	stamp := time.Date(2025, 1, 2, 7, 0, 0, 0, time.UTC).UnixMilli()
	wantDay := time.Date(2025, 1, 1, 16, 0, 0, 0, time.UTC).UnixMilli()
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		var body string
		switch req.URL.Path {
		case "/api/a-share/special-data/limit-up-pool":
			if q.Get("date_ms") != fmt.Sprint(wantDay) || q.Get("size") != "200" {
				t.Errorf("wrong limit pool query: %v", q)
			}
			if q.Get("page") == "1" {
				body = `"pagination":{"page":1,"pages":2,"total":2},"item":[{"thscode":"000001.SZ","name":"Fixture stock","last_price":"11.50","continue_day_cnt":2,"is_st":false,"limit_up_time":"09:31","internal":"not persisted"}]`
			} else if phase.Load() == 1 {
				fmt.Fprint(w, `{"code":23,"message":"sensitive provider diagnostic","data":{"item":[]}}`)
				return
			} else {
				body = `"pagination":{"page":2,"pages":2,"total":2},"item":[{"thscode":"000002.SZ","is_st":true}]`
			}
		case "/api/a-share/special-data/limit-down-pool":
			body = `"pagination":{"page":1,"pages":0,"total":0},"item":[]`
		case "/api/a-share/special-data/limit-break-pool":
			body = `"pagination":{"page":1,"pages":1,"total":1},"item":[{"thscode":"000001.SZ","open_times":3}]`
			if phase.Load() == 1 {
				fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,%s}}`, stamp-86400000, body)
				return
			}
		case "/api/a-share/special-data/limit-up-ladder":
			body = `"window":{"date_list":["20250102","20241231"]},"item":[{"date":"20250102","boards":{"two_board":[{"code":"000001.SZ","board_num":2}]}}]`
		case "/api/a-share/special-data/dragon-tiger-list":
			if q.Get("date") != date {
				t.Errorf("wrong dragon tiger query: %v", q)
			}
			body = fmt.Sprintf(`"board_type":%q,"trade_date":%q,`, q.Get("board_type"), q.Get("date"))
			if q.Get("board_type") == "hot_money" {
				body += `"stock_items":[],"hot_money_items":[{"name":"Fixture group","rows":[{"buying":"123","hot_money_item_net_value":0,"extra":"not persisted"}]}]`
			} else {
				body += `"stock_items":[{"thscode":"000001.SZ","buy_value":100,"range_days":3,"net_value":50}],"hot_money_items":[]`
			}
		default:
			t.Errorf("unexpected path: %s", req.URL.Path)
			http.NotFound(w, req)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,%s}}`, stamp, body)
	}))
	defer srv.Close()
	client := datasource.NewHithinkClient(srv.URL, "fixture-only")
	client.MinInterval, client.MaxRetries = 0, 0
	h := newMarketStructureHandler(store, func(context.Context, *storage.Store) (*datasource.HithinkClient, error) { return client, nil })
	input := map[string]any{"target_date": date}
	phase.Store(1)
	md, err := h(ctx, 123, input)
	if err == nil || !strings.Contains(err.Error(), "5/7") || !strings.Contains(md, "业务码 23") || strings.Contains(md, "sensitive provider diagnostic") {
		t.Fatalf("expected partial run with safe business-code gap: %v\n%s", err, md)
	}
	check := func(db *sql.DB, query string, want any) {
		t.Helper()
		var got any
		if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: got %v, want %v, err %v", query, got, want, err)
		}
	}
	oltp, olap := store.OLTP.Reader, store.OLAP.DB
	check(oltp, `SELECT count(*) FROM market_special_sync_run WHERE job_run_id=123 AND target_date='2025-01-02' AND finished_at IS NOT NULL`, 7)
	check(oltp, `SELECT status||':'||row_count||'/'||total_pages FROM market_special_sync_run WHERE dataset='limit_up'`, "partial:1/2")
	check(oltp, `SELECT status FROM market_special_sync_run WHERE dataset='limit_break'`, "failed")
	check(oltp, `SELECT status||':'||row_count FROM market_special_sync_run WHERE dataset='limit_down'`, "success:0")
	check(olap, `SELECT count(*) FROM market_limit_event`, 1)
	check(olap, `SELECT event_price FROM market_limit_event WHERE event_type='up'`, 11.5)
	check(olap, `SELECT count(*) FROM market_limit_event WHERE is_st=false AND first_event_time=TIMESTAMPTZ '2025-01-02 09:31:00+08:00' AND source_payload NOT LIKE '%internal%'`, 1)
	check(olap, `SELECT count(*) FROM market_dragon_tiger_entry WHERE instrument_id IS NULL AND buy_amount=123 AND net_amount=0 AND source_payload LIKE '%Fixture group%' AND source_payload NOT LIKE '%extra%'`, 1)
	check(oltp, `SELECT count(*) FROM market_limit_ladder_snapshot WHERE coverage_start='2024-12-31' AND coverage_end='2025-01-02' AND ladder LIKE '%two_board%'`, 1)

	phase.Store(2)
	for _, runID := range []int64{123, 124} {
		if md, err = h(ctx, runID, input); err != nil {
			t.Fatalf("fixture rerun %d: %v\n%s", runID, err, md)
		}
	}
	check(oltp, `SELECT count(*) FROM market_special_sync_run WHERE status='success'`, 14)
	check(oltp, `SELECT count(*) FROM market_limit_ladder_snapshot`, 1)
	check(olap, `SELECT count(*) FROM market_limit_event`, 3)
	check(olap, `SELECT count(*) FROM market_dragon_tiger_entry`, 3)
	check(olap, `SELECT count(DISTINCT instrument_id) FROM market_limit_event`, 2)
	check(olap, `SELECT instrument.code FROM market_limit_event event JOIN market_instrument instrument ON instrument.id=event.instrument_id WHERE event.event_type='break'`, "000001.SZ")
	if _, err := h(ctx, 125, map[string]any{"target_date": date, "simulation": true}); err == nil {
		t.Fatal("simulation unexpectedly allowed")
	}
	check(oltp, `SELECT count(*) FROM market_special_sync_run WHERE job_run_id=125`, 0)
}
