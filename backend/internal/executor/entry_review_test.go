package executor

import (
	"testing"
	"time"
)

func TestEntryPlanBarUsesRawAtOriginalDate(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	_, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind) VALUES (971,'600001.SH','stock'),(972,'881001.TI','board');
 INSERT INTO market_bar(instrument_id,bar_date,bar_time,freq,adjustment,channel,close,close_raw,prev_close,volume,fetched_at) VALUES
 (971,'2026-12-15','2026-12-15 15:00:00+08','day','forward','snapshot',50,55,54,100,'2026-12-15 15:02:00+08'),
 (972,'2026-12-15','2026-12-15 15:00:00+08','day','none','snapshot',99,NULL,100,100,'2026-12-15 15:02:00+08')`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 15, 15, 5, 0, 0, marketTZ)
	b, err := entryPlanBar(ctx, s, "600001.SH", "881001.TI", "2026-12-15", at)
	if err != nil || b["close"] != 55.0 || b["board_return_pct"].(float64) > -0.99 {
		t.Fatal(b, err)
	}
	b, err = entryPlanBar(ctx, s, "600001.SH", "881001.TI", "2026-12-15", at.Add(-4*time.Minute))
	if err != nil || b != nil {
		t.Fatal(b, err)
	}
}
