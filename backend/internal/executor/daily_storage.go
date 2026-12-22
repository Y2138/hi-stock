package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func dailyScope(ctx context.Context, store *storage.Store) ([]dailyTicker, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH minute_codes AS (
   SELECT upper(trim(instrument_code)) AS code FROM workbench_pool_entry WHERE status='active'
   UNION SELECT upper(trim(instrument_code)) FROM workbench_watch_item WHERE active AND daily_enabled
 )
 SELECT i.id,i.code,i.kind,
   (i.kind='stock' AND COALESCE(i.lifecycle_status,'')='active') OR
     EXISTS(SELECT 1 FROM market_board b WHERE b.instrument_id=i.id AND b.active),
   EXISTS(SELECT 1 FROM minute_codes m WHERE m.code=i.code)
 FROM market_instrument i
 WHERE i.kind IN ('stock','index','board','sector')
 UNION ALL SELECT 0,m.code,'',0,1 FROM minute_codes m
 WHERE m.code<>'' AND NOT EXISTS(SELECT 1 FROM market_instrument i WHERE i.code=m.code)
 ORDER BY 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byCode := map[string]dailyTicker{}
	for rows.Next() {
		var s dailyTicker
		var kind string
		if err := rows.Scan(&s.id, &s.code, &kind, &s.day, &s.minute); err != nil {
			return nil, err
		}
		s.stock = kind == "stock"
		if slices.Contains(dailyIndices, s.code) {
			s.day, s.minute = true, true
			if kind != "index" {
				s.id = 0
			}
		}
		if s.day || s.minute {
			byCode[s.code] = s
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, code := range dailyIndices {
		if _, ok := byCode[code]; !ok {
			byCode[code] = dailyTicker{code: code, day: true, minute: true}
		}
	}
	dims, err := store.OLAP.DB.QueryContext(ctx, `SELECT id,code FROM market_instrument`)
	if err != nil {
		return nil, err
	}
	defer dims.Close()
	for dims.Next() {
		var id int64
		var code string
		if err := dims.Scan(&id, &code); err != nil {
			return nil, err
		}
		if s, ok := byCode[code]; ok && id != 0 && s.id == id {
			s.mirrored = true
			byCode[code] = s
		}
	}
	if err := dims.Err(); err != nil {
		return nil, err
	}
	result := make([]dailyTicker, 0, len(byCode))
	for _, s := range byCode {
		result = append(result, s)
	}
	slices.SortFunc(result, func(a, b dailyTicker) int { return strings.Compare(a.code, b.code) })
	return result, nil
}

const dailyValid = `fetched_at IS NOT NULL AND isfinite(open) AND isfinite(high) AND isfinite(low) AND isfinite(close)
 AND low>0 AND low<=least(open,close) AND high>=greatest(open,close)`
const dailyRawValid = `isfinite(open_raw) AND isfinite(high_raw) AND isfinite(low_raw) AND isfinite(close_raw)
 AND low_raw>0 AND low_raw<=least(open_raw,close_raw) AND high_raw>=greatest(open_raw,close_raw)`

func readDailyExisting(ctx context.Context, store *storage.Store, date string) (map[int64]dailyExisting, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `SELECT instrument_id,freq,bar_time,COALESCE(`+dailyRawValid+`,false)
  FROM market_bar WHERE bar_date=CAST(? AS DATE) AND freq IN ('day','30m') AND (`+dailyValid+`)`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[int64]dailyExisting{}
	for rows.Next() {
		var id int64
		var freq string
		var at *time.Time
		var raw bool
		if err := rows.Scan(&id, &freq, &at, &raw); err != nil {
			return nil, err
		}
		item := result[id]
		if freq == "day" {
			item.day = true
			item.raw = item.raw || raw
		} else if at != nil && at.In(dailyShanghai).Format(time.DateOnly) == date {
			item.slots |= dailySlot(*at)
		}
		result[id] = item
	}
	return result, rows.Err()
}

func storeDailyBars(ctx context.Context, store *storage.Store, day, minute []dailyBar, now time.Time) (int, int, error) {
	if len(day) == 0 && len(minute) == 0 {
		return 0, 0, nil
	}
	tx, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	// Stage all bars once. Market bar has no primary-key index, so use one set-based
	// merge per frequency rather than scan the market table for each instrument.
	const layout = `id BIGINT, date DATE, bar_at TIMESTAMPTZ, basis VARCHAR, src VARCHAR, unit VARCHAR,
   o DOUBLE, h DOUBLE, l DOUBLE, c DOUBLE, vol DOUBLE, amount DOUBLE, prev DOUBLE,
   ro DOUBLE, rh DOUBLE, rl DOUBLE, rc DOUBLE, raw_only BOOLEAN`
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE daily_pending (`+layout+`)`); err != nil {
		return 0, 0, err
	}
	counts := [2]int64{}
	for i, batch := range [][]dailyBar{day, minute} {
		if len(batch) == 0 {
			continue
		}
		for group := range slices.Chunk(batch, 200) {
			args := make([]any, 0, len(group)*18)
			for _, b := range group {
				var ro, rh, rl, rc any
				if b.raw != nil {
					ro, rh, rl, rc = b.raw.Open, b.raw.High, b.raw.Low, b.raw.Close
				}
				args = append(args, b.InstrumentID, b.BarDate, b.BarTime, b.Adjustment, b.Channel, b.VolumeUnit, b.Open, b.High, b.Low, b.Close, b.Volume, b.Turnover, b.PrevClose, ro, rh, rl, rc, b.rawOnly)
			}
			values := strings.Repeat("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?),", len(group))
			if _, err := tx.ExecContext(ctx, `INSERT INTO daily_pending VALUES `+strings.TrimSuffix(values, ","), args...); err != nil {
				return 0, 0, err
			}
		}
		freq, key := "day", ""
		if i == 1 {
			freq, key = "30m", " AND b.bar_time=p.bar_at"
		}
		const preserveRaw = `open_raw=COALESCE(CASE WHEN isfinite(b.open_raw) AND b.open_raw>0 THEN b.open_raw END,p.ro),
    high_raw=COALESCE(CASE WHEN isfinite(b.high_raw) AND b.high_raw>0 THEN b.high_raw END,p.rh),
    low_raw=COALESCE(CASE WHEN isfinite(b.low_raw) AND b.low_raw>0 THEN b.low_raw END,p.rl),
    close_raw=COALESCE(CASE WHEN isfinite(b.close_raw) AND b.close_raw>0 THEN b.close_raw END,p.rc)`
		result, err := tx.ExecContext(ctx, `MERGE INTO market_bar b USING daily_pending p
    ON b.instrument_id=p.id AND b.bar_date=p.date AND b.freq='`+freq+`'`+key+`
    WHEN MATCHED AND NOT p.raw_only AND NOT COALESCE((`+dailyValid+`),false) THEN UPDATE SET
      open=p.o,high=p.h,low=p.l,close=p.c,volume=p.vol,turnover=p.amount,adjustment=p.basis,
      channel=p.src,volume_unit=p.unit,fetched_at=CAST(? AS TIMESTAMPTZ),prev_close=COALESCE(b.prev_close,p.prev),`+preserveRaw+`
    WHEN MATCHED AND p.ro IS NOT NULL AND NOT COALESCE((`+dailyRawValid+`),false) THEN UPDATE SET
      prev_close=COALESCE(b.prev_close,p.prev),`+preserveRaw+`
    WHEN NOT MATCHED AND NOT p.raw_only THEN INSERT
      (instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,turnover,adjustment,channel,volume_unit,fetched_at,prev_close,open_raw,high_raw,low_raw,close_raw)
    VALUES(p.id,'`+freq+`',p.date,p.bar_at,p.o,p.h,p.l,p.c,p.vol,p.amount,p.basis,p.src,p.unit,CAST(? AS TIMESTAMPTZ),p.prev,p.ro,p.rh,p.rl,p.rc)`, now, now)
		if err != nil {
			return 0, 0, err
		}
		counts[i], err = result.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM daily_pending`); err != nil {
			return 0, 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE daily_pending`); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return int(counts[0]), int(counts[1]), nil
}

func recordDailyCollection(ctx context.Context, store *storage.Store, run int64, target string, started time.Time, day, minute []string, days, minutes int, gaps []dailyGap) (int64, error) {
	scope, _ := json.Marshal(map[string]any{"pipeline": "daily_market_update", "date": target, "instruments": day, "minute_30m": minute, "day_rows": days, "minute_rows": minutes})
	raw, _ := json.Marshal(gaps)
	scopeText, _, err := store.Blobs.MaybeOffload(string(scope), storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	gapText, _, err := store.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	var id int64
	err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO market_fetch_run (job_run_id,channel,scope,rows_written,gaps,started_at,finished_at) VALUES (NULLIF(?,0),'hithink+sina',?,?,?,?,?) RETURNING id`, run, scopeText, days+minutes, gapText, started.UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)).Scan(&id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE data_job_run SET data_gaps=? WHERE id=? AND job_code='workbench_collect_daily'`, gapText, run)
		return err
	})
	return id, err
}

func publishDailyCoverage(ctx context.Context, store *storage.Store, scope []dailyTicker, have map[int64]dailyExisting, target string, run int64) (facts, stockHave, stockTotal int, err error) {
	coreHave := map[string]bool{}
	for _, s := range scope {
		ok := s.mirrored && have[s.id].day
		if slices.Contains(dailyCore, s.code) && ok {
			coreHave[s.code] = true
		}
		if s.day && s.stock && (strings.HasSuffix(s.code, ".SH") || strings.HasSuffix(s.code, ".SZ")) {
			stockTotal++
			if ok {
				stockHave++
			}
		}
	}
	missing := []string{}
	for _, code := range dailyCore {
		if !coreHave[code] {
			missing = append(missing, code)
		}
	}
	facts = len(coreHave)
	factGaps := []string{}
	if len(missing) > 0 {
		factGaps = append(factGaps, fmt.Sprintf("五指数日线未就绪（%d/5）：%s", facts, strings.Join(missing, "、")))
	}
	const owner = "workbench_collect_daily"
	if err = scheduler.PublishDataReadiness(ctx, store, target, "facts", len(missing) == 0, facts, missing, factGaps, run, owner); err != nil {
		return
	}
	sectorOK := stockTotal > 0 && 100*stockHave >= 95*stockTotal
	sectorGaps := []string{}
	if stockTotal == 0 {
		sectorGaps = append(sectorGaps, "沪深个股目录为空，无法确认覆盖")
	} else if !sectorOK {
		sectorGaps = append(sectorGaps, fmt.Sprintf("沪深个股日线覆盖 %.2f%%（%d/%d），低于 95%%", 100*float64(stockHave)/float64(stockTotal), stockHave, stockTotal))
	}
	err = scheduler.PublishDataReadiness(ctx, store, target, "sector_coverage", sectorOK, stockHave, nil, sectorGaps, run, owner)
	return
}
