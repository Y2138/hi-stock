package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	retireLegacyTablesMigrationVersion = 241
	retireLegacyTablesMigrationName    = "清理已下线持仓、关注池与旧计划策略残留数据"
)

// retiredLegacyTables lists tables from retired features (positions, accounts,
// pool, entry checks, old daily plans and legacy strategies) that have no active
// write paths. Table schemas stay intact for read-only historical compatibility.
var retiredLegacyTables = []string{
	"portfolio_position",
	"portfolio_account",
	"workbench_pool_entry",
	"pool_attention_entry",
	"pool_membership",
	"pool_review_result",
	"daily_plan_playbook",
	"daily_plan_auction_assessment",
	"auction_scope_assessment",
	"intraday_position_risk",
	"candidate_selection_result",
	"strategy_candidate_shortlist",
	"strategy_entry_signal",
	"strategy_evaluation_run",
}

// RetireLegacyData performs a one-time idempotent DELETE over retired legacy
// tables, recorded in schema_migrations so it runs once per database and never
// interferes with compatibility fixtures added after migration.
func RetireLegacyData(ctx context.Context, store *SQLiteStore) error {
	return store.WithTx(ctx, func(tx *sql.Tx) error {
		var applied bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = ?)`,
			retireLegacyTablesMigrationVersion,
		).Scan(&applied); err != nil {
			return fmt.Errorf("check migration %d: %w", retireLegacyTablesMigrationVersion, err)
		}
		if applied {
			return nil
		}

		for _, table := range retiredLegacyTables {
			var exists bool
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`,
				table,
			).Scan(&exists); err != nil {
				return fmt.Errorf("probe table %s: %w", table, err)
			}
			if !exists {
				continue
			}
			quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+quoted); err != nil {
				return fmt.Errorf("clear retired table %s: %w", table, err)
			}
		}

		sum := sha256.Sum256([]byte(strings.Join(retiredLegacyTables, ",")))
		digest := hex.EncodeToString(sum[:])
		appliedAt := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, name, sha256, applied_at) VALUES (?, ?, ?, ?)`,
			retireLegacyTablesMigrationVersion,
			retireLegacyTablesMigrationName,
			digest,
			appliedAt,
		); err != nil {
			return fmt.Errorf("record migration %d: %w", retireLegacyTablesMigrationVersion, err)
		}
		return nil
	})
}
