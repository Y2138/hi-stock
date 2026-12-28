package research

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var limitColumns = []string{"trade_date", "code", "event_type", "event_price", "streak_count", "open_count", "seal_money", "is_st", "is_new"}

func RelayCatalog() DataCatalog {
	c := CatalogFor("daily_bars", "intraday_30m", "limit_events")
	for i, d := range c.Datasets {
		if d.ID == "limit_events" {
			c.Datasets[i].Fields = append([]string(nil), limitColumns...)
		}
	}
	return c
}

// Only official, already collected closing events. Never infer a limit event
// from a price move or expose the untrusted supplier payload or reason text.
func (s *Session) LimitEvents(ctx context.Context, days int) (Preview, error) {
	if s.scope.Grant != RelayGrant || days < 1 || days > 20 {
		return Preview{}, errors.New("INVALID_SCOPE: 仅接力派可取最近1–20个已收盘开市日")
	}
	start := time.Now()
	ctx, done, err := s.reserve(ctx)
	if err != nil {
		return Preview{}, err
	}
	defer done()
	rows, err := s.store.OLAP.DB.QueryContext(ctx, `WITH days AS (SELECT trade_date FROM market_trading_day WHERE is_open AND fetched_at<=$1 AND trade_date+INTERVAL 15 HOUR<=($1 AT TIME ZONE 'Asia/Shanghai') ORDER BY trade_date DESC LIMIT $2),
 events AS (SELECT d.trade_date,i.code,e.event_type,IF(isfinite(e.event_price) AND e.event_price>0,e.event_price,NULL) price,
 IF(e.event_type='up' AND e.streak_count>=1,e.streak_count::BIGINT,NULL) streak,IF(e.open_count>=0,e.open_count::BIGINT,NULL) openings,
 IF(isfinite(e.seal_money) AND e.seal_money>=0,e.seal_money,NULL) seal_money,e.is_st,e.is_new,e.fetched_at
 FROM days d JOIN market_limit_event e USING(trade_date) JOIN market_instrument i ON i.id=e.instrument_id
 WHERE i.kind='stock' AND i.created_at<=$1 AND (i.updated_at IS NULL OR i.updated_at<=$1) AND (i.source_updated_at IS NULL OR i.source_updated_at<=$1)
 AND e.event_type IN ('up','down','break') AND e.fetched_at BETWEEN ((d.trade_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND $1
 AND (e.last_event_time IS NULL OR e.last_event_time<=e.fetched_at) AND (e.first_event_time IS NULL OR e.first_event_time<=e.fetched_at)
 QUALIFY count(*) OVER(PARTITION BY d.trade_date,i.code,e.event_type)=1)
 SELECT d.trade_date::VARCHAR,e.code,e.event_type,e.price,e.streak,e.openings,e.seal_money,e.is_st,e.is_new,e.fetched_at FROM days d LEFT JOIN events e USING(trade_date) ORDER BY d.trade_date,e.code,e.event_type LIMIT 20001`, s.scope.At, days)
	if err != nil {
		return Preview{}, errors.New("EVENT_READ_FAILED")
	}
	defer rows.Close()
	t := Table{Columns: limitColumns, Types: []string{"VARCHAR", "VARCHAR", "VARCHAR", "DOUBLE", "BIGINT", "BIGINT", "DOUBLE", "BOOLEAN", "BOOLEAN"}, Rows: [][]any{}}
	p := BarProjection{Status: "partial", AsOf: s.scope.At.Format(time.RFC3339Nano), Gaps: []string{"仅统计保留事件，缺记录不等于未触发；连板数、开板次数缺失不补零，不能据此推断回封过程。"}}
	var seen time.Time
	codes := map[string]bool{}
	last := ""
	for rows.Next() {
		var day string
		var code, kind, price, streak, opens, seal, st, fresh any
		var fetched *time.Time
		if rows.Scan(&day, &code, &kind, &price, &streak, &opens, &seal, &st, &fresh, &fetched) != nil {
			return Preview{}, errors.New("EVENT_READ_FAILED")
		}
		if day != last {
			p.Coverage.OpenDays = append(p.Coverage.OpenDays, day)
			last = day
		}
		symbol, ok := code.(string)
		if !ok || !barCode.MatchString(symbol) || fetched == nil {
			continue
		}
		if len(t.Rows) >= 20000 {
			return Preview{}, errBudget
		}
		if fetched.After(seen) {
			seen = *fetched
		}
		codes[symbol] = true
		t.Rows = append(t.Rows, []any{day, symbol, kind, price, streak, opens, seal, st, fresh})
	}
	if rows.Err() != nil {
		return Preview{}, errors.New("EVENT_READ_FAILED")
	}
	if len(t.Rows) == 0 {
		p.Status = "no_data"
	} else {
		p.AvailableAt = seen.UTC().Format(time.RFC3339Nano)
	}
	p.Coverage.Rows = len(t.Rows)
	p.Coverage.Instruments = len(codes)
	s.scanned += len(t.Rows)
	if s.scanned > 300000 {
		return Preview{}, errBudget
	}
	req := BarRequest{Dataset: "limit_events", Kind: "stock", Days: days}
	data, err := json.Marshal([]any{"limit_events.v1", req, t})
	if err != nil {
		return Preview{}, errBudget
	}
	p.DataVersion = digest(data)
	return s.save(ctx, Evidence{Request: &req, Projection: &p}, t, start)
}
