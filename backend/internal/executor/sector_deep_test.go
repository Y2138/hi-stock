package executor

import (
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/indicators"
)

func TestSectorDeepFreeze(t *testing.T) {
	store := maintenanceTestStore(t)
	_, err := store.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (1,'A','stock'),(2,'B','stock'),(3,'C','stock');
 INSERT INTO market_limit_event(instrument_id,trade_date,event_type,streak_count,fetched_at,first_event_time) VALUES
 (1,'2026-12-22','up',2,'2026-12-22 09:10:00+00','2026-12-22 01:35:00+00'),
 (1,'2026-12-21','up',1,'2026-12-21 09:10:00+00',NULL),
 (3,'2026-12-22','up',1,'2026-12-22 10:00:00+00',NULL),
 (2,'2026-12-22','up',1,'2026-12-22 10:01:00+00',NULL),
 (2,'2026-12-23','up',4,'2026-12-22 09:00:00+00',NULL);
 INSERT INTO market_bar(instrument_id,bar_date,freq,adjustment,open,high,low,close,bar_time,fetched_at)
 SELECT 1,'2026-12-22','30m','none',10,11,9,10,TIMESTAMPTZ '2026-12-22 02:00:00+00'+i*INTERVAL 30 MINUTE,'2026-12-22 08:00:00+00' FROM range(11) t(i);
 INSERT INTO market_bar SELECT * REPLACE(2 AS instrument_id, TIMESTAMPTZ '2026-12-22 11:00:00+00' AS fetched_at) FROM market_bar;`)
	if err != nil {
		t.Fatal(err)
	}
	run := sectorRun{Day: "2026-12-22", Cutoff: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	run.Daily = &sectorSnapshot{Stocks: map[string]sectorStock{"A": {Deep: "历史", Price: 10}, "B": {Price: 10}, "C": {Price: 11}}}
	if err := freezeSectorDeep(t.Context(), store, &run); err != nil {
		t.Fatal(err)
	}
	a, b := run.Daily.Stocks["A"], run.Daily.Stocks["B"]
	if a.Streak != 2 || !strings.Contains(a.Deep, "历史；两周最近事件 12-22:2连板@09:35 12-21:首板") || !strings.Contains(a.Deep, "30分收盘序列") {
		t.Fatal(a)
	}
	if b.Streak != 0 || strings.Contains(b.Deep, "板@") || strings.Contains(b.Deep, "事件") || !strings.Contains(b.Deep, "分时缺(0/8)") {
		t.Fatal(b)
	}
	if c := run.Daily.Stocks["C"]; c.Streak != 1 || !strings.Contains(c.Deep, "12-22:首板") || !run.Daily.CapturedAt.Equal(run.Cutoff) {
		t.Fatal(c, run.Daily.CapturedAt)
	}
}

func TestSectorDeepHistory(t *testing.T) {
	bars := make([]indicators.TopicBar, 120)
	for i := range bars {
		bars[i] = indicators.TopicBar{Date: "2026-12-21", Low: 9, High: 11, Close: 10, Volume: 130000}
	}
	bars[0].High = 12
	stock := sectorStock{Price: 11}
	if got := sectorDeepHistory(bars, stock); !strings.Contains(got, "120/120日范围9.00~12.00") || !strings.Contains(got, "120日+10.0%") {
		t.Fatal(got)
	}
	if got := sectorDeepHistory(bars[119:], stock); !strings.Contains(got, "12-21:9.00/11.00/10.00/13.0") || strings.Contains(got, "%") {
		t.Fatal(got)
	}
}
