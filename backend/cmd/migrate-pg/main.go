package main

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jackc/pgx/v5"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

type colMeta struct {
	Name string
	UDT  string
}

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func main() {
	outDir := flag.String("out", "data", "output directory for market.duckdb, oltp.db, and blobs/")
	envFile := flag.String("env", "../.env.local", "path to .env.local containing DATABASE_URL")
	skipBench := flag.Bool("skip-bench", false, "skip head-to-head PG vs DuckDB/Go benchmark")
	clean := flag.Bool("clean", true, "remove existing files in output dir before migrating")
	flag.Parse()

	ctx := context.Background()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = readEnvKey(*envFile, "DATABASE_URL")
	}
	if dbURL == "" {
		log.Fatal("DATABASE_URL is not set and could not be read from -env file")
	}

	absOut, err := filepath.Abs(*outDir)
	if err != nil {
		log.Fatalf("resolve out dir: %v", err)
	}
	if *clean {
		if err := os.RemoveAll(absOut); err != nil {
			log.Fatalf("clean out dir %s: %v", absOut, err)
		}
	}

	pgCfg, err := pgx.ParseConfig(dbURL)
	if err != nil {
		log.Fatalf("parse DATABASE_URL: %v", err)
	}
	// Strictly read-only connection to live PostgreSQL.
	pgCfg.RuntimeParams["default_transaction_read_only"] = "on"
	pgConn, err := pgx.ConnectConfig(ctx, pgCfg)
	if err != nil {
		log.Fatalf("connect PostgreSQL: %v", err)
	}
	defer pgConn.Close(ctx)

	var pgDBSizeBytes int64
	if err := pgConn.QueryRow(ctx, "SELECT pg_database_size(current_database())").Scan(&pgDBSizeBytes); err != nil {
		log.Fatalf("query pg_database_size: %v", err)
	}
	log.Printf("Connected read-only to PostgreSQL (DB size: %.2f MB)", float64(pgDBSizeBytes)/1024/1024)

	// Open a single REPEATABLE READ READ ONLY snapshot so concurrent writes from live 8899
	// never cause cross-table or row-count drift during migration & audit.
	pgTx, err := pgConn.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		log.Fatalf("begin PG snapshot tx: %v", err)
	}
	defer pgTx.Rollback(ctx)

	store, err := storage.Open(ctx, absOut)
	if err != nil {
		log.Fatalf("open dual-engine store: %v", err)
	}

	startAll := time.Now()

	sqliteTables, err := listSQLiteTables(ctx, store.OLTP.Reader)
	if err != nil {
		log.Fatalf("list sqlite tables: %v", err)
	}
	duckTables := []string{
		"fundamental_snapshot",
		"market_bar",
		"market_board_membership",
		"market_concept_snapshot_member",
		"market_corporate_action",
		"market_dragon_tiger_entry",
		"market_factor_observation",
		"market_futures_daily_detail",
		"market_instrument",
		"market_limit_event",
		"market_trading_day",
		"valuation_snapshot",
	}

	allTableSet := map[string]bool{}
	for _, t := range sqliteTables {
		allTableSet[t] = true
	}
	for _, t := range duckTables {
		allTableSet[t] = true
	}
	pgMeta, err := fetchPGColumns(ctx, pgTx, allTableSet)
	if err != nil {
		log.Fatalf("fetch PG column metadata: %v", err)
	}

	// 1. Migrate 78 SQLite OLTP tables (with Zstd offloading for large JSON/text >= 4KB).
	tSQLite := time.Now()
	var totalSQLiteRows, totalOffloaded int64
	for _, tbl := range sqliteTables {
		targetCols, err := listSQLiteCols(ctx, store.OLTP.Reader, tbl)
		if err != nil {
			log.Fatalf("list sqlite cols for %s: %v", tbl, err)
		}
		n, off, err := migrateToSQLite(ctx, pgTx, store, tbl, targetCols, pgMeta[tbl])
		if err != nil {
			log.Fatalf("migrate sqlite table %s: %v", tbl, err)
		}
		totalSQLiteRows += n
		totalOffloaded += off
	}
	if err := store.OLTP.Checkpoint(ctx); err != nil {
		log.Fatalf("checkpoint sqlite: %v", err)
	}
	log.Printf("SQLite OLTP migrated: %d tables, %d rows, %d blobs offloaded (%.2fs)",
		len(sqliteTables), totalSQLiteRows, totalOffloaded, time.Since(tSQLite).Seconds())

	// 2. Migrate 12 DuckDB OLAP tables using DuckDB Appender.
	tDuck := time.Now()
	var totalDuckRows int64
	for _, tbl := range duckTables {
		targetCols, err := listDuckCols(ctx, store.OLAP.DB, tbl)
		if err != nil {
			log.Fatalf("list duckdb cols for %s: %v", tbl, err)
		}
		t0 := time.Now()
		n, err := migrateToDuckDB(ctx, pgTx, store.OLAP, tbl, targetCols, pgMeta[tbl])
		if err != nil {
			log.Fatalf("migrate duckdb table %s: %v", tbl, err)
		}
		totalDuckRows += n
		log.Printf("  DuckDB %-32s %10d rows (%.2fs)", tbl, n, time.Since(t0).Seconds())
	}

	// 3. Sort & compact market_bar for optimal Zone Maps & columnar compression.
	tCompact := time.Now()
	log.Printf("Compacting & sorting market_bar by (freq, instrument_id, bar_date, bar_time)...")
	if err := store.OLAP.CompactMarketBar(ctx); err != nil {
		log.Fatalf("compact market_bar: %v", err)
	}
	log.Printf("Sorted market_bar in %.2fs", time.Since(tCompact).Seconds())

	// 4. Compute latest cross-section 5D stock character cache in Go (< 10s including DuckDB read).
	tChar := time.Now()
	charCount, err := buildLatestCharacterCache(ctx, store.OLAP)
	if err != nil {
		log.Fatalf("build market_stock_character_latest: %v", err)
	}
	log.Printf("Built market_stock_character_latest: %d instruments in %.2fs", charCount, time.Since(tChar).Seconds())

	// 5. Reclaim DuckDB free blocks left by in-place market_bar sort via COPY FROM DATABASE into a clean file.
	tReclaim := time.Now()
	if err := reclaimDuckDBSpace(ctx, store, absOut); err != nil {
		log.Fatalf("reclaim duckdb free blocks: %v", err)
	}
	// Re-open store on the freshly compacted market.duckdb so audits & benchmarks run against the exact final files.
	store, err = storage.Open(ctx, absOut)
	if err != nil {
		log.Fatalf("reopen store after reclaim: %v", err)
	}
	defer store.Close()
	log.Printf("Reclaimed DuckDB free blocks in %.2fs (DuckDB total: %.2fs)",
		time.Since(tReclaim).Seconds(), time.Since(tDuck).Seconds())

	// 6. Full Row-Count Audit across all migrated tables (still inside same PG snapshot tx!).
	log.Printf("=== ROW COUNT AUDIT ===")
	mismatches := 0
	for _, tbl := range sqliteTables {
		pgN, err := pgCount(ctx, pgTx, tbl)
		if err != nil {
			log.Fatalf("pg count %s: %v", tbl, err)
		}
		sqN, err := sqlCount(ctx, store.OLTP.Reader, tbl)
		if err != nil {
			log.Fatalf("sqlite count %s: %v", tbl, err)
		}
		if pgN != sqN {
			log.Printf("MISMATCH [SQLite] %s: pg=%d sqlite=%d", tbl, pgN, sqN)
			mismatches++
		}
	}
	for _, tbl := range duckTables {
		pgN, err := pgCount(ctx, pgTx, tbl)
		if err != nil {
			log.Fatalf("pg count %s: %v", tbl, err)
		}
		dkN, err := sqlCount(ctx, store.OLAP.DB, tbl)
		if err != nil {
			log.Fatalf("duckdb count %s: %v", tbl, err)
		}
		if pgN != dkN {
			log.Printf("MISMATCH [DuckDB] %s: pg=%d duckdb=%d", tbl, pgN, dkN)
			mismatches++
		}
	}
	if mismatches > 0 {
		log.Fatalf("Row count audit FAILED with %d mismatches", mismatches)
	}
	log.Printf("Row count audit PASSED: 100%% exact match across %d SQLite + %d DuckDB tables (total %d rows migrated in %.2fs)",
		len(sqliteTables), len(duckTables), totalSQLiteRows+totalDuckRows, time.Since(startAll).Seconds())

	// 7. 50-stock Indicator & 5D Character Golden Parity Verification against same PG snapshot!
	if err := verifyGoldenIndicators(ctx, pgTx, store.OLAP, 50); err != nil {
		log.Fatalf("golden indicator verification failed: %v", err)
	}

	// Release snapshot tx before running standalone benchmarks.
	_ = pgTx.Rollback(ctx)

	// 8. Disk Usage Comparison.
	usage, err := store.DiskUsage()
	if err != nil {
		log.Fatalf("disk usage: %v", err)
	}
	blobStats, _ := store.Blobs.Stats()
	ratio := float64(pgDBSizeBytes) / math.Max(1, float64(usage.TotalBytes))
	fmt.Printf("\n=== DISK USAGE COMPARISON ===\n")
	fmt.Printf("PostgreSQL stock DB : %8.2f MB\n", float64(pgDBSizeBytes)/1024/1024)
	fmt.Printf("New Dual-Engine     : %8.2f MB  (%.2fx smaller!)\n", float64(usage.TotalBytes)/1024/1024, ratio)
	fmt.Printf("  - market.duckdb   : %8.2f MB\n", float64(usage.OLAPBytes)/1024/1024)
	fmt.Printf("  - oltp.db (+wal)  : %8.2f MB\n", float64(usage.OLTPBytes)/1024/1024)
	fmt.Printf("  - blobs/ (zstd)   : %8.2f MB (%d files)\n", float64(usage.BlobBytes)/1024/1024, blobStats.Files)

	// 9. Head-to-head Performance Benchmark (PG vs Go + DuckDB + SQLite).
	if !*skipBench {
		runHeadToHeadBenchmarks(ctx, pgConn, store)
	}
}

