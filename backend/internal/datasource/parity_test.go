package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestHithinkRequestSchedulerPriorityAndAntiStarvation(t *testing.T) {
	sched := NewHithinkRequestScheduler(0)
	var mu sync.Mutex
	var order []string
	block := make(chan struct{})
	started := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = sched.Schedule(context.Background(), PriorityInteractive, func() error {
			close(started)
			<-block
			mu.Lock()
			order = append(order, "first")
			mu.Unlock()
			return nil
		})
	}()
	<-started

	// Queue 1 low-priority and 6 interactive items while first is running.
	wg.Add(7)
	go func() {
		defer wg.Done()
		_ = sched.Schedule(context.Background(), PriorityScheduledLow, func() error {
			mu.Lock()
			order = append(order, "low")
			mu.Unlock()
			return nil
		})
	}()
	for i := 0; i < 6; i++ {
		go func() {
			defer wg.Done()
			_ = sched.Schedule(context.Background(), PriorityInteractive, func() error {
				mu.Lock()
				order = append(order, "high")
				mu.Unlock()
				return nil
			})
		}()
	}
	// Wait until all 7 are queued.
	for {
		snap := sched.Snapshot()
		if snap.Queued[PriorityInteractive] == 6 && snap.Queued[PriorityScheduledLow] == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(block)
	wg.Wait()

	snap := sched.Snapshot()
	if snap.Completed != 8 || snap.Failed != 0 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	// Anti-starvation: after 5 consecutive high-priority items (first + 4), low must run before the remaining highs.
	lowIdx := -1
	for i, v := range order {
		if v == "low" {
			lowIdx = i
			break
		}
	}
	if lowIdx < 0 || lowIdx > 5 {
		t.Fatalf("expected low-priority item promoted by anti-starvation (idx <= 5), got order=%v", order)
	}
}

func TestMarketMutationLockerDomains(t *testing.T) {
	locker := NewMarketMutationLocker()
	unlockBar, err := locker.TryLock(WriteDomainBar)
	if err != nil {
		t.Fatalf("unexpected error locking bar: %v", err)
	}
	defer unlockBar()

	// Cross-domain lock succeeds concurrently.
	unlockFutures, err := locker.TryLock(WriteDomainFutures)
	if err != nil {
		t.Fatalf("unexpected error locking futures: %v", err)
	}
	defer unlockFutures()

	// Same-domain lock fails with MarketDatabaseBusyError.
	_, err = locker.TryLock(WriteDomainCatalog, WriteDomainBar)
	var busy *MarketDatabaseBusyError
	if !errors.As(err, &busy) || busy.Domain != WriteDomainBar {
		t.Fatalf("expected MarketDatabaseBusyError for bar, got %v", err)
	}
	// Failed multi-domain lock must not leak catalog lock.
	unlockCatalog, err := locker.TryLock(WriteDomainCatalog)
	if err != nil {
		t.Fatalf("catalog should remain unlocked after failed atomic multi-lock: %v", err)
	}
	unlockCatalog()
}

func TestComputeForwardAdjustmentAndOfficialPrevClose(t *testing.T) {
	events := []AdjustmentEvent{
		{ExDate: "2024-05-10", Dividend: 2.0, Bonus: 0.5, RightsRatio: 0, RightsPrice: 0},
		{ExDate: "2025-05-10", Dividend: 1.0, Bonus: 0, RightsRatio: 0, RightsPrice: 0},
	}
	raw := []OHLCPoint{
		{Date: "2024-05-09", Open: 10, High: 12, Low: 9, Close: 11},
		{Date: "2024-05-10", Open: 6, High: 7, Low: 5.5, Close: 6.5},
		{Date: "2025-05-10", Open: 8, High: 9, Low: 7.5, Close: 8.5},
	}
	adj := ComputeForwardOHLC(raw, events, "2025-05-10")
	// Anchor day equals raw price.
	if adj["2025-05-10"].Close != 8.5 {
		t.Fatalf("anchor close mismatch: got %v", adj["2025-05-10"].Close)
	}
	// 2024-05-09: P_0=1, P_1=1.5, P_2=1.5; cash_0=2, cash_1=1; suffix_0 = 2*1 + 1*1.5 = 3.5; (11*1 - 3.5)/1.5 = 5.0
	if math.Abs(adj["2024-05-09"].Close-5.0) > 1e-6 {
		t.Fatalf("expected 5.0, got %v", adj["2024-05-09"].Close)
	}
	// OHLC ordering preserved.
	p := adj["2024-05-09"]
	if p.High < max(p.Open, p.Close) || p.Low > min(p.Open, p.Close) {
		t.Fatalf("inverted forward OHLC: %+v", p)
	}

	prev := ComputeOfficialPrevCloses([]RawPoint{
		{Date: "2024-05-09", Close: 11},
		{Date: "2024-05-10", Close: 6.5},
	}, events)
	if prev["2024-05-09"] != nil {
		t.Fatalf("first day prev close should be nil")
	}
	// (11 - 2) / 1.5 = 6.0
	if prev["2024-05-10"] == nil || math.Abs(*prev["2024-05-10"]-6.0) > 1e-6 {
		t.Fatalf("expected official prev close 6.0, got %v", prev["2024-05-10"])
	}
}

