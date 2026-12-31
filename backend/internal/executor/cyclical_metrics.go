package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// 周期研究每日零 Token 硬算引擎与异动检测。
// 口径见 specs/周期研究升级/评审说明.md 第 2、4 节。

// CyclicalTopicConfig 是一条启用周期主题的配置与映射标的。
type CyclicalTopicConfig struct {
	Code           string
	Name           string
	Category       string
	JobCode        string
	BranchID       string
	IndustryIndex  string
	CommodityCodes []string
	DriverMode     string
	SpreadFormula  string
	FocusPrompt    string
	ConfigJSON     string
	Symbols        []CyclicalSymbolConfig
}

// CyclicalSymbolConfig 是周期主题下的一只可交易映射标的。
type CyclicalSymbolConfig struct {
	Code       string `json:"symbol_code"`
	Name       string `json:"symbol_name"`
	Industry   string `json:"industry_code"`
	AnchorType string `json:"anchor_type"`
	AnchorNote string `json:"anchor_note"`
	ChainRole  string `json:"chain_role"`
	Tradable   bool   `json:"tradable"`
}

// CyclicalFinancialPoint 是单期关键财务摘要。
type CyclicalFinancialPoint struct {
	ReportPeriod      string   `json:"report_period"`
	AsOfDate          string   `json:"as_of_date"`
	Revenue           *float64 `json:"revenue"`
	NetProfit         *float64 `json:"net_profit"`
	OperatingCashflow *float64 `json:"operating_cashflow"`
	ROE               *float64 `json:"roe"`
	GrossMargin       *float64 `json:"gross_margin"`
	DebtRatio         *float64 `json:"debt_ratio"`
}

// CyclicalSymbolMetrics 是周期内单只标的的硬算快照。
type CyclicalSymbolMetrics struct {
	SymbolCode string                          `json:"symbol_code"`
	SymbolName string                          `json:"symbol_name"`
	Industry   string                          `json:"industry_code"`
	ChainRole  string                          `json:"chain_role"`
	AnchorType string                          `json:"anchor_type"`
	AnchorNote string                          `json:"anchor_note"`
	Tradable   bool                            `json:"tradable"`
	TradeDate  string                          `json:"trade_date"`
	Close      float64                         `json:"close"`
	Ret5D      *float64                        `json:"ret_5d"`
	Ret20D     *float64                        `json:"ret_20d"`
	Ret60D     *float64                        `json:"ret_60d"`
	MAPosition string                          `json:"ma_position"`
	TechScore  *int                            `json:"tech_score"`
	OverRange  bool                            `json:"over_range"`
	Resistance *float64                        `json:"resistance_target"`
	RRSummary  string                          `json:"rr_summary"`
	Divergence indicators.DivergenceResult     `json:"divergence"`
	Valuation  indicators.ValuationWindowStats `json:"valuation"`
	Financials []CyclicalFinancialPoint        `json:"financials"`
	DataGaps   []string                        `json:"data_gaps"`
}

// CyclicalTopicSnapshot 是单周期在目标交易日的完整硬算面板。
type CyclicalTopicSnapshot struct {
	TopicCode      string                         `json:"topic_code"`
	TopicName      string                         `json:"topic_name"`
	Category       string                         `json:"category"`
	TradeDate      string                         `json:"trade_date"`
	DriverMode     string                         `json:"driver_mode"`
	CommodityCode  string                         `json:"commodity_code"`
	CommodityCodes []string                       `json:"commodity_codes"`
	IndustryIndex  string                         `json:"industry_index_code"`
	CommodityStats indicators.PriceWindowStats    `json:"commodity_stats"`
	IndustryStats  indicators.PriceWindowStats    `json:"industry_stats"`
	IndustryData   []industryReading              `json:"industry_data"`
	Supplements    []industrySupplement           `json:"industry_supplements"`
	IndustryGaps   []string                       `json:"industry_gaps"`
	CSI300Ret20D   *float64                       `json:"csi300_ret_20d"`
	IndustryRel20D *float64                       `json:"industry_rel_csi300_20d"`
	TermStructure  indicators.TermStructureResult `json:"term_structure"`
	Spread         indicators.SpreadResult        `json:"spread"`
	Divergence     indicators.DivergenceResult    `json:"divergence"`
	Symbols        []CyclicalSymbolMetrics        `json:"symbols"`
	RecentNotices  []string                       `json:"recent_notices"`
	Signals        []indicators.CyclicalSignal    `json:"signals"`
	DataGaps       []string                       `json:"data_gaps"`
	ComputedAt     string                         `json:"computed_at"`
}

