package datasource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestDiscoverNotices(t *testing.T) {
	const code = "002714.SZ"
	day, old, future := "2025-12-04", "2025-11-01", "2099-01-01"
	notices := []Notice{{Date: &old, Title: "牧原股份：2025年三季度报告"}, {Date: &day, Title: "牧原股份：2025年三季度报告（更正后）"}, {Date: &old, Title: "牧原股份：2025年10月份销售简报"}, {Date: &day, Title: "牧原股份：2025年11月份销售简报"}, {Date: &future, Title: "牧原股份：未来销售简报"}, {Title: "无日期"}, {Date: &day, Title: "牧原股份：2025年三季度报告摘要"}}
	calls := 0
	lookup := func(ctx context.Context, d, name string) ([]Disclosure, error) {
		calls++
		if name != "牧原股份" {
			t.Fatal(name)
		}
		return []Disclosure{
			{Code: code, Day: day, ID: "1", Title: "牧原股份2025年11月份销售简报"}, {Code: code, Day: day, ID: "2", Title: "2025年三季度报告(更正后)"}, {Code: code, Day: old, ID: "3", Title: "2025年三季度报告"}, {Code: "600001.SH", Day: day, ID: "4", Title: "2025年11月份销售简报"},
		}, nil
	}
	rows, err := discoverNotices(t.Context(), code, notices, lookup)
	if err != nil || len(rows) != 3 || rows[0].ID != "1" || rows[1].ID != "2" || rows[2].ID != "3" || calls != 2 {
		t.Fatal(rows, calls, err)
	}
	rows, err = discoverNotices(t.Context(), code, notices[2:3], lookup)
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	fail := errors.New("provider failed")
	_, err = discoverNotices(t.Context(), code, notices, func(context.Context, string, string) ([]Disclosure, error) { return nil, fail })
	if !errors.Is(err, fail) {
		t.Fatal(err)
	}
}

func TestDiscoverDisclosuresEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/news/notice/list" || r.URL.Query().Get("limit") != "100" {
			t.Error(r.URL)
		}
		w.Write([]byte(`{"code":0,"data":{"items":[]}}`))
	}))
	defer srv.Close()
	c := NewHithinkClient(srv.URL, "fixture")
	if _, err := c.DiscoverDisclosures(t.Context(), "bad"); err == nil {
		t.Fatal("accepted bad stock")
	}
	rows, err := c.DiscoverDisclosures(t.Context(), "002714.SZ")
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestDiscoverCNInfoLive(t *testing.T) {
	if os.Getenv("CNINFO_DISCOVERY_TEST") != "1" {
		t.Skip("optional online test")
	}
	day := "2026-12-08"
	rows, err := discoverNotices(t.Context(), "002714.SZ", []Notice{{Date: &day, Title: "牧原股份：2026年11月份销售简报"}}, lookupCNNotices)
	if err != nil || len(rows) != 1 || rows[0].URL != "https://static.cninfo.com.cn/finalpage/2026-12-08/1225711881.PDF" || rows[0].Kind != "operating" {
		t.Fatal(rows, err)
	}
	t.Log(rows)
}
