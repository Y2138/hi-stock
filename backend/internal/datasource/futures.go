package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const FuturesSource = "hithink_futures"

type FuturesContract struct {
	Code       string `json:"thscode"`
	Name       string `json:"name"`
	Product    string `json:"variety_code"`
	Exchange   string `json:"exchange_code"`
	ListedDate string `json:"list_date"`
	EndDate    string `json:"end_date"`
	LastTrade  string `json:"last_trade_date"`
}

var listedFuturesCode = regexp.MustCompile(`^([A-Z]+)([0-9]{3,4})\.[A-Z0-9]+$`)

func (c FuturesContract) ActiveOn(product, target string) bool {
	m := listedFuturesCode.FindStringSubmatch(c.Code)
	if len(m) == 0 || m[1] != product || !strings.EqualFold(c.Product, product) {
		return false
	}
	switch m[2] {
	case "8888", "7777", "9999":
		return false
	}
	return (c.ListedDate == "" || c.ListedDate <= target) && (c.EndDate == "" || c.EndDate >= target) && (c.LastTrade == "" || c.LastTrade >= target)
}

// ContractMonth uses directory dates, not the system clock, for 3-digit CZCE months.
func (c FuturesContract) ContractMonth() (string, error) {
	m := listedFuturesCode.FindStringSubmatch(c.Code)
	if len(m) == 0 {
		return "", errors.New("期货合约代码无效")
	}
	month := m[2]
	if len(month) == 4 {
		return "20" + month, nil
	}
	anchor := c.LastTrade
	if anchor == "" {
		anchor = c.EndDate
	}
	date, err := time.Parse(time.DateOnly, anchor)
	if err != nil {
		return "", errors.New("三位月份缺有效目录日期依据")
	}
	for year := date.Year() - 1; year <= date.Year()+1; year++ {
		if year%10 == int(month[0]-'0') {
			return strconv.Itoa(year) + month[1:], nil
		}
	}
	return "", errors.New("目录日期与合约月份不一致")
}

type FuturesVariety struct {
	Code, Exchange, PriceUnit, TradeUnit string
	Multiplier, TickSize                 *float64
}

type FuturesDirectory struct {
	Contracts, Mains, Continuous []FuturesContract
	Varieties                    map[string]FuturesVariety
}

// FetchFuturesDirectory reads the current catalog but omits current-main lookups for historical runs.
func (c *HithinkClient) FetchFuturesDirectory(ctx context.Context, current bool) (FuturesDirectory, error) {
	var d FuturesDirectory
	const size = 1000
	for offset := 0; offset < 20000; offset += size {
		page, err := futuresItems[FuturesContract](ctx, c, "/api/futures/contracts/list", map[string]string{"limit": strconv.Itoa(size), "offset": strconv.Itoa(offset)})
		if err != nil {
			return d, fmt.Errorf("合约目录：%w", err)
		}
		d.Contracts = append(d.Contracts, page...)
		if len(page) < size {
			break
		}
		if offset+size == 20000 {
			return d, errors.New("合约分页超出安全上限")
		}
	}
	varieties, err := futuresItems[map[string]any](ctx, c, "/api/futures/varieties/list", nil)
	if err != nil {
		return d, fmt.Errorf("品种资料：%w", err)
	}
	d.Varieties = make(map[string]FuturesVariety, len(varieties))
	for _, row := range varieties {
		v := FuturesVariety{
			Code: strings.ToUpper(anyStr(row["variety_code"])), Exchange: anyStr(row["exchange_code"]),
			PriceUnit: anyStr(row["price_unit"]), TradeUnit: anyStr(row["trade_unit"]),
			Multiplier: futuresNumber(row["contract_multiplier"]), TickSize: futuresNumber(row["tick_size"]),
		}
		d.Varieties[v.Code] = v
	}
	if current {
		d.Mains, err = futuresItems[FuturesContract](ctx, c, "/api/futures/contracts/main-list", nil)
		if err != nil {
			return d, fmt.Errorf("当前主力清单：%w", err)
		}
	}
	d.Continuous, err = futuresItems[FuturesContract](ctx, c, "/api/futures/contracts/main-continuous-list", nil)
	if err != nil {
		return d, fmt.Errorf("主连清单：%w", err)
	}
	return d, nil
}

// FuturesDataError denotes an invalid Fuyao payload without retaining the response body.
type FuturesDataError struct{ reason string }

func (e *FuturesDataError) Error() string { return e.reason }

