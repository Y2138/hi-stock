package executor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestResearchDataRefreshAndCutoff(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	day := "2026-12-16"
	start := time.Date(2026, 12, 16, 10, 15, 0, 0, marketTZ)
	now := start
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-16',true,'2026-12-15 00:00:00+00');INSERT INTO market_instrument(id,code,kind) VALUES(91,'300567.SZ','stock'),(92,'600001.SH','stock');INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,net_profit,source,created_at) VALUES(1,91,'2026-06-30','2026-08-27',11,'hithink','2026-12-15 00:00:00+00')`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if strings.Contains(r.URL.String(), "600001") {
			t.Error("unauthorized code")
		}
		if r.URL.Query().Get("thscodes") == "300567.SZ" {
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[{"thscode":"300567.SZ","pe_ttm":%d},{"thscode":"600001.SH","pe_ttm":999}]}}`, now.UnixMilli(), now.Hour())
			return
		}
		if r.URL.Query().Get("thscode") != "300567.SZ" {
			t.Error("wrong scope")
		}
		fmt.Fprintf(w, `{"code":0,"data":{"item":[{"period_end_ms":%d,"report_date_ms":%d,"net_profit":123}]}}`, time.Date(2026, 9, 30, 0, 0, 0, 0, marketTZ).UnixMilli(), time.Date(2026, 10, 25, 0, 0, 0, 0, marketTZ).UnixMilli())
	}))
	defer srv.Close()
	vendor := datasource.NewHithinkClient(srv.URL, "fixture")
	vendor.MinInterval = 0
	vendor.MaxRetries = 0
	minuteCalls := 0
	sina := &http.Client{Transport: dailyTestTransport(func(r *http.Request) (*http.Response, error) {
		minuteCalls++
		if r.URL.Query().Get("symbol") != "sz300567" {
			t.Error("wrong minute scope")
		}
		var bars []string
		for _, at := range append([]string{"10:00", "12:00"}, dailySlots...) {
			bars = append(bars, fmt.Sprintf(`{"day":"2026-12-16 %s:00","open":"10","close":"10","low":"9","high":"11"}`, at))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("[" + strings.Join(bars, ",") + "]"))}, nil
	})}
	targets := researchTargets([]manualTarget{{Code: "300567.SZ", AgentID: 1, Tools: []string{"market", "financial"}}, {Code: "300567.SZ", AgentID: 2, Tools: []string{"market", "valuation"}}, {Code: "600001.SH", AgentID: 3, Tools: []string{"valuation"}}, {Code: "600001.SH", Tools: []string{"market"}}})
	refresh := func(d string) {
		t.Helper()
		if gaps := ensureResearchData(ctx, s, d, targets, vendor, sina, func() time.Time { return now }); len(gaps) > 0 {
			t.Fatal(gaps)
		}
	}
	check := func(query string, want int) {
		t.Helper()
		var n int
		if err := s.OLAP.DB.QueryRow(query).Scan(&n); err != nil || n != want {
			t.Fatalf("%s got %d want %d err=%v", query, n, want, err)
		}
	}
	refresh("2026-12-15")
	if calls+minuteCalls != 0 {
		t.Fatal("history fetched")
	}
	refresh(day)
	refresh(day)
	check(`select count(*) from market_bar`, 0)
	check(`select count(*) from fundamental_snapshot`, 2)
	check(`select count(*) from valuation_snapshot`, 1)
	if calls != 4 || minuteCalls != 0 {
		t.Fatal(calls, minuteCalls)
	}
	now = now.Add(6 * time.Hour)
	refresh(day)
	refresh(day)
	if calls != 5 || minuteCalls != 1 {
		t.Fatal(calls, minuteCalls)
	}
	check(`select count(*) from market_bar where freq='30m' and fetched_at>=bar_time`, 8)
	check(`select count(*) from valuation_snapshot`, 2)
	check(`select count(*) from valuation_snapshot where pe_ttm=10 and created_at<'2026-12-16 07:00:00+00'`, 1)
	check(`select count(*) from valuation_snapshot where pe_ttm=16 and created_at>'2026-12-16 07:00:00+00'`, 1)
	check(`select count(*) from fundamental_snapshot where created_at<'2026-12-16 02:15:00+00' and net_profit=11`, 1)
	f := manualFrozen{Request: manualRequest{Day: day, Cutoff: start.Add(-time.Second)}, Stocks: map[string]manualStock{"300567.SZ": {Price: 10}}, Targets: []manualTarget{{Code: "300567.SZ", AgentID: 1, Tools: []string{"market", "financial"}}}}
	manualFinance(ctx, s, &f)
	if len(f.Targets[0].Gaps) != 1 || !strings.Contains(f.Targets[0].Gaps[0], "2026-06-30") || strings.Contains(marketJSONString(f.Targets[0].Finance), "2026-09-30") {
		t.Fatal(f.Targets)
	}
	f.StockCutoff = &now
	f.Targets[0].Gaps = nil
	manualFinance(ctx, s, &f)
	if len(f.Targets[0].Gaps) != 0 || !strings.Contains(marketJSONString(f.Targets[0].Finance), "2026-09-30") {
		t.Fatal(f.Targets)
	}
}

func TestResearchDataPermissionsAndMissingSource(t *testing.T) {
	s := maintenanceTestStore(t)
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-16',true,'2026-12-15 00:00:00+00');INSERT INTO market_instrument(id,code,kind) VALUES(91,'300567.SZ','stock'),(92,'600001.SH','stock')`); err != nil {
		t.Fatal(err)
	}
	items := []manualTarget{{Code: "300567.SZ", AgentID: 1, Tools: []string{"market", "financial"}}, {Code: "300567.SZ", AgentID: 2, Tools: []string{"market"}}, {Code: "600001.SH", AgentID: 3, Tools: []string{"market", "valuation"}}}
	gaps := ensureResearchData(t.Context(), s, "2026-12-16", researchTargets(items), nil, nil, func() time.Time { return time.Date(2026, 12, 16, 9, 50, 0, 0, marketTZ) })
	applyResearchGaps(items, gaps)
	if len(gaps) != 2 || len(items[0].Gaps) != 1 || !strings.Contains(items[0].Gaps[0], "财报") || len(items[1].Gaps) != 0 || len(items[2].Gaps) != 1 || !strings.Contains(items[2].Gaps[0], "估值") {
		t.Fatal(items)
	}
	w := WatchExecutors{store: s}
	for _, tool := range w.watchTools("2026-12-16", "300567.SZ", time.Now(), items[0].Tools) {
		if tool.Spec.Name == "read_watch_valuation" {
			t.Fatal("financial grant must not enable valuations")
		}
	}
}
