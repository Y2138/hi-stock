package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
)

var structureStockPattern = regexp.MustCompile(`^[0-9]{6}\.(SH|SZ|BJ)$`)

func structureStockCode(row map[string]any) string {
	code := strings.ToUpper(strings.TrimSpace(structureString(row["thscode"])))
	if structureStockPattern.MatchString(code) {
		return code
	}
	return ""
}

// Resolve IDs in SQLite, then mirror them with the facts in the DuckDB transaction.
// A failed fact write can leave valid catalog identities, but not a half-written page.
func (r structureRun) structureIDs(ctx context.Context, rows []map[string]any, stamp time.Time) (map[string]int64, error) {
	ids := make(map[string]int64)
	now := structureNow()
	sourceTime := stamp.Format(time.RFC3339Nano)
	err := r.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		for _, row := range rows {
			code := structureStockCode(row)
			if code == "" || ids[code] != 0 {
				continue
			}
			name := strings.TrimSpace(structureString(row["name"]))
			if name == "" {
				name = code
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO market_instrument
				(code, name, kind, ticker, exchange, source_asset_type, currency, lifecycle_status, created_at, updated_at, source_updated_at)
				VALUES (?, ?, 'stock', ?, ?, 'a-share', 'CNY', 'active', ?, ?, ?) ON CONFLICT (code) DO NOTHING`,
				code, name, code[:6], code[7:], now, now, sourceTime); err != nil {
				return err
			}
			var id int64
			if err := tx.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE code = ?`, code).Scan(&id); err != nil {
				return err
			}
			ids[code] = id
		}
		return nil
	})
	return ids, err
}

