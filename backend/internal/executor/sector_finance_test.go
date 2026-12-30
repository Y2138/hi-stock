package executor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestSectorFinanceRefreshOrderAndBudget(t *testing.T) {
	stocks := map[string]sectorStock{"600001.SH": {Price: 10}, "600002.SH": {Price: 20, Streak: 3}, "600003.SH": {Price: 30, Radar: &sectorRadar{Rank: 5}}}
	for i := 10; i < 40; i++ {
		stocks[fmt.Sprintf("6000%02d.SH", i)] = sectorStock{Price: 1, Streak: 2}
	}
	codes := sectorFinanceCodes(stocks, []string{"600001.SH", "600001.SH", "missing"})
	if len(codes) != sectorFinanceLimit || !slices.Equal(codes[:3], []string{"600001.SH", "600002.SH", "600003.SH"}) {
		t.Fatal(codes)
	}
	// No store access is permitted outside the new same-day postclose path.
	for _, r := range []sectorRun{{Phase: "postclose", Replay: true}, {Phase: "intraday"}, {Phase: "postclose", Day: "2000-01-01"}} {
		r.prepareSectorFinance(t.Context(), nil)
	}
}

func TestSectorFinanceHistoryAndShortlistReplay(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	day := "2026-12-29"
	anchor := time.Date(2026, 12, 29, 15, 0, 0, 0, marketTZ)
	cutoff := anchor.Add(time.Hour)
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-29',true,'2026-12-28 00:00:00+00');INSERT INTO market_instrument(id,code,kind) VALUES (1,'600001.SH','stock')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count,session_phase,scope_key,evidence_scope_key,evidence_anchor_at,evidence_cutoff_at,target_date) VALUES(550,'running',1,'postclose','global','global',?,?,?)`, anchor.Format(time.RFC3339), cutoff.Format(time.RFC3339), day); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("thscodes") == "600001.SH" {
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[{"thscode":"600001.SH","pe_ttm":11}]}}`, anchor.UnixMilli())
			return
		}
		if r.URL.Query().Get("limit") != "16" {
			t.Error("expected 16 common periods")
		}
		fmt.Fprint(w, `{"code":0,"data":{"item":[{"period_end_ms":1790697600000,"report_date_ms":1793203200000,"operating_income":120,"net_profit":12},{"period_end_ms":1759161600000,"report_date_ms":1761667200000,"operating_income":100,"net_profit":10},{"period_end_ms":1735603200000,"operating_income":999}]}}`)
	}))
	defer srv.Close()
	client := datasource.NewHithinkClient(srv.URL, "fixture")
	client.MinInterval = 0
	client.MaxRetries = 0
	for range 2 {
		if g := ensureResearchData(ctx, s, day, []ResearchDataTarget{{Code: "600001.SH", Financial: true, FinancialHistory: true, Valuation: true}}, client, nil, func() time.Time { return cutoff.Add(-time.Minute) }); len(g) > 0 {
			t.Fatal(g)
		}
	}
	if calls != 4 {
		t.Fatal(calls)
	}
	var n int
	if err := s.OLAP.DB.QueryRow(`SELECT count(*) FROM fundamental_snapshot`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	r := sectorRun{ID: 550, Attempt: 1, Phase: "postclose", Day: day, Scope: "global", Anchor: anchor, Cutoff: cutoff}
	r.Daily = &sectorSnapshot{ResearchVersion: "entry.v2", Stocks: map[string]sectorStock{"600001.SH": {Ref: "market_bar:600001.SH:" + day}}}
	b := sectorIdentity{Branch: "agent:4", Tools: []string{"financial", "valuation"}}
	codes := []string{"600001.SH"}
	data := marketJSONString(shortlistFinance(ctx, s, r, b, codes))
	if !strings.Contains(data, `"revenue_yoy_pct":20`) || !strings.Contains(data, `"pe_ttm":11`) || strings.Contains(data, "999") {
		t.Fatal(data)
	}
	if _, err := s.OLAP.DB.Exec(`UPDATE valuation_snapshot SET pe_ttm=999`); err != nil {
		t.Fatal(err)
	}
	r.Replay = true
	if got := marketJSONString(shortlistFinance(ctx, s, r, b, codes)); got != data {
		t.Fatal(got)
	}
	b.Tools = []string{"financial"}
	if got := shortlistFinance(ctx, s, r, b, codes); got["valuation"] != nil {
		t.Fatal(got)
	}
}

func TestSectorFinanceVisibleAndAuthorized(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind) VALUES (1,'600001.SH','stock');INSERT INTO valuation_snapshot(id,instrument_id,as_of_date,pe_ttm,source,created_at) VALUES (1,1,'2026-01-04',8,'fixture','2026-01-04 08:00:00+00'),(2,1,'2026-01-05',99,'fixture','2026-01-05 10:00:00+00')`)
	if err != nil {
		t.Fatal(err)
	}
	r := sectorRun{Day: "2026-01-05", Cutoff: time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)}
	r.Daily = &sectorSnapshot{Stocks: map[string]sectorStock{"600001.SH": {Ref: "quote:1"}}}
	visible := map[string]bool{}
	if _, ok := sectorFinanceTool(s, r, sectorIdentity{}, visible); ok {
		t.Fatal("missing authorization")
	}
	tool, ok := sectorFinanceTool(s, r, sectorIdentity{Tools: []string{"valuation"}}, visible)
	if !ok {
		t.Fatal("tool absent")
	}
	raw := json.RawMessage(`{"kind":"valuation","codes":["600001.SH"]}`)
	if _, err = tool.Handler(ctx, raw); err == nil {
		t.Fatal("unseen code")
	}
	visible["quote:1"] = true
	if _, err = tool.Handler(ctx, json.RawMessage(`{"kind":"financials","codes":["600001.SH"]}`)); err == nil {
		t.Fatal("wrong permission")
	}
	out, err := tool.Handler(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	text := marketJSONString(out)
	if !strings.Contains(text, `"pe_ttm":8`) || strings.Contains(text, `"pe_ttm":99`) || !strings.Contains(text, `"refs":["valuation_snapshot:600001.SH:2026-01-04"]`) {
		t.Fatal(text)
	}
	_, err = s.OLAP.DB.ExecContext(ctx, `INSERT INTO fundamental_snapshot(id,instrument_id,as_of_date,report_period,revenue,source,created_at,raw_summary)
 SELECT id,1,'2026-01-04',p::DATE,10,'hithink','2026-01-04 08:00:00+00',json_object('disclosure_date_basis','reported','report_date_ms',epoch_ms(TIMESTAMP '2026-01-04')) FROM (VALUES(71,'2025-12-31'),(72,'2025-09-30'),(73,'2024-12-31')) x(id,p)`)
	if err != nil {
		t.Fatal(err)
	}
	panel, _ := sectorFinanceTool(s, r, sectorIdentity{Tools: []string{"financial"}}, visible)
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO company_disclosure(id,code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES(1,'600001.SH','1','2026-01-04','产销快报','https://example.org','operating','','2026-01-04T09:00:00Z',1); INSERT INTO disclosure_text(disclosure_id,pdf_ref,text_ref,page_count,fetched_at,fetch_run_id) VALUES(1,'pdf','txt',1,'2026-01-04T10:00:00.000000000Z',2)`); err != nil {
		t.Fatal(err)
	}
	out, err = panel.Handler(ctx, json.RawMessage(`{"kind":"financial_panel","codes":["600001.SH"]}`))
	if err != nil {
		t.Fatal(err)
	}
	text = marketJSONString(out)
	if !strings.Contains(text, `"available_periods_by_code":{"600001.SH":2}`) || !strings.Contains(text, "cached_disclosures") || !strings.Contains(text, "产销快报") {
		t.Fatal(text)
	}
	for _, ref := range []string{`"ref":"fundamental_snapshot:600001.SH:71"`, `"quarter_base_ref":"fundamental_snapshot:600001.SH:72"`, `"prior_ref":"fundamental_snapshot:600001.SH:73"`} {
		if !strings.Contains(text, ref) {
			t.Fatal(text)
		}
	}
}
