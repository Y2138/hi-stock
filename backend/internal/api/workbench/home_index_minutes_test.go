package workbench

import (
	"context"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestHomeIntradaySecondaryIndex(t *testing.T) {
	h := newHarness(t)
	origNow, origRelay, origMinutes := homeNowFunc, relayIndexQuotesFn, homeIndexMinutesFn
	t.Cleanup(func() { homeNowFunc, relayIndexQuotesFn, homeIndexMinutesFn = origNow, origRelay, origMinutes })
	at := time.Date(2025, 1, 3, 10, 1, 30, 0, beijingLocation())
	homeNowFunc = func() time.Time { return at }
	quote := func(code string, when time.Time, price float64) datasource.SnapshotQuote {
		return datasource.SnapshotQuote{Code: code, TradeDate: beijingDate(when), TimestampKnown: true, TimestampMs: when.UnixMilli(), Close: price}
	}
	calls := 0
	relayIndexQuotesFn = func(context.Context, *storage.Store, []string, bool) datasource.RelayResult[string, datasource.SnapshotQuote] {
		return datasource.RelayResult[string, datasource.SnapshotQuote]{Items: map[string]datasource.SnapshotQuote{
			homeIndexCodes[0]: quote(homeIndexCodes[0], at.Add(-time.Minute), 3011),
			homeIndexCodes[1]: quote(homeIndexCodes[1], at.Add(-24*time.Hour), 3000),
		}}
	}
	homeIndexMinutesFn = func(context.Context, []string, bool) map[string]datasource.IndexMinutes {
		calls++
		rows := map[string]datasource.IndexMinutes{}
		for i, code := range homeIndexCodes {
			when := at
			if i == 2 {
				when = at.Add(-4 * time.Minute)
			}
			if i == 3 {
				when = at.Add(time.Minute)
			}
			rows[code] = datasource.IndexMinutes{Quote: quote(code, when, 3021), Fetched: at, Points: []datasource.IndexMinute{{At: beijingInstant("2025-01-03", "09:58"), Price: 3004}, {At: beijingInstant("2025-01-03", "10:00"), Price: 3010}, {At: beijingInstant("2025-01-03", "10:01"), Price: 3020}}}
		}
		return rows
	}
	w := &Workbench{store: h.store}
	board, err := w.buildHomeIndexBoard(t.Context(), "2025-01-03", false)
	if err != nil {
		t.Fatal(err)
	}
	a, b := board.Indices[0], board.Indices[1]
	if a.Price == nil || *a.Price != 3011 || a.QuoteProvider != "hithink" || a.ChartProvider != "tencent" || len(a.Points) != 2 || len(a.Segments) != 2 || *a.AsOf != "2025-01-03T10:00:30+08:00" {
		t.Fatalf("primary and secondary times: %+v", a)
	}
	if b.Price == nil || *b.Price != 3021 || b.QuoteProvider != "tencent" || len(b.Points) != 3 || *b.Freq != "1m" {
		t.Fatalf("secondary quote: %+v", b)
	}
	for _, q := range board.Indices[2:] {
		if q.Price != nil || q.Gap == nil || len(q.Points) > 0 || *q.BarDate != "2025-01-03" {
			t.Fatalf("missing or stale: %+v", q)
		}
	}
	previous, err := w.buildHomeIndexBoard(t.Context(), "2025-01-02", false)
	if err != nil || calls != 1 || *previous.Indices[0].Price != 3000 || previous.Indices[0].QuoteProvider != "local" {
		t.Fatalf("history: %+v err %v calls %d", previous, err, calls)
	}
	at = beijingInstant("2025-01-03", "11:45")
	homeIndexMinutesFn = func(context.Context, []string, bool) map[string]datasource.IndexMinutes {
		code := homeIndexCodes[0]
		return map[string]datasource.IndexMinutes{code: {Quote: quote(code, at, 3021), Fetched: at, Points: []datasource.IndexMinute{{At: beijingInstant("2025-01-03", "11:30"), Price: 3020}}}}
	}
	lunch, err := w.buildHomeIndexBoard(t.Context(), "2025-01-03", false)
	if err != nil {
		t.Fatal(err)
	}
	q := lunch.Indices[0]
	if q.Price == nil || *q.Price != 3020 || q.AsOf == nil || *q.AsOf != "2025-01-03T11:30:00+08:00" || len(q.Points) != 1 {
		t.Fatalf("午休行情 %+v", q)
	}
}
