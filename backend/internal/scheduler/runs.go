package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"
)

// Run tables: datasource pulls live in data_job_run, agent and ops runs in job_run.
const (
	RunTableAgent      = "job_run"
	RunTableDatasource = "data_job_run"
)

// Run statuses. Data pulls never leave `running` for a terminal state other
// than success/partial/failed; agent runs start in `prechecking` while their
// blocking inputs are fetched.
const (
	StatusPrechecking = "prechecking"
	StatusRunning     = "running"
	StatusSuccess     = "success"
	StatusPartial     = "partial"
	StatusFailed      = "failed"
)

var (
	// ErrPrecheckTimeout reports an agent run whose blocking data pulls did not finish in time.
	ErrPrecheckTimeout = errors.New("precheck timed out waiting for blocking datasource runs")
	// ErrPrecheckFailed reports an agent run whose blocking data pull failed.
	ErrPrecheckFailed = errors.New("precheck failed: blocking datasource run did not succeed")
	// ErrPrecheckCancelled reports an agent run cancelled while it was prechecking.
	ErrPrecheckCancelled = errors.New("precheck cancelled")
)

// depUpstreamSuccessSQL resolves a non-readiness dependency against the run
// table that owns it: datasource pulls publish into data_job_run, agent runs
// into job_run. Simulation and shadow runs never satisfy a dependency.
const depUpstreamSuccessSQL = `
SELECT
  EXISTS(
    SELECT 1 FROM data_job_run r JOIN job_definition d ON d.id = r.job_id
     WHERE d.code = ?1 AND d.job_type = 'datasource'
       AND r.target_date BETWEEN date(?2, ?3) AND ?2 AND r.status = 'success'
  )
  OR EXISTS(
    SELECT 1 FROM job_run r JOIN job_definition d ON d.id = r.job_id
     WHERE d.code = ?1 AND d.job_type != 'datasource'
       AND coalesce(r.scope_key,'') NOT IN ('market_shadow','trend_shadow','chip_shadow','relay_shadow')
       AND r.target_date BETWEEN date(?2, ?3) AND ?2 AND r.status IN ('success', 'partial')
       AND CASE WHEN json_valid(r.run_snapshot)
         THEN COALESCE(json_extract(r.run_snapshot, '$.simulation'), 0) NOT IN (1, 'true')
          AND COALESCE(json_extract(r.run_snapshot, '$.shadow_product'), 0) NOT IN (1, 'true')
         ELSE 1 END
  )`

// Job kind lookups are resolved from job_definition.job_type so the Go
// scheduler never diverges from the task catalog.
func (s *Scheduler) jobType(ctx context.Context, code string) (string, bool) {
	var jobType sql.NullString
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT job_type FROM job_definition WHERE code = ?`, code).Scan(&jobType)
	if err != nil {
		return "", false
	}
	return jobType.String, jobType.String == "datasource"
}

// IsDataJob reports whether code is a datasource pull (its runs go to data_job_run).
func (s *Scheduler) IsDataJob(ctx context.Context, code string) bool {
	_, data := s.jobType(ctx, code)
	return data
}

// StatusListKnownStatuses exposes the status enum so callers can validate.
func StatusListKnownStatuses() []string {
	return []string{StatusPrechecking, StatusRunning, StatusSuccess, StatusPartial, StatusFailed}
}

// SetPrecheckTimeout overrides the prechecking deadline (unit tests shorten it).
func (s *Scheduler) SetPrecheckTimeout(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d > 0 {
		s.precheckTimeout = d
	}
}

// PrecheckTimeout reports the current prechecking deadline.
func (s *Scheduler) PrecheckTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.precheckTimeout
}

// RecoverStaleRuns marks orphaned in-flight runs from a prior process crash as
// failed: prechecking/running agent runs and running data pulls.
func (s *Scheduler) RecoverStaleRuns(ctx context.Context) int64 {
	if s.store == nil || s.store.OLTP == nil {
		return 0
	}
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	var total int64
	res, err := s.store.OLTP.Exec(ctx, `
		UPDATE job_run
		   SET status = 'failed',
		       finished_at = COALESCE(finished_at, ?),
		       log = CASE
		         WHEN log IS NULL OR log = '' THEN 'interrupted by server restart'
		         ELSE log || char(10) || 'interrupted by server restart'
		       END
		 WHERE status IN ('prechecking', 'running')
	`, nowISO)
	if err != nil {
		logfStale("job_run", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		total += n
	}
	res, err = s.store.OLTP.Exec(ctx, `
		UPDATE data_job_run
		   SET status = 'failed',
		       finished_at = COALESCE(finished_at, ?),
		       updated_at = ?,
		       log = CASE
		         WHEN log IS NULL OR log = '' THEN 'interrupted by server restart'
		         ELSE log || char(10) || 'interrupted by server restart'
		       END
		 WHERE status = 'running'
	`, nowISO, nowISO)
	if err != nil {
		logfStale("data_job_run", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		total += n
	}
	if total > 0 {
		log.Printf("scheduler recovered %d stale run row(s) as failed", total)
	}
	return total
}

func logfStale(table string, err error) {
	log.Printf("scheduler recover stale runs on %s failed: %v", table, err)
}

// agentGate is the in-flight single-flight entry of an agent run by lockKey.
type agentGate struct {
	runID   int64
	code    string
	release chan struct{}
}

// dataFlight is the in-flight data pull by code + target date.
type dataFlight struct {
	done  chan struct{}
	err   error
	runID int64
}

func dataFlightKey(code, targetDate string) string {
	return code + "\x00" + targetDate
}

// unarmedFlight is a flight that is already complete and starts nothing.
func unarmedFlight() *dataFlight {
	done := &dataFlight{done: make(chan struct{})}
	close(done.done)
	return done
}

func (f *dataFlight) finish(err error) {
	f.err = err
	close(f.done)
}

// waitOrTimeout waits for done, the context or the deadline; it reports
// whether done closed.
func waitOrTimeout(ctx context.Context, done <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}
