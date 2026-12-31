package llm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// ToolScope is assigned by the caller, never by model arguments.
type ToolScope struct {
	AccountID       int64
	TradeDate       string
	CutoffAt        time.Time
	AuthorizedCodes []string
}

type domainArgs struct {
	Metric     string   `json:"metric"`
	Series     string   `json:"series"`
	Codes      []string `json:"codes"`
	Code       string   `json:"code"`
	BoardCode  string   `json:"board_code"`
	BoardCodes []string `json:"board_codes"`
	Days       int      `json:"days"`
	Limit      int      `json:"limit"`
	Freq       string   `json:"freq"`
}

func domainRows(ctx context.Context, db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		values := make([]any, len(cols))
		ptr := make([]any, len(cols))
		for i := range values {
			ptr[i] = &values[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = values[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// DomainTools exposes fixed SELECTs only. All facts are bounded by the caller's frozen cutoff.
func DomainTools(store *storage.Store, scope ToolScope) []RegisteredTool {
	if scope.CutoffAt.IsZero() {
		scope.CutoffAt = time.Now()
	}
	china := time.FixedZone("CST", 8*3600)
	if scope.TradeDate == "" {
		scope.TradeDate = scope.CutoffAt.In(china).Format(time.DateOnly)
	}
	scope.AuthorizedCodes = slices.Clone(scope.AuthorizedCodes)
	cutoff := scope.CutoffAt
	if day, err := time.ParseInLocation(time.DateOnly, scope.TradeDate, china); err == nil && cutoff.After(day.AddDate(0, 0, 1)) {
		cutoff = day.AddDate(0, 0, 1).Add(-time.Nanosecond)
	}
	date := scope.TradeDate
	allowed := func(code string) bool {
		return code != "" && (len(scope.AuthorizedCodes) == 0 || slices.Contains(scope.AuthorizedCodes, code))
	}
	olap := store.OLAP.DB
	oltp := store.OLTP.Reader
	str := map[string]any{"type": "string"}
	num := map[string]any{"type": "integer", "minimum": 1, "maximum": 250}
	codes := map[string]any{"type": "array", "items": str, "maxItems": 20}
	tools := []RegisteredTool{}
	add := func(name, desc, source string, props map[string]any, required []string, fn func(context.Context, domainArgs) ([]map[string]any, error)) {
		if props == nil {
			props = map[string]any{}
		}
		nativeSource := name != "get_market_bars" && name != "read_postclose_messages" && name != "read_portfolio_positions"
		tools = append(tools, RegisteredTool{Version: name + "@v1", NativeSource: nativeSource, Spec: ToolSpec{Name: name, Description: desc, Parameters: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a domainArgs
			d := json.NewDecoder(strings.NewReader(string(raw)))
			d.DisallowUnknownFields()
			if err := d.Decode(&a); err != nil {
				return nil, err
			}
			if _, err := time.Parse(time.DateOnly, date); err != nil {
				return nil, fmt.Errorf("invalid scoped trade date")
			}
			if a.Limit < 0 || a.Limit > 250 || a.Days < 0 || a.Days > 250 {
				return nil, fmt.Errorf("limit outside supported range")
			}
			if a.Limit == 0 {
				a.Limit = 20
			}
			if a.Days == 0 {
				a.Days = 30
			}
			rows, err := fn(ctx, a)
			if err != nil {
				return nil, err
			}
			gaps := []string{}
			if len(rows) == 0 {
				gaps = append(gaps, "NO_QUALIFIED_DATA")
			}
			for _, row := range rows {
				if gap, ok := row["gap"].(string); ok {
					gaps = append(gaps, gap)
				}
			}
			payload := map[string]any{"source": source, "trade_date": date, "cutoff_at": cutoff, "rows": rows, "gaps": gaps}
			if source == "fundamental_snapshot" || source == "valuation_snapshot" || source == "market_fund_daily" {
				return financeEvidence(payload, rows, gaps, source)
			}
			if source != "market_bar" {
				return payload, nil
			}
			var asOf, availableAt time.Time
			for _, row := range rows {
				if row["gap"] != nil {
					continue
				}
				barTime, ok1 := row["bar_time"].(time.Time)
				fetchedAt, ok2 := row["fetched_at"].(time.Time)
				if !ok1 || !ok2 || barTime.IsZero() || fetchedAt.IsZero() || fetchedAt.Before(barTime) {
					return payload, nil
				}
				if barTime.After(asOf) {
					asOf = barTime
				}
				if fetchedAt.After(availableAt) {
					availableAt = fetchedAt
				}
			}
			if asOf.IsZero() {
				return payload, nil
			}
			data, err := json.Marshal(rows)
			if err != nil {
				return nil, err
			}
			return EvidenceResult{Payload: payload, AsOf: asOf, AvailableAt: availableAt, DataKind: "historical_bar", Source: source, DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Gaps: gaps}, nil
		}})
	}
	for _, spec := range []struct{ name, source, desc string }{
		{"read_financials", "fundamental_snapshot", "Read stored financial snapshots by report period and disclosure date; only locally available by cutoff."},
		{"read_valuation", "valuation_snapshot", "Read stored date-precision valuation snapshots, not live quotes; only locally available by cutoff."},
	} {
		add(spec.name, spec.desc, spec.source, map[string]any{"codes": codes, "code": str, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20}}, nil, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
			return financeRows(ctx, olap, scope, cutoff, allowed, a, spec.source)
		})
	}
	readBars := func(ctx context.Context, a domainArgs, freq string, targetOnly bool) ([]map[string]any, error) {
		if len(a.Codes) == 0 && a.Code != "" {
			a.Codes = []string{a.Code}
		}
		if len(a.Codes) == 0 {
			a.Codes = scope.AuthorizedCodes
		}
		if len(a.Codes) == 0 || len(a.Codes) > 20 {
			return nil, fmt.Errorf("provide 1–20 authorized codes")
		}
		out := []map[string]any{}
		for _, code := range a.Codes {
			if !allowed(code) {
				return nil, fmt.Errorf("code outside scope")
			}
			op := "<="
			if targetOnly {
				op = "="
			}
			rows, err := domainRows(ctx, olap, `SELECT i.code,i.name,b.freq,CAST(b.bar_date AS VARCHAR) AS bar_date,b.bar_time,b.open,b.high,b.low,b.close,b.volume,b.turnover,b.prev_close,b.fetched_at,concat('bar:',i.code,':',b.freq,':',b.bar_time) AS ref FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.freq=? AND b.bar_date `+op+` ?::DATE AND b.fetched_at<=? AND b.bar_time<=? ORDER BY b.bar_date DESC,b.bar_time DESC LIMIT ?`, code, freq, date, cutoff, cutoff, a.Days)
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				out = append(out, map[string]any{"code": code, "gap": "NO_QUALIFIED_DATA"})
			} else {
				out = append(out, rows...)
			}
		}
		return out, nil
	}
	barProps := map[string]any{"codes": codes, "days": num}
	for _, name := range []string{"read_index_daily_bars", "read_index_history", "read_instrument_bars", "read_market_bars", "get_market_bars"} {
		props := barProps
		if name == "get_market_bars" {
			props = map[string]any{"code": str, "limit": num}
		}
		if name == "read_market_bars" {
			props = map[string]any{"codes": codes, "days": num, "freq": str, "board_code": str}
		}
		add(name, "Read scoped local price/volume history; missing bars remain gaps.", "market_bar", props, nil, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
			freq := a.Freq
			if freq == "" {
				freq = "day"
			}
			if freq != "day" && freq != "30m" && freq != "60m" {
				return nil, fmt.Errorf("unsupported frequency")
			}
			if name == "get_market_bars" {
				a.Days = a.Limit
			}
			return readBars(ctx, a, freq, false)
		})
	}
	add("read_index_intraday", "Read target-day 30m bars, falling back per code to 60m.", "market_bar", map[string]any{"codes": codes}, nil, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
		out := []map[string]any{}
		targets := a.Codes
		if len(targets) == 0 {
			targets = scope.AuthorizedCodes
		}
		if len(targets) == 0 {
			targets = []string{"000001.SH", "399001.SZ", "399006.SZ", "000300.SH", "000688.SH"}
		}
		for _, code := range targets {
			a.Codes = []string{code}
			r, err := readBars(ctx, a, "30m", true)
			if err != nil {
				return nil, err
			}
			if len(r) == 1 && r[0]["gap"] != nil {
				r, err = readBars(ctx, a, "60m", true)
				if err != nil {
					return nil, err
				}
			}
			out = append(out, r...)
		}
		return out, nil
	})
	add("read_market_breadth", "Read comparable A-share daily samples; no missing sample counted flat.", "market_bar", nil, nil, func(ctx context.Context, _ domainArgs) ([]map[string]any, error) {
		return MarketBreadth(ctx, olap, date, cutoff)
	})
	add("read_market_funds", "读取交易所融资余额、北向总成交额、ETF 期末份额及距上一观测值的变化。缺口保留。北向净买入和 ETF 申购及赎回拆分无可用字段。metric 支持 margin_balance、northbound_turnover、etf_shares。series 可填 SH、SZ 或 ETF 代码。", "market_fund_daily", map[string]any{"metric": str, "series": str, "limit": num}, nil, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
		if a.Series != "" && a.Series != "SH" && a.Series != "SZ" && !allowed(a.Series) {
			return nil, fmt.Errorf("series outside scope")
		}
		return ReadMarketFunds(ctx, store, date, cutoff, a.Metric, a.Series, min(a.Limit, 60))
	})
	boardQuery := `SELECT i.code,i.name,i.kind,b.close,b.prev_close,100*(b.close/nullif(b.prev_close,0)-1) AS ret_1d,b.turnover,b.bar_time,b.fetched_at,concat('sector:',i.code,':',b.bar_date) AS ref FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.kind IN ('industry','concept','board') AND b.freq='day' AND b.bar_date=?::DATE AND b.fetched_at<=? AND b.bar_time<=?`
	for _, name := range []string{"read_sector_digest", "read_sector_boards", "read_sector_rows", "read_sector_detail"} {
		add(name, "Read target-day quoted sector rows, not a complete universe.", "market_bar", map[string]any{"board_codes": codes, "limit": num}, nil, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
			if len(a.BoardCodes) > 20 {
				return nil, fmt.Errorf("too many boards")
			}
			if len(a.BoardCodes) == 0 {
				a.BoardCodes = scope.AuthorizedCodes
			}
			if len(a.BoardCodes) == 0 {
				return domainRows(ctx, olap, boardQuery+` ORDER BY ret_1d DESC NULLS LAST,i.code LIMIT ?`, date, cutoff, cutoff, a.Limit)
			}
			out := []map[string]any{}
			for _, code := range a.BoardCodes {
				if !allowed(code) {
					return nil, fmt.Errorf("board outside scope")
				}
				r, err := domainRows(ctx, olap, boardQuery+` AND i.code=? ORDER BY b.fetched_at DESC LIMIT 1`, date, cutoff, cutoff, code)
				if err != nil {
					return nil, err
				}
				out = append(out, r...)
			}
			return out, nil
		})
	}
	for _, name := range []string{"read_board_members", "read_sector_members"} {
		add(name, "Read board membership effective on target date and available by cutoff.", "market_board_membership", map[string]any{"board_code": str, "limit": num}, []string{"board_code"}, func(ctx context.Context, a domainArgs) ([]map[string]any, error) {
			if !allowed(a.BoardCode) {
				return nil, fmt.Errorf("board outside scope")
			}
			return domainRows(ctx, olap, `SELECT i.code,i.name,m.effective_from,m.effective_to,concat('member:',board.code,':',i.code,':',m.effective_from) AS ref FROM market_board_membership m JOIN market_instrument board ON board.id=m.board_instrument_id JOIN market_instrument i ON i.id=m.member_instrument_id WHERE board.code=? AND m.effective_from<=?::DATE AND (m.effective_to IS NULL OR m.effective_to>?::DATE) AND m.created_at<=? ORDER BY i.code LIMIT ?`, a.BoardCode, date, date, cutoff, a.Limit)
		})
	}
	add("read_postclose_messages", "Read recorded news published and fetched by cutoff; no external fetch.", "market_news_item", nil, nil, func(ctx context.Context, _ domainArgs) ([]map[string]any, error) {
		return domainRows(ctx, oltp, `SELECT n.id,n.title,n.summary,n.source_name,n.source_url,n.published_at,n.fetched_at,'news:'||n.id AS ref FROM market_news_item n JOIN market_news_snapshot s ON s.id=n.snapshot_id WHERE s.target_date=? AND julianday(n.published_at)<=julianday(?) AND julianday(n.fetched_at)<=julianday(?) AND julianday(s.captured_at)<=julianday(?) ORDER BY julianday(n.published_at) DESC,n.id LIMIT 50`, date, cutoff.Format(time.RFC3339Nano), cutoff.Format(time.RFC3339Nano), cutoff.Format(time.RFC3339Nano))
	})
	if scope.AccountID > 0 {
		add("read_portfolio_positions", "Read current recorded positions of the authorized account only; not historical reconstruction.", "portfolio_position", nil, nil, func(ctx context.Context, _ domainArgs) ([]map[string]any, error) {
			return domainRows(ctx, oltp, `SELECT i.code,i.name,p.quantity,p.cost_price,p.opened_at,p.updated_at FROM portfolio_position p JOIN market_instrument i ON i.id=p.instrument_id WHERE p.account_id=? AND julianday(p.updated_at)<=julianday(?) ORDER BY i.code LIMIT 250`, scope.AccountID, cutoff.Format(time.RFC3339Nano))
		})
	}
	return tools
}

