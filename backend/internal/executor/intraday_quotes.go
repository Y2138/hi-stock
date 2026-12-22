package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// Published packs are immutable. Each run freezes its own evidence, never the cache pointer.
type intradayQuotes struct {
	Stocks, Boards, Indices map[string]datasource.BarRecord
	AsOf, CapturedAt        time.Time
	Gaps                    []string
	oldest                  time.Time
	breadth                 map[string]any
	catalog                 []intradayBoard
	morning                 map[string]datasource.BarRecord
}

type intradayBoard struct {
	id   int64
	fact marketBoardFact
}

func quoteFresh(at, now time.Time, day string) bool {
	cutoff, lunch, err := marketIntradayWindow(now, day)
	if err != nil || at.After(cutoff) {
		return false
	}
	if lunch {
		return at.Equal(cutoff)
	}
	_, paused, err := marketIntradayWindow(at, day)
	return err == nil && !paused && now.Sub(at) < 3*time.Minute
}

// One bounded slot for this single-instance service. Serialize cold fetches, including forced ones.
var quoteGate = make(chan struct{}, 1)

type intradayCache struct {
	store *storage.Store
	pack  *intradayQuotes
}

var quoteCache intradayCache

func (c intradayCache) hit(store *storage.Store, day string, now time.Time, force bool) bool {
	return !force && store == c.store && c.pack != nil && !now.Before(c.pack.CapturedAt) &&
		!c.pack.AsOf.After(c.pack.CapturedAt) && quoteFresh(c.pack.oldest, now, day) && quoteFresh(c.pack.AsOf, now, day)
}

