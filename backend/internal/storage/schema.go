// Package storage provides the dual-engine persistence layer for the stock
// workbench: SQLite for OLTP rows, DuckDB for market facts, and content-addressed
// Zstd blobs for large payloads.
package storage

import _ "embed"

//go:embed schema_sqlite.sql
var sqliteSchemaSQL string

//go:embed schema_duckdb.sql
var duckDBSchemaSQL string

// DuckDBTables lists the columnar tables created in DuckDB.
var DuckDBTables = []string{
	"fundamental_snapshot",
	"market_bar",
	"market_board_membership",
	"market_concept_snapshot_member",
	"market_corporate_action",
	"market_dragon_tiger_entry",
	"market_factor_observation",
	"market_fund_daily",
	"market_futures_daily_detail",
	"market_instrument",
	"market_limit_event",
	"market_stock_character_latest",
	"market_trading_day",
	"valuation_snapshot",
}

// MirroredTables lists SQLite dimension tables copied into DuckDB.
var MirroredTables = []string{
	"market_instrument",
	"market_trading_day",
}

// DroppedIndicatorTables lists historical indicator tables deliberately not
// migrated. Indicators are calculated on demand from market bars.
var DroppedIndicatorTables = []string{
	"market_indicator_value",
	"market_indicator_run",
	"market_indicator_dirty",
	"market_stock_character_metric",
}