// MarketBreadth counts comparable observations published by the frozen cutoff.
func MarketBreadth(ctx context.Context, db *sql.DB, date string, cutoff time.Time) ([]map[string]any, error) {
	return domainRows(ctx, db, `WITH params AS (SELECT ?::DATE AS day, ?::TIMESTAMPTZ AS cutoff),
	prior AS (SELECT max(t.trade_date) AS day FROM market_trading_day t,params p WHERE t.is_open AND t.trade_date<p.day AND t.fetched_at<=p.cutoff),
	bars AS (SELECT b.instrument_id,b.bar_date,b.adjustment,b.close,b.prev_close,b.bar_time,b.fetched_at
	FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id CROSS JOIN params p CROSS JOIN prior
	WHERE i.kind='stock' AND b.freq='day' AND b.bar_date IN (p.day,prior.day) AND b.fetched_at<=p.cutoff AND b.bar_time<=p.cutoff
	QUALIFY row_number() OVER(PARTITION BY b.instrument_id,b.bar_date ORDER BY b.fetched_at DESC,b.bar_time DESC)=1),
	q AS (SELECT b.close,coalesce(CASE WHEN b.prev_close>0 THEN b.prev_close END,old.close) AS prev_close,b.bar_time,
	CASE WHEN b.prev_close>0 THEN b.fetched_at ELSE greatest(b.fetched_at,old.fetched_at) END AS fetched_at
	FROM bars b CROSS JOIN params p CROSS JOIN prior LEFT JOIN bars old ON old.instrument_id=b.instrument_id AND old.bar_date=prior.day AND old.adjustment IS NOT DISTINCT FROM b.adjustment WHERE b.bar_date=p.day)
	SELECT max(bar_time) AS bar_time,max(fetched_at) AS fetched_at,count(*) AS covered, count(*) FILTER(WHERE prev_close>0 AND close>0) AS comparable,count(*) FILTER(WHERE prev_close>0 AND close>prev_close) AS rising,count(*) FILTER(WHERE prev_close>0 AND close>0 AND close<prev_close) AS falling,count(*) FILTER(WHERE prev_close>0 AND close=prev_close) AS unchanged FROM q`, date, cutoff)
}
