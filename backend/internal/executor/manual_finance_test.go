package executor

import (
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestPanelDeliveryByGrantAndCutoff(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(1,'600001.SH','stock');
 INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,created_at,revenue,source,raw_summary)
 SELECT id,1,p::DATE,'2026-10-29','2026-10-30 00:00:00+00',rev,'hithink',json_object('disclosure_date_basis','reported','report_date_ms',1793203200000,'inventory',inv) FROM (VALUES(1,'2026-09-30',120,15),(2,'2025-09-30',100,10)) t(id,p,rev,inv)`); err != nil {
		t.Fatal(err)
	}
	f := manualFrozen{Request: manualRequest{Day: "2026-10-30", Cutoff: time.Date(2026, 10, 29, 23, 0, 0, 0, time.UTC)}, Stocks: map[string]manualStock{"600001.SH": {Price: 10}}, Targets: []manualTarget{{Code: "600001.SH", AgentID: 1, Tools: []string{"market", "financial"}}, {Code: "600001.SH", AgentID: 2, Tools: []string{"market"}}}}
	manualFinance(ctx, s, &f)
	if f.Targets[0].Finance["financial_panel"] != nil {
		t.Fatal("future input")
	}
	cutoff := f.Request.Cutoff.Add(2 * time.Hour)
	f.StockCutoff = &cutoff
	manualFinance(ctx, s, &f)
	panel, ok := f.Targets[0].Finance["financial_panel"].(map[string]any)
	if !ok || panel["rows"].([]map[string]any)[0]["inventory_vs_revenue_pp"] != 30.0 || len(f.Targets[1].Finance) != 0 {
		t.Fatal(f.Targets)
	}
}

func TestPanelDemand(t *testing.T) {
	now := time.Now().In(marketTZ)
	day := now.Format(time.DateOnly)
	ev := llm.EvidenceResult{Payload: map[string]any{"rows": []map[string]any{{"report_period": lastCompletedQuarter(now)}}}, Gaps: []string{"A:2025-12-31:QUARTER_BASE_NEWER_VERSION"}}
	if !panelReady(ev, now) {
		t.Fatal("version mismatch must not cause recurring fetch")
	}
	ev.Gaps = append(ev.Gaps, "A:inventory")
	if panelReady(ev, now) {
		t.Fatal("missing field")
	}
	s := maintenanceTestStore(t)
	ctx := t.Context()
	ts := now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (1,'600001.SH','stock');`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES (?,true,?)`, day, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO market_fetch_run(channel,scope,started_at) VALUES('hithink+eastmoney','{"codes":["600001.SH"]}',?)`, ts); err != nil {
		t.Fatal(err)
	}
	a := ResearchDataTarget{Code: "600001.SH", Financial: true}
	targets := []ResearchDataTarget{a, a, {Code: "600002.SH", Minute: true}}
	if g := ensurePanelHistory(ctx, s, day, targets); len(g) != 1 || g[0].Code != a.Code || g[0].Grant != "financial" {
		t.Fatal(g)
	}
	if g := ensurePanelHistory(ctx, s, "2000-01-01", targets); len(g) != 0 {
		t.Fatal(g)
	}
}
