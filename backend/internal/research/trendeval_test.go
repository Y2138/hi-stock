package research

import (
	"math"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestEvaluateTrend(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.OLAP.DB
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	claim := TrendClaim{Code: "600001.SH", Benchmark: "000300.SH", Day: "2026-01-09", ForDate: "2026-01-12", PublishedAt: time.Date(2026, 1, 9, 18, 0, 0, 0, barZone), Direction: "outperform"}
	at := time.Date(2026, 1, 12, 16, 0, 0, 0, barZone)
	check := func(c TrendClaim, when time.Time, want string) TrendOutcome {
		t.Helper()
		o, err := EvaluateTrend(ctx, db, c, when)
		if err != nil || o.Status != want || o.Version == "" {
			t.Fatalf("want %s, got %+v: %v", want, o, err)
		}
		return o
	}
	check(claim, at.Add(-2*time.Hour), "pending")
	check(claim, at, "unknown")
	exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-01-09',true,'2026-01-01'),('2026-01-12',true,'2026-01-01'),('2026-01-13',true,'2026-01-01');
 INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'600001.SH','stock','2026-01-01'),(2,'000300.SH','index','2026-01-01');
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,prev_close,volume,volume_unit,adjustment,channel,fetched_at)
 SELECT id,'day',day::DATE,day::TIMESTAMPTZ,100,120,80,price,999,100,'股',IF(id=1,'forward','none'),'hithink',seen::TIMESTAMPTZ FROM (VALUES
 (1,'2026-01-09',100,'2026-01-09T07:30:00Z'),(2,'2026-01-09',100,'2026-01-09T07:30:00Z'),
 (1,'2026-01-12',104,'2026-01-12T08:00:00Z'),(2,'2026-01-12',101,'2026-01-12T07:30:00Z'),
 (1,'2026-01-12',99,'2026-01-12T09:00:00Z'),(1,'2026-01-13',112,'2026-01-13T07:30:00Z')) t(id,day,price,seen)`)
	check(claim, at.Add(-time.Minute), "unknown")
	equal := claim
	equal.Threshold = 1
	check(equal, at.Add(-time.Minute), "not_triggered")
	ok := check(claim, at, "supported")
	if ok.Excess == nil || math.Abs(*ok.Excess-3) > 1e-10 || ok.Version != check(claim, at.Add(time.Minute), "supported").Version {
		t.Fatal(ok)
	}
	corrected := check(claim, at.Add(24*time.Hour), "refuted")
	if corrected.Version == ok.Version || corrected.Stock[1].Close != 99 {
		t.Fatal(corrected)
	}
	down := claim
	down.Direction = "underperform"
	check(down, at.Add(time.Hour), "supported")
	exec(`INSERT INTO market_bar SELECT * REPLACE(101 AS close,'2026-01-12T10:00:00Z'::TIMESTAMPTZ AS fetched_at) FROM market_bar WHERE instrument_id=1 AND fetched_at='2026-01-12T09:00:00Z'`)
	check(down, at.Add(2*time.Hour), "refuted")
	check(claim, at.Add(2*time.Hour), "refuted")
	exec(`INSERT INTO market_bar SELECT * REPLACE(106 AS close,'2026-01-13T10:00:00Z'::TIMESTAMPTZ AS fetched_at) FROM market_bar WHERE instrument_id=1 AND fetched_at='2026-01-12T09:00:00Z'`)
	check(claim, at.Add(27*time.Hour), "unknown")
	exec(`INSERT INTO market_bar SELECT * REPLACE('2026-01-13T10:00:00Z'::TIMESTAMPTZ AS fetched_at) FROM market_bar WHERE instrument_id=1 AND bar_date='2026-01-09'`)
	check(claim, at.Add(27*time.Hour), "supported")
	exec(`INSERT INTO market_corporate_action(instrument_id,ex_date,fetched_at) VALUES(1,'2026-01-13','2026-01-13T11:30:00Z')`)
	check(claim, at.Add(28*time.Hour), "unknown")
	exec(`INSERT INTO market_corporate_action(instrument_id,ex_date,fetched_at) VALUES(1,'2026-01-12','2026-01-12T08:30:00Z')`)
	check(claim, at.Add(time.Hour), "unknown")
	if check(claim, at, "supported").Version != ok.Version {
		t.Fatal("future revision changed history")
	}
	skipped := claim
	skipped.ForDate = "2026-01-13"
	if o := check(skipped, at.Add(24*time.Hour), "unknown"); o.Reason != "calendar_not_adjacent_or_missing" {
		t.Fatal(o)
	}
	late := claim
	late.PublishedAt = at.Add(-6 * time.Hour)
	if _, err := EvaluateTrend(ctx, db, late, at); err == nil {
		t.Fatal("post hoc publication")
	}
}