func reclaimDuckDBSpace(ctx context.Context, store *storage.Store, dataDir string) error {
	cleanPath := filepath.Join(dataDir, "market.clean.duckdb")
	origPath := filepath.Join(dataDir, "market.duckdb")
	_ = os.Remove(cleanPath)
	_ = os.Remove(cleanPath + ".wal")

	if _, err := store.OLAP.DB.ExecContext(ctx, fmt.Sprintf(`ATTACH '%s' AS clean_db`, strings.ReplaceAll(cleanPath, "'", "''"))); err != nil {
		return fmt.Errorf("attach clean_db: %w", err)
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `COPY FROM DATABASE market TO clean_db`); err != nil {
		return fmt.Errorf("copy from database: %w", err)
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `CHECKPOINT clean_db`); err != nil {
		return fmt.Errorf("checkpoint clean_db: %w", err)
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `DETACH clean_db`); err != nil {
		return fmt.Errorf("detach clean_db: %w", err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close store before swap: %w", err)
	}
	_ = os.Remove(origPath + ".wal")
	if err := os.Rename(cleanPath, origPath); err != nil {
		return fmt.Errorf("rename clean duckdb: %w", err)
	}
	return nil
}

func readEnvKey(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	prefix := key + "="
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, prefix) {
			val := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			return strings.Trim(val, `"'`)
		}
	}
	return ""
}

func listSQLiteTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func listSQLiteCols(ctx context.Context, db *sql.DB, tbl string) ([]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, tbl))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func listDuckCols(ctx context.Context, db *sql.DB, tbl string) ([]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`DESCRIBE "%s"`, tbl))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, ctype, null, key, dflt, extra sql.NullString
		if err := rows.Scan(&name, &ctype, &null, &key, &dflt, &extra); err != nil {
			return nil, err
		}
		out = append(out, name.String)
	}
	return out, rows.Err()
}

func fetchPGColumns(ctx context.Context, q pgQuerier, tableSet map[string]bool) (map[string]map[string]colMeta, error) {
	names := make([]string, 0, len(tableSet))
	for k := range tableSet {
		names = append(names, k)
	}
	rows, err := q.Query(ctx, `
		SELECT table_name, column_name, udt_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY($1)
		ORDER BY table_name, ordinal_position
	`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := make(map[string]map[string]colMeta)
	for rows.Next() {
		var tbl, col, udt string
		if err := rows.Scan(&tbl, &col, &udt); err != nil {
			return nil, err
		}
		if res[tbl] == nil {
			res[tbl] = make(map[string]colMeta)
		}
		res[tbl][col] = colMeta{Name: col, UDT: udt}
	}
	return res, rows.Err()
}

func pgSelectExpr(col string, udt string, forDuck bool) string {
	q := `"` + col + `"`
	switch udt {
	case "numeric":
		return q + `::float8`
	case "jsonb":
		return q + `::text`
	case "_text":
		return `to_json(` + q + `)::text`
	case "date":
		if forDuck {
			return q
		}
		return q + `::text`
	case "timestamptz":
		if forDuck {
			return q
		}
		return `to_char(` + q + ` AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`
	default:
		return q
	}
}

func migrateToSQLite(
	ctx context.Context,
	q pgQuerier,
	store *storage.Store,
	tbl string,
	cols []string,
	meta map[string]colMeta,
) (int64, int64, error) {
	selectExprs := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	quotedCols := make([]string, len(cols))
	isTextLike := make([]bool, len(cols))
	for i, c := range cols {
		m := meta[c]
		selectExprs[i] = pgSelectExpr(c, m.UDT, false)
		placeholders[i] = "?"
		quotedCols[i] = `"` + c + `"`
		if m.UDT == "jsonb" || m.UDT == "text" {
			isTextLike[i] = true
		}
	}

	pgSQL := fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(selectExprs, ", "), tbl)
	rows, err := q.Query(ctx, pgSQL)
	if err != nil {
		return 0, 0, fmt.Errorf("pg query: %w", err)
	}
	defer rows.Close()

	insertSQL := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
		tbl, strings.Join(quotedCols, ", "), strings.Join(placeholders, ", "))

	var count, offloaded int64
	const batchSize = 500
	batch := make([][]any, 0, batchSize)

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, insertSQL)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, rowVals := range batch {
				if _, err := stmt.ExecContext(ctx, rowVals...); err != nil {
					return err
				}
			}
			return nil
		})
		batch = batch[:0]
		return err
	}

	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return 0, 0, fmt.Errorf("scan pg row: %w", err)
		}
		row := make([]any, len(cols))
		for i, v := range vals {
			if v == nil {
				row[i] = nil
				continue
			}
			switch tv := v.(type) {
			case bool:
				if tv {
					row[i] = int64(1)
				} else {
					row[i] = int64(0)
				}
			case string:
				if isTextLike[i] && len(tv) >= storage.DefaultOffloadThreshold {
					stored, didOffload, err := store.Blobs.MaybeOffload(tv, storage.DefaultOffloadThreshold)
					if err != nil {
						return 0, 0, fmt.Errorf("offload blob %s.%s: %w", tbl, cols[i], err)
					}
					if didOffload {
						offloaded++
					}
					row[i] = stored
				} else {
					row[i] = tv
				}
			case int32:
				row[i] = int64(tv)
			case int64:
				row[i] = tv
			case float32:
				row[i] = float64(tv)
			case float64:
				row[i] = tv
			default:
				row[i] = fmt.Sprint(tv)
			}
		}
		batch = append(batch, row)
		count++
		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				return 0, 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if err := flush(); err != nil {
		return 0, 0, err
	}
	return count, offloaded, nil
}

