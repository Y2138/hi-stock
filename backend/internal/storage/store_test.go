package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

func TestOpenCreatesSchemas(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	var sqliteTables int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
	`).Scan(&sqliteTables); err != nil {
		t.Fatalf("count sqlite tables: %v", err)
	}
	if sqliteTables != 102 {
		t.Fatalf("sqlite table count = %d, want 102", sqliteTables)
	}

	var duckDBTables int
	if err := store.OLAP.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.tables
		WHERE table_schema = 'main' AND table_type = 'BASE TABLE'
	`).Scan(&duckDBTables); err != nil {
		t.Fatalf("count duckdb tables: %v", err)
	}
	if duckDBTables != 14 {
		t.Fatalf("duckdb table count = %d, want 14", duckDBTables)
	}
	var preserveInsertionOrder bool
	if err := store.OLAP.DB.QueryRowContext(ctx, "SELECT current_setting('preserve_insertion_order')").Scan(&preserveInsertionOrder); err != nil {
		t.Fatalf("read duckdb preserve_insertion_order: %v", err)
	}
	if preserveInsertionOrder {
		t.Fatal("duckdb preserve_insertion_order = true, want false")
	}
	if len(DuckDBTables) != 14 {
		t.Fatalf("DuckDBTables metadata count = %d, want 14", len(DuckDBTables))
	}
	if len(MirroredTables) != 2 {
		t.Fatalf("MirroredTables metadata count = %d, want 2", len(MirroredTables))
	}
	if len(DroppedIndicatorTables) != 4 {
		t.Fatalf("DroppedIndicatorTables metadata count = %d, want 4", len(DroppedIndicatorTables))
	}

	if store.OLTP.Writer.Stats().MaxOpenConnections != 1 {
		t.Fatalf("sqlite writer max connections = %d, want 1", store.OLTP.Writer.Stats().MaxOpenConnections)
	}
	if store.OLTP.Reader.Stats().MaxOpenConnections != 8 {
		t.Fatalf("sqlite reader max connections = %d, want 8", store.OLTP.Reader.Stats().MaxOpenConnections)
	}
	assertSQLitePragmas(t, store.OLTP.Reader)
}

