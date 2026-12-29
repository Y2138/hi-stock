package indicators

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// 周期研究确定性硬算指标（零 Token）。
// 口径见 specs/周期研究升级/评审说明.md 第 4 节。

// PriceWindowStats 是一条价格序列（商品主连或行业指数）在已存窗口内的确定性统计。
type PriceWindowStats struct {
	TradeDate  string   `json:"trade_date"`
	Close      float64  `json:"close"`
	Ret5D      *float64 `json:"ret_5d"`
	Ret20D     *float64 `json:"ret_20d"`
	Ret60D     *float64 `json:"ret_60d"`
	PctRank    *float64 `json:"pct_rank"`
	WindowDays int      `json:"window_days"`
	WindowLow  *float64 `json:"window_low"`
	WindowHigh *float64 `json:"window_high"`
	MA20       *float64 `json:"ma20"`
	MA60       *float64 `json:"ma60"`
	MAPosition string   `json:"ma_position"`
}

// FuturesContractPoint 是同一品种在目标日某一个上市合约的截面。
type FuturesContractPoint struct {
	Code          string  `json:"code"`
	Name          string  `json:"name"`
	ContractMonth string  `json:"contract_month"` // YYYYMM
	Close         float64 `json:"close"`
	OpenInterest  float64 `json:"open_interest"`
}

// TermStructureResult 是期货期限结构计算结果。
type TermStructureResult struct {
	Structure       string                 `json:"structure"` // backwardation / flat / contango / unknown
	NearCode        string                 `json:"near_code"`
	NearMonth       string                 `json:"near_month"`
	NearClose       *float64               `json:"near_close"`
	FarCode         string                 `json:"far_code"`
	FarMonth        string                 `json:"far_month"`
	FarClose        *float64               `json:"far_close"`
	MonthsApart     int                    `json:"months_apart"`
	SpreadPct       *float64               `json:"spread_pct"`
	RollYieldAnnual *float64               `json:"roll_yield_annual"`
	Curve           []FuturesContractPoint `json:"curve"`
	Note            string                 `json:"note"`
}

// SpreadPoint 是盘面利润剪刀差代理的单个交易日读数。
type SpreadPoint struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

// SpreadResult 是产业链盘面虚拟利润剪刀差代理计算结果。
type SpreadResult struct {
	Formula    string        `json:"formula"`
	Label      string        `json:"label"`
	Disclaimer string        `json:"disclaimer"`
	TradeDate  string        `json:"trade_date"`
	Value      *float64      `json:"value"`
	Delta20D   *float64      `json:"delta_20d"`
	PctRank    *float64      `json:"pct_rank"`
	Trend      string        `json:"trend"` // expanding / stable / compressing / unknown
	WindowDays int           `json:"window_days"`
	Series     []SpreadPoint `json:"series"`
	DataGaps   []string      `json:"data_gaps"`
}

// DivergenceResult 是股商背离度计算结果。
type DivergenceResult struct {
	State          string   `json:"state"` // bottom_divergence / top_divergence / aligned / unknown
	StockRet20D    *float64 `json:"stock_ret_20d"`
	CommodityRet20 *float64 `json:"commodity_ret_20d"`
	Spread20D      *float64 `json:"spread_20d"`
	StockRet60D    *float64 `json:"stock_ret_60d"`
	CommodityRet60 *float64 `json:"commodity_ret_60d"`
	Spread60D      *float64 `json:"spread_60d"`
	Note           string   `json:"note"`
}

// ValuationPoint 是单期估值快照。
type ValuationPoint struct {
	AsOfDate      string
	PB            *float64
	PETTM         *float64
	DividendYield *float64
}

// ValuationWindowStats 是已存估值快照窗口的统计（绝不把短期样本冒充多年分位）。
type ValuationWindowStats struct {
	AsOfDate      string   `json:"as_of_date"`
	PB            *float64 `json:"pb"`
	PETTM         *float64 `json:"pe_ttm"`
	DividendYield *float64 `json:"dividend_yield"`
	PBPctRank     *float64 `json:"pb_pct_rank"`
	MinPB         *float64 `json:"min_pb"`
	MaxPB         *float64 `json:"max_pb"`
	SampleCount   int      `json:"sample_count"`
	WindowStart   string   `json:"window_start"`
	WindowEnd     string   `json:"window_end"`
}

