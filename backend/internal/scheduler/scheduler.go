package scheduler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

// ErrExecutorNotWired indicates a scheduled job has no registered Go handler.
var ErrExecutorNotWired = errors.New("job executor is not wired")

const EvidenceProtocol = "analysis_pipeline.tool_evidence.v1"
const ValueResearchJobCode = "workbench_value_research"

const (
	// maxAgentConcurrency bounds concurrent agent/ops executions.
	maxAgentConcurrency = 6
	// maxDataConcurrency bounds concurrent datasource pulls (vendor limit + DuckDB single writer).
	maxDataConcurrency = 2
	// PrecheckTimeout bounds how long an agent run waits for its blocking datasource pulls.
	PrecheckTimeout = 10 * time.Minute
	// syncPrecheckGrace bounds how long a synchronous trigger waits inline
	// before returning the prechecking run and continuing in the background.
	syncPrecheckGrace = 2 * time.Second
)

type partialResult string

func (p partialResult) Error() string { return string(p) }

// PartialResult records usable but incomplete output without reporting success.
func PartialResult(message string) error { return partialResult(message) }

// JobHandler executes a scheduled or manually triggered job.
type JobHandler func(ctx context.Context, runID int64, input map[string]any) (resultMD string, err error)

type dependency struct {
	code       string
	maxAgeDays int
	readiness  string
}

// Only blocking dependencies belong here. Optional news and prior reports are
// checked by analysis handlers and reported as input gaps, not cron gates.
var defaultDependencies = map[string][]dependency{
	"data_board_membership":        {{code: "data_market_catalog", maxAgeDays: 10}},
	"workbench_collect_daily":      {{code: "data_market_catalog", maxAgeDays: 7}},
	"data_futures_daily":           {{code: "data_market_catalog", maxAgeDays: 7}},
	"workbench_indicators_refresh": {{code: "workbench_collect_daily", readiness: "daily_bars"}},
	"data_full_indicators":         {{code: "workbench_indicators_refresh", maxAgeDays: 10}},
	"data_value_candidate":         {{code: "data_market_catalog", maxAgeDays: 10}},
	"market_postclose_review":      {{code: "workbench_collect_daily", readiness: "facts"}},
	"market_postclose_expectation": {{code: "workbench_collect_daily", readiness: "facts"}},
	"workbench_sector_analysis":    {{code: "workbench_collect_daily", readiness: "sector_coverage"}, {code: "market_postclose_expectation", maxAgeDays: 2}, {code: "data_board_membership", maxAgeDays: 10}},
}

// BlockingPlan returns an independent copy for migration audits.
func BlockingPlan() map[string][]map[string]any {
	out := map[string][]map[string]any{}
	for code, deps := range defaultDependencies {
		for _, d := range deps {
			out[code] = append(out[code], map[string]any{"upstream": d.code, "max_age_days": d.maxAgeDays, "readiness": d.readiness})
		}
	}
	return out
}

// Scheduler manages Asia/Shanghai cron jobs and deduplicated single-flight execution per job code.
type Scheduler struct {
	store         *storage.Store
	wrapHandler   func(JobHandler) JobHandler
	loc           *time.Location
	now           func() time.Time
	mu            sync.Mutex
	handlers      map[string]JobHandler
	deps          map[string][]dependency
	running       map[string]int64 // code -> active runID
	lastMin       map[string]string
	cancel        context.CancelFunc
	execution     context.Context
	stopExecution context.CancelFunc
	stopping      bool
	wg            sync.WaitGroup
	onRunCommit   func()
	onComplete    func(ctx context.Context, code string, runID int64, targetDate, status, resultMD string, input map[string]any)

	// Layered admission: agent runs and datasource pulls have their own
	// concurrency ceilings so analysis never starves data freshness, and data
	// pulls stay inside the vendor rate limit and the DuckDB write lock.
	agentSlots      chan int64
	dataSlots       chan int64
	precheckTimeout time.Duration
	dataFlights     map[string]*dataFlight
}

func New(store *storage.Store) *Scheduler {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	deps := make(map[string][]dependency, len(defaultDependencies))
	for k, v := range defaultDependencies {
		deps[k] = v
	}

	execution, stopExecution := context.WithCancel(context.Background())
	s := &Scheduler{
		execution:       execution,
		stopExecution:   stopExecution,
		store:           store,
		loc:             loc,
		now:             time.Now,
		handlers:        make(map[string]JobHandler),
		deps:            deps,
		running:         make(map[string]int64),
		lastMin:         make(map[string]string),
		agentSlots:      make(chan int64, maxAgentConcurrency),
		dataSlots:       make(chan int64, maxDataConcurrency),
		precheckTimeout: PrecheckTimeout,

		dataFlights: make(map[string]*dataFlight),
	}
	return s
}

