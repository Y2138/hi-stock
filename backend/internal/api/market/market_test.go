package market

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

type testEnv struct {
	store *storage.Store
	mux   *http.ServeMux
}

type testResponse struct {
	status int
	body   []byte
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	env := &testEnv{store: store, mux: http.NewServeMux()}
	Register(env.mux, store)
	env.seed(t)
	return env
}

func (e *testEnv) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	statements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{1, "000001.SZ", "平安银行", "stock", "000001", "SZ", "a-share", "active", `{"daily_bar":true}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{2, "881001.TI", "银行", "board", "881001", "TI", "industry", "active", `{}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{3, "000001.SH", "上证指数", "index", "000001", "SH", "a-share-index", "active", `{}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{4, "885311.TI", "智能电网", "board", "885311", "TI", "cn_concept", "active", `{}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{6, "CU2612.SH", "沪铜2612", "futures", "CU2612", "SH", "futures", "active", `{}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_instrument
			(id, code, name, kind, ticker, exchange, source_asset_type, lifecycle_status, capabilities, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{9, "CU0.SH", "沪铜主连", "futures", "CU0", "SH", "futures", "active", `{}`, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_board (instrument_id, board_type, source, active, created_at, updated_at)
			VALUES (2, 'industry', 'hithink', 1, ?, ?)`, []any{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_board (instrument_id, board_type, source, active, created_at, updated_at)
			VALUES (4, 'concept', 'hithink', 1, ?, ?)`, []any{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_concept
			(id, source, source_code, instrument_id, name, status, source_updated_at, last_catalog_batch, created_at, updated_at)
			VALUES (1, 'hithink', '885311.TI', 4, '智能电网', 'active', ?, 'seed', ?, ?)`,
			[]any{"2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_concept_snapshot
			(id, concept_id, observed_at, available_at, effective_date, content_sha256, member_count, revision_no, created_at)
			VALUES (10, 1, ?, ?, NULL, ?, 1, 1, ?)`,
			[]any{"2026-11-01T00:00:00Z", "2026-11-02T00:00:00Z", strings.Repeat("a", 64), "2026-11-02T00:00:00Z"}},
		{`INSERT INTO market_fetch_run
			(id, job_run_id, channel, scope, rows_written, degraded_from, gaps, started_at, finished_at)
			VALUES (1, 7, 'hithink', ?, 100, NULL, ?, ?, ?)`,
			[]any{`{"pipeline":"board_membership_sync","board_code":"881001.TI","date":"2026-12-08"}`, `[]`, "2026-12-08T08:00:00Z", "2026-12-08T08:01:00Z"}},
		{`INSERT INTO market_factor_series
			(id, series_code, commodity_code, market, metric_code, frequency, unit, source, source_timezone, revision_policy, active, created_at, updated_at)
			VALUES (1, 'oecd.chn.cli', NULL, 'CN', 'cli', 'monthly', 'index', 'seed', 'UTC', 'latest', 1, ?, ?)`,
			[]any{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_factor_series
			(id, series_code, commodity_code, market, metric_code, frequency, unit, source, source_timezone, revision_policy, active, created_at, updated_at)
			VALUES (2, 'cu.inventory', 'CU', 'CN', 'inventory', 'weekly', 'ton', 'seed', 'UTC', 'latest', 1, ?, ?)`,
			[]any{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}},
		{`INSERT INTO market_news_snapshot
			(id, target_date, captured_at, status, market_bias, summary, checked_codes, gaps, created_at)
			VALUES (1, ?, ?, 'success', 'positive', '测试消息', ?, '[]', ?)`,
			[]any{nowShanghaiDate(), nowISO(), `["000001.SZ"]`, nowISO()}},
		{`INSERT INTO market_news_item
			(id, snapshot_id, title, summary, category, scope, direction, impact_level, relation_type,
			 source_level, source_name, source_url, published_at, fetched_at, facts, impact_note, expires_at)
			VALUES (1, 1, '测试新闻', '新闻摘要', 'macro', 'instrument', 'positive', 'high', 'direct',
			        'primary', '测试来源', 'https://example.com/news', ?, ?, '事实', '影响', ?)`,
			[]any{nowISO(), nowISO(), time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)}},
		{`INSERT INTO market_news_item_instrument (item_id, instrument_id) VALUES (1, 1)`, nil},
		{`INSERT INTO market_futures_contract
			(instrument_id, exchange, commodity_code, contract_kind, contract_month, multiplier,
			 price_unit, currency, last_trade_date, source, raw_summary, updated_at, tick_size,
			 listed_date, end_date, external_code, trade_unit, source_as_of)
			VALUES (6, 'SH', 'CU', 'listed', '2026-12', 5, '元/吨', 'CNY', '2026-12-15',
			        'seed', '{}', ?, 10, '2025-01-01', '2026-12-15', 'CU2612.SH', '吨', '2026-12-08')`,
			[]any{"2026-12-08T00:00:00Z"}},
		{`INSERT INTO futures_sync_coverage
			(product_code, target_date, dataset, status, expected_count, written_count, latest_date, source, gaps, updated_at)
			VALUES ('CU', '2026-12-08', 'daily', 'ok', 1, 1, '2026-12-08', 'seed', '[]', ?)`,
			[]any{"2026-12-08T00:00:00Z"}},
		{`INSERT INTO futures_receipt_observation
			(product_code, report_date, external_code, amount, amount_change, equivalent_lots, source, unit, published_at, fetched_at)
			VALUES ('CU', '2026-12-08', 'CU2612.SH', 100, 2, 20, 'seed', 'ton', ?, ?)`,
			[]any{"2026-12-08T00:00:00Z", "2026-12-08T00:00:00Z"}},
		{`INSERT INTO market_futures_roll
			(continuous_instrument_id, trade_date, underlying_instrument_id, roll_reason, method_code, source, fetched_at)
			VALUES (9, '2026-12-05', 6, '测试换月', 'source_defined_current', 'seed', '2026-12-05T08:00:00Z')`, nil},
		{`INSERT INTO market_special_sync_run
			(id, dataset, target_date, status, completed_pages, total_pages, row_count, gaps, source_time, finished_at)
			VALUES (1, 'limit_up', '2026-12-08', 'ok', 1, 1, 1, '[]', ?, ?)`,
			[]any{"2026-12-08T15:00:00Z", "2026-12-08T15:01:00Z"}},
		{`INSERT INTO market_limit_ladder_snapshot
			(id, target_date, coverage_start, coverage_end, ladder, source_sha256, fetched_at)
			VALUES (1, '2026-12-08', '2026-12-08', '2026-12-08', ?, ?, ?)`,
			[]any{`{"item":[{"date":"20261208","boards":{"two_board":[{"code":"000001.SZ","board_num":2}]}}]}`, strings.Repeat("b", 64), "2026-12-08T15:00:00Z"}},
		{`INSERT INTO system_setting (singleton, hithink_api_key, updated_at, memory_policy) VALUES (1, NULL, ?, '{}')`,
			[]any{"2026-01-01T00:00:00Z"}},
	}
	for _, statement := range statements {
		if _, err := e.store.OLTP.Exec(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("seed sqlite %q: %v", statement.query, err)
		}
	}

	duckStatements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO market_instrument (id, code, name, kind) VALUES (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?)`,
			[]any{1, "000001.SZ", "平安银行", "stock", 2, "881001.TI", "银行", "board",
				3, "000001.SH", "上证指数", "index", 4, "885311.TI", "智能电网", "board",
				6, "CU2612.SH", "沪铜2612", "futures", 9, "CU0.SH", "沪铜主连", "futures"}},
		{`INSERT INTO market_board_membership
			(board_instrument_id, member_instrument_id, effective_from, effective_to)
			VALUES (2, 1, ?::DATE, NULL), (2, 3, ?::DATE, NULL)`,
			[]any{"2026-01-01", "2026-01-01"}},
		{`INSERT INTO market_concept_snapshot_member
			(id, snapshot_id, member_instrument_id, weight, extra, created_at)
			VALUES (1, 10, 1, 1.0, '{}', ?::TIMESTAMPTZ)`, []any{"2026-11-02T00:00:00Z"}},
	}
	for _, statement := range duckStatements {
		if _, err := e.store.OLAP.DB.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("seed duckdb %q: %v", statement.query, err)
		}
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for index := 0; index < 100; index++ {
		date := base.AddDate(0, 0, index)
		closeValue := 10 + float64(index)*0.1
		barTime := date.Add(7 * time.Hour).Format(time.RFC3339)
		if _, err := e.store.OLAP.DB.ExecContext(ctx, `
			INSERT INTO market_bar
			  (instrument_id, freq, bar_date, bar_time, open, high, low, close, volume,
			   adjustment, channel, fetched_at, turnover, prev_close, volume_unit)
			VALUES (1, 'day', ?::DATE, ?::TIMESTAMPTZ, ?, ?, ?, ?, 1000, 'forward', 'seed',
			        ?::TIMESTAMPTZ, 12345, ?, 'shares')`,
			date.Format("2006-01-02"), barTime, closeValue-0.05, closeValue+0.2,
			closeValue-0.2, closeValue, barTime, closeValue-0.1); err != nil {
			t.Fatalf("seed stock bars: %v", err)
		}
	}
	for _, instrumentID := range []int{2, 3} {
		if _, err := e.store.OLAP.DB.ExecContext(ctx, `
			INSERT INTO market_bar
			  (instrument_id, freq, bar_date, bar_time, open, high, low, close, volume, adjustment, channel, fetched_at)
			VALUES (?, 'day', '2026-12-08'::DATE, '2026-12-08T07:00:00Z'::TIMESTAMPTZ,
			        100, 102, 99, 101, 1000, 'none', 'seed', '2026-12-08T07:01:00Z'::TIMESTAMPTZ)`,
			instrumentID); err != nil {
			t.Fatalf("seed board bar: %v", err)
		}
	}
	for index := 0; index < 5; index++ {
		date := time.Date(2026, 12, 1+index, 0, 0, 0, 0, time.UTC)
		if _, err := e.store.OLAP.DB.ExecContext(ctx, `
			INSERT INTO market_bar
			  (instrument_id, freq, bar_date, bar_time, open, high, low, close, volume, adjustment, channel, fetched_at)
			VALUES (6, 'futures_day', ?::DATE, ?::TIMESTAMPTZ, 70000, 70500, 69500, 70200, 500,
			        'none', 'seed', ?::TIMESTAMPTZ)`,
			date.Format("2006-01-02"), date.Add(7*time.Hour).Format(time.RFC3339),
			date.Add(7*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatalf("seed futures bars: %v", err)
		}
		if _, err := e.store.OLAP.DB.ExecContext(ctx, `
			INSERT INTO market_futures_daily_detail
			  (instrument_id, trade_date, settlement, prev_settlement, open_interest, source, fetched_at)
			VALUES (6, ?::DATE, 70100, 70050, 10000, 'seed', ?::TIMESTAMPTZ)`,
			date.Format("2006-01-02"), date.Add(8*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatalf("seed futures detail: %v", err)
		}
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_factor_observation
		  (id, series_id, period_start, period_end, published_at, revision_no, value, source_ref, raw_summary, fetched_at)
		VALUES (1, 1, '2026-08-01'::DATE, '2026-08-31'::DATE, '2026-09-01T00:00:00Z'::TIMESTAMPTZ, 1, 99.5, 'seed', '{}', '2026-09-01T00:00:00Z'::TIMESTAMPTZ),
		       (2, 1, '2026-09-01'::DATE, '2026-09-30'::DATE, '2026-10-01T00:00:00Z'::TIMESTAMPTZ, 1, 100.5, 'seed', '{}', '2026-10-01T00:00:00Z'::TIMESTAMPTZ),
		       (3, 2, '2026-12-01'::DATE, '2026-12-07'::DATE, '2026-12-08T00:00:00Z'::TIMESTAMPTZ, 1, 1234, 'seed', '{"synthetic_initial_published_at":false}', '2026-12-08T00:00:00Z'::TIMESTAMPTZ)
	`); err != nil {
		t.Fatalf("seed factors: %v", err)
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_trading_day (trade_date, is_open, source, fetched_at)
		VALUES ('2026-12-07'::DATE, true, 'seed', '2026-12-07T00:00:00Z'::TIMESTAMPTZ),
		       ('2026-12-08'::DATE, true, 'seed', '2026-12-08T00:00:00Z'::TIMESTAMPTZ)`,
	); err != nil {
		t.Fatalf("seed trading days: %v", err)
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO fundamental_snapshot
		  (id, instrument_id, as_of_date, report_period, revenue, net_profit, operating_cashflow,
		   roe, gross_margin, debt_ratio, source, raw_summary, created_at)
		VALUES (1, 1, '2026-09-30'::DATE, '2026-09-30'::DATE, 100, 20, 30, 10, 40, 50, 'seed',
		        '{"disclosure_date_basis":"reported","report_date_ms":1790697600000}', '2026-10-01T00:00:00Z'::TIMESTAMPTZ),
		       (2, 1, '2025-09-30'::DATE, '2025-09-30'::DATE, 80, 16, 24, 9, 39, 51, 'seed',
		        '{"disclosure_date_basis":"reported","report_date_ms":1759161600000}', '2025-10-01T00:00:00Z'::TIMESTAMPTZ)`,
	); err != nil {
		t.Fatalf("seed fundamentals: %v", err)
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO valuation_snapshot
		  (id, instrument_id, as_of_date, pe_ttm, pb, ps_ttm, dividend_yield, market_cap, source, created_at)
		VALUES (1, 1, '2026-12-08'::DATE, 8.5, 0.9, 1.2, 4.0, 100000000, 'seed', '2026-12-08T00:00:00Z'::TIMESTAMPTZ)`,
	); err != nil {
		t.Fatalf("seed valuation: %v", err)
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_limit_event
		  (trade_date, event_type, instrument_id, event_price, streak_count, open_count,
		   first_event_time, last_event_time, industry_name, reason, fetched_at, is_st, is_new,
		   seal_money, max_seal_money, turnover)
		VALUES ('2026-12-08'::DATE, 'up', 1, 10.5, 2, 1,
		        '2026-12-08T01:30:00Z'::TIMESTAMPTZ, '2026-12-08T07:00:00Z'::TIMESTAMPTZ,
		        '银行', '测试涨停', '2026-12-08T07:01:00Z'::TIMESTAMPTZ, false, true, 1000, 1200, 5.0)`,
	); err != nil {
		t.Fatalf("seed limit event: %v", err)
	}
	if _, err := e.store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_dragon_tiger_entry
		  (id, trade_date, dataset_type, instrument_id, range_days, reason, buy_amount, sell_amount,
		   net_amount, source_payload, source_row_sha256, fetched_at)
		VALUES (1, '2026-12-08'::DATE, 'all', 1, 3, '测试龙虎榜', 100, 50, 50, '{}', ?, '2026-12-08T07:00:00Z'::TIMESTAMPTZ)`,
		strings.Repeat("c", 64)); err != nil {
		t.Fatalf("seed dragon tiger: %v", err)
	}
}

func (e *testEnv) do(t *testing.T, method, path string, body any) testResponse {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	e.mux.ServeHTTP(recorder, request)
	return testResponse{status: recorder.Code, body: recorder.Body.Bytes()}
}

func decodeMap(t *testing.T, response testResponse) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(response.body, &payload); err != nil {
		t.Fatalf("decode map (%d): %v\n%s", response.status, err, response.body)
	}
	return payload
}

func decodeArray(t *testing.T, response testResponse) []any {
	t.Helper()
	var payload []any
	if err := json.Unmarshal(response.body, &payload); err != nil {
		t.Fatalf("decode array (%d): %v\n%s", response.status, err, response.body)
	}
	return payload
}

func requireStatus(t *testing.T, response testResponse, expected int) {
	t.Helper()
	if response.status != expected {
		t.Fatalf("status = %d, want %d: %s", response.status, expected, response.body)
	}
}

func TestHealthAndInstrumentSearch(t *testing.T) {
	env := newTestEnv(t)
	health := decodeMap(t, env.do(t, http.MethodGet, "/api/health", nil))
	if health["status"] != "ok" {
		t.Fatalf("health status: %v", health)
	}
	if _, ok := health["disk"].(map[string]any); !ok {
		t.Fatalf("health disk missing: %v", health)
	}

	response := env.do(t, http.MethodGet, "/api/instruments?q=平安&limit=5", nil)
	requireStatus(t, response, http.StatusOK)
	items := decodeArray(t, response)
	if len(items) != 1 {
		t.Fatalf("instrument count = %d", len(items))
	}
	item := items[0].(map[string]any)
	if item["code"] != "000001.SZ" || item["persisted"] != true {
		t.Fatalf("instrument payload: %v", item)
	}
	if _, exposed := item["api_key"]; exposed {
		t.Fatal("instrument payload unexpectedly exposed api_key")
	}

	search := decodeMap(t, env.do(t, http.MethodGet, "/api/instruments/search?q=000001", nil))
	local, ok := search["local"].([]any)
	if !ok || len(local) != 2 {
		t.Fatalf("search payload: %v", search)
	}
	if remote, ok := search["remote"].([]any); !ok || len(remote) != 0 {
		t.Fatalf("remote should be empty array: %v", search)
	}
	remoteUnavailable := env.do(t, http.MethodGet,
		"/api/instruments/search?q=000001&remote=1", nil)
	requireStatus(t, remoteUnavailable, http.StatusServiceUnavailable)
	remoteError := decodeMap(t, remoteUnavailable)["error"].(map[string]any)
	if remoteError["code"] != "REMOTE_SEARCH_UNAVAILABLE" {
		t.Fatalf("remote error code: %v", remoteError)
	}
	if local, ok := remoteError["local"].([]any); !ok || len(local) != 2 {
		t.Fatalf("remote error should carry local results: %v", remoteError)
	}

	invalid := env.do(t, http.MethodGet, "/api/instruments?kind=bad", nil)
	requireStatus(t, invalid, http.StatusBadRequest)
}

func TestBarsCalendarCoverageAndFetchRuns(t *testing.T) {
	env := newTestEnv(t)
	response := env.do(t, http.MethodGet,
		"/api/market/bars?code=000001.SZ&freq=day&start=2026-03-01&end=2026-03-35&include=ma,macd", nil)
	requireStatus(t, response, http.StatusBadRequest)

	response = env.do(t, http.MethodGet,
		"/api/market/bars?code=000001.SZ&freq=day&start=2026-03-01&end=2026-04-10&include=ma,macd", nil)
	requireStatus(t, response, http.StatusOK)
	payload := decodeMap(t, response)
	bars, ok := payload["bars"].([]any)
	if !ok || len(bars) == 0 {
		t.Fatalf("bars payload: %v", payload)
	}
	first := bars[0].(map[string]any)
	if first["ma60"] == nil {
		t.Fatalf("warmup did not produce MA60: %v", first)
	}
	if first["macd_hist"] == nil || first["rsi14"] == nil {
		t.Fatalf("on-the-fly indicators missing: %v", first)
	}
	indicators := payload["indicators"].(map[string]any)
	if indicators["source"] != "on_demand" {
		t.Fatalf("indicator source: %v", indicators)
	}

	calendar := decodeArray(t, env.do(t, http.MethodGet,
		"/api/market/calendar?start=2026-12-07&end=2026-12-08", nil))
	if len(calendar) != 2 || calendar[0].(map[string]any)["is_open"] != true {
		t.Fatalf("calendar payload: %v", calendar)
	}

	coverage := decodeArray(t, env.do(t, http.MethodGet, "/api/market/coverage", nil))
	if len(coverage) == 0 {
		t.Fatal("coverage is empty")
	}
	foundDay := false
	for _, raw := range coverage {
		item := raw.(map[string]any)
		if item["freq"] == "day" {
			foundDay = true
			if item["instrument_count"].(float64) < 3 {
				t.Fatalf("coverage day payload: %v", item)
			}
		}
	}
	if !foundDay {
		t.Fatal("coverage missing day freq")
	}

	industry := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/coverage?codes=881001.TI&target_date=2026-12-08", nil))
	if industry["calendar_status"] != "open" {
		t.Fatalf("industry coverage: %v", industry)
	}
	industryItems := industry["items"].([]any)
	if len(industryItems) != 1 {
		t.Fatalf("industry coverage items: %v", industry)
	}

	runs := decodeArray(t, env.do(t, http.MethodGet, "/api/market/fetch-runs?limit=5", nil))
	if len(runs) != 1 {
		t.Fatalf("fetch runs: %v", runs)
	}
	run := runs[0].(map[string]any)
	if _, ok := run["scope"].(map[string]any); !ok {
		t.Fatalf("scope should be object: %v", run)
	}
}

func TestBoardsConceptsAndStructure(t *testing.T) {
	env := newTestEnv(t)
	boards := decodeArray(t, env.do(t, http.MethodGet, "/api/boards?type=industry", nil))
	if len(boards) != 1 {
		t.Fatalf("boards: %v", boards)
	}
	board := boards[0].(map[string]any)
	if board["constituent_count"].(float64) != 2 {
		t.Fatalf("board counts: %v", board)
	}

	constituents := decodeMap(t, env.do(t, http.MethodGet,
		"/api/boards/881001.TI/constituents?as_of=2026-12-08", nil))
	if constituents["status"] != "complete" {
		t.Fatalf("constituents: %v", constituents)
	}
	if got := len(constituents["constituents"].([]any)); got != 2 {
		t.Fatalf("constituent count = %d", got)
	}

	concepts := decodeMap(t, env.do(t, http.MethodGet, "/api/concepts?cutoff=2026-12-08T00:00:00Z", nil))
	if concepts["counts"].(map[string]any)["merged"].(float64) != 1 {
		t.Fatalf("concepts: %v", concepts)
	}
	conceptDetail := decodeMap(t, env.do(t, http.MethodGet,
		"/api/concepts/885311.TI?cutoff=2026-12-08T00:00:00Z", nil))
	members := conceptDetail["members"].([]any)
	if len(members) != 1 || members[0].(map[string]any)["code"] != "000001.SZ" {
		t.Fatalf("concept members: %v", conceptDetail)
	}
	conceptMembers := decodeMap(t, env.do(t, http.MethodGet,
		"/api/concepts/885311.TI/members?cutoff=2026-12-08T00:00:00Z", nil))
	if _, missing := conceptMembers["missing"]; missing {
		t.Fatalf("unexpected missing snapshot: %v", conceptMembers)
	}
	exactCutoff := decodeMap(t, env.do(t, http.MethodGet,
		"/api/concepts/885311.TI/members?cutoff=2026-11-02T00:00:00.000Z", nil))
	if len(exactCutoff["members"].([]any)) != 1 {
		t.Fatalf("exact cutoff snapshot should be visible: %v", exactCutoff)
	}

	structure := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/structure?date=2026-12-08&dataset=limit_up&page=1&size=50", nil))
	items := structure["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["code"] != "000001.SZ" {
		t.Fatalf("limit structure: %v", structure)
	}
	ladder := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/structure?date=2026-12-08&dataset=limit_ladder", nil))
	ladderItems := ladder["items"].([]any)
	if len(ladderItems) != 1 || ladderItems[0].(map[string]any)["tier"] != "2板" {
		t.Fatalf("ladder structure: %v", ladder)
	}
	dragon := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/structure?date=2026-12-08&dataset=dragon_tiger_all", nil))
	if len(dragon["items"].([]any)) != 1 {
		t.Fatalf("dragon structure: %v", dragon)
	}
}

func TestResearchValuationVersions(t *testing.T) {
	db := newTestEnv(t).store.OLAP.DB
	_, err := db.Exec(`INSERT INTO valuation_snapshot (id,instrument_id,as_of_date,pe_ttm,source,created_at) VALUES (2,1,'2026-12-08',12,'seed','2026-12-08T08:00:00Z'), (3,1,'2026-12-08',11,'seed','2026-12-08T01:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	a := &API{}
	rows, err := a.researchValuationHistory(t.Context(), db, "1", "2026-12-08")
	if err != nil || len(rows) != 1 || *rows[0].PETTM != 12 {
		t.Fatal(rows, err)
	}
	v, err := a.researchLatestValuation(t.Context(), db, "1", "2026-12-08")
	if err != nil || v == nil || *v.PETTM != 12 {
		t.Fatal(v, err)
	}
}

func TestMacroNewsAndResearch(t *testing.T) {
	env := newTestEnv(t)
	macro := decodeMap(t, env.do(t, http.MethodGet,
		"/api/macro/factors?series=oecd.chn.cli&start_date=2026-01-01&end_date=2026-12-31&as_of=2026-12-08", nil))
	series := macro["series"].([]any)
	if len(series) != 1 {
		t.Fatalf("macro payload: %v", macro)
	}
	firstSeries := series[0].(map[string]any)
	observations := firstSeries["observations"].([]any)
	if len(observations) != 2 || firstSeries["latest_value"].(float64) != 100.5 {
		t.Fatalf("macro series: %v", firstSeries)
	}
	if observations[0].(map[string]any)["published_at"] != "2026-09-01T08:00:00" {
		t.Fatalf("macro published_at: %v", observations[0])
	}

	dates := decodeArray(t, env.do(t, http.MethodGet, "/api/market-news/dates", nil))
	if len(dates) != 1 || dates[0].(map[string]any)["items"].(float64) != 1 {
		t.Fatalf("news dates: %v", dates)
	}
	news := decodeMap(t, env.do(t, http.MethodGet, "/api/market-news", nil))
	newsItems := news["items"].([]any)
	if len(newsItems) != 1 || newsItems[0].(map[string]any)["title"] != "测试新闻" {
		t.Fatalf("news payload: %v", news)
	}
	codes := newsItems[0].(map[string]any)["codes"].([]any)
	if len(codes) != 1 || codes[0] != "000001.SZ" {
		t.Fatalf("news codes: %v", codes)
	}
	missing := env.do(t, http.MethodGet, "/api/market-news?date=2026-12-01", nil)
	requireStatus(t, missing, http.StatusOK)
	if strings.TrimSpace(string(missing.body)) != "null" {
		t.Fatalf("missing news should be null: %s", missing.body)
	}

	research := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/research?codes=000001.SZ&date=2026-12-08", nil))
	researchItems := research["items"].([]any)
	if len(researchItems) != 1 {
		t.Fatalf("research payload: %v", research)
	}
	item := researchItems[0].(map[string]any)
	if item["status"] != "ready" {
		t.Fatalf("research item status: %v", item)
	}
	if item["profile_status"] != "ready" || item["profile"] == nil {
		t.Fatalf("research profile: %v", item)
	}
	if item["fundamental_disclosure_verified"] != true {
		t.Fatalf("fundamental verification: %v", item)
	}
	periods := item["fundamental_periods"].([]any)
	if len(periods) < 2 {
		t.Fatalf("fundamental periods: %v", periods)
	}
	if periods[0].(map[string]any)["revenue_yoy_pct"].(float64) <= 0 {
		t.Fatalf("fundamental yoy: %v", periods[0])
	}
}

func TestFuturesEndpoints(t *testing.T) {
	env := newTestEnv(t)
	list := decodeMap(t, env.do(t, http.MethodGet, "/api/futures", nil))
	contracts := list["contracts"].([]any)
	if len(contracts) != 1 {
		t.Fatalf("futures list: %v", list)
	}
	contract := contracts[0].(map[string]any)
	if contract["code"] != "CU2612.SH" || contract["latest_date"] != "2026-12-05" {
		t.Fatalf("futures contract: %v", contract)
	}
	if len(list["coverage"].([]any)) != 1 {
		t.Fatalf("futures coverage: %v", list)
	}

	detail := decodeMap(t, env.do(t, http.MethodGet, "/api/futures/CU2612.SH?limit=3", nil))
	if len(detail["bars"].([]any)) != 3 {
		t.Fatalf("futures detail bars: %v", detail)
	}
	if len(detail["mapping"].([]any)) != 0 {
		t.Fatalf("futures detail mapping: %v", detail)
	}
	if len(detail["receipts"].([]any)) != 1 {
		t.Fatalf("futures detail receipts: %v", detail)
	}

	tab := decodeMap(t, env.do(t, http.MethodGet,
		"/api/futures/CU2612.SH?view=tab&start=2026-12-01&end=2026-12-08&limit=10", nil))
	if tab["contract"].(map[string]any)["code"] != "CU2612.SH" {
		t.Fatalf("futures tab contract: %v", tab)
	}
	bars := tab["bars"].(map[string]any)
	if bars["state"] != "ok" || len(bars["items"].([]any)) != 5 {
		t.Fatalf("futures tab bars: %v", bars)
	}
	mapping := tab["mapping"].(map[string]any)
	if mapping["direction"] != "underlying" || len(mapping["items"].([]any)) != 1 {
		t.Fatalf("futures tab mapping: %v", mapping)
	}
	inventory := tab["product_inventory"].(map[string]any)
	if inventory["state"] != "ok" {
		t.Fatalf("futures inventory: %v", inventory)
	}
	tabAll := decodeMap(t, env.do(t, http.MethodGet,
		"/api/futures/CU2612.SH?view=tab&limit=2", nil))
	if len(tabAll["bars"].(map[string]any)["items"].([]any)) != 2 {
		t.Fatalf("futures tab without range: %v", tabAll)
	}
}

func TestSystemSettingsAndLLMCRUD(t *testing.T) {
	env := newTestEnv(t)
	initial := decodeMap(t, env.do(t, http.MethodGet, "/api/system/settings", nil))
	if initial["hithink_api_key_configured"] != false {
		t.Fatalf("initial system settings: %v", initial)
	}
	updated := env.do(t, http.MethodPatch, "/api/system/settings",
		map[string]any{"hithink_api_key": "secret-hithink-key"})
	requireStatus(t, updated, http.StatusOK)
	if bytes.Contains(updated.body, []byte("secret-hithink-key")) {
		t.Fatal("system settings leaked plaintext key")
	}
	after := decodeMap(t, updated)
	if after["hithink_api_key_configured"] != true {
		t.Fatalf("updated system settings: %v", after)
	}
	invalid := env.do(t, http.MethodPatch, "/api/system/settings", map[string]any{"other": "x"})
	requireStatus(t, invalid, http.StatusBadRequest)

	providerResponse := env.do(t, http.MethodPost, "/api/llm/providers", map[string]any{
		"provider_key": "test-provider", "name": "测试厂商", "api_protocol": "openai-completions",
		"base_url": "https://example.invalid/v1",
	})
	requireStatus(t, providerResponse, http.StatusCreated)
	providerPayload := decodeMap(t, providerResponse)
	providerID := providerPayload["id"].(string)
	provider := providerPayload["providers"].([]any)[0].(map[string]any)
	if provider["api_key"] != nil || provider["api_key_configured"] != false {
		t.Fatalf("provider secret masking: %v", provider)
	}

	modelResponse := env.do(t, http.MethodPost, "/api/llm/providers/"+providerID+"/models", map[string]any{
		"model_key": "test-model", "name": "测试模型", "input_modalities": []string{"text", "image"},
		"reasoning": true,
	})
	requireStatus(t, modelResponse, http.StatusCreated)
	modelPayload := decodeMap(t, modelResponse)
	modelID := modelPayload["id"].(string)
	model := modelPayload["providers"].([]any)[0].(map[string]any)["models"].([]any)[0].(map[string]any)
	if model["model_key"] != "test-model" || model["reasoning"] != true || model["context_window"] != float64(1_000_000) || model["max_tokens"] != float64(128_000) {
		t.Fatalf("model payload: %v", model)
	}

	patched := env.do(t, http.MethodPatch, "/api/llm/models/"+modelID, map[string]any{"enabled": true, "name": "改名模型"})
	requireStatus(t, patched, http.StatusOK)
	activated := env.do(t, http.MethodPost, "/api/llm/models/"+modelID+"/activate", nil)
	requireStatus(t, activated, http.StatusOK)
	if decodeMap(t, activated)["active_model_id"] != modelID {
		t.Fatalf("activation payload: %s", activated.body)
	}
	probe := decodeMap(t, env.do(t, http.MethodPost, "/api/llm/models/"+modelID+"/probe", nil))
	if probe["status"] != "no_key" || probe["ok"] != false {
		t.Fatalf("probe payload: %v", probe)
	}
	deleteActive := env.do(t, http.MethodDelete, "/api/llm/models/"+modelID, nil)
	requireStatus(t, deleteActive, http.StatusConflict)

	providerUpdated := env.do(t, http.MethodPatch, "/api/llm/providers/"+providerID,
		map[string]any{"api_key": "plain-provider-key"})
	requireStatus(t, providerUpdated, http.StatusOK)
	if bytes.Contains(providerUpdated.body, []byte("plain-provider-key")) {
		t.Fatal("provider update leaked plaintext key")
	}
	providerAfter := decodeMap(t, providerUpdated)["providers"].([]any)[0].(map[string]any)
	if providerAfter["api_key_configured"] != true {
		t.Fatalf("provider configured after update: %v", providerAfter)
	}
	duplicateProvider := env.do(t, http.MethodPost, "/api/llm/providers", map[string]any{
		"provider_key": "test-provider", "name": "重复厂商", "api_protocol": "openai-completions",
		"base_url": "https://example.invalid/v1",
	})
	requireStatus(t, duplicateProvider, http.StatusConflict)
	deletable := decodeMap(t, env.do(t, http.MethodPost, "/api/llm/providers", map[string]any{
		"provider_key": "deletable", "name": "可删厂商", "api_protocol": "openai-completions",
		"base_url": "https://example.invalid/v1",
	}))
	deletableID := deletable["id"].(string)
	deletedProvider := env.do(t, http.MethodDelete, "/api/llm/providers/"+deletableID, nil)
	requireStatus(t, deletedProvider, http.StatusOK)
	if len(decodeMap(t, deletedProvider)["providers"].([]any)) != 1 {
		t.Fatalf("provider delete payload: %s", deletedProvider.body)
	}
	secondModel := decodeMap(t, env.do(t, http.MethodPost, "/api/llm/providers/"+providerID+"/models",
		map[string]any{
			"model_key": "deletable-model", "name": "可删模型", "input_modalities": []string{"text"},
		}))
	secondModelID := secondModel["id"].(string)
	requireStatus(t, env.do(t, http.MethodDelete, "/api/llm/models/"+secondModelID, nil), http.StatusOK)

	capabilities := decodeMap(t, env.do(t, http.MethodGet,
		"/api/llm/model-capabilities?provider_key=deepseek&model_key=deepseek-chat", nil))
	if capabilities["matched"] != true || capabilities["matched_by"] != "provider+model" {
		t.Fatalf("capabilities payload: %v", capabilities)
	}
	listItems := decodeMap(t, env.do(t, http.MethodGet, "/api/llm/model-capabilities", nil))["items"].([]any)
	if len(listItems) != 3 {
		t.Fatalf("capabilities list: %v", listItems)
	}
}

func TestMessageSettingsSecretMaskingAndDeliveries(t *testing.T) {
	env := newTestEnv(t)
	feishu := env.do(t, http.MethodPatch, "/api/settings/messages/feishu", map[string]any{
		"enabled": true, "webhook": "https://open.feishu.cn/secret-hook",
	})
	requireStatus(t, feishu, http.StatusOK)
	if bytes.Contains(feishu.body, []byte("secret-hook")) {
		t.Fatal("feishu settings leaked webhook")
	}
	feishuPayload := decodeMap(t, feishu)
	if feishuPayload["main"].(map[string]any)["configured"] != true {
		t.Fatalf("feishu configured: %v", feishuPayload)
	}
	feishuConflict := env.do(t, http.MethodPatch, "/api/settings/messages/feishu",
		map[string]any{"enabled": false, "base_revision": 0})
	requireStatus(t, feishuConflict, http.StatusConflict)
	feishuSecret := env.do(t, http.MethodPatch, "/api/settings/messages/feishu",
		map[string]any{"sign_secret": "secret-sign"})
	requireStatus(t, feishuSecret, http.StatusOK)
	if bytes.Contains(feishuSecret.body, []byte("secret-sign")) {
		t.Fatal("feishu settings leaked signing secret")
	}

	subscribed := env.do(t, http.MethodPatch, "/api/settings/messages/subscriptions", map[string]any{
		"add": []string{"market_news_preopen"}, "remove": []string{}, "channel": "feishu", "event": "conclusion",
	})
	requireStatus(t, subscribed, http.StatusOK)
	subPayload := decodeMap(t, subscribed)
	if len(subPayload["added"].([]any)) != 1 {
		t.Fatalf("subscription payload: %v", subPayload)
	}
	if len(subPayload["subscriptions"].([]any)) != 1 {
		t.Fatalf("subscriptions: %v", subPayload)
	}
	if _, err := env.store.OLTP.Exec(context.Background(), `
		INSERT INTO notification_delivery
		  (kind, content, status, attempts, next_attempt_at, created_at, channel)
		VALUES ('market_news_preopen', '待发送', 'pending', 0, ?, ?, 'main')`,
		nowISO(), nowISO()); err != nil {
		t.Fatalf("insert pending notification: %v", err)
	}
	unsubscribed := env.do(t, http.MethodPatch, "/api/settings/messages/subscriptions", map[string]any{
		"add": []string{}, "remove": []string{"market_news_preopen"}, "channel": "feishu", "event": "conclusion",
	})
	requireStatus(t, unsubscribed, http.StatusOK)
	unsubPayload := decodeMap(t, unsubscribed)
	if len(unsubPayload["removed"].([]any)) != 1 || len(unsubPayload["subscriptions"].([]any)) != 0 {
		t.Fatalf("unsubscribe payload: %v", unsubPayload)
	}
	var notificationStatus string
	if err := env.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT status FROM notification_delivery WHERE kind = 'market_news_preopen'`).Scan(&notificationStatus); err != nil {
		t.Fatalf("read cancelled notification: %v", err)
	}
	if notificationStatus != "cancelled" {
		t.Fatalf("notification status = %s", notificationStatus)
	}

	email := env.do(t, http.MethodPatch, "/api/settings/messages/email", map[string]any{
		"enabled": true, "smtp_host": "smtp.example.com", "smtp_port": 465,
		"smtp_secure": true, "smtp_user": "sender@example.com",
		"smtp_password": "secret-smtp-pass", "from_address": "sender@example.com",
		"recipients": []string{"receiver@example.com"},
	})
	requireStatus(t, email, http.StatusOK)
	if bytes.Contains(email.body, []byte("secret-smtp-pass")) {
		t.Fatal("email settings leaked SMTP password")
	}
	emailPayload := decodeMap(t, email)
	if emailPayload["configured"] != true || len(emailPayload["available"].([]any)) == 0 {
		t.Fatalf("email settings: %v", emailPayload)
	}
	emailConflict := env.do(t, http.MethodPatch, "/api/settings/messages/email",
		map[string]any{"enabled": false, "base_revision": 0})
	requireStatus(t, emailConflict, http.StatusConflict)
	emailSubscribed := env.do(t, http.MethodPatch, "/api/settings/messages/subscriptions", map[string]any{
		"add": []string{"market_postclose_expectation"}, "remove": []string{},
		"channel": "email", "event": "conclusion",
	})
	requireStatus(t, emailSubscribed, http.StatusOK)
	if _, err := env.store.OLTP.Exec(context.Background(), `
		INSERT INTO email_delivery
		  (kind, task_code, subject, content, status, attempts, next_attempt_at, created_at, channel_revision)
		VALUES ('agent_result', 'market_postclose_expectation', '待发送', '正文', 'pending', 0, ?, ?, 1)`,
		nowISO(), nowISO()); err != nil {
		t.Fatalf("insert pending email delivery: %v", err)
	}
	emailUnsubscribed := env.do(t, http.MethodPatch, "/api/settings/messages/subscriptions", map[string]any{
		"add": []string{}, "remove": []string{"market_postclose_expectation"},
		"channel": "email", "event": "conclusion",
	})
	requireStatus(t, emailUnsubscribed, http.StatusOK)
	var emailCancelledStatus string
	if err := env.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT status FROM email_delivery WHERE task_code = 'market_postclose_expectation'`).Scan(&emailCancelledStatus); err != nil {
		t.Fatalf("read cancelled email: %v", err)
	}
	if emailCancelledStatus != "cancelled" {
		t.Fatalf("email status = %s", emailCancelledStatus)
	}

	testEmail := env.do(t, http.MethodPost, "/api/settings/messages/email/test", nil)
	requireStatus(t, testEmail, http.StatusAccepted)
	if bytes.Contains(testEmail.body, []byte("secret-smtp-pass")) {
		t.Fatal("test email response leaked SMTP password")
	}
	delivery := decodeMap(t, testEmail)
	deliveryID := delivery["id"].(string)
	if delivery["kind"] != "test" || delivery["status"] != "pending" {
		t.Fatalf("test delivery: %v", delivery)
	}

	deliveries := decodeMap(t, env.do(t, http.MethodGet,
		"/api/settings/messages/email/deliveries?limit=10", nil))
	foundTestDelivery := false
	for _, raw := range deliveries["items"].([]any) {
		item := raw.(map[string]any)
		if item["id"] == deliveryID {
			foundTestDelivery = true
			if item["subject"] != testEmailSubject {
				t.Fatalf("delivery subject: %v", item)
			}
		}
	}
	if !foundTestDelivery {
		t.Fatalf("test delivery missing: %v", deliveries)
	}

	history := decodeArray(t, env.do(t, http.MethodGet, "/api/settings/messages/history?limit=10", nil))
	if len(history) < 2 {
		t.Fatalf("message history: %v", history)
	}

	if _, err := env.store.OLTP.Exec(context.Background(), `
		UPDATE email_delivery SET status = 'failed', error = 'simulated', created_at = ? WHERE id = ?`,
		nowISO(), deliveryID); err != nil {
		t.Fatalf("mark failed delivery: %v", err)
	}
	retried := env.do(t, http.MethodPost,
		"/api/settings/messages/email/deliveries/"+deliveryID+"/retry", nil)
	requireStatus(t, retried, http.StatusOK)
	if decodeMap(t, retried)["status"] != "pending" {
		t.Fatalf("retry payload: %s", retried.body)
	}

	getFeishu := env.do(t, http.MethodGet, "/api/settings/messages/feishu", nil)
	requireStatus(t, getFeishu, http.StatusOK)
	if bytes.Contains(getFeishu.body, []byte("secret-hook")) {
		t.Fatal("feishu GET leaked webhook")
	}
}

