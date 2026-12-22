package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEntryCheckSlotsAndRestart(t *testing.T) {
	ctx := t.Context()
	store, s := openSchedulerFixture(t)
	if err := EnsureEntryCheck(ctx, store); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO market_trading_day(trade_date,is_open) VALUES ('2026-12-22',1),('2026-12-23',0)`); err != nil {
		t.Fatal(err)
	}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 22, h, m, 20, 0, s.loc) }
	now := at(10, 0)
	s.now = func() time.Time { return now }
	calls := make(chan map[string]any, 4)
	handler := func(_ context.Context, _ int64, in map[string]any) (string, error) { calls <- in; return "", nil }
	s.Register(EntryCheckJobCode, handler)
	s.SetOnComplete(func(context.Context, string, int64, string, string, string, map[string]any) {
		t.Error("entry checks must not invoke notifications")
	})
	for _, slot := range []time.Time{at(10, 0), at(10, 31), at(14, 30), at(15, 0)} {
		s.tick(ctx, slot)
		if s.lastMin[EntryCheckJobCode] != "" {
			t.Fatal("unexpected slot", slot)
		}
	}
	for _, slot := range []time.Time{at(10, 30), at(14, 0)} {
		now = slot
		s.tick(ctx, now)
		s.tick(ctx, now)
		scheduled := slot.UTC().Truncate(time.Minute).Format(time.RFC3339)
		select {
		case input := <-calls:
			if input["scheduled_for"] != scheduled || input["session_phase"] != "intraday" || input["formal"] != false || input["side_effect_policy"] != "none" {
				t.Fatal(input)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("not triggered", slot)
		}
		s.wg.Wait()
		restarted := New(store)
		restarted.now = s.now
		restarted.Register(EntryCheckJobCode, handler)
		trigger := map[string]any{"trigger_kind": "cron", "scheduled_for": scheduled}
		if _, err := restarted.Trigger(ctx, EntryCheckJobCode, trigger); !errors.Is(err, errCronAlreadyClaimed) {
			t.Fatalf("replayed %v: %v", slot, err)
		}
		restarted.Stop()
		now = now.Add(time.Minute)
		if _, err := s.Trigger(ctx, EntryCheckJobCode, trigger); !errors.Is(err, ErrEntryCheckUnavailable) {
			t.Fatal("stale occurrence", err)
		}
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_definition SET enabled=0 WHERE code=?`, EntryCheckJobCode); err != nil {
		t.Fatal(err)
	}
	if err := EnsureEntryCheck(ctx, store); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT enabled FROM job_definition WHERE code=?`, EntryCheckJobCode).Scan(&enabled); err != nil || enabled {
		t.Fatal(enabled, err)
	}
	for _, slot := range []time.Time{at(9, 29), at(11, 30), at(12, 59), at(10, 30).AddDate(0, 0, 1), at(10, 30).AddDate(0, 0, 2)} {
		now = slot
		if _, err := s.Trigger(ctx, EntryCheckJobCode, nil); !errors.Is(err, ErrEntryCheckUnavailable) {
			t.Fatal(slot, err)
		}
	}
	now = at(15, 0)
	renew := map[string]any{"renew": true, "trigger_kind": "manual"}
	if _, err := s.entryCheckInput(ctx, renew, at(14, 0)); !errors.Is(err, ErrEntryCheckUnavailable) {
		t.Fatal(err)
	}
	if got, err := s.entryCheckInput(ctx, renew, now); err != nil || got["renew"] != true || got["scope_key"] != "pool-renew" || got["side_effect_policy"] != "none" {
		t.Fatal(got, err)
	}
	review := map[string]any{"review": true, "trigger_kind": "manual"}
	if _, err := s.entryCheckInput(ctx, review, at(14, 0)); !errors.Is(err, ErrEntryCheckUnavailable) {
		t.Fatal(err)
	}
	if got, err := s.entryCheckInput(ctx, review, now); err != nil || got["review"] != true || got["scope_key"] != "pool-review" || got["side_effect_policy"] != "none" {
		t.Fatal(got, err)
	}
	if _, err := s.Trigger(ctx, EntryCheckJobCode, map[string]any{"target_date": "2026-12-21"}); !errors.Is(err, ErrEntryCheckUnavailable) {
		t.Fatal(err)
	}
	if _, err := s.Trigger(ctx, EntryCheckJobCode, map[string]any{"code": "000001.sz", "formal": true, "side_effect_policy": "full"}); err != nil {
		t.Fatal(err)
	}
	if in := <-calls; in["session_phase"] != "postclose" || in["code"] != "000001.SZ" || in["formal"] != false || in["side_effect_policy"] != "none" {
		t.Fatal(in)
	}
}
