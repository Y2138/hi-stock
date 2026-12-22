package executor

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The current mirror cannot reconstruct a roster after it has been overwritten.
// Use the active directory only when its state is known by the cutoff and
// belongs to the trading day. Never infer suspension from a missing quote.
func readResearchBreadth(ctx context.Context, db *sql.DB, c researchContext) (breadthEvidence, error) {
	if err := c.validate(); err != nil {
		return breadthEvidence{}, err
	}
	if c.Phase == "intraday" {
		return breadthEvidence{}, errors.New("盘中广度不能使用当日日线")
	}
	// Some providers label daily bars at 00:00 UTC. Retain that source time
	// but accept a daily close only if actually fetched after the session ended.
	rows, err := db.QueryContext(ctx, `WITH params AS (SELECT ?::DATE AS day, ?::TIMESTAMPTZ AS cutoff),
 roster AS (SELECT CASE WHEN count(*)=count(DISTINCT nullif(trim(code),''))
   AND count(*)=count(*) FILTER (WHERE lifecycle_status IN ('active','inactive')
    AND created_at<=updated_at AND updated_at<=p.cutoff AND (source_updated_at IS NULL OR source_updated_at<=p.cutoff))
   AND (max(updated_at) AT TIME ZONE 'Asia/Shanghai')::DATE=max(p.day)
   THEN count(*) FILTER (WHERE lifecycle_status='active') END AS expected
  FROM market_instrument,params p WHERE kind='stock' AND (created_at IS NULL OR created_at<=p.cutoff)),
 prior AS (SELECT max(t.trade_date) AS day FROM market_trading_day t,params p
  WHERE t.is_open AND t.trade_date<p.day AND t.fetched_at<=p.cutoff),
 bars AS (SELECT b.instrument_id,b.bar_date,b.bar_time,b.fetched_at,b.close,
  coalesce(trim(b.adjustment),'') AS adj,coalesce(i.exchange,'') AS exchange,i.lifecycle_status,
  CASE WHEN b.prev_close>0 AND isfinite(b.prev_close) THEN b.prev_close END AS prev
  FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id CROSS JOIN params p CROSS JOIN prior
  WHERE i.kind='stock' AND (i.created_at IS NULL OR i.created_at<=p.cutoff)
   AND b.freq='day' AND b.bar_date IN (p.day,prior.day) AND b.fetched_at<=p.cutoff
   AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai')
     AND ((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
   AND b.fetched_at>=((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
  QUALIFY row_number() OVER(PARTITION BY b.instrument_id,b.bar_date ORDER BY b.fetched_at DESC,b.bar_time DESC,
   (b.close>0 AND isfinite(b.close)) DESC, (b.prev_close>0 AND isfinite(b.prev_close)) DESC,
   b.channel,b.adjustment,b.close,b.prev_close)=1)
 SELECT b.instrument_id,b.bar_time,b.exchange,b.adj,b.close,
  coalesce(b.prev,old.close,0),CASE WHEN b.prev IS NOT NULL THEN 'prev_close' WHEN old.close IS NOT NULL THEN 'prior_close' ELSE 'missing' END,
  greatest(b.fetched_at,old.fetched_at),
  CASE WHEN bool_and(b.lifecycle_status='active') OVER () THEN roster.expected END
 FROM bars b CROSS JOIN params p CROSS JOIN prior CROSS JOIN roster
 LEFT JOIN (SELECT DISTINCT instrument_id FROM market_corporate_action,params
  WHERE ex_date=params.day AND fetched_at<=params.cutoff) a ON a.instrument_id=b.instrument_id
 LEFT JOIN bars old ON b.prev IS NULL AND a.instrument_id IS NULL AND old.instrument_id=b.instrument_id AND old.bar_date=prior.day
  AND old.adj=b.adj AND b.adj IN ('none','raw','forward','backward','qfq','hfq') AND old.close>0 AND isfinite(old.close)
 WHERE b.bar_date=p.day AND b.close>0 AND isfinite(b.close) ORDER BY b.instrument_id`, c.TradeDate, c.Cutoff)
	if err != nil {
		return breadthEvidence{}, err
	}
	defer rows.Close()
	var b breadthEvidence
	for rows.Next() {
		var s breadthSample
		if err := rows.Scan(&s.ID, &s.BarTime, &s.Exchange, &s.Adjustment, &s.Close, &s.Previous, &s.PreviousSource, &s.AvailableAt, &b.Expected); err != nil {
			return breadthEvidence{}, err
		}
		b.Samples = append(b.Samples, s)
	}
	if err := rows.Err(); err != nil {
		return breadthEvidence{}, err
	}
	return b, nil
}

func (b breadthEvidence) summary() map[string]any {
	var rising, falling, unchanged int64
	var bar, available time.Time
	for _, s := range b.Samples {
		if s.BarTime.After(bar) {
			bar = s.BarTime
		}
		if s.AvailableAt.After(available) {
			available = s.AvailableAt
		}
		switch {
		case s.Previous <= 0:
			continue
		case s.Close > s.Previous:
			rising++
		case s.Close < s.Previous:
			falling++
		case s.Close == s.Previous:
			unchanged++
		}
	}
	covered, comparable := int64(len(b.Samples)), rising+falling+unchanged
	out := map[string]any{"covered": covered, "comparable": comparable, "rising": rising, "falling": falling, "unchanged": unchanged, "expected": nil, "bar_time": nil, "fetched_at": nil}
	if covered > 0 {
		out["bar_time"], out["fetched_at"] = bar, available
	}
	if b.Expected != nil {
		out["expected"] = int64(*b.Expected)
		out["expected_basis"] = "当日活跃股票目录，未剔除未核实的停牌或未交易标的，缺行情不等于停牌"
		out["missing_comparable_previous_close"] = covered - comparable
		if *b.Expected > 0 && len(b.Samples) <= *b.Expected {
			out["coverage_pct"] = 100 * float64(covered) / float64(*b.Expected)
			out["missing_quotes"] = int64(*b.Expected) - covered
		}
	}
	switch {
	case covered == 0:
		out["quality"] = "missing"
	case b.Expected != nil && len(b.Samples) > *b.Expected:
		out["quality"] = "conflict"
	case comparable < covered || b.Expected != nil && len(b.Samples) < *b.Expected:
		out["quality"] = "partial"
	case b.Expected == nil:
		out["quality"] = "unknown"
	default:
		out["quality"] = "complete"
	}
	return out
}
