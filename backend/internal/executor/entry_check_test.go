package executor

import (
	"strings"
	"testing"
	"time"
)

func TestEntryRowsManualAndGaps(t *testing.T) {
	const code = "600001.SH"
	now := time.Date(2026, 12, 22, 15, 20, 0, 0, marketTZ)
	at := now.Add(-20 * time.Minute)
	v := 100.0
	stock := manualStock{Code: code, Price: 11, AsOf: at, Facts: manualStockFacts{Price: &marketBar{Code: code, Name: code, At: at, Close: 11}, Volume: &v}}
	facts := map[string]any{"name": "甲", "eligible": true, "sources": []map[string]any{{"eligible": true, "status": "pending"}}}
	targets := map[string]manualTarget{code: {Code: code, AgentID: 2, VersionID: 3, ModelID: 4, Tools: []string{"market"}, Facts: facts}}
	check := func(request string, want string) {
		t.Helper()
		rows, focus := entryRows(targets, map[string]manualStock{code: stock}, []string{code}, "2026-12-22", "postclose", now, request)
		if len(rows) != 1 || rows[0]["name"] != "甲" || rows[0]["decision"] != want || (len(focus) == 1) != (request != "" && want != "blocked") {
			t.Fatal(rows, focus)
		}
		md, err := entryReport(rows, "postclose")
		if !strings.Contains(md, "非当前买点") || (err != nil) != (want == "blocked") {
			t.Fatal(md, err)
		}
	}
	check("", "observe")
	check(code, "observe")
	facts["eligible"] = false
	check(code, "blocked")
	facts["eligible"] = true
	v = 0
	check(code, "blocked")
	v = 100
	stock.AsOf = at.AddDate(0, 0, -1)
	check(code, "blocked")
}