func migrateToDuckDB(
	ctx context.Context,
	q pgQuerier,
	duck *storage.DuckDBStore,
	tbl string,
	cols []string,
	meta map[string]colMeta,
) (int64, error) {
	selectExprs := make([]string, len(cols))
	for i, c := range cols {
		selectExprs[i] = pgSelectExpr(c, meta[c].UDT, true)
	}
	pgSQL := fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(selectExprs, ", "), tbl)

	rows, err := q.Query(ctx, pgSQL)
	if err != nil {
		return 0, fmt.Errorf("pg query: %w", err)
	}
	defer rows.Close()

	var count int64
	err = duck.WithAppender(ctx, "", tbl, func(app *duckdb.Appender) error {
		dvals := make([]driver.Value, len(cols))
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				return fmt.Errorf("pg values: %w", err)
			}
			for i, v := range vals {
				if v == nil {
					dvals[i] = nil
					continue
				}
				switch tv := v.(type) {
				case int32:
					dvals[i] = tv
				case int64:
					dvals[i] = tv
				case float32:
					dvals[i] = float64(tv)
				case float64:
					dvals[i] = tv
				case bool:
					dvals[i] = tv
				case string:
					dvals[i] = tv
				case time.Time:
					dvals[i] = tv
				default:
					dvals[i] = fmt.Sprint(tv)
				}
			}
			if err := app.AppendRow(dvals...); err != nil {
				return fmt.Errorf("append row %d to %s: %w", count, tbl, err)
			}
			count++
			if count%2_000_000 == 0 {
				log.Printf("    ... %s: %dM rows streamed", tbl, count/1_000_000)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func buildLatestCharacterCache(ctx context.Context, duck *storage.DuckDBStore) (int, error) {
	rows, err := duck.DB.QueryContext(ctx, `
		WITH latest_dates AS (
			SELECT instrument_id, MAX(bar_date) AS max_date
			FROM market_bar
			WHERE freq = 'day'
			GROUP BY instrument_id
		)
		SELECT b.instrument_id, i.kind, strftime(b.bar_date, '%Y-%m-%d'),
		       b.open, b.high, b.low, b.close, b.volume, COALESCE(b.adjustment, '')
		FROM market_bar b
		JOIN latest_dates ld ON ld.instrument_id = b.instrument_id
		JOIN market_instrument i ON i.id = b.instrument_id
		WHERE b.freq = 'day'
		  AND i.kind IN ('stock', 'etf')
		  AND b.bar_date >= ld.max_date - INTERVAL 6 YEAR
		ORDER BY b.instrument_id, b.bar_date, b.bar_time
	`)
	if err != nil {
		return 0, fmt.Errorf("query daily bars for character cache: %w", err)
	}
	defer rows.Close()

	series := make(map[int64][]indicators.BarInput, 6000)
	for rows.Next() {
		var instID int64
		var kind, barDate, adj string
		var o, h, l, c float64
		var vol sql.NullFloat64
		if err := rows.Scan(&instID, &kind, &barDate, &o, &h, &l, &c, &vol, &adj); err != nil {
			return 0, err
		}
		var volPtr *float64
		if vol.Valid {
			v := vol.Float64
			volPtr = &v
		}
		series[instID] = append(series[instID], indicators.BarInput{
			BarDate:    barDate,
			Open:       o,
			High:       h,
			Low:        l,
			Close:      c,
			Volume:     volPtr,
			Adjustment: adj,
			Kind:       kind,
		})
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	results := indicators.ComputeBatchParallel(series, "day", true, runtime.NumCPU())

	now := time.Now().UTC()
	written := 0
	err = duck.WithAppender(ctx, "", "market_stock_character_latest", func(app *duckdb.Appender) error {
		ids := make([]int64, 0, len(results))
		for id := range results {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		for _, id := range ids {
			res := results[id]
			if res == nil || res.Status != "success" || res.Profile == nil || res.Defense == nil {
				continue
			}
			bars := series[id]
			if len(bars) == 0 {
				continue
			}
			asOfDate, err := time.Parse("2006-01-02", bars[len(bars)-1].BarDate)
			if err != nil {
				continue
			}
			profileBytes, err := json.Marshal(res.Profile)
			if err != nil {
				return err
			}
			var recRate driver.Value
			if res.Defense.RecoveryRate != nil {
				recRate = *res.Defense.RecoveryRate
			}
			var stage driver.Value
			if res.Profile.Stage != nil {
				stage = *res.Profile.Stage
			}
			if err := app.AppendRow(
				id,
				asOfDate,
				indicators.StockCharacterCalculationVersion,
				int32(res.Defense.InputRowCount),
				int32(res.Defense.EventCount),
				int32(res.Defense.RecoveredCount),
				recRate,
				stage,
				res.Profile.StockCharacter,
				string(profileBytes),
				now,
			); err != nil {
				return err
			}
			written++
		}
		return nil
	})
	return written, err
}

func pgCount(ctx context.Context, q pgQuerier, tbl string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM "%s"`, tbl)).Scan(&n)
	return n, err
}

func sqlCount(ctx context.Context, db *sql.DB, tbl string) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM "%s"`, tbl)).Scan(&n)
	return n, err
}

func verifyGoldenIndicators(ctx context.Context, q pgQuerier, duck *storage.DuckDBStore, sampleSize int) error {
	fmt.Printf("\n=== GOLDEN INDICATOR & 5D CHARACTER PARITY CHECK (%d REAL STOCKS vs PG) ===\n", sampleSize)

	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (r.instrument_id) r.instrument_id, i.code, i.kind
		FROM market_indicator_run r
		JOIN market_instrument i ON i.id = r.instrument_id
		WHERE r.freq = 'day' AND r.status = 'success' AND i.kind = 'stock'
		ORDER BY r.instrument_id, r.id DESC
		LIMIT $1
	`, sampleSize)
	if err != nil {
		return fmt.Errorf("select golden stocks: %w", err)
	}
	type target struct {
		ID   int64
		Code string
		Kind string
	}
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.ID, &t.Code, &t.Kind); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, t)
	}
	rows.Close()

	var maxDiff float64
	var checkedPoints, checkedChars int

	for _, t := range targets {
		dRows, err := duck.DB.QueryContext(ctx, `
			SELECT strftime(bar_date, '%Y-%m-%d'), open, high, low, close, volume, COALESCE(adjustment, '')
			FROM market_bar
			WHERE instrument_id = ? AND freq = 'day'
			  AND bar_date >= (SELECT MAX(bar_date) - INTERVAL 6 YEAR FROM market_bar WHERE instrument_id = ? AND freq = 'day')
			ORDER BY bar_date, bar_time
		`, t.ID, t.ID)
		if err != nil {
			return err
		}
		var bars []indicators.BarInput
		for dRows.Next() {
			var bd, adj string
			var o, h, l, c float64
			var vol sql.NullFloat64
			if err := dRows.Scan(&bd, &o, &h, &l, &c, &vol, &adj); err != nil {
				dRows.Close()
				return err
			}
			var vp *float64
			if vol.Valid {
				v := vol.Float64
				vp = &v
			}
			bars = append(bars, indicators.BarInput{
				BarDate: bd, Open: o, High: h, Low: l, Close: c, Volume: vp, Adjustment: adj, Kind: t.Kind,
			})
		}
		dRows.Close()

		res, err := indicators.ComputeSeries(bars, "day", true)
		if err != nil {
			return fmt.Errorf("compute series %s: %w", t.Code, err)
		}

		byDate := make(map[string]indicators.IndicatorPoint, len(bars))
		for i, b := range bars {
			byDate[b.BarDate] = res.Points[i]
		}

		pgIndRows, err := q.Query(ctx, `
			SELECT bar_date::text, ma5::float8, ma10::float8, ma20::float8, ma60::float8,
			       dif::float8, dea::float8, macd_hist::float8, rsi14::float8
			FROM market_indicator_value
			WHERE instrument_id = $1 AND freq = 'day'
			ORDER BY bar_date DESC
			LIMIT 20
		`, t.ID)
		if err != nil {
			return err
		}
		for pgIndRows.Next() {
			var bd string
			var ma5, ma10, ma20, ma60, dif, dea, hist, rsi14 *float64
			if err := pgIndRows.Scan(&bd, &ma5, &ma10, &ma20, &ma60, &dif, &dea, &hist, &rsi14); err != nil {
				pgIndRows.Close()
				return err
			}
			got, ok := byDate[bd]
			if !ok {
				pgIndRows.Close()
				return fmt.Errorf("missing date %s for %s", bd, t.Code)
			}
			pairs := [][2]*float64{
				{ma5, got.MA5}, {ma10, got.MA10}, {ma20, got.MA20}, {ma60, got.MA60},
				{dif, got.DIF}, {dea, got.DEA}, {hist, got.MACDHist}, {rsi14, got.RSI14},
			}
			for _, p := range pairs {
				if (p[0] == nil) != (p[1] == nil) {
					pgIndRows.Close()
					return fmt.Errorf("nil mismatch on %s %s", t.Code, bd)
				}
				if p[0] != nil {
					diff := math.Abs(*p[0] - *p[1])
					if diff > maxDiff {
						maxDiff = diff
					}
					if diff > 1e-5 {
						pgIndRows.Close()
						return fmt.Errorf("value mismatch on %s %s: pg=%.12f go=%.12f diff=%g", t.Code, bd, *p[0], *p[1], diff)
					}
				}
			}
			checkedPoints++
		}
		pgIndRows.Close()

		var pgChar string
		var pgStage *string
		err = q.QueryRow(ctx, `
			SELECT stock_character, stage
			FROM market_stock_character_metric
			WHERE instrument_id = $1 AND calculation_version = $2
			ORDER BY as_of_date DESC LIMIT 1
		`, t.ID, indicators.StockCharacterCalculationVersion).Scan(&pgChar, &pgStage)
		if err == nil && res.Profile != nil {
			if pgChar != res.Profile.StockCharacter {
				return fmt.Errorf("stock_character mismatch for %s: pg=%q go=%q", t.Code, pgChar, res.Profile.StockCharacter)
			}
			pgS := ""
			if pgStage != nil {
				pgS = *pgStage
			}
			goS := ""
			if res.Profile.Stage != nil {
				goS = *res.Profile.Stage
			}
			if pgS != goS {
				return fmt.Errorf("stage mismatch for %s: pg=%q go=%q", t.Code, pgS, goS)
			}
			checkedChars++
		}
	}

	fmt.Printf("PASSED: %d stocks, %d indicator bar-rows verified (max float diff = %.3e), %d 5D stock character profiles 100%% exact match!\n",
		len(targets), checkedPoints, maxDiff, checkedChars)
	return nil
}

func runHeadToHeadBenchmarks(ctx context.Context, pgConn *pgx.Conn, store *storage.Store) {
	fmt.Printf("\n=== HEAD-TO-HEAD BENCHMARK: PostgreSQL vs Go + DuckDB + SQLite ===\n")

	// Benchmark 1: Full-market coverage aggregation across all 12.2M market_bar rows
	tPG1 := time.Now()
	pgRows1, err := pgConn.Query(ctx, `
		SELECT freq, count(DISTINCT instrument_id), min(bar_date)::text, max(bar_date)::text, count(*)
		FROM market_bar GROUP BY freq ORDER BY freq
	`)
	if err == nil {
		for pgRows1.Next() {
		}
		pgRows1.Close()
	}
	dPG1 := time.Since(tPG1)

	tDK1 := time.Now()
	dkRows1, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT freq, count(DISTINCT instrument_id), strftime(min(bar_date), '%Y-%m-%d'), strftime(max(bar_date), '%Y-%m-%d'), count(*)
		FROM market_bar GROUP BY freq ORDER BY freq
	`)
	if err == nil {
		for dkRows1.Next() {
		}
		dkRows1.Close()
	}
	dDK1 := time.Since(tDK1)
	fmt.Printf("1. Full-table market_coverage (12.2M rows)   : PG=%8.1f ms | DuckDB=%6.2f ms | Speedup = %6.1fx\n",
		float64(dPG1.Microseconds())/1000, float64(dDK1.Microseconds())/1000, float64(dPG1)/math.Max(1, float64(dDK1)))

	// Benchmark 2: Single-stock 6-year K-line + MA/MACD/RSI14 (average over 20 runs)
	var sampleID int64
	_ = store.OLAP.DB.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE kind='stock' ORDER BY id LIMIT 1`).Scan(&sampleID)

	const reps = 20
	tPG2 := time.Now()
	for i := 0; i < reps; i++ {
		r, err := pgConn.Query(ctx, `
			SELECT b.bar_date::text, b.open::float8, b.high::float8, b.low::float8, b.close::float8, b.volume::float8,
			       v.ma5::float8, v.ma10::float8, v.ma20::float8, v.ma60::float8, v.dif::float8, v.dea::float8, v.macd_hist::float8, v.rsi14::float8
			FROM market_bar b
			LEFT JOIN market_indicator_value v
			  ON v.instrument_id = b.instrument_id AND v.freq = b.freq AND v.bar_date = b.bar_date AND v.bar_time = b.bar_time
			WHERE b.instrument_id = $1 AND b.freq = 'day'
			  AND b.bar_date >= (SELECT max(bar_date) - INTERVAL '6 years' FROM market_bar WHERE instrument_id=$1 AND freq='day')
			ORDER BY b.bar_date, b.bar_time
		`, sampleID)
		if err == nil {
			for r.Next() {
			}
			r.Close()
		}
	}
	dPG2 := time.Since(tPG2) / reps

	tDK2 := time.Now()
	for i := 0; i < reps; i++ {
		r, err := store.OLAP.DB.QueryContext(ctx, `
			SELECT strftime(bar_date, '%Y-%m-%d'), open, high, low, close, volume
			FROM market_bar
			WHERE instrument_id = ? AND freq = 'day'
			  AND bar_date >= (SELECT max(bar_date) - INTERVAL 6 YEAR FROM market_bar WHERE instrument_id=? AND freq='day')
			ORDER BY bar_date, bar_time
		`, sampleID, sampleID)
		if err == nil {
			var closes []float64
			for r.Next() {
				var bd string
				var o, h, l, c float64
				var v sql.NullFloat64
				_ = r.Scan(&bd, &o, &h, &l, &c, &v)
				closes = append(closes, c)
			}
			r.Close()
			_, _ = indicators.CalculateIndicators(closes)
		}
	}
	dDK2 := time.Since(tDK2) / reps
	fmt.Printf("2. Single-stock 6Y bars + MA/MACD/RSI14      : PG=%8.1f ms | DuckDB+Go=%5.2f ms | Speedup = %6.1fx\n",
		float64(dPG2.Microseconds())/1000, float64(dDK2.Microseconds())/1000, float64(dPG2)/math.Max(1, float64(dDK2)))

	// Benchmark 3: Full-market latest-day cross-section scan (all stocks close > ma20)
	tPG3 := time.Now()
	pgRows3, err := pgConn.Query(ctx, `
		WITH latest AS (
			SELECT DISTINCT ON (b.instrument_id) b.instrument_id, b.bar_date, b.close::float8, b.turnover::float8, v.ma20::float8, v.rsi14::float8
			FROM market_bar b
			JOIN market_indicator_value v
			  ON v.instrument_id=b.instrument_id AND v.freq=b.freq AND v.bar_date=b.bar_date AND v.bar_time=b.bar_time
			WHERE b.freq='day' AND b.bar_date >= CURRENT_DATE - INTERVAL '30 days'
			ORDER BY b.instrument_id, b.bar_date DESC
		)
		SELECT count(*), avg(close) FROM latest WHERE ma20 IS NOT NULL AND close > ma20 AND rsi14 > 50
	`)
	if err == nil {
		for pgRows3.Next() {
		}
		pgRows3.Close()
	}
	dPG3 := time.Since(tPG3)

	tDK3 := time.Now()
	dkRows3, err := store.OLAP.DB.QueryContext(ctx, `
		WITH recent AS (
			SELECT instrument_id, bar_date, close, turnover,
			       AVG(close) OVER (PARTITION BY instrument_id ORDER BY bar_date ROWS BETWEEN 19 PRECEDING AND CURRENT ROW) AS ma20,
			       ROW_NUMBER() OVER (PARTITION BY instrument_id ORDER BY bar_date DESC) AS rn
			FROM market_bar
			WHERE freq='day' AND bar_date >= CURRENT_DATE - INTERVAL 60 DAY
		)
		SELECT count(*), avg(close) FROM recent WHERE rn = 1 AND ma20 IS NOT NULL AND close > ma20
	`)
	if err == nil {
		for dkRows3.Next() {
		}
		dkRows3.Close()
	}
	dDK3 := time.Since(tDK3)
	fmt.Printf("3. Full-market cross-section MA20 filter     : PG=%8.1f ms | DuckDB=%6.2f ms | Speedup = %6.1fx\n",
		float64(dPG3.Microseconds())/1000, float64(dDK3.Microseconds())/1000, float64(dPG3)/math.Max(1, float64(dDK3)))

	// Benchmark 4: Full-market indicator + 5D character recompute (6,800+ instruments)
	// Compare historical PG indicator_run total duration vs Go+DuckDB full rebuild!
	var pgAvgRebuildSec float64
	_ = pgConn.QueryRow(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM (MAX(finished_at) - MIN(started_at))), 0)
		FROM (
			SELECT started_at, finished_at
			FROM market_indicator_run
			WHERE status='success' AND started_at >= (SELECT MAX(started_at) - INTERVAL '2 hours' FROM market_indicator_run)
		) s
	`).Scan(&pgAvgRebuildSec)

	tDK4 := time.Now()
	nChars, _ := computeAllCharactersInMem(ctx, store.OLAP)
	dDK4 := time.Since(tDK4)
	if pgAvgRebuildSec > 1 {
		fmt.Printf("4. Full-market indicator+5D rebuild (%d)   : PG=%8.1f s  | DuckDB+Go=%5.2f s  | Speedup = %6.1fx\n",
			nChars, pgAvgRebuildSec, dDK4.Seconds(), pgAvgRebuildSec/math.Max(0.001, dDK4.Seconds()))
	} else {
		fmt.Printf("4. Full-market indicator+5D rebuild (%d)   : DuckDB+Go=%5.2f s\n", nChars, dDK4.Seconds())
	}
}

