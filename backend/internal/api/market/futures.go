package market

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
)

// relayFuturesSnapshots is a package-level hook around datasource.RelayFuturesSnapshots
// so unit tests can verify live overlay and fallback behavior deterministically.
var relayFuturesSnapshots = datasource.RelayFuturesSnapshots

func isForceRefresh(q map[string][]string) bool {
	v := strings.TrimSpace(firstQuery(q, "refresh"))
	return v == "1" || strings.EqualFold(v, "true")
}

type futuresContractRow struct {
	InstrumentID  string   `json:"instrument_id"`
	Exchange      *string  `json:"exchange"`
	CommodityCode *string  `json:"commodity_code"`
	ContractKind  *string  `json:"contract_kind"`
	ContractMonth *string  `json:"contract_month"`
	Multiplier    *float64 `json:"multiplier"`
	PriceUnit     *string  `json:"price_unit"`
	Currency      *string  `json:"currency"`
	LastTradeDate *string  `json:"last_trade_date"`
	Source        *string  `json:"source"`
	RawSummary    any      `json:"raw_summary"`
	UpdatedAt     *string  `json:"updated_at"`
	TickSize      *float64 `json:"tick_size"`
	ListedDate    *string  `json:"listed_date"`
	EndDate       *string  `json:"end_date"`
	ExternalCode  *string  `json:"external_code"`
	TradeUnit     *string  `json:"trade_unit"`
	SourceAsOf    *string  `json:"source_as_of"`
	Code          string                          `json:"code"`
	Name          string                          `json:"name"`
	LatestDate    *string                         `json:"latest_date"`
	LiveQuote     *datasource.FuturesLiveSnapshot `json:"live_quote,omitempty"`
}

type futuresCoverageRow struct {
	ProductCode   string  `json:"product_code"`
	TargetDate    string  `json:"target_date"`
	Dataset       string  `json:"dataset"`
	Status        string  `json:"status"`
	ExpectedCount *int64  `json:"expected_count"`
	WrittenCount  *int64  `json:"written_count"`
	LatestDate    *string `json:"latest_date"`
	Source        *string `json:"source"`
	Gaps          any     `json:"gaps"`
	UpdatedAt     *string `json:"updated_at"`
}

