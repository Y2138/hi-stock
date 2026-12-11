package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

const (
	FreshnessLive     = "live"
	FreshnessCached   = "cached"
	FreshnessFallback = "fallback"
)

// RelayMeta describes the provenance, freshness, and degraded warnings of a relay response.
type RelayMeta struct {
	Source    string `json:"source"`
	AsOf      string `json:"as_of"`
	FetchedAt string `json:"fetched_at"`
	Freshness string `json:"freshness"`
	Warning   string `json:"warning,omitempty"`
}

// RelayResult is the unified return envelope of LiveRelay.
type RelayResult[K comparable, V any] struct {
	Items map[K]V   `json:"items"`
	Meta  RelayMeta `json:"meta"`
}

type relayEntry[V any] struct {
	val       V
	source    string
	fetchedAt time.Time
	expiresAt time.Time
}

type relayFlight[K comparable, V any] struct {
	done   chan struct{}
	items  map[K]V
	source string
	err    error
}

// DefaultMarketTTL returns 20s during A-share trading hours (Mon-Fri 09:30-15:05 Asia/Shanghai)
// and 5m outside trading hours.
func DefaultMarketTTL(now time.Time) time.Duration {
	t := now.In(shanghaiLoc)
	wd := t.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return 5 * time.Minute
	}
	hhmm := t.Hour()*100 + t.Minute()
	if hhmm >= 930 && hhmm <= 1505 {
		return 20 * time.Second
	}
	return 5 * time.Minute
}

// LiveRelay is a lightweight, generic in-memory real-time relay with singleflight
// deduplication, adaptive TTL caching, force-refresh bypass, and bounded timeout.
type LiveRelay[K comparable, V any] struct {
	Source   string
	Timeout  time.Duration
	TTLFunc  func(now time.Time) time.Duration
	NowFunc  func() time.Time
	AsOfFunc func(items map[K]V) string

	mu       sync.Mutex
	cache    map[K]relayEntry[V]
	inflight map[string]*relayFlight[K, V]
}

// NewLiveRelay constructs a LiveRelay with sensible defaults.
func NewLiveRelay[K comparable, V any](source string, timeout time.Duration, ttlFunc func(time.Time) time.Duration) *LiveRelay[K, V] {
	if timeout <= 0 {
		timeout = 7 * time.Second
	}
	if ttlFunc == nil {
		ttlFunc = DefaultMarketTTL
	}
	return &LiveRelay[K, V]{
		Source:   source,
		Timeout:  timeout,
		TTLFunc:  ttlFunc,
		NowFunc:  time.Now,
		cache:    make(map[K]relayEntry[V]),
		inflight: make(map[string]*relayFlight[K, V]),
	}
}

func (r *LiveRelay[K, V]) now() time.Time {
	if r.NowFunc != nil {
		return r.NowFunc()
	}
	return time.Now()
}

func (r *LiveRelay[K, V]) ttl(now time.Time) time.Duration {
	if r.TTLFunc != nil {
		return r.TTLFunc(now)
	}
	return DefaultMarketTTL(now)
}

func (r *LiveRelay[K, V]) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return 7 * time.Second
}

