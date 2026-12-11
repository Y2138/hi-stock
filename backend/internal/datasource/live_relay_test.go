package datasource

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLiveRelaySingleflight(t *testing.T) {
	relay := NewLiveRelay[string, int]("test-src", 3*time.Second, func(time.Time) time.Duration {
		return time.Minute
	})

	var calls atomic.Int32
	gate := make(chan struct{})
	fetcher := func(ctx context.Context, missing []string) (map[string]int, string, error) {
		calls.Add(1)
		<-gate
		out := make(map[string]int, len(missing))
		for _, k := range missing {
			out[k] = len(k)
		}
		return out, "test-src", nil
	}

	const workers = 8
	results := make([]RelayResult[string, int], workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = relay.Get(context.Background(), []string{"000001.SH", "399006.SZ"}, false, fetcher)
		}(i)
	}

	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected fetcher called once via singleflight, got %d", got)
	}
	for i, res := range results {
		if res.Meta.Freshness != FreshnessLive {
			t.Fatalf("worker %d: expected freshness %q, got %q", i, FreshnessLive, res.Meta.Freshness)
		}
		if res.Items["000001.SH"] != 9 || res.Items["399006.SZ"] != 9 {
			t.Fatalf("worker %d: unexpected items %+v", i, res.Items)
		}
	}
}

func TestLiveRelayTTLCacheAndForceRefresh(t *testing.T) {
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, shanghaiLoc)
	relay := NewLiveRelay[string, int]("test-src", 3*time.Second, func(time.Time) time.Duration {
		return 20 * time.Second
	})
	relay.NowFunc = func() time.Time { return now }

	var calls atomic.Int32
	fetcher := func(ctx context.Context, missing []string) (map[string]int, string, error) {
		n := int(calls.Add(1))
		out := make(map[string]int, len(missing))
		for _, k := range missing {
			out[k] = n * 100
		}
		return out, "test-src", nil
	}

	// 1. Cold fetch -> live
	res1 := relay.Get(context.Background(), []string{"000001.SH"}, false, fetcher)
	if res1.Meta.Freshness != FreshnessLive || res1.Items["000001.SH"] != 100 || calls.Load() != 1 {
		t.Fatalf("cold fetch mismatch: %+v calls=%d", res1, calls.Load())
	}

	// 2. Within TTL -> cached
	now = now.Add(10 * time.Second)
	res2 := relay.Get(context.Background(), []string{"000001.SH"}, false, fetcher)
	if res2.Meta.Freshness != FreshnessCached || res2.Items["000001.SH"] != 100 || calls.Load() != 1 {
		t.Fatalf("cached fetch mismatch: %+v calls=%d", res2, calls.Load())
	}

	// 3. ForceRefresh within TTL -> live
	res3 := relay.Get(context.Background(), []string{"000001.SH"}, true, fetcher)
	if res3.Meta.Freshness != FreshnessLive || res3.Items["000001.SH"] != 200 || calls.Load() != 2 {
		t.Fatalf("force refresh mismatch: %+v calls=%d", res3, calls.Load())
	}

	// 4. After TTL expires -> live
	now = now.Add(25 * time.Second)
	res4 := relay.Get(context.Background(), []string{"000001.SH"}, false, fetcher)
	if res4.Meta.Freshness != FreshnessLive || res4.Items["000001.SH"] != 300 || calls.Load() != 3 {
		t.Fatalf("expired fetch mismatch: %+v calls=%d", res4, calls.Load())
	}
}

func TestLiveRelayUpstreamFailureFallback(t *testing.T) {
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, shanghaiLoc)
	relay := NewLiveRelay[string, int]("hithink", 3*time.Second, func(time.Time) time.Duration {
		return 20 * time.Second
	})
	relay.NowFunc = func() time.Time { return now }

	// Seed cache first
	okRes := relay.Get(context.Background(), []string{"AU2506.SHF"}, false, func(ctx context.Context, missing []string) (map[string]int, string, error) {
		return map[string]int{"AU2506.SHF": 780}, "hithink", nil
	})
	if okRes.Meta.Freshness != FreshnessLive {
		t.Fatalf("expected live seed, got %+v", okRes)
	}

	// Expire cache and simulate upstream failure -> fallback with stale value + explicit Warning
	now = now.Add(30 * time.Second)
	failRes := relay.Get(context.Background(), []string{"AU2506.SHF"}, false, func(ctx context.Context, missing []string) (map[string]int, string, error) {
		return nil, "hithink", errors.New("upstream 429 rate limited")
	})
	if failRes.Meta.Freshness != FreshnessFallback {
		t.Fatalf("expected fallback freshness, got %q", failRes.Meta.Freshness)
	}
	if !strings.Contains(failRes.Meta.Warning, "429") {
		t.Fatalf("expected explicit warning containing upstream error, got %q", failRes.Meta.Warning)
	}
	if failRes.Items["AU2506.SHF"] != 780 {
		t.Fatalf("expected stale value 780 preserved on fallback, got %+v", failRes.Items)
	}
}

func TestDefaultMarketTTL(t *testing.T) {
	trading := time.Date(2026, 4, 15, 10, 30, 0, 0, shanghaiLoc) // Wednesday 10:30
	if got := DefaultMarketTTL(trading); got != 20*time.Second {
		t.Fatalf("expected 20s during trading hours, got %v", got)
	}
	afterHours := time.Date(2026, 4, 15, 15, 10, 0, 0, shanghaiLoc) // Wednesday 15:10
	if got := DefaultMarketTTL(afterHours); got != 5*time.Minute {
		t.Fatalf("expected 5m after hours, got %v", got)
	}
	weekend := time.Date(2026, 4, 18, 10, 30, 0, 0, shanghaiLoc) // Saturday 10:30
	if got := DefaultMarketTTL(weekend); got != 5*time.Minute {
		t.Fatalf("expected 5m on weekend, got %v", got)
	}
}
