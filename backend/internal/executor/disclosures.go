package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// A daily directory and its receipt commit together. Never publish a truncated day.
func SyncDisclosures(ctx context.Context, s *storage.Store, day string) (map[string]any, error) {
	start := time.Now().UTC()
	items, n, err := datasource.FetchCNInfoDay(ctx, day)
	return recordDisclosures(ctx, s, day, start, items, n, err)
}

func SyncReports(ctx context.Context, s *storage.Store, day string) (map[string]any, error) {
	start := time.Now().UTC()
	items, n, err := datasource.FetchCNInfoReports(ctx, day)
	return recordDirectory(ctx, s, day, start, items, n, err, "cninfo_reports")
}

func recordDisclosures(ctx context.Context, s *storage.Store, day string, start time.Time, items []datasource.Disclosure, total int, fetchErr error) (map[string]any, error) {
	return recordDirectory(ctx, s, day, start, items, total, fetchErr, "cninfo")
}

func recordDirectory(ctx context.Context, s *storage.Store, day string, start time.Time, items []datasource.Disclosure, total int, fetchErr error, channel string) (map[string]any, error) {
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	status := "success"
	gaps := []string{}
	if fetchErr != nil || total < len(items) {
		status = "failed"
		gaps = append(gaps, "来源请求失败或清单不完整，未写入任何公告")
		items = nil
	}
	summary := map[string]any{"pipeline": "disclosure_day", "date": day, "source_count": total, "accepted": len(items), "status": status}
	summary["reports_only"] = channel == "cninfo_reports"
	if channel=="cninfo_stock"{summary["pipeline"]="stock_discovery"}
	meta, _ := json.Marshal(summary)
	gapJSON, _ := json.Marshal(gaps)
	var id, added int64
	err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO market_fetch_run(channel,scope,rows_written,gaps,started_at,finished_at) VALUES(?,?,0,?,?,?) RETURNING id`, channel, string(meta), string(gapJSON), start.Format(time.RFC3339Nano), stamp).Scan(&id); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, x := range items {
			if x.Day != day || x.Code == "" || x.ID == "" || x.Title == "" || x.URL == "" {
				return errors.New("公告身份或日期无效")
			}
			res, err := stmt.ExecContext(ctx, x.Code, x.ID, x.Day, x.Title, x.URL, x.Kind, x.Period, stamp, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			added += n
		}
		_, err = tx.ExecContext(ctx, `UPDATE market_fetch_run SET rows_written=? WHERE id=?`, added, id)
		return err
	})
	summary["fetch_run_id"], summary["rows_written"], summary["gaps"] = id, added, gaps
	return summary, err
}

// A notice is not proof of provider readiness. Keep it pending until that exact
// period has a matching report version, never just the latest quarter.
func MatchDisclosures(ctx context.Context, s *storage.Store, day string, codes []string, result map[string]any) ([]string, error) {
	pending := []string{}
	gaps, _ := result["gaps"].([]valueGap)
	for _, code := range codes {
		rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT id,report_period FROM company_disclosure WHERE code=? AND disclosure_day=? AND report_period<>'' AND financial_run_id IS NULL`, code, day)
		if err != nil {
			return nil, err
		}
		periods := map[int64]string{}
		for rows.Next() {
			var id int64
			var period string
			if err := rows.Scan(&id, &period); err != nil {
				rows.Close()
				return nil, err
			}
			periods[id] = period
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for id, period := range periods {
			blocked := false
			for _, g := range gaps {
				if g.Code == "*" || g.Code == code && (g.Domain == period || g.Domain == "" || g.Domain == "fundamental") {
					blocked = true
				}
			}
			var ok bool
			if !blocked {
				err = s.OLAP.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM fundamental_snapshot f JOIN market_instrument i ON i.id=f.instrument_id WHERE i.code=? AND i.kind='stock' AND f.report_period=?::DATE AND f.as_of_date>=?::DATE AND f.source='hithink' AND json_extract_string(try_cast(f.raw_summary AS JSON),'disclosure_date_basis')='reported' AND json_extract_string(try_cast(f.raw_summary AS JSON),'deducted_parent_profit') IS NOT NULL)`, code, period, day).Scan(&ok)
				if err != nil {
					return nil, err
				}
			}
			if !ok {
				pending = append(pending, code+":"+period)
				continue
			}
			if _, err := s.OLTP.Exec(ctx, `UPDATE company_disclosure SET financial_run_id=? WHERE id=? AND financial_run_id IS NULL`, result["fetch_run_id"], id); err != nil {
				return nil, err
			}
		}
	}
	return pending, nil
}