// Get fetches values for keys using adaptive TTL cache + singleflight upstream merge.
// fetcher returns (fetchedItems, actualSource, err).
func (r *LiveRelay[K, V]) Get(
	ctx context.Context,
	keys []K,
	forceRefresh bool,
	fetcher func(ctx context.Context, missing []K) (map[K]V, string, error),
) RelayResult[K, V] {
	now := r.now()
	uniq := dedupKeys(keys)
	items := make(map[K]V, len(uniq))
	if len(uniq) == 0 {
		return RelayResult[K, V]{
			Items: items,
			Meta: RelayMeta{
				Source:    r.Source,
				FetchedAt: now.In(shanghaiLoc).Format(time.RFC3339),
				Freshness: FreshnessCached,
			},
		}
	}

	stale := make(map[K]relayEntry[V])
	var missing []K
	var latestCached time.Time
	cachedSource := r.Source

	r.mu.Lock()
	for _, k := range uniq {
		if entry, ok := r.cache[k]; ok {
			if !forceRefresh && now.Before(entry.expiresAt) {
				items[k] = entry.val
				if entry.fetchedAt.After(latestCached) {
					latestCached = entry.fetchedAt
				}
				if entry.source != "" {
					cachedSource = entry.source
				}
				continue
			}
			stale[k] = entry
		}
		missing = append(missing, k)
	}
	r.mu.Unlock()

	if len(missing) == 0 {
		meta := RelayMeta{
			Source:    cachedSource,
			FetchedAt: latestCached.In(shanghaiLoc).Format(time.RFC3339),
			Freshness: FreshnessCached,
		}
		if r.AsOfFunc != nil {
			meta.AsOf = r.AsOfFunc(items)
		}
		return RelayResult[K, V]{Items: items, Meta: meta}
	}

	fetched, actualSource, err := r.doSingleflight(ctx, missing, fetcher)
	doneNow := r.now()
	if actualSource == "" {
		actualSource = r.Source
	}

	if err != nil && len(fetched) == 0 {
		for k, entry := range stale {
			if _, exists := items[k]; !exists {
				items[k] = entry.val
			}
		}
		meta := RelayMeta{
			Source:    actualSource,
			FetchedAt: doneNow.In(shanghaiLoc).Format(time.RFC3339),
			Freshness: FreshnessFallback,
			Warning:   fmt.Sprintf("实时中转获取失败，已降级：%v", err),
		}
		if r.AsOfFunc != nil {
			meta.AsOf = r.AsOfFunc(items)
		}
		return RelayResult[K, V]{Items: items, Meta: meta}
	}

	exp := doneNow.Add(r.ttl(doneNow))
	r.mu.Lock()
	for k, v := range fetched {
		r.cache[k] = relayEntry[V]{val: v, source: actualSource, fetchedAt: doneNow, expiresAt: exp}
		items[k] = v
	}
	r.mu.Unlock()

	var missingAfter []string
	for _, k := range uniq {
		if _, ok := items[k]; !ok {
			if entry, hasStale := stale[k]; hasStale {
				items[k] = entry.val
			}
			missingAfter = append(missingAfter, fmt.Sprint(k))
		}
	}

	meta := RelayMeta{
		Source:    actualSource,
		FetchedAt: doneNow.In(shanghaiLoc).Format(time.RFC3339),
		Freshness: FreshnessLive,
	}
	if err != nil {
		meta.Warning = fmt.Sprintf("实时中转部分失败：%v", err)
	} else if len(missingAfter) > 0 {
		meta.Warning = fmt.Sprintf("部分标的未返回实时快照：%s", strings.Join(missingAfter, ","))
	}
	if r.AsOfFunc != nil {
		meta.AsOf = r.AsOfFunc(items)
	}
	return RelayResult[K, V]{Items: items, Meta: meta}
}

func (r *LiveRelay[K, V]) doSingleflight(
	ctx context.Context,
	missing []K,
	fetcher func(ctx context.Context, missing []K) (map[K]V, string, error),
) (map[K]V, string, error) {
	fk := buildFlightKey(missing)
	r.mu.Lock()
	if f, ok := r.inflight[fk]; ok {
		r.mu.Unlock()
		select {
		case <-f.done:
			return f.items, f.source, f.err
		case <-ctx.Done():
			return nil, r.Source, ctx.Err()
		}
	}
	f := &relayFlight[K, V]{done: make(chan struct{})}
	r.inflight[fk] = f
	r.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, r.timeout())
	defer cancel()

	f.items, f.source, f.err = fetcher(fetchCtx, missing)
	close(f.done)

	r.mu.Lock()
	delete(r.inflight, fk)
	r.mu.Unlock()
	return f.items, f.source, f.err
}