func TestValidationErrors(t *testing.T) {
	env := newTestEnv(t)
	cases := []struct {
		path string
		code int
	}{
		{"/api/market/bars", http.StatusBadRequest},
		{"/api/market/bars?code=000001.SZ&freq=week", http.StatusBadRequest},
		{"/api/market/bars?code=000001.SZ&stored_only=true", http.StatusBadRequest},
		{"/api/market/calendar?start=2026-12-08", http.StatusBadRequest},
		{"/api/market/calendar?start=2026-12-08&end=2030-12-08", http.StatusBadRequest},
		{"/api/market/research?codes=bad&date=2026-12-08", http.StatusBadRequest},
		{"/api/market/structure?date=2026-12-08&dataset=bad", http.StatusBadRequest},
		{"/api/futures/CU2612.SH?view=bad", http.StatusBadRequest},
		{"/api/concepts/UNKNOWN?cutoff=2026-12-08T00:00:00Z", http.StatusNotFound},
	}
	for _, testCase := range cases {
		response := env.do(t, http.MethodGet, testCase.path, nil)
		if response.status != testCase.code {
			t.Fatalf("%s status = %d, want %d: %s", testCase.path, response.status, testCase.code, response.body)
		}
	}
}

func TestIndicatorWarmupWindowUsesEarlierBars(t *testing.T) {
	env := newTestEnv(t)
	// The requested window starts after the first 59 bars, so MA60 and MACD can
	// only be present if the handler fetched the extra warmup rows.
	response := env.do(t, http.MethodGet,
		"/api/market/bars?code=000001.SZ&freq=day&start=2026-03-01&end=2026-03-01", nil)
	requireStatus(t, response, http.StatusOK)
	payload := decodeMap(t, response)
	bars := payload["bars"].([]any)
	if len(bars) != 1 {
		t.Fatalf("single day bars: %v", payload)
	}
	bar := bars[0].(map[string]any)
	if bar["ma60"] == nil {
		t.Fatalf("MA60 should include warmup bars: %v", bar)
	}
	expectedMA5 := 0.0
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	target := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	targetIndex := int(target.Sub(base).Hours() / 24)
	for index := targetIndex - 4; index <= targetIndex; index++ {
		expectedMA5 += 10 + float64(index)*0.1
	}
	expectedMA5 /= 5
	if diff := bar["ma5"].(float64) - expectedMA5; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("MA5 = %v, want %v", bar["ma5"], expectedMA5)
	}
}

