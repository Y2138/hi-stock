package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// OverseasIndex reports percentages in percentage points and AsOf in Shanghai time.
type OverseasIndex struct {
	Ref           string    `json:"ref"`
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	Source        string    `json:"source"`
	Session       string    `json:"session"`
	TradeDate     string    `json:"trade_date"`
	AsOf          time.Time `json:"as_of"`
	Price         float64   `json:"price"`
	PrevClose     float64   `json:"prev_close"`
	ChangePct     float64   `json:"change_pct"`
	Open          *float64  `json:"open,omitempty"`
	OpenChangePct *float64  `json:"open_change_pct,omitempty"`
}

// Go does not use macOS system proxy settings. Honor an enabled local HTTPS
// proxy for public Yahoo quotes only, without overriding environment policy.
func overseasChartClient(ctx context.Context) *http.Client {
	client := &http.Client{Timeout: 3 * time.Second}
	if runtime.GOOS != "darwin" || os.Getenv("HTTPS_PROXY")+os.Getenv("https_proxy")+os.Getenv("NO_PROXY")+os.Getenv("no_proxy") != "" {
		return client
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return client
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[1] == ":" {
			values[f[0]] = f[2]
		}
	}
	port, err := strconv.ParseUint(values["HTTPSPort"], 10, 16)
	if err == nil && port > 0 && values["HTTPSEnable"] == "1" && values["HTTPSProxy"] == "127.0.0.1" {
		client.Transport = &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)})}
	}
	return client
}

func FetchOverseasIndices(ctx context.Context, cutoff time.Time) ([]OverseasIndex, []string) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cutoff = cutoff.In(shanghaiLoc)
	var rows []OverseasIndex
	var gaps []string
	chartClient := overseasChartClient(ctx)
	if chartClient.Transport != nil {
		defer chartClient.CloseIdleConnections()
	}
	publicClient := &http.Client{Timeout: 3 * time.Second}
	get := func(url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("行情请求创建失败")
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		client := publicClient
		if req.URL.Host == "query1.finance.yahoo.com" {
			client = chartClient
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("行情连接失败或超时")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, fmt.Errorf("行情响应读取失败")
		}
		return body, nil
	}
	us, err := get("https://qt.gtimg.cn/q=us.DJI,us.INX,us.IXIC")
	if err != nil {
		gaps = append(gaps, "腾讯美股三大指数读取失败："+err.Error())
	} else {
		for _, item := range []struct{ code, name, symbol string }{{"DJI", "道琼斯工业指数", ".DJI"}, {"SPX", "标普500", ".INX"}, {"IXIC", "纳斯达克综合指数", ".IXIC"}} {
			row := OverseasIndex{Code: item.code, Name: item.name, Source: "腾讯行情", Session: "us_close"}
			if err := parseUSIndex(us, item.symbol, cutoff, &row); err != nil {
				gaps = append(gaps, row.Name+"："+err.Error())
				continue
			}
			rows = append(rows, row)
		}
	}
	for _, item := range []struct{ code, name, symbol string }{{"N225", "日经225", "N225"}, {"KOSPI", "韩国KOSPI", "KS11"}} {
		row := OverseasIndex{Code: item.code, Name: item.name, Source: "Yahoo Finance 1m", Session: "asia_morning"}
		data, err := get("https://query1.finance.yahoo.com/v8/finance/chart/%5E" + item.symbol + "?range=1d&interval=1m")
		if err == nil {
			err = parseYahooMorning(data, item.symbol, cutoff, &row)
		}
		if err != nil {
			gaps = append(gaps, item.name+" Yahoo 分时不可用，尝试东方财富："+err.Error())
			row = OverseasIndex{Code: item.code, Name: item.name, Source: "东方财富分时", Session: "asia_morning"}
			data, err = get("https://push2his.eastmoney.com/api/qt/stock/trends2/get?fields1=f1,f2,f3,f4,f5,f6,f7,f8,f9,f10,f11,f12,f13&fields2=f51,f52,f53,f54,f55,f56,f57,f58&ndays=1&iscr=0&secid=100." + item.symbol)
			if err == nil {
				err = parseAsiaIndex(data, item.symbol, cutoff, &row)
			}
		}
		if err != nil {
			gaps = append(gaps, row.Name+"："+err.Error())
			continue
		}
		if row.Open == nil {
			gaps = append(gaps, row.Name+"：缺当日开盘分钟的开盘价")
		}
		rows = append(rows, row)
	}
	return rows, gaps
}

func indexPct(price, prev float64) float64 { return math.Round((price/prev-1)*10000) / 100 }