// CyclicalSignal 描述一条确定性异动信号。
type CyclicalSignal struct {
	Kind     string `json:"kind"`     // term_structure_flip / extreme_percentile / divergence / recent_disclosure
	Severity string `json:"severity"` // high / medium / info
	Label    string `json:"label"`
	Detail   string `json:"detail"`
}

// ComputePriceWindowStats 计算日线序列在已存窗口内的涨跌幅、分位与均线位置。
func ComputePriceWindowStats(bars []TopicBar, targetDate string) PriceWindowStats {
	series := sliceThrough(normalizeTopicBars(bars), targetDate)
	if len(series) == 0 {
		return PriceWindowStats{MAPosition: "unknown"}
	}
	last := series[len(series)-1]
	closes := topicCloses(series)
	out := PriceWindowStats{
		TradeDate:  last.Date,
		Close:      roundTo(last.Close, 4),
		WindowDays: len(series),
		MA20:       trailingMean(closes, 20),
		MA60:       trailingMean(closes, 60),
	}
	out.MAPosition = describeMAPosition(last.Close, out.MA20, out.MA60)
	if r := windowReturnPct(closes, 5); r != nil {
		out.Ret5D = r
	}
	if r := windowReturnPct(closes, 20); r != nil {
		out.Ret20D = r
	}
	if r := windowReturnPct(closes, 60); r != nil {
		out.Ret60D = r
	}
	low, high := closes[0], closes[0]
	lessOrEqual := 0
	for _, c := range closes {
		if c < low {
			low = c
		}
		if c > high {
			high = c
		}
		if c <= last.Close {
			lessOrEqual++
		}
	}
	out.WindowLow = float64Pointer(roundTo(low, 4))
	out.WindowHigh = float64Pointer(roundTo(high, 4))
	if len(closes) >= 2 {
		rank := roundTo(float64(lessOrEqual-1)/float64(len(closes)-1)*100, 1)
		out.PctRank = float64Pointer(rank)
	}
	return out
}

func windowReturnPct(closes []float64, lookback int) *float64 {
	if len(closes) <= lookback {
		return nil
	}
	base := closes[len(closes)-1-lookback]
	curr := closes[len(closes)-1]
	if !isFinite(base) || base <= 0 || !isFinite(curr) || curr <= 0 {
		return nil
	}
	return float64Pointer(roundTo((curr/base-1)*100, 2))
}

