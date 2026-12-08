package scheduler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

// JobHandler executes a scheduled or manually triggered job.
type JobHandler func(ctx context.Context, runID int64, input map[string]any) (resultMD string, err error)

// Scheduler manages Asia/Shanghai cron jobs and deduplicated single-flight execution per job code.
type Scheduler struct {
	store    *storage.Store
	loc      *time.Location
	mu       sync.Mutex
	handlers map[string]JobHandler
	running  map[string]bool
	lastMin  map[string]string
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func New(store *storage.Store) *Scheduler {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return &Scheduler{
		store:    store,
		loc:      loc,
		handlers: make(map[string]JobHandler),
		running:  make(map[string]bool),
		lastMin:  make(map[string]string),
	}
}

func (s *Scheduler) Register(code string, h JobHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[code] = h
}

func (s *Scheduler) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case now := <-ticker.C:
				s.tick(runCtx, now.In(s.loc))
			}
		}
	}()
}

func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

func (s *Scheduler) tick(ctx context.Context, now time.Time) {
	minKey := now.Format("2006-01-02 15:04")
	rows, err := s.store.OLTP.Reader.QueryContext(ctx, `
		SELECT id, code, COALESCE(cron,''), COALESCE(trading_day_only, 0)
		FROM job_definition
		WHERE enabled = 1 AND cron IS NOT NULL AND cron != ''
	`)
	if err != nil {
		return
	}
	type dueJob struct {
		id             int64
		code           string
		cron           string
		tradingDayOnly bool
	}
	var jobs []dueJob
	for rows.Next() {
		var j dueJob
		var td int
		if err := rows.Scan(&j.id, &j.code, &j.cron, &td); err == nil {
			j.tradingDayOnly = td != 0
			jobs = append(jobs, j)
		}
	}
	rows.Close()

	for _, j := range jobs {
		sched, err := ParseCron(j.cron)
		if err != nil || !sched.Matches(now) {
			continue
		}
		if j.tradingDayOnly && !s.isTradingDay(ctx, now.Format("2006-01-02")) {
			continue
		}
		s.mu.Lock()
		if s.lastMin[j.code] == minKey || s.running[j.code] {
			s.mu.Unlock()
			continue
		}
		_, hasHandler := s.handlers[j.code]
		if !hasHandler {
			s.mu.Unlock()
			continue
		}
		s.lastMin[j.code] = minKey
		s.mu.Unlock()

		go func(code string) {
			if _, err := s.Trigger(ctx, code, map[string]any{"trigger_kind": "cron"}); err != nil {
				log.Printf("scheduler job %s failed: %v", code, err)
			}
		}(j.code)
	}
}

func (s *Scheduler) isTradingDay(ctx context.Context, ymd string) bool {
	var isOpen int
	err := s.store.OLAP.DB.QueryRowContext(ctx,
		`SELECT CASE WHEN is_open THEN 1 ELSE 0 END FROM market_trading_day WHERE trade_date = CAST(? AS DATE) LIMIT 1`,
		ymd,
	).Scan(&isOpen)
	if err != nil {
		// Fallback to Mon-Fri when calendar table has no row yet
		t, parseErr := time.Parse("2006-01-02", ymd)
		if parseErr != nil {
			return false
		}
		wd := t.Weekday()
		return wd != time.Saturday && wd != time.Sunday
	}
	return isOpen == 1
}

// Trigger records a job_run in SQLite and executes the registered Go handler (if any).
func (s *Scheduler) Trigger(ctx context.Context, code string, input map[string]any) (map[string]any, error) {
	var jobID int64
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM job_definition WHERE code = ?`, code).Scan(&jobID)
	if err != nil {
		return nil, fmt.Errorf("job %q not found: %w", code, err)
	}

	s.mu.Lock()
	if s.running[code] {
		s.mu.Unlock()
		return nil, fmt.Errorf("job %q is already running", code)
	}
	s.running[code] = true
	h := s.handlers[code]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, code)
		s.mu.Unlock()
	}()

	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	targetDate := now.In(s.loc).Format("2006-01-02")
	triggerKind := "manual"
	if tk, ok := input["trigger_kind"].(string); ok && tk != "" {
		triggerKind = tk
	}

	var runID int64
	err = s.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, started_at, created_at)
			VALUES (?, ?, ?, 'running', 1, ?, ?)
		`, jobID, targetDate, triggerKind, nowISO, nowISO)
		if err != nil {
			return err
		}
		runID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, err
	}

	status := "succeeded"
	var resultMD string
	var runErr error
	if h != nil {
		resultMD, runErr = h(ctx, runID, input)
		if runErr != nil {
			status = "failed"
		}
	} else {
		resultMD = fmt.Sprintf("Job %s queued/acknowledged at %s", code, nowISO)
	}

	storedMD, _, _ := s.store.Blobs.MaybeOffload(resultMD, storage.DefaultOffloadThreshold)
	finISO := time.Now().UTC().Format(time.RFC3339Nano)
	logMsg := ""
	if runErr != nil {
		logMsg = runErr.Error()
	}

	_ = s.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE job_run SET status = ?, result_md = ?, log = ?, finished_at = ? WHERE id = ?
		`, status, storedMD, logMsg, finISO, runID); err != nil {
			return err
		}
		if status == "succeeded" && resultMD != "" {
			sum := sha256.Sum256([]byte(resultMD))
			_, err := tx.ExecContext(ctx, `
				INSERT INTO job_run_output (job_id, run_id, output_type, target_date, markdown, sha256, status, source, created_at)
				VALUES (?, ?, 'markdown', ?, ?, ?, 'ready', 'go-scheduler', ?)
			`, jobID, runID, targetDate, storedMD, hex.EncodeToString(sum[:]), finISO)
			return err
		}
		return nil
	})

	snap, _ := json.Marshal(input)
	_ = snap
	if runErr != nil {
		return map[string]any{"run_id": runID, "job_code": code, "status": status, "error": runErr.Error()}, runErr
	}
	return map[string]any{"run_id": runID, "job_code": code, "status": status, "target_date": targetDate}, nil
}
