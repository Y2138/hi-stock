package research

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestProjectBars(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	req := BarRequest{Dataset: "daily_bars", Kind: "stock", Days: 2, Adjustment: "forward", Channel: "hithink", Codes: []string{"600001.SH", "600002.SH"}}
	at := time.Date(2026, 1, 5, 16, 0, 0, 0, barZone)
	get := func(at time.Time, r BarRequest) BarProjection {
		t.Helper()
		p, err := ProjectBars(ctx, db, at, r)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := get(at, req); p.Status != "no_data" || len(p.Coverage.MissingCodes) != 2 {
		t.Fatal(p)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-01-02',true,'2026-01-01'),('2026-01-03',false,'2026-01-01'),('2026-01-05',true,'2026-01-01'),('2026-01-04',true,'2026-01-06');
 INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'600001.SH','stock','2026-01-01'),(2,'600002.SH','stock','2026-01-06'),(3,'600003.SH','stock','2026-01-01'),(4,'000300.SH','index','2026-01-01'),(5,'881000.TI','board','2026-01-01');
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,prev_close,volume,volume_unit,turnover,adjustment,channel,fetched_at)
 SELECT i.id,'day',d,d::TIMESTAMP AT TIME ZONE 'Asia/Shanghai',9,12,8,10,999,100,'股',1000,'forward','hithink',(d+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai' FROM market_instrument i CROSS JOIN unnest([DATE '2026-01-02',DATE '2026-01-05']) t(d);
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,volume_unit,turnover,adjustment,channel,fetched_at)
 SELECT 1,'day','2026-01-05','2026-01-05T00:00:00Z',10,50,8,v,100,'股',1000,adj,ch,seen::TIMESTAMPTZ FROM (VALUES
 (11,'forward','hithink','2026-01-05T07:10:00Z'),(11,'forward','hithink','2026-01-05T07:10:00Z'),(12,'forward','hithink','2026-01-05T08:10:00Z'),(13,'none','hithink','2026-01-05T07:20:00Z'),(14,'forward','other','2026-01-05T07:20:00Z')) t(v,adj,ch,seen)`)
	p := get(at, req)
	if p.Status != "partial" || len(p.Table.Rows) != 2 || p.Table.Rows[1][9] != 11.0 || p.Table.Rows[1][10] != 10.0 || p.Table.Rows[0][10] != nil || p.Coverage.MissingRows != 2 || p.DataVersion != get(at, req).DataVersion {
		t.Fatal(p)
	}
	if early := get(at.Add(-2*time.Hour), req); len(early.Table.Rows) != 1 || early.Table.Rows[0][2] != "2026-01-02" {
		t.Fatal(early)
	}
	if later := get(at.Add(time.Hour), req); later.Table.Rows[1][9] != 12.0 || later.DataVersion == p.DataVersion {
		t.Fatal(later)
	}
	exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-01-07',true,'2026-01-01');
	INSERT INTO market_bar SELECT * REPLACE(DATE '2026-01-07' AS bar_date,'2026-01-07T00:00:00Z'::TIMESTAMPTZ AS bar_time,'2026-01-07T07:30:00Z'::TIMESTAMPTZ AS fetched_at) FROM market_bar WHERE instrument_id=1 AND bar_date='2026-01-02'`)
	if gap := get(at.AddDate(0, 0, 2), req); len(gap.Table.Rows) != 3 || gap.Table.Rows[1][10] != nil || gap.Table.Rows[2][0] != "600002.SH" {
		t.Fatal(gap)
	}
	for _, kind := range []string{"board", "index", "stock"} {
		r := req
		r.Kind = kind
		r.Codes = nil
		want := 1
		if kind == "stock" {
			want = 2
		}
		if all := get(at, r); all.Coverage.Instruments != want {
			t.Fatal(all)
		}
	}
	exec(`INSERT INTO market_corporate_action(instrument_id,ex_date,fetched_at) VALUES(1,'2026-01-05','2026-01-05T07:00:00Z')`)
	if updated := get(at, req); updated.Table.Rows[1][10] != nil || updated.DataVersion == p.DataVersion {
		t.Fatal(updated)
	}
	exec(`INSERT INTO market_bar SELECT * REPLACE(12 AS close) FROM market_bar WHERE instrument_id=1 AND fetched_at='2026-01-05T07:10:00Z'`)
	if conflict := get(at, req); len(conflict.Table.Rows) != 1 {
		t.Fatal(conflict)
	}
	exec(`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,volume_unit,adjustment,channel,fetched_at)
 SELECT 1,'30m','2026-01-05',(DATE '2026-01-05'+slot) AT TIME ZONE 'Asia/Shanghai',9,12,8,10,10,IF(slot='10:30','手','股'),'none','sina',IF(slot='11:00','2026-01-05T02:59:00Z'::TIMESTAMPTZ,(DATE '2026-01-05'+slot) AT TIME ZONE 'Asia/Shanghai') FROM unnest(['10:00','10:30','11:00','12:00','13:30']::TIME[]) t(slot)`)
	intraday := BarRequest{Dataset: "intraday_30m", Kind: "stock", Days: 1, Channel: "sina", Adjustment: "none", Codes: []string{"600001.SH"}}
	m := get(at.Add(-4*time.Hour), intraday)
	if len(m.Table.Rows) != 2 || m.Coverage.MissingRows != 2 || m.Table.Rows[1][11] != nil || m.Table.Rows[1][12] != "手" || m.Table.Rows[0][10] != nil {
		t.Fatal(m)
	}
	for _, codes := range [][]string{{}, {"600001.SH", "600001.SH"}, {"A' OR true"}} {
		bad := req
		bad.Codes = codes
		if _, err := ProjectBars(ctx, db, at, bad); err == nil {
			t.Fatal(codes)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ProjectBars(canceled, db, at, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestProjectBarsBounds(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	_, err = db.Exec(`INSERT INTO market_instrument(id,code,kind,created_at) SELECT i,printf('%06d.SH',i),'stock','2026-01-01' FROM range(5586) t(i);
 INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT DATE '2026-01-01'+i::INT,true,'2026-01-01' FROM range(11) t(i);
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,volume_unit,turnover,adjustment,channel,fetched_at)
 SELECT id,'day',trade_date,trade_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai',10,12,9,11,100000,'股',1000000,'forward','hithink',(trade_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai' FROM market_instrument CROSS JOIN market_trading_day`)
	if err != nil {
		t.Fatal(err)
	}
	req := BarRequest{Dataset: "daily_bars", Kind: "stock", Channel: "hithink", Adjustment: "forward", Days: 8}
	at := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)
	p, err := ProjectBars(ctx, db, at, req)
	if err != nil || len(p.Table.Rows) != 5586*8 {
		t.Fatal(err, len(p.Table.Rows))
	}
	req.Days = 11
	p, err = ProjectBars(ctx, db, at, req)
	if !strings.Contains(fmt.Sprint(err), "BUDGET_EXCEEDED") || len(p.Table.Rows) != 0 {
		t.Fatal(err, len(p.Table.Rows))
	}
}
