package datasource

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHithinkNotices(t *testing.T) {
	const cursor = "1.788797014689449E+9"
	const seq = "aB01._~+=-"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/news/notice/list":
			if q.Get("thscode") != "300033.SZ" || q.Get("limit") != "1" || q.Get("classify") != "all" {
				t.Error(q)
			}
			switch q.Get("ctime") {
			case "0":
				fmt.Fprintf(w, `{"code":0,"data":{"total":2,"items":[{"seq":%q,"title":"销售简报","date":null,"pc_url":"https://example.org/1","time":%q}],"next_ctime":%q}}`, seq, cursor, cursor)
			case cursor:
				io.WriteString(w, `{"code":0,"data":{"total":2,"items":[],"next_ctime":null}}`)
			default:
				t.Error(q)
			}
		case "/api/news/notice/detail":
			if q.Get("seq") != seq {
				t.Error(q)
			}
			fmt.Fprintf(w, `{"code":0,"data":{"seq":%q,"title":"销售简报","summary":null,"monthly_report_interpretation":{"has_findings":true}}}`, seq)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewHithinkClient(srv.URL, "fixture")
	c.MinInterval = 0
	page, err := c.FetchNotices(t.Context(), "300033.SZ", "0", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].Date != nil || *page.NextCTime != cursor {
		t.Fatal(page, err)
	}
	d, err := c.FetchNoticeDetail(t.Context(), page.Items[0].Seq)
	if err != nil || d.Title != page.Items[0].Title || d.Summary != nil || d.MonthlyReportInterpretation["has_findings"] != true {
		t.Fatal(d, err)
	}
	end, err := c.FetchNotices(t.Context(), "300033.SZ", *page.NextCTime, 1)
	if err != nil || len(end.Items) != 0 || end.NextCTime != nil {
		t.Fatal(end, err)
	}
}

func TestHithinkNoticeValidation(t *testing.T) {
	var client *HithinkClient // Invalid inputs must fail before invoking Get.
	for _, args := range []struct {
		code, cursor string
		limit        int
	}{{"300033", "0", 1}, {"300033.SZ", " ", 1}, {"300033.SZ", "0", 0}, {"300033.SZ", "0", 101}} {
		if _, err := client.FetchNotices(t.Context(), args.code, args.cursor, args.limit); err == nil {
			t.Fatal(args)
		}
	}
	for _, seq := range []string{"", ".", "..", "bad/seq", "a b"} {
		if _, err := client.FetchNoticeDetail(t.Context(), seq); err == nil {
			t.Fatal(seq, err)
		}
	}
	for _, data := range []string{`{}`, `{"items":null}`, `{"items":[{"seq":"1","title":"test","time":"1","pc_url":"https://example.org"}],"next_ctime":"2"}`, `{"seq":"2","title":"mismatch"}`, `{"seq":"1","title":" "}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"code":0,"data":%s}`, data) }))
		c := NewHithinkClient(srv.URL, "fixture")
		c.MinInterval = 0
		if _, err := c.FetchNotices(t.Context(), "300033.SZ", "0", 1); err == nil {
			t.Error(data)
		}
		if _, err := c.FetchNoticeDetail(t.Context(), "1"); err == nil {
			t.Error(data)
		}
		srv.Close()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"code":3001,"data":{"seq":"1","title":"test"}}`)
	}))
	defer srv.Close()
	c := NewHithinkClient(srv.URL, "fixture")
	_, err := c.FetchNoticeDetail(t.Context(), "1")
	var business *HithinkEnvelopeError
	if !errors.As(err, &business) || business.Code != 3001 {
		t.Fatal(err)
	}
}
