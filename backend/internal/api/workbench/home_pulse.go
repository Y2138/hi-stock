package workbench

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
)

type pulseQuote struct {
	change float64
	amount *float64
	price  float64
	at     string
}
type pulseBoard struct {
	Code   string  `json:"code"`
	Name   string  `json:"name"`
	Change float64 `json:"change_pct"`
	Up     *int    `json:"up"`
	Total  *int    `json:"total"`
	Limit  *int    `json:"limit_up"`
	kind   string
}

type pulseData struct {
	StockCoverage   *pulseCoverage `json:"stock_coverage,omitempty"`
	BoardBasis      string         `json:"board_basis,omitempty"`
	stocks          map[string]pulseQuote
	Date            string                   `json:"date"`
	Open            *bool                    `json:"open"`
	AsOf            string                   `json:"as_of"`
	Up              *int                     `json:"up"`
	Down            *int                     `json:"down"`
	Flat            *int                     `json:"flat"`
	Turnover        *float64                 `json:"turnover"`
	Previous        *float64                 `json:"previous_turnover"`
	Pace            *datasource.TurnoverPace `json:"turnover_pace,omitempty"`
	IndexAmounts    map[string]float64       `json:"index_amounts"`
	PreviousAmounts map[string]float64       `json:"previous_amounts"`
	LimitUp         *int                     `json:"limit_up"`
	LimitDown       *int                     `json:"limit_down"`
	Broken          *int                     `json:"broken"`
	Streak          *int                     `json:"streak"`
	LimitBasis      string                   `json:"limit_basis,omitempty"`
	Industries      []pulseBoard             `json:"industries"`
	Concepts        []pulseBoard             `json:"concepts"`
	Gaps            []string                 `json:"gaps"`
}

type pulseCoverage struct {
	Covered int `json:"covered"`
	Total   int `json:"total"`
}

// Bound the cache to the current day and session. Never relay a stale session on error.
var pulseGate = make(chan struct{}, 1)
var pulseCache struct {
	owner *Workbench
	at    time.Time
	data  *pulseData
}

func pulsePhase(t time.Time) int {
	t = t.In(beijingLocation())
	m := t.Hour()*60 + t.Minute()
	switch {
	case m < 570:
		return 0
	case m < 690:
		return 1
	case m < 780:
		return 2
	case m < 900:
		return 3
	}
	return 4
}

func (w *Workbench) homePulse(_ http.ResponseWriter, r *http.Request) (any, error) {
	return w.getPulse(r)
}

func (w *Workbench) homeQuotes(_ http.ResponseWriter, r *http.Request) (any, error) {
	codes := strings.Split(strings.ToUpper(r.URL.Query().Get("codes")), ",")
	if len(codes) > 100 {
		return nil, httpserver.BadRequest("一次最多查询100只股票")
	}
	for _, code := range codes {
		if !looksLikeStockCode(code) {
			return nil, httpserver.BadRequest("股票代码无效")
		}
	}
	p, err := w.getPulse(r)
	if err != nil {
		return nil, err
	}
	items := []map[string]any{}
	seen := map[string]bool{}
	for _, code := range codes {
		if q, ok := p.stocks[code]; ok && !seen[code] {
			seen[code] = true
			items = append(items, map[string]any{"code": code, "price": q.price, "as_of": q.at, "change_pct": round2(q.change)})
		}
	}
	return map[string]any{"items": items}, nil
}

