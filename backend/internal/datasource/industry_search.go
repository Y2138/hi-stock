package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// An index hit only selects an article to fetch. It never supplies evidence.
type IndustryArticle struct {
	URL, Publisher, Day, Text string
}

var articleCode = regexp.MustCompile(`^[0-9]{18}$`)
var articlePublisher = regexp.MustCompile(`^[\p{Han}a-zA-Z0-9·（）()]{2,28}$`)
var articleSource = regexp.MustCompile(`(?s)来源：\s*(?:<a [^>]*>)?([^<\r\n]+)`)
var articleComments = regexp.MustCompile(`(?s)<!--.*?-->`)

func articleText(raw string) string {
	clean := newsScript.ReplaceAllString(articleComments.ReplaceAllString(raw, ""), "")
	text := compactIndustry(strings.Join(newsParagraph.FindAllString(clean, -1), "。"))
	return strings.NewReplacer("／", "/", "％", "%", "－", "-", "。。", "。").Replace(text)
}

func parseIndustryArticle(raw, address string, now time.Time) (IndustryArticle, bool) {
	head, body, ok := strings.Cut(raw, `id="ContentBody"`)
	if !ok {
		return IndustryArticle{}, false
	}
	body, _, ok = strings.Cut(body, `class="sourcebox"`)
	if !ok {
		return IndustryArticle{}, false
	}
	stamp := eastmoneyPublished.FindStringSubmatch(head)
	if stamp == nil {
		return IndustryArticle{}, false
	}
	published := parseNewsPublished(stamp[1])
	if published.IsZero() || published.After(now) {
		return IndustryArticle{}, false
	}
	_, meta, _ := strings.Cut(head, `class="infos"`)
	source := articleSource.FindStringSubmatch(meta)
	if source == nil {
		return IndustryArticle{}, false
	}
	name := strings.TrimSpace(source[1])
	if !articlePublisher.MatchString(name) {
		return IndustryArticle{}, false
	}
	text := articleText(body)
	return IndustryArticle{URL: address, Publisher: name, Day: published.In(shanghaiLoc).Format(time.DateOnly), Text: text}, text != ""
}

type IndustrySearch struct {
	cache   map[string]IndustryArticle
	indexes map[string][]industryHit
}

type industryHit struct{ Code, Date, Title, Content string }

func industryIndex(ctx context.Context, query string) ([]industryHit, error) {
	params := map[string]any{
		"uid": "", "keyword": query, "type": []string{"cmsArticleWebOld"}, "client": "web", "clientType": "web", "clientVersion": "curr",
		"param": map[string]any{"cmsArticleWebOld": map[string]any{"searchScope": "default", "sort": "time", "pageIndex": 1, "pageSize": 100, "preTag": "", "postTag": ""}},
	}
	raw, _ := json.Marshal(params)
	address := "https://search-api-web.eastmoney.com/search/jsonp?param=" + url.QueryEscape(string(raw)) + "&cb=industry"
	data, err := industryFetch(ctx, address, 2<<20)
	if err != nil {
		return nil, err
	}
	var hits struct {
		Code   *int `json:"code"`
		Result struct {
			Items []industryHit `json:"cmsArticleWebOld"`
		} `json:"result"`
	}
	body, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "industry(")
	body, closed := strings.CutSuffix(body, ")")
	if !ok || !closed || json.Unmarshal([]byte(body), &hits) != nil || hits.Code == nil || *hits.Code != 0 {
		return nil, errors.New("资讯检索响应无效")
	}
	return hits.Result.Items, nil
}

func (s *IndustrySearch) Search(ctx context.Context, query string, pattern *regexp.Regexp, since string) ([]IndustryArticle, error) {
	if s.indexes == nil {
		s.indexes = map[string][]industryHit{}
	}
	hits, ok := s.indexes[query]
	if !ok {
		var err error
		hits, err = industryIndex(ctx, query)
		if err != nil {
			return nil, err
		}
		s.indexes[query] = hits
	}
	var articles []IndustryArticle
	seen := map[string]bool{}
	for _, hit := range hits {
		if !articleCode.MatchString(hit.Code) || hit.Date < since || seen[hit.Code] || !pattern.MatchString(strings.NewReplacer("／", "/", "％", "%").Replace(compactIndustry(hit.Content+hit.Title))) {
			continue
		}
		seen[hit.Code] = true
		item, cached := s.cache[hit.Code]
		if !cached {
			address := "https://finance.eastmoney.com/a/" + hit.Code + ".html"
			raw, err := industryFetch(ctx, address, 2<<20)
			if err == nil {
				item, _ = parseIndustryArticle(string(raw), address, time.Now())
			}
			if s.cache == nil {
				s.cache = map[string]IndustryArticle{}
			}
			s.cache[hit.Code] = item
		}
		if item.Day >= since && pattern.MatchString(item.Text) {
			articles = append(articles, item)
		}
		if len(articles) >= 4 || len(seen) >= 7 {
			break
		}
	}
	return articles, nil
}

// Read only the public article section, excluding summaries and member pages.
func PotashArticles(ctx context.Context, since string) ([]IndustryArticle, error) {
	raw, err := industryFetch(ctx, "https://list.oilchem.net/462/2812/", 2<<20)
	if err != nil {
		return nil, err
	}
	links := regexp.MustCompile(`href="(https://www\.oilchem\.net/[0-9]{2}-[0-9]{4}-[0-9]{2}-[a-f0-9]{16}\.html)"\s+target="_blank">\[隆众聚焦\]`)
	var out []IndustryArticle
	for _, link := range links.FindAllStringSubmatch(string(raw), 7) {
		raw, err := industryFetch(ctx, link[1], 2<<20)
		if err != nil {
			continue
		}
		head, body, ok := strings.Cut(string(raw), `id="content">`)
		if !ok {
			continue
		}
		body, _, ok = strings.Cut(body, `class="div2 content-bottom-img"`)
		stamp := newsDate.FindStringSubmatch(head)
		if !ok || stamp == nil || strings.Contains(body, "若需浏览此条信息") {
			continue
		}
		at := parseNewsPublished(stamp[1])
		day := at.In(shanghaiLoc).Format(time.DateOnly)
		if at.IsZero() || at.After(time.Now()) || day < since {
			continue
		}
		if text := articleText(body); text != "" {
			out = append(out, IndustryArticle{URL: link[1], Publisher: "隆众资讯", Day: day, Text: text})
		}
	}
	return out, nil
}