// ComputeTermStructure 根据目标日全部在市合约计算近远月期限结构与年化展期率。
func ComputeTermStructure(contracts []FuturesContractPoint) TermStructureResult {
	valid := make([]FuturesContractPoint, 0, len(contracts))
	for _, c := range contracts {
		if !isFinite(c.Close) || c.Close <= 0 {
			continue
		}
		if _, ok := parseContractMonth(c.ContractMonth); !ok {
			continue
		}
		valid = append(valid, c)
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].ContractMonth == valid[j].ContractMonth {
			return valid[i].Code < valid[j].Code
		}
		return valid[i].ContractMonth < valid[j].ContractMonth
	})
	res := TermStructureResult{
		Structure: "unknown",
		Curve:     valid,
	}
	if len(valid) < 2 {
		res.Note = "有效在市合约不足两个到期月，无法计算期限结构"
		return res
	}

	// 先找持仓最大的合约，或若未记录持仓则取最近合约作为近月基准。
	nearIdx := 0
	maxOI := valid[0].OpenInterest
	for i, c := range valid {
		if c.OpenInterest > maxOI {
			maxOI = c.OpenInterest
			nearIdx = i
		}
	}
	// 如果持仓最大的合约恰好是最后一个月，尝试以第一个有效合约作为近月。
	if nearIdx == len(valid)-1 {
		nearIdx = 0
	}
	near := valid[nearIdx]
	nearYM, _ := parseContractMonth(near.ContractMonth)

	// 在近月之后选月份差 >= 2 个月且持仓最高的活跃远月合约；若无 >=2 个月则退化取最后一个更远月。
	farIdx := -1
	farBestOI := -1.0
	for i := nearIdx + 1; i < len(valid); i++ {
		ym, _ := parseContractMonth(valid[i].ContractMonth)
		diff := ym - nearYM
		if diff < 2 {
			continue
		}
		if farIdx < 0 || valid[i].OpenInterest > farBestOI {
			farIdx = i
			farBestOI = valid[i].OpenInterest
		}
	}
	if farIdx < 0 {
		for i := len(valid) - 1; i > nearIdx; i-- {
			ym, _ := parseContractMonth(valid[i].ContractMonth)
			if ym > nearYM {
				farIdx = i
				break
			}
		}
	}
	// 若主力合约靠后且后面没有更远活跃合约，尝试向前找近月与之配对。
	if farIdx < 0 && nearIdx > 0 {
		farIdx = nearIdx
		nearIdx = 0
		near = valid[nearIdx]
		nearYM, _ = parseContractMonth(near.ContractMonth)
	}
	if farIdx < 0 || farIdx == nearIdx {
		res.Note = "缺少有效远月合约配对，无法计算期限结构"
		return res
	}
	far := valid[farIdx]
	farYM, _ := parseContractMonth(far.ContractMonth)
	monthsApart := farYM - nearYM
	if monthsApart <= 0 || far.Close <= 0 {
		res.Note = "近远月到期月差异常"
		return res
	}

	spreadPct := (near.Close - far.Close) / far.Close * 100
	annualRoll := spreadPct * (12.0 / float64(monthsApart))
	res.NearCode = near.Code
	res.NearMonth = near.ContractMonth
	res.NearClose = float64Pointer(roundTo(near.Close, 4))
	res.FarCode = far.Code
	res.FarMonth = far.ContractMonth
	res.FarClose = float64Pointer(roundTo(far.Close, 4))
	res.MonthsApart = monthsApart
	res.SpreadPct = float64Pointer(roundTo(spreadPct, 2))
	res.RollYieldAnnual = float64Pointer(roundTo(annualRoll, 2))
	switch {
	case annualRoll >= 2.0:
		res.Structure = "backwardation"
		res.Note = fmt.Sprintf("近强远弱（Back，%s 较 %s 升水 %.2f%%，年化 %.1f%%），通常对应现货趋紧或去库", near.Code, far.Code, spreadPct, annualRoll)
	case annualRoll <= -2.0:
		res.Structure = "contango"
		res.Note = fmt.Sprintf("远强近弱（Contango，%s 较 %s 贴水 %.2f%%，年化 %.1f%%），通常对应供应宽裕或累库", near.Code, far.Code, spreadPct, annualRoll)
	default:
		res.Structure = "flat"
		res.Note = fmt.Sprintf("期限结构平水（%s vs %s 价差 %.2f%%，年化 %.1f%%）", near.Code, far.Code, spreadPct, annualRoll)
	}
	return res
}

func parseContractMonth(ym string) (int, bool) {
	s := strings.TrimSpace(ym)
	if len(s) != 6 {
		return 0, false
	}
	y, err1 := strconv.Atoi(s[:4])
	m, err2 := strconv.Atoi(s[4:6])
	if err1 != nil || err2 != nil || y < 2000 || m < 1 || m > 12 {
		return 0, false
	}
	return y*12 + (m - 1), true
}

// ComputeSpreadSeries 计算产业链盘面虚拟利润剪刀差代理。
func ComputeSpreadSeries(formula string, legs map[string][]TopicBar, targetDate string) SpreadResult {
	res := SpreadResult{
		Formula:  formula,
		Trend:    "unknown",
		Series:   []SpreadPoint{},
		DataGaps: []string{},
	}
	switch formula {
	case "steel_margin":
		res.Label = "盘面虚拟吨钢毛利代理（RB - 1.6×I - 0.5×J）"
		res.Disclaimer = "基于期货主连收盘价按理论配比估算，不含废钢、电费、运费与板材溢价，非钢厂实际吨毛利。"
		return computeLinearSpread(res, legs, targetDate, []struct {
			code   string
			weight float64
		}{
			{"RBZL.SHF", 1.0},
			{"IZL.DCE", -1.6},
			{"JZL.DCE", -0.5},
		})
	case "mto_margin":
		res.Label = "盘面煤制烯烃价差代理（PP - 3×MA）"
		res.Disclaimer = "基于聚丙烯与甲醇期货主连收盘价估算，不含加工费与副产收益，非煤化工实际单吨利润。"
		return computeLinearSpread(res, legs, targetDate, []struct {
			code   string
			weight float64
		}{
			{"PPZL.DCE", 1.0},
			{"MAZL.CZC", -3.0},
		})
	default:
		return res
	}
}