func loadIntradayQuotes(ctx context.Context, store *storage.Store, day string, force bool) (*intradayQuotes, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	select {
	case quoteGate <- struct{}{}:
		defer func() { <-quoteGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	now := time.Now().In(marketTZ)
	if _, _, err := marketIntradayWindow(now, day); err != nil {
		return nil, err
	}
	if quoteCache.hit(store, day, now, force) {
		return quoteCache.pack, nil
	}
	quoteCache.pack = nil
	client, err := datasource.NewHithinkClientFromStore(ctx, store)
	if err != nil {
		return nil, err
	}
	q, err := fetchIntradayQuotes(ctx, store, client, day, time.Now().In(marketTZ))
	if err == nil && len(q.Stocks) > 0 && len(q.Boards) > 0 && len(q.Indices) == len(marketFive) {
		quoteCache.store, quoteCache.pack = store, q
	}
	return q, err
}

func intradayCatalog(ctx context.Context, store *storage.Store, now time.Time) ([]intradayBoard, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT b.instrument_id,i.code,COALESCE(i.name,i.code),b.board_type FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active=1 AND b.board_type IN ('industry','concept') AND (b.created_at IS NULL OR julianday(b.created_at)<=julianday(?)) ORDER BY i.code`, now.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []intradayBoard
	for rows.Next() {
		var b intradayBoard
		if err = rows.Scan(&b.id, &b.fact.Code, &b.fact.Name, &b.fact.Kind); err != nil {
			return nil, err
		}
		b.fact.Code = strings.ToUpper(strings.TrimSpace(b.fact.Code))
		out = append(out, b)
	}
	return out, rows.Err()
}

func fetchIntradayQuotes(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, day string, now time.Time) (*intradayQuotes, error) {
	started := time.Now()
	clock := func() time.Time { return now.Add(time.Since(started)) }
	_, lunch, err := marketIntradayWindow(now, day)
	if err != nil {
		return nil, err
	}
	q := &intradayQuotes{Boards: make(map[string]datasource.BarRecord), Indices: make(map[string]datasource.BarRecord)}
	var raw json.RawMessage
	var wg sync.WaitGroup
	wg.Go(func() {
		snap, _ := client.FetchIntradayIndexSnapshot(ctx, marketFive, day, clock())
		for _, code := range marketFive {
			if b, ok := snap[code]; ok {
				q.Indices[code] = b
			}
		}
	})
	wg.Go(func() {
		raw, _ = client.Get(ctx, "/api/a-share/prices/snapshot", map[string]string{"limit": "6000", "offset": "0"})
		q.Stocks, _ = datasource.ParseAllASnapshot(raw, day, clock())
	})
	fetchBoardQuotes(ctx, store, client, day, clock, q)
	wg.Wait()
	q.CapturedAt = clock()
	cutoff, paused, err := marketIntradayWindow(q.CapturedAt, day)
	if err != nil || paused != lunch {
		return nil, fmt.Errorf("取数期间交易时段已切换，请重新发起盘中分析")
	}
	q.filterFresh(ctx, store, day)
	// Breadth needs price changes, not full OHLC; keep independently validated counts.
	q.breadth = intradayBreadth(raw, cutoff)
	if stamp, ok := q.breadth["bar_time"].(string); ok {
		at, _ := time.Parse(time.RFC3339Nano, stamp)
		q.includeTime(at)
	}
	if len(q.Stocks) == 0 {
		q.Gaps = append(q.Gaps, "全 A 个股实时快照缺失、过期或截断")
	}
	if len(q.Indices) < len(marketFive) {
		q.Gaps = append(q.Gaps, fmt.Sprintf("实时核心指数行情覆盖 %d/%d", len(q.Indices), len(marketFive)))
	}
	return q, nil
}

// The digest tool only needs boards; don't make it pay for the all-A batch.
func acquireIntradayRotation(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, day, previousDay string, cutoff, now time.Time) ([]marketRotation, []string) {
	started := time.Now()
	clock := func() time.Time { return now.Add(time.Since(started)) }
	q := &intradayQuotes{Boards: make(map[string]datasource.BarRecord)}
	fetchBoardQuotes(ctx, store, client, day, clock, q)
	q.CapturedAt = clock()
	q.filterFresh(ctx, store, day)
	groups, gaps := intradayRotation(ctx, store, q, day, previousDay)
	if len(gaps) == 0 {
		gaps = q.Gaps
	}
	return groups, gaps
}

func fetchBoardQuotes(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, day string, clock func() time.Time, q *intradayQuotes) {
	var err error
	q.catalog, err = intradayCatalog(ctx, store, clock())
	if err != nil || len(q.catalog) == 0 {
		q.Gaps = append(q.Gaps, "缺活跃板块目录，无法获取行业和概念板块实时涨跌数据")
	}
	for start := 0; start < len(q.catalog); start += 150 {
		var codes []string
		for _, board := range q.catalog[start:min(start+150, len(q.catalog))] {
			codes = append(codes, board.fact.Code)
		}
		snap, e := client.FetchIntradayIndexSnapshot(ctx, codes, day, clock())
		if e != nil {
			continue
		}
		for _, code := range codes {
			if b, ok := snap[code]; ok {
				q.Boards[code] = b
			}
		}
	}
}

func (q *intradayQuotes) filterFresh(ctx context.Context, store *storage.Store, day string) {
	for i, rows := range []map[string]datasource.BarRecord{q.Stocks, q.Boards, q.Indices} {
		var latestRejected time.Time
		for code, b := range rows {
			at, err := time.Parse(time.RFC3339Nano, b.BarTime)
			if err != nil || !quoteFresh(at, q.CapturedAt, day) {
				if at.After(latestRejected) {
					latestRejected = at
				}
				delete(rows, code)
				continue
			}
			q.includeTime(at)
		}
		if len(rows) == 0 && !latestRejected.IsZero() {
			q.Gaps = append(q.Gaps, fmt.Sprintf("%s快照时点 %s 不符合当前交易时段的冻结要求", []string{"个股", "板块", "指数"}[i], latestRejected.In(marketTZ).Format(time.RFC3339Nano)))
		}
	}
	q.boardLunch(ctx, store, day)
	if len(q.Boards) < len(q.catalog) {
		if _, lunch, _ := marketIntradayWindow(q.CapturedAt, day); lunch {
			q.Gaps = append(q.Gaps, fmt.Sprintf("11:30逐行可核板块行情覆盖 %d/%d，未用批次时间或昨日行情补齐", len(q.Boards), len(q.catalog)))
		} else {
			q.Gaps = append(q.Gaps, fmt.Sprintf("实时板块行情覆盖 %d/%d，未用昨日行情补齐", len(q.Boards), len(q.catalog)))
		}
	}
}

func (q *intradayQuotes) includeTime(at time.Time) {
	at = at.In(marketTZ)
	if q.oldest.IsZero() || at.Before(q.oldest) {
		q.oldest = at
	}
	if at.After(q.AsOf) {
		q.AsOf = at
	}
}
