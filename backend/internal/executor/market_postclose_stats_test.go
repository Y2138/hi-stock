package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestPostcloseStatsFrozen(t *testing.T) {
	s, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(1,'000001.SH','index');
 INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT d,true,'2026-01-01T00:00:00Z' FROM unnest(generate_series(date '2026-01-01',date '2026-01-10',interval 1 day)) AS days_(d);
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,high,low,close,volume,volume_unit,fetched_at)
 SELECT 1,'day',d,d AT TIME ZONE 'UTC',h,l,c,v,'股',d AT TIME ZONE 'UTC'+interval 8 hour FROM
 (SELECT date '2026-01-01'+n-1 AS d,h,l,c,v FROM (VALUES
 (1,101,95,100,10),(2,106,96,97,20),(3,99,93,95,10),
 (4,100,90,91,20),(5,103,91,100,10),(6,106,96,97,20),
 (8,103,92,100,10),(9,106,96,97,20),(10,97,80,83,30)) x(n,h,l,c,v));
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,low,close,fetched_at,adjustment)
 VALUES (1,'30m','2026-01-02','2026-01-02T07:00:00Z',97,96.01,97,'2026-01-02T07:01:00Z',NULL),
 (1,'30m','2026-01-04','2026-01-04T07:00:00Z',92,90,91,'2026-01-09T11:00:00Z','none'),
 (1,'30m','2026-01-09','2026-01-09T07:00:00Z',96,96,97,'2026-01-09T07:01:00Z','none');`)
	if err != nil {
		t.Fatal(err)
	}
	f := marketFacts{TradeDate: "2026-01-09", Cutoff: time.Date(2026, 1, 9, 10, 0, 0, 0, time.UTC)}
	if err = loadPostcloseStats(t.Context(), s.OLAP.DB, &f); err != nil {
		t.Fatal(err)
	}
	var replay marketFacts
	if err = json.Unmarshal([]byte(marketJSONString(f)), &replay); err != nil {
		t.Fatal(err)
	}
	stage := marketStageFacts(replay, "postclose", marketCore[0])
	if len(stage.StudyDays) != 0 || len(replay.StudyDays) != 7 || replay.StudyDays[0].Age != 1 || replay.StudyDays[1].Age != 3 || replay.StudyDays[0].PrevClose != nil {
		t.Fatal("calendar gap or private sample projection lost", replay.StudyDays)
	}
	if len(stage.PostcloseStats) != 1 {
		t.Fatal(stage.Gaps)
	}
	st := stage.PostcloseStats[0]
	a := st.Similar
	if st.Range["n"] != 6 || st.Range["median_points"] != 10 || !*st.TodayMatches || *st.TodayNoRebound || st.MissingOutcome != 1 || st.TailCovered != 1 || st.NoRebound.N != 1 || st.Proxy.N != 2 || a.N != 2 || a.Break != 1 || *a.BreakPct != 50 || a.LowDown2 != 1 || a.CloseDown2 != 1 || a.Up != 1 || *a.LowMedian != -2.06 || *a.LowP25 != -3.09 || *a.CloseMedian != 3.91 {
		t.Fatal(marketJSONString(st))
	}
	refs := marketFactRefs(stage)
	if !refs[st.Ref] || len(st.Structure) < 4 || len(marketStageFacts(replay, "postclose", marketCore[1]).PostcloseStats) != 0 {
		t.Fatal(st)
	}
	for _, p := range st.Structure {
		if !refs[p.Ref] {
			t.Fatal(p)
		}
	}
}
