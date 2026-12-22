package workbench

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestHomePulseHistoricalAndQuotes(t *testing.T) {
	h := newHarness(t)
	w := &Workbench{store: h.store}
	for _, q := range []string{`INSERT INTO market_instrument(id,code,name,kind) VALUES(9801,'881980.TI','行业','board'),(9802,'885980.TI','概念','board')`, `INSERT INTO market_board(instrument_id,board_type,active) VALUES(9801,'industry',1),(9802,'concept',1)`} {
		if _, err := h.store.OLTP.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2018-04-13',true),('2018-04-14',false),('2018-04-16',true),('2018-04-17',true)`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(9801,'881980.TI','行业','board'),(9802,'885980.TI','概念','board'),(9803,'601987.SH','甲','stock'),(9804,'601988.SH','乙','stock'),(9805,'601989.SH','丙','stock')`,
		`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,effective_to) VALUES (9801,9803,'2018-04-13',NULL),(9801,9804,'2018-04-13',NULL),(9801,9805,'2018-04-13','2018-04-16'),(9802,9805,'2018-04-17',NULL)`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close,turnover) SELECT id,'day',d::DATE,d::TIMESTAMPTZ,(d||'T09:00:00Z')::TIMESTAMPTZ,c,b,v FROM (VALUES(9803,'2018-04-13',10,10,950),(9803,'2018-04-16',11,10,15),(9804,'2018-04-16',9,10,25),(9805,'2018-04-16',10,10,60),(9801,'2018-04-16',1001,1000,1000),(9802,'2018-04-16',999,1000,1500)) AS r(id,d,c,b,v)`,
		`INSERT INTO market_limit_event(trade_date,event_type,instrument_id,streak_count,fetched_at) VALUES ('2018-04-16','up',9803,3,'2018-04-16T09:00:00Z'),('2018-04-16','break',9804,NULL,'2018-04-16T09:00:00Z')`,
	} {
		if _, err := h.store.OLAP.DB.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	get := func(day string) *pulseData {
		t.Helper()
		data, err := w.homePulse(nil, httptest.NewRequest("GET", "/?date="+day, nil))
		if err != nil {
			t.Fatal(err)
		}
		return data.(*pulseData)
	}
	p := get("2018-04-16")
	if p.Up == nil || *p.Up != 1 || *p.Down != 1 || *p.Flat != 1 || *p.Turnover != 100 || *p.Previous != 950 || *p.LimitUp != 1 || p.LimitDown != nil || *p.Broken != 1 || *p.Streak != 3 || p.AsOf != "2018-04-16T15:00:00+08:00" {
		t.Fatalf("%+v", p)
	}
	if len(p.Industries) != 1 || len(p.Concepts) != 1 || p.Concepts[0].Total != nil || p.Concepts[0].Change != -0.1 {
		t.Fatal(p.Industries, p.Concepts)
	}
	if b := p.Industries[0]; b.Change != 0.1 || *b.Total != 2 || *b.Up != 1 || *b.Limit != 1 {
		t.Fatal(b)
	}
	boards := map[string]pulseQuote{}
	catalog := map[string]*pulseBoard{"881980.TI": {}}
	if err := w.pulseMembers(t.Context(), p, catalog, p.stocks, nil, boards, true); err != nil || p.BoardBasis != "equal_weight" || len(boards) != 1 || round2(boards["881980.TI"].change) != 0 {
		t.Fatal("equal weight", err, boards)
	}
	clear(boards)
	if err := w.pulseMembers(t.Context(), p, map[string]*pulseBoard{"881980.TI": {}}, map[string]pulseQuote{"601987.SH": {change: 10}}, nil, boards, true); err != nil || len(boards) != 0 {
		t.Fatal("insufficient coverage", err, boards)
	}
	if p = get("2018-04-17"); p.Up != nil || p.Previous != nil || p.AsOf != "" || len(p.Gaps) == 0 {
		t.Fatal(p)
	}
	if p = get("2018-04-14"); p.Open == nil || *p.Open || p.Up != nil {
		t.Fatal(p)
	}
	for _, codes := range []string{"", "invalid", strings.Repeat("601987.SH,", 100) + "601987.SH"} {
		if _, err := w.homeQuotes(nil, httptest.NewRequest("GET", "/?date=2018-04-16&codes="+codes, nil)); err == nil {
			t.Fatal(codes)
		}
	}
	out, err := w.homeQuotes(nil, httptest.NewRequest("GET", "/?date=2018-04-16&codes=601987.SH,601987.SH,600000.SH", nil))
	if err != nil {
		t.Fatal(err)
	}
	items := out.(map[string]any)["items"].([]map[string]any)
	if len(items) != 1 || items[0]["price"] != 11.0 || items[0]["change_pct"] != 10.0 || items[0]["as_of"] != "2018-04-16T15:00:00+08:00" {
		t.Fatal(items)
	}
}

func TestPublicPulseStocks(t *testing.T) {
	now := beijingInstant("2026-12-18", "10:00")
	amount := 123456.0
	data := map[string]datasource.PulseStock{}
	for i, delta := range []time.Duration{-time.Second, -2 * time.Minute, -3 * time.Minute, time.Second, -24 * time.Hour} {
		data[fmt.Sprintf("60000%d.SH", i)] = datasource.PulseStock{At: now.Add(delta), Last: 11, Previous: 10, Amount: &amount}
	}
	p := pulseData{Date: "2026-12-18"}
	stocks := map[string]pulseQuote{}
	p.addPublicStocks(data, 5, now, stocks)
	if len(stocks) != 2 || p.StockCoverage.Covered != 2 || p.StockCoverage.Total != 5 || p.AsOf != now.Add(-time.Second).Format(time.RFC3339) || round2(stocks["600000.SH"].change) != 10 {
		t.Fatal(p, stocks)
	}
}

func TestPulseTimeoutIsolation(t *testing.T) {
	const day = "2020-12-18"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/a-share-index/prices/snapshot" {
			<-r.Context().Done()
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"timestamp":%d,"pagination":{"page":1,"pages":1,"total":1},"item":[{"thscode":"600000.SH","continue_day_cnt":3}]}}`, beijingInstant(day, "10:00").UnixMilli())
	}))
	defer server.Close()
	client := datasource.NewHithinkClient(server.URL, "fixture")
	client.HTTP = server.Client()
	client.MinInterval = 0
	p := pulseData{Date: day}
	counts := map[string]int{}
	limits := map[string]bool{}
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	w := Workbench{}
	w.livePulse(ctx, &p, client, nil, map[string]pulseQuote{"600000.SH": {}}, map[string]pulseQuote{}, counts, limits)
	if len(counts) != 3 || !limits["600000.SH"] || p.Streak == nil || *p.Streak != 3 {
		t.Fatal(counts, limits, p.Streak)
	}
}

