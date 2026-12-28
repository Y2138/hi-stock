package ops

import (
	"encoding/json"
	"testing"

	"hi-stock/backend/internal/research"
)

func TestResearchChallenge(t *testing.T) {
	for _, raw := range []string{`{"sql":"a","sql":"b"}`, `{"sql":null}`, `{"sql":"a","extra":1}`, `null`} {
		if _, ok := challengeFields(raw, "sql"); ok {
			t.Fatal(raw)
		}
	}
	if _, ok := challengeFields(`{"sql":"q"}`, "sql"); !ok {
		t.Fatal("rejected valid tool")
	}
	in := challengeData(1)
	out := research.Table{Columns: []string{"code", "amount"}, Rows: [][]any{{"A", json.Number("1.1")}, {"B", json.Number("2.07")}}}
	if _, ok := checkAmounts(in, out, 100); !ok {
		t.Fatal("correction rejected")
	}
	if _, ok := checkAmounts(in, out, 1); ok {
		t.Fatal("wrong unit")
	}
	trials := []challengeTrial{{Round: 1, Initial: true, Corrected: true, Reviewed: true}, {Round: 2, Initial: true, Corrected: true, Reviewed: true}, {Round: 3, Initial: true, Corrected: true, Reviewed: true}}
	if challengeTier(false, trials) != "unqualified" || challengeTier(true, trials) != "review" || challengeTier(true, trials[:1]) != "reading" {
		t.Fatal("invalid tier")
	}
	trials[1].Reviewed = false
	if challengeTier(true, trials) != "research" {
		t.Fatal("audit not gated")
	}
	trials[2].Corrected = false
	if challengeTier(true, trials) != "reading" {
		t.Fatal("correction not gated")
	}
}
