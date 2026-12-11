package datasource

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestHithinkEnvelopeAndRetry(t *testing.T) {
	var attempts, businessAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-api-key") != "dummy-token" || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
			t.Error("expected credential only in X-api-key header")
		}
		switch r.URL.Path {
		case "/business-retry":
			if businessAttempts.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"code":4001,"message":"quota"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		case "/missing-code":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/retry-ok":
			if attempts.Add(1) == 1 {
				http.Error(w, "rate limit", http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"rows": 2}})
		case "/biz-error":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 40001, "message": "quota exceeded", "data": map[string]any{}})
		case "/empty-data":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": nil})
		}
	}))
	defer srv.Close()

	client := NewHithinkClient(srv.URL, "dummy-token")
	client.MinInterval = 5 * time.Millisecond
	client.MaxRetries = 2

	data, err := client.Get(context.Background(), "/retry-ok", nil)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if attempts.Load() != 2 || len(data) == 0 {
		t.Fatalf("unexpected retry attempts=%d data=%s", attempts.Load(), string(data))
	}

	if _, err := client.Get(context.Background(), "/biz-error", nil); err == nil {
		t.Fatal("expected code != 0 to fail explicitly")
	}
	if _, err := client.Get(context.Background(), "/business-retry", nil); err != nil || businessAttempts.Load() != 2 {
		t.Fatalf("business 4001 did not retry: attempts=%d err=%v", businessAttempts.Load(), err)
	}
	if _, err := client.Get(context.Background(), "/missing-code", nil); err == nil {
		t.Fatal("expected a missing envelope code to fail")
	}
	if _, err := client.Get(context.Background(), "/empty-data", nil); err == nil {
		t.Fatal("expected null data to fail explicitly")
	}
}

func TestUpsertBarsToDuckDB(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	vol := 12000.0
	bars := []BarRecord{
		{InstrumentID: 1, Freq: "day", BarDate: "2026-04-01", BarTime: "", Open: 10, High: 11, Low: 9.8, Close: 10.5, Volume: &vol, Adjustment: "qfq"},
		{InstrumentID: 1, Freq: "day", BarDate: "2026-04-02", BarTime: "", Open: 10.5, High: 11.2, Low: 10.2, Close: 11.0, Volume: &vol, Adjustment: "qfq"},
	}
	n, err := UpsertBarsToDuckDB(ctx, store.OLAP, bars)
	if err != nil || n != 2 {
		t.Fatalf("upsert failed: n=%d err=%v", n, err)
	}
	// Upsert overlapping date with updated close
	bars[1].Close = 11.15
	if _, err := UpsertBarsToDuckDB(ctx, store.OLAP, bars[1:]); err != nil {
		t.Fatalf("upsert overlap failed: %v", err)
	}
	var count int
	var latestClose float64
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT count(*), max(close) FROM market_bar WHERE instrument_id=1`).Scan(&count, &latestClose); err != nil {
		t.Fatalf("query failed: %v", err)
	}
	if count != 2 || latestClose != 11.15 {
		t.Fatalf("expected 2 bars with close=11.15, got count=%d close=%v", count, latestClose)
	}
}

func TestWebNewsNativeSources(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 45, 0, 0, time.UTC)
	data := `{"content":[{"type":"web_search_tool_result","content":[{"type":"web_search_result","title":"公开公告","url":"https://www.pbc.gov.cn/article.html"},{"type":"web_search_result","title":"非财经网页","url":"https://example.com/"}]},{"type":"text","citations":[{"url":"https://www.pbc.gov.cn/article.html","cited_text":"公告摘要"}]}]}`
	items, err := decodeWebNews(strings.NewReader(data), now, 4)
	if err != nil || len(items) != 1 || items[0].Snippet != "公告摘要" || !items[0].Published.IsZero() {
		t.Fatalf("native result %v %v", items, err)
	}
	raw := `<meta property="article:published_time" content="2026-12-09T08:40:00+08:00"><p>` + strings.Repeat("公开公告", 40) + `</p>`
	if err := parseWebNewsBody(raw, &items[0]); err != nil || !items[0].BodyVerified || !items[0].Published.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("body time verification %v %v", items[0], err)
	}
	_, err = decodeWebNews(strings.NewReader(`{"content":[{"type":"web_search_tool_result","content":[{"type":"web_search_tool_result_error"}]}]}`), now, 4)
	if err == nil {
		t.Fatal("provider error treated as successful empty search")
	}
}
