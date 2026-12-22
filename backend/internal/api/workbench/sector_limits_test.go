package workbench

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const limitRoute = "/api/workbench/sectors/limits"

func sectorTestHarness(t *testing.T) *workbenchHarness {
	t.Helper()
	h := newHarness(t)
	for _, q := range []string{
		`INSERT INTO agent(id,name,status) VALUES(42,'价值派','enabled'),(43,'趋势派','enabled'),(44,'其他派','enabled')`,
		`INSERT INTO job_definition(code,config,enabled,cron,updated_at) VALUES('workbench_sector_analysis','{"agents":["42",43,"42"],"sector_limits":{"42":{"stocks":4},"44":{"boards":5,"stocks":2}},"unknown":{"uid":9007199254740993}}',0,'55 17 * * 1-5','v1')`,
	} {
		if _, err := h.store.OLTP.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	return h
}
func TestSectorLimitPreservesConfig(t *testing.T) {
	h := sectorTestHarness(t)
	var v sectorLimitView
	status, _, raw := h.do(t, http.MethodGet, limitRoute, nil)
	if status != 200 || json.Unmarshal(raw, &v) != nil || v.UpdatedAt != "v1" || len(v.Branches) != 2 || v.Branches[0].Name != "价值派" || v.Branches[0].Boards != 1 || v.Branches[0].Stocks != 4 || v.Branches[1].sectorLimit != (sectorLimit{1, 1}) {
		t.Fatalf("%d %s", status, raw)
	}
	body := map[string]any{"base_updated_at": "v1", "limits": map[string]sectorLimit{"43": {Boards: 30, Stocks: 10}}}
	status, _, raw = h.do(t, http.MethodPut, limitRoute, body)
	if status != 200 || json.Unmarshal(raw, &v) != nil || v.UpdatedAt == "v1" || v.Branches[1].Boards != 30 || v.Branches[1].Stocks != 10 {
		t.Fatalf("%d %s", status, raw)
	}
	if status, _, _ := h.do(t, http.MethodPut, limitRoute, body); status != 409 {
		t.Fatal("stale write", status)
	}
	var count int
	err := h.store.OLTP.Reader.QueryRow(`SELECT count(*) FROM job_definition WHERE code='workbench_sector_analysis' AND enabled=0 AND cron='55 17 * * 1-5' AND json_extract(config,'$.unknown.uid')=9007199254740993 AND json_extract(config,'$.sector_limits."44".boards')=5 AND json_extract(config,'$.sector_limits."42".stocks')=4 AND json_extract(config,'$.sector_limits."43".boards')=30 AND json_array_length(config,'$.agents')=3`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}
}
func TestSectorLimitValidationAndReadOnly(t *testing.T) {
	h := sectorTestHarness(t)
	for _, limits := range []string{`{}`, `null`, `{"44":{"boards":1,"stocks":1}}`, `{"42":{"boards":1}}`, `{"42":{"boards":0,"stocks":1}}`, `{"42":{"boards":31,"stocks":1}}`, `{"42":{"boards":1,"stocks":11}}`, `{"42":{"boards":1,"stocks":-1}}`, `{"42":{"boards":"2","stocks":1}}`, `{"42":{"boards":1.5,"stocks":2}}`, `{"42":{"boards":1,"stocks":2,"enabled":true}}`} {
		req := httptest.NewRequest(http.MethodPut, limitRoute, strings.NewReader(`{"base_updated_at":"v1","limits":`+limits+`}`))
		rec := httptest.NewRecorder()
		h.mux.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("%s: %d %s", limits, rec.Code, rec.Body.String())
		}
	}
	t.Setenv("WORKBENCH_READONLY", "1")
	if status, _, _ := h.do(t, http.MethodPut, limitRoute, map[string]any{}); status != 403 {
		t.Fatal(status)
	}
	if status, _, _ := h.do(t, http.MethodGet, limitRoute, nil); status != 200 {
		t.Fatal(status)
	}
}
func TestSectorLimitConcurrentWrites(t *testing.T) {
	h := sectorTestHarness(t)
	result := make(chan int, 2)
	for range 2 {
		go func() {
			req := httptest.NewRequest(http.MethodPut, limitRoute, strings.NewReader(`{"base_updated_at":"v1","limits":{"42":{"boards":2,"stocks":1}}}`))
			rec := httptest.NewRecorder()
			h.mux.ServeHTTP(rec, req)
			result <- rec.Code
		}()
	}
	a, b := <-result, <-result
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatal(a, b)
	}
}
