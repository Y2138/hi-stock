package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

const (
	oltpDatabaseName = "oltp.db"
	sqliteDriverName = "sqlite"
)

// SQLiteStore owns separate writer and reader pools over one WAL database.
type SQLiteStore struct {
	Writer *sql.DB
	Reader *sql.DB

	path    string
	writeMu sync.Mutex
}

func openSQLite(ctx context.Context, dataDir string) (*SQLiteStore, error) {
	path := filepath.Join(dataDir, oltpDatabaseName)

	writer, err := sql.Open(sqliteDriverName, sqliteDSN(path, false))
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite writer: %w", err)
	}

	store := &SQLiteStore{Writer: writer, Reader: nil, path: path}
	if _, err := store.Exec(ctx, sqliteSchemaSQL); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("apply sqlite schema: %w", err)
	}
	if err := SeedResearchTopics(ctx, store); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("seed research topics: %w", err)
	}
	if err := SeedResearchAgents(ctx, store); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("seed research agents: %w", err)
	}
	if err := RetireLegacyData(ctx, store); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("retire legacy data: %w", err)
	}

	reader, err := sql.Open(sqliteDriverName, sqliteDSN(path, true))
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	reader.SetMaxOpenConns(8)
	reader.SetMaxIdleConns(8)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite reader: %w", err)
	}
	store.Reader = reader

	return store, nil
}

func sqliteDSN(path string, readOnly bool) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := u.Query()
	for _, pragma := range []string{
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"busy_timeout(10000)",
		"cache_size(-65536)",
		"temp_store(MEMORY)",
		"mmap_size(268435456)",
		"foreign_keys(OFF)",
	} {
		query.Add("_pragma", pragma)
	}
	if readOnly {
		query.Add("_pragma", "query_only(1)")
	}
	u.RawQuery = query.Encode()
	return u.String()
}

// WithTx runs fn inside a serialized write transaction.
func (s *SQLiteStore) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s == nil || s.Writer == nil {
		return errors.New("sqlite store is not open")
	}
	if fn == nil {
		return errors.New("sqlite transaction callback is nil")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sqlite transaction: %w", err)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = tx.Rollback()
			panic(recovered)
		}
	}()

	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("commit sqlite transaction: %w", err)
	}
	return nil
}

// Exec serializes a write through the single writer connection.
func (s *SQLiteStore) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if s == nil || s.Writer == nil {
		return nil, errors.New("sqlite store is not open")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.Writer.ExecContext(ctx, query, args...)
}

// Checkpoint truncates the SQLite write-ahead log.
func (s *SQLiteStore) Checkpoint(ctx context.Context) error {
	if s == nil || s.Writer == nil {
		return errors.New("sqlite store is not open")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.Writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("checkpoint sqlite wal: %w", err)
	}
	return nil
}

// Close closes both SQLite pools.
func (s *SQLiteStore) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.Reader != nil {
		errs = append(errs, s.Reader.Close())
	}
	if s.Writer != nil {
		errs = append(errs, s.Writer.Close())
	}
	return errors.Join(errs...)
}
