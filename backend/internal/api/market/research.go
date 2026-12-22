package market

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
)

const researchInstruction = "只读目标日及此前已有数据；各证据日期独立，财报按数据截至的报告日和报告期双重过滤，估值不得晚于目标日。fundamental_periods[].as_of_date 是数据截至的报告日，即最近一份包含该报告期的财报日期，不是首次披露日（仅最新一期等于实际披露日），不得表述为披露日。画像只在 profile_status=ready 时可作行情截止日的正式阶段；缺失不补零。fundamental为保留的兼容字段（最新一期），仅fundamental_disclosure_verified=true时可作已核实报告日证据；多期财务只收录带真实报告日凭据的记录；累计同比用去年同期绝对值作分母，缺少同期或零基数返回null。估值分位只基于本地正值历史（经验分布<=当前值占比），每项少于60条返回null；不是全历史市场分位。行情与财务缺数需经服务同步，不用联网数字补齐。"

const asOfDateBasis = "数据截至的报告日=最近一份包含该报告期的财报日期，不是首次披露日（仅最新一期等于实际披露日）；引用时写“数据截至该日的财报”，不写“该日披露”"

type researchQuote struct {
	Code      string   `json:"code"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Freq      string   `json:"freq"`
	BarDate   *string  `json:"bar_date"`
	BarTime   *string  `json:"bar_time"`
	Open      *float64 `json:"open"`
	High      *float64 `json:"high"`
	Low       *float64 `json:"low"`
	Close     *float64 `json:"close"`
	PrevClose *float64 `json:"prev_close"`
	Volume    *float64 `json:"volume"`
	ChangePct *float64 `json:"change_pct"`
	Channel   *string  `json:"channel"`
	FetchedAt *string  `json:"fetched_at"`
}

type fundamentalRecord struct {
	ReportPeriod      *string  `json:"report_period"`
	AsOfDate          *string  `json:"as_of_date"`
	Revenue           *float64 `json:"revenue"`
	NetProfit         *float64 `json:"net_profit"`
	OperatingCashflow *float64 `json:"operating_cashflow"`
	ROE               *float64 `json:"roe"`
	GrossMargin       *float64 `json:"gross_margin"`
	DebtRatio         *float64 `json:"debt_ratio"`
	Source            *string  `json:"source"`
	RawSummary        string   `json:"-"`
}

type valuationRecord struct {
	AsOfDate      *string  `json:"as_of_date"`
	PETTM         *float64 `json:"pe_ttm"`
	PB            *float64 `json:"pb"`
	PSTTM         *float64 `json:"ps_ttm"`
	DividendYield *float64 `json:"dividend_yield"`
	MarketCap     *float64 `json:"market_cap"`
	Source        *string  `json:"source"`
}

type valuationHistoryRow struct {
	AsOfDate string   `json:"as_of_date"`
	PETTM    *float64 `json:"pe_ttm"`
	PB       *float64 `json:"pb"`
	Source   *string  `json:"source"`
}

type fundamentalPeriodRow struct {
	ReportPeriod      string   `json:"report_period"`
	AsOfDate          string   `json:"as_of_date"`
	Revenue           *float64 `json:"revenue"`
	NetProfit         *float64 `json:"net_profit"`
	OperatingCashflow *float64 `json:"operating_cashflow"`
	ROE               *float64 `json:"roe"`
	GrossMargin       *float64 `json:"gross_margin"`
	DebtRatio         *float64 `json:"debt_ratio"`
	Source            *string  `json:"source"`
	RevenueYoYPct     *float64 `json:"revenue_yoy_pct"`
	NetProfitYoYPct   *float64 `json:"net_profit_yoy_pct"`
	CashflowYoYPct    *float64 `json:"operating_cashflow_yoy_pct"`
	YoYBasis          string   `json:"yoy_basis"`
	AsOfDateBasis     string   `json:"as_of_date_basis"`
}

type valuationPercentile struct {
	SampleCount int      `json:"sample_count"`
	Value       *float64 `json:"value"`
	Percentile  *float64 `json:"percentile"`
}

type missingResearchItem struct {
	Code   string   `json:"code"`
	Status string   `json:"status"`
	Gaps   []string `json:"gaps"`
}

func (a *API) marketResearch(r *http.Request) (any, error) {
	q := queryMap(r)
	rawCodes := strings.TrimSpace(firstQuery(q, "codes"))
	codes := make([]string, 0)
	seen := map[string]bool{}
	for _, raw := range strings.Split(rawCodes, ",") {
		code := strings.ToUpper(strings.TrimSpace(raw))
		if code == "" {
			continue
		}
		if !isResearchCode(code) || seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code)
	}
	rawParts := strings.Split(rawCodes, ",")
	validRaw := strings.TrimSpace(rawCodes) != ""
	for _, raw := range rawParts {
		code := strings.ToUpper(strings.TrimSpace(raw))
		if code != "" && !isResearchCode(code) {
			validRaw = false
		}
	}
	if !validRaw || len(codes) == 0 || len(codes) > 50 {
		return nil, httpserver.BadRequest("codes 必须为1–50个完整A股代码")
	}
	dateRaw := strings.TrimSpace(firstQuery(q, "date"))
	if dateRaw == "" {
		return nil, httpserver.BadRequest("缺少 date（YYYY-MM-DD）")
	}
	asOf, err := parseDate(dateRaw, "date", true)
	if err != nil {
		return nil, err
	}

	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	olap, err := a.olap()
	if err != nil {
		return nil, err
	}
	if firstQuery(q, "view") == "financial_panel" {
		if len(codes) > 5 {
			return nil, httpserver.BadRequest("财务对照最多5只股票")
		}
		day, _ := time.ParseInLocation(time.DateOnly, asOf, shanghaiLocation)
		cutoff := day.AddDate(0, 0, 1).Add(-time.Nanosecond)
		if now := time.Now(); now.Before(cutoff) {
			cutoff = now
		}
		result, err := llm.FinancialPanel(r.Context(), olap, llm.ToolScope{TradeDate: asOf, CutoffAt: cutoff, AuthorizedCodes: codes}, codes)
		if ev, ok := result.(llm.EvidenceResult); ok {
			return ev.Payload, err
		}
		return result, err
	}
	items := make([]any, 0, len(codes))
	for _, code := range codes {
		instrument, err := a.findInstrument(r.Context(), sqlite, code)
		if err != nil {
			return nil, err
		}
		if instrument == nil {
			items = append(items, missingResearchItem{
				Code: code, Status: "missing",
				Gaps: []string{"本地无此标的；先用扶摇 ticker_search 消歧"},
			})
			continue
		}
		item, err := a.researchOne(r.Context(), sqlite, olap, instrument, asOf)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return map[string]any{
		"source":               "DuckDB+SQLite",
		"data_source":          "stored",
		"as_of":                asOf,
		"writes_business_data": false,
		"instruction":          researchInstruction,
		"items":                items,
	}, nil
}

func isResearchCode(code string) bool {
	if len(code) != 9 || code[6:] != ".SH" && code[6:] != ".SZ" && code[6:] != ".BJ" {
		return false
	}
	return digitsOnly(code[:6])
}

func (a *API) researchOne(
	ctx context.Context,
	sqlite, olap *sql.DB,
	instrument *instrumentRow,
	asOf string,
) (any, error) {
	quote, err := a.researchQuote(ctx, olap, instrument, asOf)
	if err != nil {
		return nil, err
	}

	cacheProfile, cacheAsOf, err := a.researchCachedProfile(ctx, olap, instrument.ID, asOf)
	if err != nil {
		return nil, err
	}
	computedProfile, err := a.researchComputedProfile(ctx, olap, instrument, asOf)
	if err != nil {
		return nil, err
	}
	profile := computedProfile
	profileSourceDate := ""
	if quote != nil && quote.BarDate != nil {
		profileSourceDate = *quote.BarDate
	}
	if cacheProfile != nil && cacheProfile.Stage != nil &&
		profileSourceDate != "" && cacheAsOf == profileSourceDate {
		profile = cacheProfile
	}
	if profile != nil && profile.Stage == nil {
		profile = nil
	}
	profileStatus := "missing"
	if profile != nil {
		switch {
		case profileSourceDate == "":
			profileStatus = "stale"
		case cacheProfile != nil && cacheProfile.Stage != nil && cacheAsOf == profileSourceDate:
			profileStatus = "ready"
		default:
			profileStatus = "ready"
		}
	}

	fundamental, err := a.researchLatestFundamental(ctx, olap, instrument.ID, asOf)
	if err != nil {
		return nil, err
	}
	valuation, err := a.researchLatestValuation(ctx, olap, instrument.ID, asOf)
	if err != nil {
		return nil, err
	}
	verifiedPeriods, err := a.researchFundamentalHistory(ctx, olap, instrument.ID, asOf)
	if err != nil {
		return nil, err
	}
	valuationRows, err := a.researchValuationHistory(ctx, olap, instrument.ID, asOf)
	if err != nil {
		return nil, err
	}

	gaps := make([]string, 0, 4)
	if quote == nil || quote.BarDate == nil {
		gaps = append(gaps, "缺少日线")
	}
	if profileStatus != "ready" {
		label := "缺失或不可信"
		if profileStatus == "stale" {
			label = "待重算"
		}
		gaps = append(gaps, "正式股性画像"+label)
	}
	if fundamental == nil {
		gaps = append(gaps, "缺少财报")
	}
	if valuation == nil {
		gaps = append(gaps, "缺少估值")
	}

	periods := buildFundamentalPeriods(verifiedPeriods)
	disclosureVerified := false
	if fundamental != nil && fundamental.ReportPeriod != nil && fundamental.AsOfDate != nil {
		for _, period := range verifiedPeriods {
			if period.ReportPeriod != nil && period.AsOfDate != nil &&
				*period.ReportPeriod == *fundamental.ReportPeriod &&
				*period.AsOfDate == *fundamental.AsOfDate {
				disclosureVerified = true
				break
			}
		}
	}
	historyGaps := []string{}
	if len(verifiedPeriods) < 8 {
		historyGaps = []string{"带真实报告日凭据的财务不足8期，累计同比可能缺少同期"}
	}
	historyObservations := make([]valuationHistoryRow, 0, len(valuationRows))
	for _, row := range valuationRows {
		if row.AsOfDate == "" {
			continue
		}
		historyObservations = append(historyObservations, row)
	}
	valuationHistory := map[string]any{
		"observations":     historyObservations,
		"pe_ttm":           percentileOf(historyObservations, "pe_ttm"),
		"pb":               percentileOf(historyObservations, "pb"),
		"percentile_basis": "本地截至目标日正值样本中<=当前值的占比；不足60条或当前非正值不出分位",
	}
	status := "partial"
	if len(gaps) == 0 {
		status = "ready"
	}
	return map[string]any{
		"code":                            instrument.Code,
		"status":                          status,
		"gaps":                            gaps,
		"quote":                           quote,
		"profile_status":                  profileStatus,
		"profile":                         profile,
		"fundamental":                     fundamental,
		"valuation":                       valuation,
		"fundamental_disclosure_verified": disclosureVerified,
		"fundamental_periods":             periods,
		"fundamental_history_gaps":        historyGaps,
		"valuation_history":               valuationHistory,
	}, nil
}

func (a *API) researchQuote(
	ctx context.Context,
	db *sql.DB,
	instrument *instrumentRow,
	asOf string,
) (*researchQuote, error) {
	freq := "day"
	if instrument.Kind == "futures" {
		freq = "futures_day"
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(bar_date AS VARCHAR), bar_time, open, high, low, close, volume, channel, fetched_at
		  FROM market_bar
		 WHERE instrument_id = ? AND freq = ? AND bar_date <= ?::DATE
		 ORDER BY bar_date DESC, bar_time DESC LIMIT 2`,
		instrument.ID, freq, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type storedQuote struct {
		barDate   string
		barTime   *string
		open      *float64
		high      *float64
		low       *float64
		close     *float64
		volume    *float64
		channel   *string
		fetchedAt *string
	}
	values := make([]storedQuote, 0, 2)
	for rows.Next() {
		var item storedQuote
		var barTime, open, high, low, closeValue, volume, channel, fetchedAt any
		if err := rows.Scan(
			&item.barDate, &barTime, &open, &high, &low, &closeValue, &volume, &channel, &fetchedAt,
		); err != nil {
			return nil, err
		}
		item.barTime = asISOTime(barTime)
		item.open = asFloatPtr(open)
		item.high = asFloatPtr(high)
		item.low = asFloatPtr(low)
		item.close = asFloatPtr(closeValue)
		item.volume = asFloatPtr(volume)
		item.channel = asStringPtr(channel)
		item.fetchedAt = asISOTime(fetchedAt)
		values = append(values, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, nil
	}
	latest := values[0]
	var prevClose *float64
	if len(values) > 1 {
		prevClose = values[1].close
	}
	changePct := (*float64)(nil)
	if latest.close != nil && prevClose != nil && *prevClose > 0 {
		value := (*latest.close / *prevClose - 1) * 100
		changePct = &value
	}
	return &researchQuote{
		Code: instrument.Code, Name: instrument.Name, Kind: instrument.Kind, Freq: freq,
		BarDate: &latest.barDate, BarTime: latest.barTime,
		Open: latest.open, High: latest.high, Low: latest.low, Close: latest.close,
		PrevClose: prevClose, Volume: latest.volume, ChangePct: changePct,
		Channel: latest.channel, FetchedAt: latest.fetchedAt,
	}, nil
}

func (a *API) researchCachedProfile(
	ctx context.Context,
	db *sql.DB,
	instrumentID, asOf string,
) (*indicators.StockCharacterProfile, string, error) {
	row := db.QueryRowContext(ctx, `
		SELECT CAST(as_of_date AS VARCHAR), profile_json
		  FROM market_stock_character_latest
		 WHERE instrument_id = ? AND as_of_date <= ?::DATE
		 ORDER BY as_of_date DESC LIMIT 1`, instrumentID, asOf)
	var asOfDate string
	var profileJSON sql.NullString
	if err := row.Scan(&asOfDate, &profileJSON); err != nil {
		if err == sql.ErrNoRows {
			return nil, "", nil
		}
		return nil, "", err
	}
	if !profileJSON.Valid || strings.TrimSpace(profileJSON.String) == "" {
		return nil, asOfDate, nil
	}
	var profile indicators.StockCharacterProfile
	if err := json.Unmarshal([]byte(profileJSON.String), &profile); err != nil {
		return nil, asOfDate, nil
	}
	return &profile, asOfDate, nil
}

func (a *API) researchComputedProfile(
	ctx context.Context,
	db *sql.DB,
	instrument *instrumentRow,
	asOf string,
) (*indicators.StockCharacterProfile, error) {
	if instrument.Kind != "stock" && instrument.Kind != "etf" {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(bar_date AS VARCHAR), bar_time, open, high, low, close, volume, adjustment
		  FROM market_bar
		 WHERE instrument_id = ? AND freq = 'day' AND bar_date <= ?::DATE
		 ORDER BY bar_date DESC, bar_time DESC LIMIT 252`,
		instrument.ID, asOf)
	if err != nil {
		return nil, err
	}
	inputs := make([]indicators.BarInput, 0, 252)
	for rows.Next() {
		var barDate string
		var barTime, open, high, low, closeValue, volume, adjustment any
		if err := rows.Scan(&barDate, &barTime, &open, &high, &low, &closeValue, &volume, &adjustment); err != nil {
			_ = rows.Close()
			return nil, err
		}
		barTimeString := ""
		if value := asISOTime(barTime); value != nil {
			barTimeString = *value
		}
		inputs = append(inputs, indicators.BarInput{
			BarDate: barDate, BarTime: barTimeString,
			Open: asFloat64(open), High: asFloat64(high), Low: asFloat64(low), Close: asFloat64(closeValue),
			Volume: asFloatPtr(volume), Adjustment: asString(adjustment), Kind: instrument.Kind,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(inputs) == 0 {
		return nil, nil
	}
	for left, right := 0, len(inputs)-1; left < right; left, right = left+1, right-1 {
		inputs[left], inputs[right] = inputs[right], inputs[left]
	}
	result, err := indicators.ComputeSeries(inputs, "day", true)
	if err != nil {
		return nil, err
	}
	return result.Profile, nil
}

func (a *API) researchLatestFundamental(
	ctx context.Context,
	db *sql.DB,
	instrumentID, asOf string,
) (*fundamentalRecord, error) {
	row := db.QueryRowContext(ctx, `
		SELECT CAST(report_period AS VARCHAR), CAST(as_of_date AS VARCHAR), revenue, net_profit,
		       operating_cashflow, roe, gross_margin, debt_ratio, source, raw_summary
		  FROM fundamental_snapshot
		 WHERE instrument_id = ? AND as_of_date <= ?::DATE
		   AND (report_period IS NULL OR report_period <= ?::DATE)
		 ORDER BY as_of_date DESC, report_period DESC NULLS LAST, id DESC LIMIT 1`,
		instrumentID, asOf, asOf)
	var item fundamentalRecord
	var reportPeriod, asOfDate, source, raw sql.NullString
	var revenueF, netProfitF, cashflowF, roeF, grossF, debtF sql.NullFloat64
	err := row.Scan(&reportPeriod, &asOfDate, &revenueF, &netProfitF, &cashflowF, &roeF, &grossF, &debtF, &source, &raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.ReportPeriod = nullStringPointer(reportPeriod)
	item.AsOfDate = nullStringPointer(asOfDate)
	item.Revenue = nullFloatPointer(revenueF)
	item.NetProfit = nullFloatPointer(netProfitF)
	item.OperatingCashflow = nullFloatPointer(cashflowF)
	item.ROE = nullFloatPointer(roeF)
	item.GrossMargin = nullFloatPointer(grossF)
	item.DebtRatio = nullFloatPointer(debtF)
	item.Source = nullStringPointer(source)
	if raw.Valid {
		item.RawSummary = raw.String
	}
	return &item, nil
}

func nullFloatPointer(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	return &value.Float64
}

func (a *API) researchLatestValuation(
	ctx context.Context,
	db *sql.DB,
	instrumentID, asOf string,
) (*valuationRecord, error) {
	row := db.QueryRowContext(ctx, `
		SELECT CAST(as_of_date AS VARCHAR), pe_ttm, pb, ps_ttm, dividend_yield, market_cap, source
		  FROM valuation_snapshot
		 WHERE instrument_id = ? AND as_of_date <= ?::DATE
		 ORDER BY as_of_date DESC, created_at DESC NULLS LAST, id DESC LIMIT 1`, instrumentID, asOf)
	var item valuationRecord
	var asOfDate, source sql.NullString
	var pe, pb, ps, dividend, cap sql.NullFloat64
	if err := row.Scan(&asOfDate, &pe, &pb, &ps, &dividend, &cap, &source); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	item.AsOfDate = nullStringPointer(asOfDate)
	item.PETTM = nullFloatPointer(pe)
	item.PB = nullFloatPointer(pb)
	item.PSTTM = nullFloatPointer(ps)
	item.DividendYield = nullFloatPointer(dividend)
	item.MarketCap = nullFloatPointer(cap)
	item.Source = nullStringPointer(source)
	return &item, nil
}

func (a *API) researchFundamentalHistory(
	ctx context.Context,
	db *sql.DB,
	instrumentID, asOf string,
) ([]fundamentalRecord, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(report_period AS VARCHAR), CAST(as_of_date AS VARCHAR), revenue, net_profit,
		       operating_cashflow, roe, gross_margin, debt_ratio, source, raw_summary
		  FROM fundamental_snapshot
		 WHERE instrument_id = ? AND as_of_date <= ?::DATE
		   AND (report_period IS NULL OR report_period <= ?::DATE)
		 ORDER BY report_period DESC, as_of_date DESC, id DESC`,
		instrumentID, asOf, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]fundamentalRecord, 0)
	seen := map[string]bool{}
	for rows.Next() {
		var item fundamentalRecord
		var reportPeriod, asOfDate, source, raw sql.NullString
		var revenue, netProfit, cashflow, roe, gross, debt sql.NullFloat64
		if err := rows.Scan(
			&reportPeriod, &asOfDate, &revenue, &netProfit, &cashflow, &roe, &gross, &debt, &source, &raw,
		); err != nil {
			return nil, err
		}
		item.ReportPeriod = nullStringPointer(reportPeriod)
		item.AsOfDate = nullStringPointer(asOfDate)
		item.Revenue = nullFloatPointer(revenue)
		item.NetProfit = nullFloatPointer(netProfit)
		item.OperatingCashflow = nullFloatPointer(cashflow)
		item.ROE = nullFloatPointer(roe)
		item.GrossMargin = nullFloatPointer(gross)
		item.DebtRatio = nullFloatPointer(debt)
		item.Source = nullStringPointer(source)
		if raw.Valid {
			item.RawSummary = raw.String
		}
		if item.ReportPeriod == nil || item.AsOfDate == nil || !verifiedDisclosureDate(item.RawSummary, *item.AsOfDate) {
			continue
		}
		if seen[*item.ReportPeriod] {
			continue
		}
		seen[*item.ReportPeriod] = true
		result = append(result, item)
	}
	return result, rows.Err()
}

