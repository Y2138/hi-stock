package datasource

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fundFixture string

func (hk fundFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := 200, `[]`
	switch r.URL.Host {
	case "www.hkex.com.hk":
		body = string(hk)
	case "query.sse.com.cn":
		if r.URL.Path == "/commonQuery.do" {
			status, body = 503, "upstream diagnostic"
		} else {
			body = `{"result":[{"opDate":"20261215","rzye":11}]}`
		}
	case "www.szse.cn":
		body = `[{"metadata":{"subname":"2026-12-16"},"data":[{"jrrzye":"2.5"}]}]`
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMarketFundsRejectsStaleAndPartiallyDecodedRows(t *testing.T) {
	const north = `{"date":"2026-12-16","market":"SSE Northbound","tradingDay":1,"content":[{"table":{"schema":[["Total Turnover"]],"tr":[{"td":[["1,200"]]}]}}]}`
	for _, tc := range []struct{ body, reason string }{
		{"\x00\x00", "全为零字节"},
		{`tabData = [` + north + `,{"tradingDay":"bad"}]`, "响应格式异常"},
		{`tabData = [` + north + `];`, ""},
	} {
		facts, gaps := fetchMarketFunds(context.Background(), "2026-12-16", &http.Client{Transport: fundFixture(tc.body)})
		text := strings.Join(gaps, "\n")
		if !strings.Contains(text, "上交所融资余额缺失：2026-12-16 无匹配") || !strings.Contains(text, "HTTP 503") || strings.Contains(text, "upstream diagnostic") || len(facts) == 0 || facts[0].Series != "SZ" || facts[0].Value != 2.5e8 {
			t.Fatalf("facts=%v gaps=%v", facts, gaps)
		}
		if tc.reason != "" {
			if len(facts) != 1 || strings.Count(text, tc.reason) != 2 {
				t.Fatalf("unexpected partial response %v %v", facts, gaps)
			}
		} else if len(facts) != 2 || facts[1].Metric != "northbound_turnover" || facts[1].Value != 1.2e9 {
			t.Fatalf("missing valid turnover %v", facts)
		}
	}
}
