package llm

import (
	"context"
	"encoding/json"
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestDomainToolsScopedFixture(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,name,kind) VALUES (1,'A.SH','A','stock'),(2,'B.SH','B','stock'),(3,'BOARD','Board','industry')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,prev_close,fetched_at) VALUES (1,'day','2026-01-05','2026-01-05 07:00:00+00',11,10,'2026-01-05 08:00:00+00'),(1,'day','2026-01-06','2026-01-06 07:00:00+00',99,11,'2026-01-06 08:00:00+00'),(2,'day','2026-01-05','2026-01-05 07:00:00+00',20,20,'2026-01-05 10:00:00+00')`,
		`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,created_at) VALUES (3,1,'2026-01-01','2026-01-01 00:00:00+00')`,
	} {
		if _, err := s.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	tools := DomainTools(s, ToolScope{TradeDate: "2026-01-05", CutoffAt: cutoff, AuthorizedCodes: []string{"A.SH", "BOARD"}})
	byName := map[string]RegisteredTool{}
	for _, tool := range tools {
		byName[tool.Spec.Name] = tool
	}
	call := func(name, args string) []map[string]any {
		t.Helper()
		r, err := byName[name].Handler(ctx, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if e, ok := r.(EvidenceResult); ok {
			r = e.Payload
		}
		return r.(map[string]any)["rows"].([]map[string]any)
	}
	if r := call("read_index_daily_bars", `{"codes":["A.SH"]}`); len(r) != 1 || r[0]["close"] != float64(11) {
		t.Fatalf("date cutoff failed: %+v", r)
	}
	if _, err := byName["read_index_daily_bars"].Handler(ctx, json.RawMessage(`{"codes":["B.SH"]}`)); err == nil {
		t.Fatal("unauthorized code allowed")
	}
	if r := call("read_board_members", `{"board_code":"BOARD"}`); len(r) != 1 || r[0]["code"] != "A.SH" {
		t.Fatalf("membership: %+v", r)
	}
	if r := call("read_market_breadth", `{}`); len(r) != 1 || r[0]["rising"] != int64(1) || r[0]["covered"] != int64(1) {
		t.Fatalf("breadth cutoff: %+v", r)
	}
	if _, ok := byName["read_portfolio_positions"]; ok {
		t.Fatal("unscoped personal data exposed")
	}
	for name := range byName {
		if name == "read_index_intraday" || name == "read_board_members" || name == "read_sector_members" || name == "read_market_bars" || name == "get_market_bars" {
			continue
		}
		call(name, `{}`)
	}
}