func computeLinearSpread(res SpreadResult, legs map[string][]TopicBar, targetDate string, terms []struct {
	code   string
	weight float64
}) SpreadResult {
	byCode := make([]map[string]float64, len(terms))
	dateSets := make(map[string]int)
	for i, term := range terms {
		bars := sliceThrough(normalizeTopicBars(legs[term.code]), targetDate)
		if len(bars) == 0 {
			res.DataGaps = append(res.DataGaps, fmt.Sprintf("剪刀差缺少 %s 主连日线", term.code))
			return res
		}
		m := make(map[string]float64, len(bars))
		for _, b := range bars {
			m[b.Date] = b.Close
			dateSets[b.Date]++
		}
		byCode[i] = m
	}
	dates := make([]string, 0, len(dateSets))
	for d, cnt := range dateSets {
		if cnt == len(terms) {
			dates = append(dates, d)
		}
	}
	sort.Strings(dates)
	if len(dates) == 0 {
		res.DataGaps = append(res.DataGaps, "剪刀差各腿主连缺少共同交易日，无法对齐计算")
		return res
	}
	series := make([]SpreadPoint, 0, len(dates))
	vals := make([]float64, 0, len(dates))
	for _, d := range dates {
		v := 0.0
		for i, term := range terms {
			v += term.weight * byCode[i][d]
		}
		v = roundTo(v, 2)
		series = append(series, SpreadPoint{Date: d, Value: v})
		vals = append(vals, v)
	}
	last := series[len(series)-1]
	res.Series = series
	res.TradeDate = last.Date
	res.Value = float64Pointer(last.Value)
	res.WindowDays = len(series)
	if len(series) > 20 {
		prev := series[len(series)-21].Value
		delta := roundTo(last.Value-prev, 2)
		res.Delta20D = float64Pointer(delta)
		baseScale := math.Max(math.Abs(prev), 100.0)
		switch {
		case delta/baseScale >= 0.05:
			res.Trend = "expanding"
		case delta/baseScale <= -0.05:
			res.Trend = "compressing"
		default:
			res.Trend = "stable"
		}
	}
	if len(vals) >= 2 {
		le := 0
		for _, v := range vals {
			if v <= last.Value {
				le++
			}
		}
		res.PctRank = float64Pointer(roundTo(float64(le-1)/float64(len(vals)-1)*100, 1))
	}
	return res
}

