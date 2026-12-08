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
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"hi-stock/backend/internal/api/market"
	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func main() {
	defaultAddr := defaultListenAddr()
	defaultStatic := envOrDefault("WEB_STATIC_DIR", envOrDefault("HISTOCK_STATIC_DIR", resolveDefaultDir("public/app", "backend/public/app")))
	defaultData := envOrDefault("HISTOCK_DATA_DIR", resolveDefaultDir("data", "backend/data"))

	addr := flag.String("addr", defaultAddr, "HTTP listen address (must be loopback 127.0.0.1)")
	dataDir := flag.String("data", defaultData, "directory containing market.duckdb, oltp.db, and blobs/")
	staticDir := flag.String("static", defaultStatic, "built Vue 3 SPA static directory")
	enableCron := flag.Bool("cron", envBool("WORKBENCH_SCHEDULER", true), "enable background cron scheduler")
	checkOnly := flag.Bool("check", false, "run storage and static asset preflight check and exit")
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

	sched := scheduler.New(store)
	if *enableCron {
		sched.Start(ctx)
		defer sched.Stop()
	}

	triggerFn := func(ctx context.Context, code string, input map[string]any) (any, error) {
		return sched.Trigger(ctx, code, input)
	}

	mux := http.NewServeMux()
	market.Register(mux, store)
	workbench.Register(mux, store, triggerFn)
	ops.Register(mux, store, ops.Hooks{
		TriggerJob:  triggerFn,
		SnapshotDir: filepath.Join(absData, "snapshots"),
	})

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
		"ok":         true,
		"data_dir":   absData,
		"static_dir": absStatic,
		"jobs":       taskCount,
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
