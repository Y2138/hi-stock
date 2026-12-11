package executor

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func maintenanceTestStore(t *testing.T) *storage.Store {
	t.Helper()
	store, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestPrivateBackup(t *testing.T) {
	store := maintenanceTestStore(t)
	dir := t.TempDir()
	api := ops.Register(http.NewServeMux(), store, ops.Hooks{SnapshotDir: dir})
	h := PrivateBackup(api.ExportVerifiedSnapshot)
	if _, err := PrivateBackup(nil)(t.Context(), 1, nil); err == nil {
		t.Fatal("missing exporter accepted")
	}
	if _, err := h(t.Context(), 1, map[string]any{"simulation": true}); err == nil {
		t.Fatal("simulated private backup accepted")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("simulation left files: %v, %v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(store.DataDir, "blobs", "fixture"), []byte("backup fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	md, err := h(t.Context(), 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.tar.zst"))
	if err != nil || len(files) != 1 {
		t.Fatalf("archive paths: %v, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	name := filepath.Base(files[0])
	sidecar, err := os.ReadFile(files[0] + ".sha256")
	if err != nil || string(sidecar) != digest+"  "+name+"\n" || !strings.Contains(md, digest) || !strings.Contains(md, name) {
		t.Fatalf("checksum record: %q, report: %s, error: %v", sidecar, md, err)
	}
	f, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	tr := tar.NewReader(dec)
	entries := make(map[string]string)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		prefix, err := io.ReadAll(io.LimitReader(tr, 16))
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = string(prefix)
	}
	if entries["oltp.db"] != "SQLite format 3\x00" || len(entries["market.duckdb"]) != 16 ||
		entries["market.duckdb"][8:12] != "DUCK" || entries["blobs/fixture"] != "backup fixture" {
		t.Fatalf("archive missing database/blob contents: %v", entries)
	}
	// A failure must not publish another archive/sidecar or touch the previous one.
	if err := os.Symlink("fixture", filepath.Join(store.DataDir, "blobs", "unexpected-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := h(t.Context(), 3, nil); err == nil {
		t.Fatal("archive accepted a non-regular blob")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("failed export left files: %v, %v", entries, err)
	}
}

func TestIndicatorMaintenance(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	db := store.OLAP.DB
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO market_instrument (id, code, kind) VALUES
		(1, '000001.SZ', 'stock'), (2, '510300.SH', 'etf'), (3, '000300.SH', 'index'), (4, '000002.SZ', 'stock')`)
	exec(`INSERT INTO market_bar (instrument_id, freq, bar_date, open, high, low, close, volume, adjustment, fetched_at) VALUES
		(1, 'day', '2026-01-05', 10, 11, 9, 10, 100, 'forward', '2026-01-05 08:00:00+00'),
		(1, 'day', '2026-01-05', 13, 14, 12, 13, 100, 'forward', '2026-01-05 10:00:00+00'),
		(1, 'day', '2026-01-06', 20, 21, 19, 20, 100, 'forward', '2026-01-06 08:00:00+00'),
		(2, 'day', '2026-01-02', 20, 21, 19, 20, 100, 'none', '2026-01-02 08:00:00+00'),
		(3, 'day', '2026-01-05', 30, 31, 29, 30, 100, 'none', '2026-01-05 08:00:00+00'),
		(4, 'day', '2026-01-08', 40, 41, 39, 40, 100, 'forward', '2026-01-08 08:00:00+00')`)
	check := func(h scheduler.JobHandler, input map[string]any, want string) {
		t.Helper()
		md, err := h(ctx, 1, input)
		if err != nil || !strings.Contains(md, want) {
			t.Fatalf("want %q in report, got %q (error: %v)", want, md, err)
		}
	}
	cacheCount := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM market_stock_character_latest`).Scan(&n); err != nil || n != want {
			t.Fatalf("cache rows = %d, want %d, error: %v", n, want, err)
		}
	}
	daily, full := IndicatorsRefresh(store), FullIndicators(store)
	if _, err := daily(ctx, 1, map[string]any{"target_date": "2026-02-30"}); err == nil {
		t.Fatal("impossible date accepted")
	}
	if _, err := daily(ctx, 1, map[string]any{"target_date": "2026-01-04"}); err == nil {
		t.Fatal("missing target-day bars accepted")
	}
	day := map[string]any{"target_date": "2026-01-05"}
	check(daily, map[string]any{"target_date": "2026-01-05", "simulation": true}, "重算 1；写入 0；复用 0；保留较新缓存 0")
	cacheCount(0)
	check(daily, day, "重算 1；写入 1；复用 0")
	cacheCount(1)
	var barClose float64
	if err := db.QueryRowContext(ctx, `SELECT CAST(json_extract(profile_json, '$.key_levels.close') AS DOUBLE)
		FROM market_stock_character_latest WHERE instrument_id = 1`).Scan(&barClose); err != nil || barClose != 13 {
		t.Fatalf("historical cache close = %v, want newest target-day close 13 (error: %v)", barClose, err)
	}
	check(daily, day, "重算 0；写入 0；复用 1")
	exec(`UPDATE market_stock_character_latest SET updated_at = '2026-01-01 00:00:00+00'`)
	check(daily, day, "重算 1；写入 1；复用 0")
	check(full, map[string]any{"target_date": "2026-01-06"}, "重算 2；写入 2；复用 0")
	check(full, map[string]any{"target_date": "2026-01-06"}, "重算 2；写入 2；复用 0")
	cacheCount(2)
	check(daily, map[string]any{"target_date": "2026-01-05", "force_refresh": true}, "写入 0；复用 0；保留较新缓存 1")
	var asOf string
	if err := db.QueryRowContext(ctx, `SELECT CAST(as_of_date AS VARCHAR) FROM market_stock_character_latest
		WHERE instrument_id = 1`).Scan(&asOf); err != nil || asOf != "2026-01-06" {
		t.Fatalf("earlier run replaced latest cache: %s, %v", asOf, err)
	}
	exec(`INSERT INTO market_bar (instrument_id, freq, bar_date, open, high, low, close, adjustment)
		VALUES (4, 'day', '2026-01-06', NULL, 41, 39, 40, 'forward')`)
	md, err := daily(ctx, 1, map[string]any{"target_date": "2026-01-06"})
	if err != nil || !strings.Contains(md, "000002.SZ") || !strings.Contains(md, "不可信 1") {
		t.Fatalf("invalid input not surfaced: %q (%v)", md, err)
	}
	cacheCount(2)
}
