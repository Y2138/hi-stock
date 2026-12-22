package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrSectorRerunUnavailable = errors.New("当日盘后定时板块任务未失败、已补跑或正在运行，不能正式补跑")

// SectorRerunSource is shared by the read-only preview and the scheduler's
// insert transaction. now is the local exchange time, never a client date.
func SectorRerunSource(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, now time.Time) (int64, string, error) {
	day := now.Format(time.DateOnly)
	closeAt := time.Date(now.Year(), now.Month(), now.Day(), 15, 0, 0, 0, now.Location())
	if now.Before(closeAt) {
		return 0, "", ErrSectorRerunUnavailable
	}
	var id int64
	var scheduled string
	err := db.QueryRowContext(ctx, `SELECT r.id, r.scheduled_for FROM job_run r JOIN job_definition d ON d.id=r.job_id
		WHERE d.code='workbench_sector_analysis' AND r.target_date=? AND r.status='failed'
		AND r.trigger_kind='cron' AND r.session_phase='postclose' AND r.scope_key='global'
		AND r.formal=1 AND r.side_effect_policy='full' AND r.supersedes_run_id IS NULL
		AND COALESCE(r.force_refresh,0)=0 AND COALESCE(r.evidence_replay_only,0)=0
		AND julianday(r.scheduled_for) BETWEEN julianday(?) AND julianday(?)
		AND NOT EXISTS (SELECT 1 FROM job_run j LEFT JOIN analysis_run_index i ON i.run_id=j.id
			WHERE j.job_id=r.job_id AND j.target_date=r.target_date AND (i.formal=1
			OR j.status IN ('prechecking','running','acquiring')
			OR (j.trigger_kind='cron' AND (j.supersedes_run_id IS NOT NULL OR j.status='success'))))
		ORDER BY r.id DESC LIMIT 1`, day, closeAt.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339Nano)).Scan(&id, &scheduled)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrSectorRerunUnavailable
	}
	return id, scheduled, err
}