func TestBlobStore(t *testing.T) {
	baseDir := t.TempDir()
	blobs, err := NewBlobStore(baseDir)
	if err != nil {
		t.Fatalf("NewBlobStore: %v", err)
	}
	defer func() {
		if err := blobs.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	small := "small inline text"
	stored, offloaded, err := blobs.MaybeOffload(small, DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("MaybeOffload small: %v", err)
	}
	if offloaded || stored != small {
		t.Fatalf("small value offloaded=%v stored=%q, want inline", offloaded, stored)
	}

	raw := makeLargeJSON(t)
	if len(raw) < 50*1024 {
		t.Fatalf("test payload is only %d bytes, want at least 50KB", len(raw))
	}
	ref, compressedBytes, err := blobs.Put(raw)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !strings.HasPrefix(ref, BlobPrefix) || len(ref) != len(BlobPrefix)+64 {
		t.Fatalf("unexpected blob ref %q", ref)
	}
	if compressedBytes <= 0 {
		t.Fatalf("compressed bytes = %d, want > 0", compressedBytes)
	}
	ratio := float64(len(raw)) / float64(compressedBytes)
	if ratio <= 5 {
		t.Fatalf("compression ratio = %.2fx, want > 5x", ratio)
	}

	hash := strings.TrimPrefix(ref, BlobPrefix)
	blobPath := filepath.Join(baseDir, "blobs", hash[:2], hash+".zst")
	if info, err := os.Stat(blobPath); err != nil {
		t.Fatalf("stat blob file: %v", err)
	} else if info.Size() != compressedBytes {
		t.Fatalf("blob file size = %d, want %d", info.Size(), compressedBytes)
	}

	dedupRef, dedupBytes, err := blobs.Put(raw)
	if err != nil {
		t.Fatalf("Put duplicate: %v", err)
	}
	if dedupRef != ref || dedupBytes != compressedBytes {
		t.Fatalf("duplicate Put = (%q, %d), want (%q, %d)", dedupRef, dedupBytes, ref, compressedBytes)
	}

	decoded, err := blobs.Get(ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatal("Get did not restore the original payload")
	}

	offloadedRef, offloaded, err := blobs.MaybeOffload(string(raw), DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("MaybeOffload large: %v", err)
	}
	if !offloaded || offloadedRef != ref {
		t.Fatalf("large value offloaded=%v ref=%q, want true and %q", offloaded, offloadedRef, ref)
	}
	restored, err := blobs.Resolve(offloadedRef)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if restored != string(raw) {
		t.Fatal("Resolve did not restore the original payload")
	}
	inline, err := blobs.Resolve("plain inline value")
	if err != nil {
		t.Fatalf("Resolve inline: %v", err)
	}
	if inline != "plain inline value" {
		t.Fatalf("Resolve inline = %q", inline)
	}

	stats, err := blobs.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Files != 1 || stats.Bytes != compressedBytes {
		t.Fatalf("Stats = %+v, want 1 file and %d bytes", stats, compressedBytes)
	}

	invalidRefs := []string{
		"zstd:",
		"zstd:abcd",
		"zstd:" + strings.Repeat("z", 64),
		"sha256:" + strings.Repeat("a", 64),
	}
	for _, invalidRef := range invalidRefs {
		if _, err := blobs.Get(invalidRef); err == nil {
			t.Fatalf("Get(%q) succeeded, want error", invalidRef)
		}
	}

	testBlobConcurrency(t, blobs)
}

func TestSQLiteConcurrentReadWrite(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	const (
		readerCount     = 8
		writerCount     = 4
		writesPerWriter = 50
	)

	errCh := make(chan error, readerCount+writerCount)
	start := make(chan struct{})
	var readers sync.WaitGroup
	var writers sync.WaitGroup

	for readerID := 0; readerID < readerCount; readerID++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for i := 0; i < 250; i++ {
				var count int
				if err := store.OLTP.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent").Scan(&count); err != nil {
					errCh <- fmt.Errorf("reader query: %w", err)
					return
				}
			}
		}()
	}

	for writerID := 0; writerID < writerCount; writerID++ {
		writers.Add(1)
		go func(writerID int) {
			defer writers.Done()
			<-start
			for i := 0; i < writesPerWriter; i++ {
				name := fmt.Sprintf("concurrent-agent-%d-%d", writerID, i)
				err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						INSERT INTO agent (name, status, created_at, updated_at, is_main)
						VALUES (?, 'active', datetime('now'), datetime('now'), NULL)
					`, name)
					return err
				})
				if err != nil {
					errCh <- fmt.Errorf("writer transaction: %w", err)
					return
				}
			}
		}(writerID)
	}

	close(start)
	writers.Wait()
	readers.Wait()
	close(errCh)

	for err := range errCh {
		if strings.Contains(strings.ToUpper(err.Error()), "SQLITE_BUSY") {
			t.Fatalf("concurrent workload hit SQLITE_BUSY: %v", err)
		}
		t.Fatalf("concurrent workload failed: %v", err)
	}

	var count int
	// The store seeds the built-in topic research agents on open, so count only
	// the rows this test wrote.
	if err := store.OLTP.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent WHERE name LIKE 'concurrent-agent-%'").Scan(&count); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	want := writerCount * writesPerWriter
	if count != want {
		t.Fatalf("agent count = %d, want %d", count, want)
	}
	if err := store.OLTP.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
}

func TestDuckDBAppenderAndCompact(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	const rowCount = 10_000
	baseDate := time.Date(2025, 1, 2, 9, 30, 0, 0, time.UTC)
	err = store.OLAP.WithAppender(ctx, "main", "market_bar", func(app *duckdb.Appender) error {
		for j := rowCount - 1; j >= 0; j-- {
			instrumentID := int64(j%2 + 1)
			freq := "1d"
			if (j/2)%2 == 1 {
				freq = "1m"
			}
			barDate := baseDate.AddDate(0, 0, j/240)
			barTime := barDate.Add(time.Duration(j%240) * time.Minute)
			price := 10 + float64(j)/100
			if err := app.AppendRow(
				instrumentID,
				freq,
				barDate,
				barTime,
				price,
				price+0.5,
				price-0.5,
				price+0.25,
				float64(1000+j),
				"qfq",
				"test",
				barTime.Add(time.Minute),
				float64(10_000+j),
				price,
				price+0.5,
				price-0.5,
				price+0.25,
				price-0.1,
				"shares",
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithAppender: %v", err)
	}

	var before int
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "market_bar"`).Scan(&before); err != nil {
		t.Fatalf("count market bars: %v", err)
	}
	if before != rowCount {
		t.Fatalf("market_bar count before compaction = %d, want %d", before, rowCount)
	}

	if err := store.OLAP.CompactMarketBar(ctx); err != nil {
		t.Fatalf("CompactMarketBar: %v", err)
	}

	var after int
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "market_bar"`).Scan(&after); err != nil {
		t.Fatalf("count compacted market bars: %v", err)
	}
	if after != rowCount {
		t.Fatalf("market_bar count after compaction = %d, want %d", after, rowCount)
	}

	wantDates, wantTimes, wantOpens := expectedBars(baseDate, 1, "1d")
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT "bar_date", "bar_time", "open"
		FROM "market_bar"
		WHERE "instrument_id" = 1 AND "freq" = '1d'
		ORDER BY "bar_date", "bar_time"
	`)
	if err != nil {
		t.Fatalf("query compacted bars: %v", err)
	}
	defer rows.Close()

	var rowIndex int
	for rows.Next() {
		var barDate time.Time
		var barTime time.Time
		var open float64
		if err := rows.Scan(&barDate, &barTime, &open); err != nil {
			t.Fatalf("scan compacted bar: %v", err)
		}
		if rowIndex >= len(wantTimes) {
			t.Fatalf("received more than %d bars", len(wantTimes))
		}
		if !barDate.Equal(wantDates[rowIndex]) || !barTime.Equal(wantTimes[rowIndex]) {
			t.Fatalf(
				"bar %d time = (%s, %s), want (%s, %s)",
				rowIndex, barDate, barTime, wantDates[rowIndex], wantTimes[rowIndex],
			)
		}
		if open != wantOpens[rowIndex] {
			t.Fatalf("bar %d open = %f, want %f", rowIndex, open, wantOpens[rowIndex])
		}
		rowIndex++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate compacted bars: %v", err)
	}
	if rowIndex != len(wantTimes) {
		t.Fatalf("compacted bar count = %d, want %d", rowIndex, len(wantTimes))
	}

	assertPhysicalMarketBarOrder(t, store.OLAP.DB)

	var tables int
	if err := store.OLAP.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.tables
		WHERE table_schema = 'main' AND table_type = 'BASE TABLE'
	`).Scan(&tables); err != nil {
		t.Fatalf("count duckdb tables after compaction: %v", err)
	}
	if tables != 14 {
		t.Fatalf("duckdb table count after compaction = %d, want 14", tables)
	}
}

func TestHealthAndDiskUsage(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	if err := store.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO agent (name, status, created_at, updated_at, is_main)
		VALUES ('disk-usage-agent', 'active', datetime('now'), datetime('now'), NULL)
	`); err != nil {
		t.Fatalf("write sqlite row: %v", err)
	}
	if _, _, err := store.Blobs.Put([]byte(strings.Repeat("disk-usage-blob-", 1024))); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	report, err := store.DiskUsage()
	if err != nil {
		t.Fatalf("DiskUsage: %v", err)
	}
	wantOLTP, err := sumFileSizes(
		filepath.Join(dataDir, "oltp.db"),
		filepath.Join(dataDir, "oltp.db-wal"),
		filepath.Join(dataDir, "oltp.db-shm"),
	)
	if err != nil {
		t.Fatalf("measure sqlite files: %v", err)
	}
	wantOLAP, err := sumFileSizes(
		filepath.Join(dataDir, "market.duckdb"),
		filepath.Join(dataDir, "market.duckdb.wal"),
	)
	if err != nil {
		t.Fatalf("measure duckdb files: %v", err)
	}
	blobStats, err := store.Blobs.Stats()
	if err != nil {
		t.Fatalf("blob stats: %v", err)
	}

	if report.OLTPBytes != wantOLTP || report.OLTPBytes <= 0 {
		t.Fatalf("OLTPBytes = %d, want %d (> 0)", report.OLTPBytes, wantOLTP)
	}
	if report.OLAPBytes != wantOLAP || report.OLAPBytes <= 0 {
		t.Fatalf("OLAPBytes = %d, want %d (> 0)", report.OLAPBytes, wantOLAP)
	}
	if report.BlobBytes != blobStats.Bytes || report.BlobBytes <= 0 {
		t.Fatalf("BlobBytes = %d, want %d (> 0)", report.BlobBytes, blobStats.Bytes)
	}
	if report.TotalBytes != report.OLTPBytes+report.OLAPBytes+report.BlobBytes {
		t.Fatalf("TotalBytes = %d, components sum to %d", report.TotalBytes, report.OLTPBytes+report.OLAPBytes+report.BlobBytes)
	}
}

