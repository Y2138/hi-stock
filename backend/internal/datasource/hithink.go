package datasource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

const DefaultHithinkBaseURL = "https://fuyao.aicubes.cn"

var (
	aShareCodeRe = regexp.MustCompile(`^\d{6}\.(?:SH|SZ|BJ)$`)
	neeqCodeRe   = regexp.MustCompile(`^\d{6}\.NQ$`)
	tickerCodeRe = regexp.MustCompile(`^\d{6}\.(?:SH|SZ|BJ|TI|OF)$`)
	priceCodeRe  = regexp.MustCompile(`^\d{6}\.(?:SH|SZ|BJ|TI)$`)
	shanghaiLoc  = func() *time.Location {
		if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			return loc
		}
		return time.FixedZone("CST", 8*3600)
	}()
)

// HithinkEnvelopeError represents a non-zero Fuyao business envelope code.
type HithinkEnvelopeError struct {
	Path      string
	Code      int
	Message   string
	RequestID string
}

func (e *HithinkEnvelopeError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hithink %s business error code=%d message=%s", e.Path, e.Code, e.Message)
	}
	return fmt.Sprintf("hithink %s business error code=%d", e.Path, e.Code)
}

// HithinkClient calls the Hithink (扶摇) REST API with strict `code == 0` envelope checks,
// rate limiting, and exponential backoff on HTTP 429/5xx and business code 4001.
// API keys never enter logs, URLs, or error messages.
type HithinkClient struct {
	BaseURL     string
	APIKey      string
	HTTP        *http.Client
	MinInterval time.Duration
	MaxRetries  int
	Scheduler   *HithinkRequestScheduler
	Priority    HithinkPriority

	mu      sync.Mutex
	lastReq time.Time
}

type HithinkEnvelope struct {
	Code      *int            `json:"code"`
	Message   any             `json:"message"`
	RequestID any             `json:"request_id"`
	Data      json.RawMessage `json:"data"`
}

func NewHithinkClient(baseURL, apiKey string) *HithinkClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultHithinkBaseURL
	}
	return &HithinkClient{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      strings.TrimSpace(apiKey),
		HTTP:        &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		MinInterval: 150 * time.Millisecond,
		MaxRetries:  3,
	}
}

