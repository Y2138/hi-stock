package datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// WebNews is a public source actually returned by native search. Missing
// publication timestamps must stay missing until independently confirmed.
type WebNews struct {
	URL, Title, Snippet, Domain string
	Published, Fetched          time.Time
	BodyVerified                bool
}

var primaryNewsDomains = []string{"gov.cn", "sse.com.cn", "szse.cn", "bse.cn", "cninfo.com.cn"}
var professionalNewsDomains = []string{"stcn.com", "cs.com.cn", "cnstock.com", "cls.cn", "yicai.com", "caixin.com", "eastmoney.com", "stockstar.com", "china.com.cn", "dahecube.com", "eeo.com.cn", "sina.com.cn", "jjckb.cn"}

func WebNewsLevel(host string) string {
	for _, domain := range primaryNewsDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return "primary"
		}
	}
	for _, domain := range professionalNewsDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return "professional"
		}
	}
	return ""
}

// Only accept original disclosures and professional public financial sites.
func newsURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Port() != "" || WebNewsLevel(strings.ToLower(u.Hostname())) == "" {
		return nil, false
	}
	for key := range u.Query() {
		switch strings.ToLower(key) {
		case "token", "api_key", "api-key", "apikey", "key", "secret", "password", "access_token", "access-token", "authorization", "signature", "x-amz-signature":
			return nil, false
		}
	}
	u.Fragment = ""
	return u, true
}