func (a *API) futuresList(r *http.Request) (any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(r.Context(), `
		SELECT CAST(contract.instrument_id AS TEXT), contract.exchange, contract.commodity_code,
		       contract.contract_kind, contract.contract_month, contract.multiplier, contract.price_unit,
		       contract.currency, contract.last_trade_date, contract.source, contract.raw_summary,
		       contract.updated_at, contract.tick_size, contract.listed_date, contract.end_date,
		       contract.external_code, contract.trade_unit, contract.source_as_of,
		       instrument.code, instrument.name
		  FROM market_futures_contract contract
		  JOIN market_instrument instrument ON instrument.id = contract.instrument_id
		 ORDER BY contract.commodity_code, contract.contract_kind, instrument.code`)
	if err != nil {
		return nil, err
	}
	contracts := make([]futuresContractRow, 0)
	ids := make([]int64, 0)
	for rows.Next() {
		var item futuresContractRow
		var exchange, commodity, kind, month, priceUnit, currency, lastTrade, source, raw, updated any
		var listed, end, external, tradeUnit, sourceAsOf any
		var multiplier, tickSize any
		if err := rows.Scan(
			&item.InstrumentID, &exchange, &commodity, &kind, &month, &multiplier, &priceUnit,
			&currency, &lastTrade, &source, &raw, &updated, &tickSize, &listed, &end,
			&external, &tradeUnit, &sourceAsOf, &item.Code, &item.Name,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		item.Exchange = asStringPtr(exchange)
		item.CommodityCode = asStringPtr(commodity)
		item.ContractKind = asStringPtr(kind)
		item.ContractMonth = asStringPtr(month)
		item.Multiplier = asFloatPtr(multiplier)
		item.PriceUnit = asStringPtr(priceUnit)
		item.Currency = asStringPtr(currency)
		item.LastTradeDate = asDateString(lastTrade)
		item.Source = asStringPtr(source)
		item.RawSummary, err = a.jsonValue(r.Context(), toNullString(raw), nil)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		item.UpdatedAt = asISOTime(updated)
		item.TickSize = asFloatPtr(tickSize)
		item.ListedDate = asDateString(listed)
		item.EndDate = asDateString(end)
		item.ExternalCode = asStringPtr(external)
		item.TradeUnit = asStringPtr(tradeUnit)
		item.SourceAsOf = asDateString(sourceAsOf)
		contracts = append(contracts, item)
		ids = append(ids, asInt64(item.InstrumentID))
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	latest, err := a.latestFuturesDates(r.Context(), ids)
	if err != nil {
		return nil, err
	}
	for index := range contracts {
		contracts[index].LatestDate = latest[asInt64(contracts[index].InstrumentID)]
	}
	coverage, err := a.futuresLatestCoverage(r.Context(), db, nil)
	if err != nil {
		return nil, err
	}

	codes := make([]string, 0, len(contracts))
	for _, item := range contracts {
		if c := strings.TrimSpace(item.Code); c != "" {
			codes = append(codes, c)
		}
	}
	relayRes := relayFuturesSnapshots(r.Context(), a.store, codes, isForceRefresh(queryMap(r)))
	for index := range contracts {
		key := strings.ToUpper(strings.TrimSpace(contracts[index].Code))
		if snap, ok := relayRes.Items[key]; ok && snap.LastPrice > 0 {
			snapCopy := snap
			contracts[index].LiveQuote = &snapCopy
		}
	}

	return map[string]any{
		"contracts":  contracts,
		"coverage":   coverage,
		"live_relay": relayRes.Meta,
	}, nil
}

func toNullString(value any) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	text := asString(value)
	return sql.NullString{String: text, Valid: text != ""}
}

func (a *API) latestFuturesDates(ctx context.Context, ids []int64) (map[int64]*string, error) {
	result := map[int64]*string{}
	if len(ids) == 0 {
		return result, nil
	}
	db, err := a.olap()
	if err != nil {
		return result, err
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := db.QueryContext(ctx, `
		SELECT instrument_id, CAST(max(bar_date) AS VARCHAR)
		  FROM market_bar
		 WHERE freq = 'futures_day' AND instrument_id IN (`+placeholders+`)
		 GROUP BY instrument_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var latest sql.NullString
		if err := rows.Scan(&id, &latest); err != nil {
			return nil, err
		}
		result[id] = nullStringPointer(latest)
	}
	return result, rows.Err()
}

func (a *API) futuresLatestCoverage(
	ctx context.Context,
	db *sql.DB,
	product *string,
) ([]futuresCoverageRow, error) {
	query := `
		SELECT product_code, target_date, dataset, status, expected_count, written_count,
		       latest_date, source, gaps, updated_at
		  FROM futures_sync_coverage
		 WHERE target_date = (SELECT max(target_date) FROM futures_sync_coverage)`
	args := []any{}
	if product != nil {
		query += " AND product_code = ?"
		args = append(args, *product)
	}
	query += " ORDER BY product_code, dataset"
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]futuresCoverageRow, 0)
	for rows.Next() {
		var item futuresCoverageRow
		var expected, written sql.NullInt64
		var latest, source, updated sql.NullString
		var gaps sql.NullString
		if err := rows.Scan(
			&item.ProductCode, &item.TargetDate, &item.Dataset, &item.Status,
			&expected, &written, &latest, &source, &gaps, &updated,
		); err != nil {
			return nil, err
		}
		if expected.Valid {
			item.ExpectedCount = &expected.Int64
		}
		if written.Valid {
			item.WrittenCount = &written.Int64
		}
		item.LatestDate = asDateString(latest.String)
		item.Source = nullStringPointer(source)
		item.Gaps, err = a.jsonValue(ctx, gaps, []any{})
		if err != nil {
			return nil, err
		}
		item.UpdatedAt = asISOTime(updated.String)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (a *API) futuresDetail(r *http.Request) (any, error) {
	q := queryMap(r)
	view := ""
	if values, exists := q["view"]; exists {
		view = ""
		if len(values) > 0 {
			view = values[0]
		}
		if view != "tab" {
			return nil, httpserver.BadRequest("view 仅支持 tab")
		}
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if view == "tab" {
		return a.futuresTab(r.Context(), code, q)
	}
	limit, err := parseQueryInt(firstQuery(q, "limit"), 100, 1, 1000, "limit")
	if err != nil {
		return nil, httpserver.BadRequest("limit须为1–1000")
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	var instrumentID string
	var instrumentName string
	err = db.QueryRowContext(r.Context(), `
		SELECT CAST(id AS TEXT), name FROM market_instrument WHERE code = ? AND kind = 'futures'`, code,
	).Scan(&instrumentID, &instrumentName)
	if err == sql.ErrNoRows {
		return nil, httpserver.NotFound("期货标的不存在")
	}
	if err != nil {
		return nil, err
	}
	instrument := map[string]any{"id": instrumentID, "code": code, "name": instrumentName}

	olap, err := a.olap()
	if err != nil {
		return nil, err
	}
	bars, err := a.futuresDetailBars(r.Context(), olap, instrumentID, limit)
	if err != nil {
		return nil, err
	}
	mapping, err := a.futuresDetailMapping(r.Context(), db, instrumentID, limit)
	if err != nil {
		return nil, err
	}
	receipts, err := a.futuresDetailReceipts(r.Context(), db, code, limit)
	if err != nil {
		return nil, err
	}
	contract, err := a.futuresContractMetadata(r.Context(), db, instrumentID)
	if err != nil {
		return nil, err
	}

	relayRes := relayFuturesSnapshots(r.Context(), a.store, []string{code}, isForceRefresh(q))
	var liveQuote *datasource.FuturesLiveSnapshot
	if snap, ok := relayRes.Items[strings.ToUpper(code)]; ok && snap.LastPrice > 0 {
		snapCopy := snap
		liveQuote = &snapCopy
		bars = overlayFuturesDetailBars(bars, snapCopy, limit)
	}

	return map[string]any{
		"instrument": instrument,
		"bars":       bars,
		"mapping":    mapping,
		"receipts":   receipts,
		"contract":   contract,
		"live_quote": liveQuote,
		"live_relay": relayRes.Meta,
	}, nil
}

func (a *API) futuresDetailBars(ctx context.Context, db *sql.DB, instrumentID string, limit int) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(bar.bar_date AS VARCHAR), bar.open, bar.high, bar.low, bar.close, bar.volume,
		       bar.turnover, bar.adjustment, bar.channel, bar.fetched_at,
		       detail.settlement, detail.prev_settlement, detail.open_interest
		  FROM market_bar bar
		  LEFT JOIN market_futures_daily_detail detail
		    ON detail.instrument_id = bar.instrument_id AND detail.trade_date = bar.bar_date
		 WHERE bar.instrument_id = ? AND bar.freq = 'futures_day'
		 ORDER BY bar.bar_date DESC LIMIT ?`, instrumentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var barDate string
		var open, high, low, closeValue, volume, turnover, adjustment, channel, fetched any
		var settlement, prevSettlement, openInterest any
		if err := rows.Scan(
			&barDate, &open, &high, &low, &closeValue, &volume, &turnover, &adjustment,
			&channel, &fetched, &settlement, &prevSettlement, &openInterest,
		); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"bar_date": barDate, "open": open, "high": high, "low": low, "close": closeValue,
			"volume": volume, "turnover": turnover, "adjustment": asStringPtr(adjustment),
			"channel": asStringPtr(channel), "fetched_at": asISOTime(fetched),
			"settlement": settlement, "prev_settlement": prevSettlement, "open_interest": openInterest,
		})
	}
	return result, rows.Err()
}

