package datasource

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestHithinkEnvelopeAndRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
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
