package datasource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFuturesDeliveryMonth(t *testing.T) {
	for _, tc := range []struct{ code, anchor, want string }{
		{"CU2701.SHFE", "", "202701"},
		{"TA001.CZC", "2029-12-31", "203001"},
		{"TA001.CZC", "", ""},
		{"TA001.CZC", "2026-12-31", ""},
	} {
		c := FuturesContract{Code: tc.code, EndDate: tc.anchor}
		if got, err := c.ContractMonth(); got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("ContractMonth(%+v) = %q, %v, want %q", c, got, err, tc.want)
		}
	}
}

func TestFuturesPayloadFailures(t *testing.T) {
	timestamp := time.Date(2026, 12, 7, 0, 0, 0, 0, shanghaiLoc).UnixMilli()
	for _, tc := range []struct {
		name, body string
		business   bool
	}{
		{"business", `{"code":3000,"data":{"item":[]}}`, true},
		{"missing items", `{"code":0,"data":{"item":null}}`, false},
		{"inconsistent OHLC", fmt.Sprintf(`{"code":0,"data":{"item":[{"timestamp":%d,"open_price":100,"high_price":95,"low_price":90,"close_price":91}]}}`, timestamp), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.body) }))
			defer server.Close()
			client := NewHithinkClient(server.URL, "fixture-key")
			bar, err := client.FetchFuturesDailyBar(context.Background(), "CU2701.SHFE", "2026-12-07")
			var business *HithinkEnvelopeError
			var invalid *FuturesDataError
			if bar != nil || errors.As(err, &business) != tc.business || errors.As(err, &invalid) == tc.business {
				t.Fatalf("got bar=%v err=%v", bar, err)
			}
		})
	}
}
