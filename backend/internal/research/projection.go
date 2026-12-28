package research

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// Codes is an exact allowlist. Only the host may grant the entire observed
// market (nil); an empty intersection must never expand to the whole market.
type BarRequest struct {
	Dataset    string   `json:"dataset"`
	Kind       string   `json:"kind"`
	Channel    string   `json:"channel"`
	Adjustment string   `json:"adjustment"`
	Codes      []string `json:"codes"`
	Days       int      `json:"days"`
}
type BarCoverage struct {
	OpenDays         []string `json:"open_days"`
	Instruments      int      `json:"instruments"`
	Rows             int      `json:"rows"`
	MissingRows      int      `json:"missing_rows"`
	MissingVolume    int      `json:"missing_volume"`
	MissingTurnover  int      `json:"missing_turnover"`
	MissingPrevClose int      `json:"missing_prev_close"`
	MissingCodes     []string `json:"missing_codes"`
}
type BarProjection struct {
	Table       Table       `json:"table"`
	Status      string      `json:"status"`
	AsOf        string      `json:"as_of"`
	AvailableAt string      `json:"available_at"`
	DataVersion string      `json:"data_version"`
	Coverage    BarCoverage `json:"coverage"`
	Gaps        []string    `json:"gaps"`
}

var barCode = regexp.MustCompile(`^[A-Z0-9]{1,16}\.[A-Z]{2,6}$`)
var barZone = time.FixedZone("Asia/Shanghai", 8*3600)

// Historical hithink_dump rows have been repaired in place without a matching
// fetched_at change. They are not authoritative point-in-time inputs.
func (r BarRequest) validate() error {
	if r.Kind != "stock" && r.Kind != "index" && r.Kind != "board" || r.Days < 1 || r.Days > 60 || len(r.Codes) > 6000 || r.Codes != nil && len(r.Codes) == 0 {
		return errors.New("INVALID_SCOPE: 需指定市场、1–60 个开市日和有效代码范围")
	}
	if !(r.Dataset == "daily_bars" && r.Channel == "hithink" && (r.Adjustment == "forward" || r.Adjustment == "none") || r.Dataset == "intraday_30m" && r.Channel == "sina" && r.Adjustment == "none") {
		return errors.New("INVALID_DATASET: 仅允许 hithink 日线 forward/none 或 sina 半小时线 none")
	}
	seen := map[string]bool{}
	for _, code := range r.Codes {
		if seen[code] || !barCode.MatchString(code) {
			return errors.New("INVALID_CODE: 需要不重复的完整市场代码")
		}
		seen[code] = true
	}
	return nil
}

// Select revisions before checking prices. A broken correction cannot silently
// resurrect an older quote. A same-time conflict has no authoritative winner.
const projectBarSQL = `WITH identity_set AS (
 SELECT id, code,greatest(created_at,updated_at,source_updated_at) ident_seen FROM market_instrument WHERE kind=$1 AND regexp_full_match(code,'[A-Z0-9]{1,16}\.[A-Z]{2,6}')
 AND created_at<=$2 AND (updated_at IS NULL OR updated_at<=$2) AND (source_updated_at IS NULL OR source_updated_at<=$2)
 AND ($3 OR code IN (SELECT unnest($4::VARCHAR[])))
 QUALIFY count(*) OVER (PARTITION BY code)=1),
 versions AS (
 SELECT DISTINCT i.code,b.bar_date,IF(b.freq='day',b.bar_date+INTERVAL 15 HOUR,b.bar_time AT TIME ZONE 'Asia/Shanghai') AS ended,
 b.open,b.high,b.low,b.close,b.volume,b.volume_unit,b.turnover,b.fetched_at,b.instrument_id,i.ident_seen
 FROM market_bar b JOIN identity_set i ON i.id=b.instrument_id
 WHERE b.bar_date IN (SELECT unnest($5::VARCHAR[])::DATE) AND b.freq=$6 AND b.channel=$7 AND b.adjustment=$8
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND (b.freq='day' OR (b.bar_time AT TIME ZONE 'Asia/Shanghai')::TIME IN ('10:00','10:30','11:00','11:30','13:30','14:00','14:30','15:00'))
 AND b.fetched_at<=$2 AND b.fetched_at>= (ended AT TIME ZONE 'Asia/Shanghai')
 QUALIFY dense_rank() OVER (PARTITION BY i.code,ended ORDER BY b.fetched_at DESC)=1),
 unique_bars AS (SELECT * FROM versions QUALIFY count(*) OVER (PARTITION BY code,ended)=1)
 SELECT b.code,b.bar_date::VARCHAR,b.ended AT TIME ZONE 'Asia/Shanghai',b.open,b.high,b.low,b.close,
 IF(b.volume_unit='股' AND isfinite(b.volume) AND b.volume>0,b.volume,NULL),
 IF(b.volume_unit IN ('股','手','份'),b.volume_unit,NULL),IF(isfinite(b.turnover) AND b.turnover>0,b.turnover,NULL),b.fetched_at,
 a.ex_date IS NOT NULL,greatest(b.fetched_at,b.ident_seen,a.fetched_at)
 FROM unique_bars b LEFT JOIN market_corporate_action a ON a.instrument_id=b.instrument_id AND a.ex_date=b.bar_date AND a.fetched_at<=$2
 WHERE b.low>0 AND b.low<=b.open AND b.low<=b.close AND b.high>=b.open AND b.high>=b.close AND isfinite(b.high)
 ORDER BY b.code,b.ended LIMIT 60001`

