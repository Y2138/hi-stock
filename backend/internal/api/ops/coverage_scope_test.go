package ops

import (
	"hi-stock/backend/internal/research"
	"testing"
)

func TestReportCoverageKeepsDistinctOriginalInputs(t *testing.T) {
	scope := research.Scope{RunID: 1, Grant: research.TrendGrant}
	request := &research.BarRequest{Codes: []string{"private_code"}, Kind: "stock", Dataset: "daily_bars"}
	projection := &research.BarProjection{Table: research.Table{Rows: [][]any{{"private cells"}}}, Coverage: research.BarCoverage{
		OpenDays: []string{"2026-12-21", "2026-12-23"}, Instruments: 3, MissingRows: 1, MissingPrevClose: 2, MissingCodes: []string{"private_code"},
	}}
	cohort := &research.Membership{Board: "881146.TI", Members: []string{"private_member"}, Expected: 4, Effective: "2026-12-21"}
	first := research.Evidence{Scope: scope, Handle: "r_first", Request: request, Rows: 8, Projection: projection, Cohort: cohort}
	second := first
	second.Request = &research.BarRequest{Codes: []string{"another_private_code"}, Kind: "index", Dataset: "intraday_30m"}
	second.Projection = &research.BarProjection{Coverage: research.BarCoverage{OpenDays: []string{"2026-12-18", "2026-12-22"}, Instruments: 2}}
	second.Handle = "r_second"
	second.Rows = 5
	second.Cohort = nil
	other := first
	other.Scope.RunID = 2
	other.Request = &research.BarRequest{Codes: []string{"private_code"}, Kind: "board", Dataset: "wrong_run_dataset"}
	derived := first
	derived.Handle = "r_derived"
	derived.Rows = 4
	derived.Analysis = &research.Analysis{SQL: "SELECT private_cells FROM secret_table", Inputs: []string{"r_first", "r_second"}}
	withoutProjection := first
	withoutProjection.Handle = "r_unprojected"
	withoutProjection.Projection = nil
	withoutRequest := first
	withoutRequest.Handle = "r_unbound"
	withoutRequest.Request = nil
	rows := reportCoverage(research.Shadow{Scope: scope, Evidence: map[string]research.Evidence{
		"z-first": first, "a-second": second, "cross-branch": other, "derived": derived, "unprojected": withoutProjection, "unbound": withoutRequest,
	}})
	want := []map[string]any{
		{"kind": "index", "dataset": "intraday_30m", "instruments": 2, "rows": 5, "first": "2026-12-18", "last": "2026-12-22", "missing_rows": 0, "missing_prev_close": 0},
		{"kind": "stock", "dataset": "daily_bars", "instruments": 3, "rows": 8, "first": "2026-12-21", "last": "2026-12-23", "missing_rows": 1, "missing_prev_close": 2,
			"board": "881146.TI", "effective": "2026-12-21", "expected": 4},
	}
	if got, expected := marshalJSON(rows), marshalJSON(want); got != expected {
		t.Fatalf("coverage = %s; want %s", got, expected)
	}
}

func TestAuditDenominator(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	path := researchPath + "audit"
	execSQL(t, h.store, `INSERT INTO job_run(id,scope_key,status) VALUES(700,'market_shadow','failed'),(701,'global','success'),(702,'chip_shadow','success'),(703,'relay_shadow','partial')`)
	for _, q := range []string{"", "?through=1&limit=11", "?through=0"} {
		if status, _ := requestJSON(t, h.mux, "POST", path+q, nil); status != 400 {
			t.Fatal(status, q)
		}
	}
	status, v := requestJSON(t, h.mux, "POST", path+"?through=702", nil)
	m := asMap(t, v)
	counts := asMap(t, m["counts"])
	if status != 200 || m["attempts"] != float64(2) || counts["not_successful"] != float64(1) || counts["unavailable"] != float64(1) || m["quality_assessed"] != false || m["production_authorized"] != false {
		t.Fatal(status, v)
	}
}
