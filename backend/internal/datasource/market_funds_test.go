package datasource

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fundFixture string

type exchangeDailyFixture struct{ stale bool }

func (f exchangeDailyFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	status, body := 200, `[]`
	switch {
	case r.URL.Host == "www.hkex.com.hk":
		status = 403
	case q.Get("sqlId") == "FW_HGTZL_HGTSCSJ_HGTCJGK_MRTJ" && q.Get("tradeDate") == "20261228":
		body = `{"result":[{"tradeDate":"20261228","totalAmount":"691.78","etfTotalAmount":"17.55"}]}`
		if f.stale {
			body = strings.ReplaceAll(body, "20261228", "20261225")
		}
	case q.Get("CATALOGID") == "SGT_SGTJYRB" && q.Get("txtDate") == "2026-12-28":
		body = `[{"metadata":{"catalogid":"SGT_SGTJYRB","subname":"2026-12-28","tabkey":"tab1"},"data":[{"label":"当日ETF交易总额（亿元人民币）","total":"20.66"},{"label":"当日交易总额（亿元人民币）","total":"739.97"}]}]`
		if f.stale {
			body = strings.ReplaceAll(body, "2026-12-28", "2026-12-25")
		}
	case q.Get("CATALOGID") == "fund_jjgm" && q.Get("txtStart") == "2026-12-28" && q.Get("txtEnd") == "2026-12-28":
		body = `[{"data":[{"size_date":"2026-12-28","fund_code":"159915","current_size":"5,000"}]}]`
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMarketFundsExchangeDailyFallback(t *testing.T) {
	for _, stale := range []bool{false, true} {
		facts, gaps := fetchMarketFunds(t.Context(), "2026-12-28", &http.Client{Transport: exchangeDailyFixture{stale}})
		if len(facts) == 0 || facts[len(facts)-1].Value != 5000e4 || facts[len(facts)-1].Series != "159915.SZ" {
			t.Fatal(facts, gaps)
		}
		if stale {
			if len(facts) != 1 || strings.Count(strings.Join(gaps, " "), "HTTP 403") != 2 {
				t.Fatal(facts, gaps)
			}
		} else if len(facts) != 3 || facts[0].Series != "SH" || facts[0].Value != 691.78e8 || facts[1].Series != "SZ" || facts[1].Value != 739.97e8 || strings.Contains(strings.Join(gaps, " "), "北向") {
			t.Fatal(facts, gaps)
		}
	}
}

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
