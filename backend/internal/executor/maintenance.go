package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// PrivateBackup implements ops_private_backup. Inject the verified exporter
// from the same ops API that owns HTTP export/restore; nil fails closed.
func PrivateBackup(export func(context.Context) (ops.VolumeSnapshotInfo, error)) scheduler.JobHandler {
	return func(ctx context.Context, _ int64, input map[string]any) (string, error) {
		if simulation, _ := input["simulation"].(bool); simulation {
			return "", errors.New("模拟运行禁止导出私有备份")
		}
		if export == nil {
			return "", errors.New("私有备份未装配：需要导出权限")
		}
		info, err := export(ctx)
		if err != nil {
			return "", fmt.Errorf("私有备份导出或校验失败: %w", err)
		}
		return fmt.Sprintf("## 私有备份\n- 文件：`%s`\n- 体积：%d 字节\n- 创建时间：%s\n- 已核对归档与 SHA-256：`%s`\n- 未恢复、删除历史备份或分发。\n",
			info.Filename, info.SizeBytes, info.CreatedAt, info.SHA256), nil
	}
}

// IndicatorsRefresh refreshes missing or stale target-day stock/ETF profiles.
func IndicatorsRefresh(store *storage.Store) scheduler.JobHandler {
	return indicatorMaintenance(store, false)
}

// FullIndicators recomputes profiles for all stocks/ETFs with stored daily bars
// through the target day. Go calculates ordinary indicators on read, not via a dirty queue.
func FullIndicators(store *storage.Store) scheduler.JobHandler {
	return indicatorMaintenance(store, true)
}

func indicatorMaintenance(store *storage.Store, full bool) scheduler.JobHandler {
	return func(ctx context.Context, _ int64, input map[string]any) (string, error) {
		date, _ := input["target_date"].(string)
		if date == "" {
			return "", errors.New("缺少指标刷新目标日 target_date")
		}
		if parsed, err := time.Parse(time.DateOnly, date); err != nil || parsed.Format(time.DateOnly) != date {
			return "", errors.New("指标刷新目标日必须是有效 YYYY-MM-DD")
		}
		if store == nil || store.OLAP == nil {
			return "", errors.New("指标刷新未装配 DuckDB")
		}
		force, _ := input["force_refresh"].(bool)
		simulation, _ := input["simulation"].(bool)
		return refreshCharacterCache(ctx, store.OLAP.DB, date, full, full || force, simulation)
	}
}

