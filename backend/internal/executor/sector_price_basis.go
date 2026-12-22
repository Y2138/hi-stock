package executor

import (
	"context"
	"database/sql"
	"math"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// Read newest first. A broken price chain discards only the older suffix;
// it must never invalidate another stock or turn a raw high into a forward high.
func forwardPriceBars(ctx context.Context, store *storage.Store, day string, cutoff time.Time, quotes map[string]datasource.BarRecord, codes []string) (map[string][]indicators.TopicBar, error) {
	filter := ""
	args := []any{day, cutoff, day, cutoff, cutoff}
	if codes != nil {
		filter = " AND i.code IN (SELECT unnest(?::VARCHAR[])) "
		args = append(args, codes)
	}
	rows, err := store.OLAP.DB.QueryContext(ctx, `WITH days AS (
 SELECT trade_date,row_number() OVER(ORDER BY trade_date DESC) seq FROM market_trading_day WHERE is_open AND trade_date<?::DATE AND fetched_at<=? ORDER BY trade_date DESC LIMIT 250),
 actions AS (SELECT instrument_id,max(ex_date) ex FROM market_corporate_action WHERE ex_date<=?::DATE AND fetched_at<=? GROUP BY 1)
 SELECT i.code,d.seq,b.bar_date::VARCHAR,b.high,b.low,b.close,CASE WHEN b.volume_unit='股' AND isfinite(b.volume) THEN b.volume ELSE 0 END,b.prev_close,b.close_raw,b.channel,b.fetched_at
 FROM market_bar b JOIN days d ON b.bar_date=d.trade_date JOIN market_instrument i ON i.id=b.instrument_id LEFT JOIN actions a ON a.instrument_id=b.instrument_id
 WHERE i.kind='stock' AND b.freq='day' AND b.adjustment='forward' AND b.fetched_at<=? AND b.fetched_at>=((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND (a.ex IS NULL OR b.bar_date>=a.ex) AND b.low>0 AND b.low<=b.close AND b.close<=b.high AND isfinite(b.high) AND b.channel IS NOT NULL
 `+filter+` QUALIFY row_number() OVER(PARTITION BY i.code,b.bar_date ORDER BY b.fetched_at DESC,b.channel,b.close,b.high,b.low)=1 ORDER BY i.code,d.seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string][]indicators.TopicBar)
	var current, channel string
	var series []indicators.TopicBar
	var nextPrev sql.NullFloat64
	var batch time.Time
	save := func() {
		if len(series) > 0 {
			for i, j := 0, len(series)-1; i < j; i, j = i+1, j-1 {
				series[i], series[j] = series[j], series[i]
			}
			result[current] = series
		}
	}
	for rows.Next() {
		var code, ch string
		var seq int
		var b indicators.TopicBar
		var prev, raw sql.NullFloat64
		var fetched time.Time
		if err = rows.Scan(&code, &seq, &b.Date, &b.High, &b.Low, &b.Close, &b.Volume, &prev, &raw, &ch, &fetched); err != nil {
			return nil, err
		}
		if code != current {
			save()
			current = code
			series = nil
		}
		if seq != len(series)+1 {
			continue
		}
		if seq == 1 {
			q, ok := quotes[code]
			if !ok || q.PrevClose == nil || !sameSectorPrice(*q.PrevClose, b.Close) {
				continue
			}
		} else if nextPrev.Valid {
			if !sameSectorPrice(nextPrev.Float64, b.Close) {
				continue
			}
		} else if ch != channel || !batch.Equal(fetched) {
			continue
		}
		if raw.Valid && !sameSectorPrice(raw.Float64, b.Close) {
			continue
		}
		series = append(series, b)
		nextPrev = prev
		channel = ch
		batch = fetched
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	save()
	return result, nil
}

func sameSectorPrice(a, b float64) bool { return a > 0 && b > 0 && math.Abs(a-b) < 0.005 }
