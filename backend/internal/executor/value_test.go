package executor

import (
	"context"
	"fmt"
	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValueCandidateFixture(t *testing.T) {
	ctx := context.Background()
	s, e := storage.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	now := time.Now()
	day := now.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly)
	identities := map[string]datasource.TickerIdentity{}
	for _, code := range valueBoards {
		identities[code] = datasource.TickerIdentity{Code: code, Name: code, Kind: "board", Ticker: code[:6]}
	}
	for _, code := range []string{"600001.SH", "600002.SH", "300003.SZ", "600004.SH", "600005.SH"} {
		name := code
		if code == "600004.SH" {
			name = "*ST测试"
		}
		identities[code] = datasource.TickerIdentity{Code: code, Name: name, Kind: "stock", Ticker: code[:6]}
	}
	ids, e := storeCatalogIdentities(ctx, s, identities, now)
	if e != nil {
		t.Fatal(e)
	}
	for _, board := range valueBoards {
		for _, code := range []string{"600001.SH", "600002.SH", "300003.SZ", "600004.SH"} {
			if code == "600002.SH" && board == csi300Code {
				continue
			}
			_, e := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from) VALUES (?,?,DATE '2025-01-01')`, ids[board], ids[code])
			if e != nil {
				t.Fatal(e)
			}
		}
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		switch r.URL.Path {
		case "/api/a-share-index/constituents/ths-stock-list":
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[{"thscode":"600001.SH","name":"甲"}]}}`, now.UnixMilli()) // incomplete membership must not replace known universe.
		case "/api/a-share/valuations/snapshot":
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[{"thscode":"600001.SH","pe_ttm":12,"pb_mrq":2,"ps_ttm":1}]}}`, now.UnixMilli())
		case "/api/a-share/corporate-actions/adjustment-factors":
			fmt.Fprint(w, `{"code":0,"data":{"item":[]}}`)
		default:
			fmt.Fprint(w, `{"code":0,"data":{"item":[]}}`)
		}
	}))
	defer srv.Close()
	client := datasource.NewHithinkClient(srv.URL, "fixture")
	client.MinInterval = 0
	client.MaxRetries = 0
	candidates, gaps, e := valueUniverse(ctx, s, day)
	if e != nil || len(gaps) != 0 || len(candidates) != 2 || formalValueCount(candidates) != 1 {
		t.Fatalf("universe=%+v, gaps=%+v, err=%v", candidates, gaps, e)
	}
	report, e := syncValueCandidates(ctx, s, client, 1, day, now)
	if e == nil || !strings.Contains(report, `"source_count":2`) || !strings.Contains(report, `"valuation_synced":1`) || !strings.Contains(report, `"domain":"valuation"`) {
		t.Fatalf("report=%s err=%v", report, e)
	}
	var count int
	if e := s.OLAP.DB.QueryRow(`SELECT count(*) FROM valuation_snapshot WHERE instrument_id=? AND as_of_date=CAST(? AS DATE)`, ids["600001.SH"], day).Scan(&count); e != nil || count != 1 {
		t.Fatalf("valuation=%d error=%v", count, e)
	}
	if e := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM market_corporate_action_sync_state WHERE status='empty'`).Scan(&count); e != nil || count != 2 {
		t.Fatalf("actions=%d error=%v", count, e)
	}
	before := n
	if _, e := NewValueCandidateHandler(s)(ctx, 1, map[string]any{"simulation": true, "target_date": day}); e == nil || n != before {
		t.Fatal("simulation failed to reject writes")
	}
}

func TestValueFormalThreshold(t *testing.T) {
	if n := formalValueCount([]valueCandidate{{CSI: true}, {Count: 60, Turnover: 100e6}, {Count: 60, Turnover: 200e6}, {Count: 60, Turnover: 300e6}, {Count: 59, Turnover: 900e6}}); n != 3 {
		t.Fatal(n)
	}
}
