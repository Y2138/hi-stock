package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// financeRows reads stored snapshots only. as_of_date is a Shanghai calendar
// date, not an exact intraday observation; created_at proves local availability.
func financeRows(ctx context.Context, db *sql.DB, scope ToolScope, cutoff time.Time, allowed func(string) bool, a domainArgs, source string) ([]map[string]any, error) {
	if a.Code != "" {
		if len(a.Codes) != 0 {
			return nil, fmt.Errorf("provide code or codes, not both")
		}
		a.Codes = []string{a.Code}
	}
	if len(a.Codes) == 0 {
		a.Codes = scope.AuthorizedCodes
	}
	if len(a.Codes) == 0 || len(a.Codes) > 20 {
		return nil, fmt.Errorf("provide 1–20 authorized codes")
	}
	for _, code := range a.Codes {
		if !allowed(code) {
			return nil, fmt.Errorf("code outside scope")
		}
	}
	// Bound per-code history, not a global limit that would silently omit codes.
	if a.Limit > 20 {
		return nil, fmt.Errorf("limit outside supported range (1–20)")
	}
	query := `SELECT i.code,i.name,CAST(v.as_of_date AS VARCHAR) AS as_of_date,(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AS as_of,v.created_at AS available_at,v.source,concat('valuation_snapshot:',i.code,':',v.as_of_date) AS ref,v.pe_ttm,v.pb,v.ps_ttm,v.dividend_yield,v.market_cap
 FROM valuation_snapshot v JOIN market_instrument i ON i.id=v.instrument_id WHERE i.code=? AND i.kind='stock' AND v.as_of_date<=?::DATE AND v.created_at<=? AND v.created_at>=(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AND nullif(trim(v.source),'') IS NOT NULL
 QUALIFY row_number() OVER(PARTITION BY v.as_of_date ORDER BY v.created_at DESC,v.id DESC)=1 ORDER BY v.as_of_date DESC,v.created_at DESC,v.id DESC LIMIT ?`
	if source == "fundamental_snapshot" {
		query = `SELECT i.code,i.name,CAST(v.as_of_date AS VARCHAR) AS as_of_date,(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AS as_of,v.created_at AS available_at,v.source,concat('fundamental_snapshot:',i.code,':',v.report_period) AS ref,CAST(v.report_period AS VARCHAR) AS report_period,v.revenue,v.net_profit,v.operating_cashflow,v.roe,v.gross_margin,v.debt_ratio
 FROM fundamental_snapshot v JOIN market_instrument i ON i.id=v.instrument_id WHERE i.code=? AND i.kind='stock' AND v.as_of_date<=?::DATE AND v.report_period<=v.as_of_date AND v.created_at<=? AND v.created_at>=(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AND nullif(trim(v.source),'') IS NOT NULL
 QUALIFY row_number() OVER(PARTITION BY v.report_period ORDER BY v.as_of_date DESC,v.created_at DESC,v.id DESC)=1 ORDER BY v.report_period DESC,v.as_of_date DESC,v.created_at DESC,v.id DESC LIMIT ?`
	}
	out := []map[string]any{}
	for _, code := range a.Codes {
		rows, err := domainRows(ctx, db, query, code, scope.TradeDate, cutoff, a.Limit)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			out = append(out, map[string]any{"code": code, "gap": "NO_QUALIFIED_DATA"})
			continue
		}
		for _, r := range rows {
			r["as_of_precision"] = "date"
		}
		out = append(out, rows...)
	}
	return out, nil
}

func financeEvidence(payload map[string]any, rows []map[string]any, gaps []string, source string) (any, error) {
	var asOf, availableAt time.Time
	for _, row := range rows {
		if row["gap"] != nil {
			continue
		}
		a, okA := row["as_of"].(time.Time)
		b, okB := row["available_at"].(time.Time)
		if !okA || !okB || a.IsZero() || b.IsZero() || b.Before(a) {
			return payload, nil
		}
		if a.After(asOf) {
			asOf = a
		}
		if b.After(availableAt) {
			availableAt = b
		}
	}
	// No source timestamps on missing facts; the hook must reject unproven provenance.
	if asOf.IsZero() {
		return payload, nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	kind := "financial_snapshot"
	if source == "market_fund_daily" {
		kind = "historical_bar"
	} else if source == "valuation_snapshot" {
		kind = source
	}
	return EvidenceResult{Payload: payload, AsOf: asOf, AvailableAt: availableAt, DataKind: kind, Source: source, DataVersion: "sha256:" + evidenceDigest(data), Gaps: gaps}, nil
}
