package executor

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

func freezePool(ctx context.Context, store *storage.Store, day, scope string) ([]poolSource, error) {
	var open bool
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=CAST(? AS DATE)`, day).Scan(&open); err != nil {
		return nil, err
	}
	if !open {
		return nil, errors.New("NOT_TRADING_DAY")
	}
	var prev string
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT COALESCE(CAST(MAX(trade_date) AS VARCHAR),'') FROM market_trading_day WHERE is_open AND trade_date<CAST(? AS DATE)`, day).Scan(&prev); err != nil {
		return nil, err
	}
	query := `SELECT id,instrument_code,agent_id,agent_version_id,COALESCE(review_baseline_version_id,agent_version_id),status,COALESCE(review_owner,'source_agent'),COALESCE(evidence,''),COALESCE(invalidation,''),updated_at FROM workbench_pool_entry WHERE pool='attention'`
	// A daily price break cannot invalidate a business thesis.
	query += " AND entry_origin IS NOT 'value_confirmed'"
	args := []any{}
	if scope == "global" {
		query += " AND status<>'invalidated'"
	} else {
		id, err := strconv.ParseInt(strings.TrimPrefix(scope, "entry:"), 10, 64)
		if err != nil || id < 1 {
			return nil, errors.New("POOL_SCOPE_INVALID")
		}
		query += " AND id=?"
		args = append(args, id)
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, query+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	entries := []poolSource{}
	for rows.Next() {
		var s poolSource
		if err = rows.Scan(&s.ID, &s.Code, &s.Agent, &s.Version, &s.Baseline, &s.Status, &s.Owner, &s.Evidence, &s.Invalidation, &s.Updated); err != nil {
			rows.Close()
			return nil, err
		}
		entries = append(entries, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if scope != "global" && len(entries) != 1 {
		return nil, sql.ErrNoRows
	}
	for i := range entries {
		s := &entries[i]
		if err = resolvePoolReviewer(ctx, store, s); err != nil {
			return nil, err
		}
		if prev == "" {
			continue
		}
		bars, e := store.OLAP.DB.QueryContext(ctx, `SELECT i.code,CAST(b.bar_date AS VARCHAR),b.close,b.prev_close,COALESCE(b.channel,''),COALESCE(CAST(b.bar_time AS VARCHAR),''),COALESCE(CAST(b.fetched_at AS VARCHAR),'') FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.freq='day' AND b.bar_date IN (CAST(? AS DATE),CAST(? AS DATE)) AND b.close>0 QUALIFY ROW_NUMBER() OVER(PARTITION BY b.bar_date ORDER BY b.fetched_at DESC NULLS LAST)=1 ORDER BY b.bar_date DESC`, s.Code, day, prev)
		if e != nil {
			return nil, e
		}
		for bars.Next() {
			var f poolFact
			if e = bars.Scan(&f.Code, &f.Date, &f.Close, &f.PrevClose, &f.Channel, &f.BarTime, &f.Fetched); e != nil {
				bars.Close()
				return nil, e
			}
			s.Facts = append(s.Facts, f)
		}
		e = bars.Err()
		bars.Close()
		if e != nil {
			return nil, e
		}
		if len(s.Facts) > 0 {
			s.Captured = time.Now().UTC().Format(time.RFC3339Nano)
		}
	}
	return entries, nil
}
func resolvePoolReviewer(ctx context.Context, store *storage.Store, s *poolSource) error {
	s.Reviewer = "none"
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT version_no FROM agent_version WHERE id=?`, s.Baseline).Scan(&s.BaselineNo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var status string
	var latest int64
	err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT status,COALESCE((SELECT MAX(version_no) FROM agent_version WHERE agent_id=a.id),0) FROM agent a WHERE id=?`, s.Agent).Scan(&status, &latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	id := s.Agent
	reviewer := "source_agent"
	if s.Owner == "main_agent" || status != "enabled" || latest == 0 || latest != s.BaselineNo {
		reviewer = "main_agent"
		err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM agent WHERE is_main=1 AND status='enabled' LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT v.id,v.version_no,COALESCE(v.model_id,0),COALESCE(p.content,''),COALESCE(w.content,'') FROM agent_version v LEFT JOIN job_prompt_revision p ON p.id=v.prompt_revision_id LEFT JOIN agent_task_prompt ap ON ap.agent_id=v.agent_id AND ap.task_code=? LEFT JOIN job_definition d ON d.code=? LEFT JOIN job_prompt j ON j.id=COALESCE(ap.prompt_id,d.prompt_id) LEFT JOIN job_prompt_revision w ON w.id=j.current_revision_id WHERE v.agent_id=? ORDER BY v.version_no DESC,v.id DESC LIMIT 1`, poolTask, poolTask, id).Scan(&s.ReviewerVersion, &s.VersionNo, &s.Model, &s.Prompt, &s.Workflow)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.Model == 0 {
		return nil
	}
	s.Prompt, err = store.Blobs.Resolve(s.Prompt)
	if err != nil {
		return err
	}
	s.Workflow, err = store.Blobs.Resolve(s.Workflow)
	if err != nil {
		return err
	}
	s.ReviewerID = id
	s.Reviewer = reviewer
	return nil
}