func (s *Scheduler) Register(code string, h JobHandler) {
	if s.wrapHandler != nil {
		h = s.wrapHandler(h)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[code] = h
}

func (s *Scheduler) WrapHandler(wrap func(JobHandler) JobHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wrapHandler = wrap
	for code, h := range s.handlers {
		s.handlers[code] = wrap(h)
	}
}

// SetOnRunCommitted binds a nonblocking wake-up for the durable watermark.
// It does not opt the job into completion notifications or publication.
func (s *Scheduler) SetOnRunCommitted(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRunCommit = fn
}

func (s *Scheduler) SetOnComplete(fn func(ctx context.Context, code string, runID int64, targetDate, status, resultMD string, input map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onComplete = fn
}

func (s *Scheduler) HasHandler(code string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handlers[code] != nil
}

func (s *Scheduler) RegisteredCodes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.handlers))
	for code := range s.handlers {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

func (s *Scheduler) DependenciesFor(code string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.deps[code]
	if len(list) == 0 {
		return []string{}
	}
	out := make([]string, len(list))
	for i, dep := range list {
		out[i] = dep.code
	}
	return out
}

func (s *Scheduler) Start(ctx context.Context) {
	// Every execution context derives from the scheduler lifetime, so Stop()
	// also ends runs that are still waiting in prechecking.
	s.mu.Lock()
	stopPrevious := s.stopExecution
	s.execution, s.stopExecution = context.WithCancel(ctx)
	s.mu.Unlock()
	if stopPrevious != nil {
		stopPrevious()
	}
	s.RecoverStaleRuns(ctx)
	RecordHeartbeat(ctx, s.store, "scheduler", "ok", fmt.Sprintf("started with %d handlers", len(s.RegisteredCodes())), "")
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
	s.mu.Lock()
	s.stopping = true
	s.stopExecution()
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.waitDataFlights()
	s.wg.Wait()
}

func (s *Scheduler) tick(ctx context.Context, now time.Time) {
	minKey := now.Format("2006-01-02 15:04")
	today := now.Format("2006-01-02")
	rows, err := s.store.OLTP.Reader.QueryContext(ctx, `
		SELECT id, code, COALESCE(cron,''), COALESCE(trading_day_only, 0)
		FROM job_definition
		WHERE enabled = 1 AND cron IS NOT NULL AND cron != ''
	`)
	if err != nil {
		RecordHeartbeat(ctx, s.store, "scheduler", "error", "query job_definition failed", err.Error())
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

	triggered := 0
	for _, j := range jobs {
		sched, err := ParseCron(j.cron)
		if err != nil {
			continue
		}
		occurrence := now.Truncate(time.Minute)
		// Give data-dependent end-of-day tasks a bounded window for upstream completion,
		// and allow market_preopen_adjust to catch up before its 09:30 hard deadline.
		if !sched.Matches(occurrence) {
			switch j.code {
			case "market_postclose_review", "market_postclose_expectation", "workbench_sector_analysis", "workbench_indicators_refresh":
				for i := 0; i < 30 && !sched.Matches(occurrence); i++ {
					occurrence = occurrence.Add(-time.Minute)
				}
			case "market_preopen_adjust":
				if now.Hour() > 9 || (now.Hour() == 9 && now.Minute() >= 30) {
					continue
				}
				for i := 0; i < 25 && !sched.Matches(occurrence); i++ {
					occurrence = occurrence.Add(-time.Minute)
				}
			default:
				continue
			}
			if occurrence.Format(time.DateOnly) != today || !sched.Matches(occurrence) {
				continue
			}
		}
		occurrenceKey := occurrence.Format("2006-01-02 15:04")
		// Value research requires the explicit calendar row at admission.
		if j.code != ValueResearchJobCode && j.tradingDayOnly && !s.isTradingDay(ctx, today) {
			continue
		}
		lockKey := j.code + "\x00" + defaultScopeKey(j.code)
		s.mu.Lock()
		if s.lastMin[j.code] == occurrenceKey || s.running[lockKey] > 0 {
			s.mu.Unlock()
			continue
		}
		_, hasHandler := s.handlers[j.code]
		s.mu.Unlock()
		if !hasHandler {
			continue
		}
		targetDate := today
		// Both the morning release and the late catch-up target the previous
		// open session. Keep distinct occurrence claims, including after holidays.
		if j.code == "data_market_funds" {
			if err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT trade_date FROM market_trading_day WHERE is_open=1 AND trade_date<? ORDER BY trade_date DESC LIMIT 1`, today).Scan(&targetDate); err != nil {
				log.Printf("scheduler data_market_funds: previous session before %s unavailable: %v", today, err)
				continue
			}
		}
		s.mu.Lock()
		s.lastMin[j.code] = occurrenceKey
		s.mu.Unlock()
		triggered++

		go func(code string) {
			if _, err := s.Trigger(ctx, code, map[string]any{
				"trigger_kind":  "cron",
				"target_date":   targetDate,
				"scheduled_for": occurrence.UTC().Format(time.RFC3339),
			}); err != nil && !errors.Is(err, errCronAlreadyClaimed) && !errors.Is(err, ErrValuePlanUnavailable) {
				log.Printf("scheduler job %s failed: %v", code, err)
			}
		}(j.code)
	}
	summary := fmt.Sprintf("tick=%s enabled=%d wired=%d triggered=%d",
		minKey, len(jobs), len(s.RegisteredCodes()), triggered)
	RecordHeartbeat(ctx, s.store, "scheduler", "ok", summary, "")
}

// CheckDependencies evaluates blocking gates for the target date.
func (s *Scheduler) CheckDependencies(ctx context.Context, code, targetDate string) (bool, []string) {
	var gaps []string
	for _, dep := range s.deps[code] {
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
		if err != nil || !ready {
			gaps = append(gaps, dep.code)
		}
	}
	return len(gaps) == 0, gaps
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

// Retry resumes an existing failed run with its persisted inputs and evidence only.
func (s *Scheduler) Retry(ctx context.Context, code string, runID int64) (map[string]any, error) {
	return s.RetryBranch(ctx, code, runID, "")
}

// RetryBranch resumes an existing failed/partial run, or when branchID is set
// for a 2.0 sector run, archives only that branch's prior receipts and reruns it
// against the same frozen snapshot (including already-completed runs).
func (s *Scheduler) RetryBranch(ctx context.Context, code string, runID int64, branchID string) (map[string]any, error) {
	if code == ValueResearchJobCode {
		return nil, ErrRunNotRetryable
	}
	branchID = strings.TrimSpace(branchID)
	if branchID != "" && code != "workbench_sector_analysis" {
		return nil, ErrRunNotRetryable
	}
	statusCond := "r.status IN ('failed','partial')"
	if branchID != "" {
		statusCond = "r.status IN ('failed','partial','success')"
	}
	var raw, day, kind, scope, phase, protocol string
	var account, formal, attempt int64
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(r.run_snapshot,''),r.target_date,COALESCE(r.trigger_kind,'manual'),COALESCE(r.scope_key,''),COALESCE(r.session_phase,''),COALESCE(r.pipeline_protocol,''),COALESCE(r.account_id,0),COALESCE(r.formal,0),COALESCE(r.attempt_count,0) FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE r.id=? AND d.code=? AND `+statusCond, runID, code).Scan(&raw, &day, &kind, &scope, &phase, &protocol, &account, &formal, &attempt)
	if err != nil {
		return nil, err
	}
	if attempt < 1 || raw == "" || IsResearchShadow(scope) {
		return nil, ErrRunNotRetryable
	}
	raw, err = s.store.Blobs.Resolve(raw)
	if err != nil {
		return nil, err
	}
	input := map[string]any{}
	if err = json.Unmarshal([]byte(raw), &input); err != nil || input == nil {
		return nil, ErrRunNotRetryable
	}
	// Go market runs created before cron recorded the protocol can resume only
	// when they already have the new executor's frozen branch and facts part.
	marketPhase, marketPart := marketEvidencePhase(code)
	if marketPart != "" {
		if protocol != EvidenceProtocol && !(protocol == "" && kind == "cron") {
			return nil, ErrRunNotRetryable
		}
		var branches []struct {
			ID      string `json:"branch_id"`
			Agent   int64  `json:"agent_id"`
			Version int64  `json:"agent_version_id"`
			Model   int64  `json:"model_id"`
		}
		agents, _ := json.Marshal(input["agents"])
		if json.Unmarshal(agents, &branches) != nil || len(branches) != 1 || branches[0].ID == "" || branches[0].Agent <= 0 || branches[0].Version <= 0 || branches[0].Model <= 0 {
			return nil, ErrRunNotRetryable
		}
		var frozen bool
		if err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run r JOIN analysis_snapshot a ON a.id=r.snapshot_id AND a.run_id=r.id JOIN analysis_snapshot_part p ON p.snapshot_id=a.id WHERE r.id=? AND a.domain='market' AND p.part_key=? AND p.algo_version='v1' AND p.payload_json IS NOT NULL)`, runID, marketPart).Scan(&frozen); err != nil {
			return nil, err
		}
		if !frozen {
			return nil, ErrRunNotRetryable
		}
		protocol = EvidenceProtocol
		if phase == "" {
			phase = marketPhase
		}
	} else if protocol != EvidenceProtocol {
		return nil, ErrRunNotRetryable
	}
	if branchID != "" {
		var branches []struct {
			ID string `json:"branch_id"`
		}
		agents, _ := json.Marshal(input["agents"])
		if json.Unmarshal(agents, &branches) != nil {
			return nil, ErrRunNotRetryable
		}
		found := false
		for _, b := range branches {
			if b.ID == branchID {
				found = true
				break
			}
		}
		if !found {
			return nil, ErrRunNotRetryable
		}
		input["retry_branch_id"] = branchID
	}
	input["target_date"], input["trigger_kind"], input["scope_key"] = day, kind, scope
	input["session_phase"], input["pipeline_protocol"], input["side_effect_policy"] = phase, protocol, "none"
	input["account_id"], input["formal"], input["async"], input["replay_only"] = account, formal != 0, true, branchID == ""
	return s.trigger(ctx, code, input, runID, int(attempt)+1)
}

func defaultScopeKey(code string) string {
	if code == "workbench_sector_analysis" {
		return "global"
	}
	return code
}

func marketEvidencePhase(code string) (phase, part string) {
	switch code {
	case "market_news_preopen":
		return "preopen", "news_sources"
	case "market_preopen_adjust":
		return "preopen", "market_facts"
	case "market_postclose_expectation", "market_postclose_review":
		return "postclose", "market_facts"
	default:
		return "", ""
	}
}

var ErrRunNotRetryable = errors.New("run is not retryable")
var ErrValuePlanUnavailable = errors.New("当前没有可试跑的到期分支，请刷新研究计划")
var errCronAlreadyClaimed = errors.New("cron occurrence already claimed")

// Trigger records a job_run in SQLite and executes the registered Go handler.
// Returns {id, run_id, reused, job_code, status, target_date}.
func (s *Scheduler) Trigger(ctx context.Context, code string, input map[string]any) (map[string]any, error) {
	return s.trigger(ctx, code, input, 0, 1)
}

func (s *Scheduler) trigger(ctx context.Context, code string, input map[string]any, retryID int64, attempt int) (map[string]any, error) {
	if input == nil {
		input = map[string]any{}
	}
	now := s.now().UTC()
	targetDate := now.In(s.loc).Format("2006-01-02")
	if code == ValueResearchJobCode {
		// Only a current scheduler occurrence can claim a formal plan.
		valueInput := map[string]any{
			"async": boolField(input, "async"), "target_date": targetDate, "domain": "value", "scope_key": "global",
			"trigger_kind": "manual", "formal": false, "side_effect_policy": "none", "pipeline_protocol": EvidenceProtocol,
		}
		cron := input["trigger_kind"] == "cron"
		if cron {
			at := now.Truncate(time.Minute).Format(time.RFC3339)
			if input["scheduled_for"] != at {
				return nil, ErrValuePlanUnavailable
			}
			valueInput["trigger_kind"], valueInput["formal"], valueInput["scheduled_for"] = "cron", true, at
		}
		requestedPlan := cron
		for key, val := range input {
			if !cron && key == "planned" {
				planned, ok := val.(bool)
				if !ok {
					return nil, ErrValuePlanUnavailable
				}
				requestedPlan = planned
				continue
			}
			if !cron && (key == "session_phase" || key == "mode" || key == "force_refresh") {
				continue // Workbench display hints never override the trial policy.
			}
			if expected, ok := valueInput[key]; !ok || expected != val {
				return nil, errors.New("价值研究运行参数无效")
			}
		}
		valueInput["session_phase"] = "postclose"
		if requestedPlan {
			plan, err := ValuePlanForRun(ctx, s.store, now, cron)
			if err != nil {
				return nil, err
			}
			if !plan.CanRun || plan.Day != targetDate || len(plan.Presets) == 0 {
				return nil, ErrValuePlanUnavailable
			}
			valueInput["value_planned"], valueInput["value_presets"] = true, plan.Presets
		}
		if cron || (now.In(s.loc).Hour() < 15 && s.isTradingDay(ctx, targetDate)) {
			valueInput["session_phase"] = "intraday"
		}
		input = valueInput
	}
	if td := stringField(input, "target_date"); td != "" {
		if !isYMD(td) {
			return nil, errors.New("invalid target_date")
		}
		targetDate = td
	}
	// Pin trigger_kind before the precheck so a datasource pull started here
	// keeps the agent trigger marker instead of degrading to "manual".
	if stringField(input, "trigger_kind") == "" {
		input["trigger_kind"] = "manual"
	}

	jobID, jobType, found, err := s.lookupJob(ctx, code)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("job %q not found", code)
	}
	if jobType == "datasource" {
		return s.startDataRun(ctx, code, jobID, targetDate, input, errCronAlreadyClaimed)
	}
	return s.startAgentRun(ctx, code, jobID, targetDate, input, retryID, attempt, errCronAlreadyClaimed)
}

func (s *Scheduler) lookupJob(ctx context.Context, code string) (int64, string, bool, error) {
	var jobID int64
	var jobType sql.NullString
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, job_type FROM job_definition WHERE code = ?`, code).Scan(&jobID, &jobType)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return jobID, jobType.String, true, nil
}

var errDataRunInFlight = errors.New("datasource run is already in flight")

// startDataRun records a datasource pull in data_job_run and runs it under the
// data concurrency ceiling. Concurrent requests for the same code + target date
// share one pull (single-flight) instead of hitting the vendor twice.
func (s *Scheduler) startDataRun(ctx context.Context, code string, jobID int64, targetDate string, input map[string]any, cronClaimed error) (map[string]any, error) {
	flightKey := dataFlightKey(code, targetDate)
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	h := s.handlers[code]
	if h == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrExecutorNotWired, code)
	}
	if flight := s.dataFlights[flightKey]; flight != nil {
		asyncWait := boolField(input, "async")
		joinedRunID := flight.runID
		if joinedRunID == 0 {
			joinedRunID = activeDataRunID(ctx, s.store, code, targetDate)
		}
		s.mu.Unlock()
		if asyncWait {
			// The pull in flight owns reporting; its run id is already known here
			// because the row is inserted before the handler starts.
			// A fire-and-forget caller returns at once and lets the owning pull report.
			go func() { _, _ = s.waitDataFlight(ctx, code, targetDate, flight) }()
			return map[string]any{
				"id":        joinedRunID,
				"run_id":    joinedRunID,
				"reused":    true,
				"job_code":  code,
				"run_table": RunTableDatasource,
				"status":    StatusRunning,
			}, nil
		}
		return s.waitDataFlight(ctx, code, targetDate, flight)
	}
	flight := &dataFlight{done: make(chan struct{})}
	s.dataFlights[flightKey] = flight
	s.wg.Add(1)
	s.mu.Unlock()

	// The pull waits for a data slot: at most maxDataConcurrency pulls run at
	// once, which keeps the vendor rate limit and the DuckDB writer lock safe.
	select {
	case s.dataSlots <- 0:
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.dataFlights, flightKey)
		s.mu.Unlock()
		flight.finish(ctx.Err())
		s.wg.Done()
		return nil, ctx.Err()
	}
	releaseDataSlot := func() { <-s.dataSlots }

	runID, err := s.insertDataRun(ctx, jobID, code, targetDate, input, 1)
	if err != nil {
		s.mu.Lock()
		delete(s.dataFlights, flightKey)
		s.mu.Unlock()
		releaseDataSlot()
		flight.finish(err)
		s.wg.Done()
		return nil, err
	}
	EmitTimelineEvent(ctx, s.store, runID, "", "start", 1, 1, "lifecycle", code, StatusRunning, 0, map[string]any{
		"target_date":  targetDate,
		"trigger_kind": stringField(input, "trigger_kind"),
	})
	s.mu.Lock()
	s.running[code+"\x00"+defaultScopeKey(code)] = runID
	s.mu.Unlock()

	done := func(runErr error) {
		s.mu.Lock()
		delete(s.running, code+"\x00"+defaultScopeKey(code))
		delete(s.dataFlights, flightKey)
		s.mu.Unlock()
		// Waiting dependants only need the terminal run id, so the flight is
		// released before the data slot goes back to the pool.
		flight.runID = runID
		flight.finish(runErr)
		releaseDataSlot()
		s.wg.Done()
	}

	resp := func(reused bool, status string) map[string]any {
		return map[string]any{
			"id":          runID,
			"run_id":      runID,
			"reused":      reused,
			"job_code":    code,
			"run_table":   RunTableDatasource,
			"status":      status,
			"target_date": targetDate,
			"attempt":     1,
		}
	}
	if boolField(input, "async") {
		go func() {
			_, _, runErr := s.executeDataRun(context.Background(), h, code, jobID, runID, targetDate, input, 1)
			done(runErr)
		}()
		return resp(false, StatusRunning), nil
	}
	// A sync caller keeps its slot while it waits; a precheck-triggered pull
	// releases its slot as soon as the run starts so waiting on it never
	// deadlocks against the agent run that started it.
	status, resultMD, runErr := s.executeDataRun(ctx, h, code, jobID, runID, targetDate, input, 1)
	done(runErr)
	out := resp(false, status)
	out["result_size"] = len(resultMD)
	if runErr != nil {
		out["error"] = runErr.Error()
		if status == StatusPartial {
			return out, nil
		}
		return out, runErr
	}
	return out, nil
}

