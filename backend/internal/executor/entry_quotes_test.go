package executor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestEntryQuotes(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	const day = "2026-12-16"
	for _, sql := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT date '2026-12-16'-CAST(i AS INT),true,'2026-01-01T00:00:00Z' FROM range(0,6) t(i)`,
		`INSERT INTO market_instrument(id,code,kind,name) SELECT i, (600000+i)::VARCHAR||'.SH','stock','测试股' FROM range(1,41) t(i)`,
		`INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,open,high,low,close,prev_close,adjustment,channel,fetched_at,close_raw,volume,volume_unit) SELECT id,trade_date,'day',(trade_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai'),10,CASE WHEN trade_date='2026-12-13' THEN 13 ELSE 11 END,9,10,10,'forward','fixture','2026-12-15T09:00:00Z',10,200,'股' FROM market_trading_day CROSS JOIN market_instrument WHERE trade_date<'2026-12-16'`,
		`INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,close,prev_close,adjustment,channel,fetched_at,close_raw,volume,volume_unit) VALUES (1,'2026-12-16','day','2026-12-16T00:00:00Z',12,10,'forward','fixture','2026-12-16T07:01:00Z',12,200,'股'),(2,'2026-12-16','day','2026-12-16T00:00:00Z',999,10,'forward','fixture','2026-12-16T06:59:00Z',999,100,'股')`,
		`INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,close,adjustment,channel,fetched_at) SELECT 1,'2026-12-16','30m',at_time,10,'none','fixture',at_time FROM generate_series(TIMESTAMPTZ '2026-12-16 10:00:00+08',TIMESTAMPTZ '2026-12-16 11:30:00+08',INTERVAL 30 MINUTE) t(at_time)`,
	} {
		if _, err := s.OLAP.DB.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	var codes []string
	for i := 1; i <= 40; i++ {
		codes = append(codes, fmt.Sprintf("%06d.SH", 600000+i))
	}
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, marketTZ)
	run := func(now, stamp time.Time, phase string, selected, want []string, success bool) map[string]manualStock {
		t.Helper()
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path != "/api/a-share/prices/snapshot" || r.URL.Query().Get("thscodes") != strings.Join(want, ",") {
				t.Errorf("unexpected quote scope %s", r.URL)
			}
			var rows []map[string]any
			for _, code := range want {
				if code == codes[39] {
					continue
				}
				prev := 10
				if code == codes[38] {
					prev = 9
				}
				rows = append(rows, map[string]any{"thscode": code, "open_price": 10, "high_price": 11, "low_price": 9, "last_price": 11, "prev_price": prev, "volume": 100})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"timestamp": stamp.UnixMilli(), "item": rows}})
		}))
		got, frozen, err := entryQuoteBatch(ctx, s, day, phase, selected, datasource.NewHithinkClient(srv.URL, "fixture"), func() time.Time { return now })
		srv.Close()
		if (err == nil) != success || success && !frozen.Equal(now) || calls != min(1, len(want)) {
			t.Fatalf("now=%v stamp=%v frozen=%v calls=%d err=%v", now, stamp, frozen, calls, err)
		}
		return got
	}
	closeAt := start.Add(15 * time.Hour)
	now := closeAt.Add(2 * time.Minute)
	got := run(now, closeAt, "postclose", append(codes, codes[0]), codes[1:], true)
	if len(got) != 40 || got[codes[0]].Price != 12 || got[codes[39]].Price != 0 || len(got[codes[39]].Gaps) == 0 {
		t.Fatal("local close or missing quote mishandled")
	}
	for _, code := range codes[1:38] {
		q := got[code]
		f := q.Facts.(manualStockFacts)
		if q.Price != 11 || !q.AsOf.Equal(closeAt) || f.Price.At.Hour() != 15 || f.Price.Freq != "day" || f.Price.Date != day || *f.Volume != 100 || f.ForwardDays != 5 || f.Resistance != 13 || f.Basis != "前高" || *f.Indicators.MA5 != 10.2 || f.History[0].Source != "hithink_closing_snapshot" || len(f.History) != 6 {
			t.Fatal(code, marketJSONString(q))
		}
	}
	if f := got[codes[38]].Facts.(manualStockFacts); f.Resistance != 0 || f.Indicators.MA5 != nil || len(f.History) != 1 {
		t.Fatal("unverified price chain")
	}
	for _, stamp := range []time.Time{closeAt.AddDate(0, 0, -1), closeAt.Add(-time.Second), now.Add(time.Second)} {
		if q := run(now, stamp, "postclose", codes[1:2], codes[1:2], true)[codes[1]]; q.Price != 0 || len(q.Gaps) == 0 {
			t.Fatal(q)
		}
	}
	var count int
	if err := s.OLAP.DB.QueryRowContext(ctx, `SELECT count(*) FROM market_bar WHERE bar_date='2026-12-16' AND freq='day'`).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	lunch := start.Add(11*time.Hour + 30*time.Minute)
	resume := start.Add(13 * time.Hour)
	one := codes[:1]
	run(lunch, lunch, "intraday", one, nil, false)
	run(resume.Add(-time.Second), lunch, "intraday", one, nil, false)
	for _, tc := range []struct {
		now, stamp time.Time
		ok         bool
	}{{resume, lunch, false}, {resume, resume.Add(-time.Second), false}, {resume, resume, true}, {resume.Add(3 * time.Minute), resume, false}} {
		q := run(tc.now, tc.stamp, "intraday", one, one, true)[one[0]]
		if !tc.ok && (q.Price != 0 || len(q.Gaps) == 0) {
			t.Fatal(q)
		}
		if tc.ok {
			f := q.Facts.(manualStockFacts)
			if !q.AsOf.Equal(tc.stamp) || f.Price.Freq != "quote" || *f.Temporary.MA5 != 10.2 || len(f.Intervals) != 4 {
				t.Fatal(q)
			}
		}
	}
	run(closeAt, closeAt, "intraday", one, nil, false)
	run(closeAt.Add(-time.Second), closeAt, "postclose", one, nil, false)
}
