package executor

import (
	"context"
	"database/sql"
	"errors"
	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
	"time"
)

func valueBarCoverage(ctx context.Context, store *storage.Store, id int64, date string) (int, bool, error) {
	var n int
	var current bool
	err := store.OLAP.DB.QueryRowContext(ctx, `SELECT count(DISTINCT bar_date),coalesce(bool_or(bar_date=CAST(? AS DATE)),false) FROM market_bar WHERE instrument_id=? AND freq='day' AND close>0 AND bar_date<=CAST(? AS DATE)`, date, id, date).Scan(&n, &current)
	return n, current, err
}

func storeValueFundamental(ctx context.Context, db *sql.DB, id int64, q *datasource.FundamentalQuote, ts string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT min(id) FROM fundamental_snapshot WHERE instrument_id=? AND as_of_date=CAST(? AS DATE) AND report_period=CAST(? AS DATE)`, id, q.AsOfDate, q.ReportPeriod).Scan(&existing); err != nil {
		return err
	}
	if !existing.Valid {
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0)+1 FROM fundamental_snapshot`).Scan(&existing.Int64); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `DELETE FROM fundamental_snapshot WHERE instrument_id=? AND as_of_date=CAST(? AS DATE) AND report_period=CAST(? AS DATE)`, id, q.AsOfDate, q.ReportPeriod); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO fundamental_snapshot(id,instrument_id,as_of_date,report_period,revenue,net_profit,operating_cashflow,roe,gross_margin,debt_ratio,source,raw_summary,created_at) VALUES (?,?,CAST(? AS DATE),CAST(? AS DATE),?,?,?,?,?,?,'hithink',?,CAST(? AS TIMESTAMPTZ))`, existing.Int64, id, q.AsOfDate, q.ReportPeriod, q.Revenue, q.NetProfit, q.OperatingCashflow, q.ROE, q.GrossMargin, q.DebtRatio, q.RawSummary, ts); err != nil {
		return err
	}
	return tx.Commit()
}
func storeValueValuation(ctx context.Context, db *sql.DB, id int64, q datasource.ValuationQuote, ts string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT min(id) FROM valuation_snapshot WHERE instrument_id=? AND as_of_date=CAST(? AS DATE)`, id, q.AsOfDate).Scan(&existing); err != nil {
		return err
	}
	if existing.Valid {
		if _, err := tx.ExecContext(ctx, `UPDATE valuation_snapshot SET pe_ttm=?,pb=?,ps_ttm=?,source='hithink',raw_summary=?,created_at=CAST(? AS TIMESTAMPTZ) WHERE id=?`, q.PeTTM, q.PB, q.PsTTM, q.RawSummary, ts, existing.Int64); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO valuation_snapshot(id,instrument_id,as_of_date,pe_ttm,pb,ps_ttm,source,raw_summary,created_at) SELECT coalesce(max(id),0)+1,?,CAST(? AS DATE),?,?,?,'hithink',?,CAST(? AS TIMESTAMPTZ) FROM valuation_snapshot`, id, q.AsOfDate, q.PeTTM, q.PB, q.PsTTM, q.RawSummary, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func syncValueActions(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, c valueCandidate, target string, now time.Time) (int, error) {
	var checked, latest, status sql.NullString
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT last_checked_at,latest_ex_date,status FROM market_corporate_action_sync_state WHERE instrument_id=?`, c.ID).Scan(&checked, &latest, &status)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if t, e := time.Parse(time.RFC3339Nano, checked.String); e == nil && !t.After(now) && now.Sub(t) < 6*24*time.Hour && status.String != "failed" {
		return 0, nil
	}
	from := "2017-01-01"
	if latest.Valid {
		t, e := time.Parse(time.DateOnly, latest.String)
		if e != nil {
			return 0, e
		}
		from = t.AddDate(0, 0, 1).Format(time.DateOnly)
	}
	if from > target {
		return 0, nil
	}
	ts := now.UTC().Format(time.RFC3339Nano)
	actions, err := client.FetchCorporateActions(ctx, c.Code, from, target)
	state := "success"
	if len(actions) == 0 {
		state = "empty"
	}
	if err != nil {
		state = "failed"
	} else {
		tx, e := store.OLAP.DB.BeginTx(ctx, nil)
		if e != nil {
			return 0, e
		}
		defer tx.Rollback()
		for _, a := range actions {
			_, e = tx.ExecContext(ctx, `INSERT INTO market_corporate_action(instrument_id,ex_date,dividend_per_share,bonus_per_share,rights_ratio,rights_price,source,raw_summary,fetched_at) VALUES (?,CAST(? AS DATE),?,?,?,?,'hithink',?,CAST(? AS TIMESTAMPTZ)) ON CONFLICT(instrument_id,ex_date) DO UPDATE SET dividend_per_share=excluded.dividend_per_share,bonus_per_share=excluded.bonus_per_share,rights_ratio=excluded.rights_ratio,rights_price=excluded.rights_price,source=excluded.source,raw_summary=excluded.raw_summary,fetched_at=excluded.fetched_at`, c.ID, a.ExDate, a.Dividend, a.Bonus, a.RightsRatio, a.RightsPrice, a.RawSummary, ts)
			if e != nil {
				return 0, e
			}
		}
		if e = tx.Commit(); e != nil {
			return 0, e
		}
		if len(actions) > 0 {
			latest = sql.NullString{String: actions[len(actions)-1].ExDate, Valid: true}
		}
	}
	var message any
	if err != nil {
		message = err.Error()
	}
	e := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO market_corporate_action_sync_state(instrument_id,last_checked_at,latest_ex_date,status,last_error,updated_at) VALUES (?,?,?,?,?,?) ON CONFLICT(instrument_id) DO UPDATE SET last_checked_at=excluded.last_checked_at,latest_ex_date=coalesce(excluded.latest_ex_date,market_corporate_action_sync_state.latest_ex_date),status=excluded.status,last_error=excluded.last_error,updated_at=excluded.updated_at`, c.ID, ts, latest, state, message, ts)
		return e
	})
	return len(actions), errors.Join(err, e)
}