// ComputeDivergence 对比股票/行业与商品主连在共同交易日上的 20/60 日涨跌差值。
func ComputeDivergence(stockBars, commodityBars []TopicBar, targetDate string) DivergenceResult {
	sBars := sliceThrough(normalizeTopicBars(stockBars), targetDate)
	cBars := sliceThrough(normalizeTopicBars(commodityBars), targetDate)
	if len(sBars) == 0 || len(cBars) == 0 {
		return DivergenceResult{State: "unknown", Note: "缺少对齐的股票或商品主连日线"}
	}
	sMap := make(map[string]TopicBar, len(sBars))
	for _, b := range sBars {
		sMap[b.Date] = b
	}
	var dates []string
	cMap := make(map[string]TopicBar, len(cBars))
	for _, b := range cBars {
		cMap[b.Date] = b
		if _, ok := sMap[b.Date]; ok {
			dates = append(dates, b.Date)
		}
	}
	sort.Strings(dates)
	if len(dates) < 21 {
		return DivergenceResult{State: "unknown", Note: fmt.Sprintf("共同交易日仅 %d 天，不足 21 天无法判定股商背离", len(dates))}
	}
	sCloses := make([]float64, len(dates))
	cCloses := make([]float64, len(dates))
	for i, d := range dates {
		sCloses[i] = sMap[d].Close
		cCloses[i] = cMap[d].Close
	}
	res := DivergenceResult{
		State:          "aligned",
		StockRet20D:    windowReturnPct(sCloses, 20),
		CommodityRet20: windowReturnPct(cCloses, 20),
		StockRet60D:    windowReturnPct(sCloses, 60),
		CommodityRet60: windowReturnPct(cCloses, 60),
	}
	if res.StockRet20D != nil && res.CommodityRet20 != nil {
		diff := roundTo(*res.StockRet20D-*res.CommodityRet20, 2)
		res.Spread20D = float64Pointer(diff)
	}
	if res.StockRet60D != nil && res.CommodityRet60 != nil {
		diff := roundTo(*res.StockRet60D-*res.CommodityRet60, 2)
		res.Spread60D = float64Pointer(diff)
	}

	// 检查商品是否处于近 20 日新低附近而股价未破近 20 日低点。
	recentS := sCloses[len(sCloses)-20:]
	recentC := cCloses[len(cCloses)-20:]
	sMin, cMin := recentS[0], recentC[0]
	for i := 1; i < len(recentS); i++ {
		if recentS[i] < sMin {
			sMin = recentS[i]
		}
		if recentC[i] < cMin {
			cMin = recentC[i]
		}
	}
	commodityAtLow := cCloses[len(cCloses)-1] <= cMin*1.01
	stockHolding := sCloses[len(sCloses)-1] >= sMin*1.03

	if res.CommodityRet20 != nil && res.Spread20D != nil {
		switch {
		case (*res.CommodityRet20 <= -5.0 && *res.Spread20D >= 6.0) || (commodityAtLow && stockHolding && *res.Spread20D >= 4.0):
			res.State = "bottom_divergence"
			res.Note = fmt.Sprintf("底部抗跌背离：商品 20 日 %.2f%%，标的/行业 %.2f%%（超额 %+.2f%%）", *res.CommodityRet20, *res.StockRet20D, *res.Spread20D)
		case *res.CommodityRet20 >= 8.0 && *res.Spread20D <= -6.0:
			res.State = "top_divergence"
			res.Note = fmt.Sprintf("高位滞涨背离：商品 20 日 %+.2f%%，标的/行业 %.2f%%（跑输 %.2f%%）", *res.CommodityRet20, *res.StockRet20D, *res.Spread20D)
		default:
			res.Note = fmt.Sprintf("股商基本同向：商品 20 日 %+.2f%%，标的/行业 %+.2f%%（差值 %+.2f%%）", *res.CommodityRet20, *res.StockRet20D, *res.Spread20D)
		}
	}
	return res
}

// ComputeValuationWindow 计算已存估值快照窗口统计，显式保留样本数量与起止日期。
func ComputeValuationWindow(points []ValuationPoint) ValuationWindowStats {
	valid := make([]ValuationPoint, 0, len(points))
	for _, p := range points {
		if p.AsOfDate == "" {
			continue
		}
		if p.PB == nil && p.PETTM == nil && p.DividendYield == nil {
			continue
		}
		valid = append(valid, p)
	}
	if len(valid) == 0 {
		return ValuationWindowStats{}
	}
	sort.Slice(valid, func(i, j int) bool { return valid[i].AsOfDate < valid[j].AsOfDate })
	last := valid[len(valid)-1]
	out := ValuationWindowStats{
		AsOfDate:      last.AsOfDate,
		PB:            last.PB,
		PETTM:         last.PETTM,
		DividendYield: last.DividendYield,
		SampleCount:   len(valid),
		WindowStart:   valid[0].AsOfDate,
		WindowEnd:     last.AsOfDate,
	}
	var pbs []float64
	for _, p := range valid {
		if p.PB != nil && isFinite(*p.PB) && *p.PB > 0 {
			pbs = append(pbs, *p.PB)
		}
	}
	if len(pbs) > 0 && last.PB != nil && isFinite(*last.PB) && *last.PB > 0 {
		minPB, maxPB := pbs[0], pbs[0]
		le := 0
		for _, v := range pbs {
			if v < minPB {
				minPB = v
			}
			if v > maxPB {
				maxPB = v
			}
			if v <= *last.PB {
				le++
			}
		}
		out.MinPB = float64Pointer(roundTo(minPB, 2))
		out.MaxPB = float64Pointer(roundTo(maxPB, 2))
		if len(pbs) >= 2 {
			out.PBPctRank = float64Pointer(roundTo(float64(le-1)/float64(len(pbs)-1)*100, 1))
		}
	}
	return out
}

// SanitizeTopicRR 修正 over_range 场景：远端目标距离超过 25% 时清空无实战意义的百倍扣费盈亏比。
func SanitizeTopicRR(m *TopicMetricsResult) {
	if m == nil || !m.OverRange {
		return
	}
	for i := range m.SupportLevels {
		m.SupportLevels[i].RR = nil
	}
}

