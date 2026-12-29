package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"hi-stock/backend/internal/api/market"
	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/executor"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == research.WorkerArg {
		research.Worker(os.Stdin, os.Stdout)
		return
	}
	defaultAddr := defaultListenAddr()
	defaultStatic := envOrDefault("WEB_STATIC_DIR", envOrDefault("HISTOCK_STATIC_DIR", resolveDefaultDir("public/app", "backend/public/app")))
	defaultData := envOrDefault("HISTOCK_DATA_DIR", resolveDefaultDir("data", "backend/data"))

	addr := flag.String("addr", defaultAddr, "HTTP listen address (must be loopback 127.0.0.1)")
	dataDir := flag.String("data", defaultData, "directory containing market.duckdb, oltp.db, and blobs/")
	staticDir := flag.String("static", defaultStatic, "built Vue 3 SPA static directory")
	enableCron := flag.Bool("cron", envBool("WORKBENCH_SCHEDULER", true), "enable background cron scheduler")
	checkOnly := flag.Bool("check", false, "run storage and static asset preflight check and exit")
	initOnly := flag.Bool("init-empty", false, "initialize an absent or empty data directory without starting the service")
	resetTasks := flag.Bool("reset-tasks", false, "clear task run records (job_run, data_job_run, outputs, timeline, readiness, submissions) and restart run numbering at #1, then exit")
	flag.Parse()

	allowContainerBind := envBool("HISTOCK_ALLOW_CONTAINER_BIND", false)
	if !allowContainerBind && !strings.HasPrefix(*addr, "127.0.0.1:") && !strings.HasPrefix(*addr, "localhost:") && !strings.HasPrefix(*addr, "[::1]:") {
		log.Fatalf("refusing to bind non-loopback address %q (hard security constraint: must bind 127.0.0.1)", *addr)
	}

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		log.Fatalf("resolve data dir: %v", err)
	}
	absStatic, _ := filepath.Abs(*staticDir)
	if *initOnly {
		if *checkOnly || *resetTasks {
			log.Fatal("-init-empty must be used alone")
		}
		if err := initEmpty(absData); err != nil {
			log.Fatal(err)
		}
		return
	}

	if *checkOnly {
		if err := runPreflightCheck(absData, absStatic); err != nil {
			log.Fatalf("preflight failed: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	t0 := time.Now()
	store, err := storage.Open(ctx, absData)
	if err != nil {
		log.Fatalf("open dual-engine storage at %s: %v", absData, err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Printf("close storage error: %v", err)
		}
	}()

	if *resetTasks {
		if err := runResetTasks(ctx, absData); err != nil {
			log.Fatalf("reset task runs failed: %v", err)
		}
		return
	}

	sched := scheduler.New(store)
	defer sched.Stop()

	triggerFn := func(ctx context.Context, code string, input map[string]any) (any, error) {
		return sched.Trigger(ctx, code, input)
	}

	mux := http.NewServeMux()
	market.Register(mux, store)
	mux.HandleFunc("POST /api/settings/messages/feishu/digest", executor.FeishuDigestHandler(store))
	watch := executor.NewWatchExecutors(store, sched)
	wb := workbench.Register(mux, store, executor.WorkbenchTrigger(sched, watch))
	wb.CronEnabled = enableCron
	var refresh sync.WaitGroup
	defer refresh.Wait()
	wb.OnStockAdded = func(code string) {
		refresh.Go(func() {
			executor.RefreshAddedStocks(ctx, store, []string{code})
		})
	}
	tasks := executor.NewAgentTasks(store)
	defer tasks.Close()
	opsAPI := ops.Register(mux, store, ops.Hooks{
		RunAgentTask:   tasks.Run,
		RetryAgentTask: tasks.Retry,
		TriggerJob: func(ctx context.Context, code string, input map[string]any) (any, error) {
			input["async"] = true
			return triggerFn(ctx, code, input)
		},
		HasHandler: sched.HasHandler,
		CheckDeps: func(ctx context.Context, code, day string) (bool, []string, []string) {
			ready, gaps := sched.CheckDependencies(ctx, code, day)
			return ready, sched.DependenciesFor(code), gaps
		},
		SnapshotDir: filepath.Join(absData, "snapshots"),
	})
	sched.Register("data_market_catalog", executor.NewMarketCatalogHandler(store))
	sched.Register("data_board_membership", executor.NewBoardMembershipHandler(store))
	sched.Register("workbench_collect_daily", executor.NewDailyCollectionHandler(store))
	sched.Register("data_market_funds", executor.NewMarketFundsHandler(store))
	sched.Register("data_market_structure", executor.NewMarketStructureHandler(store))
	sched.Register("data_futures_daily", executor.NewFuturesDailyHandler(store))
	sched.Register("workbench_indicators_refresh", executor.IndicatorsRefresh(store))
	sched.Register("data_full_indicators", executor.FullIndicators(store))
	sched.Register("data_value_candidate", executor.NewValueCandidateHandler(store))
	sched.Register("ops_private_backup", executor.PrivateBackup(opsAPI.ExportVerifiedSnapshot))
	sched.Register("workbench_memory_cleanup", executor.MemoryCleanup(store))
	// All admitted scheduler routes share the frozen-attempt meter, including
	// AgentTasks/daemon and dynamically registered realtime handlers below.
	sched.WrapHandler(func(handler scheduler.JobHandler) scheduler.JobHandler {
		return executor.RunUsage(store, handler)
	})
	sched.Register("workbench_sector_analysis", executor.WithTrendShadow(store, executor.NewSectorAnalysisHandler(store), opsAPI.ShadowAdmission))
	sched.Register(scheduler.ValueResearchJobCode, executor.NewValueResearchHandler(store))
	if err := scheduler.EnsureEntryCheck(ctx, store); err != nil {
		log.Fatalf("买点检查任务初始化失败: %v", err)
	}
	sched.Register(scheduler.EntryCheckJobCode, executor.NewEntryCheckHandler(store))
	sched.Register("workbench_pool_review", executor.NewPoolReviewHandler(store))
	sched.Register("workbench_watch_daily", watch.Daily)
	sched.Register("workbench_watch_research", watch.Research)
	sched.Register("workbench_experience_distill", executor.ExperienceDistill(store))
	if err := executor.RegisterManualResearch(ctx, store, sched); err != nil {
		log.Fatalf("manual research: %v", err)
	}

	// 主题研究：2 个内置 Agent 与 6 条任务定义都在每次启动时幂等补齐，
	// 汇总邮件复用系统已配置的 SMTP 与默认收件人。
	if err := executor.EnsureTopicJobDefinitions(ctx, store); err != nil {
		log.Printf("seed topic job definitions failed: %v", err)
	}
	llm.TopicDigestMailer = scheduler.SendTopicDigestEmail
	sched.Register(executor.TopicNonferrousJobCode, executor.NewTopicResearchHandler(store))
	sched.Register(executor.TopicSteelJobCode, executor.NewTopicResearchHandler(store))
	sched.Register(executor.TopicPVJobCode, executor.NewTopicResearchHandler(store))
	sched.Register(executor.TopicLivestockJobCode, executor.NewTopicResearchHandler(store))
	sched.Register(executor.TopicElectronicsJobCode, executor.NewTopicResearchHandler(store))
	sched.Register(executor.TopicDailyDigestJobCode, executor.NewTopicDigestHandler(store))
	// The 经验提炼 form needs an enabled definition row before it can feed a
	// viewpoint; seed it on every boot so both an empty库 and an existing
	// oltp.db upgrade get it without a manual "register tasks" click.
	if err := executor.EnsureJobDefinitions(ctx, store, executor.ExperienceDistillSeed(), executor.JobSeed{
		Code: scheduler.ValueResearchJobCode, Name: "价值研究", JobType: "analysis", Category: "value", TriggerMode: "scheduled",
		Config: map[string]any{"category": "value"},
	}); err != nil {
		log.Printf("seed job definitions failed: %v", err)
	}
	marketHandlers := executor.NewMarketAnalysisHandlers(store)
	for code, handler := range marketHandlers {
		if code == "market_postclose_expectation" {
			handler = executor.WithMarketShadow(store, handler, opsAPI.ShadowAdmission)
		}
		sched.Register(code, handler)
	}
	// Realtime tasks share the scheduled pipelines: the wrapped handler only
	// changes the data mode (run_mode=realtime) and never publishes formally.
	registerRealtimeHandlers(sched, marketHandlers, executor.NewSectorAnalysisHandler(store))
	if os.Getenv("HISTOCK_DISABLE_OBSERVE") != "1" {
		observer := research.StartObserver(ctx, store)
		sched.SetOnRunCommitted(observer.Wake)
		defer observer.Stop()
	}
	sched.SetOnComplete(func(ctx context.Context, code string, runID int64, day, status, _ string, input map[string]any) {
		if scheduler.IsResearchShadow(input["scope_key"]) {
			return
		}
		executor.NotifyPublishedConclusion(ctx, store, code, runID, day, status)
		if err := executor.NotifyScheduledIssue(ctx, store, code, runID, day, status, input); err != nil {
			log.Printf("notification enqueue failed for run %d", runID)
		}
		// Barrier 汇合：主题任务终态后检查当日 5 个主题是否全部到达，全部到达
		// 且当日尚未汇总时提前触发 topic_daily_digest。
		sched.OnTopicRunComplete(ctx, code, runID, day, status)
	})
	if *enableCron {
		sched.Start(ctx)
		notifications := scheduler.NewNotificationWorker(store)
		notifications.Start(ctx)
		defer notifications.Stop()
	}

	if absStatic != "" {
		if _, err := os.Stat(filepath.Join(absStatic, "index.html")); err == nil {
			mux.Handle("/", httpserver.NewSPAHandler(absStatic))
			log.Printf("SPA static assets mounted from %s", absStatic)
		} else {
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					httpserver.WriteError(w, httpserver.NotFound("未找到接口："+r.URL.Path))
					return
				}
				http.NotFound(w, r)
			})
		}
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           requestLogger(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("hi-stock Go server ready on http://%s (data=%s, boot=%dms, cron=%v)",
		*addr, absData, time.Since(t0).Milliseconds(), *enableCron)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen error: %v", err)
	}
	fmt.Println("hi-stock Go server stopped cleanly.")
}

