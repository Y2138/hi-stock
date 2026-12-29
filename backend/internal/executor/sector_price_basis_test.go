package executor

import (
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
)

func TestForwardPriceBarsWithReasons(t *testing.T) {
	store := maintenanceTestStore(t)
	at := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	fetch := func(day time.Time) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), 15, 30, 0, 0, time.FixedZone("CST", 8*3600))
	}
	d := func(day int) time.Time { return time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC) }
	for _, day := range []int{21, 22} {
		if _, err := store.OLAP.DB.Exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES (?,true,?)`, d(day), at); err != nil {
			t.Fatal(err)
		}
	}
	codes := map[int64]string{1: "OK", 2: "CLOSED", 3: "PREV", 4: "BATCH", 5: "RAW", 6: "SAME_CH"}
	for id, code := range codes {
		if _, err := store.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (?,?,'stock')`, id, code); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id int64, day int, close float64, prev any, raw float64, channel string, fetched time.Time) {
		t.Helper()
		if _, err := store.OLAP.DB.Exec(`INSERT INTO market_bar(instrument_id,freq,adjustment,bar_date,bar_time,high,low,close,prev_close,close_raw,channel,fetched_at) VALUES (?,'day','forward',?,?,?,?,?,?,?,?,?)`,
			id, d(day), d(day), close, close, close, prev, raw, channel, fetched); err != nil {
			t.Fatal(err)
		}
	}
	add(2, 21, 10, 10, 10, "clean", fetch(d(21)))
	add(1, 21, 10, 10, 10, "clean", fetch(d(21)))
	add(1, 22, 10, 10, 10, "clean", fetch(d(22)))
	// Pre-close rows are excluded by SQL; no later open-day row confirms a cause.
	add(3, 21, 10, 9.9, 10, "clean", fetch(d(21)))
	add(3, 22, 10, 10, 10, "clean", fetch(d(22)))
	add(4, 21, 10, 10, 10, "old", fetch(d(21)))
	add(4, 22, 10, nil, 10, "new", fetch(d(22)))
	add(5, 21, 10, 10, 11, "clean", fetch(d(21)))
	add(5, 22, 10, 10, 10, "clean", fetch(d(22)))
	// Same channel across different incremental fetch timestamps with nil prev_close stays continuous.
	add(6, 21, 10, nil, 10, "hithink_dump", fetch(d(21)))
	add(6, 22, 10, nil, 10, "hithink", fetch(d(22)))
	// Other valid stocks after truncation do not replace the first reason.
	add(4, 20, 10, 10, 11, "old", fetch(d(20)))
	quotes := map[string]datasource.BarRecord{}
	for id, code := range codes {
		prev := 10.0
		if id == 3 {
			prev = 9.9
		}
		quotes[code] = datasource.BarRecord{PrevClose: &prev}
	}
	bars, reasons, err := forwardPriceBarsWithReasons(t.Context(), store, "2026-12-23", at, quotes, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"CLOSED": "缺开市日", "PREV": "前收链不符", "BATCH": "批次渠道变化", "RAW": "原价冲突"}
	if len(reasons) != len(want) || len(bars) != 4 || len(bars["OK"]) != 2 || len(bars["SAME_CH"]) != 2 {
		t.Fatalf("bars=%v reasons=%v", bars, reasons)
	}
	for code, reason := range want {
		if reasons[code] != reason || len(bars[code]) > 1 {
			t.Errorf("%s: bars=%v reason=%q, want %q", code, bars[code], reasons[code], reason)
		}
	}
	legacy, err := forwardPriceBars(t.Context(), store, "2026-12-23", at, quotes, nil)
	if err != nil || len(legacy) != len(bars) || len(legacy["OK"]) != 2 {
		t.Fatalf("legacy bars=%v err=%v", legacy, err)
	}
}
