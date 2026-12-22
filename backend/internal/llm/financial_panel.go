package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// FinancialPanel is shared by the scoped sector tool and the read-only research API.
// Every company gets the same period slots, including explicit missing rows.
func FinancialPanel(ctx context.Context, db *sql.DB, scope ToolScope, codes []string) (any, error) {
	return financialPanel(ctx, db, scope, codes, false)
}

// Sector submissions must bind every financial reference to the candidate it supports.
func SectorFinancialPanel(ctx context.Context, db *sql.DB, scope ToolScope, codes []string) (any, error) {
	return financialPanel(ctx, db, scope, codes, true)
}

func financialPanel(ctx context.Context, db *sql.DB, scope ToolScope, codes []string, sector bool) (any, error) {
	day, err := time.Parse(time.DateOnly, scope.TradeDate)
	if err != nil || scope.CutoffAt.IsZero() || len(codes) == 0 || len(codes) > 5 {
		return nil, fmt.Errorf("invalid financial panel scope")
	}
	data := map[string]map[string]map[string]any{}
	latest := ""
	for _, code := range codes {
		if !slices.Contains(scope.AuthorizedCodes, code) || data[code] != nil {
			return nil, fmt.Errorf("invalid financial panel code")
		}
		rows, err := domainRows(ctx, db, `SELECT i.code,i.name,v.report_period::VARCHAR AS report_period,v.as_of_date::VARCHAR AS as_of_date,
    (v.as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AS as_of,v.created_at AS available_at,
    concat('fundamental_snapshot:',v.id) AS ref,v.source,v.revenue,v.net_profit,v.operating_cashflow,v.roe,v.gross_margin,v.debt_ratio,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'parent_holder_net_profit') AS DOUBLE) AS parent_net_profit,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'pay_fixed_assets_etc_cash') AS DOUBLE) AS cash_capex,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'accounts_receivable') AS DOUBLE) AS accounts_receivable,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'inventory') AS DOUBLE) AS inventory,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'contract_liabilities') AS DOUBLE) AS contract_liabilities,
    try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'deducted_parent_profit') AS DOUBLE) AS deducted_parent_profit,
    json_extract_string(try_cast(v.raw_summary AS JSON),'filing_url') AS filing_url,
    json_extract_string(try_cast(v.raw_summary AS JSON),'filing_date') AS filing_date,
    json_extract_string(try_cast(v.raw_summary AS JSON),'profit_updated') AS profit_updated,
    json_extract_string(try_cast(v.raw_summary AS JSON),'balance_url') AS balance_url,
    json_extract_string(try_cast(v.raw_summary AS JSON),'balance_updated') AS balance_updated,
    json_extract(try_cast(v.raw_summary AS JSON),'filing_pages')::VARCHAR AS filing_pages,
    coalesce(json_extract_string(try_cast(v.raw_summary AS JSON),'disclosure_date_basis')='reported' AND
    (epoch_ms(try_cast(json_extract_string(try_cast(v.raw_summary AS JSON),'report_date_ms') AS BIGINT)) + INTERVAL 8 HOUR)::DATE=v.as_of_date,false) AS verified
    FROM fundamental_snapshot v JOIN market_instrument i ON i.id=v.instrument_id
    WHERE i.code=? AND i.kind='stock' AND v.source='hithink' AND v.as_of_date<=?::DATE AND v.report_period<=v.as_of_date
    AND v.created_at BETWEEN (v.as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ?
    AND strftime(v.report_period,'%m-%d') IN ('03-31','06-30','09-30','12-31')
    QUALIFY row_number() OVER(PARTITION BY v.report_period ORDER BY v.as_of_date DESC,v.created_at DESC,v.id DESC)=1
    ORDER BY v.report_period DESC LIMIT 20`, code, scope.TradeDate, scope.CutoffAt)
		if err != nil {
			return nil, err
		}
		data[code] = map[string]map[string]any{}
		for _, r := range rows {
			p := r["report_period"].(string)
			if sector {
				r["ref"] = "fundamental_snapshot:" + code + ":" + strings.TrimPrefix(r["ref"].(string), "fundamental_snapshot:")
			}
			if pages, ok := r["filing_pages"].(string); ok {
				r["filing_pages"] = json.RawMessage(pages)
			}
			for _, k := range []string{"filing_url", "filing_date", "filing_pages"} {
				if r[k] == nil {
					delete(r, k)
				}
			}
			data[code][p] = r
			if p > latest {
				latest = p
			}
		}
	}
	year := day.Year() - 1
	periods := []string{}
	if latest != "" && latest[4:] != "-12-31" {
		last, _ := time.Parse(time.DateOnly, latest)
		periods = append(periods, latest, last.AddDate(-1, 0, 0).Format(time.DateOnly))
	}
	for y := year; y >= year-2; y-- {
		periods = append(periods, fmt.Sprintf("%04d-12-31", y))
	}
	rows := []map[string]any{}
	gaps := []string{}
	refs := []string{}
	for _, p := range periods {
		date, _ := time.Parse(time.DateOnly, p)
		prior := date.AddDate(-1, 0, 0).Format(time.DateOnly)
		for _, code := range codes {
			r := data[code][p]
			key := code + ":" + p + ":"
			if r == nil || r["verified"] != true {
				reason := "NO_QUALIFIED_DATA"
				if r != nil {
					reason = "UNVERIFIED_REPORT_DATE"
				}
				rows = append(rows, map[string]any{"code": code, "report_period": p, "gap": reason})
				gaps = append(gaps, key+reason)
				continue
			}
			r["as_of_precision"] = "date"
			if !slices.Contains(refs, r["ref"].(string)) {
				refs = append(refs, r["ref"].(string))
			}
			prev := data[code][prior]
			if !slices.Contains(periods, prior) || prev["verified"] != true {
				prev = nil
			} else {
				r["prior_ref"] = prev["ref"]
			}
			r["reported_fcf"] = nil
			if capex, ok := r["cash_capex"].(float64); ok {
				if capex < 0 {
					r["cash_capex"] = nil
				} else if ocf, ok := r["operating_cashflow"].(float64); ok {
					r["reported_fcf"] = ocf - capex
				}
			}
			for _, k := range []string{"roe", "gross_margin", "debt_ratio", "cash_capex"} {
				if r[k] == nil {
					gaps = append(gaps, key+k)
				}
			}
			for _, k := range []string{"revenue", "net_profit", "operating_cashflow", "parent_net_profit", "deducted_parent_profit", "accounts_receivable", "inventory", "contract_liabilities"} {
				v, ok := r[k].(float64)
				if !ok {
					gaps = append(gaps, key+k)
					continue
				}
				r[k+"_yoy_pct"] = nil
				if old, ok := prev[k].(float64); ok {
					r[k+"_delta"] = v - old
					if old > 0 {
						r[k+"_yoy_pct"] = (v - old) / old * 100
					} else if v > 0 {
						r[k+"_change"] = "转正"
					} else {
						r[k+"_change"] = "仍非正"
					}
				}
			}
			for _, k := range []string{"accounts_receivable", "inventory", "contract_liabilities"} {
				key := k + "_vs_revenue_pp"
				r[key] = nil
				growth, ok := r[k+"_yoy_pct"].(float64)
				if revenue, valid := r["revenue_yoy_pct"].(float64); ok && valid {
					r[key] = growth - revenue
				}
			}
			r["cash_to_profit"] = nil
			if np, ok := r["net_profit"].(float64); ok && np > 0 {
				if cash, ok := r["operating_cashflow"].(float64); ok {
					r["cash_to_profit"] = cash / np
				}
			}
			addPanelQuarter(r, date, data[code])
			if reason, ok := r["quarter_gap"].(string); ok {
				gaps = append(gaps, key+reason)
			}
			if ref, ok := r["quarter_base_ref"].(string); ok && !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
			rows = append(rows, r)
		}
	}
	payload := map[string]any{"source": "fundamental_snapshot", "trade_date": scope.TradeDate, "cutoff_at": scope.CutoffAt, "rows": rows, "gaps": gaps, "refs": refs, "basis": "元，应收、存货、合同负债为期末余额，利润及现金流为年内累计，quarter_ 为单季（一季度直接取值，其余减同年紧邻上期累计），比例为百分数；ROE=净利润/期末权益，cash_to_profit=经营现金流/正净利润（倍），parent_net_profit 为归母，deducted_parent_profit 为扣非归母，reported_fcf=经营现金流减购建长期资产现金支出。报告日不是首次披露日。仅同期间同口径对照，不保证同行。"}
	payload["comparison_basis"] = "营运余额 _yoy_pct 为期末同比，_vs_revenue_pp 为该同比减累计营收同比（百分点），差值本身不代表异常。"
	result, err := financeEvidence(payload, rows, gaps, "fundamental_snapshot")
	e, ok := result.(EvidenceResult)
	if !ok || err != nil {
		return result, err
	}
	// A late backfill of the preceding quarter may postdate all displayed rows.
	for _, r := range rows {
		if t, ok := r["quarter_base_as_of"].(time.Time); ok && t.After(e.AsOf) {
			e.AsOf = t
		}
		if t, ok := r["quarter_available_at"].(time.Time); ok && t.After(e.AvailableAt) {
			e.AvailableAt = t
		}
	}
	return e, nil
}

