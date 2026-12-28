package research

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCatalog(t *testing.T) {
	c := Catalog()
	if _, err := json.Marshal(c); err != nil || c.Version == "" || len(c.Datasets) == 0 {
		t.Fatal(err, c)
	}
	seen := map[string]bool{}
	for _, d := range c.Datasets {
		if seen[d.ID] || d.ID == "" || len(d.Key) == 0 || d.Grain == "" || d.Unit == "" || d.EventTime == "" || d.Availability == "" || d.Replay == "" || d.Join == "" || d.Cost == "" || d.Example == "" {
			t.Fatal(d)
		}
		seen[d.ID] = true
		for _, k := range d.Key {
			if !slices.Contains(d.Fields, k) {
				t.Fatal(d)
			}
		}
	}
	for _, r := range c.Comparability {
		if !seen[r.Dataset] || r.Otherwise == "" {
			t.Fatal(r)
		}
	}
	if d := CatalogFor(); len(d.Datasets)+len(d.Comparability) != 0 {
		t.Fatal(d)
	}
	d := CatalogFor("daily_bars", "unknown", "daily_bars")
	if len(d.Datasets) != 1 || len(d.Comparability) != 1 || d.Comparability[0].Dataset != "daily_bars" {
		t.Fatal(d)
	}
}

func TestCatalogTime(t *testing.T) {
	cut := time.Date(2026, 1, 3, 6, 0, 0, 0, time.UTC)
	old := cut.Add(-24 * time.Hour)
	late := cut.Add(time.Second)
	if !VisibleAt(old, cut, cut, cut, true) || VisibleAt(old, late, cut, cut, false) || VisibleAt(cut, cut, cut, cut, true) || VisibleAt(late, late, cut, late, false) || VisibleAt(old, time.Time{}, cut, cut, false) {
		t.Fatal("disclosure visibility")
	}
	for _, tc := range []struct {
		day  string
		want bool
	}{{"2026-01-01", false}, {"2026-01-02", true}, {"2026-01-03", false}} {
		if MembershipAt(tc.day, "2026-01-02", "2026-01-03", old, cut) != tc.want || MembershipAt(tc.day, "2026-01-02", "", late, cut) {
			t.Fatal(tc)
		}
	}
}

func TestCatalogCoverage(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	if rows, err := CatalogCoverage(ctx, db, at, at); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	_, err = db.Exec(`INSERT INTO market_instrument(id,kind) VALUES (1,'stock');
 INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-01-02',true,'2026-01-01T00:00:00Z');
 INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,open,high,low,close,adjustment,volume_unit,channel,fetched_at)
 SELECT 1,'2026-01-02','30m',(DATE '2026-01-02'+slot) AT TIME ZONE 'Asia/Shanghai',1,2,1,2,'none','股','test',IF(slot='15:00','2026-01-03T01:00:00Z'::TIMESTAMPTZ,(DATE '2026-01-02'+slot) AT TIME ZONE 'Asia/Shanghai') FROM unnest(['10:00','10:00','10:30','11:00','11:30','12:00','13:30','14:00','14:30','15:00']::TIME[]) t(slot);
 INSERT INTO market_bar(instrument_id,bar_date,freq,bar_time,open,high,low,close,adjustment,volume_unit,channel,fetched_at)
 SELECT 1,'2026-01-02','day','2026-01-02T00:00:00Z',1,2,1,2,adj,'股','test','2026-01-02T07:30:00Z' FROM unnest(['none','forward']) t(adj)`)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := CatalogCoverage(ctx, db, at, at)
	if err != nil || len(rows) != 3 || rows[0].Adjustment == rows[1].Adjustment || rows[2].Rows != 7 || rows[2].CompleteDays != 0 {
		t.Fatal(rows, err)
	}
	rows, err = CatalogCoverage(ctx, db, at.Add(-4*time.Hour), at)
	if err != nil || len(rows) != 1 || rows[0].Rows != 4 {
		t.Fatal(rows, err)
	}
	rows, err = CatalogCoverage(ctx, db, at, at.Add(24*time.Hour))
	if err != nil || len(rows) != 3 || rows[2].Rows != 8 || rows[2].CompleteDays != 1 {
		t.Fatal(rows, err)
	}
}