func TestHomePulseSnapshotBoundaries(t *testing.T) {
	const day = "2026-12-17"
	for _, c := range []struct {
		clock, stamp string
		want         bool
	}{{"15:28", "15:05", true}, {"15:28", "14:59", false}, {"11:45", "11:31", true}, {"11:45", "11:30", true}, {"12:59", "12:58", true}, {"11:45", "11:29", false}, {"11:45", "11:46", false}, {"13:01", "12:59", false}, {"10:08", "10:04", false}, {"10:08", "10:09", false}, {"10:08", "10:07", true}} {
		p := pulseData{Date: day}
		out := map[string]pulseQuote{}
		now := beijingInstant(day, c.clock)
		at := beijingInstant(day, c.stamp)
		raw := fmt.Sprintf(`{"timestamp":%d,"total":1,"item":[{"thscode":"601987.SH","last_price":12,"prev_price":10,"turnover":100}]}`, at.UnixMilli())
		p.snapshot([]byte(raw), now, out, nil)
		if (len(out) == 1) != c.want {
			t.Fatal(c, out)
		}
		if c.want {
			want := at
			if c.clock == "15:28" {
				want = beijingInstant(day, "15:00")
			}
			if pulsePhase(now) == 2 {
				want = beijingInstant(day, "11:30")
			}
			if p.AsOf != want.Format(time.RFC3339) {
				t.Fatal(p.AsOf)
			}
		}
		for _, bad := range []string{strings.Replace(raw, `"total":1`, `"total":2`, 1), strings.Replace(raw, fmt.Sprint(at.UnixMilli()), fmt.Sprint(at.AddDate(0, 0, -1).UnixMilli()), 1)} {
			m := map[string]pulseQuote{}
			p.snapshot([]byte(bad), now, m, nil)
			if len(m) > 0 {
				t.Fatal(bad)
			}
		}
	}
}