func parseUSIndex(data []byte, symbol string, cutoff time.Time, row *OverseasIndex) error {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return err
	}
	// Only the preceding weekday is eligible. Do not substitute an older holiday quote.
	day := cutoff.AddDate(0, 0, -1)
	for day.Weekday() == time.Sunday || day.Weekday() == time.Saturday {
		day = day.AddDate(0, 0, -1)
	}
	for _, line := range strings.Split(string(data), ";") {
		fields := strings.Split(strings.TrimSpace(line), "~")
		if len(fields) <= 30 || fields[2] != symbol {
			continue
		}
		at, err := time.ParseInLocation(time.DateTime, fields[30], ny)
		if err != nil || at.Format(time.DateOnly) != day.Format(time.DateOnly) || at.Hour() < 16 || at.After(cutoff) {
			return fmt.Errorf("美东上一工作日收盘时点不符或晚于截止时间")
		}
		price, e1 := strconv.ParseFloat(fields[3], 64)
		prev, e2 := strconv.ParseFloat(fields[4], 64)
		if e1 != nil || e2 != nil || price <= 0 || prev <= 0 || isBadFloat(price) || isBadFloat(prev) {
			return fmt.Errorf("收盘价或前收无效")
		}
		row.TradeDate = at.Format(time.DateOnly)
		row.AsOf = at.In(shanghaiLoc)
		row.Price, row.PrevClose, row.ChangePct = price, prev, indexPct(price, prev)
		return nil
	}
	return fmt.Errorf("未返回指数行情")
}

func parseYahooMorning(data []byte, symbol string, cutoff time.Time, row *OverseasIndex) error {
	var p struct {
		Chart struct {
			Error  any
			Result []struct {
				Meta struct {
					Symbol, DataGranularity string
					PreviousClose           float64
					RegularMarketTime       int64
				}
				Timestamp  []int64
				Indicators struct {
					Quote []struct{ Open, Close []float64 }
				}
			}
		}
	}
	if json.Unmarshal(data, &p) != nil || p.Chart.Error != nil || len(p.Chart.Result) != 1 {
		return fmt.Errorf("分时返回异常")
	}
	r := p.Chart.Result[0]
	if r.Meta.Symbol != "^"+symbol || r.Meta.DataGranularity != "1m" || r.Meta.PreviousClose <= 0 || len(r.Indicators.Quote) != 1 {
		return fmt.Errorf("指数、周期或前收不符")
	}
	q := r.Indicators.Quote[0]
	start := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 8, 0, 0, 0, shanghaiLoc)
	// Yahoo labels minutes by start. Exclude partial bars and trailing ticks.
	for i, stamp := range r.Timestamp {
		if stamp < start.Unix() || stamp%60 != 0 || stamp+60 > r.Meta.RegularMarketTime {
			continue
		}
		end := time.Unix(stamp+60, 0).In(shanghaiLoc)
		if end.After(cutoff) || end.After(start.Add(90*time.Minute)) {
			continue
		}
		if stamp == start.Unix() && i < len(q.Open) && q.Open[i] > 0 {
			open := math.Round(q.Open[i]*100) / 100
			pct := indexPct(open, r.Meta.PreviousClose)
			row.Open, row.OpenChangePct = &open, &pct
		}
		if i < len(q.Close) && q.Close[i] > 0 && end.After(row.AsOf) {
			row.AsOf = end
			row.Price = math.Round(q.Close[i]*100) / 100
		}
	}
	return finishMorning(row, cutoff, r.Meta.PreviousClose)
}

func parseAsiaIndex(data []byte, symbol string, cutoff time.Time, row *OverseasIndex) error {
	var payload struct {
		RC   *int
		Data struct {
			Code     string
			Market   int
			PreClose float64
			Trends   []string
		}
	}
	if json.Unmarshal(data, &payload) != nil || payload.RC == nil || *payload.RC != 0 {
		return fmt.Errorf("分时行情返回异常")
	}
	r := payload.Data
	if r.Code != symbol || r.Market != 100 || r.PreClose <= 0 {
		return fmt.Errorf("指数或前收缺失或不符")
	}
	start := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 8, 0, 0, 0, shanghaiLoc)
	// Both exchanges open at 08:00 Shanghai time. Eastmoney labels the opening
	// print separately and subsequent minutes by their end, in Shanghai time.
	for _, line := range r.Trends {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		at, err := time.ParseInLocation("2006-01-02 15:04", f[0], shanghaiLoc)
		if err != nil || at.Before(start) || at.After(cutoff) || at.After(start.Add(90*time.Minute)) {
			continue
		}
		if at.Equal(start) {
			if open, err := strconv.ParseFloat(f[1], 64); err == nil && open > 0 && !isBadFloat(open) {
				pct := indexPct(open, r.PreClose)
				row.Open, row.OpenChangePct = &open, &pct
			}
			continue
		}
		price, err := strconv.ParseFloat(f[2], 64)
		if err == nil && price > 0 && !isBadFloat(price) && at.After(row.AsOf) {
			row.AsOf = at
			row.Price = price
		}
	}
	return finishMorning(row, cutoff, r.PreClose)
}

func finishMorning(row *OverseasIndex, cutoff time.Time, prev float64) error {
	if row.AsOf.IsZero() || cutoff.Sub(row.AsOf) > 20*time.Minute {
		return fmt.Errorf("截止时无当日已完成早盘分钟线或延迟超过20分钟")
	}
	row.TradeDate = row.AsOf.Format(time.DateOnly)
	row.PrevClose = prev
	row.ChangePct = indexPct(row.Price, row.PrevClose)
	return nil
}
