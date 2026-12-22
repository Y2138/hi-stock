package datasource

import (
	"encoding/json"
	"testing"
)

func TestSupplementCrossCheck(t *testing.T) {
	q := FundamentalQuote{Code: "600000.SH", ReportPeriod: "2023-12-31", RawSummary: `{"parent_holder_net_profit":123,"assets_total":400}`}
	r := map[string]any{"SECUCODE": q.Code, "CURRENCY": "CNY", "NOTICE_DATE": "2024-03-31 00:00:00", "UPDATE_DATE": "2024-04-01 00:00:00", "REPORT_DATE": "2023-12-31 00:00:00", "PARENTNETPROFIT": 123.0, "KCFJCXSYJLR": -3.0, "TOTAL_ASSETS": 400.0, "INVENTORY": 22.0, "CONTRACT_LIAB": 0.0, "ACCOUNTS_RECE": 10.0}
	for k, v := range map[string]any{"SECUCODE": "000001.SZ", "CURRENCY": "USD", "UPDATE_DATE": "2099-01-01 00:00:00", "REPORT_DATE": "2023-09-30 00:00:00", "PARENTNETPROFIT": 122.0, "KCFJCXSYJLR": nil} {
		old := r[k]
		r[k] = v
		before := q.RawSummary
		if mergeSupplement(&q, r, mainReport, "url") || q.RawSummary != before {
			t.Fatal(k)
		}
		r[k] = old
	}
	if !mergeSupplement(&q, r, mainReport, "url") || !mergeSupplement(&q, r, balanceReport, "balance") {
		t.Fatal(q)
	}
	var m map[string]any
	if json.Unmarshal([]byte(q.RawSummary), &m) != nil || m["contract_liabilities"] != 0.0 || m["deducted_parent_profit"] != -3.0 || m["inventory"] != 22.0 {
		t.Fatal(m)
	}
	q.RawSummary = `{"assets_total":400}`
	r["CONTRACT_LIAB"] = nil
	m = nil
	if !mergeSupplement(&q, r, balanceReport, "balance") || json.Unmarshal([]byte(q.RawSummary), &m) != nil || m["contract_liabilities"] != nil || m["inventory"] != 22.0 {
		t.Fatal(q)
	}
	r["TOTAL_ASSETS"] = 401.0
	if mergeSupplement(&q, r, balanceReport, "balance") {
		t.Fatal("conflict accepted")
	}
}