// NewHithinkClientFromStore loads hithink_api_key from SQLite system_setting.
func NewHithinkClientFromStore(ctx context.Context, store *storage.Store) (*HithinkClient, error) {
	if store == nil || store.OLTP == nil {
		return nil, errors.New("oltp store is nil")
	}
	var key sql.NullString
	err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT hithink_api_key FROM system_setting WHERE singleton = 1`,
	).Scan(&key)
	if err != nil {
		return nil, errors.New("扶摇 API Key 未配置：请在设置 → 数据源凭据中填写")
	}
	trimmed := strings.TrimSpace(key.String)
	if trimmed == "" {
		return nil, errors.New("扶摇 API Key 未配置：请在设置 → 数据源凭据中填写")
	}
	return NewHithinkClient(DefaultHithinkBaseURL, trimmed), nil
}

// Get executes a rate-limited GET against Hithink and enforces business envelope `code == 0`.
func (c *HithinkClient) Get(ctx context.Context, path string, params map[string]string) (json.RawMessage, error) {
	return c.GetWithPriority(ctx, c.Priority, path, params)
}

// GetWithPriority executes a rate-limited GET using the configured scheduler (when set)
// or the client's local MinInterval limiter, enforcing `code == 0` and bounded backoff.
func (c *HithinkClient) GetWithPriority(ctx context.Context, priority HithinkPriority, path string, params map[string]string) (json.RawMessage, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("hithink api key is not configured")
	}
	u, err := url.Parse(c.BaseURL + path)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()

	retries := c.MaxRetries
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		var resp *http.Response
		var raw []byte
		doAttempt := func() error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				return err
			}
			req.Header.Set("X-api-key", c.APIKey)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "stock-workspace/1.0")
			r, err := c.HTTP.Do(req)
			if err != nil {
				return err
			}
			body, readErr := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			r.Body.Close()
			if readErr != nil {
				return readErr
			}
			resp = r
			raw = body
			return nil
		}

		var reqErr error
		if c.Scheduler != nil {
			reqErr = c.Scheduler.Schedule(ctx, priority, doAttempt)
		} else {
			if err := c.waitRateLimit(ctx); err != nil {
				return nil, err
			}
			reqErr = doAttempt()
		}
		if reqErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("hithink %s network error: %w", path, reqErr)
			if attempt < retries && sleepCtx(ctx, backoffDuration(attempt)) == nil {
				continue
			}
			return nil, lastErr
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			wait := backoffDuration(attempt)
			var retryAfter time.Duration
			if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
				if sec, err := strconv.Atoi(ra); err == nil && sec > 0 {
					if sec > 60 {
						sec = 60
					}
					retryAfter = time.Duration(sec) * time.Second
					wait = retryAfter
				}
			}
			detail := ""
			if resp.StatusCode == http.StatusTooManyRequests {
				detail = "request limit exceeded"
			}
			lastErr = &HithinkHttpError{Path: path, Status: resp.StatusCode, RetryAfter: retryAfter, Detail: detail}
			if attempt < retries && sleepCtx(ctx, wait) == nil {
				continue
			}
			return nil, lastErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			detail := strings.TrimSpace(string(raw))
			if len(detail) > 200 {
				detail = detail[:200]
			}
			return nil, &HithinkHttpError{Path: path, Status: resp.StatusCode, Detail: detail}
		}

		var env HithinkEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("hithink %s invalid json envelope: %w", path, err)
		}
		if env.Code == nil {
			return nil, fmt.Errorf("hithink %s envelope missing code", path)
		}
		if *env.Code != 0 {
			lastErr = &HithinkEnvelopeError{
				Path:      path,
				Code:      *env.Code,
				Message:   anyStr(env.Message),
				RequestID: anyStr(env.RequestID),
			}
			if *env.Code == 4001 && attempt < retries {
				if err := sleepCtx(ctx, backoffDuration(attempt+1)); err != nil {
					return nil, err
				}
				continue
			}
			return nil, lastErr
		}
		if len(env.Data) == 0 || string(env.Data) == "null" {
			return nil, fmt.Errorf("hithink %s returned empty data", path)
		}
		return env.Data, nil
	}
	return nil, lastErr
}

func (c *HithinkClient) waitRateLimit(ctx context.Context) error {
	if c.MinInterval <= 0 {
		return nil
	}
	c.mu.Lock()
	wait := c.MinInterval - time.Since(c.lastReq)
	if wait > 0 {
		c.lastReq = time.Now().Add(wait)
		c.mu.Unlock()
		return sleepCtx(ctx, wait)
	}
	c.lastReq = time.Now()
	c.mu.Unlock()
	return nil
}

func backoffDuration(attempt int) time.Duration {
	return time.Duration(1<<uint(attempt)) * 350 * time.Millisecond
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func shanghaiDateStartMs(ymd string) (int64, error) {
	t, err := time.ParseInLocation("2006-01-02", ymd, shanghaiLoc)
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

func shanghaiDateEndMs(ymd string) (int64, error) {
	ms, err := shanghaiDateStartMs(ymd)
	if err != nil {
		return 0, err
	}
	return ms + 24*3600*1000 - 1, nil
}

func msToShanghaiDate(ms int64) string {
	return time.UnixMilli(ms).In(shanghaiLoc).Format("2006-01-02")
}

// TickerIdentity represents a Fuyao ticker directory entry.
type TickerIdentity struct {
	Code            string
	Ticker          string
	Name            string
	Kind            string
	Exchange        string
	AssetType       string
	Currency        string
	SourceUpdatedAt string
}

// FetchTickers downloads the paginated ticker catalog from Fuyao.
func (c *HithinkClient) FetchTickers(ctx context.Context, assetTypes []string) ([]TickerIdentity, error) {
	const pageSize = 1000
	const maxPages = 60
	byCode := make(map[string]TickerIdentity)
	assetParam := strings.Join(assetTypes, ",")
	seenPages := map[string]bool{}

	for page := 0; page < maxPages; page++ {
		params := map[string]string{
			"limit":  strconv.Itoa(pageSize),
			"offset": strconv.Itoa(page * pageSize),
		}
		if assetParam != "" {
			params["asset_type"] = assetParam
		}
		raw, err := c.Get(ctx, "/api/meta/tickers/list", params)
		if err != nil {
			return nil, err
		}
		var env struct {
			Timestamp int64            `json:"timestamp"`
			Item      []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("decode tickers list: %w", err)
		}
		if env.Item == nil || env.Timestamp <= 0 {
			return nil, errors.New("扶摇标的目录缺少有效 item 或 timestamp")
		}
		pageKey, _ := json.Marshal(env.Item)
		if seenPages[string(pageKey)] {
			return nil, errors.New("扶摇标的目录返回重复页")
		}
		seenPages[string(pageKey)] = true
		updatedAt := time.Now().UTC().Format(time.RFC3339Nano)
		if env.Timestamp > 0 {
			updatedAt = time.UnixMilli(env.Timestamp).UTC().Format(time.RFC3339Nano)
		}
		for _, row := range env.Item {
			code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
			name := strings.TrimSpace(anyStr(row["name"]))
			assetType := strings.TrimSpace(anyStr(row["asset_type"]))
			if !tickerCodeRe.MatchString(code) {
				continue
			} // Legacy deliberately excludes extended codes.
			if name == "" {
				return nil, errors.New("扶摇标的目录包含不完整身份")
			}
			kind := mapAssetTypeToKind(assetType)
			if kind == "" {
				return nil, errors.New("扶摇标的目录包含未知资产类型")
			}
			exchange := strings.ToUpper(strings.TrimSpace(anyStr(row["exchange"])))
			currency := strings.ToUpper(strings.TrimSpace(anyStr(row["currency"])))
			if currency == "" {
				currency = "CNY"
			}
			byCode[code] = TickerIdentity{
				Code:            code,
				Ticker:          code[:6],
				Name:            name,
				Kind:            kind,
				Exchange:        exchange,
				AssetType:       assetType,
				Currency:        currency,
				SourceUpdatedAt: updatedAt,
			}
		}
		if len(env.Item) < pageSize {
			break
		}
		if page == maxPages-1 {
			return nil, errors.New("扶摇标的目录超过分页上限")
		}
	}
	if len(byCode) == 0 {
		return nil, errors.New("扶摇标的目录为空")
	}
	out := make([]TickerIdentity, 0, len(byCode))
	for _, v := range byCode {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

func mapAssetTypeToKind(assetType string) string {
	switch assetType {
	case "a-share":
		return "stock"
	case "a-share-index":
		return "index"
	case "fund-etf":
		return "etf"
	case "fund-lof", "fund-otc", "fund-reits":
		return "fund"
	default:
		return ""
	}
}

// FetchTradingDays downloads the A-share open trading calendar from Fuyao.
func (c *HithinkClient) FetchTradingDays(ctx context.Context) ([]string, error) {
	raw, err := c.Get(ctx, "/api/a-share/calendar/trading-days", nil)
	if err != nil {
		return nil, err
	}
	var env struct {
		Timestamp int64 `json:"timestamp"`
		Item      []struct {
			Date any `json:"date"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode trading days: %w", err)
	}
	if len(env.Item) == 0 || env.Timestamp <= 0 {
		return nil, errors.New("扶摇交易日历缺少有效 item 或 timestamp")
	}
	dates := make([]string, 0, len(env.Item))
	seen := map[string]bool{}
	for _, row := range env.Item {
		at, err := time.Parse("20060102", anyStr(row.Date))
		if err != nil {
			return nil, errors.New("扶摇交易日历包含非法日期")
		}
		day := at.Format("2006-01-02")
		if !seen[day] {
			dates = append(dates, day)
			seen[day] = true
		}
	}

	sort.Strings(dates)
	return dates, nil
}