// SearchWebNews uses the historical native DeepSeek server-side search
// contract, sending only a public market or instrument query.
func SearchWebNews(ctx context.Context, key, query string, limit int) ([]WebNews, error) {
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("DeepSeek 官方网页检索未配置")
	}
	if limit <= 0 || limit > 10 {
		return nil, errors.New("网页检索返回上限无效")
	}
	prompt := "Perform one web search for: " + query + "\nPrefer public regulator, exchange, issuer disclosures and professional financial sources published in the last 48 hours. Cite actual sources."
	body, _ := json.Marshal(map[string]any{"model": "deepseek-v4-flash", "max_tokens": 2048, "messages": []map[string]any{{"role": "user", "content": prompt}}, "tools": []map[string]any{{"type": "web_search_20250305", "name": "web_search", "max_uses": 1}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.deepseek.com/anthropic/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("网页检索请求无效")
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("authorization", "Bearer "+key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("content-type", "application/json")
	client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return nil, errors.New("DeepSeek 网页检索连接失败")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DeepSeek 网页检索 HTTP %d", response.StatusCode)
	}
	return decodeWebNews(response.Body, time.Now().UTC(), limit)
}

func decodeWebNews(r io.Reader, fetched time.Time, limit int) ([]WebNews, error) {
	var payload struct {
		Content []struct {
			Type      string          `json:"type"`
			Content   json.RawMessage `json:"content"`
			Citations []struct {
				URL  string `json:"url"`
				Text string `json:"cited_text"`
			} `json:"citations"`
		} `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 2<<20)).Decode(&payload); err != nil {
		return nil, errors.New("网页检索响应无效")
	}
	citations := map[string]string{}
	for _, block := range payload.Content {
		if block.Type == "text" {
			for _, c := range block.Citations {
				if u, ok := newsURL(c.URL); ok {
					citations[u.String()] = newsText(c.Text, 600)
				}
			}
		}
	}
	out := []WebNews{}
	seen := map[string]bool{}
	succeeded := false
	for _, block := range payload.Content {
		if block.Type != "web_search_tool_result" {
			continue
		}
		var results []struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Title   string `json:"title"`
			PageAge string `json:"page_age"`
		}
		if json.Unmarshal(block.Content, &results) != nil || (len(results) > 0 && results[0].Type != "web_search_result") {
			continue
		}
		succeeded = true
		for _, item := range results {
			u, ok := newsURL(item.URL)
			if !ok || item.Type != "web_search_result" || seen[u.String()] || strings.TrimSpace(item.Title) == "" {
				continue
			}
			seen[u.String()] = true
			published, _ := time.Parse(time.RFC3339Nano, item.PageAge)
			out = append(out, WebNews{URL: u.String(), Domain: strings.ToLower(u.Hostname()), Title: newsText(item.Title, 100), Snippet: citations[u.String()], Fetched: fetched, Published: published})
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	if !succeeded {
		return nil, errors.New("DeepSeek 未返回有效原生检索结果")
	}
	return out, nil
}

// Pin public IPv4/IPv6 resolution at connect time. Redirects go through the
// same source-domain and IP checks and no credentials are sent to news sites.
func publicNewsIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	if v := ip.To4(); v != nil {
		return v[0] != 0 && v[0] != 127 && v[0] < 224 && !(v[0] == 100 && v[1]&0xc0 == 64) && !(v[0] == 192 && v[1] == 0) && !(v[0] == 198 && (v[1] == 18 || v[1] == 19 || v[1] == 51)) && !(v[0] == 203 && v[1] == 0 && v[2] == 113)
	}
	return ip[0]&0xe0 == 0x20 && !(ip[0] == 0x20 && ip[1] == 0x01) && !(ip[0] == 0x20 && ip[1] == 0x02)
}

var newsBodyClient = &http.Client{
	Timeout: 12 * time.Second,
	Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || WebNewsLevel(strings.ToLower(host)) == "" {
			return nil, errors.New("网页抓取地址无效")
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("网页抓取域名解析失败")
		}
		for _, ip := range ips {
			if !publicNewsIP(ip) {
				return nil, errors.New("网页抓取拒绝非公网地址")
			}
		}
		// Dial the validated literal, preventing resolution changes before connect.
		dialer := net.Dialer{Timeout: 5 * time.Second}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
	}},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("网页抓取跳转次数超限")
		}
		if _, ok := newsURL(req.URL.String()); !ok {
			return errors.New("网页抓取跳转来源无效")
		}
		return nil
	},
}

var newsMetaTag = regexp.MustCompile(`(?is)<meta\s+[^>]{1,1000}>`)
var newsAttr = regexp.MustCompile(`(?i)([\w:-]+)\s*=\s*["']([^"']*)["']`)
var newsScript = regexp.MustCompile(`(?is)<(?:script|style|noscript)\b[^>]*>.*?</(?:script|style|noscript)>`)
var newsParagraph = regexp.MustCompile(`(?is)<p\b[^>]*>.*?</p>`)
var newsHTMLTag = regexp.MustCompile(`(?s)<[^>]*>`)
var newsDate = regexp.MustCompile(`(?i)(?:发布日期|发布时间|发表时间|datePublished["']\s*:\s*["'])\s*[:：]?\s*(\d{4}[-年/]\d{1,2}[-月/]\d{1,2}日?(?:T|\s+)\d{1,2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2})?)`)
var eastmoneyPublished = regexp.MustCompile(`(?is)<div\s+class="infos">\s*<div\s+class="\s*item">\s*(\d{4}年\d{1,2}月\d{1,2}日\s+\d{1,2}:\d{2}(?::\d{2})?)\s*</div>`)
var stcnPublished = regexp.MustCompile(`(?is)<div\s+class="detail-info">\s*(?:<span>[^<]*</span>\s*){0,4}<span>\s*(\d{4}-\d{1,2}-\d{1,2}\s+\d{1,2}:\d{2}(?::\d{2})?)\s*</span>`)

// FetchWebNewsBody confirms article text and publication timestamp using only
// trusted public sites. Search snippets remain usable as unverified evidence.
func FetchWebNewsBody(ctx context.Context, item *WebNews) error {
	u, ok := newsURL(item.URL)
	if !ok {
		return errors.New("网页来源不在允许范围")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("网页抓取请求无效")
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	res, err := newsBodyClient.Do(req)
	if err != nil {
		return errors.New("网页正文读取失败")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || (!strings.Contains(res.Header.Get("Content-Type"), "html")) {
		return errors.New("网页正文不可用")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil || len(raw) > 2<<20 {
		return errors.New("网页正文过大或读取失败")
	}
	// A redirected generic homepage is not the original source. Keep only the
	// actual final verified source and use no raw HTML as model input.
	item.URL = res.Request.URL.String()
	item.Domain = strings.ToLower(res.Request.URL.Hostname())
	item.Fetched = time.Now().UTC()
	return parseWebNewsBody(string(raw), item)
}

func parseWebNewsBody(raw string, item *WebNews) error {
	var published time.Time
	for _, tag := range newsMetaTag.FindAllString(raw, -1) {
		attrs := map[string]string{}
		for _, match := range newsAttr.FindAllStringSubmatch(tag, -1) {
			attrs[strings.ToLower(match[1])] = match[2]
		}
		name := strings.ToLower(attrs["property"] + attrs["name"] + attrs["itemprop"])
		switch name {
		case "article:published_time", "pubdate", "publishdate", "pubtime", "publishtime", "publish_time", "published_time", "datepublished", "og:published_time":
			published = parseNewsPublished(attrs["content"])
		}
		if !published.IsZero() {
			break
		}
	}
	if published.IsZero() {
		if match := newsDate.FindStringSubmatch(raw); len(match) == 2 {
			published = parseNewsPublished(match[1])
		}
	}
	plain := newsScript.ReplaceAllString(raw, " ")
	// Only look in known article headers, never in related stories or quotes.
	if published.IsZero() {
		var stamp []string
		switch item.Domain {
		case "finance.eastmoney.com":
			stamp = eastmoneyPublished.FindStringSubmatch(plain)
		case "stcn.com", "www.stcn.com":
			stamp = stcnPublished.FindStringSubmatch(plain)
		}
		if len(stamp) == 2 {
			published = parseNewsPublished(stamp[1])
		}
	}
	if !published.IsZero() {
		item.Published = published
	}
	paragraphs := strings.Join(newsParagraph.FindAllString(plain, -1), " ")
	text := newsText(html.UnescapeString(newsHTMLTag.ReplaceAllString(paragraphs, " ")), 1600)
	if len([]rune(text)) < 100 {
		return errors.New("网页正文没有可核实段落")
	}
	item.Snippet = text
	item.BodyVerified = !published.IsZero()
	return nil
}

func parseNewsPublished(raw string) time.Time {
	raw = strings.TrimSpace(strings.NewReplacer("年", "-", "月", "-", "日", "", "/", "-").Replace(raw))
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-1-2 15:04:05", "2006-1-2 15:04"} {
		if t, err := time.ParseInLocation(layout, raw, time.FixedZone("Asia/Shanghai", 8*3600)); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func newsText(raw string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(raw), " "))
	return string(runes[:min(limit, len(runes))])
}