// ProjectBars uses only the service's OLAP connection and a host-owned cutoff.
// Calendar and bars share one snapshot. Never return a truncated sample.
func ProjectBars(ctx context.Context, db *sql.DB, at time.Time, req BarRequest) (BarProjection, error) {
	if db == nil || at.IsZero() {
		return BarProjection{}, errors.New("INVALID_SCOPE: 缺数据连接或宿主截止")
	}
	if err := req.validate(); err != nil {
		return BarProjection{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return BarProjection{}, err
	}
	defer tx.Rollback()
	at = at.In(barZone)
	freq := "day"
	first := 15
	if req.Dataset == "intraday_30m" {
		freq = "30m"
		first = 10
	}
	end := at
	if at.Hour() < first {
		end = end.AddDate(0, 0, -1)
	}
	// An absent weekday is not proof of a holiday. Keep the observations on
	// both sides but do not infer a one-day return through an unknown session.
	rows, err := tx.QueryContext(ctx, `WITH visible AS (SELECT trade_date,fetched_at,is_open FROM market_trading_day WHERE trade_date<=$1::DATE AND fetched_at<=$2 AND is_open IS NOT NULL),
	 days AS (SELECT trade_date, fetched_at,lead(trade_date) OVER (ORDER BY trade_date DESC) prior_day FROM visible WHERE is_open ORDER BY trade_date DESC LIMIT $3)
	 SELECT trade_date::VARCHAR, fetched_at, NOT EXISTS (SELECT 1 FROM generate_series(prior_day+1,trade_date-1,INTERVAL 1 DAY) seq(d)
	 WHERE isodow(d)<=5 AND NOT EXISTS (SELECT 1 FROM visible v WHERE v.trade_date=d)) FROM days ORDER BY trade_date DESC`, end.Format(time.DateOnly), at, req.Days)
	if err != nil {
		return BarProjection{}, err
	}
	defer rows.Close()
	p := BarProjection{AsOf: at.Format(time.RFC3339Nano), Gaps: []string{}, Coverage: BarCoverage{OpenDays: []string{}, MissingCodes: []string{}}, Table: Table{
		Columns: []string{"code", "kind", "bar_date", "bar_time", "channel", "adjustment", "open", "high", "low", "close", "prev_close", "volume", "volume_unit", "turnover", "available_at"},
		Types:   []string{"VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "VARCHAR", "DOUBLE", "VARCHAR"}, Rows: [][]any{}}}
	c := &p.Coverage
	var available time.Time
	expected := 0
	linked := map[string]bool{}
	for rows.Next() {
		var day string
		var seen time.Time
		var continuous bool
		if err := rows.Scan(&day, &seen, &continuous); err != nil {
			return BarProjection{}, err
		}
		linked[day] = continuous
		if seen.After(available) {
			available = seen
		}
		c.OpenDays = append(c.OpenDays, day)
		if freq == "day" {
			expected++
		} else {
			for _, slot := range []string{"10:00", "10:30", "11:00", "11:30", "13:30", "14:00", "14:30", "15:00"} {
				if day+"T"+slot <= at.Format("2006-01-02T15:04") {
					expected++
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return BarProjection{}, err
	}
	calendarSeen := available
	slices.Reverse(c.OpenDays)
	seen := map[string]bool{}
	if len(c.OpenDays) > 0 {
		codes := req.Codes
		if codes == nil {
			codes = []string{""}
		}
		bars, err := tx.QueryContext(ctx, projectBarSQL, req.Kind, at, req.Codes == nil, codes, c.OpenDays, freq, req.Channel, req.Adjustment)
		if err != nil {
			return BarProjection{}, err
		}
		defer bars.Close()
		var lastCode, lastDay string
		var lastUnit any
		var lastPrice float64
		var lastSeen time.Time
		for bars.Next() {
			if len(p.Table.Rows) >= 60000 {
				return BarProjection{}, errors.New("BUDGET_EXCEEDED: 超过 60000 行，请缩小市场或回看天数")
			}
			var code, day string
			var stamp, fetched, known time.Time
			var o, h, l, closePrice float64
			var vol, unit, amount, prev any
			var ex bool
			if err := bars.Scan(&code, &day, &stamp, &o, &h, &l, &closePrice, &vol, &unit, &amount, &fetched, &ex, &known); err != nil {
				return BarProjection{}, err
			}
			// The stored prev_close can be backfilled independently of fetched_at and
			// may be unadjusted. Derive only inside the selected window. Forward prices
			// must share one fetch anchor or both be contemporaneous closing snapshots.
			if calendarSeen.After(known) {
				known = calendarSeen
			}
			consecutive := lastCode == code && linked[day] && slices.Index(c.OpenDays, day) == slices.Index(c.OpenDays, lastDay)+1
			sameBasis := req.Adjustment == "none" || fetched.Equal(lastSeen) || fetched.In(barZone).Format(time.DateOnly) == day && lastSeen.In(barZone).Format(time.DateOnly) == lastDay
			if freq == "day" && consecutive && sameBasis && !ex && unit != nil && unit == lastUnit {
				prev = lastPrice
				if lastSeen.After(known) {
					known = lastSeen
				}
			}
			lastCode, lastDay, lastUnit, lastPrice, lastSeen = code, day, unit, closePrice, fetched
			if known.After(available) {
				available = known
			}
			seen[code] = true
			if vol == nil {
				c.MissingVolume++
			}
			if amount == nil {
				c.MissingTurnover++
			}
			if prev == nil {
				c.MissingPrevClose++
			}
			p.Table.Rows = append(p.Table.Rows, []any{code, req.Kind, day, stamp.In(barZone).Format(time.RFC3339), req.Channel, req.Adjustment, o, h, l, closePrice, prev, vol, unit, amount, known.UTC().Format(time.RFC3339Nano)})
		}
		if err := bars.Err(); err != nil {
			return BarProjection{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return BarProjection{}, err
	}
	if !available.IsZero() {
		p.AvailableAt = available.UTC().Format(time.RFC3339Nano)
	}
	c.Instruments = len(seen)
	c.Rows = len(p.Table.Rows)
	for _, code := range req.Codes {
		if !seen[code] {
			c.MissingCodes = append(c.MissingCodes, code)
		}
	}
	c.MissingRows = expected*max(len(req.Codes), c.Instruments) - c.Rows
	if len(c.OpenDays) < req.Days {
		p.Gaps = append(p.Gaps, "截止时可核开市日不足")
	}
	if req.Codes == nil {
		p.Gaps = append(p.Gaps, "仅统计可见行情标的，历史全市场分母未知")
	}
	if c.MissingRows > 0 {
		p.Gaps = append(p.Gaps, "缺行或版本不可核，不推断停牌，不以零补段")
	}
	if c.MissingVolume > 0 {
		p.Gaps = append(p.Gaps, "非股、缺失或非正量不参与量比")
	}
	if c.MissingTurnover > 0 {
		p.Gaps = append(p.Gaps, "部分成交额缺失或非正")
	}
	if c.MissingPrevClose > 0 {
		p.Gaps = append(p.Gaps, "仅窗口内连续同口径日线派生前收，首日、分时、已知除权或不可比处为空，不作总回报")
	}
	p.Status = "ok"
	if c.Rows == 0 {
		p.Status = "no_data"
	} else if c.MissingRows > 0 || len(c.OpenDays) < req.Days || c.MissingVolume > 0 || c.MissingTurnover > 0 || req.Codes == nil || freq == "day" && c.MissingPrevClose > c.Instruments {
		p.Status = "partial"
	}
	raw, err := json.Marshal([]any{CatalogVersion, "bars.v1", req, p})
	if err != nil {
		return BarProjection{}, err
	}
	if len(raw)+64 > 20<<20 {
		return BarProjection{}, errors.New("BUDGET_EXCEEDED: 超过 20 MiB，请缩小范围")
	}
	p.DataVersion = fmt.Sprintf("%x", sha256.Sum256(raw))
	return p, nil
}