// NewCyclicalMetricsHandler 构造 data_cyclical_metrics 调度处理器（零 Token 硬算与异动检测）。
//
// triggerTopic 可选：当任务配置启用了 event_trigger_enabled 且命中高优先级异动且不在冷却期内时，
// 回调触发单周期增量研究。
func NewCyclicalMetricsHandler(store *storage.Store, triggerTopic func(ctx context.Context, topicCode, day string) error) scheduler.JobHandler {
	return func(ctx context.Context, runID int64, input map[string]any) (string, error) {
		day := latestCyclicalTradeDate(ctx, store, strings.TrimSpace(stringFromAny(input["target_date"])))
		if day == "" {
			return "", fmt.Errorf("未找到可用交易日行情，无法计算周期硬算面板")
		}
		topicFilter := strings.TrimSpace(stringFromAny(input["topic_code"]))
		cutoff := time.Now().UTC()
		snapshots, err := ComputeAndPersistCyclicalMetrics(ctx, store, day, cutoff, topicFilter)
		if err != nil {
			return "", err
		}
		if len(snapshots) == 0 {
			return "", fmt.Errorf("没有启用的周期主题配置")
		}

		eventEnabled, cooldownDays := loadCyclicalMetricsJobConfig(ctx, store)
		var lines []string
		signalTopics := 0
		triggered := []string{}
		for _, snap := range snapshots {
			if len(snap.Signals) > 0 {
				signalTopics++
			}
			line := fmt.Sprintf("- %s（%s/%s）：", snap.TopicName, snap.TopicCode, snap.DriverMode)
			if snap.CommodityStats.TradeDate != "" {
				line += fmt.Sprintf("%s 收 %.2f", snap.CommodityCode, snap.CommodityStats.Close)
				if snap.CommodityStats.Ret20D != nil {
					line += fmt.Sprintf("（20日 %+.2f%%）", *snap.CommodityStats.Ret20D)
				}
				if snap.TermStructure.Structure != "unknown" {
					line += fmt.Sprintf("，结构 %s", snap.TermStructure.Structure)
				}
			} else if snap.IndustryStats.TradeDate != "" {
				line += fmt.Sprintf("行业 %s", snap.IndustryIndex)
				if snap.IndustryStats.Ret20D != nil {
					line += fmt.Sprintf("（20日 %+.2f%%）", *snap.IndustryStats.Ret20D)
				}
			}
			if snap.Spread.Value != nil {
				line += fmt.Sprintf("，剪刀差 %.1f（%s）", *snap.Spread.Value, snap.Spread.Trend)
			}
			if len(snap.Signals) > 0 {
				labels := make([]string, 0, len(snap.Signals))
				for _, sig := range snap.Signals {
					labels = append(labels, sig.Label)
				}
				line += "；异动：" + strings.Join(labels, " / ")
			}
			lines = append(lines, line)

			if eventEnabled && triggerTopic != nil && hasHighSeveritySignal(snap.Signals) {
				if inCooldown := cyclicalInCooldown(ctx, store, snap.TopicCode, day, cooldownDays); !inCooldown {
					if err := triggerTopic(ctx, snap.TopicCode, day); err == nil {
						triggered = append(triggered, snap.TopicCode)
					}
				}
			}
		}

		header := fmt.Sprintf("%s 周期硬算面板完成：%d 个周期，%d 个触发异动信号", day, len(snapshots), signalTopics)
		if len(triggered) > 0 {
			header += fmt.Sprintf("，已自动触发增量复核：%s", strings.Join(triggered, "、"))
		}
		return header + "\n\n" + strings.Join(lines, "\n"), nil
	}
}

// ComputeAndPersistCyclicalMetrics 计算并落库指定交易日（及可选单个周期）的零 Token 硬算面板。
func ComputeAndPersistCyclicalMetrics(ctx context.Context, store *storage.Store, tradeDate string, cutoff time.Time, topicFilter string) ([]CyclicalTopicSnapshot, error) {
	if store == nil || store.OLTP == nil || store.OLAP == nil {
		return nil, fmt.Errorf("存储未就绪")
	}
	if cutoff.IsZero() {
		cutoff = time.Now().UTC()
	}
	if strings.TrimSpace(tradeDate) == "" {
		tradeDate = latestCyclicalTradeDate(ctx, store, "")
	}
	if tradeDate == "" {
		return nil, fmt.Errorf("缺少可用交易日")
	}
	configs, err := LoadCyclicalTopicConfigs(ctx, store, topicFilter)
	if err != nil {
		return nil, err
	}
	csiBars, _ := loadEquityDayBars(ctx, store, "000300.SH", tradeDate, cutoff, 120)
	csiStats := indicators.ComputePriceWindowStats(csiBars, tradeDate)

	out := make([]CyclicalTopicSnapshot, 0, len(configs))
	for _, cfg := range configs {
		snap, err := computeSingleCyclicalSnapshot(ctx, store, cfg, tradeDate, cutoff, csiStats)
		if err != nil {
			return nil, fmt.Errorf("计算周期 %s 失败: %w", cfg.Code, err)
		}
		if err := persistCyclicalSnapshot(ctx, store, snap); err != nil {
			return nil, fmt.Errorf("写入周期 %s 硬算快照失败: %w", cfg.Code, err)
		}
		out = append(out, snap)
	}
	return out, nil
}

