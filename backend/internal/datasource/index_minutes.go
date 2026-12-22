package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type IndexMinute struct {
	At    time.Time
	Price float64
}

type IndexMinutes struct {
	Quote   SnapshotQuote
	Fetched time.Time
	Points  []IndexMinute
}

var indexMinutesRelay = NewLiveRelay[string, IndexMinutes]("tencent", 3*time.Second, DefaultMarketTTL)

// TencentIndexMinutes gets the current trading day's minute series and the
// separately timestamped quote. A failed symbol must not discard the others.
func TencentIndexMinutes(ctx context.Context, codes []string, force bool) map[string]IndexMinutes {
	return indexMinutesRelay.Get(ctx, codes, force, func(ctx context.Context, missing []string) (map[string]IndexMinutes, string, error) {
		rows := make([]IndexMinutes, len(missing))
		var wg sync.WaitGroup
		for i, code := range missing {
			wg.Go(func() {
				if len(code) != 9 || !priceCodeRe.MatchString(code) || !(strings.HasSuffix(code, ".SH") || strings.HasSuffix(code, ".SZ")) {
					return
				}
				symbol := strings.ToLower(code[7:]) + code[:6]
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://web.ifzq.gtimg.cn/appstock/app/minute/query?code="+symbol, nil)
				if err != nil {
					return
				}
				req.Header.Set("Referer", "https://gu.qq.com/")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					rows[i] = parseIndexMinutes(io.LimitReader(resp.Body, 1<<20), code, symbol)
				}
			})
		}
		wg.Wait()
		out := map[string]IndexMinutes{}
		for _, row := range rows {
			if row.Quote.Code != "" {
				out[row.Quote.Code] = row
			}
		}
		if len(out) == 0 {
			return nil, "tencent", errors.New("无可用指数分时")
		}
		return out, "tencent", nil
	}).Items
}

func parseIndexMinutes(r io.Reader, code, symbol string) IndexMinutes {
	var envelope struct {
		Code *int
		Data map[string]struct {
			Data struct {
				Date string
				Data []string
			}
			QT map[string][]string
		}
	}
	if json.NewDecoder(r).Decode(&envelope) != nil || envelope.Code == nil || *envelope.Code != 0 {
		return IndexMinutes{}
	}
	s := envelope.Data[symbol]
	q := s.QT[symbol]
	if len(q) <= 30 || q[2] != code[:6] {
		return IndexMinutes{}
	}
	at, err := time.ParseInLocation("20060102150405", q[30], shanghaiLoc)
	if err != nil || at.Format("20060102") != s.Data.Date {
		return IndexMinutes{}
	}
	price, err := strconv.ParseFloat(q[3], 64)
	if err != nil || !(price > 0) || math.IsInf(price, 0) {
		return IndexMinutes{}
	}
	quote := SnapshotQuote{Code: code, TimestampKnown: true, TimestampMs: at.UnixMilli(), TradeDate: at.Format(time.DateOnly), Close: price}
	if prev, e := strconv.ParseFloat(q[4], 64); e == nil && prev > 0 && !math.IsInf(prev, 0) {
		quote.PrevClose = &prev
	}
	row := IndexMinutes{Quote: quote, Fetched: time.Now().In(shanghaiLoc)}
	// The tail often carries the next minute label and an unfinished price.
	var last time.Time
	for _, line := range s.Data.Data {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		t, e := time.ParseInLocation("200601021504", s.Data.Date+f[0], shanghaiLoc)
		if e != nil || !t.After(last) || t.After(at) || f[0] < "0930" || f[0] > "1500" || (f[0] > "1130" && f[0] <= "1300") {
			continue
		}
		v, e := strconv.ParseFloat(f[1], 64)
		if e != nil || !(v > 0) || math.IsInf(v, 0) {
			continue
		}
		row.Points = append(row.Points, IndexMinute{At: t, Price: v})
		last = t
	}
	return row
}