func (r structureRun) structureFacts(ctx context.Context, rows []map[string]any, stamp time.Time, write func(*sql.Tx, map[string]int64) error) error {
	ids, err := r.structureIDs(ctx, rows, stamp)
	if err != nil {
		return err
	}
	tx, err := r.store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for code, id := range ids {
		var name sql.NullString
		if err := r.store.OLTP.Reader.QueryRowContext(ctx, `SELECT name FROM market_instrument WHERE id = ?`, id).Scan(&name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO market_instrument
			(id,code,name,kind,ticker,exchange,source_asset_type,currency,lifecycle_status,source_updated_at,created_at,updated_at)
			VALUES (?,?,?,'stock',?,?,'a-share','CNY','active',?,now(),now()) ON CONFLICT (id) DO NOTHING`,
			id, code, name, code[:6], code[7:], stamp); err != nil {
			return err
		}
	}
	if err := write(tx, ids); err != nil {
		return err
	}
	return tx.Commit()
}

func (r structureRun) storeLimitPage(ctx context.Context, kind string, data datasource.StructureLimitPage) error {
	return r.structureFacts(ctx, data.Items, data.SourceTime, func(tx *sql.Tx, ids map[string]int64) error {
		for _, row := range data.Items {
			var first, last any
			switch kind {
			case "up":
				first = structureEventTime(r.date, row["limit_up_time"])
				last = first
			case "down":
				first = structureEventTime(r.date, row["first_limit_time"])
				last = structureEventTime(r.date, row["last_limit_time"])
			}
			payload := structurePayload(row, "ticker", "name", "is_st", "is_new", "price_change_ratio_pct",
				"continue_day_text", "seal_money", "max_seal_money", "turnover_ratio_pct", "turnover")
			raw, _ := json.Marshal(row)
			_, err := tx.ExecContext(ctx, `INSERT INTO market_limit_event
				(trade_date,event_type,instrument_id,event_price,streak_count,open_count,first_event_time,last_event_time,
				industry_name,reason,source_payload,source_row_sha256,fetched_at,is_st,is_new,seal_money,max_seal_money,turnover)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,now(),?,?,?,?,?) ON CONFLICT (trade_date,event_type,instrument_id) DO UPDATE SET
				event_price=excluded.event_price,streak_count=excluded.streak_count,open_count=excluded.open_count,
				first_event_time=excluded.first_event_time,last_event_time=excluded.last_event_time,industry_name=excluded.industry_name,
				reason=excluded.reason,source_payload=excluded.source_payload,source_row_sha256=excluded.source_row_sha256,fetched_at=excluded.fetched_at,
				is_st=excluded.is_st,is_new=excluded.is_new,seal_money=excluded.seal_money,max_seal_money=excluded.max_seal_money,turnover=excluded.turnover`,
				r.date, kind, ids[structureStockCode(row)], structureNumber(row["last_price"]), structureInteger(row["continue_day_cnt"]),
				structureInteger(row["open_times"]), first, last, structureText(row["industry_name"]), structureText(row["limit_up_reason"]),
				payload, structureHash(raw), structureBool(row["is_st"]), structureBool(row["is_new"]),
				structureNumber(row["seal_money"]), structureNumber(row["max_seal_money"]), structureNumber(row["turnover"]))
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (r structureRun) storeDragon(ctx context.Context, kind string, stamp time.Time, rows []map[string]any) (int, error) {
	count := 0
	err := r.structureFacts(ctx, rows, stamp, func(tx *sql.Tx, ids map[string]int64) error {
		// DuckDB's migrated table only has an ID primary key. The scheduler serializes
		// this job; reuse existing row IDs by hash and allocate above migrated IDs.
		var lastID int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM market_dragon_tiger_entry`).Scan(&lastID); err != nil {
			return err
		}
		existing := make(map[string]int64)
		old, err := tx.QueryContext(ctx, `SELECT id,source_row_sha256 FROM market_dragon_tiger_entry WHERE trade_date=? AND dataset_type=?`, r.date, kind)
		if err != nil {
			return err
		}
		for old.Next() {
			var id int64
			var hash sql.NullString
			if err := old.Scan(&id, &hash); err != nil {
				old.Close()
				return err
			}
			existing[hash.String] = id
		}
		old.Close()
		if err := old.Err(); err != nil {
			return err
		}
		seen := make(map[string]bool)
		for _, row := range rows {
			raw, _ := json.Marshal(row)
			hash := structureHash(append([]byte(kind+":"), raw...))
			if seen[hash] {
				continue
			}
			seen[hash] = true
			id := existing[hash]
			if id == 0 {
				lastID++
				id = lastID
			}
			var instrumentID any
			if stockID := ids[structureStockCode(row)]; stockID != 0 {
				instrumentID = stockID
			}
			payload := structurePayload(row, "ticker", "name", "change", "net_rate", "hot_rank", "org_net_value",
				"org_net_rate", "org_buy_num", "org_sell_num", "amount", "hot_money_name")
			_, err := tx.ExecContext(ctx, `INSERT INTO market_dragon_tiger_entry
				(id,trade_date,dataset_type,instrument_id,range_days,reason,buy_amount,sell_amount,net_amount,source_payload,source_row_sha256,fetched_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,now()) ON CONFLICT (id) DO UPDATE SET
				instrument_id=excluded.instrument_id,range_days=excluded.range_days,reason=excluded.reason,
				buy_amount=excluded.buy_amount,sell_amount=excluded.sell_amount,net_amount=excluded.net_amount,
				source_payload=excluded.source_payload,fetched_at=excluded.fetched_at`, id, r.date, kind, instrumentID, structureInteger(row["range_days"]),
				structureText(row["limit_reason"]), structureNumber(row["buy_value"], row["buying"]), structureNumber(row["sell_value"]),
				structureNumber(row["net_value"], row["hot_money_item_net_value"]), payload, hash)
			if err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

func structureHash(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func structurePayload(row map[string]any, keys ...string) string {
	payload := make(map[string]any)
	for _, key := range keys {
		switch value := row[key].(type) {
		case string, bool, json.Number, *string:
			payload[key] = value
		}
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func structureString(raw any) string {
	s, _ := raw.(string)
	return s
}

func structureText(raw any) any {
	if value, ok := raw.(string); ok {
		return value
	}
	return nil
}

func structureBool(raw any) any {
	if value, ok := raw.(bool); ok {
		return value
	}
	return nil
}

func structureNumber(values ...any) any {
	for _, raw := range values {
		if raw == nil {
			continue
		}
		s := structureString(raw)
		if value, ok := raw.(json.Number); ok {
			s = string(value)
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
		break
	}
	return nil
}

func structureInteger(raw any) any {
	if n, ok := structureNumber(raw).(float64); ok && n >= math.MinInt32 && n <= math.MaxInt32 && math.Trunc(n) == n {
		return int(n)
	}
	return nil
}

func structureEventTime(date string, raw any) any {
	if t, err := time.Parse(time.RFC3339, date+"T"+structureString(raw)+":00+08:00"); err == nil {
		return t
	}
	return nil
}
