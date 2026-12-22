package executor

import (
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestResearchBreadth(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.OLAP.DB
	_, err = db.ExecContext(ctx, `INSERT INTO market_instrument(id,kind,exchange) SELECT i,'stock','SH' FROM range(1,14) x(i);
 INSERT INTO market_trading_day VALUES ('2026-01-02',true,'fixture','2026-01-01T00:00:00Z');
 INSERT INTO market_corporate_action(instrument_id,ex_date,fetched_at) VALUES (6,'2026-01-05','2026-01-05T06:00:00Z');
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,close,adjustment)
 SELECT i,'day','2026-01-02','2026-01-02T07:00:00Z','2026-01-05T08:30:00Z',10,CASE WHEN i=2 THEN 'raw' ELSE 'none' END FROM range(1,7) x(i);
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close,adjustment,channel)
 SELECT i,'day','2026-01-05','2026-01-05T00:00:00Z'::TIMESTAMPTZ + h*INTERVAL 1 HOUR,
 '2026-01-05T00:00:00Z'::TIMESTAMPTZ + f*INTERVAL 1 HOUR,price,prev,adj,src FROM (VALUES
 (1,7,8,11,9,'none','a'),(1,7,8,8,9,'none','b'),(1,7,10,8,9,'none','a'),
 (2,0,8,9,NULL,'raw','a'),(3,7,8,10,10,'none','a'),
 (4,7,8,11,NULL,'forward','a'),(5,7,8,11,NULL,NULL,'a'),(6,7,8,10,NULL,'none','a'),
 (7,7,8,0,10,'none','a'),(8,7,8,'NaN'::DOUBLE,10,'none','a'),
 (9,7,8,10,'Infinity'::DOUBLE,'none','a'),(10,8,8,10,10,'none','a'),
 (11,0,6,11,10,'none','a'),(12,7,10,11,10,'none','a'),(13,7,8,'Infinity'::DOUBLE,10,'none','a')
 ) x(i,h,f,price,prev,adj,src)`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 5, 7, 0, 0, 0, time.UTC)
	c := researchContext{"research.v1", "postclose", "2026-01-05", "2026-01-06", at, at.Add(2 * time.Hour), at.Add(4 * time.Hour)}
	b, err := readResearchBreadth(ctx, db, c)
	if err != nil {
		t.Fatal(err)
	}
	m := b.summary()
	if m["covered"] != int64(7) || m["comparable"] != int64(3) || m["rising"] != int64(1) || m["falling"] != int64(1) || m["unchanged"] != int64(1) || m["quality"] != "partial" || m["expected"] != nil || !m["fetched_at"].(time.Time).Equal(at.Add(90*time.Minute)) {
		t.Fatal(m, b)
	}
	if b.Samples[0].Previous != 9 || b.Samples[0].PreviousSource != "prev_close" || b.Samples[1].PreviousSource != "prior_close" || b.Samples[1].Exchange != "SH" {
		t.Fatal(b)
	}
	c.Cutoff = at.Add(3 * time.Hour)
	later, err := readResearchBreadth(ctx, db, c)
	if err != nil || len(later.Samples) != 8 || later.Samples[0].Close != 8 || b.Samples[0].Close != 11 {
		t.Fatal(later, err)
	}
	b.Samples = b.Samples[:3]
	if b.summary()["quality"] != "unknown" {
		t.Fatal(b.summary())
	}
	n := 4
	b.Expected = &n
	for _, q := range []string{"partial", "complete", "conflict"} {
		if b.summary()["quality"] != q {
			t.Fatal(b.summary())
		}
		n--
	}
	c.Phase, c.ForDate, c.AsOf, c.Cutoff = "intraday", c.TradeDate, at.Add(-time.Hour), at.Add(-time.Hour)
	if _, err := readResearchBreadth(ctx, db, c); err == nil {
		t.Fatal("盘中误用日线")
	}
}

func TestResearchBreadthDirectoryAndIndexMembers(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.OLAP.DB
	_, err = db.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind,lifecycle_status,created_at,updated_at)
	 SELECT i,'60000'||i||'.SH','stock',CASE WHEN i=5 THEN 'inactive' ELSE 'active' END,'2026-01-01','2026-01-05T01:00:00Z' FROM range(1,6) x(i);
	 INSERT INTO market_instrument(id,code,kind,created_at) VALUES (10,'000300.SH','index','2026-01-01');
	 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close)
	 SELECT i,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',price,10 FROM (VALUES (1,11),(2,9),(3,10)) x(i,price);
	 INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,effective_to,created_at) VALUES
	 (10,1,'2026-01-01',NULL,'2026-01-01'),(10,1,'2026-01-02',NULL,'2026-01-02'),
	 (10,2,'2026-01-01',NULL,'2026-01-01'),(10,3,'2026-01-01',NULL,'2026-01-05T10:00:00Z'),
	 (10,4,'2026-01-01',NULL,'2026-01-01'),(10,5,'2026-01-01','2026-01-05','2026-01-01')`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 5, 7, 0, 0, 0, time.UTC)
	c := researchContext{"research.v1", "postclose", "2026-01-05", "2026-01-06", at, at.Add(2 * time.Hour), at.Add(4 * time.Hour)}
	b, err := readResearchBreadth(ctx, db, c)
	if err != nil {
		t.Fatal(err)
	}
	m := b.summary()
	if m["expected"] != int64(4) || m["quality"] != "partial" || m["coverage_pct"] != float64(75) || m["missing_quotes"] != int64(1) {
		t.Fatal(m)
	}
	groups, err := readIndexMembers(ctx, db, []marketBar{{Code: "000300.SH"}, {Code: "399006.SZ"}}, b.Samples, c.TradeDate, c.Cutoff)
	if err != nil || len(groups) != 1 {
		t.Fatal(groups, err)
	}
	g := groups[0]
	if g.IndexCode != "000300.SH" || g.Known != 3 || g.Comparable != 2 || g.Rising != 1 || g.Falling != 1 || g.LargestRise.Code != "600001.SH" || g.LargestFall.Code != "600002.SH" || g.WeightsAvailable || !marketFactRefs(marketFacts{IndexMembers: groups})[g.Ref] {
		t.Fatal(g)
	}
	// A later update to even one missing stock prevents a reconstructed denominator.
	if _, err = db.ExecContext(ctx, `UPDATE market_instrument SET updated_at='2026-01-05T10:00:00Z' WHERE id=4`); err != nil {
		t.Fatal(err)
	}
	before, err := readResearchBreadth(ctx, db, c)
	if err != nil || before.Expected != nil || before.summary()["quality"] != "unknown" {
		t.Fatal(before, err)
	}
}
