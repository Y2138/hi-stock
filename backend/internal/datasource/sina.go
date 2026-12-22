package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// FetchSina30mBars fetches recent 30-minute bars from Sina public K-line API
// for a given A-share stock or index code (e.g., 000001.SH, 399006.SZ).
func FetchSina30mBars(ctx context.Context, client *http.Client, code string, limit int) ([]BarRecord, error) {
	symbol, ok := toSinaSymbol(code)
	if !ok {
		return nil, fmt.Errorf("unsupported sina symbol: %s", code)
	}
	if limit <= 0 || limit > 240 {
		limit = 48
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	u := fmt.Sprintf(
		"https://quotes.sina.cn/cn/api/jsonp_v2.php/var=/CN_MarketDataService.getKLineData?symbol=%s&scale=30&ma=no&datalen=%d",
		url.QueryEscape(symbol), limit,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://finance.sina.com.cn/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sina 30m HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(string(raw))
	start := strings.Index(body, "[")
	end := strings.LastIndex(body, "]")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("sina 30m returned non-array payload")
	}
	var items []struct {
		Day    string `json:"day"`
		Open   string `json:"open"`
		High   string `json:"high"`
		Low    string `json:"low"`
		Close  string `json:"close"`
		Volume string `json:"volume"`
		Amount any    `json:"amount"`
	}
	if err := json.Unmarshal([]byte(body[start:end+1]), &items); err != nil {
		return nil, err
	}
	bars := make([]BarRecord, 0, len(items))
	for _, it := range items {
		at, err := time.ParseInLocation("2006-01-02 15:04:05", it.Day, shanghaiLoc)
		if err != nil {
			continue
		}
		o, err1 := strconv.ParseFloat(it.Open, 64)
		h, err2 := strconv.ParseFloat(it.High, 64)
		l, err3 := strconv.ParseFloat(it.Low, 64)
		c, err4 := strconv.ParseFloat(it.Close, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || c <= 0 {
			continue
		}
		var volPtr *float64
		if v, err := strconv.ParseFloat(it.Volume, 64); err == nil {
			volPtr = &v
		}
		barDate := at.Format("2006-01-02")
		barTime := at.Format(time.RFC3339)
		var turnover *float64
		if amount, ok := anyFloat(it.Amount); ok && amount >= 0 {
			turnover = &amount
		}
		bars = append(bars, BarRecord{
			Freq:       "30m",
			BarDate:    barDate,
			BarTime:    barTime,
			Open:       o,
			High:       h,
			Low:        l,
			Close:      c,
			Volume:     volPtr,
			Turnover:   turnover,
			Adjustment: "none",
			Channel:    "sina",
		})
	}
	return bars, nil
}

func toSinaSymbol(code string) (string, bool) {
	code = strings.ToUpper(strings.TrimSpace(code))
	parts := strings.Split(code, ".")
	if len(parts) != 2 || len(parts[0]) != 6 {
		return "", false
	}
	switch parts[1] {
	case "SH":
		return "sh" + parts[0], true
	case "SZ":
		return "sz" + parts[0], true
	case "BJ":
		return "bj" + parts[0], true
	default:
		return "", false
	}
}

// SHFEContractDaily represents a daily futures contract row from SHFE official JSON.
type SHFEContractDaily struct {
	Code           string
	Name           string
	ProductCode    string
	ContractMonth  string
	Open           float64
	High           float64
	Low            float64
	Close          float64
	Settlement     float64
	PrevSettlement float64
	Volume         float64
	OpenInterest   float64
}

// FetchSHFEDailyContracts downloads daily contract data for a tradeDate (YYYY-MM-DD) from SHFE.
func FetchSHFEDailyContracts(ctx context.Context, client *http.Client, tradeDate string) ([]SHFEContractDaily, error) {
	compact := strings.ReplaceAll(strings.TrimSpace(tradeDate), "-", "")
	if len(compact) != 8 {
		return nil, fmt.Errorf("invalid tradeDate: %s", tradeDate)
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	endpoint := fmt.Sprintf("https://www.shfe.com.cn/data/tradedata/future/dailydata/kx%s.dat", compact)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "application/json,text/plain,*/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("SHFE %s daily file not found (404)", tradeDate)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("SHFE daily HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var payload struct {
		Rows []map[string]any `json:"o_curinstrument"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	var out []SHFEContractDaily
	for _, r := range payload.Rows {
		prodRaw := strings.ToLower(strings.TrimSpace(anyStr(r["PRODUCTGROUPID"])))
		if prodRaw == "" {
			prodRaw = strings.ToLower(strings.TrimSpace(anyStr(r["PRODUCTID"])))
		}
		prod := strings.Split(prodRaw, "_")[0]
		month := strings.TrimSpace(anyStr(r["DELIVERYMONTH"]))
		if len(prod) == 0 || len(month) != 4 {
			continue
		}
		closeP, okC := anyFloat(r["CLOSEPRICE"])
		settle, okS := anyFloat(r["SETTLEMENTPRICE"])
		if !okC && !okS {
			continue
		}
		if closeP <= 0 {
			closeP = settle
		}
		if closeP <= 0 {
			continue
		}
		openP, _ := anyFloat(r["OPENPRICE"])
		highP, _ := anyFloat(r["HIGHESTPRICE"])
		lowP, _ := anyFloat(r["LOWESTPRICE"])
		if openP <= 0 {
			openP = closeP
		}
		if highP <= 0 {
			highP = closeP
		}
		if lowP <= 0 {
			lowP = closeP
		}
		prevSettle, _ := anyFloat(r["PRESETTLEMENTPRICE"])
		vol, _ := anyFloat(r["VOLUME"])
		oi, _ := anyFloat(r["OPENINTEREST"])
		code := strings.ToUpper(prod+month) + ".SHF"
		out = append(out, SHFEContractDaily{
			Code:           code,
			Name:           strings.TrimSpace(anyStr(r["PRODUCTNAME"])) + month,
			ProductCode:    strings.ToUpper(prod),
			ContractMonth:  month,
			Open:           openP,
			High:           highP,
			Low:            lowP,
			Close:          closeP,
			Settlement:     settle,
			PrevSettlement: prevSettle,
			Volume:         vol,
			OpenInterest:   oi,
		})
	}
	return out, nil
}

// FetchLiveQuotesCached returns fresh live quotes via LiveRelay (backward-compatible wrapper).
func FetchLiveQuotesCached(ctx context.Context, store *storage.Store, codes []string, kind string) (map[string]SnapshotQuote, error) {
	var res RelayResult[string, SnapshotQuote]
	switch kind {
	case "index", "board", "sector":
		res = RelayIndexQuotes(ctx, store, codes, false)
	default:
		res = relayQuotesByKind(ctx, store, codes, kind, false, defaultStockRelay)
	}
	if res.Meta.Freshness == FreshnessFallback && len(res.Items) == 0 && res.Meta.Warning != "" {
		return res.Items, fmt.Errorf("%s", res.Meta.Warning)
	}
	return res.Items, nil
}
