package datasource

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// HithinkHttpError represents an HTTP-layer error from Hithink (including gateway 429).
type HithinkHttpError struct {
	Path       string
	Status     int
	RetryAfter time.Duration
	Detail     string
}

func (e *HithinkHttpError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("hithink %s HTTP %d: %s", e.Path, e.Status, e.Detail)
	}
	return fmt.Sprintf("hithink %s HTTP %d", e.Path, e.Status)
}

// IsHithinkRateLimited reports whether err represents a gateway (HTTP 429) or
// business-level (code=4001) rate limit from Hithink.
func IsHithinkRateLimited(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *HithinkHttpError
	if errors.As(err, &httpErr) && httpErr.Status == 429 {
		return true
	}
	var envErr *HithinkEnvelopeError
	if errors.As(err, &envErr) && envErr.Code == 4001 {
		return true
	}
	return false
}

// HithinkPriority defines the 3-tier priority levels for Hithink requests.
type HithinkPriority string

const (
	PriorityInteractive     HithinkPriority = "interactive"
	PriorityScheduledMedium HithinkPriority = "scheduled-medium"
	PriorityScheduledLow    HithinkPriority = "scheduled-low"
)

var hithinkPriorityOrder = []HithinkPriority{
	PriorityInteractive,
	PriorityScheduledMedium,
	PriorityScheduledLow,
}

// HithinkSchedulerSnapshot captures runtime queue metrics for observability.
type HithinkSchedulerSnapshot struct {
	Running           bool
	Queued            map[HithinkPriority]int
	Completed         int64
	Failed            int64
	LastQueuedDelayMs int64
}

type scheduledItem struct {
	priority   HithinkPriority
	enqueuedAt time.Time
	ctx        context.Context
	run        func() error
	done       chan error
}

// HithinkRequestScheduler serializes Hithink requests with minimum interval,
// 3-tier priority queues, and anti-starvation (after 5 consecutive high-priority
// bursts, a pending low-priority item is promoted).
type HithinkRequestScheduler struct {
	minInterval time.Duration
	nowFn       func() time.Time
	sleepFn     func(context.Context, time.Duration) error

	mu                sync.Mutex
	queues            map[HithinkPriority][]*scheduledItem
	running           bool
	lastRelease       time.Time
	highPriorityBurst int
	completed         int64
	failed            int64
	lastQueuedDelayMs int64
}

// NewHithinkRequestScheduler constructs a scheduler with the given minimum interval.
func NewHithinkRequestScheduler(minInterval time.Duration) *HithinkRequestScheduler {
	if minInterval < 0 {
		minInterval = 0
	}
	return &HithinkRequestScheduler{
		minInterval: minInterval,
		nowFn:       time.Now,
		sleepFn:     sleepCtx,
		queues: map[HithinkPriority][]*scheduledItem{
			PriorityInteractive:     nil,
			PriorityScheduledMedium: nil,
			PriorityScheduledLow:    nil,
		},
	}
}

// SharedHithinkRequestScheduler is the process-wide default scheduler (3s interval).
var SharedHithinkRequestScheduler = NewHithinkRequestScheduler(3 * time.Second)

// Schedule enqueues op at the requested priority and waits for completion or ctx cancellation.
func (s *HithinkRequestScheduler) Schedule(ctx context.Context, priority HithinkPriority, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if priority != PriorityInteractive && priority != PriorityScheduledMedium && priority != PriorityScheduledLow {
		priority = PriorityScheduledMedium
	}
	item := &scheduledItem{
		priority:   priority,
		enqueuedAt: s.nowFn(),
		ctx:        ctx,
		run:        op,
		done:       make(chan error, 1),
	}
	s.mu.Lock()
	s.queues[priority] = append(s.queues[priority], item)
	startPump := !s.running
	if startPump {
		s.running = true
	}
	s.mu.Unlock()

	if startPump {
		go s.pump()
	}

	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		s.removeQueued(item)
		return ctx.Err()
	}
}

// Snapshot returns a point-in-time view of queue depth and counters.
func (s *HithinkRequestScheduler) Snapshot() HithinkSchedulerSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := make(map[HithinkPriority]int, len(hithinkPriorityOrder))
	for _, p := range hithinkPriorityOrder {
		queued[p] = len(s.queues[p])
	}
	return HithinkSchedulerSnapshot{
		Running:           s.running,
		Queued:            queued,
		Completed:         s.completed,
		Failed:            s.failed,
		LastQueuedDelayMs: s.lastQueuedDelayMs,
	}
}

func (s *HithinkRequestScheduler) removeQueued(target *scheduledItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[target.priority]
	for i, it := range q {
		if it == target {
			s.queues[target.priority] = append(q[:i], q[i+1:]...)
			return
		}
	}
}