// BoardIdentity represents a THS board catalog item.
type BoardIdentity struct {
	Code            string
	Name            string
	BoardType       string
	SourceUpdatedAt string
}

var boardTagMap = map[string]string{
	"industry": "industry",
	"concept":  "cn_concept",
	"region":   "region",
	"special":  "tszs",
}

// FetchBoardCatalog fetches THS industry/concept/region/special board definitions.
func (c *HithinkClient) FetchBoardCatalog(ctx context.Context, boardType string) ([]BoardIdentity, error) {
	tag, ok := boardTagMap[boardType]
	if !ok {
		return nil, fmt.Errorf("unsupported board type: %s", boardType)
	}
	raw, err := c.Get(ctx, "/api/a-share-index/catalog/ths-index-list", map[string]string{"tag": tag})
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
	if len(env.Item) == 0 || env.Timestamp <= 0 {
		return nil, errors.New("扶摇板块目录缺少有效 item 或 timestamp")
	}
	updatedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if env.Timestamp > 0 {
		updatedAt = time.UnixMilli(env.Timestamp).UTC().Format(time.RFC3339Nano)
	}
	out := make([]BoardIdentity, 0, len(env.Item))
	for _, row := range env.Item {
		code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
		name := strings.TrimSpace(anyStr(row["name"]))
		if !priceCodeRe.MatchString(code) || !strings.HasSuffix(code, ".TI") || name == "" {
			return nil, errors.New("扶摇板块身份不完整")
		}
		out = append(out, BoardIdentity{
			Code:            code,
			Name:            name,
			BoardType:       boardType,
			SourceUpdatedAt: updatedAt,
		})
	}
	return out, nil
}

