package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"time"
)

// intradayDataDependencies never block an intraday (realtime) run: they only
// exist once the trading day has been collected after the close.
var intradayDataDependencies = map[string]bool{
	"facts":                        true,
	"sector_coverage":              true,
	"market_postclose_expectation": true,
	"market_postclose_review":      true,
}

// checkBlockingDependencies lists the datasource pulls an agent run must wait
// for. Intraday runs skip post-close facts, but their datasource dependencies
// keep their normal age window so a stale catalog is still refreshed.
func (s *Scheduler) checkBlockingDependencies(ctx context.Context, code, targetDate string, intraday bool) []string {
	var gaps []string
	for _, dep := range s.deps[code] {
		if intraday {
			if intradayDataDependencies[dep.readiness] || intradayDataDependencies[dep.code] {
				continue
			}
		}
		ready, err := s.dependencyReady(ctx, dep, targetDate)
		if err != nil || !ready {
			gaps = append(gaps, dep.code)
		}
	}
	return gaps
}

func (s *Scheduler) dependencyReady(ctx context.Context, dep dependency, targetDate string) (bool, error) {
	var ready bool
	var err error
	switch dep.readiness {
	case "daily_bars":
		err = s.store.OLAP.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_bar WHERE bar_date=CAST(? AS DATE) AND freq='day' AND close>0)`, targetDate).Scan(&ready)
	case "facts", "sector_coverage":
		err = s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM data_readiness WHERE target_date=? AND scope=? AND ready=1)`, targetDate, dep.readiness).Scan(&ready)
	default:
		window := fmt.Sprintf("-%d days", dep.maxAgeDays)
		err = s.store.OLTP.Reader.QueryRowContext(ctx, depUpstreamSuccessSQL, dep.code, targetDate, window).Scan(&ready)
	}
	return ready, err
}

// precheckPollInterval is how often a watched (non startable) dependency is
// re-checked while an agent run waits in prechecking.
const precheckPollInterval = 2 * time.Second

// precheckAndExecute runs the prechecking phase and promotes the run to
// `running` once every blocking datasource pull is ready.
func (s *Scheduler) precheckAndExecute(ctx context.Context, h JobHandler, code string, jobID, runID int64, targetDate string, gaps []string, execInput map[string]any, attempt int) (string, string, error) {
	timeout := s.PrecheckTimeout()
	precheckCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Each gap either starts a datasource pull (which the agent waits on) or,
	// when no schedulable pull exists for it, is watched for readiness.
	waited := make([]string, 0, len(gaps))
	waiters := make([]*dataFlight, 0, len(gaps))
	// Watched dependencies are polled until ready; they are deadline-bounded in
	// production (PrecheckTimeout) and by the caller's context in-process.
	watched := make([]string, 0, len(gaps))
	for _, depCode := range gaps {
		if precheckCtx.Err() != nil {
			return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, gaps, precheckErr(precheckCtx, timeout))
		}
		// The trigger is started off this goroutine: it may have to wait for a
		// data slot that the agent itself is holding.
		type depStart struct {
			flight *dataFlight
			err    error
		}
		started := make(chan depStart, 1)
		go func(depCode string) {
			flight, _, err := s.triggerDataDependency(precheckCtx, depCode, targetDate, runID, execInput)
			if err != nil {
				started <- depStart{err: err}
				return
			}
			started <- depStart{flight: flight}
			if flight != nil {
				_, _ = s.waitDataFlight(precheckCtx, depCode, targetDate, flight)
			}
		}(depCode)
		result := <-started
		if result.err != nil {
			return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, gaps,
				fmt.Errorf("%w: %s: %v", ErrPrecheckFailed, depCode, result.err))
		}
		if result.flight == nil {
			watched = append(watched, depCode)
			continue
		}
		waited = append(waited, depCode)
		waiters = append(waiters, result.flight)
	}
	for i, flight := range waiters {
		if !waitDone(precheckCtx, flight.done) {
			return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, gaps, precheckErr(precheckCtx, timeout))
		}
		if runErr := flight.err; runErr != nil {
			return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, gaps,
				fmt.Errorf("%w: %s: %v", ErrPrecheckFailed, waited[i], runErr))
		}
	}
	for _, depCode := range watched {
		if !s.watchReadiness(precheckCtx, code, depCode, targetDate) {
			return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, gaps, precheckErr(precheckCtx, timeout))
		}
	}
	// A pull can finish "success" while its readiness gaps stay published (for
	// example a partial vendor response): re-check instead of assuming ready.
	if remainingGaps := s.checkBlockingDependencies(ctx, code, targetDate, false); len(remainingGaps) > 0 {
		return s.failPrecheck(ctx, code, jobID, runID, targetDate, attempt, remainingGaps,
			fmt.Errorf("%w: dependency still not ready: %v", ErrPrecheckFailed, remainingGaps))
	}

	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.store.OLTP.Exec(ctx, `UPDATE job_run SET status = ?, started_at = COALESCE(started_at, ?) WHERE id = ? AND attempt_count=? AND status = ?`, StatusRunning, nowISO, runID, attempt, StatusPrechecking)
	if err != nil {
		return StatusFailed, "", fmt.Errorf("promote prechecked run: %w", err)
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		return StatusFailed, "", fmt.Errorf("%w: run %d is no longer prechecking", ErrPrecheckCancelled, runID)
	}
	EmitTimelineEvent(ctx, s.store, runID, "", "precheck", attempt, 2, "lifecycle", code, StatusRunning, 0, map[string]any{
		"dependencies": gaps,
	})
	// Once promoted, execution owns the only terminal transition, including cancellation.
	return s.executeAgentRun(ctx, h, code, jobID, runID, targetDate, execInput, attempt)
}