func (a *API) futuresDetailMapping(ctx context.Context, db *sql.DB, instrumentID string, limit int) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(roll.continuous_instrument_id AS VARCHAR), CAST(roll.trade_date AS VARCHAR),
		       CAST(roll.underlying_instrument_id AS VARCHAR), roll.roll_reason, roll.method_code,
		       roll.adjustment_factor, roll.source, roll.raw_summary, roll.fetched_at, underlying.code
		  FROM market_futures_roll roll
		  JOIN market_instrument underlying ON underlying.id = roll.underlying_instrument_id
		 WHERE roll.continuous_instrument_id = ?
		 ORDER BY roll.trade_date DESC LIMIT ?`, instrumentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var continuousID, tradeDate, underlyingID, reason, method, factor, source, raw, fetched, underlyingCode any
		if err := rows.Scan(
			&continuousID, &tradeDate, &underlyingID, &reason, &method,
			&factor, &source, &raw, &fetched, &underlyingCode,
		); err != nil {
			return nil, err
		}
		rawValue, err := a.jsonValue(ctx, toNullString(raw), nil)
		if err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"continuous_instrument_id": asString(continuousID), "trade_date": asString(tradeDate),
			"underlying_instrument_id": asString(underlyingID), "roll_reason": asStringPtr(reason),
			"method_code": asString(method), "adjustment_factor": asFloatPtr(factor),
			"source": asStringPtr(source), "raw_summary": rawValue,
			"fetched_at": asISOTime(fetched), "underlying_code": asString(underlyingCode),
		})
	}
	return result, rows.Err()
}

func (a *API) futuresDetailReceipts(ctx context.Context, db *sql.DB, code string, limit int) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT product_code, report_date, external_code, amount, amount_change, equivalent_lots,
		       source, unit, published_at, fetched_at
		  FROM futures_receipt_observation
		 WHERE external_code = ? ORDER BY report_date DESC LIMIT ?`, code, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var product, reportDate, external, amount, change, lots, source, unit, published, fetched any
		if err := rows.Scan(
			&product, &reportDate, &external, &amount, &change, &lots, &source, &unit, &published, &fetched,
		); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"product_code": asString(product), "report_date": asString(reportDate),
			"external_code": asString(external), "amount": amount, "amount_change": change,
			"equivalent_lots": lots, "source": asStringPtr(source), "unit": asStringPtr(unit),
			"published_at": asISOTime(published), "fetched_at": asISOTime(fetched),
		})
	}
	return result, rows.Err()
}

func (a *API) futuresContractMetadata(ctx context.Context, db *sql.DB, instrumentID string) (any, error) {
	row := db.QueryRowContext(ctx, `
		SELECT commodity_code, contract_kind, contract_month, exchange, price_unit,
		       trade_unit, multiplier, tick_size, last_trade_date, source
		  FROM market_futures_contract WHERE instrument_id = ?`, instrumentID)
	var commodity, kind, month, exchange, priceUnit, tradeUnit, lastTrade, source any
	var multiplier, tickSize any
	if err := row.Scan(
		&commodity, &kind, &month, &exchange, &priceUnit, &tradeUnit, &multiplier, &tickSize, &lastTrade, &source,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return map[string]any{
		"commodity_code": asStringPtr(commodity), "contract_kind": asStringPtr(kind),
		"contract_month": asStringPtr(month), "exchange": asStringPtr(exchange),
		"price_unit": asStringPtr(priceUnit), "trade_unit": asStringPtr(tradeUnit),
		"multiplier": asFloatPtr(multiplier), "tick_size": asFloatPtr(tickSize),
		"last_trade_date": asDateString(lastTrade), "source": asStringPtr(source),
	}, nil
}

type futuresRange struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
	Limit int     `json:"limit"`
}

