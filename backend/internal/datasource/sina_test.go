package datasource

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type sinaFixture string

func (s sinaFixture) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(s)))}, nil
}

func TestSina30mTurnover(t *testing.T) {
	for _, amount := range []string{`"59859238912.0000"`, `59859238912`, `null`, `-1`, `"NaN"`} {
		client := &http.Client{Transport: sinaFixture(`var=([{"day":"2026-12-14 13:30:00","open":"1","high":"2","low":"1","close":"2","volume":"123","amount":` + amount + `}]);`)}
		rows, err := FetchSina30mBars(t.Context(), client, "000001.SH", 16)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		got := rows[0].Turnover
		if strings.Contains(amount, "59859238912") {
			if got == nil || *got != 59859238912 {
				t.Fatal(amount, got)
			}
		} else if got != nil {
			t.Fatal(amount, got)
		}
	}
}