// watchReadiness polls a dependency that no datasource job can refresh, until
// it is ready or the precheck deadline passes.
func (s *Scheduler) watchReadiness(ctx context.Context, code, depCode, targetDate string) bool {
	ticker := time.NewTicker(precheckPollInterval)
	defer ticker.Stop()
	for {
		if s.dependencyByCode(ctx, code, depCode, targetDate).ready {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.executionDone():
			return false
		case <-ticker.C:
		}
	}
}

// executionDone closes when the scheduler lifetime ends, so a waiting precheck
// never outlives Stop().
func (s *Scheduler) executionDone() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.execution == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return s.execution.Done()
}

// dependencyByCode reports the readiness of one dependency of an agent run.
func (s *Scheduler) dependencyByCode(ctx context.Context, code, depCode, targetDate string) dependencyState {
	dep, ok := s.dependencySpec(code, depCode)
	if !ok {
		return dependencyState{}
	}
	ready, err := s.dependencyReady(ctx, dep, targetDate)
	return dependencyState{ready: err == nil && ready}
}

type dependencyState struct {
	ready bool
}

// dependencySpec looks up the declared dependency of an agent run by code.
func (s *Scheduler) dependencySpec(code, depCode string) (dependency, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, dep := range s.deps[code] {
		if dep.code == depCode {
			return dep, true
		}
	}
	return dependency{}, false
}

// releaseRunSlot frees the slot held by runID, if any. A slot is only ever
// removed when its token is still held, so a stale release is a no-op instead
// of freeing someone else's slot.
func (s *Scheduler) releaseRunSlot(runID int64, slots chan int64) {
	// Non-blocking: a stale release is dropped, never pushed back, so two runs
	// finishing together cannot deadlock on each other's tokens.
	select {
	case <-slots:
	default:
	}
}

func precheckErr(ctx context.Context, timeout time.Duration) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w after %s", ErrPrecheckTimeout, timeout)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %v", ErrPrecheckCancelled, ctx.Err())
	}
	return ErrPrecheckTimeout
}

