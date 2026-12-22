package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PulseLimits struct {
	Counts map[string]int
	Up     map[string]bool
	Streak int
	At     time.Time
}

type eastPool struct {
	Count *int `json:"tc"`
	Date  int  `json:"qdate"`
	Rows  []struct {
		Code   string `json:"c"`
		Market *int   `json:"m"`
		Streak int    `json:"lbc"`
	} `json:"pool"`
}

func decodePulsePool(r io.Reader, day string) (*eastPool, error) {
	var result struct {
		RC   *int
		Data *eastPool
	}
	if json.NewDecoder(r).Decode(&result) != nil || result.RC == nil || *result.RC != 0 || result.Data == nil {
		return nil, errors.New("行情池返回异常")
	}
	p := result.Data
	if strconv.Itoa(p.Date) != strings.ReplaceAll(day, "-", "") || p.Count == nil || *p.Count < 0 || p.Rows == nil || len(p.Rows) != *p.Count {
		return nil, errors.New("行情池日期或覆盖不符")
	}
	return p, nil
}

// Require a complete, same-day set. Mixing providers would distort the break rate.
func FetchPulseLimits(ctx context.Context, day string) *PulseLimits {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var pools [3]*eastPool
	var stamps [3]time.Time
	var wg sync.WaitGroup
	for i, name := range []string{"ZTPool", "DTPool", "ZBPool"} {
		wg.Go(func() {
			sort := "fbt:asc"
			if i == 1 {
				sort = "fund:asc"
			}
			endpoint := "https://push2ex.eastmoney.com/getTopic" + name + "?ut=7eea3edcaed734bea9cbfc24409ed989&dpt=wz.ztzt&Pageindex=0&pagesize=500&sort=" + sort + "&date=" + strings.ReplaceAll(day, "-", "")
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return
			}
			req.Header.Set("Referer", "https://quote.eastmoney.com/")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			at, err := http.ParseTime(resp.Header.Get("Date"))
			now := time.Now()
			if err != nil || resp.StatusCode != 200 || at.After(now) || now.Sub(at) > 2*time.Minute || at.In(shanghaiLoc).Format(time.DateOnly) != day {
				return
			}
			stamps[i] = at
			pools[i], _ = decodePulsePool(io.LimitReader(resp.Body, 1<<20), day)
		})
	}
	wg.Wait()
	out := &PulseLimits{Counts: map[string]int{}, Up: map[string]bool{}, At: stamps[0]}
	for i, k := range []string{"up", "down", "break"} {
		if pools[i] == nil {
			return nil
		}
		out.Counts[k] = *pools[i].Count
		if stamps[i].Before(out.At) {
			out.At = stamps[i]
		}
	}
	for _, r := range pools[0].Rows {
		if r.Market == nil || len(r.Code) != 6 || (*r.Market != 0 && *r.Market != 1) {
			return nil
		}
		suffix := ".SZ"
		if *r.Market == 1 {
			suffix = ".SH"
		}
		out.Up[r.Code+suffix] = true
		out.Streak = max(out.Streak, r.Streak)
	}
	if len(out.Up) != out.Counts["up"] {
		return nil
	}
	return out
}