func verifiedDisclosureDate(rawSummary, asOfDate string) bool {
	if strings.TrimSpace(rawSummary) == "" {
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rawSummary), &payload); err != nil {
		return false
	}
	if basis, _ := payload["disclosure_date_basis"].(string); basis != "reported" {
		return false
	}
	ms := asFloat64(payload["report_date_ms"])
	if ms <= 0 {
		return false
	}
	date := time.UnixMilli(int64(ms)).In(shanghaiLocation).Format("2006-01-02")
	return date == asOfDate
}

func (a *API) researchValuationHistory(
	ctx context.Context,
	db *sql.DB,
	instrumentID, asOf string,
) ([]valuationHistoryRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(as_of_date AS VARCHAR), pe_ttm, pb, source
		  FROM valuation_snapshot
		 WHERE instrument_id = ? AND as_of_date <= ?::DATE
		 QUALIFY row_number() OVER (PARTITION BY as_of_date ORDER BY created_at DESC NULLS LAST, id DESC)=1
		 ORDER BY as_of_date`, instrumentID, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]valuationHistoryRow, 0)
	for rows.Next() {
		var item valuationHistoryRow
		var asOfDate, source sql.NullString
		var pe, pb sql.NullFloat64
		if err := rows.Scan(&asOfDate, &pe, &pb, &source); err != nil {
			return nil, err
		}
		item.AsOfDate = asOfDate.String
		item.PETTM = nullFloatPointer(pe)
		item.PB = nullFloatPointer(pb)
		item.Source = nullStringPointer(source)
		result = append(result, item)
	}
	return result, rows.Err()
}

func buildFundamentalPeriods(rows []fundamentalRecord) []fundamentalPeriodRow {
	result := make([]fundamentalPeriodRow, 0, len(rows))
	for index, row := range rows {
		if index >= 8 || row.ReportPeriod == nil || row.AsOfDate == nil {
			break
		}
		previousPeriod := ""
		if len(*row.ReportPeriod) >= 4 {
			year := asInt64((*row.ReportPeriod)[:4]) - 1
			previousPeriod = fmt.Sprintf("%04d%s", year, (*row.ReportPeriod)[4:])
		}
		var previous *fundamentalRecord
		for candidateIndex := range rows {
			candidate := &rows[candidateIndex]
			if candidate.ReportPeriod != nil && *candidate.ReportPeriod == previousPeriod {
				previous = candidate
				break
			}
		}
		item := fundamentalPeriodRow{
			ReportPeriod: *row.ReportPeriod, AsOfDate: *row.AsOfDate,
			Revenue: row.Revenue, NetProfit: row.NetProfit, OperatingCashflow: row.OperatingCashflow,
			ROE: row.ROE, GrossMargin: row.GrossMargin, DebtRatio: row.DebtRatio, Source: row.Source,
			RevenueYoYPct:   cumulativeYoY(row.Revenue, previousValue(previous, "revenue")),
			NetProfitYoYPct: cumulativeYoY(row.NetProfit, previousValue(previous, "net_profit")),
			CashflowYoYPct:  cumulativeYoY(row.OperatingCashflow, previousValue(previous, "cashflow")),
			YoYBasis:        "累计同比=(当期-去年同期)/abs(去年同期)*100；缺失或零基数为null",
			AsOfDateBasis:   asOfDateBasis,
		}
		result = append(result, item)
	}
	return result
}

func previousValue(row *fundamentalRecord, field string) *float64 {
	if row == nil {
		return nil
	}
	switch field {
	case "revenue":
		return row.Revenue
	case "net_profit":
		return row.NetProfit
	case "cashflow":
		return row.OperatingCashflow
	default:
		return nil
	}
}

func cumulativeYoY(current, previous *float64) *float64 {
	if current == nil || previous == nil || *previous == 0 {
		return nil
	}
	value := (*current - *previous) / math.Abs(*previous) * 100
	return &value
}

func percentileOf(rows []valuationHistoryRow, field string) valuationPercentile {
	samples := make([]float64, 0, len(rows))
	var current *float64
	for index := range rows {
		value := rows[index].PETTM
		if field == "pb" {
			value = rows[index].PB
		}
		if index == len(rows)-1 {
			current = value
		}
		if value != nil && *value > 0 {
			samples = append(samples, *value)
		}
	}
	result := valuationPercentile{SampleCount: len(samples), Value: current}
	if len(samples) >= 60 && current != nil && *current > 0 {
		count := 0
		for _, sample := range samples {
			if sample <= *current {
				count++
			}
		}
		value := float64(count) / float64(len(samples)) * 100
		result.Percentile = &value
	}
	return result
}
