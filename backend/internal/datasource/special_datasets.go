package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// FundamentalGap records a reporting period skipped during historical fundamental sync.
type FundamentalGap struct {
	ReportPeriod string `json:"report_period"`
	Reason       string `json:"reason"`
}

// FetchFundamentalHistory fetches multi-period financial statements and accepts only
// common reporting periods where all three statements provide valid disclosure dates
// (report_date_ms >= period_end_ms), never synthesizing disclosure dates from period end.
func (c *HithinkClient) FetchFundamentalHistory(ctx context.Context, code string, periods int) ([]FundamentalQuote, []FundamentalGap, error) {
	if !aShareCodeRe.MatchString(code) {
		return nil, nil, fmt.Errorf("基本面代码必须是 A 股完整代码：%s", code)
	}
	if periods <= 0 {
		periods = 8
	}
	fetchStmt := func(path string) (map[int64]map[string]any, error) {
		data, err := c.Get(ctx, path, map[string]string{
			"thscode": code,
			"period":  "quarterly",
			"limit":   strconv.Itoa(periods),
		})
		if err != nil {
			return nil, err
		}
		var resp struct {
			Item []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, err
		}
		byPeriod := make(map[int64]map[string]any, len(resp.Item))
		for _, row := range resp.Item {
			if ms, ok := anyFloat(row["period_end_ms"]); ok && ms > 0 {
				key := int64(ms)
				if _, exists := byPeriod[key]; !exists {
					byPeriod[key] = row
				}
			}
		}
		return byPeriod, nil
	}

	income, err := fetchStmt("/api/a-share/financials/income-statements")
	if err != nil {
		return nil, nil, err
	}
	balance, err := fetchStmt("/api/a-share/financials/balance-sheets")
	if err != nil {
		return nil, nil, err
	}
	cashflow, err := fetchStmt("/api/a-share/financials/cash-flow-statements")
	if err != nil {
		return nil, nil, err
	}

	periodSet := make(map[int64]bool)
	for p := range income {
		periodSet[p] = true
	}
	for p := range balance {
		periodSet[p] = true
	}
	for p := range cashflow {
		periodSet[p] = true
	}
	allPeriods := make([]int64, 0, len(periodSet))
	for p := range periodSet {
		if p > 0 {
			allPeriods = append(allPeriods, p)
		}
	}
	sort.Slice(allPeriods, func(i, j int) bool { return allPeriods[i] > allPeriods[j] })

	var quotes []FundamentalQuote
	var gaps []FundamentalGap
	for _, pms := range allPeriods {
		reportPeriod := msToShanghaiDate(pms)
		inc, ok1 := income[pms]
		bal, ok2 := balance[pms]
		cf, ok3 := cashflow[pms]
		if !ok1 || !ok2 || !ok3 {
			gaps = append(gaps, FundamentalGap{ReportPeriod: reportPeriod, Reason: "三表报告期不齐"})
			continue
		}
		var maxRep int64
		badReportDate := false
		for _, row := range []map[string]any{inc, bal, cf} {
			v, ok := anyFloat(row["report_date_ms"])
			if !ok || int64(v) < pms {
				badReportDate = true
				break
			}
			if int64(v) > maxRep {
				maxRep = int64(v)
			}
		}
		if badReportDate {
			gaps = append(gaps, FundamentalGap{ReportPeriod: reportPeriod, Reason: "三表披露日缺失或非法，未用报告期末替代"})
			continue
		}

		q := FundamentalQuote{
			Code:         code,
			AsOfDate:     msToShanghaiDate(maxRep),
			ReportPeriod: reportPeriod,
		}
		var rev, cost, np, assets, debt, equity *float64
		if v, ok := anyFloat(inc["operating_income"]); ok {
			rev = &v
			q.Revenue = rev
		}
		if v, ok := anyFloat(inc["operating_costs"]); ok {
			cost = &v
		}
		if v, ok := anyFloat(inc["net_profit"]); ok {
			np = &v
			q.NetProfit = np
		}
		if v, ok := anyFloat(cf["act_cash_flow_net"]); ok {
			q.OperatingCashflow = &v
		}
		if v, ok := anyFloat(bal["assets_total"]); ok {
			assets = &v
		}
		if v, ok := anyFloat(bal["total_debt"]); ok {
			debt = &v
		}
		if v, ok := anyFloat(bal["holder_equity_total"]); ok {
			equity = &v
		}
		if np != nil && equity != nil && *equity != 0 {
			v := (*np / *equity) * 100
			q.ROE = &v
		}
		if rev != nil && *rev != 0 && cost != nil {
			v := ((*rev - *cost) / *rev) * 100
			q.GrossMargin = &v
		}
		if assets != nil && *assets != 0 && debt != nil {
			v := (*debt / *assets) * 100
			q.DebtRatio = &v
		}
		summaryBytes, _ := json.Marshal(map[string]any{
			"period":                    inc["period"],
			"fiscal_year":               inc["fiscal_year"],
			"fiscal_period":             inc["fiscal_period"],
			"report_date_ms":            maxRep,
			"period_end_ms":             pms,
			"accounts_receivable":       bal["accounts_receivable"],
			"assets_total":              bal["assets_total"],
			"parent_holder_net_profit":  inc["parent_holder_net_profit"],
			"pay_fixed_assets_etc_cash": cf["pay_fixed_assets_etc_cash"],
			"disclosure_date_basis":     "reported",
			"ratio_basis":               "同一报告期报表推导：净利润/股东权益、(营收-成本)/营收、负债/资产",
		})
		q.RawSummary = string(summaryBytes)
		quotes = append(quotes, q)
	}
	return quotes, gaps, nil
}

