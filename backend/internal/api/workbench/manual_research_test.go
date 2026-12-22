package workbench

import (
	"net/http"
	"testing"
	"time"
)

func TestManualCloseReady(t *testing.T) {
	h := newHarness(t)
	w := &Workbench{store: h.store}
	ctx := t.Context()
	now := time.Date(2026, 12, 16, 15, 1, 0, 0, beijingLocation())
	check := func(kind, phase string, want bool) {
		t.Helper()
		if got, err := w.manualCloseReady(ctx, kind, phase, now); err != nil || got != want {
			t.Fatal(kind, phase, got, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,kind) VALUES (70001,'600001.SH','stock'),(70002,'000001.SH','index')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,close_raw,adjustment,fetched_at) VALUES
		(70002,'day','2026-12-16','2026-12-16T07:00:00Z',10,10,'none','2026-12-16T07:00:00Z'),
		(70001,'day','2026-12-15','2026-12-15T07:00:00Z',10,10,'forward','2026-12-15T09:00:00Z'),
		(70001,'day','2026-12-16','2026-12-16T06:00:00Z',10,10,'forward','2026-12-16T06:00:00Z'),
		(70001,'day','2026-12-16','2026-12-16T07:00:00Z',10,11,'forward','2026-12-16T07:00:00Z'),
		(70001,'day','2026-12-16','2026-12-16T07:00:00Z',10,10,'forward','2026-12-16T09:15:00Z')`,
	} {
		if _, err := h.store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"watch", "pool", "topic"} {
		check(kind, "postclose", false)
		check(kind, "intraday", true)
	}
	check("events", "postclose", true)
	check("digest", "postclose", true)
	now = now.Add(3 * time.Hour)
	check("watch", "postclose", true)
}

func TestManualReportScopeAndPrices(t *testing.T) {
	h := newHarness(t)
	for _, q := range []string{
		`INSERT INTO job_definition(id,code) VALUES(800,'workbench_manual_research')`,
		`INSERT INTO job_run(id,job_id,status,target_date,scope_key,session_phase,artifacts) VALUES(801,800,'success','2026-12-16','manual:watch:1','intraday','[{"kind":"manual_research","domain":"watch","subject":"1","results":[{"status":"success","text":"only one"}]}]'),(802,800,'failed','2026-12-16','manual:watch:2','intraday','[]'),(803,800,'success','2026-12-16','manual:topic:copper','intraday','[]')`,
	} {
		if _, err := h.store.OLTP.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	const base = "/api/workbench/manual-research"
	list := arrayValue(t, h.get(t, base+"?kind=watch&subject=1"))
	if len(list) != 1 || mapValue(t, list[0], "run_id") != "801" {
		t.Fatal(list)
	}
	for _, path := range []string{"/802/prices", "/803/prices"} {
		if status, _, _ := h.do(t, http.MethodGet, base+path, nil); status != 400 {
			t.Fatal(path, status)
		}
	}
	if status, _, _ := h.do(t, http.MethodPost, base+"/802/retry", map[string]any{}); status != 400 {
		t.Fatal(status)
	}
	if _, err := h.store.OLTP.Exec(t.Context(), `UPDATE job_run SET scope_key='manual:pool:1' WHERE id=801`); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := h.do(t, http.MethodGet, base+"/801", nil); status == 200 {
		t.Fatal("wrong scope returned")
	}
}
