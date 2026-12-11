package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestModelSlotQuotaAndRelease(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// The migrated PostgreSQL database contains preallocated idle rows.
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO model_call_slot (id) VALUES (1), (2)`); err != nil {
		t.Fatal(err)
	}
	acquire, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	release, err := ModelSlot(acquire, store, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if release2, err := ModelSlot(blocked, store, 1); !errors.Is(err, context.DeadlineExceeded) {
		if release2 != nil {
			release2()
		}
		t.Fatalf("expected quota wait to time out, got %v", err)
	}
	release()
	release2, err := ModelSlot(ctx, store, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	release()
	var count int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM model_call_slot WHERE holder IS NOT NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("late release changed new lease: count=%d err=%v", count, err)
	}
}
