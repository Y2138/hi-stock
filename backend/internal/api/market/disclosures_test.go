package market

import (
	"net/http"
	"testing"
)

func TestDisclosureLocalRead(t *testing.T) {
	h := newTestEnv(t)
	const path = "/api/market/disclosures"
	for _, b := range []map[string]any{{"mode": "daily", "date": "2025-03-31", "limit": 1}, {"mode": "history", "limit": 6}, {"mode": "history", "limit": 1, "after": "bad"}} {
		requireStatus(t, h.do(t, http.MethodPost, path+"/financial-batch", b), 400)
	}
	if _, err := h.store.OLTP.Exec(t.Context(), `INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES ('600002.SH','1','2025-03-31','年报','https://example.org/1','report','2024-12-31','2025-04-01T01:00:00.000000000Z',1)`); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{"?date=2025-03-31": 1, "?code=600002.SH&kind=report": 1, "?date=2025-03-31&cutoff=2025-03-31T23:59:59Z": 0, "?code=600003.SH": 0} {
		resp := h.do(t, "GET", path+query, nil)
		requireStatus(t, resp, 200)
		if got := len(decodeMap(t, resp)["items"].([]any)); got != want {
			t.Fatal(query, got)
		}
	}
}