func makeLargeJSON(t *testing.T) []byte {
	t.Helper()
	type record struct {
		Code   string    `json:"code"`
		Name   string    `json:"name"`
		Note   string    `json:"note"`
		Rank   int       `json:"rank"`
		Values []float64 `json:"values"`
	}
	records := make([]record, 1200)
	for i := range records {
		records[i] = record{
			Code: fmt.Sprintf("%06d", 600000+i%100),
			Name: "重复结构的市场快照候选标的",
			Note: "用于验证内容寻址压缩去重和精确还原的重复说明文本",
			Rank: i % 25,
			Values: []float64{
				float64(i) / 10,
				float64(i) / 20,
				float64(i) / 40,
			},
		}
	}
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal test JSON: %v", err)
	}
	return data
}

func testBlobConcurrency(t *testing.T, blobs *BlobStore) {
	t.Helper()
	const workers = 8
	payloads := make([][]byte, workers)
	refs := make([]string, workers)
	for i := range payloads {
		payloads[i] = []byte(fmt.Sprintf(`{"worker":%d,"payload":%q}`, i, strings.Repeat("x", 2048)))
	}

	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ref, _, err := blobs.Put(payloads[i])
			if err != nil {
				errCh <- err
				return
			}
			refs[i] = ref
			for j := 0; j < 20; j++ {
				got, err := blobs.Get(ref)
				if err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(got, payloads[i]) {
					errCh <- fmt.Errorf("worker %d payload mismatch", i)
					return
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent blob access: %v", err)
	}
	for i := range refs {
		if refs[i] == "" {
			t.Fatalf("worker %d did not receive a blob reference", i)
		}
	}
}

func assertSQLitePragmas(t *testing.T, reader *sql.DB) {
	t.Helper()
	ctx := context.Background()

	checks := []struct {
		pragma string
		want   any
	}{
		{"journal_mode", "wal"},
		{"synchronous", int64(1)},
		{"busy_timeout", int64(10000)},
		{"cache_size", int64(-65536)},
		{"temp_store", int64(2)},
		{"mmap_size", int64(268435456)},
		{"foreign_keys", int64(0)},
	}
	for _, check := range checks {
		switch want := check.want.(type) {
		case string:
			var got string
			if err := reader.QueryRowContext(ctx, "PRAGMA "+check.pragma).Scan(&got); err != nil {
				t.Fatalf("PRAGMA %s: %v", check.pragma, err)
			}
			if got != want {
				t.Fatalf("PRAGMA %s = %q, want %q", check.pragma, got, want)
			}
		case int64:
			var got int64
			if err := reader.QueryRowContext(ctx, "PRAGMA "+check.pragma).Scan(&got); err != nil {
				t.Fatalf("PRAGMA %s: %v", check.pragma, err)
			}
			if got != want {
				t.Fatalf("PRAGMA %s = %d, want %d", check.pragma, got, want)
			}
		}
	}
}

func expectedBars(baseDate time.Time, instrumentID int64, freq string) ([]time.Time, []time.Time, []float64) {
	dates := make([]time.Time, 0, 2500)
	times := make([]time.Time, 0, 2500)
	opens := make([]float64, 0, 2500)
	for j := 0; j < 10_000; j++ {
		if int64(j%2+1) != instrumentID {
			continue
		}
		rowFreq := "1d"
		if (j/2)%2 == 1 {
			rowFreq = "1m"
		}
		if rowFreq != freq {
			continue
		}
		barDate := baseDate.AddDate(0, 0, j/240)
		dates = append(dates, time.Date(barDate.Year(), barDate.Month(), barDate.Day(), 0, 0, 0, 0, time.UTC))
		times = append(times, barDate.Add(time.Duration(j%240)*time.Minute))
		opens = append(opens, 10+float64(j)/100)
	}
	return dates, times, opens
}

func assertPhysicalMarketBarOrder(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`
		SELECT "freq", "instrument_id", "bar_date", "bar_time"
		FROM "market_bar"
	`)
	if err != nil {
		t.Fatalf("query physical market_bar order: %v", err)
	}
	defer rows.Close()

	var (
		havePrevious bool
		prevFreq     string
		prevID       int64
		prevDate     time.Time
		prevTime     time.Time
		count        int
	)
	for rows.Next() {
		var (
			freq         string
			instrumentID int64
			barDate      time.Time
			barTime      time.Time
		)
		if err := rows.Scan(&freq, &instrumentID, &barDate, &barTime); err != nil {
			t.Fatalf("scan physical market_bar row: %v", err)
		}
		if havePrevious {
			previous := barSortKey(prevFreq, prevID, prevDate, prevTime)
			current := barSortKey(freq, instrumentID, barDate, barTime)
			if current < previous {
				t.Fatalf(
					"physical market_bar order is not compacted: %q/%d/%s/%s follows %q/%d/%s/%s",
					freq, instrumentID, barDate, barTime,
					prevFreq, prevID, prevDate, prevTime,
				)
			}
		}
		havePrevious = true
		prevFreq = freq
		prevID = instrumentID
		prevDate = barDate
		prevTime = barTime
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate physical market_bar rows: %v", err)
	}
	if count != 10_000 {
		t.Fatalf("physical market_bar row count = %d, want 10000", count)
	}
}

