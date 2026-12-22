package llm

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestFinancialPanel(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	_, err = db.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (1,'A.SH','stock'),(2,'B.SH','stock');
 INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,created_at,source,revenue,net_profit,operating_cashflow,raw_summary)
 SELECT id,stock,p::DATE,'2026-10-29',ts::TIMESTAMPTZ,'hithink',rev,np,cf,CASE WHEN id=6 THEN '{}' ELSE '{"disclosure_date_basis":"reported","report_date_ms":1793203200000,"parent_holder_net_profit":3,"pay_fixed_assets_etc_cash":5,"inventory":8,"accounts_receivable":0}' END FROM (VALUES
 (1,1,'2026-09-30','2026-10-30 00:00:00+00',20,4,8),
 (2,1,'2025-09-30','2026-10-30 00:00:00+00',10,-1,0),
 (3,1,'2026-09-30','2026-10-31 00:00:00+00',99,99,99),
 (4,2,'2026-06-30','2026-10-30 00:00:00+00',7,2,3),
 (5,1,'2025-12-31','2026-10-30 00:00:00+00',22,0,3),
 (6,1,'2023-12-31','2026-10-30 00:00:00+00',11,2,3)) x(id,stock,p,ts,rev,np,cf)`)
	if err != nil {
		t.Fatal(err)
	}
	scope := ToolScope{TradeDate: "2026-10-30", CutoffAt: time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC), AuthorizedCodes: []string{"A.SH", "B.SH"}}
	result, err := FinancialPanel(ctx, db, scope, scope.AuthorizedCodes)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := result.(EvidenceResult)
	if !ok {
		t.Fatal(result)
	}
	rows := e.Payload.(map[string]any)["rows"].([]map[string]any)
	if rows[0]["inventory_vs_revenue_pp"] != -100.0 || rows[0]["accounts_receivable_vs_revenue_pp"] != nil || rows[0]["contract_liabilities_vs_revenue_pp"] != nil || rows[4]["inventory_vs_revenue_pp"] != nil {
		t.Fatal(rows)
	}
	if rows[0]["reported_fcf"] != 3.0 || rows[0]["parent_net_profit"] != 3.0 {
		t.Fatal(rows[0])
	}
	if rows[0]["quarter_gap"] != "NO_VERIFIED_QUARTER_BASE" || rows[0]["quarter_net_profit"] != nil || rows[0]["deducted_parent_profit"] != nil || rows[4]["quarter_net_profit"] != 1.0 || rows[4]["quarter_base_period"] != "2025-09-30" {
		t.Fatal(rows)
	}
	if len(rows) != 10 || rows[0]["cash_to_profit"] != 2.0 || rows[0]["revenue_yoy_pct"] != 100.0 || rows[0]["net_profit_yoy_pct"] != nil || rows[0]["net_profit_change"] != "转正" || rows[0]["net_profit_delta"] != 5.0 || rows[1]["gap"] == nil || rows[4]["cash_to_profit"] != nil || rows[4]["revenue_yoy_pct"] != nil || rows[8]["gap"] != "UNVERIFIED_REPORT_DATE" {
		t.Fatal(rows)
	}
	if _, err := FinancialPanel(ctx, db, scope, []string{"C.SH"}); err == nil {
		t.Fatal("unauthorized")
	}
	scope.TradeDate = "2026-10-31"
	scope.CutoffAt = scope.CutoffAt.Add(24 * time.Hour)
	result, err = FinancialPanel(ctx, db, scope, []string{"A.SH"})
	if err != nil || result.(EvidenceResult).Payload.(map[string]any)["rows"].([]map[string]any)[0]["ref"] != "fundamental_snapshot:3" {
		t.Fatal(result, err)
	}
}

func TestPanelQuarterEvidence(t *testing.T) {
	s, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(1,'A.SH','stock');
 INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,created_at,source,revenue,net_profit,operating_cashflow,raw_summary)
 SELECT id,1,p::DATE,'2026-10-29',ts::TIMESTAMPTZ,'hithink',rev,np,cf,json_object('disclosure_date_basis','reported','report_date_ms',1793203200000,'parent_holder_net_profit',np-1,'deducted_parent_profit',np-2,'pay_fixed_assets_etc_cash',capex,'inventory',22,'accounts_receivable',12,'contract_liabilities',7,'filing_url','https://example.org/'||id,'filing_date','2026-10-29','filing_pages',[id,8]) FROM (VALUES
 (1,'2026-09-30','2026-10-29 00:00:00+00',150,25,40,18),
 (2,'2026-03-31','2026-10-29 00:00:00+00',40,8,10,4),
 (3,'2026-06-30','2026-10-30 00:00:00+00',90,14,25,10),
 (4,'2026-06-30','2026-10-31 00:00:00+00',95,16,27,21)) x(id,p,ts,rev,np,cf,capex)`)
	if err != nil {
		t.Fatal(err)
	}
	for day := 29; day <= 31; day++ {
		cut := time.Date(2026, 10, day, 0, 0, 0, 0, time.UTC)
		scope := ToolScope{TradeDate: cut.Format(time.DateOnly), CutoffAt: cut, AuthorizedCodes: []string{"A.SH"}}
		out, err := FinancialPanel(t.Context(), s.OLAP.DB, scope, scope.AuthorizedCodes)
		if err != nil {
			t.Fatal(err)
		}
		e := out.(EvidenceResult)
		p := e.Payload.(map[string]any)
		r := p["rows"].([]map[string]any)[0]
		if !e.AvailableAt.Equal(cut) || r["inventory"] != 22.0 || r["accounts_receivable"] != 12.0 || r["contract_liabilities"] != 7.0 || r["deducted_parent_profit"] != 23.0 || r["quarter_inventory"] != nil {
			t.Fatal(e)
		}
		switch day {
		case 29:
			if r["quarter_revenue"] != nil || r["quarter_gap"] != "NO_VERIFIED_QUARTER_BASE" {
				t.Fatal(r)
			}
		case 30:
			if r["filing_date"] != "2026-10-29" || r["filing_url"] != "https://example.org/1" || string(r["filing_pages"].(json.RawMessage)) != "[1,8]" || r["quarter_base_filing_url"] != "https://example.org/3" || string(r["quarter_base_filing_pages"].(json.RawMessage)) != "[3,8]" {
				t.Fatal(r)
			}
			if r["quarter_revenue"] != 60.0 || r["quarter_deducted_parent_profit"] != 11.0 || r["quarter_reported_fcf"] != 7.0 || r["quarter_base_ref"] != "fundamental_snapshot:3" || !slices.Contains(p["refs"].([]string), "fundamental_snapshot:3") {
				t.Fatal(r)
			}
		case 31:
			if r["quarter_revenue"] != 55.0 || r["quarter_reported_fcf"] != nil || r["quarter_cash_capex"] != nil {
				t.Fatal(r)
			}
		}
	}
}

func TestPanelQuarterYearBoundary(t *testing.T) {
	stamp := time.Now()
	q1 := map[string]any{"verified": true, "available_at": stamp, "revenue": 12.0, "operating_cashflow": 5.0, "cash_capex": 1.0}
	q2 := map[string]any{"available_at": stamp, "revenue": 22.0, "operating_cashflow": 4.0, "cash_capex": 3.0}
	history := map[string]map[string]any{"2026-03-31": q1, "2025-12-31": q2}
	addPanelQuarter(q1, time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC), history)
	addPanelQuarter(q2, time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC), history)
	if q1["quarter_revenue"] != 12.0 || q1["quarter_reported_fcf"] != 4.0 || q1["quarter_base_period"] != nil || q2["quarter_revenue"] != 10.0 || q2["quarter_reported_fcf"] != -3.0 {
		t.Fatal(q1, q2)
	}
	q1["profit_updated"], q2["profit_updated"] = "2026-10-01", "2026-08-20"
	addPanelQuarter(q2, time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC), history)
	if q2["quarter_gap"] != "QUARTER_BASE_NEWER_VERSION" || q2["quarter_revenue"] != nil || q2["quarter_reported_fcf"] != nil {
		t.Fatal(q2)
	}
}
