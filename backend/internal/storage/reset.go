package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// TaskRunTableResetOrder lists the run-side tables cleared by ResetTaskRuns.
// Only scheduler/analysis execution records belong here: positions, accounts,
// market facts, agent configs and API keys must survive a task reset.
var TaskRunTableResetOrder = []string{
	"job_run",
	"data_job_run",
	"job_run_output",
	"run_timeline_event",
	"data_readiness",
	"task_submission",
	"research_shadow",
	"research_case_link",
	"research_pair",
	"research_trial_event",
	"research_trial",
	"research_outcome",
	"research_claim",
}

// TaskRunSequenceTables lists the run tables whose numbering restarts so the
// next inserted record is numbered #1 again.
var TaskRunSequenceTables = []string{
	"job_run",
	"data_job_run",
}

// ResetTaskRuns clears every task execution record and restarts run numbering
// at #1. It never touches positions, accounts, market data, agent definitions,
// prompts or settings.
func (s *Store) ResetTaskRuns(ctx context.Context) (map[string]int64, error) {
	if s == nil || s.OLTP == nil || s.OLTP.Writer == nil {
		return nil, errors.New("storage: sqlite is not open")
	}
	cleared := make(map[string]int64, len(TaskRunTableResetOrder))
	err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		for _, table := range TaskRunTableResetOrder {
			res, err := tx.ExecContext(ctx, "DELETE FROM "+table)
			if err != nil {
				return fmt.Errorf("clear %s: %w", table, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("count cleared %s: %w", table, err)
			}
			cleared[table] = n
		}
		if err := resetSequenceTables(ctx, tx, TaskRunSequenceTables); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cleared, nil
}

// NextRunID returns the id the next insert of table takes, honoring a pending
// restart requested by ResetTaskRuns. With no pending restart it reports 0.
func (s *Store) NextRunID(ctx context.Context, table string) (int64, error) {
	if !isTaskRunSequenceTable(table) {
		return 0, fmt.Errorf("storage: %q is not a run sequence table", table)
	}
	var next int64
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT next_id FROM scheduler_sequence_next WHERE name = ?`, table).Scan(&next)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return next, nil
}

// UseRunSequence reports that a run row was inserted with id and drops the
// pending restart so later inserts continue from the table's own numbering.
func (s *Store) UseRunSequence(ctx context.Context, table string) error {
	if !isTaskRunSequenceTable(table) {
		return fmt.Errorf("storage: %q is not a run sequence table", table)
	}
	_, err := s.OLTP.Exec(ctx, `DELETE FROM scheduler_sequence_next WHERE name = ?`, table)
	return err
}

func isTaskRunSequenceTable(table string) bool {
	for _, name := range TaskRunSequenceTables {
		if name == table {
			return true
		}
	}
	return false
}

// resetSequenceTables empties the AUTOINCREMENT bookkeeping of the run tables.
// Fresh databases populate sqlite_sequence; databases created before job_run
// used AUTOINCREMENT keep the counter in scheduler_sequence_next instead.
func resetSequenceTables(ctx context.Context, tx *sql.Tx, tables []string) error {
	var hasSQLiteSequence bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sqlite_sequence')`).Scan(&hasSQLiteSequence); err != nil {
		return fmt.Errorf("probe sqlite_sequence: %w", err)
	}
	for _, table := range tables {
		if hasSQLiteSequence {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name = ?`, table); err != nil {
				return fmt.Errorf("reset sqlite_sequence for %s: %w", table, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO scheduler_sequence_next(name, next_id) VALUES (?, 1)
			 ON CONFLICT(name) DO UPDATE SET next_id = 1`, table,
		); err != nil {
			return fmt.Errorf("reset scheduler sequence for %s: %w", table, err)
		}
	}
	return nil
}
