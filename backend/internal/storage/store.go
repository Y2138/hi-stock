package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Store is the unified dual-engine persistence entry point.
type Store struct {
	DataDir string
	OLTP    *SQLiteStore
	OLAP    *DuckDBStore
	Blobs   *BlobStore
}

// DiskUsageReport contains exact on-disk byte counts for each engine and blobs.
type DiskUsageReport struct {
	OLTPBytes  int64
	OLAPBytes  int64
	BlobBytes  int64
	TotalBytes int64
}

// Open creates the data directory and opens SQLite, DuckDB, and the blob store.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if dataDir == "" {
		return nil, errors.New("storage: data directory is empty")
	}
	dataDir = filepath.Clean(dataDir)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	oltp, err := openSQLite(ctx, dataDir)
	if err != nil {
		return nil, err
	}

	olap, err := openDuckDB(ctx, dataDir)
	if err != nil {
		closeErr := oltp.Close()
		return nil, errors.Join(err, wrapCloseError("sqlite", closeErr))
	}

	blobs, err := NewBlobStore(dataDir)
	if err != nil {
		closeErr := errors.Join(
			wrapCloseError("duckdb", olap.Close()),
			wrapCloseError("sqlite", oltp.Close()),
		)
		return nil, errors.Join(err, closeErr)
	}

	return &Store{
		DataDir: dataDir,
		OLTP:    oltp,
		OLAP:    olap,
		Blobs:   blobs,
	}, nil
}

// Health verifies that both database engines can serve a trivial query.
func (s *Store) Health(ctx context.Context) error {
	if s == nil || s.OLTP == nil || s.OLTP.Reader == nil {
		return errors.New("storage: sqlite is not open")
	}
	if s.OLAP == nil || s.OLAP.DB == nil {
		return errors.New("storage: duckdb is not open")
	}

	var one int
	if err := s.OLTP.Reader.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("sqlite health check: %w", err)
	}
	if one != 1 {
		return fmt.Errorf("sqlite health check: unexpected result %d", one)
	}
	if err := s.OLAP.DB.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("duckdb health check: %w", err)
	}
	if one != 1 {
		return fmt.Errorf("duckdb health check: unexpected result %d", one)
	}
	return nil
}

// DiskUsage reports exact file sizes for OLTP, OLAP, blobs, and their total.
func (s *Store) DiskUsage() (DiskUsageReport, error) {
	if s == nil {
		return DiskUsageReport{}, errors.New("storage: store is nil")
	}
	if s.OLTP == nil || s.OLAP == nil || s.Blobs == nil {
		return DiskUsageReport{}, errors.New("storage: store is not fully open")
	}

	oltpBytes, err := sumFileSizes(
		s.OLTP.path,
		s.OLTP.path+"-wal",
		s.OLTP.path+"-shm",
	)
	if err != nil {
		return DiskUsageReport{}, fmt.Errorf("measure sqlite disk usage: %w", err)
	}
	olapBytes, err := sumFileSizes(
		s.OLAP.path,
		s.OLAP.path+".wal",
	)
	if err != nil {
		return DiskUsageReport{}, fmt.Errorf("measure duckdb disk usage: %w", err)
	}
	blobStats, err := s.Blobs.Stats()
	if err != nil {
		return DiskUsageReport{}, fmt.Errorf("measure blob disk usage: %w", err)
	}

	report := DiskUsageReport{
		OLTPBytes: oltpBytes,
		OLAPBytes: olapBytes,
		BlobBytes: blobStats.Bytes,
	}
	report.TotalBytes = report.OLTPBytes + report.OLAPBytes + report.BlobBytes
	return report, nil
}

// Close releases all store resources.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}

	var errs []error
	if s.OLTP != nil {
		errs = append(errs, wrapCloseError("sqlite", s.OLTP.Close()))
	}
	if s.OLAP != nil {
		errs = append(errs, wrapCloseError("duckdb", s.OLAP.Close()))
	}
	if s.Blobs != nil {
		errs = append(errs, wrapCloseError("blobs", s.Blobs.Close()))
	}
	return errors.Join(errs...)
}

func sumFileSizes(paths ...string) (int64, error) {
	var total int64
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total, nil
}

func wrapCloseError(resource string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("close %s: %w", resource, err)
}
