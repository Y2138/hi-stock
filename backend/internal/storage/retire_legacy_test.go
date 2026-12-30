package storage

import (
	"context"
	"testing"
)

func TestRetireLegacyDataUpgradeAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// First open applies schema and records migration 241 on an empty database.
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("initial open: %v", err)
	}
	var recorded bool
	if err := s.OLTP.Reader.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = ?)`,
		retireLegacyTablesMigrationVersion,
	).Scan(&recorded); err != nil || !recorded {
		t.Fatalf("expected migration %d recorded on fresh db, recorded=%v err=%v", retireLegacyTablesMigrationVersion, recorded, err)
	}

	// Simulate a pre-241 database containing legacy rows and active rows.
	if _, err := s.OLTP.Exec(ctx, `DELETE FROM schema_migrations WHERE version = ?`, retireLegacyTablesMigrationVersion); err != nil {
		t.Fatalf("remove migration mark: %v", err)
	}
	legacyInserts := []string{
		`INSERT INTO portfolio_account(id, name, status) VALUES (1, '旧账户', 'active')`,
		`INSERT INTO portfolio_position(instrument_id, account_id, quantity, cost_price) VALUES (1, 1, 100, 10.5)`,
		`INSERT INTO workbench_pool_entry(id, pool, instrument_code, status) VALUES (1, 'attention', '000001.SZ', 'active')`,
		`INSERT INTO pool_attention_entry(id, instrument_id, status) VALUES (1, 1, 'active')`,
		`INSERT INTO pool_membership(id, instrument_id, pool) VALUES (1, 1, 'focus')`,
		`INSERT INTO pool_review_result(run_id, scope_type) VALUES (1, 'attention')`,
		`INSERT INTO daily_plan_playbook(id, target_date, item_kind) VALUES (1, '2026-12-01', 'watch')`,
		`INSERT INTO daily_plan_auction_assessment(id, source_job_run_id, code) VALUES (1, 1, '000001.SZ')`,
		`INSERT INTO auction_scope_assessment(id, target_date, target_key) VALUES (1, '2026-12-01', 'attention:1')`,
		`INSERT INTO intraday_position_risk(id, trade_date, code, risk) VALUES (1, '2026-12-01', '000001.SZ', 'none')`,
		`INSERT INTO candidate_selection_result(job_run_id, target_date, status) VALUES (1, '2026-12-01', 'done')`,
		`INSERT INTO strategy_candidate_shortlist(source_job_run_id, strategy_code, target_date) VALUES (1, 'swing', '2026-12-01')`,
		`INSERT INTO strategy_entry_signal(id, run_id, strategy_code, instrument_id) VALUES (1, 1, 'swing', 1)`,
		`INSERT INTO strategy_evaluation_run(id, strategy_code, phase, target_date) VALUES (1, 'swing', 'close', '2026-12-01')`,
	}
	for _, stmt := range legacyInserts {
		if _, err := s.OLTP.Exec(ctx, stmt); err != nil {
			t.Fatalf("insert legacy row (%s): %v", stmt, err)
		}
	}

	activeInserts := []string{
		`INSERT INTO workbench_watch_item(id, instrument_code, active, daily_enabled) VALUES (1, '002594.SZ', 1, 1)`,
		`INSERT INTO strategy_document(id, code, title, role) VALUES (1, 'keep_doc', '保留策略文档', 'ref')`,
		`INSERT INTO intraday_fetch_cache(id, trade_date, dataset_key, scope_hash) VALUES (1, '2026-12-30', 'board_lunch', 'active')`,
	}
	for _, stmt := range activeInserts {
		if _, err := s.OLTP.Exec(ctx, stmt); err != nil {
			t.Fatalf("insert active row (%s): %v", stmt, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close simulated old db: %v", err)
	}

	// Re-open triggers one-time cleanup of all 14 retired tables while keeping active tables intact.
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen for migration: %v", err)
	}
	for _, tbl := range retiredLegacyTables {
		var cnt int
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+tbl+`"`).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("expected retired table %s empty after migration, got %d", tbl, cnt)
		}
	}
	for _, tbl := range []string{"workbench_watch_item", "strategy_document", "intraday_fetch_cache"} {
		var cnt int
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+tbl+`"`).Scan(&cnt); err != nil {
			t.Fatalf("count retained table %s: %v", tbl, err)
		}
		if cnt != 1 {
			t.Fatalf("expected retained table %s count 1, got %d", tbl, cnt)
		}
	}
	if err := s.OLTP.Reader.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = ?)`,
		retireLegacyTablesMigrationVersion,
	).Scan(&recorded); err != nil || !recorded {
		t.Fatalf("expected migration %d recorded after upgrade, recorded=%v err=%v", retireLegacyTablesMigrationVersion, recorded, err)
	}

	// Idempotency: once version 241 is recorded, later compatibility fixtures survive re-open.
	if _, err := s.OLTP.Exec(ctx,
		`INSERT INTO workbench_pool_entry(id, pool, instrument_code, status) VALUES (99, 'attention', '600001.SH', 'active')`,
	); err != nil {
		t.Fatalf("insert post-migration fixture: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close after fixture insert: %v", err)
	}

	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen idempotency check: %v", err)
	}
	defer s.Close()
	var kept int
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM workbench_pool_entry WHERE id = 99`).Scan(&kept); err != nil {
		t.Fatalf("check fixture survival: %v", err)
	}
	if kept != 1 {
		t.Fatalf("expected post-migration fixture to survive re-open, got %d", kept)
	}
}
