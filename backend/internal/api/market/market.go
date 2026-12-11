package market

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/indicators"
)

var instrumentKinds = []string{"stock", "etf", "index", "board", "fund", "futures"}
var marketFreqs = []string{"day", "30m", "futures_day"}

var remoteSearchLimiter = struct {
	sync.Mutex
	last time.Time
}{}

type instrumentRow struct {
	ID              string          `json:"id"`
	Code            string          `json:"code"`
	Name            string          `json:"name"`
	Kind            string          `json:"kind"`
	SectorCode      *string         `json:"sector_code"`
	Ticker          *string         `json:"ticker"`
	Exchange        *string         `json:"exchange"`
	SourceAssetType *string         `json:"source_asset_type"`
	LifecycleStatus string          `json:"lifecycle_status"`
	Capabilities    map[string]bool `json:"capabilities"`
	Persisted       bool            `json:"persisted"`
}

type remoteInstrumentRow struct {
	Code            string          `json:"code"`
	Name            string          `json:"name"`
	Kind            string          `json:"kind"`
	SectorCode      *string         `json:"sector_code"`
	Ticker          *string         `json:"ticker"`
	Exchange        *string         `json:"exchange"`
	SourceAssetType *string         `json:"source_asset_type"`
	LifecycleStatus string          `json:"lifecycle_status"`
	Capabilities    map[string]bool `json:"capabilities"`
	Persisted       bool            `json:"persisted"`
}

type barRow struct {
	BarDate    string   `json:"bar_date"`
	BarTime    string   `json:"bar_time"`
	Open       float64  `json:"open"`
	High       float64  `json:"high"`
	Low        float64  `json:"low"`
	Close      float64  `json:"close"`
	Volume     *float64 `json:"volume"`
	VolumeUnit *string  `json:"volume_unit"`
	Turnover   *float64 `json:"turnover"`
	MA5        *float64 `json:"ma5"`
	MA10       *float64 `json:"ma10"`
	MA20       *float64 `json:"ma20"`
	MA60       *float64 `json:"ma60"`
	DIF        *float64 `json:"dif"`
	DEA        *float64 `json:"dea"`
	MACDHist   *float64 `json:"macd_hist"`
	RSI14      *float64 `json:"rsi14"`
	Adjustment *string  `json:"adjustment"`
	Channel    string   `json:"channel"`
	FetchedAt  *string  `json:"fetched_at"`
}

type rawBar struct {
	BarDate    string
	BarTime    string
	Open       float64
	High       float64
	Low        float64
	Close      float64
	Volume     *float64
	VolumeUnit *string
	Turnover   *float64
	Adjustment *string
	Channel    string
	FetchedAt  *string
}

func (a *API) health(w http.ResponseWriter, r *http.Request) (int, any, error) {
	if a.store == nil {
		return http.StatusServiceUnavailable, map[string]any{
			"status":         "error",
			"db":             map[string]any{"status": "error"},
			"disk":           map[string]any{"error": "磁盘占用不可读"},
			"uptime_seconds": int64(time.Since(a.startedAt).Seconds()),
		}, nil
	}

	dbStatus := "ok"
	httpStatus := http.StatusOK
	overall := "ok"
	if err := a.store.Health(r.Context()); err != nil {
		dbStatus = "error"
		overall = "error"
		httpStatus = http.StatusServiceUnavailable
	}

	diskPayload := any(map[string]any{})
	if usage, err := a.store.DiskUsage(); err == nil {
		diskPayload = map[string]any{
			"oltp_bytes":  usage.OLTPBytes,
			"olap_bytes":  usage.OLAPBytes,
			"blob_bytes":  usage.BlobBytes,
			"total_bytes": usage.TotalBytes,
		}
	} else {
		diskPayload = map[string]any{"error": "磁盘占用不可读"}
		if overall == "ok" {
			overall = "degraded"
		}
	}

	return httpStatus, map[string]any{
		"status":         overall,
		"db":             map[string]any{"status": dbStatus},
		"disk":           diskPayload,
		"uptime_seconds": int64(time.Since(a.startedAt).Seconds()),
	}, nil
}

func (a *API) instruments(r *http.Request) (any, error) {
	q := queryMap(r)
	kind := strings.TrimSpace(firstQuery(q, "kind"))
	if kind != "" && !containsString(instrumentKinds, kind) {
		return nil, httpserver.BadRequest("kind 必须是 stock/etf/index/board/fund/futures")
	}
	limit, err := parseQueryInt(firstQuery(q, "limit"), 50, 1, 200, "limit")
	if err != nil {
		return nil, err
	}
	return a.searchInstruments(r.Context(), instrumentSearchOptions{
		Kind:      kind,
		AssetType: strings.TrimSpace(firstQuery(q, "asset_type")),
		Query:     strings.TrimSpace(firstQuery(q, "q")),
		Limit:     limit,
	})
}