func barSortKey(freq string, instrumentID int64, barDate, barTime time.Time) string {
	return fmt.Sprintf("%s|%020d|%s|%s", freq, instrumentID, barDate.Format(time.RFC3339Nano), barTime.Format(time.RFC3339Nano))
}

func TestResearchTopicSeedIdempotent(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	topics := []struct {
		code       string
		jobCode    string
		branchID   string
		category   string
		industry   string
		driverMode string
	}{
		{"copper", "workbench_cyclical_weekly", "copper", "metals", "881168.TI", "futures"},
		{"aluminum", "workbench_cyclical_weekly", "aluminum", "metals", "881168.TI", "futures"},
		{"gold", "workbench_cyclical_weekly", "gold", "metals", "881169.TI", "futures"},
		{"lithium", "workbench_cyclical_weekly", "lithium", "metals", "881267.TI", "futures"},
		{"coal", "workbench_cyclical_weekly", "coal", "energy", "881105.TI", "capacity"},
		{"steel", "workbench_cyclical_weekly", "steel", "energy", "881112.TI", "futures"},
		{"chemicals", "workbench_cyclical_weekly", "chemicals", "energy", "881108.TI", "futures"},
		{"potash", "workbench_cyclical_weekly", "potash", "agri", "881263.TI", "capacity"},
		{"livestock", "workbench_cyclical_weekly", "livestock", "agri", "881102.TI", "futures"},
		{"pv", "workbench_cyclical_weekly", "pv", "capacity", "881279.TI", "capacity"},
		{"wind", "workbench_cyclical_weekly", "wind", "capacity", "881280.TI", "capacity"},
		{"shipping", "workbench_cyclical_weekly", "shipping", "capacity", "881148.TI", "capacity"},
	}

	assertSeed := func(stage string) {
		t.Helper()
		var topicCount int
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM research_topic WHERE enabled = 1`).Scan(&topicCount); err != nil {
			t.Fatalf("%s: count research_topic: %v", stage, err)
		}
		if topicCount != len(topics) {
			t.Fatalf("%s: research_topic count = %d, want %d", stage, topicCount, len(topics))
		}

		var symbolCount int
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM research_topic_symbol`).Scan(&symbolCount); err != nil {
			t.Fatalf("%s: count research_topic_symbol: %v", stage, err)
		}
		if symbolCount != len(topicSymbolSeeds()) {
			t.Fatalf("%s: research_topic_symbol count = %d, want %d", stage, symbolCount, len(topicSymbolSeeds()))
		}

		for _, topic := range topics {
			var jobCode, branchID, category, industry, driverMode, focus string
			if err := store.OLTP.Reader.QueryRowContext(ctx, `
				SELECT job_code, branch_id, category, industry_index_code, driver_mode, focus_prompt
				FROM research_topic WHERE code = ?
			`, topic.code).Scan(&jobCode, &branchID, &category, &industry, &driverMode, &focus); err != nil {
				t.Fatalf("%s: read topic %s: %v", stage, topic.code, err)
			}
			if jobCode != topic.jobCode || branchID != topic.branchID ||
				category != topic.category || industry != topic.industry || driverMode != topic.driverMode {
				t.Fatalf("%s: topic %s = (%s,%s,%s,%s,%s), want (%s,%s,%s,%s,%s)", stage, topic.code,
					jobCode, branchID, category, industry, driverMode,
					topic.jobCode, topic.branchID, topic.category, topic.industry, topic.driverMode)
			}
			if len([]rune(focus)) < 50 {
				t.Fatalf("%s: topic %s focus_prompt 过短: %q", stage, topic.code, focus)
			}
		}

		// 光伏已全部替换为可交易主板龙头，不再含不可交易标的。
		var nonTradable int
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM research_topic_symbol WHERE tradable = 0`,
		).Scan(&nonTradable); err != nil {
			t.Fatalf("%s: count non-tradable symbols: %v", stage, err)
		}
		if nonTradable != 0 {
			t.Fatalf("%s: non-tradable symbol count = %d, want 0", stage, nonTradable)
		}

		// 消费电子不再作为启用周期主题存在。
		var electronicsEnabled int
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM research_topic WHERE code = 'electronics' AND enabled = 1`,
		).Scan(&electronicsEnabled); err != nil {
			t.Fatalf("%s: count electronics: %v", stage, err)
		}
		if electronicsEnabled != 0 {
			t.Fatalf("%s: electronics enabled = %d, want 0", stage, electronicsEnabled)
		}

		// 紫金矿业在铜/金两个主题各一条且行业映射一致。
		var zijinRows, zijinIndustries int
		if err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT COUNT(*), COUNT(DISTINCT industry_code)
			FROM research_topic_symbol
			WHERE symbol_code = '601899.SH' AND topic_code IN ('copper', 'gold')
		`).Scan(&zijinRows, &zijinIndustries); err != nil {
			t.Fatalf("%s: read zijin rows: %v", stage, err)
		}
		if zijinRows != 2 || zijinIndustries != 1 {
			t.Fatalf("%s: 紫金矿业 rows=%d industries=%d, want 2/1", stage, zijinRows, zijinIndustries)
		}

		var anchorType string
		if err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT anchor_type FROM research_topic_symbol WHERE topic_code = 'gold' AND symbol_code = '601899.SH'
		`).Scan(&anchorType); err != nil {
			t.Fatalf("%s: read zijin gold anchor: %v", stage, err)
		}
		if anchorType != "ref" {
			t.Fatalf("%s: 紫金矿业黄金锚定 = %q, want ref", stage, anchorType)
		}
	}

	assertSeed("空库首次初始化")

	// 重复初始化必须幂等：再次打开同一数据目录不应重复插入或报错。
	for round := 0; round < 2; round++ {
		reopened, err := Open(ctx, dataDir)
		if err != nil {
			t.Fatalf("reopen %d: %v", round, err)
		}
		if err := SeedResearchTopics(ctx, reopened.OLTP); err != nil {
			t.Fatalf("重复写入种子 %d: %v", round, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("close reopened %d: %v", round, err)
		}
	}
	assertSeed("重复初始化后")

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	afterReopen, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open after close: %v", err)
	}
	defer func() {
		if err := afterReopen.Close(); err != nil {
			t.Errorf("Close after reopen: %v", err)
		}
	}()
	var total int
	if err := afterReopen.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM research_topic`).Scan(&total); err != nil {
		t.Fatalf("count topics after reopen: %v", err)
	}
	if total != len(topics) {
		t.Fatalf("research_topic count after reopen = %d, want %d", total, len(topics))
	}
}

func TestResearchTablesExist(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	for _, table := range []string{
		"research_topic",
		"research_topic_symbol",
		"research_daily_verdict",
		"research_daily_digest",
		"cyclical_daily_metrics",
		"cyclical_cycle_report",
	} {
		var name string
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Fatalf("表 %s 未创建: %v", table, err)
		}
	}

	// 唯一约束：同日汇总只允许一条。
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO research_daily_digest (trade_date, title) VALUES ('2026-12-10', '晚间决策')
	`); err != nil {
		t.Fatalf("insert digest: %v", err)
	}
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO research_daily_digest (trade_date, title) VALUES ('2026-12-10', '重复')
	`); err == nil {
		t.Fatal("research_daily_digest.trade_date 第二次插入应失败")
	}

	// 唯一约束：(topic_code, symbol_code)。
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO research_topic_symbol (topic_code, symbol_code, symbol_name)
		VALUES ('copper', '601899.SH', '紫金矿业')
	`); err == nil {
		t.Fatal("research_topic_symbol 重复主题+标的插入应失败")
	}

	// 默认值：verdict 默认 watch，revision_no 默认 1。
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO research_daily_verdict (topic_code, symbol_code, trade_date)
		VALUES ('copper', '601899.SH', '2026-12-10')
	`); err != nil {
		t.Fatalf("insert verdict: %v", err)
	}
	var verdict string
	var revision int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT verdict, revision_no FROM research_daily_verdict
		WHERE topic_code = 'copper' AND symbol_code = '601899.SH'
	`).Scan(&verdict, &revision); err != nil {
		t.Fatalf("read verdict: %v", err)
	}
	if verdict != "watch" || revision != 1 {
		t.Fatalf("verdict 默认值 = (%q,%d), want (watch,1)", verdict, revision)
	}
}
