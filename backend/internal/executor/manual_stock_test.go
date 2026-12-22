package executor

import (
	"context"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestManualMatchedForwardHistory(t *testing.T) {
	days := []string{"2026-12-08", "2026-12-07", "2026-12-04"}
	var local []manualBar
	var batch []datasource.BarRecord
	high, low := 12., 9.
	for i, d := range days {
		local = append(local, manualBar{marketBar: marketBar{High: &high, Low: &low, Close: 10, Date: d}, Adjustment: "forward"})
		batch = append(batch, datasource.BarRecord{BarDate: days[2-i], Adjustment: "forward", High: high, Low: low, Close: 10})
	}
	if bars := matchedForwardHistory(batch, local, days, 10); len(bars) != 3 || bars[0].Date != days[2] {
		t.Fatal(bars)
	}
	if len(matchedForwardHistory(batch, local, days, 11)) != 0 {
		t.Fatal("mismatched anchor")
	}
	batch[1].High = 13
	if len(matchedForwardHistory(batch, local, days, 10)) != 1 {
		t.Fatal("joined across inconsistent high")
	}
	batch[1].BarDate = days[0]
	if len(matchedForwardHistory(batch, local, days, 10)) != 0 {
		t.Fatal("duplicate date")
	}
}

func TestManualStocks(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	for _, sql := range []string{`INSERT INTO market_instrument(id,code,kind) VALUES(2,'881101.TI','board')`, `INSERT INTO market_board(instrument_id,board_type,active,created_at) VALUES(2,'industry',1,'2026-01-01')`} {
		if _, err := s.OLTP.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, sql := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT date '2026-12-16'-CAST(i AS INT),true,'2026-01-01T00:00:00Z' FROM range(0,6) t(i)`,
		`INSERT INTO market_instrument(id,code,kind,name) VALUES(1,'600001.SH','stock','测试股'),(2,'881101.TI','board','测试行业'),(3,'600002.SH','stock','缺报价'),(4,'600003.SH','stock','未授权')`,
		`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,created_at) VALUES(2,1,'2026-01-01','2026-01-01T00:00:00Z')`,
		`INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,close,prev_close,adjustment,channel,fetched_at) SELECT 1,trade_date,'day',(trade_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai'),10,9,'none','fixture','2026-12-15T09:00:00Z' FROM market_trading_day WHERE trade_date<'2026-12-16'`,
		`INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,close,prev_close,adjustment,channel,fetched_at,close_raw) VALUES (1,'2026-12-16','day','2026-12-16T00:00:00Z',999,10,'none','fixture','2026-12-16T01:31:00Z',999),(1,'2026-12-16','day','2026-12-16T00:00:00Z',12,10,'forward','fixture','2026-12-16T08:00:00Z',12),(1,'2026-12-16','day','2026-12-16T00:00:00Z',777,10,'none','fixture','2026-12-16T12:00:00Z',777),(2,'2026-12-16','day','2026-12-16T00:00:00Z',110,100,'none','fixture','2026-12-16T08:00:00Z',NULL),(3,'2026-12-15','day','2026-12-15T00:00:00Z',1,1,'none','fixture','2026-12-15T08:00:00Z',1),(3,'2026-12-16','day','2026-12-16T00:00:00Z',5,1,'forward','fixture','2026-12-16T08:00:00Z',10)`,
	} {
		if _, err := s.OLAP.DB.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 12, 16, 10, 15, 0, 0, marketTZ)
	now := start.Add(2 * time.Second)
	source := start.Add(time.Second)
	clock := func() time.Time { return now }
	r := manualRequest{Day: "2026-12-16", Phase: "intraday", Cutoff: start, Force: true}
	bar := func(price float64, at time.Time) datasource.BarRecord {
		previous := 10.
		return datasource.BarRecord{Open: price, Close: price, High: price, Low: price, PrevClose: &previous, BarTime: at.Format(time.RFC3339), BarDate: r.Day, Freq: "30m", Channel: "fixture"}
	}
	loads := 0
	load := func(_ context.Context, _ *storage.Store, d string, force bool) (*intradayQuotes, error) {
		loads++
		if d != r.Day || !force {
			t.Fatal(d, force)
		}
		return &intradayQuotes{AsOf: source, CapturedAt: now, Stocks: map[string]datasource.BarRecord{"600001.SH": bar(11, source), "600002.SH": bar(555, source.Add(-10*time.Minute)), "600003.SH": bar(888, source)}, Boards: map[string]datasource.BarRecord{"881101.TI": bar(101, source)}}, nil
	}
	fetch := func(_ context.Context, code string) ([]datasource.BarRecord, error) {
		return []datasource.BarRecord{bar(10, start.Add(-15*time.Minute)), bar(666, start.Add(15*time.Minute))}, nil
	}
	codes := []string{"600001.SH", "600002.SH", "600001.SH"}
	data, err := manualStockBatch(ctx, s, r, codes, clock, load, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 2 || loads != 1 || data["600002.SH"].Price != 0 || len(data["600002.SH"].Gaps) == 0 {
		t.Fatal(data)
	}
	item := data["600001.SH"]
	f := item.Facts.(manualStockFacts)
	if item.Price != 11 || !item.AsOf.Equal(source) || len(f.Intervals) != 1 || f.Intervals[0].Close != 10 || len(f.Industries) != 1 || f.Industries[0].Close != 101 || len(f.History) != 5 || f.Temporary == nil || *f.Temporary.MA5 != 10.2 || *f.Indicators.MA5 != 10 {
		t.Fatalf("%s", marketJSONString(item))
	}
	for _, bad := range []string{"600003.SH", `"close":999`, `"close":666`, `"close":555`} {
		if strings.Contains(marketJSONString(data), bad) {
			t.Fatal(bad)
		}
	}
	now = start.Add(2 * time.Hour)
	if _, err = manualStockBatch(ctx, s, r, codes, clock, load, fetch); err == nil || loads != 1 {
		t.Fatal("crossed lunch")
	}
	r.Phase = "postclose"
	if _, err = manualStockBatch(ctx, s, r, codes, clock, nil, nil); err == nil {
		t.Fatal("premature close")
	}
	now = start.Add(7 * time.Hour)
	r.Cutoff = now
	data, err = manualStockBatch(ctx, s, r, codes, clock, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	item = data["600001.SH"]
	f = item.Facts.(manualStockFacts)
	if item.Price != 12 || item.AsOf.Hour() != 15 || len(f.Industries) != 1 || f.Industries[0].Close != 110 || f.Temporary != nil || len(f.History) != 1 || data["600002.SH"].Price > 0 {
		t.Fatal(data)
	}
	// Topic research and both pools must agree on the closing-price basis.
	if _, err := s.OLAP.DB.ExecContext(ctx, `UPDATE market_bar SET open=close,high=close,low=close WHERE freq='day' AND bar_date='2026-12-16'`); err != nil {
		t.Fatal(err)
	}
	for _, code := range codes[:2] {
		bars, _, err := manualTopicBars(ctx, s, code, r.Day, r.Cutoff)
		if err != nil {
			t.Fatal(err)
		}
		hasClose := len(bars) > 0 && bars[len(bars)-1].Date == r.Day
		if hasClose != (data[code].Price > 0) {
			t.Fatalf("%s: mismatched close eligibility", code)
		}
	}
	now = start.Add(2 * time.Second)
	r.Cutoff, r.Phase = start, "intraday"
	for _, test := range []struct {
		query   string
		aligned bool
	}{
		{`UPDATE market_bar SET adjustment='forward',prev_close=10,low=9,high=CASE WHEN bar_date='2026-12-13' THEN 13 ELSE 11 END WHERE instrument_id=1 AND bar_date<'2026-12-16'`, true},
		{`UPDATE market_bar SET close_raw=15 WHERE instrument_id=1 AND bar_date='2026-12-15'`, false},
	} {
		if _, err = s.OLAP.DB.ExecContext(ctx, test.query); err != nil {
			t.Fatal(err)
		}
		data, err = manualStockBatch(ctx, s, r, codes, clock, load, fetch)
		if err != nil {
			t.Fatal(err)
		}
		f = data["600001.SH"].Facts.(manualStockFacts)
		if len(data) != 2 || data["600001.SH"].Price != 11 || (f.Temporary != nil) != test.aligned || (f.Resistance == 13) != test.aligned || test.aligned && (*f.Temporary.MA5 != 10.2 || f.Basis != "前高") || !test.aligned && f.Resistance != 0 {
			t.Fatal(f)
		}
	}
}
