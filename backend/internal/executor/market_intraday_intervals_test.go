package executor

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestAfternoonIntervalBoundary(t *testing.T) {
	end := time.Date(2026, 12, 16, 5, 30, 0, 0, time.UTC)
	if marketBarInterval(end) != "13:00–13:30" || !strings.Contains(intradayIntervalNote(end.Add(-time.Second)), "首段尚未结束") || strings.Contains(intradayIntervalNote(end), "首段尚未结束") {
		t.Fatal("incorrect afternoon trading interval")
	}
}

func TestMorningIndexUsesFullMorning(t *testing.T) {
	end := time.Date(2026, 12, 16, 11, 30, 0, 0, marketTZ)
	var rows []marketBar
	for i := range 4 {
		open, high, low, amount := float64(10+i), float64(15+i), float64(9+i), float64(100+i)
		rows = append(rows, marketBar{Code: "I", Date: "2026-12-16", At: end.Add(-time.Duration(3-i) * 30 * time.Minute), Freq: "30m", Open: &open, High: &high, Low: &low, Close: open + 1, Turnover: &amount, Ref: dailySlots[i]})
	}
	rows[0], rows[3] = rows[3], rows[0]
	b := morningIndex(rows, "I", end.UTC())
	if b.Close != 14 || *b.Open != 10 || *b.High != 18 || *b.Low != 9 || *b.Turnover != 406 || b.Ref == rows[0].Ref || *rows[0].Turnover != 103 {
		t.Fatal(b)
	}
	if b = morningIndex(rows[:3], "I", end); b.Close != 14 || b.Open != nil || b.High != nil || b.Turnover != nil {
		t.Fatal(b)
	}
	if morningIndex(rows[1:], "I", end).Ref != "" || morningIndex(append(rows, rows[0]), "I", end).Ref != "" {
		t.Fatal("missing or duplicate close accepted")
	}
}

func TestMarketCompletedIntervalContext(t *testing.T) {
	ctx := t.Context()
	db := maintenanceTestStore(t).OLAP.DB
	const day, prev = "2026-12-14", "2026-12-11"
	code := marketCore[0]
	if _, err := db.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind) VALUES (1,?,'index')`, code); err != nil {
		t.Fatal(err)
	}
	var input []marketBar
	amount := 150.
	for _, slot := range dailySlots {
		at, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+slot, marketTZ)
		yesterday := at.AddDate(0, 0, -3)
		if _, err := db.ExecContext(ctx, `INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,close,turnover) VALUES (1,'30m',?,?,?,90,100)`, prev, yesterday, yesterday); err != nil {
			t.Fatal(err)
		}
		input = append(input, marketBar{Code: code, Date: day, Freq: "30m", At: at, Close: 100, Turnover: &amount})
	}
	for _, tc := range []struct {
		clock string
		count int
	}{
		{"09:59:59", 0}, {"10:00:00", 1}, {"12:30:00", 4}, {"13:29:59", 4}, {"13:30:00", 5}, {"14:59:59", 7}, {"15:00:00", 8}, {"17:00:00", 8},
	} {
		cutoff, _ := time.ParseInLocation(time.DateTime, day+" "+tc.clock, marketTZ)
		if tc.clock == "17:00:00" {
			cutoff = cutoff.AddDate(0, 0, 1)
		}
		bad := input[0]
		bad.At = bad.At.Add(time.Second)
		f := marketFacts{TradeDate: day, Intraday: append(input, bad, input[0])}
		if err := addMarketIntradayContext(ctx, db, &f, prev, cutoff.UTC()); err != nil {
			t.Fatal(err)
		}
		if len(f.Intraday) != tc.count {
			t.Fatalf("%s: got %d bars", tc.clock, len(f.Intraday))
		}
		if tc.count == 0 {
			if len(f.IntradayIndicators) != 0 {
				t.Fatal("开盘未完成线进入指标")
			}
			continue
		}
		c := f.Intraday[0].TurnoverComparison
		ma := f.IntradayIndicators[code].MA5
		if c == nil || c.Today != 150*float64(tc.count) || c.Previous != 100*float64(tc.count) || c.Change != 50 || ma == nil || *ma != 90+2*float64(min(tc.count, 5)) {
			t.Fatalf("%s: comparison=%+v MA5=%v", tc.clock, c, ma)
		}
	}
	for _, bad := range []*float64{nil, new(float64), new(math.NaN()), new(math.Inf(1))} {
		input[1].Turnover = bad
		f := marketFacts{TradeDate: day, Intraday: input}
		if err := addMarketIntradayContext(ctx, db, &f, prev, input[7].At); err != nil || f.Intraday[0].TurnoverComparison != nil {
			t.Fatalf("缺段不得累计：%v", err)
		}
	}
	input[1].Turnover = &amount
	if _, err := db.ExecContext(ctx, `UPDATE market_bar SET turnover=NULL WHERE bar_time=?`, input[1].At.AddDate(0, 0, -3)); err != nil {
		t.Fatal(err)
	}
	f := marketFacts{TradeDate: day, Intraday: input}
	if err := addMarketIntradayContext(ctx, db, &f, prev, input[7].At); err != nil || f.Intraday[0].TurnoverComparison != nil || f.Intraday[6].PriorTurnover != nil || len(f.Gaps) == 0 {
		t.Fatalf("昨日同期缺额不得估算：%v", err)
	}
	input[1].AvailableAt = new(input[1].At.Add(-time.Second))
	input[2].AvailableAt = new(input[7].At.Add(time.Second))
	f = marketFacts{TradeDate: day, Intraday: input}
	if err := addMarketIntradayContext(ctx, db, &f, prev, input[7].At); err != nil || len(f.Intraday) != 6 {
		t.Fatalf("提前采集或截止后入库的分时不得入选：%v", err)
	}
}

func TestIntradayCacheLunchBoundaries(t *testing.T) {
	const day = "2026-12-14"
	lunch := time.Date(2026, 12, 14, 11, 30, 0, 0, marketTZ)
	pack := &intradayQuotes{AsOf: lunch, oldest: lunch, CapturedAt: lunch.Add(time.Second)}
	c := intradayCache{pack: pack}
	resume := lunch.Add(90 * time.Minute)
	if c.hit(nil, day, lunch, false) || !c.hit(nil, day, resume.Add(-time.Nanosecond), false) || c.hit(nil, day, resume, false) || c.hit(nil, day, lunch.Add(time.Hour), true) {
		t.Fatal("午休缓存仅在采集后至开盘前可用，且强刷必须绕过")
	}
	pack.oldest = lunch.Add(-time.Millisecond)
	if c.hit(nil, day, lunch.Add(time.Second), false) {
		t.Fatal("含午休前旧报价的缓存不可用")
	}
}
