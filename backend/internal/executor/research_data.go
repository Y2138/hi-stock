package executor

import (
	"context"
	"log"
	"maps"
	"net/http"
	"slices"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// ResearchDataTarget is server-resolved. Grants are combined for collection only,
// never for delivery to individual agents.
type ResearchDataTarget struct {
	Code                         string
	Minute, Financial, Valuation bool
	FinancialHistory             bool // Retrieve multiple verified periods instead of only the latest.
}

type ResearchDataGap struct {
	Code   string `json:"code"`
	Grant  string `json:"grant"`
	Reason string `json:"reason"`
}

func researchGapReasons(code string, tools []string, gaps []ResearchDataGap) []string {
	var out []string
	if code == "" || !slices.Contains(tools, "market") {
		return nil
	}
	for _, g := range gaps {
		if (g.Code == "" || g.Code == code) && slices.Contains(tools, g.Grant) && (g.Grant != "web_search" || canWeb(tools)) && !slices.Contains(out, g.Reason) {
			out = append(out, g.Reason)
		}
	}
	return out
}

func applyResearchGaps(targets []manualTarget, gaps []ResearchDataGap) {
	for i, t := range targets {
		if t.AgentID > 0 {
			targets[i].Gaps = append(t.Gaps, researchGapReasons(t.Code, t.Tools, gaps)...)
		}
	}
}

func RefreshAddedStocks(ctx context.Context, store *storage.Store, codes []string) {
	targets := make([]ResearchDataTarget, 0, len(codes))
	for _, code := range codes {
		targets = append(targets, ResearchDataTarget{Code: code, Minute: true, Financial: true, Valuation: true})
	}
	if gaps := EnsureResearchData(ctx, store, time.Now().In(marketTZ).Format(time.DateOnly), targets); len(gaps) > 0 {
		log.Printf("新增标的研究补采缺项 %d 项", len(gaps))
	}
}

func researchTargets(targets []manualTarget) []ResearchDataTarget {
	var out []ResearchDataTarget
	for _, t := range targets {
		if t.AgentID > 0 && t.Code != "" && slices.Contains(t.Tools, "market") {
			out = append(out, ResearchDataTarget{Code: t.Code, Minute: true, Financial: slices.Contains(t.Tools, "financial"), Valuation: slices.Contains(t.Tools, "valuation")})
		}
	}
	return out
}

// This is a refresh threshold, not a claim that the next filing is public.
func lastCompletedQuarter(day time.Time) string {
	return time.Date(day.Year(), 1+(day.Month()-1)/3*3, 0, 0, 0, 0, 0, day.Location()).Format(time.DateOnly)
}

func financeAgeGap(grant string, row map[string]any, day string, cutoff time.Time) string {
	date, err := time.ParseInLocation(time.DateOnly, day, marketTZ)
	if err != nil {
		return ""
	}
	switch grant {
	case "financial":
		period, _ := row["report_period"].(string)
		if period < lastCompletedQuarter(date) {
			return "财报仅至" + period + "，未核实最近已结束季度的披露情况"
		}
	case "valuation":
		asof, _ := row["as_of"].(time.Time)
		available, _ := row["available_at"].(time.Time)
		if asof.Before(date) {
			return "估值仅至" + asof.In(marketTZ).Format(time.DateOnly) + "，不可当作当日估值"
		}
		closeAt := date.Add(15 * time.Hour)
		if !cutoff.Before(closeAt) && available.Before(closeAt) {
			return "仅有收盘前估值快照，非盘后估值"
		}
	}
	return ""
}

// A small single-writer queue also serializes concurrent entry and research
// requests. Each waiter rechecks coverage after acquiring the slot.
var researchDataSlot = make(chan struct{}, 1)

func completedResearchSlots(now time.Time) uint8 {
	var mask uint8
	for i, t := range dailySlots {
		if t <= now.In(marketTZ).Format("15:04") {
			mask |= 1 << i
		}
	}
	return mask
}

// EnsureResearchData only runs on the current trading day before evidence is frozen.
// Missing datasets must still be checked by the reader against its own cutoff.
func EnsureResearchData(ctx context.Context, s *storage.Store, day string, targets []ResearchDataTarget) []ResearchDataGap {
	if len(targets) == 0 || day != time.Now().In(marketTZ).Format(time.DateOnly) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	select {
	case researchDataSlot <- struct{}{}:
		defer func() { <-researchDataSlot }()
	case <-ctx.Done():
		return []ResearchDataGap{{"", "market", "研究补采等待超时"}}
	}
	vendor, _ := datasource.NewHithinkClientFromStore(ctx, s)
	return ensureResearchData(ctx, s, day, targets, vendor, &http.Client{Timeout: 3 * time.Second}, time.Now)
}

func ensureResearchData(ctx context.Context, s *storage.Store, day string, targets []ResearchDataTarget, vendor *datasource.HithinkClient, sina *http.Client, clock func() time.Time) []ResearchDataGap {
	now := clock().In(marketTZ)
	if day != now.Format(time.DateOnly) {
		return nil
	}
	var open bool
	db := s.OLAP.DB
	if err := db.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?::DATE AND fetched_at<=?`, day, now).Scan(&open); err != nil || !open {
		return []ResearchDataGap{{"", "market", "未确认开市日，未补采"}}
	}
	byCode := map[string]ResearchDataTarget{}
	for _, t := range targets {
		if !manualShareCode.MatchString(t.Code) || !(t.Minute || t.Financial || t.Valuation) {
			continue
		}
		old := byCode[t.Code]
		t.Minute = t.Minute || old.Minute
		t.Financial = t.Financial || old.Financial
		t.FinancialHistory = t.FinancialHistory || old.FinancialHistory
		t.Valuation = t.Valuation || old.Valuation
		byCode[t.Code] = t
		if len(byCode) > 100 {
			return []ResearchDataGap{{"", "market", "研究补采超过100只股票，未发起请求"}}
		}
	}
	if len(byCode) == 0 {
		return nil
	}
	codes := slices.Sorted(maps.Keys(byCode))
	// Preserve the host's preselection order when the history request is
	// time-boxed. Other research workflows retain their sorted requests.
	if slices.ContainsFunc(targets, func(t ResearchDataTarget) bool { return t.FinancialHistory }) {
		codes = codes[:0]
		for _, target := range targets {
			if _, ok := byCode[target.Code]; ok && !slices.Contains(codes, target.Code) {
				codes = append(codes, target.Code)
			}
		}
	}
	// Before close manualStockBatch freezes completed intervals in this run only.
	// Intraday requests must not update the official 30m series.
	var need uint8
	if now.Hour() >= 15 {
		need = completedResearchSlots(now)
	}
	valuationStart := time.Date(now.Year(), now.Month(), now.Day(), 9, 30, 0, 0, marketTZ)
	if now.Hour() >= 15 {
		valuationStart = valuationStart.Add(5*time.Hour + 30*time.Minute)
	}
	rows, err := db.QueryContext(ctx, `WITH stocks AS (SELECT id,code FROM market_instrument WHERE kind='stock' AND code IN (SELECT unnest(?::VARCHAR[]))),
 fin AS (SELECT instrument_id,max(report_period)::VARCHAR AS period,max(created_at) AS checked FROM fundamental_snapshot WHERE instrument_id IN (SELECT id FROM stocks) AND as_of_date<=?::DATE AND report_period<=as_of_date AND created_at<=? AND created_at>=(as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND nullif(trim(source),'') IS NOT NULL AND coalesce(revenue,net_profit,operating_cashflow,roe,gross_margin,debt_ratio) IS NOT NULL GROUP BY instrument_id),
 val AS (SELECT DISTINCT instrument_id FROM valuation_snapshot WHERE instrument_id IN (SELECT id FROM stocks) AND as_of_date=?::DATE AND created_at BETWEEN ? AND ? AND nullif(trim(source),'') IS NOT NULL AND coalesce(pe_ttm,pb,ps_ttm) IS NOT NULL),
 bars AS (SELECT instrument_id,bar_time FROM market_bar WHERE instrument_id IN (SELECT id FROM stocks) AND freq='30m' AND bar_date=?::DATE AND bar_time<=fetched_at AND fetched_at<=? AND (`+dailyValid+`))
 SELECT s.id,s.code,coalesce(f.period,''),coalesce(f.checked>=(?::DATE::TIMESTAMP AT TIME ZONE 'Asia/Shanghai'),false),v.instrument_id IS NOT NULL,b.bar_time FROM stocks s LEFT JOIN fin f ON s.id=f.instrument_id LEFT JOIN val v ON s.id=v.instrument_id LEFT JOIN bars b ON s.id=b.instrument_id`, codes, day, now, day, valuationStart, now, day, now, day)
	if err != nil {
		return []ResearchDataGap{{"", "market", "研究补采覆盖检查失败"}}
	}
	defer rows.Close()
	ids := map[string]int64{}
	seen := map[string]uint8{}
	quarter := lastCompletedQuarter(now)
	for rows.Next() {
		var id int64
		var code, period string
		var checked, valued bool
		var at *time.Time
		if rows.Scan(&id, &code, &period, &checked, &valued, &at) != nil {
			return []ResearchDataGap{{"", "market", "研究补采覆盖读取失败"}}
		}
		ids[code] = id
		t := byCode[code]
		if t.Financial && t.FinancialHistory {
			// A single recent snapshot does not establish multi-year coverage.
			t.Financial = !checked
		} else {
			t.Financial = t.Financial && period < quarter && !checked
		}
		t.Valuation = t.Valuation && !valued && !now.Before(valuationStart)
		byCode[code] = t
		if at != nil && at.In(marketTZ).Format(time.DateOnly) == day {
			seen[code] |= dailySlot(*at)
		}
	}
	if rows.Err() != nil {
		return []ResearchDataGap{{"", "market", "研究补采覆盖读取失败"}}
	}
	var gaps []ResearchDataGap
	var vals, fins []string
	var bars []dailyBar
	codesByID := map[int64]string{}
	minuteCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, code := range codes {
		t := byCode[code]
		id := ids[code]
		if id <= 0 {
			gaps = append(gaps, ResearchDataGap{code, "market", "缺股票身份，未补采"})
			continue
		}
		if t.Valuation {
			vals = append(vals, code)
		}
		if t.Financial {
			fins = append(fins, code)
		}
		if !t.Minute || seen[code]&need == need {
			continue
		}
		if minuteCtx.Err() != nil {
			gaps = append(gaps, ResearchDataGap{code, "market", "分时补采超时"})
			continue
		}
		batch, e := datasource.FetchSina30mBars(minuteCtx, sina, code, len(dailySlots))
		if e != nil {
			gaps = append(gaps, ResearchDataGap{code, "market", "分时补采请求失败"})
			continue
		}
		for _, b := range batch {
			at, e := time.Parse(time.RFC3339Nano, b.BarTime)
			slot := dailySlot(at)
			if e != nil || b.Freq != "30m" || b.BarDate != day || at.In(marketTZ).Format(time.DateOnly) != day || at.After(now) || slot&need == 0 || seen[code]&slot != 0 || !dailyOHLC(b) {
				continue
			}
			b.InstrumentID = id
			codesByID[id] = code
			b.VolumeUnit = "股"
			bars = append(bars, dailyBar{BarRecord: b})
			seen[code] |= slot
		}
		if seen[code]&need != need {
			gaps = append(gaps, ResearchDataGap{code, "market", "上游缺已结束的30分钟线"})
		}
	}
	if _, _, err := storeDailyBars(ctx, s, nil, bars, clock()); err != nil {
		for _, code := range codesByID {
			gaps = append(gaps, ResearchDataGap{code, "market", "30分钟线补采入库失败"})
		}
	}
	if len(vals)+len(fins) == 0 {
		return gaps
	}
	remaining := func(valuations, financials []string, reason string) []ResearchDataGap {
		for _, code := range valuations {
			gaps = append(gaps, ResearchDataGap{code, "valuation", "估值" + reason})
		}
		for _, code := range financials {
			gaps = append(gaps, ResearchDataGap{code, "financial", "财报" + reason})
		}
		return gaps
	}
	if vendor == nil {
		return remaining(vals, fins, "数据源不可用")
	}
	if len(vals) > 0 {
		quotes, e := vendor.FetchValuations(ctx, vals)
		if dailyVendorStop(e) {
			return remaining(vals, fins, "补采遇到限流或授权异常，已停止")
		}
		received := map[string]datasource.ValuationQuote{}
		for _, q := range quotes {
			received[q.Code] = q
		}
		for _, code := range vals {
			q := received[code]
			if e != nil || q.AsOfDate != day || (q.PeTTM == nil && q.PB == nil && q.PsTTM == nil) {
				gaps = append(gaps, ResearchDataGap{code, "valuation", "未取得当日估值"})
				continue
			}
			if storeValueValuation(ctx, db, ids[code], q, clock().UTC().Format(time.RFC3339Nano)) != nil {
				gaps = append(gaps, ResearchDataGap{code, "valuation", "估值补采入库失败"})
			}
		}
	}
	for i, code := range fins {
		if ctx.Err() != nil || clock().In(marketTZ).Format(time.DateOnly) != day {
			return remaining(nil, fins[i:], "补采超时或跨日，未全部完成")
		}
		if byCode[code].FinancialHistory {
			quotes, _, err := vendor.FetchFundamentalHistory(ctx, code, 16)
			if dailyVendorStop(err) {
				return remaining(nil, fins[i:], "补采遇到限流或授权异常，已停止")
			}
			if err != nil || !storeSectorHistory(ctx, db, ids[code], day, quotes, clock) {
				gaps = append(gaps, ResearchDataGap{code, "financial", "未完整取得披露日期可核的财报"})
			}
			continue
		}
		q, e := vendor.FetchLatestFundamental(ctx, code)
		if dailyVendorStop(e) {
			return remaining(nil, fins[i:], "补采遇到限流或授权异常，已停止")
		}
		if e != nil || q == nil || q.Code != code || q.AsOfDate > day || q.ReportPeriod == "" || q.ReportPeriod > q.AsOfDate || (q.Revenue == nil && q.NetProfit == nil && q.OperatingCashflow == nil && q.ROE == nil && q.GrossMargin == nil && q.DebtRatio == nil) {
			gaps = append(gaps, ResearchDataGap{code, "financial", "未取得可核财报"})
			continue
		}
		if storeValueFundamental(ctx, db, ids[code], q, clock().UTC().Format(time.RFC3339Nano)) != nil {
			gaps = append(gaps, ResearchDataGap{code, "financial", "财报补采入库失败"})
		} else if q.ReportPeriod < quarter {
			gaps = append(gaps, ResearchDataGap{code, "financial", "最新可核财报仅至" + q.ReportPeriod})
		}
	}
	return gaps
}
