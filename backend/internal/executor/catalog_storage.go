package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

var catalogIdentityMu sync.Mutex

// SQLite allocates identities; DuckDB mirrors exactly the same IDs. Reserve any
// existing Duck-only IDs and reject conflicting mappings rather than rewriting facts.
func storeCatalogIdentities(ctx context.Context, store *storage.Store, identities map[string]datasource.TickerIdentity, now time.Time) (map[string]int64, error) {
	return storeCatalogWithGaps(ctx, store, identities, now, nil)
}

func storeCatalogWithGaps(ctx context.Context, store *storage.Store, identities map[string]datasource.TickerIdentity, now time.Time, gaps *[]catalogGap) (map[string]int64, error) {
	// ponytail: serialize dimension mirroring across jobs; upgrade only if this becomes a bottleneck.
	catalogIdentityMu.Lock()
	defer catalogIdentityMu.Unlock()
	ids := map[string]int64{}
	ts := now.UTC().Format(time.RFC3339Nano)
	keys := make([]string, 0, len(identities))
	for code := range identities {
		keys = append(keys, code)
	}
	sort.Strings(keys)
	err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		duckIDs := map[string]int64{}
		duckCodes := map[int64]string{}
		var maxID int64
		rows, err := store.OLAP.DB.QueryContext(ctx, `SELECT id,code FROM market_instrument`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var code string
			if err := rows.Scan(&id, &code); err != nil {
				rows.Close()
				return err
			}
			if existing, ok := duckIDs[code]; ok && existing != id {
				rows.Close()
				return fmt.Errorf("DuckDB 标的代码重复: %s", code)
			}
			duckIDs[code] = id
			duckCodes[id] = code
			if id > maxID {
				maxID = id
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		var sqliteMax int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM market_instrument`).Scan(&sqliteMax); err != nil {
			return err
		}
		if sqliteMax > maxID {
			maxID = sqliteMax
		}
		for _, code := range keys {
			t := identities[code]
			if code == "" || t.Code != code || t.Name == "" || t.Kind == "" {
				return errors.New("标的身份信息不完整")
			}
			var id int64
			var oldName, oldKind, oldAsset string
			err := tx.QueryRowContext(ctx, `SELECT id,coalesce(name,''),coalesce(kind,''),coalesce(source_asset_type,'') FROM market_instrument WHERE code=?`, code).Scan(&id, &oldName, &oldKind, &oldAsset)
			if errors.Is(err, sql.ErrNoRows) {
				id = duckIDs[code]
				if id == 0 {
					maxID++
					id = maxID
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO market_instrument (id,code,name,kind,created_at) VALUES (?,?,?,?,?)`, id, code, t.Name, t.Kind, ts); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
			if other, ok := duckCodes[id]; ok && other != code {
				return fmt.Errorf("双库标的 ID 冲突: %s", code)
			}
			if other, ok := duckIDs[code]; ok && other != id {
				return fmt.Errorf("双库标的代码 ID 冲突: %s", code)
			}
			// The feed can change the fund name and category together. Skip both
			// updates, including aliases, without assuming the names are equivalent.
			fundConflict := oldKind == "etf" && oldAsset == "fund-etf" && t.Kind == "fund" && t.AssetType == "fund-otc" ||
				oldKind == "fund" && oldAsset == "fund-otc" && t.Kind == "etf" && t.AssetType == "fund-etf"
			if gaps != nil && fundConflict && duckIDs[code] == id {
				*gaps = append(*gaps, catalogGap{code, fmt.Sprintf("基金分类冲突（本地 %s，上游 %s），保留原身份待核", oldAsset, t.AssetType)})
				continue
			}
			ids[code] = id
			if oldKind != "" && oldKind != t.Kind && !(oldKind == "index" && t.Kind == "board") && !(oldKind == "board" && t.Kind == "index") {
				return fmt.Errorf("标的类别冲突: %s", code)
			}
			if oldKind == "board" && t.Kind == "index" {
				continue
			}
			if oldKind == "futures" && t.SourceUpdatedAt == "" {
				continue
			}
			if oldName != "" && oldName != t.Name {
				if _, err := tx.ExecContext(ctx, `INSERT INTO market_instrument_alias (instrument_id,alias,created_at) VALUES (?,?,?) ON CONFLICT DO NOTHING`, id, oldName, ts); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE market_instrument SET name=?,kind=?,ticker=?,exchange=nullif(?,''),source_asset_type=nullif(?,''),currency=nullif(?,''),lifecycle_status='active',capabilities=?,source_updated_at=nullif(?,''),updated_at=? WHERE id=?`, t.Name, t.Kind, t.Ticker, t.Exchange, t.AssetType, t.Currency, catalogCapabilities(t.Kind), t.SourceUpdatedAt, ts, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// ponytail: no distributed transaction; SQLite commits first, so retry repairs
	// missing mirror rows without reassigning IDs. Facts are written only afterwards.
	duck, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer duck.Rollback()
	for _, code := range keys {
		id, ok := ids[code]
		if !ok {
			continue
		}
		var name, kind, sector, created, ticker, exchange, asset, currency, status, caps, source, updated sql.NullString
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT name,kind,sector_code,created_at,ticker,exchange,source_asset_type,currency,lifecycle_status,capabilities,source_updated_at,updated_at FROM market_instrument WHERE id=?`, id).Scan(&name, &kind, &sector, &created, &ticker, &exchange, &asset, &currency, &status, &caps, &source, &updated); err != nil {
			return nil, err
		}
		result, err := duck.ExecContext(ctx, `INSERT INTO market_instrument (id,code,name,kind,sector_code,created_at,ticker,exchange,source_asset_type,currency,lifecycle_status,capabilities,source_updated_at,updated_at) VALUES (?,?,?,?,?,CAST(? AS TIMESTAMPTZ),?,?,?,?,?,?,CAST(? AS TIMESTAMPTZ),CAST(? AS TIMESTAMPTZ)) ON CONFLICT(id) DO UPDATE SET name=excluded.name,kind=excluded.kind,sector_code=excluded.sector_code,ticker=excluded.ticker,exchange=excluded.exchange,source_asset_type=excluded.source_asset_type,currency=excluded.currency,lifecycle_status=excluded.lifecycle_status,capabilities=excluded.capabilities,source_updated_at=excluded.source_updated_at,updated_at=excluded.updated_at WHERE market_instrument.code=excluded.code`, id, code, name, kind, sector, created, ticker, exchange, asset, currency, status, caps, source, updated)
		if err != nil {
			return nil, err
		}
		_ = result
		var match bool
		if err := duck.QueryRowContext(ctx, `SELECT code=? FROM market_instrument WHERE id=?`, code, id).Scan(&match); err != nil {
			return nil, err
		}
		if !match {
			return nil, fmt.Errorf("双库标的 ID 冲突: %s", code)
		}
	}
	if err := duck.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

func catalogCapabilities(kind string) string {
	switch kind {
	case "stock":
		return `{"snapshot":true,"daily_bar":true,"financial":true}`
	case "board":
		return `{"snapshot":true,"daily_bar":true,"board_constituents":true}`
	case "index", "etf":
		return `{"snapshot":true,"daily_bar":true}`
	case "futures":
		return `{"snapshot":false,"daily_bar":true}`
	default:
		return `{"snapshot":false,"daily_bar":false}`
	}
}