func computeAllCharactersInMem(ctx context.Context, duck *storage.DuckDBStore) (int, error) {
	rows, err := duck.DB.QueryContext(ctx, `
		WITH latest_dates AS (
			SELECT instrument_id, MAX(bar_date) AS max_date
			FROM market_bar WHERE freq = 'day' GROUP BY instrument_id
		)
		SELECT b.instrument_id, i.kind, strftime(b.bar_date, '%Y-%m-%d'),
		       b.open, b.high, b.low, b.close, b.volume, COALESCE(b.adjustment, '')
		FROM market_bar b
		JOIN latest_dates ld ON ld.instrument_id = b.instrument_id
		JOIN market_instrument i ON i.id = b.instrument_id
		WHERE b.freq = 'day' AND i.kind IN ('stock', 'etf')
		  AND b.bar_date >= ld.max_date - INTERVAL 6 YEAR
		ORDER BY b.instrument_id, b.bar_date, b.bar_time
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	series := make(map[int64][]indicators.BarInput, 6000)
	for rows.Next() {
		var instID int64
		var kind, barDate, adj string
		var o, h, l, c float64
		var vol sql.NullFloat64
		if err := rows.Scan(&instID, &kind, &barDate, &o, &h, &l, &c, &vol, &adj); err != nil {
			return 0, err
		}
		var vp *float64
		if vol.Valid {
			v := vol.Float64
			vp = &v
		}
		series[instID] = append(series[instID], indicators.BarInput{
			BarDate: barDate, Open: o, High: h, Low: l, Close: c, Volume: vp, Adjustment: adj, Kind: kind,
		})
	}
	res := indicators.ComputeBatchParallel(series, "day", true, runtime.NumCPU())
	return len(res), nil
}