func parseFuturesRange(q map[string][]string) (futuresRange, error) {
	result := futuresRange{Limit: 400}
	for _, key := range []string{"start", "end"} {
		raw := strings.TrimSpace(firstQuery(q, key))
		if raw == "" {
			continue
		}
		date, err := parseDate(raw, key, true)
		if err != nil {
			return result, httpserver.BadRequest(key + " 必须为 YYYY-MM-DD 格式的有效日期")
		}
		if key == "start" {
			result.Start = &date
		} else {
			result.End = &date
		}
	}
	if result.Start != nil && result.End != nil && *result.Start > *result.End {
		return result, httpserver.BadRequest("start 不能晚于 end")
	}
	limit, err := parseQueryInt(firstQuery(q, "limit"), 400, 1, 1000, "limit")
	if err != nil {
		return result, httpserver.BadRequest("limit 须为 1–1000 的整数")
	}
	result.Limit = limit
	return result, nil
}

type futuresTabContract struct {
	Code          string   `json:"code"`
	Name          string   `json:"name"`
	Exchange      *string  `json:"exchange"`
	CommodityCode string   `json:"commodity_code"`
	ContractKind  string   `json:"contract_kind"`
	ContractMonth *string  `json:"contract_month"`
	Multiplier    *float64 `json:"multiplier"`
	TickSize      *float64 `json:"tick_size"`
	PriceUnit     *string  `json:"price_unit"`
	TradeUnit     *string  `json:"trade_unit"`
	Currency      *string  `json:"currency"`
	LastTradeDate *string  `json:"last_trade_date"`
	ListedDate    *string  `json:"listed_date"`
	EndDate       *string  `json:"end_date"`
	ExternalCode  *string  `json:"external_code"`
	Source        *string  `json:"source"`
	LatestBarDate *string  `json:"latest_bar_date"`
}

func (a *API) futuresTab(ctx context.Context, code string, q map[string][]string) (any, error) {
	rangeValue, err := parseFuturesRange(q)
	if err != nil {
		return nil, err
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(ctx, `
		SELECT CAST(instrument.id AS TEXT), instrument.code, instrument.name, contract.exchange,
		       contract.commodity_code, contract.contract_kind, contract.contract_month,
		       contract.multiplier, contract.tick_size, contract.price_unit, contract.trade_unit,
		       contract.currency, contract.last_trade_date, contract.listed_date, contract.end_date,
		       contract.external_code, contract.source
		  FROM market_instrument instrument
		  JOIN market_futures_contract contract ON contract.instrument_id = instrument.id
		 WHERE instrument.code = ? AND instrument.kind = 'futures'`, code)
	var instrumentID string
	var contract futuresTabContract
	var exchange, commodityCode, contractKind, month, priceUnit, tradeUnit, currency any
	var lastTrade, listed, endDate, external, source any
	var multiplier, tickSize any
	if err := row.Scan(
		&instrumentID, &contract.Code, &contract.Name, &exchange, &commodityCode,
		&contractKind, &month, &multiplier, &tickSize, &priceUnit, &tradeUnit,
		&currency, &lastTrade, &listed, &endDate, &external, &source,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, httpserver.NotFound("期货标的不存在")
		}
		return nil, err
	}
	contract.Exchange = asStringPtr(exchange)
	contract.CommodityCode = asString(commodityCode)
	contract.ContractKind = asString(contractKind)
	contract.ContractMonth = asStringPtr(month)
	contract.Multiplier = asFloatPtr(multiplier)
	contract.TickSize = asFloatPtr(tickSize)
	contract.PriceUnit = asStringPtr(priceUnit)
	contract.TradeUnit = asStringPtr(tradeUnit)
	contract.Currency = asStringPtr(currency)
	contract.LastTradeDate = asDateString(lastTrade)
	contract.ListedDate = asDateString(listed)
	contract.EndDate = asDateString(endDate)
	contract.ExternalCode = asStringPtr(external)
	contract.Source = asStringPtr(source)
	olap, err := a.olap()
	if err != nil {
		return nil, err
	}
	var latest sql.NullString
	_ = olap.QueryRowContext(ctx, `
		SELECT CAST(max(bar_date) AS VARCHAR) FROM market_bar
		 WHERE instrument_id = ? AND freq = 'futures_day'`, instrumentID).Scan(&latest)
	contract.LatestBarDate = nullStringPointer(latest)

	coverage, err := a.futuresLatestCoverage(ctx, db, &contract.CommodityCode)
	if err != nil {
		return nil, err
	}
	var coveragePayload any
	if len(coverage) > 0 {
		coveragePayload = map[string]any{"target_date": coverage[0].TargetDate, "rows": coverage}
	}
	bars := a.futuresTabBars(ctx, olap, instrumentID, rangeValue)
	mapping := a.futuresTabMapping(ctx, db, instrumentID, contract.ContractKind, rangeValue)
	receipts := a.futuresTabReceipts(ctx, db, contract.CommodityCode, rangeValue)
	inventory := a.futuresTabInventory(ctx, db, olap, contract.CommodityCode, rangeValue)

	relayRes := relayFuturesSnapshots(ctx, a.store, []string{code}, isForceRefresh(q))
	var liveQuote *datasource.FuturesLiveSnapshot
	if snap, ok := relayRes.Items[strings.ToUpper(code)]; ok && snap.LastPrice > 0 {
		snapCopy := snap
		liveQuote = &snapCopy
		overlayFuturesTabBars(bars, snapCopy, rangeValue)
	}

	return map[string]any{
		"generated_at":      nowISO(),
		"contract":          contract,
		"coverage":          coveragePayload,
		"range":             rangeValue,
		"bars":              bars,
		"mapping":           mapping,
		"product_receipts":  receipts,
		"product_inventory": inventory,
		"live_quote":        liveQuote,
		"live_relay":        relayRes.Meta,
	}, nil
}

