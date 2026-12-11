package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
)

func (r futuresRun) storeContract(ctx context.Context, row datasource.FuturesContract, product, kind string, variety datasource.FuturesVariety) (int64, error) {

	now := time.Now().UTC()
	exchange := strings.ToUpper(strings.TrimSpace(row.Exchange))
	if exchange == "" {
		exchange = strings.ToUpper(strings.TrimSpace(variety.Exchange))
	}
	if exchange == "" {
		exchange = "UNKNOWN"
	}
	name := row.Name
	if name == "" {
		name = row.Code
	}
	ids, err := storeCatalogIdentities(ctx, r.store, map[string]datasource.TickerIdentity{row.Code: {
		Code: row.Code, Kind: "futures", Name: name, Ticker: strings.SplitN(row.Code, ".", 2)[0], Exchange: exchange,
	}}, now)
	if err != nil {
		return 0, err
	}
	id := ids[row.Code]
	if id == 0 {
		return 0, errors.New("期货标的未登记")
	}

	var month string
	if kind == "listed" {
		month, err = row.ContractMonth()
		if err != nil {
			return 0, err
		}
	}
	conflict := `DO NOTHING`
	if !r.historical {
		conflict = `DO UPDATE SET exchange=excluded.exchange,commodity_code=excluded.commodity_code,
			contract_kind=excluded.contract_kind,contract_month=excluded.contract_month,multiplier=excluded.multiplier,
			price_unit=excluded.price_unit,last_trade_date=excluded.last_trade_date,source=excluded.source,
			updated_at=excluded.updated_at,tick_size=excluded.tick_size,listed_date=excluded.listed_date,
			end_date=excluded.end_date,external_code=excluded.external_code,trade_unit=excluded.trade_unit,source_as_of=NULL`
	}
	_, err = r.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_futures_contract
			(instrument_id,exchange,commodity_code,contract_kind,contract_month,multiplier,price_unit,last_trade_date,
			 source,raw_summary,updated_at,tick_size,listed_date,end_date,external_code,trade_unit)
			VALUES (?,?,?,?,nullif(?,''),?,nullif(?,''),nullif(?,''),?,'{}',?,?,nullif(?,''),nullif(?,''),?,nullif(?,''))
			ON CONFLICT (instrument_id) `+conflict,
		id, exchange, product, kind, month, variety.Multiplier, variety.PriceUnit, row.LastTrade, futuresSource, now.Format(time.RFC3339Nano),
		variety.TickSize, row.ListedDate, row.EndDate, row.Code, variety.TradeUnit)
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (r futuresRun) storeBar(ctx context.Context, id int64, bar *datasource.FuturesBar, listed bool) error {
	// The unindexed DuckDB bar table needs a transaction for day-level replacement;
	// keep bar and detail together, and never overwrite existing historical bars.
	tx, err := r.store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if !r.historical {
		if _, err := tx.ExecContext(ctx, `DELETE FROM market_bar WHERE instrument_id=? AND freq='futures_day' AND bar_date=CAST(? AS DATE)`, id, r.target); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO market_bar
		(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,turnover,adjustment,channel,fetched_at)
		SELECT ?, 'futures_day', CAST(? AS DATE), CAST(? AS TIMESTAMPTZ), ?,?,?,?,?,?,'none',?,CAST(? AS TIMESTAMPTZ)
		WHERE NOT EXISTS (SELECT 1 FROM market_bar WHERE instrument_id=? AND freq='futures_day' AND bar_date=CAST(? AS DATE))`,
		id, r.target, bar.BarTime, bar.Open, bar.High, bar.Low, bar.Close, bar.Volume, bar.Turnover, futuresSource, now, id, r.target); err != nil {
		return err
	}
	if listed {
		conflict := `DO NOTHING`
		if !r.historical {
			conflict = `DO UPDATE SET settlement=NULL, prev_settlement=NULL, open_interest=excluded.open_interest,
			upper_limit=NULL, lower_limit=NULL, source=excluded.source, raw_summary=excluded.raw_summary, fetched_at=excluded.fetched_at`
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO market_futures_daily_detail
			(instrument_id,trade_date,open_interest,source,raw_summary,fetched_at) VALUES (?,CAST(? AS DATE),?,?,?,CAST(? AS TIMESTAMPTZ))
			ON CONFLICT (instrument_id,trade_date) `+conflict, id, r.target, bar.OpenInterest, futuresSource,
			`{"settlement_status":"missing","reason":"日K接口不提供结算价"}`, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r futuresRun) storeRoll(ctx context.Context, continuous, underlying int64) error {
	_, err := r.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_futures_roll
		(continuous_instrument_id,trade_date,underlying_instrument_id,roll_reason,method_code,adjustment_factor,source,raw_summary,fetched_at)
		VALUES (?,?,?,'供应商当前主力清单；算法未披露；不回填历史映射',?,1,?,'{}',?)
		ON CONFLICT (continuous_instrument_id,trade_date,method_code) DO UPDATE SET
		underlying_instrument_id=excluded.underlying_instrument_id, roll_reason=excluded.roll_reason,
		adjustment_factor=excluded.adjustment_factor, source=excluded.source, fetched_at=excluded.fetched_at`,
		continuous, r.target, underlying, futuresMethod, futuresSource, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (r futuresRun) storeReceipts(ctx context.Context, product, code string, receipts []datasource.FuturesReceipt) error {
	conflict := `DO NOTHING`
	if !r.historical {
		conflict = `DO UPDATE SET amount=excluded.amount, amount_change=excluded.amount_change,
		equivalent_lots=excluded.equivalent_lots, fetched_at=excluded.fetched_at`
	}
	return r.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, receipt := range receipts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO futures_receipt_observation
				(product_code,report_date,external_code,amount,amount_change,equivalent_lots,source,fetched_at) VALUES (?,?,?,?,?,?,?,?)
				ON CONFLICT (product_code,report_date,external_code,source) `+conflict,
				product, r.target, code, receipt.Amount, receipt.Change, receipt.EquivalentLots, futuresSource, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r futuresRun) storeCoverage(ctx context.Context, product string, entries ...futuresCoverage) error {
	return r.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, row := range entries {
			gaps, err := json.Marshal(row.gaps)
			if err != nil {
				return err
			}
			var latest any
			if row.dataset != "catalog" && row.written > 0 {
				latest = r.target
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO futures_sync_coverage
				(product_code,target_date,dataset,status,expected_count,written_count,latest_date,source,gaps,updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT (product_code,target_date,dataset) DO UPDATE SET
				status=excluded.status, expected_count=excluded.expected_count, written_count=excluded.written_count,
				latest_date=excluded.latest_date,source=excluded.source,gaps=excluded.gaps,updated_at=excluded.updated_at`,
				product, r.target, row.dataset, row.status, row.expected, row.written, latest, futuresSource, string(gaps), now); err != nil {
				return err
			}
		}
		return nil
	})
}
