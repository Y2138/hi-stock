package datasource

import (
	"context"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PulseStock struct {
	Last, Previous float64
	Amount         *float64
	At             time.Time
}

// FetchPulseStocks receives only the public A-share catalog. A failed batch does
// not invalidate other quotes; the caller must check the resulting coverage.
func FetchPulseStocks(ctx context.Context, codes []string) map[string]PulseStock {
	quotes := make(map[string]PulseStock, len(codes))
	var wg sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, 4)
	for batch := range slices.Chunk(codes, 350) {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			wanted := make(map[string]string, len(batch))
			symbols := make([]string, 0, len(batch))
			for _, code := range batch {
				if !aShareCodeRe.MatchString(code) {
					continue
				}
				sym := strings.ToLower(code[7:]) + code[:6]
				wanted[sym] = code
				symbols = append(symbols, sym)
			}
			if len(symbols) == 0 {
				return
			}
			short, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			req, err := http.NewRequestWithContext(short, http.MethodGet, "https://qt.gtimg.cn/q="+strings.Join(symbols, ","), nil)
			if err != nil {
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if err != nil {
				return
			}
			part := parsePulseStocks(string(raw), wanted)
			mu.Lock()
			maps.Copy(quotes, part)
			mu.Unlock()
		})
	}
	wg.Wait()
	return quotes
}

func parsePulseStocks(raw string, wanted map[string]string) map[string]PulseStock {
	out := make(map[string]PulseStock, len(wanted))
	for line := range strings.SplitSeq(raw, ";") {
		key, body, ok := strings.Cut(strings.TrimSpace(line), `="`)
		if !ok || !strings.HasPrefix(key, "v_") || !strings.HasSuffix(body, `"`) {
			continue
		}
		code := wanted[key[2:]]
		parts := strings.SplitN(body, "~", 37)
		if len(code) != 9 || len(parts) < 36 || parts[2] != code[:6] {
			continue
		}
		at, e1 := time.ParseInLocation("20060102150405", parts[30], shanghaiLoc)
		last, e2 := strconv.ParseFloat(parts[3], 64)
		prev, e3 := strconv.ParseFloat(parts[4], 64)
		if e1 != nil || e2 != nil || e3 != nil || last <= 0 || prev <= 0 || math.IsNaN(last/prev) || math.IsInf(last/prev, 0) || math.IsInf(prev, 0) {
			continue
		}
		q := PulseStock{Last: last, Previous: prev, At: at}
		// Field 35 is last/volume/amount in yuan; field 37 rounds to ten-thousands.
		if trade := strings.Split(parts[35], "/"); len(trade) == 3 {
			if amount, err := strconv.ParseFloat(trade[2], 64); err == nil && amount >= 0 && !math.IsInf(amount, 0) {
				q.Amount = &amount
			}
		}
		out[code] = q
	}
	return out
}