func dedupKeys[K comparable](keys []K) []K {
	seen := make(map[K]struct{}, len(keys))
	out := make([]K, 0, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func buildFlightKey[K comparable](keys []K) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprint(k)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// --- Index / Stock snapshot relay ---

var (
	defaultIndexRelay = func() *LiveRelay[string, SnapshotQuote] {
		r := NewLiveRelay[string, SnapshotQuote]("hithink", 7*time.Second, DefaultMarketTTL)
		r.AsOfFunc = snapshotQuotesAsOf
		return r
	}()
	defaultStockRelay = func() *LiveRelay[string, SnapshotQuote] {
		r := NewLiveRelay[string, SnapshotQuote]("hithink", 7*time.Second, DefaultMarketTTL)
		r.AsOfFunc = snapshotQuotesAsOf
		return r
	}()
)

func snapshotQuotesAsOf(items map[string]SnapshotQuote) string {
	var maxTs int64
	for _, q := range items {
		if q.TimestampMs > maxTs {
			maxTs = q.TimestampMs
		}
	}
	if maxTs <= 0 {
		return ""
	}
	return time.UnixMilli(maxTs).In(shanghaiLoc).Format(time.RFC3339)
}

func normalizeCodes(codes []string) []string {
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		c = strings.ToUpper(strings.TrimSpace(c))
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// RelayIndexQuotes fetches real-time index snapshots via Fuyao (interactive priority, code == 0)
// through the in-memory LiveRelay without writing to local storage.
func RelayIndexQuotes(ctx context.Context, store *storage.Store, codes []string, forceRefresh bool) RelayResult[string, SnapshotQuote] {
	return relayQuotesByKind(ctx, store, codes, "index", forceRefresh, defaultIndexRelay)
}

func relayQuotesByKind(
	ctx context.Context,
	store *storage.Store,
	codes []string,
	kind string,
	forceRefresh bool,
	relay *LiveRelay[string, SnapshotQuote],
) RelayResult[string, SnapshotQuote] {
	norm := normalizeCodes(codes)
	return relay.Get(ctx, norm, forceRefresh, func(fetchCtx context.Context, missing []string) (map[string]SnapshotQuote, string, error) {
		client, err := NewHithinkClientFromStore(fetchCtx, store)
		if err != nil {
			return nil, "hithink", err
		}
		client.Scheduler = SharedHithinkRequestScheduler
		client.Priority = PriorityInteractive

		quotes, err := client.FetchSnapshot(fetchCtx, missing, kind)
		res := make(map[string]SnapshotQuote, len(quotes))
		for _, q := range quotes {
			res[q.Code] = q
		}
		return res, "hithink", err
	})
}

// --- Futures live snapshot relay ---

// FuturesLiveSnapshot represents a transient real-time futures contract quote (never persisted).
type FuturesLiveSnapshot struct {
	Code         string   `json:"code"`
	Name         string   `json:"name"`
	LastPrice    float64  `json:"last_price"`
	PrevSettle   *float64 `json:"prev_settle,omitempty"`
	Open         float64  `json:"open"`
	High         float64  `json:"high"`
	Low          float64  `json:"low"`
	Change       *float64 `json:"change,omitempty"`
	ChangePct    *float64 `json:"change_pct,omitempty"`
	Volume       *float64 `json:"volume,omitempty"`
	OpenInterest *float64 `json:"open_interest,omitempty"`
	TradeDate    string   `json:"trade_date"`
	AsOf         string   `json:"as_of"`
	TimestampMs  int64    `json:"timestamp_ms"`
	Source       string   `json:"source"`
}

var defaultFuturesRelay = func() *LiveRelay[string, FuturesLiveSnapshot] {
	r := NewLiveRelay[string, FuturesLiveSnapshot](FuturesSource, 7*time.Second, DefaultMarketTTL)
	r.AsOfFunc = func(items map[string]FuturesLiveSnapshot) string {
		var maxTs int64
		for _, q := range items {
			if q.TimestampMs > maxTs {
				maxTs = q.TimestampMs
			}
		}
		if maxTs <= 0 {
			return ""
		}
		return time.UnixMilli(maxTs).In(shanghaiLoc).Format(time.RFC3339)
	}
	return r
}()

// RelayFuturesSnapshots fetches real-time futures snapshots via Fuyao (interactive priority, code == 0),
// falling back smoothly to Sina public futures quotes when Fuyao is unavailable, never writing to storage.
func RelayFuturesSnapshots(ctx context.Context, store *storage.Store, codes []string, forceRefresh bool) RelayResult[string, FuturesLiveSnapshot] {
	norm := normalizeCodes(codes)
	return defaultFuturesRelay.Get(ctx, norm, forceRefresh, func(fetchCtx context.Context, missing []string) (map[string]FuturesLiveSnapshot, string, error) {
		var hithinkErr error
		if client, err := NewHithinkClientFromStore(fetchCtx, store); err == nil {
			client.Scheduler = SharedHithinkRequestScheduler
			client.Priority = PriorityInteractive
			snaps, err := fetchHithinkFuturesSnapshots(fetchCtx, client, missing)
			if err == nil && len(snaps) > 0 {
				return snaps, FuturesSource, nil
			}
			hithinkErr = err
		} else {
			hithinkErr = err
		}

		sinaSnaps, sinaErr := fetchSinaFuturesSnapshots(fetchCtx, missing)
		if sinaErr == nil && len(sinaSnaps) > 0 {
			return sinaSnaps, "sina_futures", nil
		}
		if hithinkErr != nil {
			return nil, FuturesSource, hithinkErr
		}
		if sinaErr != nil {
			return nil, "sina_futures", sinaErr
		}
		return nil, FuturesSource, errors.New("未获取到期货实时快照")
	})
}

func fetchHithinkFuturesSnapshots(ctx context.Context, client *HithinkClient, codes []string) (map[string]FuturesLiveSnapshot, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	raw, err := client.Get(ctx, "/api/futures/prices/snapshot", map[string]string{
		"thscodes": strings.Join(codes, ","),
	})
	if err != nil {
		return nil, err
	}
	var env struct {
		Timestamp int64            `json:"timestamp"`
		Item      []map[string]any `json:"item"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	ts := env.Timestamp
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	asOf := time.UnixMilli(ts).In(shanghaiLoc).Format(time.RFC3339)
	tradeDate := msToShanghaiDate(ts)

	out := make(map[string]FuturesLiveSnapshot, len(env.Item))
	for _, row := range env.Item {
		code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
		lastP, ok := anyFloat(row["last_price"])
		if code == "" || !ok || lastP <= 0 {
			continue
		}
		openP, _ := anyFloat(row["open_price"])
		highP, _ := anyFloat(row["high_price"])
		lowP, _ := anyFloat(row["low_price"])
		if openP <= 0 {
			openP = lastP
		}
		if highP <= 0 {
			highP = lastP
		}
		if lowP <= 0 {
			lowP = lastP
		}
		prevSettle := futuresNumber(row["prev_settlement"])
		if prevSettle == nil {
			prevSettle = futuresNumber(row["prev_price"])
		}
		var chg, chgPct *float64
		if prevSettle != nil && *prevSettle > 0 {
			c := lastP - *prevSettle
			p := c / *prevSettle * 100
			chg = &c
			chgPct = &p
		}
		out[code] = FuturesLiveSnapshot{
			Code:         code,
			Name:         strings.TrimSpace(anyStr(row["name"])),
			LastPrice:    lastP,
			PrevSettle:   prevSettle,
			Open:         openP,
			High:         highP,
			Low:          lowP,
			Change:       chg,
			ChangePct:    chgPct,
			Volume:       futuresNumber(row["volume"]),
			OpenInterest: futuresNumber(row["open_interest"]),
			TradeDate:    tradeDate,
			AsOf:         asOf,
			TimestampMs:  ts,
			Source:       FuturesSource,
		}
	}
	return out, nil
}

// toSinaFuturesSymbol converts codes like AU2506.SHF, CUZL.SHF, CU0, or MA612.CZC to Sina's nf_* symbol.
func toSinaFuturesSymbol(code string) (string, bool) {
	raw := strings.ToUpper(strings.TrimSpace(code))
	if raw == "" {
		return "", false
	}
	parts := strings.Split(raw, ".")
	base := parts[0]
	exch := ""
	if len(parts) == 2 {
		exch = parts[1]
	} else if len(parts) > 2 || base == "" {
		return "", false
	}
	for _, suffix := range []string{"8888", "9999", "7777", "ZL"} {
		if strings.HasSuffix(base, suffix) && len(base) > len(suffix) {
			base = strings.TrimSuffix(base, suffix) + "0"
			break
		}
	}
	// Zhengzhou Commodity Exchange (CZC) uses 3-digit contract month like MA612 -> Sina expects 4 digits MA2612.
	if exch == "CZC" {
		i := 0
		for i < len(base) && base[i] >= 'A' && base[i] <= 'Z' {
			i++
		}
		if i > 0 && len(base)-i == 3 && base[i] >= '0' && base[i] <= '9' {
			base = base[:i] + "2" + base[i:]
		}
	}
	return "nf_" + base, true
}

func fetchSinaFuturesSnapshots(ctx context.Context, codes []string) (map[string]FuturesLiveSnapshot, error) {
	symToCodes := make(map[string][]string, len(codes))
	syms := make([]string, 0, len(codes))
	for _, c := range codes {
		if sym, ok := toSinaFuturesSymbol(c); ok {
			if _, exists := symToCodes[sym]; !exists {
				syms = append(syms, sym)
			}
			symToCodes[sym] = append(symToCodes[sym], c)
		}
	}
	if len(syms) == 0 {
		return nil, errors.New("无支持的期货代码")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://hq.sinajs.cn/list="+strings.Join(syms, ","), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", "https://finance.sina.com.cn/")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := (&http.Client{Timeout: 6 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sina futures HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}

	now := time.Now().In(shanghaiLoc)
	ts := now.UnixMilli()
	out := make(map[string]FuturesLiveSnapshot, len(syms))
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "var hq_str_") {
			continue
		}
		eqIdx := strings.Index(line, "=")
		if eqIdx <= len("var hq_str_") {
			continue
		}
		sym := line[len("var hq_str_"):eqIdx]
		mappedCodes, ok := symToCodes[sym]
		if !ok {
			continue
		}
		q1 := strings.Index(line[eqIdx:], "\"")
		q2 := strings.LastIndex(line, "\"")
		if q1 < 0 || q2 <= eqIdx+q1 {
			continue
		}
		fields := strings.Split(line[eqIdx+q1+1:q2], ",")
		if len(fields) < 18 {
			continue
		}
		lastP, err := strconv.ParseFloat(fields[8], 64)
		if err != nil || lastP <= 0 {
			continue
		}
		openP, _ := strconv.ParseFloat(fields[2], 64)
		highP, _ := strconv.ParseFloat(fields[3], 64)
		lowP, _ := strconv.ParseFloat(fields[4], 64)
		if openP <= 0 {
			openP = lastP
		}
		if highP <= 0 {
			highP = lastP
		}
		if lowP <= 0 {
			lowP = lastP
		}
		var prevSettle, chg, chgPct, vol, oi *float64
		if v, err := strconv.ParseFloat(fields[10], 64); err == nil && v > 0 {
			prevSettle = &v
			c := lastP - v
			p := c / v * 100
			chg = &c
			chgPct = &p
		}
		if v, err := strconv.ParseFloat(fields[14], 64); err == nil && v >= 0 {
			vol = &v
		}
		if v, err := strconv.ParseFloat(fields[13], 64); err == nil && v >= 0 {
			oi = &v
		}
		tradeDate := strings.TrimSpace(fields[17])
		if len(tradeDate) != 10 {
			tradeDate = now.Format("2006-01-02")
		}
		for _, code := range mappedCodes {
			out[code] = FuturesLiveSnapshot{
				Code:         code,
				Name:         strings.TrimSpace(fields[0]),
				LastPrice:    lastP,
				PrevSettle:   prevSettle,
				Open:         openP,
				High:         highP,
				Low:          lowP,
				Change:       chg,
				ChangePct:    chgPct,
				Volume:       vol,
				OpenInterest: oi,
				TradeDate:    tradeDate,
				AsOf:         now.Format(time.RFC3339),
				TimestampMs:  ts,
				Source:       "sina_futures",
			}
		}
	}
	return out, nil
}
