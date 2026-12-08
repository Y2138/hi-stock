package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/duckdb/duckdb-go/v2"
)

const (
	olapDatabaseName = "market.duckdb"
	compactTableName = "_market_bar_compact"
)

// DuckDBStore owns the DuckDB connector and connection pool.
type DuckDBStore struct {
	Connector *duckdb.Connector
	DB        *sql.DB

	path string
}

func openDuckDB(ctx context.Context, dataDir string) (*DuckDBStore, error) {
	path := filepath.Join(dataDir, olapDatabaseName)
	connector, err := duckdb.NewConnector(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open duckdb connector: %w", err)
	}

	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping duckdb: %w", err)
	}
	if _, err := db.ExecContext(ctx, "SET GLOBAL preserve_insertion_order=false; SET GLOBAL memory_limit='4GB'"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configure duckdb: %w", err)
	}
	if _, err := db.ExecContext(ctx, duckDBSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply duckdb schema: %w", err)
	}

	return &DuckDBStore{Connector: connector, DB: db, path: path}, nil
}

// WithAppender borrows a native DuckDB connection for a bulk append.
func (s *DuckDBStore) WithAppender(
	ctx context.Context,
	schema string,
	table string,
	fn func(app *duckdb.Appender) error,
) (err error) {
	if s == nil || s.Connector == nil {
		return errors.New("duckdb store is not open")
	}
	if fn == nil {
		return errors.New("duckdb appender callback is nil")
	}

	driverConn, err := s.Connector.Connect(ctx)
	if err != nil {
		return fmt.Errorf("connect duckdb appender: %w", err)
	}
	defer func() {
		err = errors.Join(err, driverConn.Close())
	}()

	app, err := duckdb.NewAppenderFromConn(driverConn, schema, table)
	if err != nil {
		return fmt.Errorf("create duckdb appender: %w", err)
	}
	defer func() {
		err = errors.Join(err, app.Close())
	}()

	if err := fn(app); err != nil {
		return err
	}
	return nil
}

// CompactMarketBar rewrites market_bar in query-optimal physical order and
// checkpoints the database.
func (s *DuckDBStore) CompactMarketBar(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("duckdb store is not open")
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin market_bar compaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	statements := []string{
		fmt.Sprintf(
			`CREATE OR REPLACE TABLE %q AS SELECT * FROM "market_bar" ORDER BY "freq", "instrument_id", "bar_date", "bar_time"`,
			compactTableName,
		),
		`DROP TABLE "market_bar"`,
		fmt.Sprintf(`ALTER TABLE %q RENAME TO "market_bar"`, compactTableName),
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("compact market_bar: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit market_bar compaction: %w", err)
	}
	if err := s.Checkpoint(ctx); err != nil {
		return fmt.Errorf("checkpoint compacted market_bar: %w", err)
	}
	return nil
}

// Checkpoint flushes DuckDB changes to disk.
func (s *DuckDBStore) Checkpoint(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("duckdb store is not open")
	}
	if _, err := s.DB.ExecContext(ctx, "CHECKPOINT"); err != nil {
		return fmt.Errorf("checkpoint duckdb: %w", err)
	}
	return nil
}

// Close closes the DuckDB pool, which also closes its connector.
func (s *DuckDBStore) Close() error {
	if s == nil {
		return nil
	}
	if s.DB != nil {
		return s.DB.Close()
	}
	if s.Connector != nil {
		return s.Connector.Close()
	}
	return nil
}

var _ driver.Connector = (*duckdb.Connector)(nil)
