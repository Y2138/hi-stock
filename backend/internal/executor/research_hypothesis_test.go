package executor

import (
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestFrozenMorningHypothesis(t *testing.T) {
	s, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES(1,'000001.SH','index');
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,high,close,turnover,fetched_at) SELECT 1,'30m',d::DATE,(d::DATE+off*INTERVAL 1 MINUTE) AT TIME ZONE 'UTC',hi,price,amount,'2026-12-14T09:00:00Z' FROM (VALUES ('2026-12-11'),('2026-12-14')) days_(d) CROSS JOIN (VALUES (120,110,105,100),(150,108,100,80),(420,150,101,2000)) times_(off,hi,price,amount)`)
	if err != nil {
		t.Fatal(err)
	}
	f := marketFacts{TradeDate: "2026-12-14", Cutoff: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}
	if err = loadHypothesis(t.Context(), s, &f); err != nil {
		t.Fatal(err)
	}
	h := f.Hypothesis["000001.SH"]
	if h.Eligible != 1 || h.Matches != 1 || len(h.Counterexamples) != 1 || h.Mean == nil || *h.Mean < 0.99 {
		t.Fatal(h)
	}
	h.observe("no close", 110, 109, 100, 100, 80, nil)
	if h.Matches != 2 || h.MissingOutcome != 1 {
		t.Fatal(h)
	}
}