func (a *API) instrumentSearch(r *http.Request) (any, error) {
	q := queryMap(r)
	kind := strings.TrimSpace(firstQuery(q, "kind"))
	if kind != "" && !containsString(instrumentKinds, kind) {
		return nil, httpserver.BadRequest("kind 必须是 stock/etf/index/board/fund/futures")
	}
	query := strings.TrimSpace(firstQuery(q, "q"))
	if query == "" {
		return nil, httpserver.BadRequest("缺少 query 参数 q")
	}
	local, err := a.searchInstruments(r.Context(), instrumentSearchOptions{
		Kind:      kind,
		AssetType: strings.TrimSpace(firstQuery(q, "asset_type")),
		Query:     query,
		Limit:     50,
	})
	if err != nil {
		return nil, err
	}
	remoteValue := firstQuery(q, "remote")
	if remoteValue != "1" && remoteValue != "true" {
		return map[string]any{"local": local, "remote": []any{}}, nil
	}
	remote, err := a.remoteInstrumentSearch(r.Context(), query)
	if err != nil {
		return nil, httpserver.ServiceUnavailable(
			"REMOTE_SEARCH_UNAVAILABLE",
			"远程标的搜索暂不可用，本地结果仍可继续使用",
			map[string]any{"local": local},
		)
	}
	localCodes := map[string]bool{}
	for _, item := range local {
		localCodes[item.Code] = true
	}
	filtered := make([]remoteInstrumentRow, 0, len(remote))
	for _, item := range remote {
		if !localCodes[item.Code] {
			filtered = append(filtered, item)
		}
	}
	return map[string]any{"local": local, "remote": filtered}, nil
}