func (a *API) futuresTabBars(ctx context.Context, db *sql.DB, instrumentID string, rangeValue futuresRange) any {
	args := []any{instrumentID}
	filter := futuresDateFilter("bar.bar_date", rangeValue, &args)
	args = append(args, rangeValue.Limit+1)
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(bar.bar_date AS VARCHAR), bar.open, bar.high, bar.low, bar.close, bar.volume,
		       bar.turnover, bar.adjustment, bar.channel, bar.fetched_at,
		       detail.settlement, detail.prev_settlement, detail.open_interest
		  FROM market_bar bar
		  LEFT JOIN market_futures_daily_detail detail
		    ON detail.instrument_id = bar.instrument_id AND detail.trade_date = bar.bar_date
		 WHERE bar.instrument_id = ? AND bar.freq = 'futures_day'`+filter+`
		 ORDER BY bar.bar_date DESC LIMIT ?`, args...)
	if err != nil {
		return futuresErrorBars("日线读取失败，可稍后重试")
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var barDate string
		var open, high, low, closeValue, volume, turnover, adjustment, channel, fetched any
		var settlement, prevSettlement, openInterest any
		if err := rows.Scan(
			&barDate, &open, &high, &low, &closeValue, &volume, &turnover, &adjustment,
			&channel, &fetched, &settlement, &prevSettlement, &openInterest,
		); err != nil {
			return futuresErrorBars("日线读取失败，可稍后重试")
		}
		items = append(items, map[string]any{
			"bar_date": barDate, "open": asFloatPtr(open), "high": asFloatPtr(high),
			"low": asFloatPtr(low), "close": asFloatPtr(closeValue), "volume": asFloatPtr(volume),
			"turnover": asFloatPtr(turnover), "open_interest": asFloatPtr(openInterest),
			"settlement": asFloatPtr(settlement), "prev_settlement": asFloatPtr(prevSettlement),
			"adjustment": asStringPtr(adjustment), "channel": asStringPtr(channel), "fetched_at": asISOTime(fetched),
		})
	}
	if err := rows.Err(); err != nil {
		return futuresErrorBars("日线读取失败，可稍后重试")
	}
	truncated := len(items) > rangeValue.Limit
	if truncated {
		items = items[:rangeValue.Limit]
	}
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
	settlement := "missing"
	for _, item := range items {
		if item["settlement"] != nil {
			settlement = "available"
			break
		}
	}
	var total any
	if truncated {
		countArgs := []any{instrumentID}
		countFilter := futuresDateFilter("bar_date", rangeValue, &countArgs)
		var count int64
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM market_bar
			WHERE instrument_id = ? AND freq = 'futures_day'`+countFilter, countArgs...).Scan(&count)
		total = count
	}
	state := "ok"
	if len(items) == 0 {
		state = "empty"
	}
	return map[string]any{
		"state": state, "message": nil, "items": items, "order": "asc",
		"returned": len(items), "truncated": truncated, "total_in_range": total,
		"settlement": settlement,
	}
}

func futuresErrorBars(message string) map[string]any {
	return map[string]any{
		"state": "error", "message": message, "items": []any{}, "order": "asc",
		"returned": 0, "truncated": false, "total_in_range": nil, "settlement": "missing",
	}
}

func futuresDateFilter(column string, rangeValue futuresRange, args *[]any) string {
	*args = append(*args, rangeValue.Start, rangeValue.Start, rangeValue.End, rangeValue.End)
	return fmt.Sprintf(
		" AND (CAST(? AS DATE) IS NULL OR %s >= CAST(? AS DATE))"+
			" AND (CAST(? AS DATE) IS NULL OR %s <= CAST(? AS DATE))",
		column, column,
	)
}

