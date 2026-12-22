package executor

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestIntradayQuoteWindows(t *testing.T) {
	const day = "2026-12-14"
	for _, tc := range []struct {
		source, now string
		valid       bool
	}{
		{"09:29", "09:30", false}, {"09:30", "09:32", true}, {"09:30", "09:33", false},
		{"11:29", "11:30", false}, {"11:30", "12:59", true}, {"12:59", "13:00", false},
		{"13:00", "13:00", true}, {"14:59", "15:00", false}, {"14:58", "14:57", false},
	} {
		at, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+tc.source, marketTZ)
		now, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+tc.now, marketTZ)
		if quoteFresh(at, now, day) != tc.valid || quoteFresh(at.AddDate(0, 0, -1), now, day) {
			t.Fatal(tc)
		}
	}
}

func TestIntradayRotationBatchClock(t *testing.T) {
	ctx := t.Context()
	store := maintenanceTestStore(t)
	for _, sql := range []string{
		`WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i<151)
		 INSERT INTO market_instrument(id,code,name,kind) SELECT i,printf('%06d.TI',880000+i),'板块','board' FROM ids`,
		`INSERT INTO market_board(instrument_id,board_type,active,created_at)
		 SELECT id,CASE WHEN id<=150 THEN 'industry' ELSE 'concept' END,1,'2026-01-01' FROM market_instrument WHERE kind='board'`,
	} {
		if _, err := store.OLTP.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 1, 5, 10, 28, 0, 0, marketTZ)
	for _, future := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/a-share/prices/snapshot" {
				fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"total":1,"item":[{"thscode":"600001.sh","open_price":1,"high_price":2,"low_price":1,"last_price":2,"prev_price":1,"price_change":1}]}}`, now.UnixMilli())
				return
			}
			codes := strings.Split(r.URL.Query().Get("thscodes"), ",")
			stamp := now
			if codes[0] == "880151.TI" {
				stamp = now.Add(50 * time.Millisecond)
				if future {
					stamp = now.Add(time.Hour)
				}
			} else {
				time.Sleep(80 * time.Millisecond) // 第二批的行情在首批返回前更新。
			}
			fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"item":[`, stamp.UnixMilli())
			for i, code := range codes {
				if i > 0 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"thscode":%q,"open_price":100,"high_price":102,"low_price":99,"last_price":101,"prev_price":100}`, code)
			}
			fmt.Fprint(w, `]}}`)
		}))
		client := datasource.NewHithinkClient(server.URL, "fixture")
		client.MinInterval = 0
		pack, err := fetchIntradayQuotes(ctx, store, client, "2026-01-05", now)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		if pack.Stocks["600001.SH"].Close != 2 || pack.breadth["rising"] != 1 || pack.Indices["000300.SH"].Close != 101 || pack.AsOf.After(pack.CapturedAt) || !pack.oldest.Equal(now) {
			t.Fatalf("共享行情源时点或代码不正确：%v，%v", pack.AsOf, pack.Gaps)
		}
		cache := intradayCache{store, pack}
		if !cache.hit(store, "2026-01-05", now.Add(time.Minute), false) || cache.hit(store, "2026-01-05", now.Add(time.Minute), true) || cache.hit(store, "2026-01-05", now.Add(3*time.Minute), false) {
			t.Fatal("缓存未按最早时间或强刷失效")
		}
		groups, gaps := intradayRotation(ctx, store, pack, "2026-01-05", "")
		if len(groups) != 2 || groups[0].Comparable != 150 || groups[1].Expected != 1 {
			t.Fatalf("板块分组不正确：%+v，缺项：%v", groups, gaps)
		}
		if future {
			if groups[1].Comparable != 0 || len(gaps) != 1 || !strings.Contains(gaps[0], "概念板块实时涨跌数据缺失") {
				t.Fatalf("应拒绝未来行情并提示中文缺项：%+v，%v", groups[1], gaps)
			}
		} else if groups[1].Rising != 1 || len(gaps) != 0 {
			t.Fatalf("误拒后续批次正常行情：%+v，%v", groups[1], gaps)
		}
	}
}
