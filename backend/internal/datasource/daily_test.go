package datasource

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAllASnapshot(t *testing.T) {
	const day = "2026-12-14"
	now := time.Date(2026, 12, 14, 14, 7, 0, 0, shanghaiLoc)
	row := map[string]any{"thscode": "600001.sh", "open_price": 9, "high_price": 11, "low_price": 8, "last_price": 10, "prev_price": 9}
	for _, tc := range []struct {
		total int
		rows  []any
		valid bool
	}{
		{1, []any{row}, true}, {2, []any{row}, false}, {2, []any{row, row}, false}, {0, nil, false},
	} {
		raw, _ := json.Marshal(map[string]any{"timestamp": now.UnixMilli(), "total": tc.total, "item": tc.rows})
		bars, err := ParseAllASnapshot(raw, day, now)
		if (err == nil) != tc.valid {
			t.Fatalf("%v: %v", tc, err)
		}
		if tc.valid {
			b := bars["600001.SH"]
			if b.BarTime != now.Format(time.RFC3339Nano) || b.Freq != "quote" || b.PrevClose == nil || *b.PrevClose != 9 {
				t.Fatal(b)
			}
		}
	}
}

func TestCollectionSnapshotRejectsUnverifiedQuotes(t *testing.T) {
	const day = "2026-12-08"
	now := time.Date(2026, 12, 8, 17, 15, 0, 0, shanghaiLoc)
	complete := map[string]any{"thscode": "600001.SH", "open_price": 9, "high_price": 11, "low_price": 8, "last_price": 10}
	for _, tc := range []struct {
		name      string
		business  int
		timestamp any
		rows      []map[string]any
		wantErr   bool
		count     int
	}{
		{"complete", 0, now.Add(-time.Hour).UnixMilli(), []map[string]any{complete}, false, 1},
		{"stale", 0, now.AddDate(0, 0, -1).UnixMilli(), []map[string]any{complete}, true, 0},
		{"intraday", 0, now.Add(-3 * time.Hour).UnixMilli(), []map[string]any{complete}, true, 0},
		{"future", 0, now.Add(time.Hour).UnixMilli(), []map[string]any{complete}, true, 0},
		{"unknown", 0, nil, []map[string]any{complete}, true, 0},
		{"missing OHLC", 0, now.UnixMilli(), []map[string]any{{"thscode": "600001.SH", "last_price": 10}}, false, 0},
		{"duplicate", 0, now.UnixMilli(), []map[string]any{complete, complete}, false, 0},
		{"business error", 1002, now.UnixMilli(), []map[string]any{complete}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/a-share/prices/snapshot" || r.URL.Query().Get("thscodes") != "600001.SH" {
					t.Errorf("unexpected URL %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": tc.business, "data": map[string]any{"timestamp": tc.timestamp, "item": tc.rows}})
			}))
			defer server.Close()
			c := NewHithinkClient(server.URL, "unused-fixture-key")
			bars, err := c.FetchCollectionSnapshot(context.Background(), []string{"600001.SH"}, true, day, now)
			if (err != nil) != tc.wantErr || len(bars) != tc.count {
				t.Fatalf("bars %v err %v", bars, err)
			}
		})
	}
}
