package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestResearchWebBoundary(t *testing.T) {
	s := maintenanceTestStore(t)
	if _, err := s.OLTP.Exec(t.Context(), `INSERT INTO market_instrument(code,kind,name) VALUES ('600001.SH','stock','示例股份')`); err != nil {
		t.Fatal(err)
	}
	grants := []string{"web_search", "web_fetch"}
	for _, x := range []struct {
		code, word string
		grants     []string
		want       string
	}{
		{"600001.SH", "经营数据", grants[:1], "WEB_NOT_AUTHORIZED"},
		{"600001.SH", "经营数据", grants[1:], "WEB_NOT_AUTHORIZED"},
		{"600001.SH", "公司公告 用户持仓", grants, "WEB_INVALID_QUERY"},
		{"600001.SH\n私人问题", "公司公告", grants, "WEB_INVALID_QUERY"},
		{"600002.SH", "公司公告", grants, "WEB_INVALID_QUERY"},
		{"600001.SH", "公司公告", grants, "WEB_NOT_CONFIGURED"},
	} {
		if _, err := fetchResearchWeb(t.Context(), s, x.code, x.word, x.grants); err == nil || err.Error() != x.want {
			t.Fatalf("%+v: %v", x, err)
		}
	}
	for err, want := range map[error]string{errors.New("sensitive HTTP 429"): "WEB_RATE_LIMITED", errors.New("sensitive HTTP 403"): "WEB_AUTH_FAILED", errors.New("sensitive"): "WEB_FETCH_FAILED", context.DeadlineExceeded: "WEB_TIMEOUT"} {
		if got := researchWebError(t.Context(), err); got.Error() != want {
			t.Fatal(got)
		}
	}
}

func TestResearchWebVerification(t *testing.T) {
	now := time.Now().UTC()
	var items []datasource.WebNews
	for _, k := range []string{"searchOnly", "future", "stale", "unrelated", "untrusted", "valid", "valid", "second"} {
		items = append(items, datasource.WebNews{URL: k, Snippet: "600001", Published: now, BodyVerified: true})
	}
	fetch := func(_ context.Context, s *datasource.WebNews) error {
		if !s.Published.IsZero() || s.BodyVerified || s.Snippet != "" {
			t.Fatal("search metadata trusted")
		}
		s.Domain = "www.stcn.com"
		s.Fetched = now
		s.BodyVerified = true
		s.Snippet = "示例股份经营数据"
		s.Published = now.Add(-time.Hour)
		switch s.URL {
		case "searchOnly":
			s.BodyVerified = false
		case "future":
			s.Published = now.Add(time.Hour)
		case "stale":
			s.Published = now.Add(-49 * time.Hour)
		case "unrelated":
			s.Snippet = "同行"
		case "untrusted":
			s.Domain = "example.org"
		}
		return nil
	}
	got, err := verifiedResearchNews(t.Context(), "600001.SH", "示例股份", items, fetch)
	if err != nil || len(got) != 2 || got[0].URL != "valid" || got[1].URL != "second" {
		t.Fatal(got, err)
	}
	if _, err = verifiedResearchNews(t.Context(), "600001.SH", "示例股份", items[:5], fetch); err == nil || err.Error() != "WEB_NO_QUALIFIED_DATA" {
		t.Fatal(err)
	}
}