// registerRealtimeHandlers wires the manual-only realtime tasks onto the
// existing analysis pipelines.
func registerRealtimeHandlers(sched *scheduler.Scheduler, marketHandlers map[string]scheduler.JobHandler, sector scheduler.JobHandler) {
	realtimeInput := func(input map[string]any) map[string]any {
		out := make(map[string]any, len(input)+3)
		for k, v := range input {
			out[k] = v
		}
		out["run_mode"] = "realtime"
		out["formal"] = false
		out["session_phase"] = "intraday"
		return out
	}
	if market, ok := marketHandlers["market_postclose_expectation"]; ok && market != nil {
		sched.Register("realtime_market_analysis", func(ctx context.Context, runID int64, input map[string]any) (string, error) {
			return market(ctx, runID, realtimeInput(input))
		})
	}
	if sector != nil {
		sched.Register("realtime_sector_analysis", func(ctx context.Context, runID int64, input map[string]any) (string, error) {
			return sector(ctx, runID, realtimeInput(input))
		})
	}
}

func runResetTasks(ctx context.Context, absData string) error {
	store, err := storage.Open(ctx, absData)
	if err != nil {
		return fmt.Errorf("open dual-engine storage at %s: %w", absData, err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			log.Printf("close storage error: %v", closeErr)
		}
	}()
	// Release the DuckDB single-writer lock right away: the reset only needs SQLite.
	if store.OLAP != nil {
		_ = store.OLAP.Close()
		store.OLAP = nil
	}
	cleared, err := store.ResetTaskRuns(ctx)
	if err != nil {
		return err
	}
	out := map[string]any{
		"ok":               true,
		"data_dir":         absData,
		"cleared":          cleared,
		"sequence_restart": storage.TaskRunSequenceTables,
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func initEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("数据目录非空，拒绝初始化，请检查路径及原库完整性：%s", dir)
	}
	s, err := storage.Open(context.Background(), dir)
	if err != nil {
		return err
	}
	return s.Close()
}