func (a *API) remoteInstrumentSearch(ctx context.Context, keyword string) ([]remoteInstrumentRow, error) {
	if len([]rune(keyword)) > 80 {
		return nil, errors.New("hithink remote search query is too long")
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	var key sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT hithink_api_key FROM system_setting WHERE singleton = 1`).Scan(&key); err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(key.String)
	if !key.Valid || apiKey == "" {
		return nil, errors.New("hithink api key is not configured")
	}
	endpoint, err := url.Parse("https://fuyao.aicubes.cn/api/meta/tickers/search")
	if err != nil {
		return nil, err
	}
	queryValues := endpoint.Query()
	queryValues.Set("q", keyword)
	queryValues.Set("limit", "20")
	endpoint.RawQuery = queryValues.Encode()
	payload, err := a.fetchRemoteTickerSearch(ctx, endpoint.String(), apiKey)
	if err != nil {
		return nil, err
	}
	result := make([]remoteInstrumentRow, 0, len(payload.Item))
	for _, row := range payload.Item {
		code := strings.ToUpper(strings.TrimSpace(asString(row["thscode"])))
		name := strings.TrimSpace(asString(row["name"]))
		assetType := strings.TrimSpace(asString(row["asset_type"]))
		exchange := strings.ToUpper(strings.TrimSpace(asString(row["exchange"])))
		if !remoteTickerCode(code) {
			continue
		}
		if name == "" {
			return nil, errors.New("hithink remote ticker identity is incomplete")
		}
		kind := ""
		switch assetType {
		case "a-share":
			kind = "stock"
		case "a-share-index":
			kind = "index"
		case "fund-etf":
			kind = "etf"
		case "fund-lof", "fund-otc", "fund-reits":
			kind = "fund"
		default:
			return nil, errors.New("hithink remote ticker asset type is unknown")
		}
		if exchange != "" && exchange != "SH" && exchange != "SZ" && exchange != "BJ" {
			return nil, errors.New("hithink remote ticker exchange is unknown")
		}
		var exchangePointer *string
		if exchange != "" {
			exchangePointer = &exchange
		}
		assetTypePointer := assetType
		ticker := code[:6]
		result = append(result, remoteInstrumentRow{
			Code: code, Name: name, Kind: kind,
			SectorCode: nil, Ticker: &ticker, Exchange: exchangePointer,
			SourceAssetType: &assetTypePointer, LifecycleStatus: "active",
			Capabilities: map[string]bool{}, Persisted: false,
		})
	}
	return result, nil
}

func (a *API) fetchRemoteTickerSearch(
	ctx context.Context,
	endpoint, apiKey string,
) (struct {
	Item []map[string]any `json:"item"`
}, error) {
	var payload struct {
		Item []map[string]any `json:"item"`
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := waitRemoteSearchSlot(ctx); err != nil {
			return payload, err
		}
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			cancel()
			return payload, err
		}
		request.Header.Set("X-api-key", apiKey)
		request.Header.Set("Accept", "application/json")
		request.Header.Set("User-Agent", "stock-workspace/1.0")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			cancel()
			lastErr = err
			if attempt < 2 {
				_ = sleepContext(ctx, time.Duration(500<<attempt)*time.Millisecond)
				continue
			}
			return payload, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, 4<<20))
		response.Body.Close()
		cancel()
		if readErr != nil {
			return payload, readErr
		}
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			lastErr = errors.New("hithink remote search HTTP " + strconv.Itoa(response.StatusCode))
			if attempt < 2 {
				_ = sleepContext(ctx, time.Duration(1<<attempt)*time.Second)
				continue
			}
			return payload, lastErr
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return payload, errors.New("hithink remote search HTTP " + strconv.Itoa(response.StatusCode))
		}
		var envelope struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return payload, err
		}
		if envelope.Code == 4001 && attempt < 2 {
			lastErr = errors.New("hithink remote search rate limited")
			_ = sleepContext(ctx, time.Duration(1<<attempt)*time.Second)
			continue
		}
		if envelope.Code != 0 {
			return payload, errors.New("hithink remote search business envelope failed")
		}
		if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
			return payload, errors.New("hithink remote search returned empty data")
		}
		if err := json.Unmarshal(envelope.Data, &payload); err != nil {
			return payload, err
		}
		if payload.Item == nil {
			return payload, errors.New("hithink remote search item is missing")
		}
		return payload, nil
	}
	if lastErr == nil {
		lastErr = errors.New("hithink remote search failed")
	}
	return payload, lastErr
}

func waitRemoteSearchSlot(ctx context.Context) error {
	remoteSearchLimiter.Lock()
	wait := 3*time.Second - time.Since(remoteSearchLimiter.last)
	if wait > 0 {
		remoteSearchLimiter.last = time.Now().Add(wait)
		remoteSearchLimiter.Unlock()
		return sleepContext(ctx, wait)
	}
	remoteSearchLimiter.last = time.Now()
	remoteSearchLimiter.Unlock()
	return nil
}

func sleepContext(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func remoteTickerCode(code string) bool {
	if len(code) != 9 || !digitsOnly(code[:6]) || code[6] != '.' {
		return false
	}
	switch code[7:] {
	case "SH", "SZ", "BJ", "OF", "TI":
		return true
	default:
		return false
	}
}

type instrumentSearchOptions struct {
	Kind      string
	AssetType string
	Query     string
	Limit     int
}

func (a *API) searchInstruments(ctx context.Context, options instrumentSearchOptions) ([]instrumentRow, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	conds := make([]string, 0, 4)
	args := make([]any, 0, 6)
	if options.Kind != "" {
		conds = append(conds, "instrument.kind = ?")
		args = append(args, options.Kind)
	}
	if options.AssetType != "" {
		conds = append(conds, "instrument.source_asset_type = ?")
		args = append(args, options.AssetType)
	}
	if options.Query != "" {
		pattern := "%" + options.Query + "%"
		conds = append(conds, `(instrument.code LIKE ? OR instrument.ticker LIKE ? OR instrument.name LIKE ?
			OR EXISTS (SELECT 1 FROM market_instrument_alias alias
			            WHERE alias.instrument_id = instrument.id AND alias.alias LIKE ?))`)
		args = append(args, pattern, pattern, pattern, pattern)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, options.Query, options.Query, options.Limit)
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(instrument.id AS TEXT), instrument.code, instrument.name, instrument.kind,
		       instrument.sector_code, instrument.ticker, instrument.exchange,
		       instrument.source_asset_type, instrument.lifecycle_status, instrument.capabilities
		  FROM market_instrument instrument`+where+`
		 ORDER BY CASE WHEN lower(instrument.code) = lower(?) THEN 0
		               WHEN lower(instrument.ticker) = lower(?) THEN 1 ELSE 2 END,
		          CASE WHEN instrument.lifecycle_status = 'active' THEN 0 ELSE 1 END,
		          instrument.code
		 LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make([]instrumentRow, 0)
	for rows.Next() {
		item, err := a.scanInstrument(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (a *API) scanInstrument(row rowScanner) (instrumentRow, error) {
	var item instrumentRow
	var sectorCode, ticker, exchange, assetType, capabilities sql.NullString
	if err := row.Scan(
		&item.ID, &item.Code, &item.Name, &item.Kind, &sectorCode, &ticker, &exchange,
		&assetType, &item.LifecycleStatus, &capabilities,
	); err != nil {
		return item, err
	}
	item.SectorCode = nullStringPointer(sectorCode)
	item.Ticker = nullStringPointer(ticker)
	item.Exchange = nullStringPointer(exchange)
	item.SourceAssetType = nullStringPointer(assetType)
	item.Capabilities = map[string]bool{}
	if capabilities.Valid && strings.TrimSpace(capabilities.String) != "" {
		raw, err := a.resolve(capabilities.String)
		if err != nil {
			return item, err
		}
		_ = jsonUnmarshalMap(raw, &item.Capabilities)
	}
	item.Persisted = true
	return item, nil
}

func nullStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func jsonUnmarshalMap(raw string, target *map[string]bool) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	decoded := map[string]bool{}
	if err := jsonUnmarshal([]byte(raw), &decoded); err != nil {
		return err
	}
	if decoded == nil {
		decoded = map[string]bool{}
	}
	*target = decoded
	return nil
}

func jsonUnmarshal(data []byte, target any) error {
	return json.Unmarshal(data, target)
}

func (a *API) findInstrument(ctx context.Context, db *sql.DB, code string) (*instrumentRow, error) {
	row := db.QueryRowContext(ctx, `
		SELECT CAST(id AS TEXT), code, name, kind, sector_code, ticker, exchange,
		       source_asset_type, lifecycle_status, capabilities
		  FROM market_instrument WHERE code = ?`, code)
	item, err := a.scanInstrument(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (a *API) marketBars(r *http.Request) (any, error) {
	q := queryMap(r)
	code, err := requireString(firstQuery(q, "code"), "缺少 query 参数 code")
	if err != nil {
		return nil, err
	}
	code = strings.ToUpper(code)
	freq := ""
	if _, exists := q["freq"]; !exists {
		freq = "day"
	} else {
		freq = firstQuery(q, "freq")
	}
	if !containsString(marketFreqs, freq) {
		return nil, httpserver.BadRequest("freq 必须是 day/30m/futures_day")
	}
	start, err := parseOptionalDate(q, "start", "start")
	if err != nil {
		return nil, err
	}
	end, err := parseOptionalDate(q, "end", "end")
	if err != nil {
		return nil, err
	}
	if start != "" && end != "" && start > end {
		return nil, httpserver.BadRequest("start 不能晚于 end")
	}
	storedOnly := false
	if _, exists := q["stored_only"]; exists {
		storedOnly, err = queryFlag(firstQuery(q, "stored_only"), "stored_only")
		if err != nil {
			return nil, err
		}
	}
	if storedOnly && (start == "" || end == "") {
		return nil, httpserver.BadRequest("stored_only 模式必须提供 start、end")
	}
	include, err := parseIncludes(firstQuery(q, "include"))
	if err != nil {
		return nil, err
	}

	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	instrument, err := a.findInstrument(r.Context(), sqlite, code)
	if err != nil {
		return nil, err
	}
	var rows []rawBar
	if instrument != nil {
		rows, err = a.loadBars(r.Context(), instrument.ID, freq, start, end)
		if err != nil {
			return nil, err
		}
	}
	source := "stored"
	if !storedOnly && freq == "day" && remoteTickerCode(code) &&
		(len(rows) == 0 || (start != "" && rows[len(rows)-1].BarDate < start)) {
		instrument, rows, err = a.onDemandDailyBars(r.Context(), instrument, code, start, end)
		if err != nil {
			return nil, err
		}
		source = "remote_on_demand"
	}
	if instrument == nil {
		return nil, httpserver.NotFound("未知标的代码：" + code)
	}
	closes := make([]float64, len(rows))
	for index, row := range rows {
		closes[index] = row.Close
	}
	points, err := indicators.CalculateIndicators(closes)
	if err != nil {
		return nil, httpserver.BadRequest(err.Error())
	}
	output := make([]barRow, 0, len(rows))
	adjustment := (*string)(nil)
	for index, row := range rows {
		if row.BarDate < start {
			continue
		}
		point := indicators.IndicatorPoint{}
		if index < len(points) {
			point = points[index]
		}
		item := barRow{
			BarDate: row.BarDate, BarTime: row.BarTime,
			Open: row.Open, High: row.High, Low: row.Low, Close: row.Close,
			Volume: row.Volume, VolumeUnit: row.VolumeUnit, Turnover: row.Turnover,
			MA5: point.MA5, MA10: point.MA10, MA20: point.MA20, MA60: point.MA60,
			DIF: point.DIF, DEA: point.DEA, MACDHist: point.MACDHist, RSI14: point.RSI14,
			Adjustment: row.Adjustment, Channel: row.Channel, FetchedAt: row.FetchedAt,
		}
		if item.BarTime == "" {
			item.BarTime = item.BarDate + "T00:00:00Z"
		}
		if adjustment == nil && row.Adjustment != nil {
			adjustment = row.Adjustment
		}
		output = append(output, item)
	}

	status := "success"
	if len(output) == 0 {
		status = "pending"
	}
	return map[string]any{
		"instrument":  instrument,
		"bars":        output,
		"data_source": source,
		"indicators": map[string]any{
			"requested":           include,
			"source":              "on_demand",
			"available":           len(output) > 0,
			"calculation_version": indicators.IndicatorCalculationVersion,
			"status":              status,
			"adjustment":          adjustment,
			"gaps":                []any{},
		},
	}, nil
}

func (a *API) onDemandDailyBars(ctx context.Context, instrument *instrumentRow, code, start, end string) (*instrumentRow, []rawBar, error) {
	upstream := func() error {
		return &httpserver.APIError{HTTPStatus: http.StatusBadGateway, Code: "MARKET_UPSTREAM_UNAVAILABLE", Message: "第三方日线暂不可用，请检查数据源凭据、交易日与标的状态"}
	}
	if instrument == nil {
		hits, err := a.remoteInstrumentSearch(ctx, code)
		if err != nil {
			return nil, nil, upstream()
		}
		for _, hit := range hits {
			if hit.Code == code {
				instrument = &instrumentRow{Code: code, Name: hit.Name, Kind: hit.Kind, Ticker: hit.Ticker, Exchange: hit.Exchange, SourceAssetType: hit.SourceAssetType, LifecycleStatus: hit.LifecycleStatus, Capabilities: hit.Capabilities}
				break
			}
		}
		if instrument == nil {
			return nil, nil, httpserver.NotFound("未知标的代码：" + code)
		}
	}
	client, err := datasource.NewHithinkClientFromStore(ctx, a.store)
	if err != nil {
		return nil, nil, upstream()
	}
	loc := time.FixedZone("CST", 8*3600)
	last := time.Now().In(loc)
	if end != "" {
		last, _ = time.ParseInLocation("2006-01-02", end, loc)
	}
	lookbackYears := 6
	if instrument.Kind == "etf" || instrument.Kind == "fund" {
		lookbackYears = 5
	}
	first := last.AddDate(-lookbackYears, 0, 0)
	if start != "" {
		first, _ = time.ParseInLocation("2006-01-02", start, loc)
	}
	if first.After(last) || last.After(first.AddDate(10, 0, 0)) {
		return nil, nil, httpserver.BadRequest("远程日线日期范围无效或超过 10 年")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var rows []rawBar
	for cursor := first; !cursor.After(last); {
		until := cursor.AddDate(3, 0, -1)
		if until.After(last) {
			until = last
		}
		bars, err := client.FetchKline(ctx, code, cursor.Format("2006-01-02"), until.Format("2006-01-02"), "forward")
		if err != nil && !errors.Is(err, datasource.ErrNoKline) {
			return nil, nil, upstream()
		}
		for _, bar := range bars {
			rows = append(rows, rawBar{BarDate: bar.BarDate, BarTime: bar.BarTime, Open: bar.Open, High: bar.High, Low: bar.Low, Close: bar.Close, Volume: bar.Volume, Turnover: bar.Turnover, Adjustment: &bar.Adjustment, Channel: bar.Channel})
		}
		cursor = until.AddDate(0, 0, 1)
	}
	if len(rows) == 0 {
		return nil, nil, upstream()
	}
	return instrument, rows, nil
}

func parseIncludes(raw string) ([]string, error) {
	result := []string{}
	seen := map[string]bool{}
	if strings.TrimSpace(raw) == "" {
		return result, nil
	}
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		if value != "ma" && value != "macd" {
			return nil, httpserver.BadRequest("include 仅支持 ma,macd")
		}
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result, nil
}

func (a *API) loadBars(ctx context.Context, instrumentID, freq, start, end string) ([]rawBar, error) {
	db, err := a.olap()
	if err != nil {
		return nil, err
	}
	result := make([]rawBar, 0)
	if start != "" {
		warmup, err := a.queryBarWindow(ctx, db, instrumentID, freq, start, "", true, 60)
		if err != nil {
			return nil, err
		}
		result = append(result, warmup...)
	}
	mainRows, err := a.queryBarWindow(ctx, db, instrumentID, freq, start, end, false, 0)
	if err != nil {
		return nil, err
	}
	result = append(result, mainRows...)
	return result, nil
}

func (a *API) queryBarWindow(
	ctx context.Context,
	db *sql.DB,
	instrumentID, freq, start, end string,
	beforeOnly bool,
	limit int,
) ([]rawBar, error) {
	conds := []string{"instrument_id = ?", "freq = ?"}
	args := []any{instrumentID, freq}
	if beforeOnly {
		conds = append(conds, "bar_date < ?::DATE")
		args = append(args, start)
	} else {
		if start != "" {
			conds = append(conds, "bar_date >= ?::DATE")
			args = append(args, start)
		}
		if end != "" {
			conds = append(conds, "bar_date <= ?::DATE")
			args = append(args, end)
		}
	}
	order := "bar_date, bar_time"
	if beforeOnly {
		order = "bar_date DESC, bar_time DESC"
	}
	query := `SELECT CAST(bar_date AS VARCHAR), bar_time, open, high, low, close, volume,
	                 volume_unit, turnover, adjustment, channel, fetched_at
	            FROM market_bar WHERE ` + strings.Join(conds, " AND ") + ` ORDER BY ` + order
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]rawBar, 0)
	for rows.Next() {
		var item rawBar
		var barTime, volume, volumeUnit, turnover, adjustment, fetchedAt any
		if err := rows.Scan(
			&item.BarDate, &barTime, &item.Open, &item.High, &item.Low, &item.Close,
			&volume, &volumeUnit, &turnover, &adjustment, &item.Channel, &fetchedAt,
		); err != nil {
			return nil, err
		}
		if barTime != nil {
			if iso := asISOTime(barTime); iso != nil {
				item.BarTime = *iso
			}
		}
		item.Volume = asFloatPtr(volume)
		item.VolumeUnit = asStringPtr(volumeUnit)
		item.Turnover = asFloatPtr(turnover)
		item.Adjustment = asStringPtr(adjustment)
		item.FetchedAt = asISOTime(fetchedAt)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if beforeOnly {
		for left, right := 0, len(result)-1; left < right; left, right = left+1, right-1 {
			result[left], result[right] = result[right], result[left]
		}
	}
	return result, nil
}

type tradingDayRow struct {
	TradeDate string `json:"trade_date"`
	IsOpen    bool   `json:"is_open"`
}

func (a *API) marketCalendar(r *http.Request) (any, error) {
	q := queryMap(r)
	startRaw := strings.TrimSpace(firstQuery(q, "start"))
	endRaw := strings.TrimSpace(firstQuery(q, "end"))
	if startRaw == "" || endRaw == "" {
		return nil, httpserver.BadRequest("start、end 均为必填参数，格式为 YYYY-MM-DD")
	}
	start, err := parseDate(startRaw, "start", true)
	if err != nil {
		return nil, err
	}
	end, err := parseDate(endRaw, "end", true)
	if err != nil {
		return nil, err
	}
	if start > end {
		return nil, httpserver.BadRequest("start 不能晚于 end")
	}
	startTime, _ := time.Parse("2006-01-02", start)
	if end > startTime.AddDate(3, 0, 0).Format("2006-01-02") {
		return nil, httpserver.BadRequest("日期区间跨度不能超过 3 年")
	}
	result, err := a.queryTradingCalendar(r.Context(), start, end)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (a *API) queryTradingCalendar(ctx context.Context, start, end string) ([]tradingDayRow, error) {
	result := make([]tradingDayRow, 0)
	if db, err := a.olap(); err == nil {
		rows, queryErr := db.QueryContext(ctx, `
			SELECT CAST(trade_date AS VARCHAR), is_open
			  FROM market_trading_day
			 WHERE trade_date BETWEEN ?::DATE AND ?::DATE
			 ORDER BY trade_date`, start, end)
		if queryErr == nil {
			for rows.Next() {
				var item tradingDayRow
				var isOpen any
				if scanErr := rows.Scan(&item.TradeDate, &isOpen); scanErr != nil {
					_ = rows.Close()
					return nil, scanErr
				}
				item.IsOpen = asBool(isOpen)
				result = append(result, item)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	if len(result) > 0 {
		return result, nil
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT trade_date, is_open FROM market_trading_day
		 WHERE trade_date BETWEEN ? AND ? ORDER BY trade_date`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item tradingDayRow
		var isOpen any
		if err := rows.Scan(&item.TradeDate, &isOpen); err != nil {
			return nil, err
		}
		item.IsOpen = asBool(isOpen)
		result = append(result, item)
	}
	return result, rows.Err()
}

