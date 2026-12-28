package research

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Coverage is a local inventory, not an authorization to expose rows or a
// claim that price series are comparable across corporate actions.
type Coverage struct {
	Dataset          string    `json:"dataset"`
	Kind             string    `json:"kind"`
	Channel          string    `json:"channel"`
	Adjustment       string    `json:"adjustment"`
	VolumeUnit       string    `json:"volume_unit"`
	FirstDay         string    `json:"first_day"`
	LastDay          string    `json:"last_day"`
	Rows             int64     `json:"rows"`
	Instruments      int64     `json:"instruments"`
	InstrumentDays   int64     `json:"instrument_days"`
	CompleteDays     int64     `json:"complete_days"`
	AvailableThrough time.Time `json:"available_through"`
}

// CatalogCoverage only uses the service's existing OLAP connection. Count
// distinct completed bars on the last 60 known open days, not raw revisions.
func CatalogCoverage(ctx context.Context, db *sql.DB, asOf, cutoff time.Time) ([]Coverage, error) {
	if db == nil || asOf.IsZero() || cutoff.IsZero() || asOf.After(cutoff) {
		return nil, errors.New("需有效的行情时点与知识截止")
	}
	rows, err := db.QueryContext(ctx, `WITH p AS (SELECT ?::TIMESTAMPTZ AS as_of, ?::TIMESTAMPTZ AS cutoff),
 days AS (SELECT trade_date FROM market_trading_day,p WHERE is_open AND trade_date<=(as_of AT TIME ZONE 'Asia/Shanghai')::DATE AND fetched_at<=cutoff ORDER BY trade_date DESC LIMIT 60),
 bars AS (SELECT b.instrument_id,i.kind,b.freq,b.bar_date,coalesce(nullif(b.channel,''),'unknown') AS src,coalesce(nullif(b.adjustment,''),'unknown') adj,
 coalesce(nullif(b.volume_unit,''),'unknown') vol_unit,b.fetched_at,
 (b.bar_time AT TIME ZONE 'Asia/Shanghai') stamp,
 CASE WHEN b.freq='day' THEN b.bar_date+INTERVAL 15 HOUR ELSE stamp END AS ended
 FROM market_bar b JOIN days d ON d.trade_date=b.bar_date JOIN market_instrument i ON i.id=b.instrument_id CROSS JOIN p
 WHERE i.kind IN ('stock','index','board','industry','concept') AND b.freq IN ('day','30m')
 AND b.fetched_at<=p.cutoff AND b.bar_time<=b.fetched_at AND b.low>0 AND b.low<=b.open AND b.low<=b.close AND b.high>=b.open AND b.high>=b.close AND isfinite(b.high)
 AND stamp::DATE=b.bar_date AND stamp<=b.bar_date+INTERVAL 15 HOUR
 AND ended<=(p.as_of AT TIME ZONE 'Asia/Shanghai') AND ended<=(b.fetched_at AT TIME ZONE 'Asia/Shanghai')
 AND (b.freq='day' OR stamp::TIME IN ('10:00','10:30','11:00','11:30','13:30','14:00','14:30','15:00'))
 QUALIFY row_number() OVER(PARTITION BY b.instrument_id,b.freq,b.bar_date,adj,src,ended ORDER BY b.fetched_at DESC,vol_unit)=1),
 sessions AS (SELECT instrument_id,kind,freq,bar_date,adj,src,vol_unit,count(DISTINCT ended) AS n,max(fetched_at) AS seen
 FROM bars GROUP BY ALL)
 SELECT IF(freq='day','daily_bars','intraday_30m'),kind,src,adj,vol_unit,min(bar_date)::VARCHAR,max(bar_date)::VARCHAR,
 sum(n)::BIGINT,count(DISTINCT instrument_id),count(*),count(*) FILTER(WHERE n=IF(freq='day',1,8)),max(seen)
 FROM sessions GROUP BY freq,kind,src,adj,vol_unit ORDER BY 1,2,3,4,5`, asOf, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Coverage{}
	for rows.Next() {
		var c Coverage
		if err := rows.Scan(&c.Dataset, &c.Kind, &c.Channel, &c.Adjustment, &c.VolumeUnit, &c.FirstDay, &c.LastDay, &c.Rows, &c.Instruments, &c.InstrumentDays, &c.CompleteDays, &c.AvailableThrough); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