// waitDataFlight joins an in-flight datasource pull instead of starting another.
func (s *Scheduler) waitDataFlight(ctx context.Context, code, targetDate string, flight *dataFlight) (map[string]any, error) {
	if !waitOrTimeout(ctx, flight.done, 0) {
		return nil, ctx.Err()
	}
	runID, err := flight.result()
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id":          runID,
		"run_id":      runID,
		"reused":      true,
		"job_code":    code,
		"run_table":   RunTableDatasource,
		"status":      StatusRunning,
		"target_date": targetDate,
	}, nil
}

// result reads the finished flight; done must be closed first.
func (f *dataFlight) result() (int64, error) {
	return f.runID, f.err
}

// insertDataRun writes the data_job_run row. Cron occurrences claim their
// scheduled_for once, mirroring the job_run cron claim.
func (s *Scheduler) insertDataRun(ctx context.Context, jobID int64, code, targetDate string, input map[string]any, attempt int) (int64, error) {
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	triggerKind := stringField(input, "trigger_kind")
	if triggerKind == "" {
		triggerKind = "manual"
	}
	scheduledFor := stringField(input, "scheduled_for")
	agentRunID := int64Field(input, "triggered_by_agent_run_id")
	var agentArg any
	if agentRunID > 0 {
		agentArg = agentRunID
	}
	var runID int64
	err := s.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if triggerKind == "cron" && scheduledFor != "" {
			var prior int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM data_job_run WHERE job_id = ? AND trigger_kind = 'cron' AND julianday(scheduled_for) = julianday(?) LIMIT 1`, jobID, scheduledFor).Scan(&prior)
			if err == nil {
				return errCronAlreadyClaimed
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		next, err := s.store.NextRunID(ctx, RunTableDatasource)
		if err != nil {
			return err
		}
		if next > 0 {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO data_job_run (
					id, job_id, job_code, target_date, trigger_kind, scheduled_for, status, attempt_count,
					triggered_by_agent_run_id, started_at, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, NULLIF(?,''), 'running', ?, ?, ?, ?, ?)
			`, next, jobID, code, targetDate, triggerKind, scheduledFor, attempt, agentArg, nowISO, nowISO, nowISO); err != nil {
				return err
			}
			runID = next
			return nil
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO data_job_run (
				job_id, job_code, target_date, trigger_kind, scheduled_for, status, attempt_count,
				triggered_by_agent_run_id, started_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, NULLIF(?,''), 'running', ?, ?, ?, ?, ?)
		`, jobID, code, targetDate, triggerKind, scheduledFor, attempt, agentArg, nowISO, nowISO, nowISO)
		if err != nil {
			return err
		}
		runID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := s.store.UseRunSequence(ctx, RunTableDatasource); err != nil {
		log.Printf("scheduler clear data run sequence: %v", err)
	}
	return runID, nil
}

func (s *Scheduler) executeDataRun(ctx context.Context, h JobHandler, code string, jobID, runID int64, targetDate string, input map[string]any, attempt int) (string, string, error) {
	execCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stop := context.AfterFunc(s.execution, cancelRun)
	defer stop()
	execInput := cloneRunInput(input)
	execInput["target_date"] = targetDate
	execInput["attempt"] = attempt
	execInput["run_table"] = RunTableDatasource
	started := time.Now()
	resultMD, runErr := callHandler(execCtx, h, runID, execInput)
	elapsedMs := time.Since(started).Milliseconds()
	status, logMsg := classifyRunError(runErr)

	storedMD, _, blobErr := s.store.Blobs.MaybeOffload(resultMD, storage.DefaultOffloadThreshold)
	if blobErr != nil {
		storedMD = resultMD
	}
	finISO := time.Now().UTC().Format(time.RFC3339Nano)
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var terminal sql.Result
	if err := s.store.OLTP.WithTx(finishCtx, func(tx *sql.Tx) error {
		var err error
		terminal, err = tx.ExecContext(finishCtx, `
			UPDATE data_job_run
			   SET status = ?, log = ?, finished_at = ?, updated_at = ?
			 WHERE id = ? AND attempt_count = ? AND status='running'
		`, status, logMsg, finISO, finISO, runID, attempt)
		return requireTerminalOwner(terminal, err)
	}); err != nil {
		return StatusFailed, "", fmt.Errorf("persist data run terminal state: %w", err)
	}
	s.runCommitted(terminal)
	EmitTimelineEvent(finishCtx, s.store, runID, "", "finish", attempt, 999, "lifecycle", code, status, elapsedMs, map[string]any{
		"error":       logMsg,
		"result_size": len(resultMD),
	})
	if onComplete := s.completeHook(code); onComplete != nil {
		onComplete(finishCtx, code, runID, targetDate, status, resultMD, execInput)
	}
	_ = jobID
	return status, storedMD, runErr
}

func IsResearchShadow(scope any) bool {
	return scope == "trend_shadow" || scope == "market_shadow" || scope == "chip_shadow" || scope == "relay_shadow"
}

// Intraday reassessment has a fixed question, unlike a free-form mandate.
// Join by source, never by the parent job alone, even after a restart.
func ExistingReassessment(ctx context.Context, store *storage.Store, source int64, day string) (int64, string, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT id,status,run_snapshot FROM job_run WHERE scope_key='market_shadow' AND formal=0 AND side_effect_policy='none' AND session_phase='intraday' AND trigger_kind='manual' AND target_date=? AND status IN ('success','running','acquiring','committing','prechecking') ORDER BY id`, day)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var status, raw string
		if err := rows.Scan(&id, &status, &raw); err != nil {
			return 0, "", err
		}
		body, err := store.Blobs.Resolve(raw)
		if err != nil {
			return 0, "", err
		}
		var snap struct {
			Source string `json:"source_run"`
		}
		if json.Unmarshal([]byte(body), &snap) != nil || snap.Source == "" {
			return 0, "", errors.New("INVALID_REASSESSMENT_SOURCE")
		}
		if snap.Source == strconv.FormatInt(source, 10) {
			return id, status, nil
		}
	}
	return 0, "", rows.Err()
}