func futuresItems[T any](ctx context.Context, client *HithinkClient, endpoint string, params map[string]string) ([]T, error) {
	for attempt := 0; ; attempt++ {
		raw, err := client.Get(ctx, endpoint, params)
		if err == nil {
			var payload struct {
				Item []T `json:"item"`
			}
			if json.Unmarshal(raw, &payload) != nil || payload.Item == nil {
				return nil, &FuturesDataError{"期货响应缺少有效 item 数组"}
			}
			return payload.Item, nil
		}
		// Shared Get handles HTTP 5xx, 429 and 4001. Fuyao 5003 is also transient for futures.
		var envelope *HithinkEnvelopeError
		if attempt >= 2 || !errors.As(err, &envelope) || envelope.Code != 5003 {
			return nil, err
		}
		if err := sleepCtx(ctx, time.Second<<attempt); err != nil {
			return nil, err
		}
	}
}

type FuturesBar struct {
	BarRecord
	OpenInterest *float64
}

// FetchFuturesDailyBar uses a 7-day lookback to avoid false-empty single-day responses.
// It retries empty/adjacent-only responses with an expanded start, but only accepts the target day.
func (c *HithinkClient) FetchFuturesDailyBar(ctx context.Context, code, target string) (*FuturesBar, error) {
	start, err := shanghaiDateStartMs(target)
	if err != nil {
		return nil, errors.New("期货目标日无效")
	}
	const dayMS = int64(24 * time.Hour / time.Millisecond)
	for attempt := 0; attempt < 3; attempt++ {
		rows, err := futuresItems[map[string]any](ctx, c, "/api/futures/prices/daily", map[string]string{
			"thscode": code, "start": strconv.FormatInt(start-int64(7+attempt)*dayMS, 10),
			"end": strconv.FormatInt(start+dayMS-1, 10),
		})
		if err != nil {
			return nil, err
		}
		bar, err := parseFuturesBar(rows, target, start, start+dayMS)
		if bar != nil || err != nil || attempt == 2 {
			return bar, err
		}
		if err := sleepCtx(ctx, time.Second<<attempt); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func parseFuturesBar(rows []map[string]any, target string, start, end int64) (*FuturesBar, error) {
	var found *FuturesBar
	for _, row := range rows {
		ms, ok := anyFloat(row["timestamp"])
		if !ok || ms < float64(start) || ms >= float64(end) {
			continue
		}
		o, _ := anyFloat(row["open_price"])
		h, _ := anyFloat(row["high_price"])
		l, _ := anyFloat(row["low_price"])
		cl, _ := anyFloat(row["close_price"])
		if min(o, h, l, cl) <= 0 || h < max(o, cl) || l > min(o, cl) {
			return nil, &FuturesDataError{"期货 OHLC 无效"}
		}
		oi := futuresNumber(row["open_interest"])
		if oi != nil && *oi < 0 {
			return nil, &FuturesDataError{"期货持仓量无效"}
		}
		found = &FuturesBar{BarRecord: BarRecord{
			Freq: "futures_day", BarDate: target, BarTime: target + "T00:00:00Z", Open: o, High: h, Low: l, Close: cl,
			Volume: futuresNumber(row["volume"]), Turnover: futuresNumber(row["turnover"]), Adjustment: "none", Channel: FuturesSource,
		}, OpenInterest: oi}
	}
	return found, nil
}

type FuturesReceipt struct {
	Amount                 float64
	Change, EquivalentLots *float64
}

func (c *HithinkClient) FetchFuturesReceipts(ctx context.Context, code, target string) ([]FuturesReceipt, error) {
	rows, err := futuresItems[map[string]any](ctx, c, "/api/futures/warehouse-receipts/historical", map[string]string{
		"thscode": code, "start_date": target, "end_date": target,
	})
	if err != nil {
		return nil, err
	}
	var receipts []FuturesReceipt
	for _, row := range rows {
		if row["date"] != target {
			continue
		}
		amount, ok := anyFloat(row["amount"])
		if !ok {
			return nil, &FuturesDataError{"仓单值无效"}
		}
		receipts = append(receipts, FuturesReceipt{Amount: amount, Change: futuresNumber(row["amount_change"]), EquivalentLots: futuresNumber(row["equivalent_lots"])})
	}
	return receipts, nil
}

func futuresNumber(raw any) *float64 {
	if n, ok := anyFloat(raw); ok {
		return &n
	}
	return nil
}
