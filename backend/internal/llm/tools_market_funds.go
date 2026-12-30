package llm

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"hi-stock/backend/internal/storage"
)

var fundSeries = regexp.MustCompile(`^(SH|SZ|[0-9]{6}\.(SH|SZ))$`)

// ReadMarketFunds reads revisions available at cutoff. With no series filter,
// include the market totals and a small representative set of ETF share counts.
func ReadMarketFunds(ctx context.Context, store *storage.Store, date string, cutoff time.Time, metric, series string, limit int) ([]map[string]any, error) {
	if metric != "" && metric != "margin_balance" && metric != "northbound_turnover" && metric != "etf_shares" {
		return nil, fmt.Errorf("unsupported fund metric")
	}
	if series != "" && !fundSeries.MatchString(series) {
		return nil, fmt.Errorf("invalid fund series")
	}
	return domainRows(ctx, store.OLAP.DB, `WITH latest AS (
 SELECT metric,series,trade_date,value,unit,source_url,fetched_at FROM market_fund_daily
 WHERE trade_date BETWEEN ?::DATE - INTERVAL 30 DAY AND ?::DATE AND fetched_at<=? AND (?='' OR metric=?) AND (?='' OR series=?)
 AND (?<>'' OR metric<>'etf_shares' OR series IN ('510050.SH','510300.SH','510500.SH','588000.SH','159915.SZ','159919.SZ'))
 QUALIFY row_number() OVER(PARTITION BY metric,series,trade_date ORDER BY fetched_at DESC)=1)
 SELECT metric,series,CAST(trade_date AS VARCHAR) AS trade_date,value,unit,source_url,
 (CAST(trade_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AS as_of,fetched_at AS available_at,
 value-lag(value) OVER(PARTITION BY metric,series ORDER BY trade_date) AS change_from_prior_observation,
 CAST(lag(trade_date) OVER(PARTITION BY metric,series ORDER BY trade_date) AS VARCHAR) AS prior_observation_date,
 concat('fund:',metric,':',series,':',trade_date) AS ref FROM latest
 ORDER BY row_number() OVER(PARTITION BY metric,series ORDER BY trade_date DESC),trade_date DESC,
 CASE WHEN metric='etf_shares' THEN 1 ELSE 0 END,metric,series LIMIT ?`, date, date, cutoff, metric, metric, series, series, series, limit)
}