func (a *API) futuresTabMapping(
	ctx context.Context,
	db *sql.DB,
	instrumentID, contractKind string,
	rangeValue futuresRange,
) any {
	direction := "continuous"
	column := "roll.continuous_instrument_id"
	if contractKind == "listed" {
		direction = "underlying"
		column = "roll.underlying_instrument_id"
	}
	args := []any{instrumentID}
	filter := ""
	if rangeValue.Start != nil {
		filter += " AND roll.trade_date >= ?"
		args = append(args, *rangeValue.Start)
	}
	if rangeValue.End != nil {
		filter += " AND roll.trade_date <= ?"
		args = append(args, *rangeValue.End)
	}
	args = append(args, rangeValue.Limit+1)
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(roll.trade_date AS VARCHAR), continuous.code, underlying.code,
		       roll.method_code, roll.roll_reason, roll.adjustment_factor, roll.source, roll.fetched_at
		  FROM market_futures_roll roll
		  JOIN market_instrument continuous ON continuous.id = roll.continuous_instrument_id
		  JOIN market_instrument underlying ON underlying.id = roll.underlying_instrument_id
		 WHERE `+column+` = ?`+filter+`
		 ORDER BY roll.trade_date DESC, roll.method_code
		 LIMIT ?`, args...)
	if err != nil {
		return futuresErrorMapping(direction)
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var tradeDate, continuousCode, underlyingCode, method, reason, factor, source, fetched any
		if err := rows.Scan(&tradeDate, &continuousCode, &underlyingCode, &method, &reason, &factor, &source, &fetched); err != nil {
			return futuresErrorMapping(direction)
		}
		items = append(items, map[string]any{
			"trade_date": asString(tradeDate), "continuous_code": asString(continuousCode),
			"underlying_code": asString(underlyingCode), "method_code": asString(method),
			"roll_reason": asStringPtr(reason), "adjustment_factor": asFloatPtr(factor),
			"source": asStringPtr(source), "fetched_at": asISOTime(fetched),
		})
	}
	if err := rows.Err(); err != nil {
		return futuresErrorMapping(direction)
	}
	truncated := len(items) > rangeValue.Limit
	if truncated {
		items = items[:rangeValue.Limit]
	}
	perDay := map[string]map[string]any{}
	ordered := make([]map[string]any, 0)
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		day := asString(item["trade_date"])
		if _, exists := perDay[day]; !exists {
			perDay[day] = item
			ordered = append(ordered, item)
		}
	}
	changes := []map[string]any{}
	for index := 1; index < len(ordered); index++ {
		previous := asString(ordered[index-1]["underlying_code"])
		current := asString(ordered[index]["underlying_code"])
		if previous != current {
			changes = append(changes, map[string]any{
				"trade_date": asString(ordered[index]["trade_date"]),
				"from_code":  previous, "to_code": current,
			})
		}
	}
	distinct := map[string]bool{}
	for _, item := range items {
		distinct[asString(item["underlying_code"])] = true
	}
	var firstDate, lastDate any
	if len(items) > 0 {
		firstDate = items[len(items)-1]["trade_date"]
		lastDate = items[0]["trade_date"]
	}
	state := "ok"
	if len(items) == 0 {
		state = "empty"
	}
	return map[string]any{
		"state": state, "message": nil, "direction": direction, "items": items,
		"returned": len(items), "truncated": truncated, "changes": changes,
		"distinct_underlyings": len(distinct), "first_date": firstDate, "last_date": lastDate,
	}
}

func futuresErrorMapping(direction string) map[string]any {
	return map[string]any{
		"state": "error", "message": "主连映射读取失败，可稍后重试", "direction": direction,
		"items": []any{}, "returned": 0, "truncated": false,
		"changes": []any{}, "distinct_underlyings": 0, "first_date": nil, "last_date": nil,
	}
}

func (a *API) futuresTabReceipts(
	ctx context.Context,
	db *sql.DB,
	product string,
	rangeValue futuresRange,
) any {
	args := []any{product}
	filter := ""
	if rangeValue.Start != nil {
		filter += " AND report_date >= ?"
		args = append(args, *rangeValue.Start)
	}
	if rangeValue.End != nil {
		filter += " AND report_date <= ?"
		args = append(args, *rangeValue.End)
	}
	args = append(args, rangeValue.Limit+1)
	rows, err := db.QueryContext(ctx, `
		SELECT report_date, external_code, amount, amount_change, equivalent_lots,
		       source, unit, published_at, fetched_at
		  FROM futures_receipt_observation
		 WHERE product_code = ?`+filter+`
		 ORDER BY report_date DESC, external_code, source LIMIT ?`, args...)
	if err != nil {
		return futuresErrorReceipts(product)
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var reportDate, external, amount, change, lots, source, unit, published, fetched any
		if err := rows.Scan(&reportDate, &external, &amount, &change, &lots, &source, &unit, &published, &fetched); err != nil {
			return futuresErrorReceipts(product)
		}
		items = append(items, map[string]any{
			"report_date": asString(reportDate), "external_code": asString(external),
			"amount": asFloatPtr(amount), "amount_change": asFloatPtr(change),
			"equivalent_lots": asFloatPtr(lots), "source": asStringPtr(source), "unit": asStringPtr(unit),
			"published_at": asISOTime(published), "fetched_at": asISOTime(fetched),
		})
	}
	if err := rows.Err(); err != nil {
		return futuresErrorReceipts(product)
	}
	truncated := len(items) > rangeValue.Limit
	if truncated {
		items = items[:rangeValue.Limit]
	}
	latestReport := any(nil)
	if len(items) > 0 {
		latestReport = items[0]["report_date"]
	}
	distinctSources := map[string]bool{}
	for _, item := range items {
		source := "未记录"
		if value, ok := item["source"].(*string); ok && value != nil {
			source = *value
		}
		distinctSources[source] = true
	}
	sources := make([]string, 0, len(distinctSources))
	for source := range distinctSources {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	state := "ok"
	if len(items) == 0 {
		state = "empty"
	}
	return map[string]any{
		"state": state, "message": nil, "product_code": product, "items": items,
		"returned": len(items), "truncated": truncated,
		"latest_report_date": latestReport, "distinct_sources": sources,
	}
}

func futuresErrorReceipts(product string) map[string]any {
	return map[string]any{
		"state": "error", "message": "仓单读取失败，可稍后重试", "product_code": product,
		"items": []any{}, "returned": 0, "truncated": false,
		"latest_report_date": nil, "distinct_sources": []any{},
	}
}

type inventoryObservation struct {
	PeriodEnd   string  `json:"period_end"`
	Value       float64 `json:"value"`
	PublishedAt string  `json:"published_at"`
	RevisionNo  int64   `json:"revision_no"`
	Synthetic   bool    `json:"synthetic_initial_published_at"`
}

func (a *API) futuresTabInventory(
	ctx context.Context,
	sqlite, olap *sql.DB,
	product string,
	rangeValue futuresRange,
) any {
	row := sqlite.QueryRowContext(ctx, `
		SELECT id, series_code, market, metric_code, frequency, unit, source, revision_policy
		  FROM market_factor_series
		 WHERE active = 1 AND commodity_code = ? AND metric_code = 'inventory'
		 ORDER BY series_code LIMIT 1`, product)
	var seriesID int64
	var seriesCode string
	var market, metric, frequency, unit, source, policy sql.NullString
	if err := row.Scan(&seriesID, &seriesCode, &market, &metric, &frequency, &unit, &source, &policy); err != nil {
		if err == sql.ErrNoRows {
			return map[string]any{"state": "empty", "message": "该品种没有已接入的总库存序列。", "series": nil}
		}
		return map[string]any{"state": "error", "message": "库存读取失败，可稍后重试", "series": nil}
	}
	asOf := nowShanghaiDate()
	args := []any{seriesID, asOf}
	filter := ""
	if rangeValue.Start != nil {
		filter += " AND period_end >= ?::DATE"
		args = append(args, *rangeValue.Start)
	}
	if rangeValue.End != nil {
		filter += " AND period_end <= ?::DATE"
		args = append(args, *rangeValue.End)
	}
	rows, err := olap.QueryContext(ctx, `
		WITH ranked AS (
		  SELECT period_end, value, published_at, revision_no, raw_summary,
		         row_number() OVER (PARTITION BY period_end
		                            ORDER BY published_at DESC, revision_no DESC) AS rn
		    FROM market_factor_observation
		   WHERE series_id = ?
		     AND published_at < ?::DATE + INTERVAL 1 DAY`+filter+`
		)
		SELECT CAST(period_end AS VARCHAR), value, published_at, revision_no, raw_summary
		  FROM ranked WHERE rn = 1 ORDER BY period_end`, args...)
	if err != nil {
		return map[string]any{"state": "error", "message": "库存读取失败，可稍后重试", "series": nil}
	}
	defer rows.Close()
	observations := make([]inventoryObservation, 0)
	for rows.Next() {
		var item inventoryObservation
		var value, published, revision, raw any
		if err := rows.Scan(&item.PeriodEnd, &value, &published, &revision, &raw); err != nil {
			return map[string]any{"state": "error", "message": "库存读取失败，可稍后重试", "series": nil}
		}
		item.Value = asFloat64(value)
		if value == nil {
			continue
		}
		if publishedAt := asShanghaiSecond(published); publishedAt != nil {
			item.PublishedAt = *publishedAt
		}
		item.RevisionNo = asInt64(revision)
		item.Synthetic = rawSummaryBool(raw, "synthetic_initial_published_at")
		observations = append(observations, item)
	}
	if err := rows.Err(); err != nil {
		return map[string]any{"state": "error", "message": "库存读取失败，可稍后重试", "series": nil}
	}
	truncated := len(observations) > rangeValue.Limit
	if truncated {
		observations = observations[len(observations)-rangeValue.Limit:]
	}
	if len(observations) == 0 {
		return map[string]any{"state": "empty", "message": "所选区间没有已发布的库存记录。", "series": nil}
	}
	last := observations[len(observations)-1]
	breaks := inventoryBreaks(observations)
	return map[string]any{
		"state": "ok", "message": nil,
		"series": map[string]any{
			"series_code": seriesCode, "market": nullStringPointer(market),
			"metric_code": metric.String, "frequency": frequency.String, "unit": unit.String,
			"source": source.String, "revision_policy": policy.String,
			"as_of": asOf, "latest_period": last.PeriodEnd, "latest_value": last.Value,
			"latest_published_at": last.PublishedAt, "observations": observations,
			"returned": len(observations), "truncated": truncated, "breaks": breaks,
		},
	}
}

func rawSummaryBool(value any, key string) bool {
	var raw string
	switch typed := value.(type) {
	case string:
		raw = typed
	case []byte:
		raw = string(typed)
	default:
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return false
	}
	result, _ := payload[key].(bool)
	return result
}

func inventoryBreaks(rows []inventoryObservation) []map[string]string {
	if len(rows) < 2 {
		return []map[string]string{}
	}
	deltas := make([]float64, 0, len(rows)-1)
	for index := 1; index < len(rows); index++ {
		from, errFrom := time.Parse("2006-01-02", rows[index-1].PeriodEnd)
		to, errTo := time.Parse("2006-01-02", rows[index].PeriodEnd)
		if errFrom != nil || errTo != nil {
			continue
		}
		deltas = append(deltas, to.Sub(from).Hours()/24)
	}
	if len(deltas) == 0 {
		return []map[string]string{}
	}
	sorted := append([]float64{}, deltas...)
	sort.Float64s(sorted)
	typical := sorted[(len(sorted)-1)/2]
	result := make([]map[string]string, 0)
	for index := 1; index < len(rows); index++ {
		if index-1 >= len(deltas) {
			break
		}
		if deltas[index-1] > typical*1.6 {
			result = append(result, map[string]string{
				"from": rows[index-1].PeriodEnd, "to": rows[index].PeriodEnd,
			})
		}
	}
	return result
}

func liveSnapshotBar(snap datasource.FuturesLiveSnapshot) map[string]any {
	var channel *string
	if strings.TrimSpace(snap.Source) != "" {
		s := snap.Source
		channel = &s
	}
	var fetchedAt *string
	if strings.TrimSpace(snap.AsOf) != "" {
		s := snap.AsOf
		fetchedAt = &s
	}
	return map[string]any{
		"bar_date":        snap.TradeDate,
		"open":            snap.Open,
		"high":            snap.High,
		"low":             snap.Low,
		"close":           snap.LastPrice,
		"volume":          snap.Volume,
		"turnover":        nil,
		"open_interest":   snap.OpenInterest,
		"settlement":      nil,
		"prev_settlement": snap.PrevSettle,
		"adjustment":      nil,
		"channel":         channel,
		"fetched_at":      fetchedAt,
		"is_live":         true,
	}
}

func applyLiveSnapshotToBar(bar map[string]any, snap datasource.FuturesLiveSnapshot) {
	if snap.Open > 0 {
		bar["open"] = snap.Open
	}
	if snap.High > 0 {
		bar["high"] = snap.High
	}
	if snap.Low > 0 {
		bar["low"] = snap.Low
	}
	bar["close"] = snap.LastPrice
	if snap.Volume != nil {
		bar["volume"] = snap.Volume
	}
	if snap.OpenInterest != nil {
		bar["open_interest"] = snap.OpenInterest
	}
	if snap.PrevSettle != nil {
		bar["prev_settlement"] = snap.PrevSettle
	}
	if strings.TrimSpace(snap.Source) != "" {
		s := snap.Source
		bar["channel"] = &s
	}
	if strings.TrimSpace(snap.AsOf) != "" {
		s := snap.AsOf
		bar["fetched_at"] = &s
	}
	bar["is_live"] = true
}

// overlayFuturesDetailBars overlays a live snapshot onto DESC-ordered detail bars without touching storage.
func overlayFuturesDetailBars(bars []map[string]any, snap datasource.FuturesLiveSnapshot, limit int) []map[string]any {
	if snap.TradeDate == "" || snap.LastPrice <= 0 {
		return bars
	}
	if len(bars) > 0 {
		latestDate := asString(bars[0]["bar_date"])
		if latestDate == snap.TradeDate {
			applyLiveSnapshotToBar(bars[0], snap)
			return bars
		}
		if latestDate > snap.TradeDate {
			return bars
		}
	}
	merged := make([]map[string]any, 0, len(bars)+1)
	merged = append(merged, liveSnapshotBar(snap))
	merged = append(merged, bars...)
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// overlayFuturesTabBars overlays a live snapshot onto ASC-ordered tab bars when within the requested date range.
func overlayFuturesTabBars(barsPayload any, snap datasource.FuturesLiveSnapshot, rangeValue futuresRange) {
	if snap.TradeDate == "" || snap.LastPrice <= 0 {
		return
	}
	if rangeValue.Start != nil && snap.TradeDate < *rangeValue.Start {
		return
	}
	if rangeValue.End != nil && snap.TradeDate > *rangeValue.End {
		return
	}
	barsMap, ok := barsPayload.(map[string]any)
	if !ok || barsMap["state"] == "error" {
		return
	}
	items, ok := barsMap["items"].([]map[string]any)
	if !ok {
		return
	}
	if len(items) > 0 {
		lastIdx := len(items) - 1
		latestDate := asString(items[lastIdx]["bar_date"])
		if latestDate == snap.TradeDate {
			applyLiveSnapshotToBar(items[lastIdx], snap)
			return
		}
		if latestDate > snap.TradeDate {
			return
		}
	}
	items = append(items, liveSnapshotBar(snap))
	if rangeValue.Limit > 0 && len(items) > rangeValue.Limit {
		items = items[len(items)-rangeValue.Limit:]
		barsMap["truncated"] = true
	}
	barsMap["items"] = items
	barsMap["returned"] = len(items)
	barsMap["state"] = "ok"
}