func TestBlobBackedFieldsAreResolved(t *testing.T) {
	env := newTestEnv(t)
	largeSummary := strings.Repeat("消息摘要", 2000)
	ref, _, err := env.store.Blobs.MaybeOffload(largeSummary, 4096)
	if err != nil {
		t.Fatalf("offload summary: %v", err)
	}
	if !strings.HasPrefix(ref, "zstd:") {
		t.Fatalf("summary was not offloaded: %s", ref)
	}
	if _, err := env.store.OLTP.Exec(context.Background(),
		`UPDATE market_news_item SET summary = ? WHERE id = 1`, ref); err != nil {
		t.Fatalf("store blob ref: %v", err)
	}
	news := decodeMap(t, env.do(t, http.MethodGet, "/api/market-news", nil))
	item := news["items"].([]any)[0].(map[string]any)
	if item["summary"] != largeSummary {
		t.Fatalf("blob summary not resolved, got %d chars", len(fmt.Sprint(item["summary"])))
	}
}

func TestNewsWithoutDateUsesLatestPriorSnapshot(t *testing.T) {
	env := newTestEnv(t)
	yesterday := time.Now().In(shanghaiLocation).AddDate(0, 0, -1).Format("2006-01-02")
	if _, err := env.store.OLTP.Exec(context.Background(),
		`UPDATE market_news_snapshot SET target_date = ? WHERE id = 1`, yesterday); err != nil {
		t.Fatalf("move news snapshot: %v", err)
	}
	news := decodeMap(t, env.do(t, http.MethodGet, "/api/market-news", nil))
	if news["target_date"] != yesterday || news["stale"] != true {
		t.Fatalf("latest prior snapshot: %v", news)
	}
}

