package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func NewMarketCatalogHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, run int64, input map[string]any) (string, error) {
		if input["simulation"] == true {
			return "", errors.New("目录同步不支持模拟写入")
		}
		client, err := datasource.NewHithinkClientFromStore(ctx, store)
		if err != nil {
			return "", err
		}
		return syncMarketCatalog(ctx, store, client, run, time.Now())
	}
}

func NewBoardMembershipHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, run int64, input map[string]any) (string, error) {
		if input["simulation"] == true {
			return "", errors.New("板块成分不支持模拟写入")
		}
		target, _ := input["target_date"].(string)
		now := time.Now()
		if target != now.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly) {
			return "", errors.New("当前成分接口不支持历史或未来日期同步")
		}
		client, err := datasource.NewHithinkClientFromStore(ctx, store)
		if err != nil {
			return "", err
		}
		return syncBoardMemberships(ctx, store, client, run, target, now)
	}
}

type catalogGap struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

func syncMarketCatalog(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, run int64, now time.Time) (string, error) {
	boards := map[string]datasource.BoardIdentity{}
	for _, kind := range []string{"industry", "concept", "region", "special"} {
		rows, err := client.FetchBoardCatalog(ctx, kind)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "", fmt.Errorf("板块目录为空: %s", kind)
		}
		for _, b := range rows {
			boards[b.Code] = b
		}
	}
	tickers, err := client.FetchTickers(ctx, []string{"a-share", "a-share-index", "fund-etf", "fund-lof", "fund-otc", "fund-reits"})
	if err != nil {
		return "", err
	}
	if len(tickers) == 0 {
		return "", errors.New("标的目录为空")
	}
	days, err := client.FetchTradingDays(ctx)
	if err != nil {
		return "", err
	}
	if len(days) == 0 {
		return "", errors.New("交易日历为空")
	}
	for _, day := range days {
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return "", err
		}
	}
	identities := map[string]datasource.TickerIdentity{}
	for _, t := range tickers {
		identities[t.Code] = t
	}
	for code, b := range boards {
		t := identities[code]
		t.Code = code
		t.Ticker = strings.SplitN(code, ".", 2)[0]
		t.Name = b.Name
		t.Kind = "board"
		t.AssetType = "a-share-index"
		t.Currency = "CNY"
		t.SourceUpdatedAt = b.SourceUpdatedAt
		identities[code] = t
	}
	gaps := []catalogGap{{"szse_calendar", "未同步交易所月度开休市确认；保留已有权威记录"}}
	ids, err := storeCatalogWithGaps(ctx, store, identities, now, &gaps)
	if err != nil {
		return "", err
	}
	ts := now.UTC().Format(time.RFC3339Nano)
	if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		for code, b := range boards {
			if _, err := tx.ExecContext(ctx, `INSERT INTO market_board (instrument_id,board_type,source,source_updated_at,active,created_at,updated_at) VALUES (?,?,'hithink',?,1,?,?) ON CONFLICT(instrument_id) DO UPDATE SET board_type=excluded.board_type,source=excluded.source,source_updated_at=excluded.source_updated_at,active=1,updated_at=excluded.updated_at`, ids[code], b.BoardType, b.SourceUpdatedAt, ts, ts); err != nil {
				return err
			}
		}
		for _, day := range days {
			if _, err := tx.ExecContext(ctx, `INSERT INTO market_trading_day (trade_date,is_open,source,fetched_at) VALUES (?,1,'hithink',?) ON CONFLICT(trade_date) DO UPDATE SET is_open=1,source=excluded.source,fetched_at=excluded.fetched_at WHERE NOT coalesce(market_trading_day.source,'') LIKE 'szse:%'`, day, ts); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return "", err
	}
	tx, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	for _, day := range days {
		if _, err := tx.ExecContext(ctx, `INSERT INTO market_trading_day (trade_date,is_open,source,fetched_at) VALUES (CAST(? AS DATE),true,'hithink',CAST(? AS TIMESTAMPTZ)) ON CONFLICT(trade_date) DO UPDATE SET is_open=true,source=excluded.source,fetched_at=excluded.fetched_at WHERE NOT coalesce(market_trading_day.source,'') LIKE 'szse:%'`, day, ts); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	// No explicit source total/delisting flag; absence alone is not evidence of inactivity.
	n := len(ids) + len(boards) + len(days)
	if _, err := recordCatalogFetch(ctx, store, run, map[string]any{"pipeline": "market_catalog_sync", "boards": len(boards), "tickers": len(tickers)}, n, gaps, ts); err != nil {
		return "", err
	}
	report := fmt.Sprintf("市场目录同步：标的 %d，板块 %d，开市日 %d；未确认退市不置为 inactive。", len(tickers), len(boards), len(days))
	if len(gaps) > 1 {
		report += fmt.Sprintf(" %d 个基金分类冲突未更新，首项 %s：%s。", len(gaps)-1, gaps[1].Code, gaps[1].Reason)
	}
	return report + " " + gaps[0].Reason, nil
}

func recordCatalogFetch(ctx context.Context, store *storage.Store, run int64, scope map[string]any, count int, gaps []catalogGap, started string) (int64, error) {
	if gaps == nil {
		gaps = []catalogGap{}
	}
	scopeJSON, _ := json.Marshal(scope)
	gapJSON, _ := json.Marshal(gaps)
	var id int64
	err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO market_fetch_run (job_run_id,channel,scope,rows_written,gaps,started_at,finished_at) VALUES (?,'hithink',?,?,?,?,?) RETURNING id`, run, string(scopeJSON), count, string(gapJSON), started, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&id); err != nil {
			return err
		}
		if scope["pipeline"] == "market_catalog_sync" {
			_, err := tx.ExecContext(ctx, `UPDATE data_job_run SET data_gaps=? WHERE id=? AND job_code='data_market_catalog'`, string(gapJSON), run)
			return err
		}
		return nil
	})
	return id, err
}