func runPreflightCheck(absData, absStatic string) error {
	for _, rel := range []string{"oltp.db", "market.duckdb"} {
		st, err := os.Stat(filepath.Join(absData, rel))
		if err != nil {
			return fmt.Errorf("missing storage file %s: %w", rel, err)
		}
		if st.Size() == 0 {
			return fmt.Errorf("storage file %s is empty", rel)
		}
	}
	if absStatic != "" {
		if _, err := os.Stat(filepath.Join(absStatic, "index.html")); err != nil {
			return fmt.Errorf("missing frontend index.html in %s: %w", absStatic, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Verify SQLite read-only without mutating WAL or contending with a live DuckDB writer lock.
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", filepath.Join(absData, "oltp.db"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open oltp.db: %w", err)
	}
	defer db.Close()
	var taskCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM job_definition").Scan(&taskCount); err != nil {
		return fmt.Errorf("verify job_definition table: %w", err)
	}
	out := map[string]any{
		"ok":               true,
		"isolated_compute": research.ProbeWorker(ctx) == nil,
		"data_dir":         absData,
		"static_dir":       absStatic,
		"jobs":             taskCount,
	}
	enc := json.NewEncoder(os.Stdout)
	return enc.Encode(out)
}

func defaultListenAddr() string {
	if v := strings.TrimSpace(os.Getenv("HOST_ADDR")); v != "" {
		return v
	}
	host := envOrDefault("SERVER_HOST", "127.0.0.1")
	port := envOrDefault("PORT", "8899")
	return host + ":" + port
}

func resolveDefaultDir(candidates ...string) string {
	for _, dir := range candidates {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		return fallback
	}
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}