func (s *HithinkRequestScheduler) nextLocked() *scheduledItem {
	low := s.queues[PriorityScheduledLow]
	if s.highPriorityBurst >= 5 && len(low) > 0 {
		s.highPriorityBurst = 0
		item := low[0]
		s.queues[PriorityScheduledLow] = low[1:]
		return item
	}
	for _, p := range hithinkPriorityOrder {
		q := s.queues[p]
		if len(q) == 0 {
			continue
		}
		item := q[0]
		s.queues[p] = q[1:]
		if p == PriorityScheduledLow {
			s.highPriorityBurst = 0
		} else {
			s.highPriorityBurst++
		}
		return item
	}
	return nil
}

func (s *HithinkRequestScheduler) pump() {
	for {
		s.mu.Lock()
		item := s.nextLocked()
		if item == nil {
			s.running = false
			s.mu.Unlock()
			return
		}
		lastRel := s.lastRelease
		s.mu.Unlock()

		if err := item.ctx.Err(); err != nil {
			item.done <- err
			continue
		}
		if s.minInterval > 0 && !lastRel.IsZero() {
			if wait := s.minInterval - s.nowFn().Sub(lastRel); wait > 0 {
				if err := s.sleepFn(item.ctx, wait); err != nil {
					item.done <- err
					continue
				}
			}
		}
		if err := item.ctx.Err(); err != nil {
			item.done <- err
			continue
		}
		now := s.nowFn()
		s.mu.Lock()
		s.lastRelease = now
		delayMs := now.Sub(item.enqueuedAt).Milliseconds()
		if delayMs < 0 {
			delayMs = 0
		}
		s.lastQueuedDelayMs = delayMs
		s.mu.Unlock()

		err := item.run()
		if err == nil {
			err = item.ctx.Err()
		}
		s.mu.Lock()
		if err == nil {
			s.completed++
		} else if item.ctx.Err() == nil {
			s.failed++
		}
		s.mu.Unlock()
		item.done <- err
	}
}

// MarketWriteDomain identifies a cohesive group of market tables that are mutated together.
type MarketWriteDomain string

const (
	WriteDomainBar     MarketWriteDomain = "bar"
	WriteDomainFutures MarketWriteDomain = "futures"
	WriteDomainSeries  MarketWriteDomain = "series"
	WriteDomainCatalog MarketWriteDomain = "catalog"
	WriteDomainSpecial MarketWriteDomain = "special"
)

var marketWriteDomainOrder = []MarketWriteDomain{
	WriteDomainBar,
	WriteDomainFutures,
	WriteDomainSeries,
	WriteDomainCatalog,
	WriteDomainSpecial,
}

// MarketWriteLockName returns the stable domain lock identifier.
func MarketWriteLockName(domain MarketWriteDomain) string {
	return "stock.market.write.v1." + string(domain)
}

// MarketDatabaseBusyError is returned when a requested write domain is already held.
type MarketDatabaseBusyError struct {
	Domain MarketWriteDomain
}

func (e *MarketDatabaseBusyError) Error() string {
	return fmt.Sprintf("写入域 %s 正被另一市场数据作业占用，本次作业未执行；请等待其完成后重试", e.Domain)
}

// NormalizeWriteDomains deduplicates, validates, and sorts domains in canonical lock order.
func NormalizeWriteDomains(domains ...MarketWriteDomain) ([]MarketWriteDomain, error) {
	if len(domains) == 0 {
		return nil, errors.New("至少需要指定一个市场写入域")
	}
	want := make(map[MarketWriteDomain]bool, len(domains))
	for _, d := range domains {
		valid := false
		for _, allowed := range marketWriteDomainOrder {
			if d == allowed {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Errorf("未知的市场写入域: %s", d)
		}
		want[d] = true
	}
	out := make([]MarketWriteDomain, 0, len(want))
	for _, d := range marketWriteDomainOrder {
		if want[d] {
			out = append(out, d)
		}
	}
	return out, nil
}

// MarketMutationLocker coordinates non-blocking domain-scoped write locks in-process,
// adapting the original PG advisory lock semantics to single-process DuckDB + SQLite WAL.
type MarketMutationLocker struct {
	mu   sync.Mutex
	held map[MarketWriteDomain]bool
}

// NewMarketMutationLocker constructs a domain locker.
func NewMarketMutationLocker() *MarketMutationLocker {
	return &MarketMutationLocker{held: make(map[MarketWriteDomain]bool)}
}

// SharedMarketMutationLocker is the process-wide market write domain coordinator.
var SharedMarketMutationLocker = NewMarketMutationLocker()

// TryLock acquires all requested domains atomically or returns *MarketDatabaseBusyError.
func (l *MarketMutationLocker) TryLock(domains ...MarketWriteDomain) (func(), error) {
	ordered, err := NormalizeWriteDomains(domains...)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range ordered {
		if l.held[d] {
			return nil, &MarketDatabaseBusyError{Domain: d}
		}
	}
	for _, d := range ordered {
		l.held[d] = true
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			for _, d := range ordered {
				delete(l.held, d)
			}
			l.mu.Unlock()
		})
	}, nil
}

// WithMarketMutationLock runs fn while holding the requested write domains on SharedMarketMutationLocker.
func WithMarketMutationLock(domains []MarketWriteDomain, fn func() error) error {
	unlock, err := SharedMarketMutationLocker.TryLock(domains...)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}
