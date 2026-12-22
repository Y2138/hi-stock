package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Minute amounts are cumulative CNY for the Shanghai and Shenzhen A indices.
// They are not interchangeable with the stock snapshot (which includes Beijing).
type TurnoverPace struct {
	Time        string   `json:"time"`
	PreviousDay string   `json:"previous_day"`
	Current     float64  `json:"current"`
	Previous    float64  `json:"previous"`
	Estimate    *float64 `json:"estimate,omitempty"`
	Samples     int      `json:"samples"`
}

type dayAmounts map[string]map[string]float64

func FetchTurnoverPace(ctx context.Context, now time.Time, previous string) *TurnoverPace {
	var series [2]dayAmounts
	for i, code := range []string{"sh000002", "sz399107"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://web.ifzq.gtimg.cn/appstock/app/day/query?code="+code, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("Referer", "https://gu.qq.com/")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil
		}
		series[i], err = decodeAmounts(io.LimitReader(resp.Body, 1<<20), code)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil {
			return nil
		}
	}
	return turnoverPace(series[0], series[1], now.In(shanghaiLoc), previous)
}

func decodeAmounts(r io.Reader, code string) (dayAmounts, error) {
	var body struct {
		Code *int
		Data map[string]struct {
			Data []struct {
				Date string
				Data []string
			}
		}
	}
	if json.NewDecoder(r).Decode(&body) != nil || body.Code == nil || *body.Code != 0 {
		return nil, errors.New("指数分时返回异常")
	}
	days := dayAmounts{}
	for _, d := range body.Data[code].Data {
		day, err := time.Parse("20060102", d.Date)
		if err != nil {
			continue
		}
		amounts := map[string]float64{}
		for _, line := range d.Data {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			amount, err := strconv.ParseFloat(fields[3], 64)
			if err == nil && amount > 0 && !math.IsInf(amount, 0) {
				amounts[fields[0]] = amount
			}
		}
		days[day.Format(time.DateOnly)] = amounts
	}
	return days, nil
}

func turnoverPace(sh, sz dayAmounts, now time.Time, previous string) *TurnoverPace {
	day := now.Format(time.DateOnly)
	if previous == "" || previous >= day {
		return nil
	}
	both := func(d, t string) float64 {
		a, b := sh[d][t], sz[d][t]
		if a <= 0 || b <= 0 {
			return 0
		}
		return a + b
	}
	// The current minute can still change. Lunch uses the completed morning total.
	minute := now.Hour()*60 + now.Minute() - 1
	if minute >= 690 && minute <= 780 {
		minute = 690
	}
	if minute <= 570 || minute >= 900 {
		return nil
	}
	for m := minute; m >= minute-2 && m > 570; m-- {
		if m > 690 && m <= 780 {
			continue
		}
		stamp := time.Date(now.Year(), now.Month(), now.Day(), 0, m, 0, 0, shanghaiLoc)
		key := stamp.Format("1504")
		current, prior := both(day, key), both(previous, key)
		if current == 0 || prior == 0 {
			continue
		}
		p := &TurnoverPace{Time: stamp.Format("15:04"), PreviousDay: previous, Current: current, Previous: prior}
		var shares []float64
		for d := range sh {
			if d > previous {
				continue
			}
			amount, total := both(d, key), both(d, "1500")
			if amount > 0 && total >= amount {
				shares = append(shares, amount/total)
			}
		}
		n := len(shares)
		p.Samples = n
		if n >= 3 && m >= 585 {
			sort.Float64s(shares)
			estimate := current / ((shares[(n-1)/2] + shares[n/2]) / 2)
			p.Estimate = &estimate
		}
		return p
	}
	return nil
}
