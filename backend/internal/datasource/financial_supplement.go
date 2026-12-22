package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"
)

const mainReport = "RPT_F10_FINANCE_MAINFINADATA"
const balanceReport = "RPT_F10_FINANCE_GBALANCE"

var financialBalances = map[string]string{"银行": "RPT_F10_FINANCE_BBALANCE", "证券": "RPT_F10_FINANCE_SBALANCE", "保险": "RPT_F10_FINANCE_IBALANCE"}

// SupplementFinancialHistory only adds matched fields. Never substitute consolidated profit for parent profit.
func SupplementFinancialHistory(ctx context.Context, code string, quotes []FundamentalQuote) []FundamentalGap {
	if !aShareCodeRe.MatchString(code) {
		return []FundamentalGap{{Reason: "无效股票代码"}}
	}
	var gaps []FundamentalGap
	balance := balanceReport
	for _, table := range []string{mainReport, balanceReport} {
		if table == balanceReport {
			table = balance
		}
		query := url.Values{"reportName": {table}, "columns": {"ALL"}, "filter": {fmt.Sprintf(`(SECURITY_CODE="%s")`, code[:6])}, "sortColumns": {"REPORT_DATE"}, "sortTypes": {"-1"}, "pageSize": {"16"}, "source": {"WEB"}, "client": {"WEB"}}
		endpoint := "https://datacenter-web.eastmoney.com/api/data/v1/get?" + query.Encode()
		rows, err := readSupplement(ctx, endpoint)
		if err != nil {
			gaps = append(gaps, FundamentalGap{Reason: table + " 请求或解析失败"})
			continue
		}
		for i := range quotes {
			q := &quotes[i]
			r := rows[q.ReportPeriod]
			if table == mainReport && r["SECUCODE"] == code {
				kind, _ := r["ORG_TYPE"].(string)
				if special := financialBalances[kind]; special != "" {
					balance = special
				}
			}
			if !mergeSupplement(q, r, table, endpoint) {
				gaps = append(gaps, FundamentalGap{ReportPeriod: q.ReportPeriod, Reason: table + " 缺字段、版本或金额不匹配"})
			}
		}
	}
	return gaps
}

func readSupplement(ctx context.Context, endpoint string) (map[string]map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var env struct {
		Success bool
		Code    *int
		Result  struct{ Data []map[string]any }
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env) != nil || !env.Success || env.Code == nil || *env.Code != 0 || len(env.Result.Data) == 0 {
		return nil, fmt.Errorf("invalid supplement")
	}
	rows := map[string]map[string]any{}
	for _, r := range env.Result.Data {
		p := supplementDate(r["REPORT_DATE"])
		if _, dup := rows[p]; dup {
			rows[p] = nil
		} else {
			rows[p] = r
		}
	}
	return rows, nil
}

func supplementDate(v any) string {
	s, _ := v.(string)
	t, err := time.Parse(time.DateTime, s)
	if err != nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

func mergeSupplement(q *FundamentalQuote, r map[string]any, table, endpoint string) bool {
	notice, updated := supplementDate(r["NOTICE_DATE"]), supplementDate(r["UPDATE_DATE"])
	if r["SECUCODE"] != q.Code || r["CURRENCY"] != "CNY" || supplementDate(r["REPORT_DATE"]) != q.ReportPeriod || notice < q.ReportPeriod || updated < notice || updated > time.Now().In(time.FixedZone("CST", 28800)).Format(time.DateOnly) {
		return false
	}
	var m map[string]any
	if json.Unmarshal([]byte(q.RawSummary), &m) != nil || m == nil {
		return false
	}
	key, check := "parent_holder_net_profit", "PARENTNETPROFIT"
	if table != mainReport {
		key, check = "assets_total", "TOTAL_ASSETS"
		if table != balanceReport {
			kind, _ := r["ORG_TYPE"].(string)
			if financialBalances[kind] != table {
				return false
			}
			m["financial_sector"] = kind
		}
	}
	a, ok := anyFloat(m[key])
	b, valid := anyFloat(r[check])
	if !ok || !valid || math.Abs(a-b) > 0.01 {
		return false
	}
	if table == mainReport {
		v, ok := anyFloat(r["KCFJCXSYJLR"])
		if !ok {
			return false
		}
		m["deducted_parent_profit"] = v
		m["filing_url"], m["filing_date"], m["profit_updated"] = endpoint, notice, updated
	} else {
		for field, k := range map[string]string{"inventory": "INVENTORY", "contract_liabilities": "CONTRACT_LIAB", "accounts_receivable": "ACCOUNTS_RECE"} {
			if v, ok := anyFloat(r[k]); ok && v >= 0 {
				if old, exists := anyFloat(m[field]); exists && math.Abs(old-v) > 0.01 {
					return false
				}
				m[field] = v
			} else if r[k] != nil {
				return false
			}
		}
		m["balance_url"], m["balance_updated"] = endpoint, updated
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return false
	}
	q.RawSummary = string(raw)
	// Optional balance fields can be absent. The financial panel exposes each gap.
	return true
}
