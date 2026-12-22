package market

import (
	"hi-stock/backend/internal/storage"
	"net/http"
	"testing"
)

func TestInitializationProgress(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &testEnv{store: s, mux: http.NewServeMux()}
	Register(h.mux, s)
	get := func() map[string]any {
		r := h.do(t, "GET", "/api/market/initialization", nil)
		requireStatus(t, r, 200)
		return decodeMap(t, r)
	}
	if d := get(); d["next"] != "configure_hithink" || d["active_stocks"] != 0.0 {
		t.Fatal(d)
	}
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,kind,code,lifecycle_status) VALUES (1,'stock','600001.SH','active'),(2,'stock','600002.SH','inactive'),(3,'stock','600003.SH','active')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO market_fetch_run(channel,scope) VALUES ('hithink+eastmoney','{"pipeline":"financial_init","next_after":"600001.SH","status":"success"}'),('hithink+eastmoney','{"pipeline":"financial_init","status":"failed"}'),('hithink+eastmoney','{"pipeline":"financial_history","next_after":"600003.SH"}')`); err != nil {
		t.Fatal(err)
	}
	if d := get(); d["history_after"] != "600001.SH" || d["active_stocks"] != 2.0 || d["remaining_to_scan"] != 1.0 || d["init_runs_with_gaps"] != 1.0 {
		t.Fatal(d)
	}
	requireStatus(t, h.do(t, "POST", "/api/market/disclosures/financial-batch", map[string]any{"mode": "initialize", "after": "600001.SH", "limit": 1}), 400)
}