func (w *Workbench) getPulse(r *http.Request) (*pulseData, error) {
	day, historical, err := w.homeReadDate(r.URL.Query().Get("date"))
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if historical {
		return w.readPulse(ctx, day, w.homeNow(), false)
	}
	select {
	case pulseGate <- struct{}{}:
		defer func() { <-pulseGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	now := w.homeNow().In(beijingLocation())
	if pulseCache.owner == w && pulseCache.data != nil && pulseCache.data.Date == day && !now.Before(pulseCache.at) && now.Sub(pulseCache.at) < time.Minute && pulsePhase(now) == pulsePhase(pulseCache.at) && (r.URL.Query().Get("retry") != "1" || now.Sub(pulseCache.at) < 5*time.Second) {
		return pulseCache.data, nil
	}
	p, err := w.readPulse(ctx, day, now, true)
	if err != nil {
		return nil, err
	}
	if end := w.homeNow(); beijingDate(end) != day || pulsePhase(now) != pulsePhase(end) {
		return w.readPulse(ctx, day, end, false)
	}
	pulseCache.owner, pulseCache.at, pulseCache.data = w, now, p
	return p, nil
}

func (w *Workbench) readPulse(ctx context.Context, day string, now time.Time, live bool) (*pulseData, error) {
	p := &pulseData{Date: day, Industries: []pulseBoard{}, Concepts: []pulseBoard{}, Gaps: []string{}}
	open, err := w.duckTradingDayOpen(ctx, day)
	if err != nil {
		return nil, err
	}
	p.Open = open
	p.IndexAmounts, p.PreviousAmounts = map[string]float64{}, map[string]float64{}
	if open == nil {
		p.Gaps = append(p.Gaps, "交易日历待确认")
		return p, nil
	}
	if !*open {
		return p, nil
	}
	closeAt := beijingInstant(day, "15:00")
	if now.Before(beijingInstant(day, "09:30")) {
		p.Gaps = append(p.Gaps, "尚未开盘")
		return p, nil
	}
	stocks, boards := map[string]pulseQuote{}, map[string]pulseQuote{}
	p.stocks = stocks
	catalog := map[string]*pulseBoard{}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT i.code,coalesce(i.name,i.code),b.board_type FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active=1 AND b.board_type IN ('industry','concept')`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var b pulseBoard
		if err = rows.Scan(&b.Code, &b.Name, &b.kind); err != nil {
			rows.Close()
			return nil, err
		}
		catalog[b.Code] = &b
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if !now.Before(closeAt) {
		if err = w.pulseDaily(ctx, p, now, stocks, boards); err != nil {
			return nil, err
		}
		if len(stocks)+len(boards) > 0 {
			p.AsOf = closeAt.Format(time.RFC3339)
		}
	}
	limits := map[string]bool{}
	rows, err = w.store.OLAP.DB.QueryContext(ctx, `SELECT l.event_type,i.code,l.streak_count FROM market_limit_event l JOIN market_instrument i ON i.id=l.instrument_id WHERE l.trade_date=?::DATE AND l.fetched_at<=?`, day, now)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for rows.Next() {
		var kind, code string
		var streak *int
		if err = rows.Scan(&kind, &code, &streak); err != nil {
			rows.Close()
			return nil, err
		}
		counts[kind]++
		if kind == "up" {
			limits[code] = true
			p.streak(streak)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if live && day == beijingDate(now) && (len(stocks) == 0 || len(boards) == 0 || len(counts) < 3) {
		needsClose := !now.Before(closeAt) && len(stocks) == 0
		short, cancel := context.WithTimeout(ctx, 7*time.Second)
		defer cancel()
		var pace chan *datasource.TurnoverPace
		if now.Before(closeAt) {
			if prev, e := w.duckPrevOpenDay(ctx, day); e == nil && prev != "" {
				pace = make(chan *datasource.TurnoverPace, 1)
				go func() {
					limited, stop := context.WithTimeout(short, 4*time.Second)
					defer stop()
					pace <- datasource.FetchTurnoverPace(limited, now, prev)
				}()
			}
		}
		fallback := startPulseLimits(short, day)
		client, _ := datasource.NewHithinkClientFromStore(short, w.store)
		w.livePulse(short, p, client, catalog, stocks, boards, counts, limits)
		p.finishPulseLimits(fallback, counts, limits)
		if counts["up"] > 0 && len(limits) != counts["up"] {
			clear(limits)
			p.Streak = nil
			p.Gaps = append(p.Gaps, "涨停明细不全，缺板块涨停数及连板高度")
		}
		if pace != nil {
			p.Pace = <-pace
		}
		if needsClose && len(stocks) > 0 {
			p.Gaps = append(p.Gaps, "正式日线待入库，当前采用当日收盘快照")
		}
	}
	for k, field := range map[string]**int{"up": &p.LimitUp, "down": &p.LimitDown, "break": &p.Broken} {
		if n, ok := counts[k]; ok {
			*field = &n
		}
	}
	if len(counts) < 3 {
		p.Gaps = append(p.Gaps, "涨跌停或炸板数据未齐")
	}
	if len(stocks) == 0 {
		p.Gaps = append(p.Gaps, "缺当日个股行情")
	} else {
		p.summarize(stocks)
		if c := p.StockCoverage; c != nil && c.Covered*100 < c.Total*99 {
			p.Turnover = nil
			p.Gaps = append(p.Gaps, "个股备用行情覆盖不足 99%，未汇总成交额，涨跌家数仅代表已覆盖样本")
		}
	}
	if p.Turnover == nil || p.StockCoverage != nil {
		p.Previous = nil
	}
	for code := range boards {
		if catalog[code] == nil {
			delete(boards, code)
		}
	}
	if err = w.pulseMembers(ctx, p, catalog, stocks, limits, boards, live && len(boards) == 0); err != nil {
		return nil, err
	}
	if len(boards) == 0 {
		p.Gaps = append(p.Gaps, "缺当日板块行情")
		return p, nil
	}
	if len(boards) < len(catalog) {
		p.Gaps = append(p.Gaps, fmt.Sprintf("行业及概念行情覆盖 %d/%d", len(boards), len(catalog)))
	}
	for code, q := range boards {
		b := catalog[code]
		if b == nil {
			continue
		}
		b.Change = round2(q.change)
		if b.kind == "industry" {
			p.Industries = append(p.Industries, *b)
		} else {
			p.Concepts = append(p.Concepts, *b)
		}
	}
	for _, list := range [][]pulseBoard{p.Industries, p.Concepts} {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Change == list[j].Change {
				return list[i].Code < list[j].Code
			}
			return list[i].Change > list[j].Change
		})
	}
	return p, nil
}

func (p *pulseData) streak(n *int) {
	if n != nil && *n > 0 && (p.Streak == nil || *n > *p.Streak) {
		p.Streak = n
	}
}
func (p *pulseData) summarize(stocks map[string]pulseQuote) {
	up, down, flat, missing := 0, 0, 0, 0
	var amount float64
	for _, q := range stocks {
		switch {
		case q.change > 0:
			up++
		case q.change < 0:
			down++
		default:
			flat++
		}
		if q.amount == nil || *q.amount < 0 || math.IsNaN(*q.amount) || math.IsInf(*q.amount, 0) {
			missing++
		} else {
			amount += *q.amount
		}
	}
	p.Up, p.Down, p.Flat = &up, &down, &flat
	if missing == 0 {
		p.Turnover = &amount
	} else {
		p.Gaps = append(p.Gaps, fmt.Sprintf("%d 只股票成交额缺失，未汇总", missing))
	}
}

func (w *Workbench) pulseDaily(ctx context.Context, p *pulseData, now time.Time, stocks, boards map[string]pulseQuote) error {
	prev, err := w.duckPrevOpenDay(ctx, p.Date)
	if err != nil {
		return err
	}
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `WITH daily AS (
 SELECT i.code,i.kind,b.bar_date,coalesce(b.close_raw,b.close) price,b.prev_close,b.turnover
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.kind IN ('stock','board','index') AND b.freq='day' AND b.bar_date IN (?::DATE,try_cast(? AS DATE))
 AND b.fetched_at BETWEEN ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND ?
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 QUALIFY row_number() OVER(PARTITION BY i.id,b.bar_date ORDER BY b.fetched_at DESC,b.channel,b.adjustment)=1)
 SELECT d.code,d.kind,d.bar_date::VARCHAR,d.price,coalesce(nullif(d.prev_close,0),y.price),d.turnover FROM daily d LEFT JOIN daily y ON y.code=d.code AND y.bar_date<d.bar_date`, p.Date, prev, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	var amount float64
	previous, missing := 0, 0
	closeStamp := beijingInstant(p.Date, "15:00").Format(time.RFC3339)
	for rows.Next() {
		var code, kind, day string
		var price, base, t *float64
		if err = rows.Scan(&code, &kind, &day, &price, &base, &t); err != nil {
			return err
		}
		if kind == "index" {
			if t != nil && *t > 0 && !math.IsInf(*t, 0) {
				if day == p.Date {
					p.IndexAmounts[code] = *t
				} else {
					p.PreviousAmounts[code] = *t
				}
			}
			continue
		}
		if day != p.Date {
			if kind == "stock" {
				previous++
				if t == nil || *t < 0 || math.IsNaN(*t) || math.IsInf(*t, 0) {
					missing++
				} else {
					amount += *t
				}
			}
			continue
		}
		if price == nil || base == nil || *price <= 0 || *base <= 0 || math.IsNaN(*price / *base) || math.IsInf(*price / *base, 0) {
			continue
		}
		q := pulseQuote{(*price / *base - 1) * 100, t, *price, closeStamp}
		if kind == "stock" {
			stocks[code] = q
		} else {
			boards[code] = q
		}
	}
	if previous > 0 && missing == 0 {
		p.Previous = &amount
	}
	return rows.Err()
}

func (w *Workbench) pulseMembers(ctx context.Context, p *pulseData, catalog map[string]*pulseBoard, stocks map[string]pulseQuote, limits map[string]bool, boards map[string]pulseQuote, equalWeight bool) error {
	members := map[string]int{}
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT DISTINCT b.code,s.code FROM market_board_membership m JOIN market_instrument b ON b.id=m.board_instrument_id JOIN market_instrument s ON s.id=m.member_instrument_id WHERE m.effective_from<=?::DATE AND (m.effective_to IS NULL OR m.effective_to>?::DATE) AND s.kind='stock'`, p.Date, p.Date)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var board, code string
		if err = rows.Scan(&board, &code); err != nil {
			return err
		}
		b := catalog[board]
		if b == nil {
			continue
		}
		if equalWeight {
			members[board]++
		}
		if p.LimitUp != nil && *p.LimitUp == len(limits) {
			if b.Limit == nil {
				b.Limit = new(int)
			}
			if limits[code] {
				*b.Limit++
			}
		}
		if q, ok := stocks[code]; ok {
			if equalWeight {
				b.Change += q.change
			}
			if b.Total == nil {
				b.Total, b.Up = new(int), new(int)
			}
			*b.Total++
			if q.change > 0 {
				*b.Up++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if equalWeight {
		for code, total := range members {
			b := catalog[code]
			if b.Total != nil && *b.Total*100 >= total*90 {
				boards[code] = pulseQuote{change: b.Change / float64(*b.Total)}
			}
		}
		if len(boards) > 0 {
			p.BoardBasis = "equal_weight"
			p.Gaps = append(p.Gaps, "板块指数行情缺失，按本地成分股实时涨跌幅等权计算，仅展示行情覆盖至少 90% 的板块")
		}
	}
	return nil
}

func (w *Workbench) livePulse(ctx context.Context, p *pulseData, c *datasource.HithinkClient, catalog map[string]*pulseBoard, stocks, boards map[string]pulseQuote, counts map[string]int, limits map[string]bool) {
	primary, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	if len(stocks) == 0 {
		wg.Go(func() {
			if c != nil {
				raw, err := c.Get(primary, "/api/a-share/prices/snapshot", map[string]string{"limit": "6000", "offset": "0"})
				if err == nil {
					p.snapshot(raw, time.Now(), stocks, nil)
				}
			}
			if len(stocks) == 0 {
				w.publicPulseStocks(ctx, p, stocks)
			}
		})
	}
	var boardMu sync.Mutex
	boardPulse := pulseData{Date: p.Date}
	core := []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}
	if c != nil && len(boards) == 0 {
		codes := append([]string{}, core...)
		for code := range catalog {
			codes = append(codes, code)
		}
		sort.Strings(codes)
		for len(codes) > 0 {
			n := min(200, len(codes))
			part := codes[:n]
			codes = codes[n:]
			wg.Go(func() {
				raw, err := c.Get(primary, "/api/a-share-index/prices/snapshot", map[string]string{"thscodes": strings.Join(part, ",")})
				if err == nil {
					boardMu.Lock()
					boardPulse.snapshot(raw, time.Now(), boards, part)
					boardMu.Unlock()
				}
			})
		}
	}
	var countMu sync.Mutex
	if c != nil {
		for _, kind := range []string{"up", "down", "break"} {
			countMu.Lock()
			_, exists := counts[kind]
			countMu.Unlock()
			if exists {
				continue
			}
			wg.Go(func() {
				page, err := c.FetchStructureLimitPage(primary, kind, p.Date, 1)
				if err != nil || page.SourceTime.After(time.Now()) {
					return
				}
				countMu.Lock()
				defer countMu.Unlock()
				counts[kind] = page.Total
				if kind == "up" && page.Total == len(page.Items) {
					for _, row := range page.Items {
						code, _ := row["thscode"].(string)
						if code != "" {
							limits[code] = true
						}
						n, _ := strconv.Atoi(fmt.Sprint(row["continue_day_cnt"]))
						p.streak(&n)
					}
				}
			})
		}
	}
	wg.Wait()
	if p.AsOf == "" {
		p.AsOf = boardPulse.AsOf
	}
	for _, code := range core {
		if v := boards[code].amount; v != nil && *v > 0 {
			p.IndexAmounts[code] = *v
		}
		delete(boards, code)
	}
}

func (w *Workbench) publicPulseStocks(ctx context.Context, p *pulseData, stocks map[string]pulseQuote) {
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT DISTINCT code FROM market_instrument WHERE kind='stock' AND lifecycle_status='active' ORDER BY code`)
	if err != nil {
		return
	}
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var code string
		if rows.Scan(&code) != nil {
			return
		}
		if looksLikeStockCode(code) {
			codes = append(codes, code)
		}
	}
	if rows.Err() != nil || len(codes) == 0 {
		return
	}
	rows.Close()
	data := datasource.FetchPulseStocks(ctx, codes)
	p.addPublicStocks(data, len(codes), time.Now().In(beijingLocation()), stocks)
}

func (p *pulseData) addPublicStocks(data map[string]datasource.PulseStock, total int, now time.Time, stocks map[string]pulseQuote) {
	var earliest, latest time.Time
	for code, q := range data {
		stamp := q.At
		if beijingDate(stamp) != p.Date || beijingDate(now) != p.Date || stamp.After(now) {
			continue
		}
		switch pulsePhase(now) {
		case 1, 3:
			if pulsePhase(stamp) != pulsePhase(now) || now.Sub(stamp) >= 3*time.Minute {
				continue
			}
		case 2:
			if pulsePhase(stamp) != 2 {
				continue
			}
			stamp = beijingInstant(p.Date, "11:30")
		case 4:
			if pulsePhase(stamp) != 4 {
				continue
			}
			stamp = beijingInstant(p.Date, "15:00")
		default:
			return
		}
		if earliest.IsZero() || stamp.Before(earliest) {
			earliest = stamp
		}
		if stamp.After(latest) {
			latest = stamp
		}
		stocks[code] = pulseQuote{(q.Last/q.Previous - 1) * 100, q.Amount, q.Last, stamp.Format(time.RFC3339)}
	}
	if len(stocks) > 0 {
		p.StockCoverage = &pulseCoverage{Covered: len(stocks), Total: total}
		p.AsOf = latest.Format(time.RFC3339)
		p.Gaps = append(p.Gaps, fmt.Sprintf("个股主行情不可用，腾讯行情覆盖 %d/%d 只，时点 %s–%s，广度与成交额按已覆盖样本统计", len(stocks), total, earliest.Format(time.TimeOnly), latest.Format(time.TimeOnly)))
	}
}

func (p *pulseData) snapshot(raw []byte, now time.Time, out map[string]pulseQuote, codes []string) {
	var pack struct {
		Timestamp int64
		Total     int
		Item      []struct {
			Code      string   `json:"thscode"`
			Last      *float64 `json:"last_price"`
			Prev      *float64 `json:"prev_price"`
			Change    *float64 `json:"price_change"`
			Turnover  *float64
			Timestamp int64
		}
	}
	if json.Unmarshal(raw, &pack) != nil || len(pack.Item) == 0 || codes == nil && len(pack.Item) != pack.Total {
		return
	}
	at := time.UnixMilli(pack.Timestamp).In(beijingLocation())
	if beijingDate(at) != p.Date || at.After(now) || beijingDate(now) != p.Date {
		return
	}
	seen := map[string]bool{}
	for _, r := range pack.Item {
		if r.Code == "" || seen[r.Code] {
			return
		}
		seen[r.Code] = true
	}
	closeAt, lunchAt := beijingInstant(p.Date, "15:00"), beijingInstant(p.Date, "11:30")
	phase := pulsePhase(now)
	for _, r := range pack.Item {
		if r.Last == nil || *r.Last <= 0 {
			continue
		}
		if codes != nil {
			if i := sort.SearchStrings(codes, r.Code); i == len(codes) || codes[i] != r.Code {
				continue
			}
		} else if !looksLikeStockCode(r.Code) {
			continue
		}
		stamp := at
		if r.Timestamp != 0 {
			stamp = time.UnixMilli(r.Timestamp).In(beijingLocation())
			if stamp.After(at) || beijingDate(stamp) != p.Date {
				continue
			}
		}
		switch phase {
		case 1, 3:
			if pulsePhase(stamp) != phase || now.Sub(stamp) >= 3*time.Minute {
				continue
			}
		case 2:
			if pulsePhase(stamp) != 2 {
				continue
			}
			// Snapshot timestamps can be refresh times throughout the break.
			stamp = lunchAt
		case 4:
			if pulsePhase(stamp) != 4 {
				continue
			}
			stamp = closeAt
		default:
			return
		}
		var base float64
		if r.Prev != nil {
			base = *r.Prev
		} else if r.Change != nil {
			base = *r.Last - *r.Change
		}
		if base <= 0 {
			continue
		}
		out[r.Code] = pulseQuote{(*r.Last/base - 1) * 100, r.Turnover, *r.Last, stamp.Format(time.RFC3339)}
		if p.AsOf == "" {
			p.AsOf = stamp.Format(time.RFC3339)
		}
	}
}