func addPanelQuarter(r map[string]any, date time.Time, history map[string]map[string]any) {
	fields := []string{"revenue", "net_profit", "parent_net_profit", "deducted_parent_profit", "operating_cashflow", "cash_capex"}
	for _, k := range fields {
		r["quarter_"+k] = nil
	}
	r["quarter_reported_fcf"] = nil
	var base map[string]any
	available := r["available_at"].(time.Time)
	if date.Month() != time.March {
		// Last day before this quarter; subtracting months from June 30 would yield March 30.
		period := time.Date(date.Year(), date.Month()-2, 0, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
		r["quarter_base_period"] = period
		base = history[period]
		if base == nil || base["verified"] != true || base["source"] != r["source"] {
			r["quarter_gap"] = "NO_VERIFIED_QUARTER_BASE"
			return
		}
		r["quarter_base_ref"] = base["ref"]
		r["quarter_base_as_of"] = base["as_of"]
		r["quarter_base_available_at"] = base["available_at"]
		for _, k := range []string{"filing_url", "filing_date", "filing_pages", "profit_updated"} {
			if base[k] != nil {
				r["quarter_base_"+k] = base[k]
			}
		}
		if t := base["available_at"].(time.Time); t.After(available) {
			available = t
		}
	}
	r["quarter_available_at"] = available
	// A later revision of the base period can change the consolidation perimeter.
	// Do not subtract it from an older annual or interim statement.
	for _, field := range []string{"profit_updated", "as_of_date"} {
		current, _ := r[field].(string)
		previous, _ := base[field].(string)
		if current != "" && previous > current {
			r["quarter_gap"] = "QUARTER_BASE_NEWER_VERSION"
			return
		}
	}
	for _, k := range fields {
		v, ok := r[k].(float64)
		if !ok {
			continue
		}
		if base != nil {
			prev, ok := base[k].(float64)
			if !ok || (k == "cash_capex" && (prev < 0 || prev > v)) {
				r["quarter_gap"] = "INCOMPLETE_QUARTER_INPUT"
				continue
			}
			v -= prev
		}
		r["quarter_"+k] = v
	}
	ocf, hasOCF := r["quarter_operating_cashflow"].(float64)
	capex, hasCapex := r["quarter_cash_capex"].(float64)
	if hasOCF && hasCapex {
		r["quarter_reported_fcf"] = ocf - capex
	}
}
