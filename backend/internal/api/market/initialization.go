package market

import "net/http"

// Only init receipts advance the checkpoint. A targeted repair must never skip a range.
func (a *API) initCursor(r *http.Request) (string, error) {
	var after string
	err := a.store.OLTP.Reader.QueryRowContext(r.Context(), `SELECT coalesce(max(json_extract(scope,'$.next_after')),'') FROM market_fetch_run WHERE channel='hithink+eastmoney' AND json_valid(scope) AND json_extract(scope,'$.pipeline')='financial_init'`).Scan(&after)
	return after, err
}

func (a *API) initialization(r *http.Request) (any, error) {
	ctx := r.Context()
	after, err := a.initCursor(r)
	if err != nil {
		return nil, err
	}
	var key, registered bool
	var notices, partial int
	err = a.store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_setting WHERE singleton=1 AND trim(hithink_api_key)<>''),EXISTS(SELECT 1 FROM job_definition WHERE code='data_market_catalog'),(SELECT count(*) FROM company_disclosure),(SELECT count(*) FROM market_fetch_run WHERE channel='hithink+eastmoney' AND json_valid(scope) AND json_extract(scope,'$.pipeline')='financial_init' AND json_extract(scope,'$.status')<>'success')`).Scan(&key, &registered, &notices, &partial)
	if err != nil {
		return nil, err
	}
	var active, remaining, complete, boards int
	var calendar, latest string
	err = a.store.OLAP.DB.QueryRowContext(ctx, `WITH stocks AS (SELECT id,code FROM market_instrument WHERE kind='stock' AND lifecycle_status='active'),
 history AS (SELECT instrument_id,count(distinct report_period) n FROM fundamental_snapshot WHERE source='hithink' AND report_period<=as_of_date AND created_at IS NOT NULL AND json_extract_string(try_cast(raw_summary AS JSON),'disclosure_date_basis')='reported' AND json_extract_string(try_cast(raw_summary AS JSON),'deducted_parent_profit') IS NOT NULL GROUP BY instrument_id)
 SELECT count(*),count(*) FILTER(WHERE code>?),count(*) FILTER(WHERE n>=16),
 (SELECT coalesce(max(trade_date)::VARCHAR,'') FROM market_trading_day WHERE is_open),
 (SELECT coalesce(max(bar_date)::VARCHAR,'') FROM market_bar WHERE freq='day'),
 (SELECT count(distinct board_instrument_id) FROM market_board_membership)
 FROM stocks LEFT JOIN history h ON h.instrument_id=stocks.id`, after).Scan(&active, &remaining, &complete, &calendar, &latest, &boards)
	if err != nil {
		return nil, err
	}
	next := "history_scanned"
	switch {
	case !key:
		next = "configure_hithink"
	case !registered:
		next = "register_tasks"
	case active == 0 || calendar == "":
		next = "sync_catalog"
	case remaining > 0:
		next = "initialize_financials"
	}
	return map[string]any{"next": next, "hithink_configured": key, "catalog_registered": registered, "active_stocks": active, "calendar_last_open": calendar, "last_daily_bar": latest, "boards_with_members": boards, "disclosures": notices, "history_after": after, "remaining_to_scan": remaining, "stocks_with_16_periods": complete, "init_runs_with_gaps": partial}, nil
}