// LoadCyclicalTopicConfigs 读取所有启用周期主题（或指定 code）及其标的。
func LoadCyclicalTopicConfigs(ctx context.Context, store *storage.Store, topicFilter string) ([]CyclicalTopicConfig, error) {
	query := `
		SELECT code, name, category, job_code, branch_id, COALESCE(industry_index_code, ''),
		       COALESCE(commodity_codes_json, '[]'), COALESCE(driver_mode, 'futures'),
		       COALESCE(spread_formula, ''), COALESCE(focus_prompt, ''), COALESCE(config_json, '{}')
		  FROM research_topic
		 WHERE enabled = 1`
	args := []any{}
	if strings.TrimSpace(topicFilter) != "" {
		query += ` AND code = ?`
		args = append(args, strings.TrimSpace(topicFilter))
	}
	query += ` ORDER BY sort_order, code`

	rows, err := store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CyclicalTopicConfig
	for rows.Next() {
		var c CyclicalTopicConfig
		var codesRaw, focus string
		if err := rows.Scan(&c.Code, &c.Name, &c.Category, &c.JobCode, &c.BranchID,
			&c.IndustryIndex, &codesRaw, &c.DriverMode, &c.SpreadFormula, &focus, &c.ConfigJSON); err != nil {
			return nil, err
		}
		if resolved, err := store.Blobs.Resolve(focus); err == nil {
			c.FocusPrompt = resolved
		} else {
			c.FocusPrompt = focus
		}
		_ = json.Unmarshal([]byte(codesRaw), &c.CommodityCodes)
		if c.CommodityCodes == nil {
			c.CommodityCodes = []string{}
		}
		if c.DriverMode == "" {
			c.DriverMode = "futures"
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		syms, err := loadCyclicalSymbols(ctx, store, out[i].Code)
		if err != nil {
			return nil, err
		}
		out[i].Symbols = syms
	}
	return out, nil
}

func loadCyclicalSymbols(ctx context.Context, store *storage.Store, topicCode string) ([]CyclicalSymbolConfig, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT symbol_code, symbol_name, COALESCE(industry_code, ''), COALESCE(anchor_type, 'none'),
		       COALESCE(anchor_note, ''), COALESCE(chain_role, 'integrated_leader'), COALESCE(tradable, 1)
		  FROM research_topic_symbol
		 WHERE topic_code = ?
		 ORDER BY sort_order, symbol_code
	`, topicCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CyclicalSymbolConfig
	for rows.Next() {
		var s CyclicalSymbolConfig
		var tradable int
		var note string
		if err := rows.Scan(&s.Code, &s.Name, &s.Industry, &s.AnchorType, &note, &s.ChainRole, &tradable); err != nil {
			return nil, err
		}
		if resolved, err := store.Blobs.Resolve(note); err == nil {
			s.AnchorNote = resolved
		} else {
			s.AnchorNote = note
		}
		s.Tradable = tradable != 0
		out = append(out, s)
	}
	return out, rows.Err()
}

func computeSingleCyclicalSnapshot(
	ctx context.Context,
	store *storage.Store,
	cfg CyclicalTopicConfig,
	tradeDate string,
	cutoff time.Time,
	csiStats indicators.PriceWindowStats,
) (CyclicalTopicSnapshot, error) {
	snap := CyclicalTopicSnapshot{
		TopicCode:      cfg.Code,
		TopicName:      cfg.Name,
		Category:       cfg.Category,
		TradeDate:      tradeDate,
		DriverMode:     cfg.DriverMode,
		CommodityCodes: cfg.CommodityCodes,
		IndustryIndex:  cfg.IndustryIndex,
		CSI300Ret20D:   csiStats.Ret20D,
		TermStructure:  indicators.TermStructureResult{Structure: "unknown", Curve: []indicators.FuturesContractPoint{}},
		Spread:         indicators.SpreadResult{Formula: cfg.SpreadFormula, Trend: "unknown", Series: []indicators.SpreadPoint{}, DataGaps: []string{}},
		Divergence:     indicators.DivergenceResult{State: "unknown"},
		Symbols:        make([]CyclicalSymbolMetrics, 0, len(cfg.Symbols)),
		RecentNotices:  []string{},
		Signals:        []indicators.CyclicalSignal{},
		DataGaps:       []string{},
		ComputedAt:     time.Now().UTC().Format(time.RFC3339),
	}

	readings, gaps, err := industryReadings(ctx, store, cfg, tradeDate, cutoff)
	if err != nil {
		return snap, fmt.Errorf("读取产业数据：%w", err)
	}
	snap.IndustryData = readings
	snap.DataGaps = append(snap.DataGaps, gaps...)
	supplements, err := ReadIndustrySupplements(ctx, store, cfg.Code, tradeDate, cutoff)
	if err != nil {
		return snap, fmt.Errorf("读取产业补采：%w", err)
	}
	snap.Supplements, snap.IndustryGaps = supplements.Items, supplements.Gaps
	snap.DataGaps = append(snap.DataGaps, snap.IndustryGaps...)

	// 1. 行业指数日线与相对沪深 300 强弱
	var industryBars []indicators.TopicBar
	if cfg.IndustryIndex != "" {
		var err error
		industryBars, err = loadEquityDayBars(ctx, store, cfg.IndustryIndex, tradeDate, cutoff, 260)
		if err != nil {
			snap.DataGaps = append(snap.DataGaps, fmt.Sprintf("行业指数 %s 读取失败", cfg.IndustryIndex))
		} else if len(industryBars) == 0 {
			snap.DataGaps = append(snap.DataGaps, fmt.Sprintf("行业指数 %s 在 %s 前无日线", cfg.IndustryIndex, tradeDate))
		} else {
			snap.IndustryStats = indicators.ComputePriceWindowStats(industryBars, tradeDate)
			if snap.IndustryStats.Ret20D != nil && csiStats.Ret20D != nil {
				rel := math.Round((*snap.IndustryStats.Ret20D-*csiStats.Ret20D)*100) / 100
				snap.IndustryRel20D = &rel
			}
		}
	}

	// 2. 主连与期货期限结构、盘面剪刀差
	legBars := map[string][]indicators.TopicBar{}
	var primaryCommodityBars []indicators.TopicBar
	if len(cfg.CommodityCodes) > 0 {
		snap.CommodityCode = cfg.CommodityCodes[0]
		for _, code := range cfg.CommodityCodes {
			bars, err := loadFuturesDayBars(ctx, store, code, tradeDate, cutoff, 260)
			if err == nil && len(bars) > 0 {
				legBars[code] = bars
			}
		}
		primaryCommodityBars = legBars[snap.CommodityCode]
		if len(primaryCommodityBars) > 0 {
			snap.CommodityStats = indicators.ComputePriceWindowStats(primaryCommodityBars, tradeDate)
			if cfg.DriverMode == "futures" {
				contracts, err := loadFuturesCurve(ctx, store, futuresCommodityPrefix(snap.CommodityCode), tradeDate, cutoff)
				if err == nil {
					snap.TermStructure = indicators.ComputeTermStructure(contracts)
				}
				if snap.TermStructure.Structure == "unknown" && snap.TermStructure.Note != "" {
					snap.DataGaps = append(snap.DataGaps, snap.TermStructure.Note)
				}
			}
		} else if cfg.DriverMode == "futures" {
			snap.DataGaps = append(snap.DataGaps, fmt.Sprintf("期货主连 %s 在 %s 前无 futures_day 日线", snap.CommodityCode, tradeDate))
		}
	}

	if cfg.SpreadFormula != "" {
		snap.Spread = indicators.ComputeSpreadSeries(cfg.SpreadFormula, legBars, tradeDate)
		snap.DataGaps = append(snap.DataGaps, snap.Spread.DataGaps...)
	}

	// 行业级股商背离（以行业指数 vs 主连，如为期货驱动）
	if len(primaryCommodityBars) > 0 && len(industryBars) > 0 {
		snap.Divergence = indicators.ComputeDivergence(industryBars, primaryCommodityBars, tradeDate)
	} else if cfg.DriverMode == "capacity" {
		snap.Divergence = indicators.DivergenceResult{State: "unknown", Note: "产能/资源驱动周期无主连期货，不计算股商背离"}
	}

	// 3. 逐标的硬算（现价、MA、over_range 修正、个股股商背离、PB 窗口、近 4 期财报）
	symbolCodes := make([]string, 0, len(cfg.Symbols))
	for _, sym := range cfg.Symbols {
		symbolCodes = append(symbolCodes, sym.Code)
		sm := CyclicalSymbolMetrics{
			SymbolCode: sym.Code,
			SymbolName: sym.Name,
			Industry:   sym.Industry,
			ChainRole:  sym.ChainRole,
			AnchorType: sym.AnchorType,
			AnchorNote: sym.AnchorNote,
			Tradable:   sym.Tradable,
			Divergence: indicators.DivergenceResult{State: "unknown"},
			Financials: []CyclicalFinancialPoint{},
			DataGaps:   []string{},
		}
		stockBars, err := loadEquityDayBars(ctx, store, sym.Code, tradeDate, cutoff, 260)
		if err != nil || len(stockBars) == 0 {
			sm.DataGaps = append(sm.DataGaps, fmt.Sprintf("%s 缺少日线行情", sym.Code))
		} else {
			pStats := indicators.ComputePriceWindowStats(stockBars, tradeDate)
			sm.TradeDate = pStats.TradeDate
			sm.Close = pStats.Close
			sm.Ret5D = pStats.Ret5D
			sm.Ret20D = pStats.Ret20D
			sm.Ret60D = pStats.Ret60D
			sm.MAPosition = pStats.MAPosition

			tm := indicators.ComputeTopicMetrics(stockBars, industryBars, tradeDate)
			indicators.SanitizeTopicRR(&tm)
			sm.TechScore = tm.TechScore
			sm.OverRange = tm.OverRange
			sm.Resistance = tm.ResistanceTarget
			sm.RRSummary = formatCleanRRSummary(tm)
			if len(primaryCommodityBars) > 0 {
				sm.Divergence = indicators.ComputeDivergence(stockBars, primaryCommodityBars, tradeDate)
			}
		}

		valPoints, err := loadValuationHistory(ctx, store, sym.Code, tradeDate, cutoff)
		if err == nil && len(valPoints) > 0 {
			sm.Valuation = indicators.ComputeValuationWindow(valPoints)
			if sm.Valuation.SampleCount < 30 {
				sm.DataGaps = append(sm.DataGaps, fmt.Sprintf("估值快照窗口仅 %d 期（%s–%s），仅代表近期相对位置，非多年历史分位", sm.Valuation.SampleCount, sm.Valuation.WindowStart, sm.Valuation.WindowEnd))
			}
		} else {
			sm.DataGaps = append(sm.DataGaps, "缺少估值快照（PB/PE）")
		}

		finPoints, err := loadRecentFinancials(ctx, store, sym.Code, tradeDate, cutoff, 4)
		if err == nil && len(finPoints) > 0 {
			sm.Financials = finPoints
		} else {
			sm.DataGaps = append(sm.DataGaps, "缺少近期财务快照")
		}
		snap.Symbols = append(snap.Symbols, sm)
	}

	// 若行业级背离为 aligned，但有代表龙头触发底部/顶部背离，向上汇总最强背离状态以便全景矩阵突出提示。
	if snap.DriverMode == "futures" && (snap.Divergence.State == "aligned" || snap.Divergence.State == "unknown") {
		for _, sm := range snap.Symbols {
			if sm.Divergence.State == "bottom_divergence" || sm.Divergence.State == "top_divergence" {
				snap.Divergence = sm.Divergence
				snap.Divergence.Note = sm.SymbolName + " " + sm.Divergence.Note
				break
			}
		}
	}

	// 4. 近 3 自然日重要公告
	snap.RecentNotices = loadRecentCyclicalNotices(ctx, store, symbolCodes, tradeDate, cutoff)

	// 5. 读取前一日期限结构，检测 4 类异动信号
	prevStructure := loadPrevTermStructure(ctx, store, cfg.Code, tradeDate)
	snap.Signals = indicators.DetectCyclicalSignals(indicators.CyclicalSignalInput{
		DriverMode:      cfg.DriverMode,
		CommodityCode:   snap.CommodityCode,
		PriceStats:      snap.CommodityStats,
		TermStructure:   snap.TermStructure,
		PrevStructure:   prevStructure,
		Spread:          snap.Spread,
		Divergence:      snap.Divergence,
		RecentDisclosed: snap.RecentNotices,
	})
	return snap, nil
}

func formatCleanRRSummary(m indicators.TopicMetricsResult) string {
	if m.TargetOpen || m.ResistanceTarget == nil {
		return "上方无 250 日内强压力位（目标开放）"
	}
	if m.OverRange {
		return fmt.Sprintf("250日强压力 %.2f 距现价超 25%%（远端历史参考，不计短线盈亏比）", *m.ResistanceTarget)
	}
	for _, lvl := range m.SupportLevels {
		if lvl.RR != nil && *lvl.RR > 0 {
			return fmt.Sprintf("强压力 %.2f，%s %.2f 对应扣费盈亏比 %.2f", *m.ResistanceTarget, lvl.Label, lvl.Price, *lvl.RR)
		}
	}
	return fmt.Sprintf("强压力 %.2f，暂无有效下方支撑档位", *m.ResistanceTarget)
}

func persistCyclicalSnapshot(ctx context.Context, store *storage.Store, snap CyclicalTopicSnapshot) error {
	signalsRaw, _ := json.Marshal(snap.Signals)
	metricsRaw, _ := json.Marshal(snap)
	gapsRaw, _ := json.Marshal(snap.DataGaps)
	var commClose *float64
	if snap.CommodityStats.TradeDate != "" {
		c := snap.CommodityStats.Close
		commClose = &c
	}
	_, err := store.OLTP.Exec(ctx, `
		INSERT INTO cyclical_daily_metrics (
			topic_code, trade_date, driver_mode, commodity_code,
			commodity_close, commodity_ret_5d, commodity_ret_20d, commodity_ret_60d, commodity_pct_rank, window_days,
			term_structure, roll_yield_annual,
			spread_label, spread_value, spread_delta_20d, spread_pct_rank, spread_trend,
			divergence_state, divergence_20d, industry_ret_20d,
			signals_json, metrics_json, data_gaps_json, computed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(topic_code, trade_date) DO UPDATE SET
			driver_mode = excluded.driver_mode,
			commodity_code = excluded.commodity_code,
			commodity_close = excluded.commodity_close,
			commodity_ret_5d = excluded.commodity_ret_5d,
			commodity_ret_20d = excluded.commodity_ret_20d,
			commodity_ret_60d = excluded.commodity_ret_60d,
			commodity_pct_rank = excluded.commodity_pct_rank,
			window_days = excluded.window_days,
			term_structure = excluded.term_structure,
			roll_yield_annual = excluded.roll_yield_annual,
			spread_label = excluded.spread_label,
			spread_value = excluded.spread_value,
			spread_delta_20d = excluded.spread_delta_20d,
			spread_pct_rank = excluded.spread_pct_rank,
			spread_trend = excluded.spread_trend,
			divergence_state = excluded.divergence_state,
			divergence_20d = excluded.divergence_20d,
			industry_ret_20d = excluded.industry_ret_20d,
			signals_json = excluded.signals_json,
			metrics_json = excluded.metrics_json,
			data_gaps_json = excluded.data_gaps_json,
			computed_at = excluded.computed_at
	`,
		snap.TopicCode, snap.TradeDate, snap.DriverMode, snap.CommodityCode,
		commClose, snap.CommodityStats.Ret5D, snap.CommodityStats.Ret20D, snap.CommodityStats.Ret60D, snap.CommodityStats.PctRank, snap.CommodityStats.WindowDays,
		snap.TermStructure.Structure, snap.TermStructure.RollYieldAnnual,
		snap.Spread.Label, snap.Spread.Value, snap.Spread.Delta20D, snap.Spread.PctRank, snap.Spread.Trend,
		snap.Divergence.State, snap.Divergence.Spread20D, snap.IndustryStats.Ret20D,
		string(signalsRaw), string(metricsRaw), string(gapsRaw), snap.ComputedAt,
	)
	return err
}

func latestCyclicalTradeDate(ctx context.Context, store *storage.Store, explicit string) string {
	if explicit != "" {
		return explicit
	}
	var d string
	_ = store.OLAP.DB.QueryRowContext(ctx, `
		SELECT CAST(MAX(bar_date) AS VARCHAR) FROM market_bar WHERE freq = 'day' AND close > 0
	`).Scan(&d)
	if len(d) >= 10 {
		return d[:10]
	}
	return ""
}

func loadEquityDayBars(ctx context.Context, store *storage.Store, code, targetDate string, cutoff time.Time, limit int) ([]indicators.TopicBar, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT CAST(bar_date AS VARCHAR), open, high, low, close, volume
		FROM (
			SELECT b.bar_date, b.open, b.high, b.low, b.close, b.volume
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code = ? AND b.freq = 'day' AND b.bar_date <= CAST(? AS DATE)
			  AND b.fetched_at <= ? AND b.close > 0
			QUALIFY row_number() OVER (
				PARTITION BY b.bar_date
				ORDER BY CASE WHEN COALESCE(b.adjustment, '') = 'qfq' THEN 0 ELSE 1 END, b.fetched_at DESC, b.bar_time DESC
			) = 1
			ORDER BY b.bar_date DESC
			LIMIT ?
		)
		ORDER BY bar_date ASC
	`, code, targetDate, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indicators.TopicBar
	for rows.Next() {
		var b indicators.TopicBar
		var open, high, low, vol sql.NullFloat64
		if err := rows.Scan(&b.Date, &open, &high, &low, &b.Close, &vol); err != nil {
			return nil, err
		}
		if len(b.Date) >= 10 {
			b.Date = b.Date[:10]
		}
		b.Open, b.High, b.Low, b.Volume = open.Float64, high.Float64, low.Float64, vol.Float64
		out = append(out, b)
	}
	return out, rows.Err()
}

func loadFuturesDayBars(ctx context.Context, store *storage.Store, code, targetDate string, cutoff time.Time, limit int) ([]indicators.TopicBar, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT CAST(bar_date AS VARCHAR), open, high, low, close, volume
		FROM (
			SELECT b.bar_date, b.open, b.high, b.low, b.close, b.volume
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code = ? AND b.freq = 'futures_day' AND b.bar_date <= CAST(? AS DATE)
			  AND b.fetched_at <= ? AND b.close > 0
			QUALIFY row_number() OVER (PARTITION BY b.bar_date ORDER BY b.fetched_at DESC, b.bar_time DESC) = 1
			ORDER BY b.bar_date DESC
			LIMIT ?
		)
		ORDER BY bar_date ASC
	`, code, targetDate, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indicators.TopicBar
	for rows.Next() {
		var b indicators.TopicBar
		var open, high, low, vol sql.NullFloat64
		if err := rows.Scan(&b.Date, &open, &high, &low, &b.Close, &vol); err != nil {
			return nil, err
		}
		if len(b.Date) >= 10 {
			b.Date = b.Date[:10]
		}
		b.Open, b.High, b.Low, b.Volume = open.Float64, high.Float64, low.Float64, vol.Float64
		out = append(out, b)
	}
	return out, rows.Err()
}

func futuresCommodityPrefix(code string) string {
	s := strings.ToUpper(strings.TrimSpace(code))
	if idx := strings.Index(s, "ZL."); idx > 0 {
		return s[:idx]
	}
	s = strings.TrimSuffix(s, "0")
	var b strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r)
		} else {
			break
		}
	}
	return b.String()
}

func loadFuturesCurve(ctx context.Context, store *storage.Store, commodityCode, targetDate string, cutoff time.Time) ([]indicators.FuturesContractPoint, error) {
	if commodityCode == "" {
		return nil, nil
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT c.instrument_id, i.code, COALESCE(i.name, i.code), COALESCE(c.contract_month, '')
		  FROM market_futures_contract c
		  JOIN market_instrument i ON i.id = c.instrument_id
		 WHERE UPPER(COALESCE(c.commodity_code, '')) = ?
		   AND COALESCE(c.contract_kind, '') = 'listed'
		   AND LENGTH(COALESCE(c.contract_month, '')) = 6
		   AND (c.last_trade_date IS NULL OR c.last_trade_date = '' OR c.last_trade_date >= ?)
		 ORDER BY c.contract_month ASC
	`, strings.ToUpper(commodityCode), targetDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type meta struct {
		id    int64
		code  string
		name  string
		month string
	}
	metas := []meta{}
	byID := map[int64]meta{}
	ids := []int64{}
	for rows.Next() {
		var m meta
		if err := rows.Scan(&m.id, &m.code, &m.name, &m.month); err != nil {
			return nil, err
		}
		metas = append(metas, m)
		byID[m.id] = m
		ids = append(ids, m.id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return nil, err
	}

	// 取目标日（或最近 3 个自然日内最新有效交易日）各合约收盘与持仓。
	minDate := targetDate
	if parsed, e := time.Parse(time.DateOnly, targetDate); e == nil {
		minDate = parsed.AddDate(0, 0, -5).Format(time.DateOnly)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	barArgs := make([]any, 0, len(ids)+3)
	for _, id := range ids {
		barArgs = append(barArgs, id)
	}
	barArgs = append(barArgs, minDate, targetDate, cutoff)

	barRows, err := store.OLAP.DB.QueryContext(ctx, fmt.Sprintf(`
		SELECT instrument_id, close
		FROM (
			SELECT instrument_id, close, bar_date, fetched_at
			FROM market_bar
			WHERE instrument_id IN (%s) AND freq = 'futures_day'
			  AND bar_date >= CAST(? AS DATE) AND bar_date <= CAST(? AS DATE)
			  AND fetched_at <= ? AND close > 0
			QUALIFY row_number() OVER (PARTITION BY instrument_id ORDER BY bar_date DESC, fetched_at DESC) = 1
		)
	`, placeholders), barArgs...)
	if err != nil {
		return nil, err
	}
	defer barRows.Close()
	closes := map[int64]float64{}
	for barRows.Next() {
		var id int64
		var c float64
		if err := barRows.Scan(&id, &c); err == nil {
			closes[id] = c
		}
	}

	oiRows, err := store.OLAP.DB.QueryContext(ctx, fmt.Sprintf(`
		SELECT instrument_id, COALESCE(open_interest, 0)
		FROM (
			SELECT instrument_id, open_interest, trade_date, fetched_at
			FROM market_futures_daily_detail
			WHERE instrument_id IN (%s)
			  AND trade_date >= CAST(? AS DATE) AND trade_date <= CAST(? AS DATE)
			  AND fetched_at <= ?
			QUALIFY row_number() OVER (PARTITION BY instrument_id ORDER BY trade_date DESC, fetched_at DESC) = 1
		)
	`, placeholders), barArgs...)
	oi := map[int64]float64{}
	if err == nil {
		defer oiRows.Close()
		for oiRows.Next() {
			var id int64
			var v float64
			if err := oiRows.Scan(&id, &v); err == nil {
				oi[id] = v
			}
		}
	}

	// 若同一到期月有带交易所后缀与不带后缀重复记录，优先保留持仓或带后缀的。
	byMonth := map[string]indicators.FuturesContractPoint{}
	for _, m := range metas {
		c, ok := closes[m.id]
		if !ok || c <= 0 {
			continue
		}
		pt := indicators.FuturesContractPoint{
			Code:          m.code,
			Name:          m.name,
			ContractMonth: m.month,
			Close:         c,
			OpenInterest:  oi[m.id],
		}
		if prev, exists := byMonth[m.month]; !exists || pt.OpenInterest > prev.OpenInterest || (pt.OpenInterest == prev.OpenInterest && strings.Contains(pt.Code, ".")) {
			byMonth[m.month] = pt
		}
	}
	out := make([]indicators.FuturesContractPoint, 0, len(byMonth))
	for _, pt := range byMonth {
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ContractMonth < out[j].ContractMonth })
	return out, nil
}

func loadValuationHistory(ctx context.Context, store *storage.Store, code, targetDate string, cutoff time.Time) ([]indicators.ValuationPoint, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT CAST(v.as_of_date AS VARCHAR), v.pb, v.pe_ttm, v.dividend_yield
		FROM valuation_snapshot v
		JOIN market_instrument i ON i.id = v.instrument_id
		WHERE i.code = ? AND v.as_of_date <= CAST(? AS DATE) AND v.created_at <= ?
		QUALIFY row_number() OVER (PARTITION BY v.as_of_date ORDER BY v.created_at DESC, v.id DESC) = 1
		ORDER BY v.as_of_date ASC
	`, code, targetDate, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indicators.ValuationPoint
	for rows.Next() {
		var d string
		var pb, pe, div sql.NullFloat64
		if err := rows.Scan(&d, &pb, &pe, &div); err != nil {
			return nil, err
		}
		if len(d) >= 10 {
			d = d[:10]
		}
		pt := indicators.ValuationPoint{AsOfDate: d}
		if pb.Valid && pb.Float64 > 0 {
			v := math.Round(pb.Float64*100) / 100
			pt.PB = &v
		}
		if pe.Valid {
			v := math.Round(pe.Float64*100) / 100
			pt.PETTM = &v
		}
		if div.Valid {
			v := math.Round(div.Float64*100) / 100
			pt.DividendYield = &v
		}
		out = append(out, pt)
	}
	return out, rows.Err()
}

func loadRecentFinancials(ctx context.Context, store *storage.Store, code, targetDate string, cutoff time.Time, limit int) ([]CyclicalFinancialPoint, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `
		SELECT CAST(report_period AS VARCHAR), CAST(as_of_date AS VARCHAR),
		       revenue, net_profit, operating_cashflow, roe, gross_margin, debt_ratio
		FROM (
			SELECT f.report_period, f.as_of_date, f.revenue, f.net_profit, f.operating_cashflow,
			       f.roe, f.gross_margin, f.debt_ratio
			FROM fundamental_snapshot f
			JOIN market_instrument i ON i.id = f.instrument_id
			WHERE i.code = ? AND f.as_of_date <= CAST(? AS DATE) AND f.created_at <= ?
			QUALIFY row_number() OVER (PARTITION BY f.report_period ORDER BY f.as_of_date DESC, f.created_at DESC, f.id DESC) = 1
			ORDER BY f.report_period DESC
			LIMIT ?
		)
		ORDER BY report_period DESC
	`, code, targetDate, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CyclicalFinancialPoint
	for rows.Next() {
		var p CyclicalFinancialPoint
		var rev, np, ocf, roe, gm, dr sql.NullFloat64
		if err := rows.Scan(&p.ReportPeriod, &p.AsOfDate, &rev, &np, &ocf, &roe, &gm, &dr); err != nil {
			return nil, err
		}
		if len(p.ReportPeriod) >= 10 {
			p.ReportPeriod = p.ReportPeriod[:10]
		}
		if len(p.AsOfDate) >= 10 {
			p.AsOfDate = p.AsOfDate[:10]
		}
		p.Revenue = nullFloatPtr(rev)
		p.NetProfit = nullFloatPtr(np)
		p.OperatingCashflow = nullFloatPtr(ocf)
		p.ROE = nullFloatPtr(roe)
		p.GrossMargin = nullFloatPtr(gm)
		p.DebtRatio = nullFloatPtr(dr)
		out = append(out, p)
	}
	return out, rows.Err()
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid || math.IsNaN(v.Float64) || math.IsInf(v.Float64, 0) {
		return nil
	}
	x := math.Round(v.Float64*100) / 100
	return &x
}

func loadRecentCyclicalNotices(ctx context.Context, store *storage.Store, codes []string, targetDate string, cutoff time.Time) []string {
	if len(codes) == 0 {
		return []string{}
	}
	since := targetDate
	if t, err := time.Parse(time.DateOnly, targetDate); err == nil {
		since = t.AddDate(0, 0, -3).Format(time.DateOnly)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(codes)), ",")
	args := make([]any, 0, len(codes)+3)
	for _, c := range codes {
		args = append(args, c)
	}
	args = append(args, since, targetDate, cutoff.Format(time.RFC3339Nano))

	rows, err := store.OLTP.Reader.QueryContext(ctx, fmt.Sprintf(`
		SELECT code, disclosure_day, COALESCE(title, '')
		  FROM company_disclosure
		 WHERE code IN (%s)
		   AND disclosure_day >= ? AND disclosure_day <= ?
		   AND julianday(fetched_at) <= julianday(?)
		   AND kind IN ('report', 'correction', 'operating')
		 ORDER BY disclosure_day DESC, id DESC
		 LIMIT 8
	`, placeholders), args...)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var code, day, title string
		if err := rows.Scan(&code, &day, &title); err == nil && title != "" {
			out = append(out, fmt.Sprintf("%s %s：%s", day, code, title))
		}
	}
	return out
}

func loadPrevTermStructure(ctx context.Context, store *storage.Store, topicCode, tradeDate string) string {
	var prev string
	_ = store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(term_structure, '')
		  FROM cyclical_daily_metrics
		 WHERE topic_code = ? AND trade_date < ?
		 ORDER BY trade_date DESC
		 LIMIT 1
	`, topicCode, tradeDate).Scan(&prev)
	return prev
}

func loadCyclicalMetricsJobConfig(ctx context.Context, store *storage.Store) (bool, int) {
	cooldown := 5
	var raw string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(config, '{}') FROM job_definition WHERE code = ?`, CyclicalMetricsJobCode).Scan(&raw); err != nil {
		return false, cooldown
	}
	if resolved, err := store.Blobs.Resolve(raw); err == nil {
		raw = resolved
	}
	var cfg struct {
		EventTriggerEnabled bool `json:"event_trigger_enabled"`
		CooldownTradingDays int  `json:"cooldown_trading_days"`
	}
	_ = json.Unmarshal([]byte(raw), &cfg)
	if cfg.CooldownTradingDays > 0 {
		cooldown = cfg.CooldownTradingDays
	}
	return cfg.EventTriggerEnabled, cooldown
}

func hasHighSeveritySignal(signals []indicators.CyclicalSignal) bool {
	return slices.ContainsFunc(signals, func(s indicators.CyclicalSignal) bool {
		return s.Severity == "high"
	})
}

func cyclicalInCooldown(ctx context.Context, store *storage.Store, topicCode, tradeDate string, cooldownDays int) bool {
	if cooldownDays <= 0 {
		return false
	}
	var lastDate string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(trade_date), '') FROM cyclical_cycle_report WHERE topic_code = ? AND trade_date <= ?
	`, topicCode, tradeDate).Scan(&lastDate); err != nil || lastDate == "" {
		return false
	}
	var openDays int
	if err := store.OLAP.DB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM market_trading_day
		 WHERE is_open = true AND trade_date > CAST(? AS DATE) AND trade_date <= CAST(? AS DATE)
	`, lastDate, tradeDate).Scan(&openDays); err == nil && openDays > 0 {
		return openDays < cooldownDays
	}
	t1, e1 := time.Parse(time.DateOnly, lastDate)
	t2, e2 := time.Parse(time.DateOnly, tradeDate)
	if e1 != nil || e2 != nil {
		return false
	}
	return int(t2.Sub(t1).Hours()/24) < cooldownDays
}

func stringFromAny(v any) string {
	s, _ := v.(string)
	return s
}