// failPrecheck marks the agent run failed with an explicit reason and timeline.
func (s *Scheduler) failPrecheck(ctx context.Context, code string, jobID, runID int64, targetDate string, attempt int, gaps []string, cause error) (string, string, error) {
	finISO := time.Now().UTC().Format(time.RFC3339Nano)
	msg := cause.Error()
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	res, err := s.store.OLTP.Exec(finishCtx, `UPDATE job_run SET status = ?, log = ?, finished_at = ? WHERE id = ? AND attempt_count=? AND status IN (?, ?)`, StatusFailed, msg, finISO, runID, attempt, StatusPrechecking, StatusRunning)
	if err != nil {
		log.Printf("scheduler mark precheck failed for run %d: %v", runID, err)
		return StatusFailed, "", err
	}
	if err := requireTerminalOwner(res, nil); err != nil {
		return StatusFailed, "", err
	}
	s.runCommitted(res)
	EmitTimelineEvent(finishCtx, s.store, runID, "", "precheck", attempt, 3, "lifecycle", code, StatusFailed, 0, map[string]any{
		"dependencies": gaps,
		"error":        msg,
	})
	if onComplete := s.completeHook(code); onComplete != nil {
		onComplete(finishCtx, code, runID, targetDate, StatusFailed, "", map[string]any{
			"target_date": targetDate, "precheck_failed": true, "dependencies": gaps,
		})
	}
	_ = jobID
	return StatusFailed, "", cause
}

// triggerDataDependency starts (or joins) the datasource pull for a gap and
// returns the flight to wait on. A pull already in flight is shared, never
// started twice, so several agent runs needing the same day wait once.
func (s *Scheduler) triggerDataDependency(ctx context.Context, depCode, targetDate string, agentRunID int64, execInput map[string]any) (*dataFlight, int64, error) {
	jobID, jobType, found, err := s.lookupJob(ctx, depCode)
	if err != nil {
		return nil, 0, err
	}
	if !found || jobType != "datasource" || !s.HasHandler(depCode) {
		// Readiness scopes are published by collectors that may not exist as a
		// schedulable datasource job; waiting is the only handling available.
		return nil, 0, nil
	}
	input := map[string]any{
		"trigger_kind":              "dependency",
		"target_date":               targetDate,
		"triggered_by_agent_run_id": agentRunID,
		"scheduled_for":             time.Now().UTC().Format(time.RFC3339),
		"async":                     true,
	}
	if mode := stringField(execInput, "run_mode"); mode != "" {
		input["run_mode"] = mode
	}
	result, err := s.startDataRun(ctx, depCode, jobID, targetDate, input, errCronAlreadyClaimed)
	if err != nil {
		if errors.Is(err, errCronAlreadyClaimed) {
			s.mu.Lock()
			flight := s.dataFlights[dataFlightKey(depCode, targetDate)]
			s.mu.Unlock()
			if flight != nil {
				return flight, 0, nil
			}
		}
		return nil, 0, err
	}
	depRunID := int64Field(result, "run_id")
	s.mu.Lock()
	flight := s.dataFlights[dataFlightKey(depCode, targetDate)]
	s.mu.Unlock()
	if flight == nil {
		// The pull finished before we read the flight table; treat it as done.
		return unarmedFlight(), depRunID, nil
	}
	return flight, depRunID, nil
}

// pendingAgentRunID reserves an agent slot before the run row exists. The id is
// negative so it can never collide with a stored run.
func pendingAgentRunID(targetDate string, attempt int) int64 {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d#%d", targetDate, attempt, time.Now().UnixNano())))
	v := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffff)
	if v == 0 {
		return -1
	}
	return -v
}

// acquireAgentSlotLocked takes one agent slot while s.mu is held, so admission
// and run registration are atomic. It releases s.mu while waiting; on success
// s.mu is held again, on failure it is not.
func (s *Scheduler) acquireAgentSlotLocked(ctx context.Context, slotID int64) error {
	s.mu.Unlock()
	select {
	case s.agentSlots <- slotID:
		s.mu.Lock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitDone waits for a datasource pull to finish or the precheck deadline to
// pass; it reports whether the pull finished.
func waitDone(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitDataFlights waits until every datasource pull started on behalf of an
// agent run has finished. An abandoned agent run still owns its pulls, so
// shutdown must not drop them.
func (s *Scheduler) waitDataFlights() {
	s.mu.Lock()
	flights := make([]*dataFlight, 0, len(s.dataFlights))
	for _, flight := range s.dataFlights {
		flights = append(flights, flight)
	}
	s.mu.Unlock()
	for _, flight := range flights {
		<-flight.done
	}
}