var errTerminalLost = errors.New("run attempt no longer owns terminal transition")

func requireTerminalOwner(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalLost
	}
	return nil
}

func (s *Scheduler) runCommitted(result sql.Result) {
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return
	}
	s.mu.Lock()
	wake := s.onRunCommit
	s.mu.Unlock()
	if wake != nil {
		wake()
	}
}

// completeHook returns the configured completion callback under the lock.
func (s *Scheduler) completeHook(code string) func(ctx context.Context, code string, runID int64, targetDate, status, resultMD string, input map[string]any) {
	if code == ValueResearchJobCode {
		return nil
	} // No conclusion or failure notifications.
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onComplete
}

func cloneRunInput(input map[string]any) map[string]any {
	out := make(map[string]any, len(input)+4)
	for k, v := range input {
		out[k] = v
	}
	return out
}

func classifyRunError(runErr error) (string, string) {
	if runErr == nil {
		return StatusSuccess, ""
	}
	status := StatusFailed
	var partial partialResult
	if errors.As(runErr, &partial) {
		status = StatusPartial
	}
	return status, runErr.Error()
}

// startAgentRun records an agent/ops run in job_run. Agent runs with unmet
// blocking datasource dependencies land as `prechecking`, their pulls are
// triggered automatically with triggered_by_agent_run_id, and the run only
// becomes `running` once every blocking input is ready.
func (s *Scheduler) startAgentRun(ctx context.Context, code string, jobID int64, targetDate string, input map[string]any, retryID int64, attempt int, cronClaimed error) (map[string]any, error) {
	triggerKind := stringField(input, "trigger_kind")
	if triggerKind == "" {
		triggerKind = "manual"
	}
	simulation := boolField(input, "simulation")
	rerun := boolField(input, "rerun")
	forceRefresh := boolField(input, "force_refresh") || rerun
	asyncMode := boolField(input, "async")
	supersedesRunID := int64Field(input, "supersedes_run_id")
	if supersedesRunID <= 0 {
		supersedesRunID = int64Field(input, "source_run_id")
	}
	accountID := int64Field(input, "account_id")
	scopeKey := stringField(input, "scope_key")
	shadow := IsResearchShadow(scopeKey) || IsResearchShadow(input["mode"])
	if shadow && (input["mode"] != scopeKey || !simulation || triggerKind != "manual" || retryID != 0 || forceRefresh || boolField(input, "formal") || stringField(input, "side_effect_policy") != "none" || (scopeKey == "market_shadow" && code != "market_postclose_expectation") || (scopeKey != "market_shadow" && code != "workbench_sector_analysis")) {
		return nil, errors.New("SHADOW_SCOPE_INVALID")
	}
	sectorScheduled := code == "workbench_sector_analysis" && triggerKind == "cron" && stringField(input, "scheduled_for") != ""
	sectorRerun := sectorScheduled && retryID == 0 && supersedesRunID > 0
	if scopeKey == "" {
		scopeKey = defaultScopeKey(code)
	}
	lockKey := code + "\x00" + scopeKey
	if code == ValueResearchJobCode {
		lockKey += "\x00" + targetDate + "\x00" + triggerKind
	}

	// Admission happens while holding the scheduler lock so the active-run table
	// and the agent slot layer move together: two triggers can never observe a
	// free slot before either registers its run.
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	// Join an existing run even when all execution slots are occupied.
	if shadow && scopeKey == "market_shadow" && stringField(input, "session_phase") == "intraday" {
		source, err := strconv.ParseInt(stringField(input, "source_run"), 10, 64)
		if err != nil || source <= 0 {
			s.mu.Unlock()
			return nil, errors.New("INVALID_REASSESSMENT_SOURCE")
		}
		prior, status, err := ExistingReassessment(ctx, s.store, source, targetDate)
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if prior > 0 {
			s.mu.Unlock()
			return map[string]any{"id": prior, "run_id": prior, "reused": true, "job_code": code, "run_table": RunTableAgent, "status": status, "target_date": targetDate}, nil
		}
		if s.running[lockKey] > 0 {
			s.mu.Unlock()
			return nil, errors.New("已有其他大盘影子研究在执行，请稍后再试")
		}
	}
	admitted := s.running[lockKey] == 0
	if admitted {
		if err := s.acquireAgentSlotLocked(ctx, pendingAgentRunID(targetDate, attempt)); err != nil {
			return nil, err
		}
	}
	h, hasHandler := s.handlers[code]
	releaseAdmission := func() {
		if !admitted {
			return
		}
		select {
		case <-s.agentSlots:
		default:
		}
	}
	if activeID := s.running[lockKey]; activeID > 0 {
		releaseAdmission()
		s.mu.Unlock()
		if sectorRerun {
			return nil, ErrSectorRerunUnavailable
		}
		if retryID > 0 && retryID != activeID {
			return nil, ErrRunNotRetryable
		}
		return map[string]any{
			"id":        activeID,
			"run_id":    activeID,
			"reused":    true,
			"job_code":  code,
			"run_table": RunTableAgent,
			"status":    StatusRunning,
		}, nil
	}
	if !hasHandler || h == nil {
		releaseAdmission()
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrExecutorNotWired, code)
	}

	formalInt := 1
	if simulation || (input["formal"] != nil && !boolField(input, "formal")) {
		formalInt = 0
	}
	if retryID == 0 && formalInt == 1 && !forceRefresh && (code == "workbench_memory_cleanup" || boolField(input, "reuse_success")) {
		var prior int64
		lookupErr := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM job_run WHERE job_id=? AND target_date=? AND scope_key=? AND status='success' AND formal=1 ORDER BY id DESC LIMIT 1`, jobID, targetDate, scopeKey).Scan(&prior)
		if lookupErr == nil {
			releaseAdmission()
			s.mu.Unlock()
			return map[string]any{"id": prior, "run_id": prior, "reused": true, "job_code": code, "run_table": RunTableAgent, "status": StatusSuccess, "target_date": targetDate}, nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			releaseAdmission()
			s.mu.Unlock()
			return nil, lookupErr
		}
	}
	phase := stringField(input, "session_phase")
	protocol := stringField(input, "pipeline_protocol")
	policy := stringField(input, "side_effect_policy")
	intraday := stringField(input, "session_phase") == "intraday" || stringField(input, "run_mode") == "realtime"
	// Scheduled occurrences only; a manual or realtime trigger keeps the
	// phase it declares so intraday analysis is not silently reclassified.
	if triggerKind == "cron" {
		defaultPhase, _ := marketEvidencePhase(code)
		if sectorScheduled {
			defaultPhase = "postclose"
		}
		if defaultPhase != "" {
			if phase == "" {
				phase = defaultPhase
			}
			if protocol == "" {
				protocol = EvidenceProtocol
			}
			if policy == "" {
				policy = "full"
			}
		}
	}
	if formalInt == 0 {
		policy = "none"
	}
	forceInt := 0
	if forceRefresh {
		forceInt = 1
	}
	snapBytes, _ := json.Marshal(sanitizeRunInput(input))
	var supersedesArg any
	if supersedesRunID > 0 {
		supersedesArg = supersedesRunID
	}
	var accountArg any
	if accountID > 0 {
		accountArg = accountID
	}

	// Shadow reads only retained data. Legacy precheck may initiate external pulls.
	var gaps []string
	if !shadow {
		gaps = s.checkBlockingDependencies(ctx, code, targetDate, intraday)
	}
	pending := len(gaps) > 0
	initialStatus := StatusRunning
	if pending {
		initialStatus = StatusPrechecking
	}

	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	gate := &agentGate{code: code, release: make(chan struct{})}
	// Persist the run even if the caller gives up waiting (an async trigger whose
	// context ends must not leave a half-written run behind).
	persistCtx := context.WithoutCancel(ctx)
	retryBranch := stringField(input, "retry_branch_id")
	var runID int64
	err := s.store.OLTP.WithTx(context.WithoutCancel(persistCtx), func(tx *sql.Tx) error {
		if retryID > 0 {
			statusCond := "status IN ('failed','partial')"
			replayFlag := 1
			if retryBranch != "" {
				statusCond = "status IN ('failed','partial','success')"
				replayFlag = 0
			}
			res, err := tx.ExecContext(persistCtx, `UPDATE job_run SET status=?,attempt_count=?,retry_requested_attempt=?,started_at=?,finished_at=NULL,next_retry_at=NULL,log=NULL,evidence_replay_only=?,pipeline_protocol=?,side_effect_policy='none',session_phase=NULLIF(?,'') WHERE id=? AND job_id=? AND `+statusCond+` AND attempt_count=?`, initialStatus, attempt, attempt, nowISO, replayFlag, protocol, phase, retryID, jobID, attempt-1)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrRunNotRetryable
			}
			if retryBranch != "" {
				if _, err := tx.ExecContext(persistCtx, `UPDATE task_submission
					SET schema_version = ?
					WHERE run_id = ? AND task_code = 'workbench_sector_analysis' AND branch_id = ?
					  AND schema_version = 'v1'
					  AND stage IN ('sector_boards', 'sector_candidates', 'sector_shortlist', 'sector_complete')`,
					fmt.Sprintf("superseded.v1.a%d", attempt-1), retryID, retryBranch); err != nil {
					return err
				}
			}
			runID = retryID
			return nil
		}
		scheduledFor := stringField(input, "scheduled_for")
		// Never carry a queued check into another session or a cron past its minute.
		if code == ValueResearchJobCode && triggerKind == "cron" {
			if scheduledFor != s.now().UTC().Truncate(time.Minute).Format(time.RFC3339) {
				return ErrValuePlanUnavailable
			}
			var claimed bool
			if err := tx.QueryRowContext(persistCtx, `SELECT EXISTS(SELECT 1 FROM job_run WHERE job_id=? AND target_date=? AND formal=1)`, jobID, targetDate).Scan(&claimed); err != nil {
				return err
			}
			if claimed {
				return cronClaimed
			}
		}
		if sectorRerun {
			now := time.Now().In(s.loc)
			sourceID, original, err := SectorRerunSource(persistCtx, tx, now)
			if err != nil {
				return err
			}
			if sourceID != supersedesRunID || original != scheduledFor || targetDate != now.Format(time.DateOnly) {
				return ErrSectorRerunUnavailable
			}
		} else if triggerKind == "cron" && scheduledFor != "" {
			var prior int64
			err := tx.QueryRowContext(persistCtx, `SELECT id FROM job_run WHERE job_id=? AND trigger_kind='cron' AND julianday(scheduled_for)=julianday(?) LIMIT 1`, jobID, scheduledFor).Scan(&prior)
			if err == nil {
				return cronClaimed
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		next, err := s.store.NextRunID(persistCtx, RunTableAgent)
		if err != nil {
			return err
		}
		columns := `job_id, target_date, trigger_kind, scheduled_for, status, attempt_count,
				started_at, created_at, analysis_at, scope_key,
				run_snapshot, formal, force_refresh, supersedes_run_id, account_id, session_phase, pipeline_protocol, side_effect_policy`
		args := []any{jobID, targetDate, triggerKind, scheduledFor, initialStatus, nowISO, nowISO, nowISO, scopeKey,
			string(snapBytes), formalInt, forceInt, supersedesArg, accountArg, phase, protocol, policy}
		placeholders := `?, ?, ?, NULLIF(?,''), ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?,''), NULLIF(?,''), NULLIF(?,'')`
		if next > 0 {
			res, err := tx.ExecContext(persistCtx, `INSERT INTO job_run (id, `+columns+`) VALUES (?, `+placeholders+`)`,
				append([]any{next}, args...)...)
			if err != nil {
				return err
			}
			_ = res
			runID = next
			return nil
		}
		res, err := tx.ExecContext(persistCtx, `INSERT INTO job_run (`+columns+`) VALUES (`+placeholders+`)`, args...)
		if err != nil {
			return err
		}
		runID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		releaseAdmission()
		s.mu.Unlock()
		return nil, err
	}
	if err := s.store.UseRunSequence(persistCtx, RunTableAgent); err != nil {
		log.Printf("scheduler clear agent run sequence: %v", err)
	}
	gate.runID = runID
	s.running[lockKey] = runID
	s.wg.Add(1)
	// Adopt the slot taken at admission: if the run row committed under another
	// id (a pending #1 restart), re-key the slot owner map so the run is still
	// the one holding it.
	// The admission token is provisional; the run id is what releases it later.
	s.mu.Unlock()

	EmitTimelineEvent(ctx, s.store, runID, "", "start", attempt, 1, "lifecycle", code, initialStatus, 0, map[string]any{
		"target_date":   targetDate,
		"trigger_kind":  triggerKind,
		"simulation":    simulation,
		"rerun":         rerun,
		"run_mode":      stringField(input, "run_mode"),
		"precheck_gaps": gaps,
	})

	execInput := cloneRunInput(input)
	execInput["target_date"] = targetDate
	execInput["trigger_kind"] = triggerKind
	execInput["simulation"] = simulation
	execInput["formal"] = formalInt == 1
	execInput["side_effect_policy"] = policy
	execInput["pipeline_protocol"] = protocol
	execInput["session_phase"] = phase
	execInput["scope_key"] = scopeKey
	execInput["attempt"] = attempt
	execInput["force_refresh"] = forceRefresh
	execInput["run_table"] = RunTableAgent

	finish := func(runErr error) {
		s.mu.Lock()
		delete(s.running, lockKey)
		if !gate.isReleased() {
			close(gate.release)
		}
		s.mu.Unlock()
		// The admission slot goes back at the very end of the run, after the
		// precheck phase released its own hold. Nothing below may touch the
		// agent layer again, so a single release keeps the count exact.
		<-s.agentSlots
		s.wg.Done()
		_ = runErr
	}

	resp := func(status string, reused bool) map[string]any {
		out := map[string]any{
			"id":          runID,
			"run_id":      runID,
			"reused":      reused,
			"job_code":    code,
			"run_table":   RunTableAgent,
			"status":      status,
			"target_date": targetDate,
			"attempt":     attempt,
		}
		if retryBranch != "" {
			out["branch_id"] = retryBranch
		}
		return out
	}

	if pending && retryID == 0 {
		if asyncMode {
			go func() {
				status, _, runErr := s.precheckAndExecute(context.Background(), h, code, jobID, runID, targetDate, gaps, execInput, attempt)
				finish(runErr)
				_ = status
			}()
			return resp(StatusPrechecking, false), nil
		}
		// A synchronous trigger only waits a short grace period: the run row is
		// already persisted as prechecking, and the trigger returns so callers
		// never block on a data pull. Run precheckAndExecute once in the
		// background so the grace timer never cancels precheckCtx and falsely
		// marks the run failed before handing it off.
		type precheckOutcome struct {
			status string
			err    error
		}
		done := make(chan precheckOutcome, 1)
		go func() {
			status, _, runErr := s.precheckAndExecute(context.Background(), h, code, jobID, runID, targetDate, gaps, execInput, attempt)
			finish(runErr)
			done <- precheckOutcome{status: status, err: runErr}
		}()
		grace := syncPrecheckGrace
		if timeout := s.PrecheckTimeout(); timeout > 0 && timeout/2 < grace {
			grace = timeout / 2
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case res := <-done:
			out := resp(res.status, false)
			if res.err != nil {
				out["error"] = res.err.Error()
				if res.status == StatusPartial || res.status == StatusPrechecking {
					return out, nil
				}
				return out, res.err
			}
			return out, nil
		case <-timer.C:
			return resp(StatusPrechecking, false), nil
		case <-ctx.Done():
			return resp(StatusPrechecking, false), nil
		}
	}

	execute := func(execCtx context.Context) (string, string, error) {
		return s.executeAgentRun(execCtx, h, code, jobID, runID, targetDate, execInput, attempt)
	}
	if asyncMode {
		go func() {
			_, _, runErr := execute(context.Background())
			finish(runErr)
		}()
		return resp(StatusRunning, false), nil
	}
	status, _, runErr := execute(ctx)
	finish(runErr)
	out := resp(status, false)
	if runErr != nil {
		out["error"] = runErr.Error()
		if status == StatusPartial {
			return out, nil
		}
		return out, runErr
	}
	return out, nil
}

// activeDataRunID returns the in-flight datasource run id for code + date.
func activeDataRunID(ctx context.Context, store *storage.Store, code, targetDate string) int64 {
	var id int64
	_ = store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM data_job_run WHERE job_code = ? AND target_date = ? AND status = 'running' ORDER BY id DESC LIMIT 1`, code, targetDate).Scan(&id)
	return id
}