func TestFetchBatchIsolated(t *testing.T) {
	codes := []string{"000001.SZ", "BAD.SZ", "600519.SH"}
	rows, skipped, err := FetchBatchIsolated(codes, func(batch []string) ([]string, error) {
		for _, c := range batch {
			if c == "BAD.SZ" {
				return nil, errors.New("invalid symbol")
			}
		}
		return batch, nil
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(rows) != 2 || len(skipped) != 1 || skipped[0] != "BAD.SZ" {
		t.Fatalf("unexpected isolation result: rows=%v skipped=%v", rows, skipped)
	}

	// Rate limit error must propagate immediately without splitting.
	calls := 0
	_, _, err = FetchBatchIsolated(codes, func(batch []string) ([]string, error) {
		calls++
		return nil, &HithinkEnvelopeError{Path: "/test", Code: 4001}
	})
	if !IsHithinkRateLimited(err) || calls != 1 {
		t.Fatalf("expected immediate rate-limit propagation in 1 call, got calls=%d err=%v", calls, err)
	}
}

func TestFetchFundamentalHistoryAndSpecialDataset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-share/financials/income-statements":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"item": []map[string]any{
					{"period_end_ms": 1735603200000, "report_date_ms": 1743379200000, "operating_income": 1000, "operating_costs": 600, "net_profit": 200, "parent_holder_net_profit": 180},
					{"period_end_ms": 1727654400000, "operating_income": 800, "operating_costs": 500, "net_profit": 100}, // missing report_date_ms
				}},
			})
		case "/api/a-share/financials/balance-sheets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"item": []map[string]any{
					{"period_end_ms": 1735603200000, "report_date_ms": 1743379200000, "assets_total": 2000, "total_debt": 800, "holder_equity_total": 1000},
					{"period_end_ms": 1727654400000, "report_date_ms": 1730246400000, "assets_total": 1800, "total_debt": 700, "holder_equity_total": 900},
				}},
			})
		case "/api/a-share/financials/cash-flow-statements":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"item": []map[string]any{
					{"period_end_ms": 1735603200000, "report_date_ms": 1743379200000, "act_cash_flow_net": 250, "pay_fixed_assets_etc_cash": 45},
					{"period_end_ms": 1727654400000, "report_date_ms": 1730246400000, "act_cash_flow_net": 120},
				}},
			})
		case "/api/a-share/special-data/hot-stocks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"item": []map[string]any{{"thscode": "600519.SH"}}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewHithinkClient(srv.URL, "test-key")
	client.MinInterval = 0
	quotes, gaps, err := client.FetchFundamentalHistory(context.Background(), "600519.SH", 4)
	if err != nil {
		t.Fatalf("FetchFundamentalHistory failed: %v", err)
	}
	if len(quotes) != 1 || len(gaps) != 1 {
		t.Fatalf("expected 1 quote and 1 gap, got quotes=%d gaps=%d", len(quotes), len(gaps))
	}
	if quotes[0].ROE == nil || math.Abs(*quotes[0].ROE-20.0) > 1e-6 {
		t.Fatalf("expected ROE=20, got %v", quotes[0].ROE)
	}

	latest, err := client.FetchLatestFundamental(t.Context(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []*FundamentalQuote{latest, &quotes[0]} {
		var fields map[string]any
		if json.Unmarshal([]byte(q.RawSummary), &fields) != nil || fields["parent_holder_net_profit"] != 180.0 || fields["pay_fixed_assets_etc_cash"] != 45.0 || fields["disclosure_date_basis"] != "reported" || q.OperatingCashflow == nil || *q.OperatingCashflow != 250 {
			t.Fatal(q)
		}
	}
	raw, err := client.FetchSpecialDataset(context.Background(), SpecialDatasetRequest{
		Capability: "hot_stock_list",
		Period:     "day",
	})
	if err != nil || len(raw) == 0 {
		t.Fatalf("FetchSpecialDataset failed: %v", err)
	}
}

func TestIndustryWindPricesAndOrderScope(t *testing.T) {
	page := `陆上含塔筒1100元/kW 日期：2025-01-06 <div id="article">
		据风电头条统计，2024年12月30日-2025年1月5日风电整机采购开标总计300MW，风电机组招标总计20MW。
		本周含塔筒陆上风电项目共计2个，规模总计200MW，项目中标均价为1200元/kW。
		本周不含塔筒陆上风电项目共计1个，规模总计100MW，项目中标均价为900元/kW。</div>`
	d, conflict := parseWindWeekly(page, "https://example.com")
	if !conflict || len(d.Points) != 3 || d.Points[0].Value != 20 || d.Points[1].Value != 300 ||
		d.Points[2].Indicator != "陆上不含塔筒中标均价" || d.Points[2].Value != 900 {
		t.Fatalf("unexpected weekly figures: %+v", d.Points)
	}
	var report IndustryDocument
	report.extractWindReport("002202", "2025-09-30", "截至2025年9月30日，公司外部待执行订单总量为50MW，外部中标未签订单为20MW，在手外部订单共计90MW")
	if len(report.Points) != 0 {
		t.Fatal("accepted inconsistent external backlog")
	}
}

func TestSHFEWeeklyInventoryParsersAndOECDCLI(t *testing.T) {
	jsonBody := `{
		"o_tradingday": "2026-12-04",
		"update_date": "20261204 16:30:00",
		"o_cursor": [
			{"VARID": "cu", "WHABBRNAME": "总计$$Total", "SPOTWGHTS": "100,500", "PRESPOTWGHTS": "98,000", "WRTWGHTS": "45,000", "PREWRTWGHTS": "42,000"}
		]
	}`
	inv, err := parseSHFEWeeklyInventoryJSON(jsonBody, "2026-12-04", "https://example.com", "CU", "铜")
	if err != nil {
		t.Fatalf("parseSHFEWeeklyInventoryJSON failed: %v", err)
	}
	if inv.Inventory != 100500 || inv.WarehouseWarrant != 45000 || inv.PublishedAt != "2026-12-04T16:30:00+08:00" {
		t.Fatalf("unexpected inventory: %+v", inv)
	}

	htmlBody := `<div>2026-12-04</div><table>
		<tr class="special_row_type"><td><div class="cell">铜</div></td></tr>
		<tr class="isTotal"><td>总计</td><td>98,000</td><td>42,000</td><td>100,500</td><td>45,000</td></tr>
	</table>`
	invHTML, err := parseSHFEWeeklyInventoryHTML(htmlBody, "2026-12-04", "https://example.com", "铜")
	if err != nil {
		t.Fatalf("parseSHFEWeeklyInventoryHTML failed: %v", err)
	}
	if invHTML.Inventory != 100500 || invHTML.PreviousWarehouseWarrant != 42000 {
		t.Fatalf("unexpected html inventory: %+v", invHTML)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("REF_AREA,TIME_PERIOD,OBS_VALUE\nG7,2026-10,100.42\nCHN,2026-10,101.15\nUSA,2026-10,99.9\n"))
	}))
	defer srv.Close()
	pts, err := FetchOECDCopperMacroCLI(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("FetchOECDCopperMacroCLI failed: %v", err)
	}
	if len(pts) != 2 || pts[0].SeriesKey != "oecd.chn.cli" || pts[1].SeriesKey != "oecd.g7.cli" {
		t.Fatalf("unexpected OECD CLI points: %+v", pts)
	}
}
