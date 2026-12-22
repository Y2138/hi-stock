package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/storage"
	"strings"
	"testing"
	"time"
)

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