func TestCrossEngineMembershipDoesNotRequireMirroredInstruments(t *testing.T) {
	env := newTestEnv(t)
	if _, err := env.store.OLAP.DB.ExecContext(context.Background(), `DELETE FROM market_instrument`); err != nil {
		t.Fatalf("clear duckdb mirror: %v", err)
	}
	board := decodeMap(t, env.do(t, http.MethodGet,
		"/api/boards/881001.TI/constituents?as_of=2026-12-08", nil))
	constituents := board["constituents"].([]any)
	foundStock := false
	for _, raw := range constituents {
		if raw.(map[string]any)["code"] == "000001.SZ" {
			foundStock = true
		}
	}
	if len(constituents) != 2 || !foundStock {
		t.Fatalf("board constituents without mirror: %v", board)
	}
	concept := decodeMap(t, env.do(t, http.MethodGet,
		"/api/concepts/885311.TI/members?cutoff=2026-12-08T00:00:00Z", nil))
	if len(concept["members"].([]any)) != 1 {
		t.Fatalf("concept members without mirror: %v", concept)
	}
	structure := decodeMap(t, env.do(t, http.MethodGet,
		"/api/market/structure?date=2026-12-08&dataset=limit_up", nil))
	items := structure["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["code"] != "000001.SZ" {
		t.Fatalf("limit event without mirror: %v", structure)
	}
	coverage := decodeArray(t, env.do(t, http.MethodGet, "/api/market/coverage", nil))
	foundDay := false
	for _, raw := range coverage {
		item := raw.(map[string]any)
		if item["freq"] == "day" {
			foundDay = true
			if item["stock_count"].(float64) != 1 {
				t.Fatalf("coverage fallback without mirror: %v", item)
			}
		}
	}
	if !foundDay {
		t.Fatalf("coverage fallback missing day: %v", coverage)
	}
}

