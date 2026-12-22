package executor

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// The acquisition caller must resolve an authorized stock before freezing a new
// run. Never send a research question, position, account or model prompt.
func fetchResearchWeb(ctx context.Context, s *storage.Store, code, keyword string, grants []string) ([]datasource.WebNews, error) {
	if !slices.Contains(grants, "web_search") || !slices.Contains(grants, "web_fetch") {
		return nil, errors.New("WEB_NOT_AUTHORIZED")
	}
	if !manualShareCode.MatchString(code) || !slices.Contains([]string{"公司公告", "经营数据", "产销快报", "业绩说明会", "行业政策", "供需价格", "原材料成本"}, keyword) {
		return nil, errors.New("WEB_INVALID_QUERY")
	}
	if s == nil || s.OLTP == nil {
		return nil, errors.New("WEB_NOT_CONFIGURED")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var name string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce(name,'') FROM market_instrument WHERE code=? AND kind='stock'`, code).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("WEB_INVALID_QUERY")
	}
	if err != nil {
		return nil, researchWebError(ctx, err)
	}
	var key, base string
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce(api_key,''),coalesce(base_url,'') FROM llm_provider WHERE provider_key='deepseek' AND enabled=1`).Scan(&key, &base)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, researchWebError(ctx, err)
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host != "api.deepseek.com" || u.User != nil || strings.TrimSpace(key) == "" {
		return nil, errors.New("WEB_NOT_CONFIGURED")
	}
	items, err := datasource.SearchWebNews(ctx, key, code+" A股 "+keyword+" 近48小时公开报道原文", 3)
	if err != nil {
		return nil, researchWebError(ctx, err)
	}
	return verifiedResearchNews(ctx, code, strings.TrimSpace(name), items, datasource.FetchWebNewsBody)
}

func researchWebError(ctx context.Context, err error) error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return errors.New("WEB_TIMEOUT")
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		return errors.New("WEB_CANCELLED")
	case strings.HasSuffix(err.Error(), "HTTP 429"):
		return errors.New("WEB_RATE_LIMITED")
	case strings.HasSuffix(err.Error(), "HTTP 401"), strings.HasSuffix(err.Error(), "HTTP 403"):
		return errors.New("WEB_AUTH_FAILED")
	default:
		return errors.New("WEB_FETCH_FAILED")
	}
}

func verifiedResearchNews(ctx context.Context, code, name string, items []datasource.WebNews, fetch func(context.Context, *datasource.WebNews) error) ([]datasource.WebNews, error) {
	var out []datasource.WebNews
	var failure error
	seen := map[string]bool{}
	for _, item := range items {
		if ctx.Err() != nil {
			failure = researchWebError(ctx, ctx.Err())
			break
		}
		// Discard search metadata before verifying the article and its own time.
		src := datasource.WebNews{URL: item.URL, Title: item.Title}
		if err := fetch(ctx, &src); err != nil {
			failure = researchWebError(ctx, err)
			if failure.Error() == "WEB_RATE_LIMITED" {
				break
			}
			continue
		}
		if !src.BodyVerified || src.Published.IsZero() || src.Fetched.After(time.Now()) || src.Published.After(src.Fetched) || src.Fetched.Sub(src.Published) > 48*time.Hour || datasource.WebNewsLevel(src.Domain) == "" || seen[src.URL] {
			continue
		}
		if !strings.Contains(src.Snippet, code[:6]) && (name == "" || !strings.Contains(src.Snippet, name)) {
			continue
		}
		seen[src.URL] = true
		out = append(out, src)
		if len(out) == 2 {
			break
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	if failure != nil {
		return nil, failure
	}
	return nil, errors.New("WEB_NO_QUALIFIED_DATA")
}
