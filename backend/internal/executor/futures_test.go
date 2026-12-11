package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestFuturesDailyFixtures(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const target = "2026-12-07"
	date := time.Date(2026, 12, 7, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if _, err := store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_futures_contract_exclusion (code) VALUES (' cu2702.shfe ')`); err != nil {
		t.Fatal(err)
	}
	var currentCalls, receiptCalls, price atomic.Int64
	price.Store(105)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var item string
		q := r.URL.Query()
		if r.Header.Get("X-api-key") != "fixture-key" {
			t.Error("Fuyao header missing")
		}
		switch r.URL.Path {
		case "/api/futures/contracts/list":
			if q.Get("limit") != "1000" || q.Get("offset") != "0" {
				t.Errorf("pagination = %s", q.Encode())
			}
			item = `[{"thscode":"CU2701.SHFE","variety_code":"CU","last_trade_date":"2027-01-15"},
				{"thscode":"CU2702.SHFE","variety_code":"CU"},{"thscode":"CU2611.SHFE","variety_code":"CU","end_date":"2026-11-30"},
				{"thscode":"CU9999.SHFE","variety_code":"CU"}]`
		case "/api/futures/varieties/list":
			item = `[{"variety_code":"CU","exchange_code":"SHFE","contract_multiplier":"5","tick_size":10}]`
		case "/api/futures/contracts/main-list":
			currentCalls.Add(1)
			item = `[{"thscode":"CU2701.SHFE"}]`
		case "/api/futures/contracts/main-continuous-list":
			item = `[{"thscode":"CUZL.SHFE"}]`
		case "/api/futures/prices/daily":
			if code := q.Get("thscode"); code != "CU2701.SHFE" && code != "CUZL.SHFE" {
				t.Errorf("unexpected price request: %s", code)
			}
			if q.Get("start") != strconv.FormatInt(date.AddDate(0, 0, -7).UnixMilli(), 10) || q.Get("end") != strconv.FormatInt(date.AddDate(0, 0, 1).UnixMilli()-1, 10) {
				t.Errorf("price lookback = %s", q.Encode())
			}
			item = fmt.Sprintf(`[{"timestamp":%d,"open_price":1,"high_price":2,"low_price":1,"close_price":1},
				{"timestamp":"%d","open_price":100,"high_price":"120","low_price":90,"close_price":%d,"open_interest":"18"}]`,
				date.AddDate(0, 0, -1).UnixMilli(), date.UnixMilli(), price.Load())
		case "/api/futures/warehouse-receipts/historical":
			receiptCalls.Add(1)
			if q.Get("thscode") != "CU2701.SHFE" || q.Get("start_date") != target || q.Get("end_date") != target {
				t.Errorf("receipt query = %s", q.Encode())
			}
			item = `[{"date":"2026-12-06","amount":9999},{"date":"2026-12-07","amount":"42","amount_change":-1}]`
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"item":%s}}`, item)
	}))
	t.Cleanup(server.Close)
	client := datasource.NewHithinkClient(server.URL, "fixture-key")
	client.MinInterval = 0
	load := func(context.Context, *storage.Store) (*datasource.HithinkClient, error) { return client, nil }
	checkRun := func(now time.Time) {
		t.Helper()
		md, err := newFuturesDailyHandler(store, load, func() time.Time { return now })(ctx, 1, map[string]any{"target_date": target})
		if err == nil || !strings.Contains(err.Error(), "1/13") || !strings.Contains(md, "| CU | 1/1 | 已覆盖 | ok | 1 |") {
			t.Fatalf("expected partial execution, got %v:\n%s", err, md)
		}
	}
	checkRun(date)
	price.Store(107)
	checkRun(date)
	price.Store(109)
	checkRun(date.AddDate(0, 0, 1))
	if currentCalls.Load() != 2 || receiptCalls.Load() != 2 {
		t.Fatalf("historical dispatch called current or reused receipt endpoint: %d %d", currentCalls.Load(), receiptCalls.Load())
	}
	var count, matches int
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE close=107 AND bar_date=DATE '2026-12-07' AND channel='hithink_futures') FROM market_bar`).Scan(&count, &matches); err != nil || count != 2 || matches != 2 {
		t.Fatalf("bars count=%d matches=%d err=%v", count, matches, err)
	}
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT count(*) FROM market_futures_daily_detail WHERE settlement IS NULL AND open_interest=18`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("details count=%d err=%v", count, err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM market_futures_roll r JOIN market_instrument c ON c.id=r.continuous_instrument_id
		JOIN market_instrument u ON u.id=r.underlying_instrument_id WHERE r.trade_date=? AND c.code='CUZL.SHFE' AND u.code='CU2701.SHFE'`, target).Scan(&count); err != nil || count != 1 {
		t.Fatalf("roll count=%d err=%v", count, err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM futures_receipt_observation WHERE product_code='CU' AND report_date=? AND amount=42 AND unit IS NULL`, target).Scan(&count); err != nil || count != 1 {
		t.Fatalf("receipts count=%d err=%v", count, err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM futures_sync_coverage WHERE target_date=?`, target).Scan(&count); err != nil || count != 6*len(futuresProducts) {
		t.Fatalf("coverage count=%d err=%v", count, err)
	}
}