// Use the migration's six-year warmup and the same trusted ComputeSeries path.
// Keep only one series of raw bars in Go; buffer one small cache row per symbol
// so the read cursor can close before writing on the same transaction snapshot.
func refreshCharacterCache(ctx context.Context, db *sql.DB, date string, full, force, simulation bool) (string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		WITH targets AS (
			SELECT b.instrument_id, max(b.bar_date) AS as_of
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE b.freq = 'day' AND i.kind IN ('stock', 'etf')
			  AND b.bar_date <= ?::DATE AND (? OR b.bar_date = ?::DATE)
			GROUP BY b.instrument_id
		), scoped AS (
			SELECT t.instrument_id, t.as_of, i.code, i.kind,
			       CASE WHEN c.as_of_date > t.as_of THEN 'newer'
			            WHEN NOT ? AND c.as_of_date = t.as_of
			                 AND c.calculation_version = ? AND COALESCE(c.profile_json, '') <> ''
			                 AND (c.updated_at >= max(b.fetched_at) OR max(b.fetched_at) IS NULL) THEN 'current'
			            ELSE 'compute' END AS action
			FROM targets t JOIN market_instrument i ON i.id = t.instrument_id
			LEFT JOIN market_stock_character_latest c ON c.instrument_id = t.instrument_id
			JOIN market_bar b ON b.instrument_id = t.instrument_id AND b.freq = 'day'
			  AND b.bar_date BETWEEN t.as_of - INTERVAL 6 YEAR AND t.as_of
			GROUP BY t.instrument_id, t.as_of, i.code, i.kind,
			         c.as_of_date, c.calculation_version, c.profile_json, c.updated_at
		)
		SELECT s.instrument_id, s.code, s.kind, CAST(s.as_of AS VARCHAR), s.action,
		       CAST(b.bar_date AS VARCHAR), b.open, b.high, b.low, b.close, b.volume, b.adjustment
		FROM scoped s LEFT JOIN market_bar b ON s.action = 'compute' AND b.instrument_id = s.instrument_id
		  AND b.freq = 'day' AND b.bar_date BETWEEN s.as_of - INTERVAL 6 YEAR AND s.as_of
		ORDER BY s.instrument_id, b.bar_date, b.fetched_at DESC NULLS LAST, b.bar_time DESC NULLS LAST`,
		date, full, date, force, indicators.StockCharacterCalculationVersion)
	if err != nil {
		return "", fmt.Errorf("读取指标重算范围: %w", err)
	}
	defer rows.Close()

	type cacheRow struct {
		id      int64
		asOf    string
		profile string
		result  *indicators.SeriesResult
	}
	var pending []cacheRow
	var bars []indicators.BarInput
	var gaps []string
	var id int64
	var code, asOf string
	var candidates, current, newer, untrusted int
	compute := func() error {
		if len(bars) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := indicators.ComputeSeries(bars, "day", true)
		bars = bars[:0]
		if err != nil || result.Status != "success" || result.Profile == nil || result.Defense == nil {
			untrusted++
			if len(gaps) < 5 {
				reason := "无可信股性画像"
				if err != nil {
					reason = err.Error()
				} else if len(result.Gaps) > 0 {
					reason = result.Gaps[0].Reason
				}
				gaps = append(gaps, code+"："+reason)
			}
			return nil
		}
		data, err := json.Marshal(result.Profile)
		if err != nil {
			return err
		}
		// Only the profile and defense metrics persist; do not retain the series.
		result.Points = nil
		pending = append(pending, cacheRow{id, asOf, string(data), result})
		return nil
	}
	for rows.Next() {
		var nextID int64
		var nextCode, nextAsOf, kind, action string
		var barDate, adjustment sql.NullString
		var o, h, l, c, volume *float64
		if err := rows.Scan(&nextID, &nextCode, &kind, &nextAsOf, &action,
			&barDate, &o, &h, &l, &c, &volume, &adjustment); err != nil {
			return "", err
		}
		if candidates == 0 || id != nextID {
			if err := compute(); err != nil {
				return "", err
			}
			id, code, asOf = nextID, nextCode, nextAsOf
			candidates++
		}
		switch action {
		case "newer":
			newer++
		case "current":
			current++
		default:
			// One daily bar per date: latest ingestion, then latest bar time.
			if len(bars) == 0 || bars[len(bars)-1].BarDate != barDate.String {
				bars = append(bars, indicators.BarInput{BarDate: barDate.String, Kind: kind,
					Open: priceOrNaN(o), High: priceOrNaN(h), Low: priceOrNaN(l), Close: priceOrNaN(c), Volume: volume,
					Adjustment: adjustment.String})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if err := compute(); err != nil {
		return "", err
	}
	if candidates == 0 {
		return "", fmt.Errorf("%s 缺少所需的股票或 ETF 已入库日线，无法刷新股性缓存", date)
	}

	written := 0
	if !simulation && len(pending) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO market_stock_character_latest
				(instrument_id, as_of_date, calculation_version, input_row_count, event_count,
				 recovered_count, recovery_rate, stage, stock_character, profile_json, updated_at)
			VALUES (?, ?::DATE, ?, ?, ?, ?, ?, ?, ?, ?, now())
			ON CONFLICT (instrument_id) DO UPDATE SET
				as_of_date = excluded.as_of_date, calculation_version = excluded.calculation_version,
				input_row_count = excluded.input_row_count, event_count = excluded.event_count,
				recovered_count = excluded.recovered_count, recovery_rate = excluded.recovery_rate,
				stage = excluded.stage, stock_character = excluded.stock_character,
				profile_json = excluded.profile_json, updated_at = excluded.updated_at
			WHERE market_stock_character_latest.as_of_date IS NULL
			   OR market_stock_character_latest.as_of_date <= excluded.as_of_date`)
		if err != nil {
			return "", err
		}
		defer stmt.Close()
		for _, row := range pending {
			d, p := row.result.Defense, row.result.Profile
			res, err := stmt.ExecContext(ctx, row.id, row.asOf, indicators.StockCharacterCalculationVersion,
				d.InputRowCount, d.EventCount, d.RecoveredCount, d.RecoveryRate, p.Stage, p.StockCharacter, row.profile)
			if err != nil {
				return "", fmt.Errorf("更新股性缓存: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return "", err
			}
			written += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}

	scope := "目标日股票/ETF"
	if full {
		scope = "截至目标日全量股票/ETF"
	}
	if !simulation {
		newer += len(pending) - written
	}
	md := fmt.Sprintf("## 日线指标与股性缓存\n- 目标日：%s；范围：%s\n- 候选 %d；重算 %d；写入 %d；复用 %d；保留较新缓存 %d；不可信 %d。\n- 仅使用已入库日线；常规指标按需读取，不入队、不持久化指标明细。\n",
		date, scope, candidates, len(pending), written, current, newer, untrusted)
	if simulation {
		md += "- 模拟运行，未写入缓存。\n"
	}
	if untrusted > 0 {
		message := fmt.Sprintf("%d 个序列不可信：%s", untrusted, strings.Join(gaps, "；"))
		if len(pending)+current+newer > 0 {
			return md + "- " + message + "\n", nil
		}
		return md, errors.New(message)
	}
	return md, nil
}

func priceOrNaN(value *float64) float64 {
	if value == nil {
		return math.NaN()
	}
	return *value
}
