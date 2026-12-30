package llm

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestFinanceEvidenceCutoff(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,kind) VALUES (1,'A.SH','stock'),(2,'B.SH','stock')`,
		`INSERT INTO fundamental_snapshot(id,instrument_id,as_of_date,report_period,revenue,source,created_at) VALUES (1,1,'2025-10-31','2025-09-30',10,'fixture','2025-11-01 00:00:00+00'),(2,1,'2026-01-05','2025-09-30',99,'fixture','2026-01-05 10:00:00+00'),(3,1,'2026-01-06','2025-12-31',99,'fixture','2026-01-06 00:00:00+00'),(4,1,'2025-11-01','2025-09-30',99,'fixture',NULL),(5,1,'2025-11-02','2025-12-31',99,'fixture','2025-11-03 00:00:00+00')`,
		`INSERT INTO valuation_snapshot(id,instrument_id,as_of_date,pe_ttm,source,created_at) VALUES (1,1,'2026-01-04',8,'fixture','2026-01-04 08:00:00+00'),(2,1,'2026-01-05',99,'fixture','2026-01-05 10:00:00+00'),(3,1,'2026-01-05',99,'fixture','2026-01-04 01:00:00+00'),(4,2,'2026-01-04',100,'fixture','2026-01-04 08:00:00+00')`,
	} {
		if _, err := s.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	byName := map[string]RegisteredTool{}
	for _, tool := range DomainTools(s, ToolScope{TradeDate: "2026-01-05", CutoffAt: cutoff, AuthorizedCodes: []string{"A.SH", "C.SH"}}) {
		byName[tool.Spec.Name] = tool
	}
	for _, tt := range []struct {
		name, kind, field string
		value             float64
	}{{"read_financials", "financial_snapshot", "revenue", 10}, {"read_valuation", "valuation_snapshot", "pe_ttm", 8}} {
		tool := byName[tt.name]
		result, err := tool.Handler(ctx, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		e, ok := result.(EvidenceResult)
		if !ok {
			t.Fatalf("%s: %T", tt.name, result)
		}
		rows := e.Payload.(map[string]any)["rows"].([]map[string]any)
		if len(rows) != 2 || rows[0][tt.field] != tt.value || rows[0]["as_of_precision"] != "date" || rows[1]["gap"] != "NO_QUALIFIED_DATA" || len(e.Gaps) != 1 || e.DataKind != tt.kind {
			t.Fatalf("%s: %+v", tt.name, e)
		}
		scope := EvidenceScope{AnchorAt: cutoff, CutoffAt: cutoff}
		if err := scope.checkTimes(e); err != nil {
			t.Fatal(err)
		}
		if _, err := tool.Handler(ctx, json.RawMessage(`{"codes":["B.SH"]}`)); err == nil {
			t.Fatal("unauthorized code exposed")
		}
		result, err = tool.Handler(ctx, json.RawMessage(`{"code":"C.SH"}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := result.(EvidenceResult); ok {
			t.Fatal("missing data manufactured provenance")
		}
		e.AvailableAt = cutoff.Add(time.Second)
		if err := scope.checkTimes(e); err == nil {
			t.Fatal("late evidence accepted")
		}
	}
	if _, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_fund_daily VALUES
		('2026-01-02','etf_shares','510300.SH',100,'shares','fixture','2026-01-02T08:00:00Z'),
		('2026-01-05','etf_shares','510300.SH',110,'shares','fixture','2026-01-05T08:00:00Z'),
		('2026-01-05','etf_shares','510300.SH',999,'shares','fixture','2026-01-05T10:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	result, err := byName["read_market_funds"].Handler(ctx, json.RawMessage(`{"metric":"etf_shares"}`))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := result.(EvidenceResult)
	if !ok {
		t.Fatalf("fund evidence: %T", result)
	}
	rows := e.Payload.(map[string]any)["rows"].([]map[string]any)
	if len(rows) != 2 || rows[0]["value"] != float64(110) || rows[0]["change_from_prior_observation"] != float64(10) || e.AvailableAt.After(cutoff) {
		t.Fatalf("incorrect fund revision at cutoff: %#v", rows)
	}
	if _, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_fund_daily VALUES ('2025-12-31','margin_balance','SZ',10,'CNY','fixture','2026-01-01T01:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	latest, err := ReadMarketFunds(ctx, s, "2026-01-05", cutoff, "", "", 2)
	if err != nil || len(latest) != 2 || latest[1]["series"] != "SZ" || latest[0]["change_from_prior_observation"] != float64(10) {
		t.Fatal(latest, err)
	}

}