func TestParityFixesEmptyKindAndFuturesReceiptsDateFilter(t *testing.T) {
	env := newTestEnv(t)

	// Empty kind query param should be treated as no filter, matching Node.js.
	listResp := env.do(t, http.MethodGet, "/api/instruments?kind=", nil)
	requireStatus(t, listResp, http.StatusOK)
	if len(decodeArray(t, listResp)) == 0 {
		t.Fatalf("expected instruments for empty kind")
	}
	searchResp := env.do(t, http.MethodGet, "/api/instruments/search?q=平安&kind=", nil)
	requireStatus(t, searchResp, http.StatusOK)
	if len(decodeMap(t, searchResp)["local"].([]any)) == 0 {
		t.Fatalf("expected search hits for empty kind")
	}

	// Futures receipts date filter runs on SQLite and must filter ISO dates without DuckDB CAST.
	_, err := env.store.OLTP.Exec(context.Background(), `
		INSERT OR REPLACE INTO futures_receipt_observation
		  (product_code, report_date, external_code, amount, amount_change, equivalent_lots, source, unit, published_at, fetched_at)
		VALUES
		  ('CU', '2026-12-01', 'cu_w', 1000, 10, 200, 'shfe', '吨', '2026-12-01T08:00:00Z', '2026-12-01T09:00:00Z'),
		  ('CU', '2026-12-08', 'cu_w', 1200, 200, 240, 'shfe', '吨', '2026-12-08T08:00:00Z', '2026-12-08T09:00:00Z')`)
	if err != nil {
		t.Fatalf("seed futures_receipt_observation: %v", err)
	}
	tabResp := env.do(t, http.MethodGet,
		"/api/futures/CU2612.SH?view=tab&start=2026-12-05&end=2026-12-10", nil)
	requireStatus(t, tabResp, http.StatusOK)
	tabPayload := decodeMap(t, tabResp)
	receipts := tabPayload["product_receipts"].(map[string]any)
	items := receipts["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("unexpected filtered product_receipts count: %v", receipts)
	}
	for _, raw := range items {
		if raw.(map[string]any)["report_date"] != "2026-12-08" {
			t.Fatalf("expected only 2026-12-08 receipts, got: %v", receipts)
		}
	}
}