type coverageRow struct {
	Freq            string  `json:"freq"`
	InstrumentCount int64   `json:"instrument_count"`
	StockCount      int64   `json:"stock_count"`
	BoardCount      int64   `json:"board_count"`
	ETFCount        int64   `json:"etf_count"`
	IndexCount      int64   `json:"index_count"`
	FirstDate       *string `json:"first_date"`
	LastDate        *string `json:"last_date"`
	RowCount        int64   `json:"row_count"`
}

func (a *API) marketCoverage(r *http.Request) (any, error) {
	q := queryMap(r)
	if _, ok := q["codes"]; ok {
		return a.industryCoverage(r)
	}
	if _, ok := q["target_date"]; ok {
		return a.industryCoverage(r)
	}
	db, err := a.olap()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(r.Context(), `
		SELECT bar.freq,
		       count(DISTINCT bar.instrument_id),
		       count(DISTINCT bar.instrument_id) FILTER (WHERE instrument.kind = 'stock'),
		       count(DISTINCT bar.instrument_id) FILTER (WHERE instrument.kind = 'board'),
		       count(DISTINCT bar.instrument_id) FILTER (WHERE instrument.kind = 'etf'),
		       count(DISTINCT bar.instrument_id) FILTER (WHERE instrument.kind = 'index'),
		       CAST(min(bar.bar_date) AS VARCHAR),
		       CAST(max(bar.bar_date) AS VARCHAR),
		       count(*)
		  FROM market_bar bar
		  LEFT JOIN market_instrument instrument ON instrument.id = bar.instrument_id
		 GROUP BY bar.freq ORDER BY bar.freq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]coverageRow, 0)
	needsFallback := false
	for rows.Next() {
		var item coverageRow
		var first, last sql.NullString
		if err := rows.Scan(
			&item.Freq, &item.InstrumentCount, &item.StockCount, &item.BoardCount,
			&item.ETFCount, &item.IndexCount, &first, &last, &item.RowCount,
		); err != nil {
			return nil, err
		}
		item.FirstDate = nullStringPointer(first)
		item.LastDate = nullStringPointer(last)
		if item.StockCount+item.BoardCount+item.ETFCount+item.IndexCount < item.InstrumentCount {
			needsFallback = true
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if needsFallback {
		return a.coverageWithSQLiteKinds(r.Context())
	}
	return result, nil
}

func (a *API) coverageWithSQLiteKinds(ctx context.Context) ([]coverageRow, error) {
	olap, err := a.olap()
	if err != nil {
		return nil, err
	}
	rows, err := olap.QueryContext(ctx, `
		SELECT freq, instrument_id, CAST(min(bar_date) AS VARCHAR), CAST(max(bar_date) AS VARCHAR), count(*)
		  FROM market_bar GROUP BY freq, instrument_id`)
	if err != nil {
		return nil, err
	}
	type detail struct {
		id       int64
		first    string
		last     string
		rowCount int64
	}
	byFreq := map[string]map[int64]*detail{}
	for rows.Next() {
		var freq string
		var id int64
		var first, last string
		var count int64
		if err := rows.Scan(&freq, &id, &first, &last, &count); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if byFreq[freq] == nil {
			byFreq[freq] = map[int64]*detail{}
		}
		byFreq[freq][id] = &detail{id: id, first: first, last: last, rowCount: count}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	kinds := map[int64]string{}
	kindRows, err := sqlite.QueryContext(ctx, `SELECT id, kind FROM market_instrument`)
	if err != nil {
		return nil, err
	}
	for kindRows.Next() {
		var id int64
		var kind string
		if err := kindRows.Scan(&id, &kind); err != nil {
			_ = kindRows.Close()
			return nil, err
		}
		kinds[id] = kind
	}
	err = kindRows.Err()
	_ = kindRows.Close()
	if err != nil {
		return nil, err
	}
	freqs := make([]string, 0, len(byFreq))
	for freq := range byFreq {
		freqs = append(freqs, freq)
	}
	sort.Strings(freqs)
	result := make([]coverageRow, 0, len(freqs))
	for _, freq := range freqs {
		item := coverageRow{Freq: freq}
		for id, value := range byFreq[freq] {
			if item.FirstDate == nil || value.first < *item.FirstDate {
				item.FirstDate = stringPointer(value.first)
			}
			if item.LastDate == nil || value.last > *item.LastDate {
				item.LastDate = stringPointer(value.last)
			}
			item.InstrumentCount++
			item.RowCount += value.rowCount
			switch kinds[id] {
			case "stock":
				item.StockCount++
			case "board":
				item.BoardCount++
			case "etf":
				item.ETFCount++
			case "index":
				item.IndexCount++
			}
		}
		result = append(result, item)
	}
	return result, nil
}

type industryCoverageItem struct {
	Code            string  `json:"code"`
	Name            *string `json:"name"`
	Scheduled       bool    `json:"scheduled"`
	LatestBarDate   *string `json:"latest_bar_date"`
	HistoryCount    int64   `json:"history_count"`
	LatestFetchedAt *string `json:"latest_fetched_at"`
	LagTradingDays  *int64  `json:"lag_trading_days"`
	UpstreamError   *string `json:"upstream_error"`
	FreshnessStatus string  `json:"freshness_status"`
}

func (a *API) industryCoverage(r *http.Request) (any, error) {
	q := queryMap(r)
	rawCodes := strings.TrimSpace(firstQuery(q, "codes"))
	target, err := parseDate(strings.TrimSpace(firstQuery(q, "target_date")), "target_date", true)
	if err != nil {
		return nil, err
	}
	codes := []string{}
	seen := map[string]bool{}
	validCodes := true
	for _, raw := range strings.Split(rawCodes, ",") {
		code := strings.ToUpper(strings.TrimSpace(raw))
		if code == "" {
			continue
		}
		if !isIndustryCode(code) {
			validCodes = false
			continue
		}
		if seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code)
	}
	if rawCodes == "" || !validCodes || len(codes) == 0 || len(codes) > 100 {
		return nil, httpserver.BadRequest("行业覆盖须提供 codes（1..100 个 881/884 行业代码，以逗号分隔）及 target_date=YYYY-MM-DD")
	}
	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	activeIndustryBoards := map[int64]bool{}
	boardRows, err := sqlite.QueryContext(r.Context(), `
		SELECT instrument_id FROM market_board
		 WHERE board_type = 'industry' AND active = 1 AND source = 'hithink'`)
	if err != nil {
		return nil, err
	}
	for boardRows.Next() {
		var id int64
		if err := boardRows.Scan(&id); err != nil {
			_ = boardRows.Close()
			return nil, err
		}
		activeIndustryBoards[id] = true
	}
	err = boardRows.Err()
	_ = boardRows.Close()
	if err != nil {
		return nil, err
	}
	items := make([]industryCoverageItem, 0, len(codes))
	ids := make([]any, 0, len(codes))
	instruments := map[string]*instrumentRow{}
	byID := map[int64]string{}
	for _, code := range codes {
		instrument, err := a.findInstrument(r.Context(), sqlite, code)
		if err != nil {
			return nil, err
		}
		item := industryCoverageItem{Code: code}
		if instrument != nil {
			instruments[code] = instrument
			item.Name = &instrument.Name
			item.Scheduled = (strings.HasPrefix(code, "881") || strings.HasPrefix(code, "884")) &&
				instrument.LifecycleStatus == "active" &&
				activeIndustryBoards[asInt64(instrument.ID)]
			ids = append(ids, instrument.ID)
			byID[asInt64(instrument.ID)] = code
		}
		items = append(items, item)
	}

	type barAggregate struct {
		latest  string
		count   int64
		fetched *string
	}
	byCode := map[string]barAggregate{}
	if len(ids) > 0 {
		if olap, err := a.olap(); err == nil {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
			args := append([]any{}, ids...)
			args = append(args, target)
			rows, err := olap.QueryContext(r.Context(), `
				SELECT instrument_id, CAST(max(bar_date) AS VARCHAR), count(*), CAST(max(fetched_at) AS VARCHAR)
				  FROM market_bar
				 WHERE freq = 'day' AND instrument_id IN (`+placeholders+`) AND bar_date <= ?::DATE
				 GROUP BY instrument_id`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id int64
				var latest, fetched sql.NullString
				var count int64
				if err := rows.Scan(&id, &latest, &count, &fetched); err != nil {
					_ = rows.Close()
					return nil, err
				}
				code := byID[id]
				byCode[code] = barAggregate{latest: latest.String, count: count, fetched: nullStringPointer(fetched)}
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}

	calendarStatus := "unknown"
	lagDays := map[string]*int64{}
	openDays := []string{}
	if olap, err := a.olap(); err == nil {
		var isOpen any
		err := olap.QueryRowContext(r.Context(),
			`SELECT is_open FROM market_trading_day WHERE trade_date = ?::DATE`, target).Scan(&isOpen)
		if err == nil {
			if asBool(isOpen) {
				calendarStatus = "open"
			} else {
				calendarStatus = "closed"
			}
		}
		rows, err := olap.QueryContext(r.Context(),
			`SELECT CAST(trade_date AS VARCHAR) FROM market_trading_day
			  WHERE is_open AND trade_date <= ?::DATE ORDER BY trade_date`, target)
		if err == nil {
			for rows.Next() {
				var day string
				if err := rows.Scan(&day); err != nil {
					_ = rows.Close()
					return nil, err
				}
				openDays = append(openDays, day)
			}
			_ = rows.Close()
		}
	}
	if calendarStatus == "unknown" {
		var isOpen any
		if err := sqlite.QueryRowContext(r.Context(),
			`SELECT is_open FROM market_trading_day WHERE trade_date = ?`, target).Scan(&isOpen); err == nil {
			if asBool(isOpen) {
				calendarStatus = "open"
			} else {
				calendarStatus = "closed"
			}
		}
	}
	if len(openDays) == 0 {
		rows, err := sqlite.QueryContext(r.Context(),
			`SELECT trade_date FROM market_trading_day WHERE is_open = 1 AND trade_date <= ? ORDER BY trade_date`, target)
		if err == nil {
			for rows.Next() {
				var day string
				if err := rows.Scan(&day); err != nil {
					_ = rows.Close()
					return nil, err
				}
				openDays = append(openDays, day)
			}
			_ = rows.Close()
		}
	}
	for _, code := range codes {
		aggregate := byCode[code]
		if aggregate.latest != "" {
			count := int64(0)
			for _, day := range openDays {
				if day > aggregate.latest && day <= target {
					count++
				}
			}
			lagDays[code] = &count
		}
	}

	upstreamErrors := a.industryUpstreamErrors(r.Context(), sqlite, codes, target)
	for index := range items {
		aggregate := byCode[items[index].Code]
		if aggregate.latest != "" {
			items[index].LatestBarDate = &aggregate.latest
		}
		items[index].HistoryCount = aggregate.count
		items[index].LatestFetchedAt = aggregate.fetched
		items[index].LagTradingDays = lagDays[items[index].Code]
		items[index].UpstreamError = upstreamErrors[items[index].Code]
		items[index].FreshnessStatus = industryFreshness(
			items[index].Scheduled,
			items[index].LatestBarDate,
			target,
			items[index].UpstreamError,
		)
	}
	return map[string]any{
		"target_date":              target,
		"calendar_status":          calendarStatus,
		"allowed_lag_trading_days": 0,
		"items":                    items,
	}, nil
}

func (a *API) industryUpstreamErrors(
	ctx context.Context,
	db *sql.DB,
	codes []string,
	target string,
) map[string]*string {
	result := map[string]*string{}
	rows, err := db.QueryContext(ctx, `
		SELECT scope, gaps FROM market_fetch_run ORDER BY id DESC LIMIT 500`)
	if err != nil {
		return result
	}
	defer rows.Close()
	codeSet := map[string]bool{}
	for _, code := range codes {
		codeSet[code] = true
	}
	for rows.Next() {
		var scope, gaps sql.NullString
		if err := rows.Scan(&scope, &gaps); err != nil {
			continue
		}
		scopeRaw, err := a.resolveText(scope)
		if err != nil {
			continue
		}
		gapsRaw, err := a.resolveText(gaps)
		if err != nil {
			continue
		}
		var scopeValue map[string]any
		_ = jsonUnmarshal([]byte(scopeRaw), &scopeValue)
		if !scopeMatchesDate(scopeValue, target) {
			continue
		}
		var gapValues []map[string]any
		_ = jsonUnmarshal([]byte(gapsRaw), &gapValues)
		for _, gap := range gapValues {
			code, _ := gap["code"].(string)
			if !codeSet[code] || result[code] != nil {
				continue
			}
			reason, _ := gap["reason"].(string)
			if reason == "" {
				reason, _ = gap["error"].(string)
			}
			if !looksUpstreamFailure(reason) {
				continue
			}
			result[code] = stringPointer(reason)
		}
	}
	return result
}

func scopeMatchesDate(scope map[string]any, target string) bool {
	if scope == nil {
		return false
	}
	if date, _ := scope["date"].(string); date == target {
		return true
	}
	if value, ok := scope["range"].(map[string]any); ok {
		if end, _ := value["end"].(string); end == target {
			return true
		}
	}
	return false
}

func looksUpstreamFailure(reason string) bool {
	reason = strings.ToLower(reason)
	for _, marker := range []string{"上游", "upstream", "http", "全部通道失败", "快照不可用", "timeout", "超时"} {
		if strings.Contains(reason, marker) {
			return true
		}
	}
	return false
}

func industryFreshness(scheduled bool, latest *string, target string, upstreamError *string) string {
	if !scheduled {
		return "not_scheduled"
	}
	if latest != nil && *latest == target {
		return "ok"
	}
	if upstreamError != nil {
		return "upstream_failed"
	}
	if latest != nil {
		return "stale"
	}
	return "missing"
}

func isIndustryCode(code string) bool {
	if len(code) != 9 {
		return false
	}
	return (strings.HasPrefix(code, "881") || strings.HasPrefix(code, "884")) &&
		code[6:] == ".TI" && digitsOnly(code[:6])
}

func digitsOnly(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

type fetchRunRow struct {
	ID           string  `json:"id"`
	JobRunID     *string `json:"job_run_id"`
	Channel      *string `json:"channel"`
	Scope        any     `json:"scope"`
	RowsWritten  *int64  `json:"rows_written"`
	DegradedFrom *string `json:"degraded_from"`
	Gaps         any     `json:"gaps"`
	StartedAt    *string `json:"started_at"`
	FinishedAt   *string `json:"finished_at"`
}

func (a *API) marketFetchRuns(r *http.Request) (any, error) {
	q := queryMap(r)
	limit, err := parseQueryInt(firstQuery(q, "limit"), 20, 1, 100, "limit")
	if err != nil {
		return nil, err
	}
	channel := strings.TrimSpace(firstQuery(q, "channel"))
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	query := `SELECT CAST(id AS TEXT), job_run_id, channel, scope, rows_written, degraded_from, gaps,
	                 started_at, finished_at
	            FROM market_fetch_run`
	args := make([]any, 0, 2)
	if channel != "" {
		query += " WHERE channel = ?"
		args = append(args, channel)
	}
	query += " ORDER BY COALESCE(finished_at, started_at) DESC, id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]fetchRunRow, 0)
	for rows.Next() {
		var item fetchRunRow
		var jobRunID, channelValue, scope, degraded, gaps, started, finished sql.NullString
		var rowsWritten sql.NullInt64
		if err := rows.Scan(
			&item.ID, &jobRunID, &channelValue, &scope, &rowsWritten, &degraded, &gaps, &started, &finished,
		); err != nil {
			return nil, err
		}
		item.JobRunID = nullStringPointer(jobRunID)
		item.Channel = nullStringPointer(channelValue)
		item.Scope, err = a.jsonValue(r.Context(), scope, nil)
		if err != nil {
			return nil, err
		}
		if rowsWritten.Valid {
			item.RowsWritten = &rowsWritten.Int64
		}
		item.DegradedFrom = nullStringPointer(degraded)
		item.Gaps, err = a.jsonValue(r.Context(), gaps, []any{})
		if err != nil {
			return nil, err
		}
		item.StartedAt = asISOTime(started.String)
		item.FinishedAt = asISOTime(finished.String)
		result = append(result, item)
	}
	return result, rows.Err()
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
