package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestLoopConcurrentModelSlots(t *testing.T) {
	store, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var requests, acquired, released atomic.Int32
	both := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		case <-ctx.Done():
		}
	}))
	defer srv.Close()
	opts := LoopOptions{BeforeModel: func(ctx context.Context) (func(), error) {
		release, err := ModelSlot(ctx, store, 2)
		if err != nil {
			return nil, err
		}
		acquired.Add(1)
		return func() { release(); released.Add(1) }, nil
	}}
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := RunAgentLoopWithOptions(ctx, NewClient(0), &ModelConfig{BaseURL: srv.URL}, "", "ping", nil, opts)
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var held int
	if err := store.OLTP.Reader.QueryRow(`SELECT COUNT(*) FROM model_call_slot WHERE holder IS NOT NULL`).Scan(&held); err != nil || held != 0 || acquired.Load() != 2 || released.Load() != 2 {
		t.Fatalf("held=%d acquired=%d released=%d err=%v", held, acquired.Load(), released.Load(), err)
	}
}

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
