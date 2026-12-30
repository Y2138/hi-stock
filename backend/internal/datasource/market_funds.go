package datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type MarketFundFact struct {
	Metric, Series, Unit, SourceURL string
	Value                           float64
	FetchedAt                       time.Time
}

func FetchMarketFunds(ctx context.Context, date string) ([]MarketFundFact, []string) {
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return fetchMarketFunds(ctx, date, client)
}

func fetchMarketFunds(ctx context.Context, date string, client *http.Client) ([]MarketFundFact, []string) {
	compact := strings.ReplaceAll(date, "-", "")
	const sse = "https://www.sse.com.cn/"
	const szse = "https://www.szse.cn/"
	const szfund = "https://fund.szse.cn/"
	const hkex = "https://www.hkex.com.hk/"
	request := func(endpoint, referer string, params url.Values, dest any) error {
		if len(params) > 0 {
			endpoint += "?" + params.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Referer", referer)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		res, err := client.Do(req)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errors.New("请求超时")
			}
			return errors.New("交易所请求失败")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("HTTP %d", res.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		if err != nil {
			return errors.New("读取响应失败")
		}
		if len(bytes.Trim(body, "\x00 \t\r\n")) == 0 {
			return errors.New("交易所响应为空或全为零字节")
		}
		if strings.HasPrefix(endpoint, hkex) {
			var ok bool
			_, body, ok = bytes.Cut(body, []byte("="))
			if !ok {
				return errors.New("港交所响应无效")
			}
		}
		if err := json.Unmarshal(bytes.TrimSuffix(bytes.TrimSpace(body), []byte(";")), dest); err != nil {
			return errors.New("交易所响应格式异常")
		}
		return nil
	}
	parse := func(s string) (float64, bool) {
		v, e := strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64)
		return v, e == nil && v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	out := []MarketFundFact{}
	gaps := []string{}
	gap := func(label string, err error) {
		reason := date + " 无匹配的有效记录"
		if err != nil {
			reason = err.Error()
		}
		gaps = append(gaps, label+"："+reason)
	}
	add := func(metric, series, unit, source string, value float64) {
		out = append(out, MarketFundFact{metric, series, unit, source, value, time.Now().UTC()})
	}
	var shMargin struct {
		Result []struct {
			Date    string      `json:"opDate"`
			Balance json.Number `json:"rzye"`
			Code    *string     `json:"stockCode"`
		}
	}
	err := request("https://query.sse.com.cn/marketdata/tradedata/queryMargin.do", sse, url.Values{"beginDate": {compact}, "endDate": {compact}, "tabType": {""}, "stockCode": {""}, "isPagination": {"true"}}, &shMargin)
	if err == nil && len(shMargin.Result) == 1 && shMargin.Result[0].Date == compact && shMargin.Result[0].Code == nil {
		if v, ok := parse(shMargin.Result[0].Balance.String()); ok {
			add("margin_balance", "SH", "CNY", sse+"market/othersdata/margin/sum/", v)
		}
	}
	if len(out) == 0 {
		gap("上交所融资余额缺失", err)
	}
	var szMargin []struct {
		Metadata struct{ Subname string }
		Data     []struct {
			Balance string `json:"jrrzye"`
		}
	}
	before := len(out)
	err = request(szse+"api/report/ShowReport/data", szse, url.Values{"SHOWTYPE": {"JSON"}, "CATALOGID": {"1837_xxpl"}, "TABKEY": {"tab1"}, "txtDate": {date}}, &szMargin)
	if err == nil && len(szMargin) > 0 && szMargin[0].Metadata.Subname == date && len(szMargin[0].Data) == 1 {
		if v, ok := parse(szMargin[0].Data[0].Balance); ok {
			add("margin_balance", "SZ", "CNY", szse+"disclosure/margin/margin/index.html", v*1e8)
		}
	}
	if len(out) == before {
		gap("深交所融资余额缺失", err)
	}
	var stockConnect []struct {
		Date, Market string
		TradingDay   int
		Content      []struct {
			Table struct {
				Schema [][]string
				Tr     []struct{ Td [][]string }
			}
		}
	}
	hkURL := hkex + "eng/csm/DailyStat/data_tab_daily_" + compact + "e.js"
	err = request(hkURL, hkex, nil, &stockConnect)
	for _, market := range []struct{ name, code string }{{"SSE Northbound", "SH"}, {"SZSE Northbound", "SZ"}} {
		before = len(out)
		if err != nil {
			// Both mainland exchanges publish their own northbound total in
			// 100 million CNY (not HKEX's million CNY). Never use ETF-only turnover.
			var amount, source string
			var fallbackErr error
			if market.code == "SH" {
				var report struct {
					Result []struct{ TradeDate, TotalAmount string }
				}
				source = sse + "services/hkexsc/hgtscsj/hgtcjgk/"
				fallbackErr = request("https://query.sse.com.cn/commonSoaQuery.do", source, url.Values{"sqlId": {"FW_HGTZL_HGTSCSJ_HGTCJGK_MRTJ"}, "tradeDate": {compact}}, &report)
				if fallbackErr == nil && len(report.Result) == 1 && report.Result[0].TradeDate == compact {
					amount = report.Result[0].TotalAmount
				}
			} else {
				var report []struct {
					Metadata struct{ CatalogID, Subname, TabKey string }
					Data     []struct{ Label, Total string }
				}
				source = szse + "szhk/szhktradeinfo/szdaily/index.html"
				fallbackErr = request(szse+"api/report/ShowReport/data", source, url.Values{"SHOWTYPE": {"JSON"}, "CATALOGID": {"SGT_SGTJYRB"}, "TABKEY": {"tab1"}, "txtDate": {date}}, &report)
				if fallbackErr == nil && len(report) > 0 && report[0].Metadata.CatalogID == "SGT_SGTJYRB" && report[0].Metadata.Subname == date && report[0].Metadata.TabKey == "tab1" {
					for _, row := range report[0].Data {
						if row.Label == "当日交易总额（亿元人民币）" {
							amount = row.Total
							break
						}
					}
				}
			}
			if v, ok := parse(amount); ok && !math.IsInf(v*1e8, 0) {
				add("northbound_turnover", market.code, "CNY", source, v*1e8)
			} else {
				gap(market.code+" 北向总成交额缺失（港交所 "+err.Error()+"，本所日报）", fallbackErr)
			}
			continue
		}
		for _, tab := range stockConnect {
			if tab.Date != date || tab.Market != market.name || tab.TradingDay != 1 || len(tab.Content) == 0 {
				continue
			}
			tbl := tab.Content[0].Table
			if len(tbl.Schema) == 0 || len(tbl.Schema[0]) == 0 || tbl.Schema[0][0] != "Total Turnover" || len(tbl.Tr) == 0 || len(tbl.Tr[0].Td) != 1 || len(tbl.Tr[0].Td[0]) != 1 {
				continue
			}
			if v, ok := parse(tbl.Tr[0].Td[0][0]); ok {
				add("northbound_turnover", market.code, "CNY", hkURL, v*1e6)
				break
			}
		}
		if len(out) == before {
			gap(market.code+" 北向总成交额缺失", err)
		}
	}
	var shETF struct {
		PageHelp struct {
			Total int
			Data  []struct {
				Date   string `json:"STAT_DATE"`
				Code   string `json:"SEC_CODE"`
				Shares string `json:"TOT_VOL"`
			}
		}
	}
	before = len(out)
	err = request("https://query.sse.com.cn/commonQuery.do", sse, url.Values{"isPagination": {"true"}, "sqlId": {"COMMON_SSE_ZQPZ_ETFZL_XXPL_ETFGM_SEARCH_L"}, "STAT_DATE": {date}, "pageHelp.pageSize": {"3000"}, "pageHelp.pageNo": {"1"}, "pageHelp.beginPage": {"1"}, "pageHelp.endPage": {"1"}}, &shETF)
	if err == nil {
		seen := map[string]bool{}
		for _, row := range shETF.PageHelp.Data {
			if row.Date != date || len(row.Code) != 6 || strings.Trim(row.Code, "0123456789") != "" || seen[row.Code] {
				continue
			}
			if v, ok := parse(row.Shares); ok {
				add("etf_shares", row.Code+".SH", "shares", sse+"assortment/fund/etf/list/scale/", v*1e4)
				seen[row.Code] = true
			}
		}
	}
	if len(out) > before && len(out)-before < shETF.PageHelp.Total {
		gaps = append(gaps, fmt.Sprintf("上交所 ETF 份额覆盖不足：%d/%d", len(out)-before, shETF.PageHelp.Total))
	} else if len(out) == before {
		gap("上交所 ETF 份额覆盖不足", err)
	}
	// The exchange's point-in-time history is per fund. Sample representative broad-market Shenzhen ETFs.
	for _, code := range []string{"159915", "159919", "159922", "159949", "159967"} {
		var szETF []struct {
			Data []struct {
				Date   string `json:"size_date"`
				Code   string `json:"fund_code"`
				Shares string `json:"current_size"`
			}
		}
		before = len(out)
		err = request(szfund+"api/report/ShowReport/data", szfund+"marketdata/fundslist/index.html", url.Values{"SHOWTYPE": {"JSON"}, "CATALOGID": {"fund_jjgm"}, "TABKEY": {"tab1"}, "txtStart": {date}, "txtEnd": {date}, "txtDm": {code}}, &szETF)
		if err == nil && len(szETF) > 0 {
			for _, row := range szETF[0].Data {
				if row.Code == code && row.Date == date {
					if v, ok := parse(row.Shares); ok {
						add("etf_shares", code+".SZ", "shares", szfund+"marketdata/fundslist/index.html", v*1e4)
						break
					}
				}
			}
		}
		if len(out) == before {
			gap(code+".SZ ETF 份额缺失", err)
		}
	}
	return out, gaps
}