// CyclicalSignalInput 汇总异动检测所需的确定性结果。
type CyclicalSignalInput struct {
	DriverMode      string
	CommodityCode   string
	PriceStats      PriceWindowStats
	TermStructure   TermStructureResult
	PrevStructure   string
	Spread          SpreadResult
	Divergence      DivergenceResult
	RecentDisclosed []string // 近 3 自然日重要公告摘要
}

// DetectCyclicalSignals 按 specs/周期研究升级/评审说明.md §4.7 检测 4 类确定性异动信号。
func DetectCyclicalSignals(in CyclicalSignalInput) []CyclicalSignal {
	signals := []CyclicalSignal{}

	// 1. 期限结构翻向
	if in.DriverMode == "futures" && in.PrevStructure != "" && in.PrevStructure != "unknown" &&
		in.TermStructure.Structure != "unknown" && in.TermStructure.Structure != in.PrevStructure {
		if (in.PrevStructure == "contango" && in.TermStructure.Structure == "backwardation") ||
			(in.PrevStructure == "backwardation" && in.TermStructure.Structure == "contango") {
			signals = append(signals, CyclicalSignal{
				Kind:     "term_structure_flip",
				Severity: "high",
				Label:    fmt.Sprintf("期限结构翻向（%s → %s）", in.PrevStructure, in.TermStructure.Structure),
				Detail:   in.TermStructure.Note,
			})
		}
	}

	// 2. 主连或剪刀差触及窗口极值（>=90% 或 <=10%）
	if in.PriceStats.PctRank != nil && in.PriceStats.WindowDays >= 40 {
		r := *in.PriceStats.PctRank
		if r >= 90 {
			signals = append(signals, CyclicalSignal{
				Kind:     "extreme_percentile",
				Severity: "medium",
				Label:    fmt.Sprintf("%s 价格触及窗口高位（%.0f%%）", in.CommodityCode, r),
				Detail:   fmt.Sprintf("最新收盘 %.2f，近 %d 交易日分位 %.1f%%", in.PriceStats.Close, in.PriceStats.WindowDays, r),
			})
		} else if r <= 10 {
			signals = append(signals, CyclicalSignal{
				Kind:     "extreme_percentile",
				Severity: "medium",
				Label:    fmt.Sprintf("%s 价格触及窗口低位（%.0f%%）", in.CommodityCode, r),
				Detail:   fmt.Sprintf("最新收盘 %.2f，近 %d 交易日分位 %.1f%%", in.PriceStats.Close, in.PriceStats.WindowDays, r),
			})
		}
	}
	if in.Spread.PctRank != nil && in.Spread.WindowDays >= 40 && in.Spread.Value != nil {
		r := *in.Spread.PctRank
		if r >= 90 || r <= 10 {
			dir := "高位"
			if r <= 10 {
				dir = "低位"
			}
			signals = append(signals, CyclicalSignal{
				Kind:     "extreme_percentile",
				Severity: "high",
				Label:    fmt.Sprintf("盘面剪刀差触及%s（%.0f%%）", dir, r),
				Detail:   fmt.Sprintf("%s 最新 %.2f（分位 %.1f%%）", in.Spread.Label, *in.Spread.Value, r),
			})
		}
	}

	// 3. 股商背离
	if in.Divergence.State == "bottom_divergence" {
		signals = append(signals, CyclicalSignal{
			Kind:     "divergence",
			Severity: "high",
			Label:    "底部抗跌背离",
			Detail:   in.Divergence.Note,
		})
	} else if in.Divergence.State == "top_divergence" {
		signals = append(signals, CyclicalSignal{
			Kind:     "divergence",
			Severity: "medium",
			Label:    "高位滞涨背离",
			Detail:   in.Divergence.Note,
		})
	}

	// 4. 近 3 日重要公告
	if len(in.RecentDisclosed) > 0 {
		signals = append(signals, CyclicalSignal{
			Kind:     "recent_disclosure",
			Severity: "info",
			Label:    fmt.Sprintf("近 3 日重要公告 %d 条", len(in.RecentDisclosed)),
			Detail:   strings.Join(in.RecentDisclosed, "；"),
		})
	}
	return signals
}

func roundTo(v float64, digits int) float64 {
	if !isFinite(v) {
		return 0
	}
	pow := math.Pow(10, float64(digits))
	return math.Round(v*pow) / pow
}