func TestFuturesLiveRelayOverlayAndFallback(t *testing.T) {
	env := newTestEnv(t)
	origRelay := relayFuturesSnapshots
	t.Cleanup(func() { relayFuturesSnapshots = origRelay })

	var lastForceRefresh bool
	var lastCodes []string
	prevSettle := 70200.0
	vol := 12345.0
	oi := 54321.0
	chg := 600.0
	chgPct := 0.8547

	relayFuturesSnapshots = func(
		_ context.Context, _ *storage.Store, codes []string, forceRefresh bool,
	) datasource.RelayResult[string, datasource.FuturesLiveSnapshot] {
		lastForceRefresh = forceRefresh
		lastCodes = append([]string(nil), codes...)
		return datasource.RelayResult[string, datasource.FuturesLiveSnapshot]{
			Items: map[string]datasource.FuturesLiveSnapshot{
				"CU2612.SH": {
					Code:         "CU2612.SH",
					Name:         "沪铜2612",
					LastPrice:    70800,
					PrevSettle:   &prevSettle,
					Open:         70300,
					High:         71000,
					Low:          70100,
					Change:       &chg,
					ChangePct:    &chgPct,
					Volume:       &vol,
					OpenInterest: &oi,
					TradeDate:    "2026-12-09",
					AsOf:         "2026-12-09T14:30:00+08:00",
					TimestampMs:  1796797800000,
					Source:       "hithink_futures",
				},
			},
			Meta: datasource.RelayMeta{
				Source:    "hithink_futures",
				AsOf:      "2026-12-09T14:30:00+08:00",
				FetchedAt: "2026-12-09T14:30:01+08:00",
				Freshness: datasource.FreshnessLive,
			},
		}
	}

	// 1. /api/futures?refresh=1 overlays live_quote and passes forceRefresh=true
	listResp := env.do(t, http.MethodGet, "/api/futures?refresh=1", nil)
	requireStatus(t, listResp, http.StatusOK)
	if !lastForceRefresh || len(lastCodes) != 1 || lastCodes[0] != "CU2612.SH" {
		t.Fatalf("unexpected relay call args: forceRefresh=%v codes=%v", lastForceRefresh, lastCodes)
	}
	list := decodeMap(t, listResp)
	relayMeta := list["live_relay"].(map[string]any)
	if relayMeta["freshness"] != datasource.FreshnessLive || relayMeta["source"] != "hithink_futures" {
		t.Fatalf("unexpected list live_relay: %v", relayMeta)
	}
	firstContract := list["contracts"].([]any)[0].(map[string]any)
	liveQuote := firstContract["live_quote"].(map[string]any)
	if liveQuote["last_price"].(float64) != 70800 {
		t.Fatalf("expected live_quote last_price=70800, got: %v", liveQuote)
	}

	// 2. /api/futures/{code} overlays live bar onto DESC bars and does not persist to DuckDB
	var beforeCount int64
	if err := env.store.OLAP.DB.QueryRowContext(context.Background(),
		`SELECT count(*) FROM market_bar WHERE instrument_id = 6 AND freq = 'futures_day'`).Scan(&beforeCount); err != nil {
		t.Fatalf("count before: %v", err)
	}
	detailResp := env.do(t, http.MethodGet, "/api/futures/CU2612.SH?limit=10", nil)
	requireStatus(t, detailResp, http.StatusOK)
	if lastForceRefresh {
		t.Fatalf("expected forceRefresh=false without refresh param")
	}
	detail := decodeMap(t, detailResp)
	detailBars := detail["bars"].([]any)
	if len(detailBars) != 6 {
		t.Fatalf("expected 5 local + 1 live bar, got %d", len(detailBars))
	}
	latestBar := detailBars[0].(map[string]any)
	if latestBar["bar_date"] != "2026-12-09" || latestBar["close"].(float64) != 70800 || latestBar["is_live"] != true {
		t.Fatalf("unexpected latest detail bar: %v", latestBar)
	}

	// 3. /api/futures/{code}?view=tab overlays live bar onto ASC bars when in range
	tabResp := env.do(t, http.MethodGet, "/api/futures/CU2612.SH?view=tab&start=2026-12-01&end=2026-12-09&limit=10&refresh=1", nil)
	requireStatus(t, tabResp, http.StatusOK)
	if !lastForceRefresh {
		t.Fatalf("expected forceRefresh=true on tab refresh=1")
	}
	tab := decodeMap(t, tabResp)
	tabItems := tab["bars"].(map[string]any)["items"].([]any)
	if len(tabItems) != 6 {
		t.Fatalf("expected 6 tab bars, got %d", len(tabItems))
	}
	lastTabBar := tabItems[len(tabItems)-1].(map[string]any)
	if lastTabBar["bar_date"] != "2026-12-09" || lastTabBar["close"].(float64) != 70800 {
		t.Fatalf("unexpected last tab bar: %v", lastTabBar)
	}
	var afterCount int64
	if err := env.store.OLAP.DB.QueryRowContext(context.Background(),
		`SELECT count(*) FROM market_bar WHERE instrument_id = 6 AND freq = 'futures_day'`).Scan(&afterCount); err != nil {
		t.Fatalf("count after: %v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("live snapshot must not write to DuckDB: before=%d after=%d", beforeCount, afterCount)
	}

	// 4. Fallback behavior: upstream fails, returns 200 with local bars and explicit warning
	relayFuturesSnapshots = func(
		_ context.Context, _ *storage.Store, _ []string, _ bool,
	) datasource.RelayResult[string, datasource.FuturesLiveSnapshot] {
		return datasource.RelayResult[string, datasource.FuturesLiveSnapshot]{
			Items: map[string]datasource.FuturesLiveSnapshot{},
			Meta: datasource.RelayMeta{
				Source:    "hithink_futures",
				FetchedAt: "2026-12-09T14:31:00+08:00",
				Freshness: datasource.FreshnessFallback,
				Warning:   "实时行情暂不可用，已降级为本地日线",
			},
		}
	}

	fbListResp := env.do(t, http.MethodGet, "/api/futures", nil)
	requireStatus(t, fbListResp, http.StatusOK)
	fbList := decodeMap(t, fbListResp)
	fbMeta := fbList["live_relay"].(map[string]any)
	if fbMeta["freshness"] != datasource.FreshnessFallback || fbMeta["warning"] == "" {
		t.Fatalf("expected fallback warning on list, got: %v", fbMeta)
	}
	if _, hasLive := fbList["contracts"].([]any)[0].(map[string]any)["live_quote"]; hasLive {
		t.Fatalf("expected no live_quote on fallback")
	}

	fbTabResp := env.do(t, http.MethodGet, "/api/futures/CU2612.SH?view=tab&start=2026-12-01&end=2026-12-09&limit=10", nil)
	requireStatus(t, fbTabResp, http.StatusOK)
	fbTab := decodeMap(t, fbTabResp)
	fbTabItems := fbTab["bars"].(map[string]any)["items"].([]any)
	if len(fbTabItems) != 5 {
		t.Fatalf("expected 5 local bars preserved on fallback, got %d", len(fbTabItems))
	}
	fbTabMeta := fbTab["live_relay"].(map[string]any)
	if fbTabMeta["freshness"] != datasource.FreshnessFallback || fbTabMeta["warning"] == "" {
		t.Fatalf("expected fallback warning on tab, got: %v", fbTabMeta)
	}
}

func TestMarketStructureDefaultDate(t *testing.T) {
	env := newTestEnv(t)

	// 1. Without date: auto-resolves to latest date with structure data (2026-12-08)
	resp := env.do(t, http.MethodGet, "/api/market/structure?dataset=limit_up&page=1&size=50", nil)
	requireStatus(t, resp, http.StatusOK)
	payload := decodeMap(t, resp)
	if payload["date"] != "2026-12-08" {
		t.Fatalf("expected default date 2026-12-08, got %v", payload["date"])
	}
	items, ok := payload["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("expected 1 limit_up item, got %v", payload["items"])
	}
	counts, ok := payload["counts"].(map[string]any)
	if !ok || counts["limit_up"] != float64(1) || counts["limit_ladder"] != float64(1) {
		t.Fatalf("unexpected counts: %v", payload["counts"])
	}

	// 2. Empty database without date: falls back to current Beijing date and returns 200
	ctx := context.Background()
	emptyStore, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open empty storage: %v", err)
	}
	t.Cleanup(func() {
		_ = emptyStore.Close()
	})
	emptyEnv := &testEnv{store: emptyStore, mux: http.NewServeMux()}
	Register(emptyEnv.mux, emptyStore)

	emptyResp := emptyEnv.do(t, http.MethodGet, "/api/market/structure?dataset=limit_up", nil)
	requireStatus(t, emptyResp, http.StatusOK)
	emptyPayload := decodeMap(t, emptyResp)
	expectedToday := time.Now().In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly)
	if emptyPayload["date"] != expectedToday {
		t.Fatalf("expected fallback date %s on empty db, got %v", expectedToday, emptyPayload["date"])
	}
	if emptyPayload["status"] != "missing" {
		t.Fatalf("expected status missing on empty db, got %v", emptyPayload["status"])
	}
	emptyItems, ok := emptyPayload["items"].([]any)
	if !ok || len(emptyItems) != 0 {
		t.Fatalf("expected empty items on empty db, got %v", emptyPayload["items"])
	}
}