// SpecialDatasetRequest describes a whitelisted Hithink auction/anomaly/hot-list query.
type SpecialDatasetRequest struct {
	Capability string   // auction_snapshot | auction_short_term_benchmark | anomaly_list | anomaly_stock | skyrocket_list | hot_stock_list | hot_stock_history | hot_stock_rank_trend
	Code       string   // single thscode
	Codes      []string // batch thscodes
	Stage      string   // live | final
	Date       string   // YYYY-MM-DD
	Period     string   // day | hour
	Tags       []string // LIMIT_UP | LIMIT_DOWN | SHARP_RISE | SHARP_FALL | RAPID_RALLY | RAPID_DECLINE
	Start      string   // YYYY-MM-DD
	End        string   // YYYY-MM-DD
	Limit      int
	Cursor     string
}

type specialDatasetSpec struct {
	path string
}

var specialDatasetSpecs = map[string]specialDatasetSpec{
	"auction_snapshot":             {path: "/api/a-share/prices/call-auction/snapshot"},
	"auction_short_term_benchmark": {path: "/api/a-share/prices/call-auction/short-term-benchmark"},
	"anomaly_list":                 {path: "/api/a-share/special-data/stock-anomalies"},
	"anomaly_stock":                {path: "/api/a-share/special-data/stock-anomaly-reasons"},
	"skyrocket_list":               {path: "/api/a-share/special-data/skyrocket-list"},
	"hot_stock_list":               {path: "/api/a-share/special-data/hot-stocks"},
	"hot_stock_history":            {path: "/api/a-share/special-data/hot-stock-history"},
	"hot_stock_rank_trend":         {path: "/api/a-share/special-data/hot-stock-rank-trend"},
}

// FetchSpecialDataset fetches a whitelisted Hithink special dataset (call auction, anomalies, hot lists)
// with strict parameter validation and business envelope `code == 0` enforcement.
func (c *HithinkClient) FetchSpecialDataset(ctx context.Context, req SpecialDatasetRequest) (json.RawMessage, error) {
	spec, ok := specialDatasetSpecs[req.Capability]
	if !ok {
		return nil, fmt.Errorf("不支持的扶摇特色数据集能力：%s", req.Capability)
	}
	params := map[string]string{}
	switch req.Capability {
	case "auction_snapshot", "auction_short_term_benchmark":
		if len(req.Codes) == 0 || len(req.Codes) > 200 {
			return nil, errors.New("竞价查询必须提供 1–200 个 thscode")
		}
		params["thscodes"] = strings.Join(req.Codes, ",")
		if req.Stage != "" {
			if req.Stage != "live" && req.Stage != "final" {
				return nil, fmt.Errorf("无效竞价阶段：%s", req.Stage)
			}
			params["stage"] = req.Stage
		}
	case "anomaly_list":
		if len(req.Tags) > 0 {
			params["tags"] = strings.Join(req.Tags, ",")
		}
		if req.Date != "" {
			params["date"] = req.Date
		}
		if req.Limit > 0 {
			params["limit"] = strconv.Itoa(req.Limit)
		}
		if req.Cursor != "" {
			params["cursor"] = req.Cursor
		}
	case "anomaly_stock":
		if !aShareCodeRe.MatchString(req.Code) {
			return nil, fmt.Errorf("异动原因查询代码非法：%s", req.Code)
		}
		params["thscode"] = req.Code
		if req.Date != "" {
			params["date"] = req.Date
		}
	case "skyrocket_list", "hot_stock_list":
		if req.Period != "" {
			params["period"] = req.Period
		}
		if req.Date != "" {
			params["date"] = req.Date
		}
		if req.Limit > 0 {
			params["limit"] = strconv.Itoa(req.Limit)
		}
	case "hot_stock_history", "hot_stock_rank_trend":
		if !aShareCodeRe.MatchString(req.Code) {
			return nil, fmt.Errorf("热股历史查询代码非法：%s", req.Code)
		}
		params["thscode"] = req.Code
		if req.Start != "" {
			params["start"] = req.Start
		}
		if req.End != "" {
			params["end"] = req.End
		}
	}
	return c.Get(ctx, spec.path, params)
}
