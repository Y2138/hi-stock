package executor

import (
	"slices"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestRemainingPivotScope(t *testing.T) {
	days := make([]remainingDay, 5)
	for i := range days {
		days[i] = remainingDay{Date: time.Date(2026, 1, i+1, 0, 0, 0, 0, marketTZ).Format(time.DateOnly), Age: 5 - i, Low: 95, High: 105, Open: 100, Close: 101}
	}
	days[2].Low = 90
	code := marketCore[0]
	pivots := remainingStructure(code, 100, days)
	if len(pivots) != 1 || pivots[0].Date != "2026-01-03" {
		t.Fatal(pivots)
	}
	f := marketFacts{Remaining: []remainingStat{{Code: code, Ref: "sample", Structure: pivots}, {Code: marketCore[1], Ref: "other"}}}
	refs := marketFactRefs(marketStageFacts(f, "intraday", code))
	if !refs["sample"] || !refs[pivots[0].Ref] || refs["other"] {
		t.Fatal(refs)
	}
	c := marketConclusion{IndexCode: code, FactsRefs: []string{pivots[0].Ref}, Judgement: &marketJudgement{Levels: []marketLevel{{"支撑", 90, 90, "前低"}, {"支撑", 88, 88, "分位推算"}}}}
	c.cleanJudgement(f)
	if c.Judgement == nil || len(c.Judgement.Levels) != 1 || c.Judgement.Levels[0].Low != 90 {
		t.Fatal(c.Judgement)
	}
	days[0].Age++
	if len(remainingStructure(code, 100, days)) != 0 {
		t.Fatal("pivot across missing day")
	}
}

func TestRemainingStatsFrozen(t *testing.T) {
	s, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	_, err = db.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (1,'000001.SH','index');
 INSERT INTO market_trading_day(trade_date,is_open,fetched_at)
 SELECT d,true,'2026-01-01T00:00:00Z' FROM unnest(generate_series(date '2026-01-01',date '2026-01-09',interval 1 day)) days_(d);
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,turnover,fetched_at,adjustment)
 SELECT 1,'30m',d,(d+slot) AT TIME ZONE 'Asia/Shanghai',100,
 IF(slot<='11:30',110,102),IF(slot<='11:30',99,IF(day(d)=2,95,99)),IF(slot<='11:30',100,101),
 IF(day(d)=5,NULL,100-day(d)),IF(day(d)=6 AND slot='14:30','2026-01-08T12:00:00Z'::TIMESTAMPTZ,(d+slot) AT TIME ZONE 'Asia/Shanghai'),
 IF(day(d)=7 AND slot='10:00','qfq','none')
 FROM (SELECT trade_date AS d FROM market_trading_day) dates_,
 unnest(['10:00','10:30','11:00','11:30','13:30','14:00','14:30','15:00']::TIME[]) slots(slot)
 WHERE NOT(day(d)=3 AND slot='11:00')`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 8, 13, 15, 0, 0, marketTZ)
	f := marketFacts{TradeDate: "2026-01-08", AsOf: at, Cutoff: at}
	open, high, low, amount := 100., 110., 99., 10.
	for _, slot := range dailySlots[:5] {
		end, _ := time.ParseInLocation("2006-01-02 15:04", f.TradeDate+" "+slot, marketTZ)
		f.Intraday = append(f.Intraday, marketBar{Code: marketCore[0], Freq: "30m", Date: f.TradeDate, At: end, Open: &open, High: &high, Low: &low, Close: 100, Turnover: &amount})
	}
	f.Intraday[3].TurnoverComparison = &turnoverComparison{Today: 40, Previous: 50, PreviousDay: "2026-01-07"}
	get := func() []remainingStat {
		t.Helper()
		stats, err := remainingStats(t.Context(), db, f)
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}
	stats := get()
	if len(stats) != 1 {
		t.Fatal(stats)
	}
	st := stats[0]
	if st.Slot != "11:30" || st.BaseClose != 100 || st.FirstDay != "2026-01-01" || st.LastDay != "2026-01-05" || !st.TodayGiveback || st.TurnoverCovered != 1 || st.Similar.N != 1 || st.Similar.Break != 1 {
		t.Fatal(marketJSONString(st))
	}
	a := st.All
	if a.N != 4 || a.Break != 1 || *a.LowP10 != -3.8 || *a.BreakMedian != -5 || !slices.Equal(a.Low, []float64{-2, -1, -1}) || a.High[1] != 2 || a.Close[1] != 1 {
		t.Fatal(marketJSONString(a))
	}
	f.Intraday[3].TurnoverComparison = nil
	if s := get()[0]; s.Similar.N != 0 || s.Similar.Low != nil || s.TodayTurnoverDirection != nil || s.All.N != 4 {
		t.Fatal(s)
	}
	f.Intraday = f.Intraday[1:]
	if s := get(); len(s) != 0 {
		t.Fatal("missing opening interval", s)
	}
}
