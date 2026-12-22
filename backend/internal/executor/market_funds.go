package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func NewMarketFundsHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, id int64, input map[string]any) (string, error) {
		date, _ := input["target_date"].(string)
		day, err := time.ParseInLocation(time.DateOnly, date, marketTZ)
		if err != nil || time.Now().Before(day.Add(15*time.Hour)) || input["simulation"] == true {
			return "", errors.New("资金数据需要已收盘交易日，且不支持模拟写入")
		}
		var open bool
		if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?`, date).Scan(&open); err != nil {
			return "", err
		}
		if !open {
			return date + " 已确认休市", nil
		}
		facts, gaps := datasource.FetchMarketFunds(ctx, date)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err = store.OLTP.Exec(ctx, `UPDATE data_job_run SET data_gaps=? WHERE id=? AND job_code='data_market_funds'`, marketJSONString(gaps), id); err != nil {
			return "", err
		}
		if len(facts) == 0 {
			return "", errors.New("融资余额、北向成交额及 ETF 份额均未获取到")
		}
		tx, err := store.OLAP.DB.BeginTx(ctx, nil)
		if err != nil {
			return "", err
		}
		defer tx.Rollback()
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO market_fund_daily (trade_date,metric,series,value,unit,source_url,fetched_at) SELECT ?::DATE,?,?,?,?,?,? WHERE (SELECT value FROM market_fund_daily WHERE trade_date=?::DATE AND metric=? AND series=? ORDER BY fetched_at DESC LIMIT 1) IS DISTINCT FROM ?`)
		if err != nil {
			return "", err
		}
		defer stmt.Close()
		counts := map[string]int{}
		for _, f := range facts {
			if _, err = stmt.ExecContext(ctx, date, f.Metric, f.Series, f.Value, f.Unit, f.SourceURL, f.FetchedAt, date, f.Metric, f.Series, f.Value); err != nil {
				return "", err
			}
			counts[f.Metric]++
		}
		if err = tx.Commit(); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s 交易所数据：融资余额 %d 项，北向总成交额 %d 项，ETF 份额 %d 只。记录 %d 项覆盖缺口。", date, counts["margin_balance"], counts["northbound_turnover"], counts["etf_shares"], len(gaps)), nil
	}
}
