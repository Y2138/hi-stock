package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Provider metadata is a search hint only. Return only the exchange-matched CNINFO
// document; a successful empty search is distinct from a transport/source error.
func (c *HithinkClient) DiscoverDisclosures(ctx context.Context, code string) ([]Disclosure, error) {
	page, err := c.FetchNotices(ctx, code, "0", 100)
	if err != nil {
		return nil, err
	}
	return discoverNotices(ctx, code, page.Items, lookupCNNotices)
}

func noticeTitle(s string) string {
	return strings.NewReplacer(" ", "", "　", "", "(", "（", ")", "）", "<em>", "", "</em>", "").Replace(strings.TrimSpace(s))
}

func discoverNotices(ctx context.Context, code string, items []Notice, lookup func(context.Context, string, string) ([]Disclosure, error)) ([]Disclosure, error) {
	if !aShareCodeRe.MatchString(code) {
		return nil, errors.New("无效股票代码")
	}
	today := time.Now().In(shanghaiLoc).Format(time.DateOnly)
	type hint struct{ day, name, title string }
	var operating, reports, corrections []hint
	seen := map[hint]bool{}
	for _, item := range items {
		if item.Date == nil || *item.Date > today {
			continue
		}
		if _, err := time.Parse(time.DateOnly, *item.Date); err != nil {
			continue
		}
		name, title, ok := strings.Cut(strings.Replace(item.Title, ":", "：", 1), "：")
		h := hint{*item.Date, strings.TrimSpace(name), noticeTitle(title)}
		if !ok || h.name == "" || len(h.name) > 90 || seen[h] {
			continue
		}
		seen[h] = true
		kind, period := cnKind(h.title)
		switch {
		case kind == "operating":
			operating = append(operating, h)
		case period != "":
			reports = append(reports, h)
		case kind == "correction" && strings.Contains(h.title, "报告"):
			corrections = append(corrections, h)
		}
	}
	for _, group := range [][]hint{operating, reports, corrections} {
		sort.SliceStable(group, func(i, j int) bool { return group[i].day > group[j].day })
	}
	var candidates []hint
	if len(operating) > 0 {
		candidates = append(candidates, operating[0])
		operating = operating[1:]
	}
	candidates = append(candidates, reports...)
	candidates = append(candidates, corrections...)
	candidates = append(candidates, operating...)
	result := []Disclosure{}
	cache := map[[2]string][]Disclosure{}
	ids := map[string]bool{}
	for _, h := range candidates {
		key := [2]string{h.day, h.name}
		rows, ok := cache[key]
		if !ok {
			if len(cache) >= 3 {
				break
			}
			var err error
			rows, err = lookup(ctx, h.day, h.name)
			if err != nil {
				return result, err
			}
			cache[key] = rows
		}
		var match Disclosure
		for _, row := range rows {
			if row.Code != code || row.Day != h.day {
				continue
			}
			title := noticeTitle(row.Title)
			if title != h.title && strings.TrimPrefix(title, noticeTitle(h.name)) != h.title {
				continue
			}
			if match.ID != "" {
				return result, errors.New("巨潮同股同日同标题存在多个版本，无法唯一确认")
			}
			match = row
		}
		if match.ID != "" && !ids[match.ID] {
			ids[match.ID] = true
			result = append(result, match)
			if len(result) == 3 {
				break
			}
		}
	}
	return result, nil
}

// Serialize the public endpoint across concurrent agent branches. Never forward
// Hithink headers, credential-bearing requests or vendor URLs to CNINFO.
var discoveryGate = make(chan struct{}, 1)
var nextDiscovery time.Time

func lookupCNNotices(ctx context.Context, day, name string) ([]Disclosure, error) {
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	rows, _, err := cnDay(day, func(plate string, page int) (cnPage, error) {
		if plate != "" || page > 2 {
			return cnPage{}, errors.New("巨潮个股检索结果过多，未完成核验")
		}
		select {
		case discoveryGate <- struct{}{}:
			defer func() { <-discoveryGate }()
		case <-ctx.Done():
			return cnPage{}, ctx.Err()
		}
		if wait := time.Until(nextDiscovery); wait > 0 {
			select {
			case <-ctx.Done():
				return cnPage{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		nextDiscovery = time.Now().Add(400 * time.Millisecond)
		form := url.Values{"pageNum": {strconv.Itoa(page)}, "pageSize": {"30"}, "column": {"szse"}, "tabName": {"fulltext"}, "seDate": {day + "~" + day}, "searchkey": {name}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.cninfo.com.cn/new/hisAnnouncement/query", strings.NewReader(form.Encode()))
		if err != nil {
			return cnPage{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := client.Do(req)
		if err != nil {
			return cnPage{}, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return cnPage{}, fmt.Errorf("巨潮检索 HTTP %d", res.StatusCode)
		}
		var data cnPage
		if json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&data) != nil {
			return cnPage{}, errors.New("巨潮检索响应异常")
		}
		return data, nil
	})
	return rows, err
}
