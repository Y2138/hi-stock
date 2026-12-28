package research

import (
	"hi-stock/backend/internal/storage"
	"testing"
	"time"
)

func TestLimitEventScopeAndTime(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = store.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES (1,'600001.SH','stock','2025-01-01T00:00:00Z');
 INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2025-01-06',true,'2025-01-03T00:00:00Z');
 INSERT INTO market_limit_event(trade_date,event_type,instrument_id,streak_count,fetched_at) VALUES('2025-01-06','up',1,2,'2025-01-06T08:00:00Z'),('2025-01-06','break',1,NULL,'2025-01-06T12:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{RunID: 7, Attempt: 1, Branch: "relay", At: time.Date(2025, 1, 6, 9, 0, 0, 0, time.UTC), Grant: RelayGrant}
	s, err := NewSession(store, scope)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.LimitEvents(ctx, 1)
	if err != nil || p.Rows != 1 || p.Table.Rows[0][2] != "up" || p.Table.Rows[0][4] != int64(2) || p.Table.Rows[0][5] != nil {
		t.Fatal(err, p)
	}
	if _, err := s.LimitEvents(ctx, 21); err == nil {
		t.Fatal("budget bypass")
	}
	scope.Grant = ChipGrant
	other, _ := NewSession(store, scope)
	if _, err := other.LimitEvents(ctx, 1); err == nil {
		t.Fatal("grant leak")
	}
	if _, err := other.Read(p.Handle, 0, 1); err == nil {
		t.Fatal("cross branch")
	}
}