func (g *agentGate) isReleased() bool {
	select {
	case <-g.release:
		return true
	default:
		return false
	}
}

func (s *Scheduler) executeAgentRun(ctx context.Context, h JobHandler, code string, jobID, runID int64, targetDate string, execInput map[string]any, attempt int) (string, string, error) {
	shadow := IsResearchShadow(execInput["scope_key"]) || IsResearchShadow(execInput["mode"])
	execCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stop := context.AfterFunc(s.execution, cancelRun)
	defer stop()
	// The run already holds an agent slot from admission; finish() releases it
	// once the whole run (precheck included) is over.

	started := time.Now()
	resultMD, runErr := callHandler(execCtx, h, runID, execInput)
	elapsedMs := time.Since(started).Milliseconds()
	status, logMsg := classifyRunError(runErr)
	if execCtx.Err() != nil && runErr != nil {
		logMsg = execCtx.Err().Error()
	}

	storedMD, _, blobErr := s.store.Blobs.MaybeOffload(resultMD, storage.DefaultOffloadThreshold)
	if blobErr != nil {
		storedMD = resultMD
	}
	finISO := time.Now().UTC().Format(time.RFC3339Nano)
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var terminal sql.Result
	if err := s.store.OLTP.WithTx(finishCtx, func(tx *sql.Tx) error {
		var err error
		if terminal, err = tx.ExecContext(finishCtx, `
			UPDATE job_run SET status = ?, result_md = CASE WHEN ? != '' THEN ? ELSE result_md END, log = ?, finished_at = ? WHERE id = ? AND attempt_count = ? AND status IN ('running','acquiring','committing')
		`, status, storedMD, storedMD, logMsg, finISO, runID, attempt); err != nil {
			return err
		}
		if err := requireTerminalOwner(terminal, nil); err != nil {
			return err
		}
		if !shadow && (status == StatusSuccess || status == StatusPartial) && strings.TrimSpace(resultMD) != "" {
			sum := sha256.Sum256([]byte(resultMD))
			var accountArg any
			if account := int64Field(execInput, "account_id"); account > 0 {
				accountArg = account
			}
			_, err = tx.ExecContext(finishCtx, `
				INSERT INTO job_run_output (job_id, run_id, output_type, target_date, markdown, sha256, status, source, created_at, account_id)
				VALUES (?, ?, 'markdown', ?, ?, ?, 'ready', 'go-scheduler', ?, ?)
			`, jobID, runID, targetDate, storedMD, hex.EncodeToString(sum[:]), finISO, accountArg)
			return err
		}
		return nil
	}); err != nil {
		return StatusFailed, "", fmt.Errorf("persist run terminal state: %w", err)
	}
	s.runCommitted(terminal)
	EmitTimelineEvent(finishCtx, s.store, runID, "", "finish", attempt, 999, "lifecycle", code, status, elapsedMs, map[string]any{
		"error":       logMsg,
		"result_size": len(resultMD),
	})
	if onComplete := s.completeHook(code); !shadow && onComplete != nil {
		onComplete(finishCtx, code, runID, targetDate, status, resultMD, execInput)
	}
	return status, storedMD, runErr
}

func callHandler(ctx context.Context, h JobHandler, id int64, input map[string]any) (md string, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("job executor panicked")
		}
	}()
	return h(ctx, id, input)
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func boolField(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true") || x == "1"
	default:
		return false
	}
}

func int64Field(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func isYMD(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func sanitizeRunInput(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "key") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "password") || strings.Contains(lower, "token") {
			continue
		}
		out[k] = v
	}
	return out
}
