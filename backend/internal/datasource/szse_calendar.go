package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const szseCalendarURL = "http://www.szse.cn/api/report/exchange/onepersistenthour/monthList"

var (
	szseMonthRe = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)
	szseDateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// ExchangeCalendarDay represents one calendar day from SZSE official monthList.
type ExchangeCalendarDay struct {
	Date   string `json:"date"`
	IsOpen bool   `json:"is_open"`
}

// FetchSZSECalendarMonth fetches the official SZSE monthly trading calendar for YYYY-MM.
// Returns (nil, nil) when the exchange has not yet published that month (empty data array).
func FetchSZSECalendarMonth(ctx context.Context, month string) ([]ExchangeCalendarDay, error) {
	return fetchSZSECalendarMonth(ctx, szseCalendarURL, nil, month)
}

func fetchSZSECalendarMonth(ctx context.Context, baseURL string, client *http.Client, month string) ([]ExchangeCalendarDay, error) {
	month = strings.TrimSpace(month)
	if !szseMonthRe.MatchString(month) {
		return nil, fmt.Errorf("日历月份必须是 YYYY-MM: %s", month)
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("month", month)
	q.Set("random", fmt.Sprintf("%016d", rand.Int64N(10000000000000000)))
	u.RawQuery = q.Encode()

	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}

	var body []byte
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		req.Header.Set("Referer", "http://www.szse.cn/disclosure/deal/notice/index.html")
		req.Header.Set("Accept", "application/json, text/plain, */*")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("深交所日历 HTTP %d", resp.StatusCode)
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				return nil, lastErr
			}
			continue
		}
		body = raw
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, lastErr
	}

	var payload struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("深交所日历响应解析失败: %w", err)
	}
	if len(payload.Data) == 0 || payload.Data[0] != '[' {
		return nil, fmt.Errorf("深交所日历响应缺少 data 数组")
	}
	var rows []struct {
		Jyrq any `json:"jyrq"`
		Jybz any `json:"jybz"`
	}
	if err := json.Unmarshal(payload.Data, &rows); err != nil {
		return nil, fmt.Errorf("深交所日历 data 解析失败: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}

	days := make([]ExchangeCalendarDay, 0, len(rows))
	prefix := month + "-"
	for _, row := range rows {
		date := strings.TrimSpace(fmt.Sprint(row.Jyrq))
		flag := strings.TrimSpace(fmt.Sprint(row.Jybz))
		if !szseDateRe.MatchString(date) || !strings.HasPrefix(date, prefix) {
			return nil, fmt.Errorf("深交所日历行格式异常: %s", date)
		}
		if flag != "0" && flag != "1" {
			return nil, fmt.Errorf("深交所日历开休标志异常: %s", flag)
		}
		days = append(days, ExchangeCalendarDay{
			Date:   date,
			IsOpen: flag == "1",
		})
	}
	return days, nil
}
