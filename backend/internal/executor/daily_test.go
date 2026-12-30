package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

type dailyTestTransport func(*http.Request) (*http.Response, error)

func (f dailyTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDailyCollectionFixtures(t *testing.T) {
	ctx := context.Background()
	s, e := storage.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	sqlite := func(q string, a ...any) {
		t.Helper()
		if _, e := s.OLTP.Exec(ctx, q, a...); e != nil {
			t.Fatal(e)
		}
	}
	duck := func(q string, a ...any) {
		t.Helper()
		if _, e := s.OLAP.DB.ExecContext(ctx, q, a...); e != nil {
			t.Fatal(e)
		}
	}
	scalar := func(q string, want int) {
		t.Helper()
		var got int
		if e := s.OLAP.DB.QueryRowContext(ctx, q).Scan(&got); e != nil || got != want {
			t.Fatalf("%s: %d want %d (%v)", q, got, want, e)
		}
	}
	for i, code := range append(append([]string{}, dailyIndices...), "600001.SH", "881001.TI", "510300.SH", "600002.SH") {
		kind := "index"
		switch code {
		case "600001.SH", "600002.SH":
			kind = "stock"
		case "881001.TI":
			kind = "board"
		case "510300.SH":
			kind = "etf"
		}
		id := i + 1
		sqlite(`INSERT INTO market_instrument(id,code,name,kind,lifecycle_status) VALUES (?,?,?,?,'active')`, id, code, code, kind)
		if code == "600002.SH" {
			id = 99
		} // deliberate cross-engine identity mismatch
		duck(`INSERT INTO market_instrument(id,code,name,kind) VALUES (?,?,?,?)`, id, code, code, kind)
	}
	sqlite(`INSERT INTO market_board(instrument_id,board_type,active) VALUES (10,'concept',1)`)
	sqlite(`INSERT INTO workbench_watch_item(instrument_code,active,daily_enabled) VALUES ('600001.SH',1,1),('510300.SH',1,1)`)
	sqlite(`INSERT INTO market_trading_day(trade_date,is_open) VALUES ('2026-12-06',0),('2026-12-07',1),('2026-12-08',1)`)
	duck(`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,adjustment,fetched_at,open_raw,high_raw,low_raw,close_raw)
 VALUES (9,'day','2026-12-08','2026-12-08T07:00:00Z',8,9,7,8,'forward','2026-12-08T09:00:00Z',11,NULL,NULL,11)`)
	now := time.Date(2026, 12, 8, 18, 0, 0, 0, dailyShanghai)
	snapshots, history, minute := 0, 0, 0
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		items := []map[string]any{}
		switch {
		case strings.HasSuffix(r.URL.Path, "/snapshot"):
			snapshots++
			for _, code := range strings.Split(q.Get("thscodes"), ",") {
				if code == "510300.SH" || code == "600002.SH" {
					t.Errorf("out of scope %s", code)
				}
				items = append(items, map[string]any{"thscode": code, "open_price": 10, "high_price": 12, "low_price": 9, "last_price": 11, "prev_price": 9})
			}
		case strings.HasSuffix(r.URL.Path, "/historical"):
			history++
			start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
			px := 10
			if strings.HasPrefix(r.URL.Path, "/api/a-share/") {
				if q.Get("thscode") != "600001.SH" {
					t.Errorf("out of scope route %s", r.URL)
				}
				switch q.Get("adjust") {
				case "none":
					px = 15
				case "forward":
					px = 5
				default:
					t.Errorf("bad basis %s", r.URL)
				}
			} else if q.Has("adjust") {
				t.Errorf("index uses stock adjustment: %s", r.URL)
			}
			for _, ms := range []int64{start - 86400000, start, start + 86400000} {
				items = append(items, map[string]any{"date_ms": ms, "open_price": px, "high_price": px + 1, "low_price": px - 1, "close_price": px, "prev_price": px - 2})
			}
		default:
			t.Errorf("unexpected path %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"timestamp": now.Add(-time.Hour).UnixMilli(), "item": items}})
	}))
	defer vendor.Close()
	client := datasource.NewHithinkClient(vendor.URL, "unused-fixture-key")
	client.MinInterval = 0
	sina := &http.Client{Transport: dailyTestTransport(func(r *http.Request) (*http.Response, error) {
		minute++
		if r.URL.Query().Get("symbol") == "sh510300" {
			t.Error("ETF must not be collected")
		}
		rows := []map[string]string{}
		for _, day := range []string{"2026-12-06", "2026-12-07", "2026-12-08", "2026-12-09"} {
			for _, slot := range append(append([]string{}, dailySlots[:7]...), "12:00", "10:00") {
				rows = append(rows, map[string]string{"day": day + " " + slot + ":00", "open": "8", "high": "10", "low": "7", "close": "9", "volume": "42"})
			}
		}
		raw, _ := json.Marshal(rows)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("json=(" + string(raw) + ");"))}, nil
	})}
	run := func(day string, at time.Time, simulation bool) (string, error) {
		return collectDaily(ctx, s, 7, map[string]any{"target_date": day, "simulation": simulation}, at, client, sina)
	}
	if _, e := run("2026-12-08", now, true); e == nil {
		t.Fatal("simulation accepted")
	}
	if _, e := run("2026-12-08", now.Add(-4*time.Hour), false); e == nil {
		t.Fatal("intraday accepted")
	}
	if _, e := run("2026-12-05", now, false); e == nil {
		t.Fatal("unknown calendar accepted")
	}
	if _, e := run("2026-12-09", now, false); e == nil {
		t.Fatal("future accepted")
	}
	if _, e := run("2026-12-06", now, false); e != nil {
		t.Fatal(e)
	}
	if snapshots+history+minute != 0 {
		t.Fatal("network called during gate")
	}
	var n int
	if e := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM market_fetch_run`).Scan(&n); e != nil || n != 0 {
		t.Fatalf("gate wrote %d: %v", n, e)
	}
	if report, e := run("2026-12-08", now, false); e == nil || !strings.Contains(report, "五指数 5/5，沪深个股 1/2") {
		t.Fatalf("report=%s err=%v", report, e)
	}
	if snapshots != 2 || history != 0 || minute != 9 {
		t.Fatalf("current request counts %d/%d/%d", snapshots, history, minute)
	}
	scalar(`SELECT count(*) FROM market_bar WHERE instrument_id=9 AND freq='day' AND close=8 AND open_raw=11 AND high_raw=12 AND close_raw=11`, 1)
	scalar(`SELECT count(*) FROM market_bar WHERE freq='day' AND close=11 AND adjustment='none' AND instrument_id IN (1,2,3,4,5,6,7,8,10)`, 9)
	scalar(`SELECT count(*) FROM market_bar WHERE freq='30m'`, 63)
	readiness := func(scope string, want bool, count int) {
		t.Helper()
		var ready bool
		var got, run int
		err := s.OLTP.Reader.QueryRow(`SELECT ready,ready_count,source_run_id FROM data_readiness WHERE target_date='2026-12-08' AND scope=?`, scope).Scan(&ready, &got, &run)
		if err != nil || ready != want || got != count || run != 7 {
			t.Fatalf("%s %v/%d/%d: %v", scope, ready, got, run, err)
		}
	}
	readiness("facts", true, 5)
	readiness("sector_coverage", false, 1)
	var gaps string
	if e := s.OLTP.Reader.QueryRow(`SELECT gaps FROM market_fetch_run ORDER BY id DESC LIMIT 1`).Scan(&gaps); e != nil || !strings.Contains(gaps, `"missing":["15:00"]`) || !strings.Contains(gaps, "600002.SH") {
		t.Fatalf("gaps %s: %v", gaps, e)
	}
	_, _ = run("2026-12-08", now, false)
	if snapshots != 2 || history != 0 {
		t.Fatal("complete daily prices were fetched again")
	}
	scalar(`SELECT count(*) FROM market_bar WHERE freq='30m'`, 63)
	if report, e := run("2026-12-07", now, false); e == nil || !strings.Contains(report, "五指数 5/5") {
		t.Fatalf("historical report=%s err=%v", report, e)
	}
	if snapshots != 2 || history != 11 {
		t.Fatalf("historical request counts %d/%d", snapshots, history)
	}
	scalar(`SELECT count(*) FROM market_bar WHERE instrument_id=9 AND freq='day' AND bar_date='2026-12-07' AND close=5 AND close_raw=15 AND prev_close=13 AND adjustment='forward'`, 1)
	scalar(`SELECT count(*) FROM market_bar WHERE bar_date NOT IN ('2026-12-07','2026-12-08')`, 0)
	scalar(`SELECT count(*) FROM market_bar WHERE instrument_id IN (11,12,99)`, 0)
}

func TestDailyScopeExcludesLegacyPool(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, stmt := range []string{
		`INSERT INTO market_instrument(id,code,name,kind,lifecycle_status) VALUES (1,'600001.SH','自选股','stock','active'),(2,'600003.SH','旧关注池股','stock','active')`,
		`INSERT INTO workbench_watch_item(instrument_code,active,daily_enabled) VALUES ('600001.SH',1,1)`,
		`INSERT INTO workbench_pool_entry(pool,instrument_code,status) VALUES ('attention','600003.SH','active')`,
	} {
		if _, err := s.OLTP.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	scope, err := dailyScope(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, item := range scope {
		found[item.code] = item.minute
	}
	if !found["600001.SH"] {
		t.Fatalf("expected active watch item in minute scope, got %+v", scope)
	}
	if found["600003.SH"] {
		t.Fatalf("legacy active pool entry must not enter minute scope, got %+v", scope)
	}
}