// BoardMember represents a constituent stock of a board/index.
type BoardMember struct {
	Code            string
	Ticker          string
	Name            string
	SourceUpdatedAt string
}

// FetchBoardConstituents downloads the constituent stocks for a THS board or index.
func (c *HithinkClient) FetchBoardConstituents(ctx context.Context, boardCode string) ([]BoardMember, error) {
	raw, err := c.Get(ctx, "/api/a-share-index/constituents/ths-stock-list", map[string]string{
		"thscode": strings.ToUpper(strings.TrimSpace(boardCode)),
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
	if len(env.Item) == 0 || env.Timestamp <= 0 {
		return nil, errors.New("扶摇板块成分缺少有效 item 或 timestamp")
	}
	out := make([]BoardMember, 0, len(env.Item))
	for _, row := range env.Item {
		code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
		name := strings.TrimSpace(anyStr(row["name"]))
		// THS thematic indices can include NEEQ securities. Only known non-A
		// members are out of scope; unknown or malformed rows still reject the batch.
		if strings.HasSuffix(boardCode, ".TI") && neeqCodeRe.MatchString(code) {
			continue
		}
		if !aShareCodeRe.MatchString(code) || name == "" {
			return nil, errors.New("扶摇板块成分身份不完整")
		}
		out = append(out, BoardMember{
			Code:            code,
			Ticker:          code[:6],
			Name:            name,
			SourceUpdatedAt: time.UnixMilli(env.Timestamp).UTC().Format(time.RFC3339Nano),
		})
	}
	if len(out) == 0 {
		return nil, errors.New("板块没有可核 A 股成分，保留原名单")
	}
	return out, nil
}

// SnapshotQuote represents a real-time or closing snapshot bar from Fuyao.
type SnapshotQuote struct {
	Code           string
	TimestampMs    int64
	TimestampKnown bool
	TradeDate      string
	Open           float64
	High           float64
	Low            float64
	Close          float64
	Volume         *float64
	Turnover       *float64
	PrevClose      *float64
}

// FetchSnapshot fetches batch quotes for stock, index, or etf codes.
func (c *HithinkClient) FetchSnapshot(ctx context.Context, codes []string, kind string) ([]SnapshotQuote, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	path := "/api/a-share/prices/snapshot"
	batchSize := 200
	switch kind {
	case "index", "board", "sector":
		path = "/api/a-share-index/prices/snapshot"
	case "etf", "fund":
		path = "/api/fund/market/snapshot"
		batchSize = 1
	}

	var out []SnapshotQuote
	for i := 0; i < len(codes); i += batchSize {
		end := i + batchSize
		if end > len(codes) {
			end = len(codes)
		}
		chunk := codes[i:end]
		params := map[string]string{}
		if batchSize == 1 {
			params["thscode"] = chunk[0]
		} else {
			params["thscodes"] = strings.Join(chunk, ",")
		}
		raw, err := c.Get(ctx, path, params)
		if err != nil {
			return out, err
		}
		var env struct {
			Timestamp int64            `json:"timestamp"`
			Item      []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return out, err
		}
		tsKnown := env.Timestamp > 0
		ts := env.Timestamp
		if !tsKnown {
			ts = time.Now().UnixMilli()
		}
		day := msToShanghaiDate(ts)
		for _, row := range env.Item {
			code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
			closeP, ok := anyFloat(row["last_price"])
			if code == "" || !ok || closeP <= 0 {
				continue
			}
			openP, _ := anyFloat(row["open_price"])
			highP, _ := anyFloat(row["high_price"])
			lowP, _ := anyFloat(row["low_price"])
			if openP <= 0 {
				openP = closeP
			}
			if highP <= 0 {
				highP = closeP
			}
			if lowP <= 0 {
				lowP = closeP
			}
			var volPtr, turnPtr, prevPtr *float64
			if v, ok := anyFloat(row["volume"]); ok {
				volPtr = &v
			}
			if v, ok := anyFloat(row["turnover"]); ok {
				turnPtr = &v
			}
			if v, ok := anyFloat(row["prev_price"]); ok && v > 0 {
				prevPtr = &v
			}
			out = append(out, SnapshotQuote{
				Code:           code,
				TimestampMs:    ts,
				TimestampKnown: tsKnown,
				TradeDate:      day,
				Open:           openP,
				High:           highP,
				Low:            lowP,
				Close:          closeP,
				Volume:         volPtr,
				Turnover:       turnPtr,
				PrevClose:      prevPtr,
			})
		}
	}
	return out, nil
}

var ErrNoKline = errors.New("no Fuyao daily bars")

// FetchKline fetches daily OHLCV bars via Fuyao with automatic stock -> index -> fund routing.
func (c *HithinkClient) FetchKline(ctx context.Context, code, startYMD, endYMD, adjust string) ([]BarRecord, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !priceCodeRe.MatchString(code) {
		return nil, fmt.Errorf("invalid price code: %s", code)
	}
	startMs, err := shanghaiDateStartMs(startYMD)
	if err != nil {
		return nil, err
	}
	endMs, err := shanghaiDateEndMs(endYMD)
	if err != nil {
		return nil, err
	}
	if adjust == "" {
		adjust = "forward"
	}

	type klineRoute struct {
		path           string
		supportsAdjust bool
	}
	routes := []klineRoute{
		{"/api/a-share/prices/historical", true},
		{"/api/a-share-index/prices/historical", false},
		{"/api/fund/market/historical", false},
	}
	if strings.HasSuffix(code, ".TI") || strings.HasPrefix(code, "000") && strings.HasSuffix(code, ".SH") || strings.HasPrefix(code, "399") {
		routes = []klineRoute{
			{"/api/a-share-index/prices/historical", false},
			{"/api/a-share/prices/historical", true},
			{"/api/fund/market/historical", false},
		}
	}

	var failures []string
	for _, rt := range routes {
		params := map[string]string{
			"thscode":  code,
			"interval": "1d",
			"start":    strconv.FormatInt(startMs, 10),
			"end":      strconv.FormatInt(endMs, 10),
		}
		if rt.supportsAdjust {
			params["adjust"] = adjust
		}
		raw, err := c.Get(ctx, rt.path, params)
		if err != nil {
			var envErr *HithinkEnvelopeError
			if errors.As(err, &envErr) && (envErr.Code == 1002 || envErr.Code == 3001 || envErr.Code == 3002 || envErr.Code == 3004) {
				failures = append(failures, fmt.Sprintf("%s: code=%d", rt.path, envErr.Code))
				continue
			}
			return nil, err
		}
		var env struct {
			Item []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		if len(env.Item) == 0 {
			failures = append(failures, rt.path+": 0 bars")
			continue
		}
		adj := "none"
		if rt.supportsAdjust {
			adj = adjust
		}
		bars := make([]BarRecord, 0, len(env.Item))
		for _, row := range env.Item {
			dms, ok := anyFloat(row["date_ms"])
			if !ok || dms < float64(startMs) || dms > float64(endMs) {
				continue
			}
			closeP, ok := anyFloat(row["close_price"])
			if !ok || closeP <= 0 {
				continue
			}
			openP, _ := anyFloat(row["open_price"])
			highP, _ := anyFloat(row["high_price"])
			lowP, _ := anyFloat(row["low_price"])
			if lowP <= 0 || lowP > min(openP, closeP) || highP < max(openP, closeP) {
				continue
			}
			day := msToShanghaiDate(int64(dms))
			var volPtr, turnPtr *float64
			if v, ok := anyFloat(row["volume"]); ok {
				volPtr = &v
			}
			if v, ok := anyFloat(row["turnover"]); ok {
				turnPtr = &v
			}
			bars = append(bars, BarRecord{
				Freq:       "day",
				BarDate:    day,
				BarTime:    day + "T15:00:00+08:00",
				Open:       openP,
				High:       highP,
				Low:        lowP,
				Close:      closeP,
				Volume:     volPtr,
				Turnover:   turnPtr,
				Adjustment: adj,
				Channel:    "hithink",
			})
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].BarDate < bars[j].BarDate })
		return bars, nil
	}
	return nil, fmt.Errorf("%w for %s (%s)", ErrNoKline, code, strings.Join(failures, "; "))
}

// FetchLimitPool fetches all pages of limit_up, limit_down, or limit_break events for tradeDate.
func (c *HithinkClient) FetchLimitPool(ctx context.Context, dataset, tradeDate string) ([]map[string]any, error) {
	paths := map[string]string{
		"up":    "/api/a-share/special-data/limit-up-pool",
		"down":  "/api/a-share/special-data/limit-down-pool",
		"break": "/api/a-share/special-data/limit-break-pool",
	}
	path, ok := paths[dataset]
	if !ok {
		return nil, fmt.Errorf("unknown limit pool dataset: %s", dataset)
	}
	dateMs, err := shanghaiDateStartMs(tradeDate)
	if err != nil {
		return nil, err
	}
	var all []map[string]any
	for page := 1; page <= 20; page++ {
		raw, err := c.Get(ctx, path, map[string]string{
			"date_ms": strconv.FormatInt(dateMs, 10),
			"page":    strconv.Itoa(page),
			"size":    "200",
		})
		if err != nil {
			return all, err
		}
		var env struct {
			Pagination struct {
				Page  int `json:"page"`
				Pages int `json:"pages"`
			} `json:"pagination"`
			Item []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return all, err
		}
		all = append(all, env.Item...)
		if env.Pagination.Pages <= page || len(env.Item) == 0 {
			break
		}
	}
	return all, nil
}

// FetchDragonTiger fetches dragon-tiger list items for boardType ("all"|"org"|"hot_money").
func (c *HithinkClient) FetchDragonTiger(ctx context.Context, boardType, tradeDate string) ([]map[string]any, error) {
	raw, err := c.Get(ctx, "/api/a-share/special-data/dragon-tiger-list", map[string]string{
		"board_type": boardType,
		"date":       tradeDate,
	})
	if err != nil {
		return nil, err
	}
	var env struct {
		StockItems []map[string]any `json:"stock_items"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return env.StockItems, nil
}

// ValuationQuote holds valuation snapshot fields.
type ValuationQuote struct {
	Code       string
	AsOfDate   string
	PeTTM      *float64
	PB         *float64
	PsTTM      *float64
	RawSummary string
}

// FetchValuations fetches valuation snapshots for up to 100 codes per request.
func (c *HithinkClient) FetchValuations(ctx context.Context, codes []string) ([]ValuationQuote, error) {
	var out []ValuationQuote
	for i := 0; i < len(codes); i += 100 {
		end := i + 100
		if end > len(codes) {
			end = len(codes)
		}
		raw, err := c.Get(ctx, "/api/a-share/valuations/snapshot", map[string]string{
			"thscodes": strings.Join(codes[i:end], ","),
		})
		if err != nil {
			return out, err
		}
		var env struct {
			Timestamp int64            `json:"timestamp"`
			Item      []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return out, err
		}
		ts := env.Timestamp
		if ts <= 0 || env.Item == nil {
			return out, errors.New("扶摇估值快照缺少有效 timestamp 或 item")
		}
		asOf := msToShanghaiDate(ts)
		for _, row := range env.Item {
			code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
			if code == "" {
				continue
			}
			var pe, pb, ps *float64
			if v, ok := anyFloat(row["pe_ttm"]); ok {
				pe = &v
			}
			if v, ok := anyFloat(row["pb_mrq"]); ok {
				pb = &v
			}
			if v, ok := anyFloat(row["ps_ttm"]); ok {
				ps = &v
			}
			summary, _ := json.Marshal(row)
			out = append(out, ValuationQuote{
				Code:       code,
				AsOfDate:   asOf,
				PeTTM:      pe,
				PB:         pb,
				PsTTM:      ps,
				RawSummary: string(summary),
			})
		}
	}
	return out, nil
}

// FundamentalQuote holds derived quarterly fundamental metrics.
type FundamentalQuote struct {
	Code              string
	AsOfDate          string
	ReportPeriod      string
	Revenue           *float64
	NetProfit         *float64
	OperatingCashflow *float64
	ROE               *float64
	GrossMargin       *float64
	DebtRatio         *float64
	RawSummary        string
}

// FetchLatestFundamental fetches latest matching quarterly income/balance/cashflow statements.
func (c *HithinkClient) FetchLatestFundamental(ctx context.Context, code string) (*FundamentalQuote, error) {
	fetchStmt := func(path string) ([]map[string]any, error) {
		raw, err := c.Get(ctx, path, map[string]string{
			"thscode": code,
			"period":  "quarterly",
			"limit":   "4",
		})
		if err != nil {
			return nil, err
		}
		var env struct {
			Item []map[string]any `json:"item"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		return env.Item, nil
	}
	inc, err := fetchStmt("/api/a-share/financials/income-statements")
	if err != nil {
		return nil, err
	}
	bal, err := fetchStmt("/api/a-share/financials/balance-sheets")
	if err != nil {
		return nil, err
	}
	cf, err := fetchStmt("/api/a-share/financials/cash-flow-statements")
	if err != nil {
		return nil, err
	}

	balByPeriod := map[int64]map[string]any{}
	for _, r := range bal {
		if ms, ok := anyFloat(r["period_end_ms"]); ok && ms > 0 {
			balByPeriod[int64(ms)] = r
		}
	}
	cfByPeriod := map[int64]map[string]any{}
	for _, r := range cf {
		if ms, ok := anyFloat(r["period_end_ms"]); ok && ms > 0 {
			cfByPeriod[int64(ms)] = r
		}
	}

	var bestPeriod int64
	var incRow, balRow, cfRow map[string]any
	for _, r := range inc {
		msf, ok := anyFloat(r["period_end_ms"])
		if !ok || msf <= 0 {
			continue
		}
		ms := int64(msf)
		br, okB := balByPeriod[ms]
		cr, okC := cfByPeriod[ms]
		if okB && okC && ms > bestPeriod {
			bestPeriod = ms
			incRow, balRow, cfRow = r, br, cr
		}
	}
	if bestPeriod == 0 {
		return nil, fmt.Errorf("no common financial report period for %s", code)
	}

	var rev, cost, np, assets, debt, equity, ocf, roe, gm, dr *float64
	if v, ok := anyFloat(incRow["operating_income"]); ok {
		rev = &v
	}
	if v, ok := anyFloat(incRow["operating_costs"]); ok {
		cost = &v
	}
	if v, ok := anyFloat(incRow["net_profit"]); ok {
		np = &v
	}
	if v, ok := anyFloat(balRow["assets_total"]); ok {
		assets = &v
	}
	if v, ok := anyFloat(balRow["total_debt"]); ok {
		debt = &v
	}
	if v, ok := anyFloat(balRow["holder_equity_total"]); ok {
		equity = &v
	}
	if v, ok := anyFloat(cfRow["act_cash_flow_net"]); ok {
		ocf = &v
	} else if v, ok := anyFloat(cfRow["net_cash_flows_from_operating_activities"]); ok {
		ocf = &v
	} else if v, ok := anyFloat(cfRow["operating_cash_flow"]); ok {
		ocf = &v
	}
	if np != nil && equity != nil && *equity != 0 {
		val := (*np / *equity) * 100
		roe = &val
	}
	if rev != nil && cost != nil && *rev > 0 {
		val := ((*rev - *cost) / *rev) * 100
		gm = &val
	}
	if debt != nil && assets != nil && *assets > 0 {
		val := (*debt / *assets) * 100
		dr = &val
	}

	asOfMs := bestPeriod
	for _, r := range []map[string]any{incRow, balRow, cfRow} {
		rms, ok := anyFloat(r["report_date_ms"])
		if !ok || int64(rms) < bestPeriod {
			return nil, errors.New("扶摇财务报表缺少有效披露日期")
		}
		asOfMs = max(asOfMs, int64(rms))
	}
	rawSum, _ := json.Marshal(map[string]any{
		"period_end":            msToShanghaiDate(bestPeriod),
		"as_of":                 msToShanghaiDate(asOfMs),
		"disclosure_date_basis": "reported", "report_date_ms": asOfMs,
		"parent_holder_net_profit":  incRow["parent_holder_net_profit"],
		"accounts_receivable":       balRow["accounts_receivable"],
		"pay_fixed_assets_etc_cash": cfRow["pay_fixed_assets_etc_cash"],
	})
	return &FundamentalQuote{
		Code:              code,
		AsOfDate:          msToShanghaiDate(asOfMs),
		ReportPeriod:      msToShanghaiDate(bestPeriod),
		Revenue:           rev,
		NetProfit:         np,
		OperatingCashflow: ocf,
		ROE:               roe,
		GrossMargin:       gm,
		DebtRatio:         dr,
		RawSummary:        string(rawSum),
	}, nil
}

// BarRecord represents a single OHLCV bar ready to upsert into DuckDB market_bar.
type BarRecord struct {
	InstrumentID int64
	Freq         string
	BarDate      string // YYYY-MM-DD
	BarTime      string
	Open         float64
	High         float64
	Low          float64
	Close        float64
	Volume       *float64
	Turnover     *float64
	Adjustment   string
	Channel      string
	PrevClose    *float64
	VolumeUnit   string
}

// UpsertBarsToDuckDB replaces overlapping bars for (instrument_id, freq, bar_date, bar_time)
// and appends the fresh rows into DuckDB market_bar.
func UpsertBarsToDuckDB(ctx context.Context, duck *storage.DuckDBStore, bars []BarRecord) (int, error) {
	if len(bars) == 0 {
		return 0, nil
	}
	tx, err := duck.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	delStmt, err := tx.PrepareContext(ctx, `
		DELETE FROM market_bar
		WHERE instrument_id = ? AND freq = ? AND bar_date = CAST(? AS DATE) AND bar_time = CAST(? AS TIMESTAMPTZ)
	`)
	if err != nil {
		return 0, err
	}
	defer delStmt.Close()

	insStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO market_bar
		  (instrument_id, freq, bar_date, bar_time, open, high, low, close, volume, adjustment, channel, fetched_at, turnover, prev_close, volume_unit)
		VALUES (?, ?, CAST(? AS DATE), CAST(? AS TIMESTAMPTZ), ?, ?, ?, ?, ?, ?, ?, CAST(? AS TIMESTAMPTZ), ?, ?, ?)
	`)
	if err != nil {
		return 0, err
	}
	defer insStmt.Close()

	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	written := 0
	for _, b := range bars {
		barTime := b.BarTime
		if barTime == "" {
			barTime = b.BarDate + "T15:00:00+08:00"
		}
		adj := b.Adjustment
		if adj == "" {
			adj = "forward"
		}
		ch := b.Channel
		if ch == "" {
			ch = "hithink"
		}
		if _, err := delStmt.ExecContext(ctx, b.InstrumentID, b.Freq, b.BarDate, barTime); err != nil {
			return written, err
		}
		if _, err := insStmt.ExecContext(ctx,
			b.InstrumentID, b.Freq, b.BarDate, barTime,
			b.Open, b.High, b.Low, b.Close, b.Volume,
			adj, ch, nowISO, b.Turnover, b.PrevClose, b.VolumeUnit,
		); err != nil {
			return written, err
		}
		written++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return written, nil
}

func anyStr(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(v)
	}
}

func anyFloat(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}
