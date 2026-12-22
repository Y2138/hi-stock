package indicators

import (
	"fmt"
	"math"
	"sort"
)

// 主题研究确定性指标口径。
//
// 对应 specs/主题研究/评审说明.md 第 2 节「计算口径优化」：
//   - 本地 DuckDB 行情已是标准 float64，不再要求成交额单位自证与有理数交叉相乘；
//   - 缺项写入 DataGaps 显式记录，但不粗暴卡死其他可算指标；
//   - 技术趋势分仅作短期技术观察指标，不单独作入场门禁。
//
// 费用口径固定为买 15bp、卖 20bp。
const (
	topicBuyCostRate  = 0.0015
	topicSellCostRate = 0.0020

	// topicWindowBars 是强压力位回看窗口（250 交易日）。
	topicWindowBars = 250
	// topicDenseVolumeRatio 是放量密集区的成交量倍数阈值（相对此前 20 日均量）。
	topicDenseVolumeRatio = 1.5
	// topicDenseMinDays 是放量密集区的最少连续交易日。
	topicDenseMinDays = 3
	// topicResonanceATR 是压力位与密集区中枢「共振」的 ATR14 倍数。
	topicResonanceATR = 0.5
	// topicOverRangePct 是目标距离超过该比例时的超量程提示。
	topicOverRangePct = 0.25
	// topicFractalBufferATR 是确认低点支撑下移的 ATR14 缓冲倍数。
	topicFractalBufferATR = 0.5
)

// TopicBar 是主题研究指标所需的单根日线。
//
// 缺失的成交量以零表示，不可删除整行后拼接放量区间。
type TopicBar struct {
	Date   string  `json:"date"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume"`
}

// SupportLevel 是一档参考支撑及其扣费盈亏比。
type SupportLevel struct {
	// Kind 为支撑来源：confirmed_low / low20 / ma60。
	Kind  string  `json:"kind"`
	Label string  `json:"label"`
	Price float64 `json:"price"`
	// Buffer 是确认低点额外下移的 ATR14 缓冲（其余档为 0）。
	Buffer float64 `json:"buffer"`
	// Target 为该支撑对应的强压力位目标（无目标时为 nil）。
	Target *float64 `json:"target"`
	// Gain 是扣卖出费后的净收益（T*0.998 - 买入成本价）。
	Gain float64 `json:"gain"`
	// Risk 是买入成本价减扣卖出费后的支撑价。
	Risk float64 `json:"risk"`
	// RR 是扣费盈亏比，Risk>0 且 Gain>0 时才有值。
	RR *float64 `json:"rr"`
}

// TopicMetricsResult 是单个标的的主题研究确定性指标结果。
type TopicMetricsResult struct {
	// TradeDate 是实际采用的最后一根 K 线日期。
	TradeDate string  `json:"trade_date"`
	Close     float64 `json:"close"`
	// MA20 / MA60 / ATR14 / L20 / H20 缺项时为 nil。
	MA20       *float64 `json:"ma20"`
	MA60       *float64 `json:"ma60"`
	ATR14      *float64 `json:"atr14"`
	Low20      *float64 `json:"low20"`
	High20     *float64 `json:"high20"`
	MAPosition string   `json:"ma_position"`
	TechScore  *int     `json:"tech_score"`
	// VolumeRatio 是最新成交量相对此前 20 日均量的倍数，即量能项 E 的输入。
	VolumeRatio *float64 `json:"volume_ratio"`
	// IndustryReturn20 / IndustryReturn60 是行业 20/60 日涨跌幅，即相对强弱项 F 的输入。
	IndustryReturn20 *float64 `json:"industry_return_20"`
	IndustryReturn60 *float64 `json:"industry_return_60"`
	ResistanceTarget *float64 `json:"resistance_target"`
	ResistanceKind   string   `json:"resistance_kind"`
	TargetOpen       bool     `json:"target_open"`
	OverRange        bool     `json:"over_range"`
	// Resonance 表示强压力位与放量密集区中枢相距不足 0.5*ATR14。
	Resonance      bool           `json:"resonance"`
	SupportLevels  []SupportLevel `json:"support_levels"`
	DataGaps       []string       `json:"data_gaps"`
	IndustryGapped []string       `json:"industry_gaps"`
}

// ComputeTopicMetrics 计算单个标的的主题研究确定性指标。
//
// stockBars 与 industryBars 都必须按日期升序；targetDate 为空时取股票最后一根 K 线。
// 行业收盘只用于技术趋势分的相对强弱项，缺失时该项记 0 并写入缺口，不阻断个股指标。
func ComputeTopicMetrics(stockBars, industryBars []TopicBar, targetDate string) TopicMetricsResult {
	result := TopicMetricsResult{
		SupportLevels:  []SupportLevel{},
		DataGaps:       []string{},
		IndustryGapped: []string{},
	}

	stock := normalizeTopicBars(stockBars)
	industry := normalizeTopicBars(industryBars)

	stock = sliceThrough(stock, targetDate)
	if len(stock) == 0 {
		result.DataGaps = append(result.DataGaps, "股票日线在目标日前没有可用 K 线")
		result.TargetOpen = true
		return result
	}
	last := stock[len(stock)-1]
	result.TradeDate = last.Date
	result.Close = last.Close
	if last.Volume <= 0 {
		result.DataGaps = append(result.DataGaps, fmt.Sprintf("%s 成交量缺失或非正，放量密集区无法识别", last.Date))
	}
	if !isFinite(last.Close) || last.Close <= 0 {
		result.DataGaps = append(result.DataGaps, fmt.Sprintf("%s 收盘价非有限或非正，价格类指标不可用", last.Date))
		result.TargetOpen = true
		return result
	}

	closeSeries := topicCloses(stock)
	result.MA20 = trailingMean(closeSeries, 20)
	result.MA60 = trailingMean(closeSeries, 60)
	result.ATR14 = topicATR(stock, 14)
	if result.ATR14 == nil {
		result.DataGaps = append(result.DataGaps, "ATR14 需要至少 15 根 K 线，当前不足")
	}

	window20 := lastN(stock, 20)
	if len(window20) == 20 {
		low := window20[0].Low
		high := window20[0].High
		for _, bar := range window20[1:] {
			low = math.Min(low, bar.Low)
			high = math.Max(high, bar.High)
		}
		result.Low20 = float64Pointer(low)
		result.High20 = float64Pointer(high)
	} else {
		result.DataGaps = append(result.DataGaps, fmt.Sprintf("20 日高低点需要 20 根 K 线，实际 %d 根", len(window20)))
	}

	result.MAPosition = describeMAPosition(last.Close, result.MA20, result.MA60)
	if result.MA20 == nil || result.MA60 == nil {
		result.DataGaps = append(result.DataGaps, "均线位置需要 MA20 与 MA60，当前不足 60 根收盘")
	}

	result.computeTechScore(stock, industry, last.Date)

	result.computeResistance(stock)

	result.SupportLevels = computeSupportLevels(stock, result)
	return result
}

// computeTechScore 写入技术趋势分（1–100）。
//
// W = 0.25A + 0.20B + 0.20D + 0.10E + 0.25F，S = 1 + floor(99W + 0.5)。
// 缺少 61 日股票/行业收盘或 H20==L20 时置 nil 并记录缺项。
func (result *TopicMetricsResult) computeTechScore(stock, industry []TopicBar, tradeDate string) {
	if result.Close <= 0 || result.MA20 == nil || result.MA60 == nil {
		result.DataGaps = append(result.DataGaps, "技术趋势分需要至少 60 根股票收盘，当前不足")
		return
	}
	if len(stock) < 61 {
		result.DataGaps = append(result.DataGaps, "技术趋势分需要 61 根股票收盘，当前不足")
		return
	}
	if result.Low20 == nil || result.High20 == nil {
		result.DataGaps = append(result.DataGaps, "技术趋势分需要 20 日高低点，当前不足")
		return
	}
	if *result.High20 == *result.Low20 {
		result.DataGaps = append(result.DataGaps, "H20==L20，位置项无法计算，技术趋势分置空")
		return
	}

	industry = sliceThrough(industry, tradeDate)
	if len(industry) < 61 {
		result.IndustryGapped = append(result.IndustryGapped,
			fmt.Sprintf("行业收盘不足 61 根（实际 %d 根），相对强弱项 F 记 0", len(industry)))
	}

	closeValue := result.Close
	m20 := *result.MA20
	m60 := *result.MA60
	h20 := *result.High20
	l20 := *result.Low20

	a := clip01((closeValue/m60 - 1 + 0.10) / 0.20)
	b := clip01((m20/m60 - 1 + 0.05) / 0.10)
	position := (closeValue - l20) / (h20 - l20)
	d := clip01(1 - math.Abs(position-0.60)/0.40)

	// 量能项用最新成交量相对「此前 20 日均量」（不含当日），避免当日放量稀释自身倍数。
	volumeRatio := 1.0
	prior := stock[:len(stock)-1]
	window20 := lastN(prior, 20)
	volumeSum := 0.0
	for _, bar := range window20 {
		volumeSum += bar.Volume
	}
	avgVolume := 0.0
	if len(window20) > 0 {
		avgVolume = volumeSum / float64(len(window20))
	}
	latestVolume := stock[len(stock)-1].Volume
	if avgVolume > 0 && latestVolume > 0 {
		volumeRatio = latestVolume / avgVolume
		result.VolumeRatio = float64Pointer(volumeRatio)
	} else {
		result.DataGaps = append(result.DataGaps, "近 20 日或最新成交量缺失，量能项 E 按中性处理")
	}
	e := clip01(1 - math.Abs(volumeRatio-1.20)/1.20)

	f := 0.0
	if len(industry) >= 61 {
		industryNow := industry[len(industry)-1].Close
		industry20 := industry[len(industry)-21].Close
		industry60 := industry[len(industry)-61].Close
		if industryNow > 0 && industry20 > 0 && industry60 > 0 {
			r20 := industryNow/industry20 - 1
			r60 := industryNow/industry60 - 1
			result.IndustryReturn20 = float64Pointer(r20)
			result.IndustryReturn60 = float64Pointer(r60)
			f = 0.5*clip01((r20+0.10)/0.20) + 0.5*clip01((r60+0.20)/0.40)
		} else {
			result.IndustryGapped = append(result.IndustryGapped, "行业收盘基准价非正，相对强弱项 F 记 0")
		}
	}

	weighted := 0.25*a + 0.20*b + 0.20*d + 0.10*e + 0.25*f
	score := 1 + int(math.Floor(99*weighted+0.5))
	result.TechScore = intPointer(score)
}

// StrongResistance 以升序、同基准的已完成历史日线（不含今日）寻找现价上方最近强压力。
// 缺交易日由调用方保留零值占位。没有可核目标时返回 0 和空串，不外推新高。
func StrongResistance(bars []TopicBar, price float64) (target float64, basis, evidence string) {
	if !isFinite(price) || price <= 0 {
		return
	}
	window := lastN(bars, topicWindowBars)
	previousDate := ""
	for _, b := range window {
		if b.Date == "" {
			continue
		}
		if b.Date <= previousDate {
			return
		}
		previousDate = b.Date
	}
	// 区间内的普通局部峰不单独作目标：必须在形成时突破此前窗口高点。
	var peak float64
	for i, b := range window {
		if !validHigh(b) || b.High <= peak {
			continue
		}
		peak = b.High
		level := math.Round(peak*100) / 100
		if i < 2 || !validHigh(window[i-2]) || !validHigh(window[i-1]) || !isFinite(level) || level <= price || target != 0 && level >= target {
			continue
		}
		if confirmedHigh(window, i) {
			target, basis = level, "前高"
			evidence = fmt.Sprintf("%s 突破此前窗口高点，前后各两日最高价均较低，%s 确认前高 %.2f", b.Date, window[i+2].Date, level)
		} else if i+2 >= len(window) && (i+1 == len(window) || validHigh(window[i+1]) && window[i+1].High <= peak) {
			target, basis = level, "新高"
			evidence = fmt.Sprintf("%s 已完成日线最高价 %.2f，突破此前窗口高点，未外推", b.Date, level)
		}
	}
	forDenseRuns(window, func(run []TopicBar) {
		center := math.Round(denseVWAP(run)*100) / 100
		if isFinite(center) && center > price && (target == 0 || center < target) {
			target, basis = center, "连续放量交易日价格中枢"
			evidence = fmt.Sprintf("%s 至 %s 连续 %d 日成交量均≥各自此前20日均量的 %g 倍，成交量加权典型价中枢 %.2f", run[0].Date, run[len(run)-1].Date, len(run), topicDenseVolumeRatio, center)
		}
	})
	return
}

func validHigh(b TopicBar) bool {
	return b.Date != "" && b.High > 0 && isFinite(b.High) && b.High >= b.Close && b.High >= b.Low && b.High >= b.Open
}

func confirmedHigh(window []TopicBar, i int) bool {
	if i < 2 || i+2 >= len(window) || !validHigh(window[i]) {
		return false
	}
	for j := i - 2; j <= i+2; j++ {
		if j != i && (!validHigh(window[j]) || window[j].High >= window[i].High) {
			return false
		}
	}
	return true
}

func forDenseRuns(window []TopicBar, visit func([]TopicBar)) {
	for start := 20; start < len(window); {
		end := start
		for end < len(window) && denseVolumeAt(window, end) {
			end++
		}
		if end-start >= topicDenseMinDays {
			visit(window[start:end])
		}
		start = end + 1
	}
}

// computeResistance 在 250 交易日窗口内寻找高于现价的最近强压力位。
//
// 强压力位只有两类：确认前高、连续放量密集区 VWAP。取高于现价且距离现价最近的一处；
// 均线与震荡高低点不作目标。
func (result *TopicMetricsResult) computeResistance(stock []TopicBar) {
	price := result.Close
	window := lastN(stock, topicWindowBars)
	anchor := window[len(window)-1].Date

	type candidate struct {
		kind   string
		price  float64
		label  string
		source string
	}

	candidates := make([]candidate, 0, 2)

	// 1. 确认前高：H(j) > H(j-2), H(j-1), H(j+1), H(j+2) 且 j+2 <= t。
	var highestConfirmed *float64
	for index := 2; index+2 < len(window); index++ {
		high := window[index].High
		if confirmedHigh(window, index) {
			if highestConfirmed == nil || high > *highestConfirmed {
				highestConfirmed = float64Pointer(high)
			}
		}
	}
	if highestConfirmed != nil && *highestConfirmed > price {
		candidates = append(candidates, candidate{
			kind:   "prior_high",
			price:  *highestConfirmed,
			label:  "确认前高",
			source: anchor,
		})
	}

	// 2. 放量密集区：连续 >=3 日每日成交量 >= 1.5 * 此前 20 日均量。
	var highestDense *float64
	forDenseRuns(window, func(run []TopicBar) {
		vwap := denseVWAP(run)
		if isFinite(vwap) && (highestDense == nil || vwap > *highestDense) {
			highestDense = float64Pointer(vwap)
		}
	})
	if highestDense != nil && *highestDense > price {
		candidates = append(candidates, candidate{
			kind:   "dense_vwap",
			price:  *highestDense,
			label:  "放量密集区中枢",
			source: anchor,
		})
	}

	if len(candidates) == 0 {
		result.TargetOpen = true
		result.ResistanceKind = ""
		return
	}

	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].price < candidates[j].price })
	nearest := candidates[0]
	result.ResistanceTarget = float64Pointer(nearest.price)
	result.ResistanceKind = nearest.kind

	if result.ATR14 != nil && len(candidates) > 1 {
		gap := candidates[1].price - candidates[0].price
		if gap > 0 && gap < topicResonanceATR*(*result.ATR14) {
			result.Resonance = true
		}
	}

	if (nearest.price-price)/price > topicOverRangePct {
		result.OverRange = true
	}

	if result.ATR14 != nil && price >= nearest.price-topicResonanceATR*(*result.ATR14) {
		// 现价已贴近强压力位：仍保留该处为目标，由调用方提示不得越过它取更远目标。
		result.Resonance = true
	}
}

// computeSupportLevels 输出多档参考支撑与扣费盈亏比。
func computeSupportLevels(stock []TopicBar, result TopicMetricsResult) []SupportLevel {
	price := result.Close
	levels := make([]SupportLevel, 0, 3)

	appendLevel := func(kind, label string, levelPrice, buffer float64) {
		if !isFinite(levelPrice) || levelPrice <= 0 || levelPrice >= price {
			return
		}
		entry := SupportLevel{Kind: kind, Label: label, Price: levelPrice, Buffer: buffer}
		if result.ResistanceTarget != nil {
			cost := price * (1 + topicBuyCostRate)
			gain := *result.ResistanceTarget*(1-topicSellCostRate) - cost
			risk := cost - levelPrice*(1-topicSellCostRate)
			entry.Gain = gain
			entry.Risk = risk
			entry.Target = float64Pointer(*result.ResistanceTarget)
			if gain > 0 && risk > 0 {
				entry.RR = float64Pointer(gain / risk)
			}
		}
		levels = append(levels, entry)
	}

	// 1. 最近确认低点（5 日分型低点）减 0.5*ATR14 缓冲。
	if low, ok := latestConfirmedLow(stock); ok {
		buffer := 0.0
		if result.ATR14 != nil {
			buffer = topicFractalBufferATR * (*result.ATR14)
		}
		appendLevel("confirmed_low", "最近确认低点", low-buffer, buffer)
	} else {
		result.DataGaps = append(result.DataGaps, "250 日窗口内没有满足 5 日分型的确认低点")
	}

	// 2. 近 20 日最低价。
	if result.Low20 != nil {
		appendLevel("low20", "20 日最低价", *result.Low20, 0)
	}

	// 3. MA60（仅低于现价时）。
	if result.MA60 != nil {
		appendLevel("ma60", "MA60", *result.MA60, 0)
	}

	sort.SliceStable(levels, func(i, j int) bool { return levels[i].Price > levels[j].Price })
	return levels
}

// latestConfirmedLow 返回最近一根满足 5 日分型低点的 Low。
func latestConfirmedLow(stock []TopicBar) (float64, bool) {
	window := lastN(stock, topicWindowBars)
	for index := len(window) - 3; index >= 2; index-- {
		low := window[index].Low
		if low < window[index-1].Low && low < window[index-2].Low &&
			low < window[index+1].Low && low < window[index+2].Low {
			return low, true
		}
	}
	return 0, false
}

// denseVolumeAt 判断 index 当日成交量是否达到此前 20 日均量的 1.5 倍。
func denseVolumeAt(bars []TopicBar, index int) bool {
	if index < 20 || index >= len(bars) {
		return false
	}
	b := bars[index]
	volume := b.Volume
	if !validHigh(b) || b.Low <= 0 || b.Close < b.Low || !isFinite(volume) || volume <= 0 {
		return false
	}
	sum := 0.0
	for back := index - 20; back < index; back++ {
		if bars[back].Date == "" || bars[back].Date >= bars[back+1].Date || !isFinite(bars[back].Volume) || bars[back].Volume <= 0 {
			return false
		}
		sum += bars[back].Volume
	}
	average := sum / 20
	return average > 0 && volume >= topicDenseVolumeRatio*average
}

// denseVWAP 计算区间的成交量加权典型价中枢。
func denseVWAP(bars []TopicBar) float64 {
	var numerator, denominator float64
	for _, bar := range bars {
		typical := (bar.High + bar.Low + bar.Close) / 3
		numerator += typical * bar.Volume
		denominator += bar.Volume
	}
	if denominator <= 0 {
		return 0
	}
	return numerator / denominator
}

// describeMAPosition 生成均线位置描述。
func describeMAPosition(price float64, ma20, ma60 *float64) string {
	if ma20 == nil && ma60 == nil {
		return ""
	}
	aboves := make([]string, 0, 2)
	belows := make([]string, 0, 2)
	if ma20 != nil {
		if price >= *ma20 {
			aboves = append(aboves, "MA20")
		} else {
			belows = append(belows, "MA20")
		}
	}
	if ma60 != nil {
		if price >= *ma60 {
			aboves = append(aboves, "MA60")
		} else {
			belows = append(belows, "MA60")
		}
	}
	switch {
	case len(belows) == 0:
		return "站上MA20/MA60"
	case len(aboves) == 0:
		return "位于MA20/MA60下方"
	default:
		return "站上" + aboves[0] + "/跌破" + belows[0]
	}
}

// topicATR 计算 14 日 TR 算术平均。
func topicATR(bars []TopicBar, period int) *float64 {
	if len(bars) < period+1 {
		return nil
	}
	sum := 0.0
	for index := len(bars) - period; index < len(bars); index++ {
		previousClose := bars[index-1].Close
		tr := math.Max(bars[index].High-bars[index].Low,
			math.Max(math.Abs(bars[index].High-previousClose), math.Abs(bars[index].Low-previousClose)))
		sum += tr
	}
	if !isFinite(sum) {
		return nil
	}
	return float64Pointer(sum / float64(period))
}

func topicCloses(bars []TopicBar) []float64 {
	closes := make([]float64, len(bars))
	for index, bar := range bars {
		closes[index] = bar.Close
	}
	return closes
}

func trailingMean(values []float64, period int) *float64 {
	if len(values) < period {
		return nil
	}
	sum := 0.0
	for _, value := range values[len(values)-period:] {
		sum += value
	}
	return float64Pointer(sum / float64(period))
}

func lastN(bars []TopicBar, count int) []TopicBar {
	if len(bars) <= count {
		return bars
	}
	return bars[len(bars)-count:]
}

func clip01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

func intPointer(value int) *int {
	return &value
}

// normalizeTopicBars 丢弃不合格记录并按日期升序排列。
func normalizeTopicBars(bars []TopicBar) []TopicBar {
	out := make([]TopicBar, 0, len(bars))
	for _, bar := range bars {
		if bar.Date == "" {
			continue
		}
		if !isFinite(bar.Open) || !isFinite(bar.High) || !isFinite(bar.Low) || !isFinite(bar.Close) {
			continue
		}
		out = append(out, bar)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// sliceThrough 截取日期不晚于 targetDate 的部分；targetDate 为空时原样返回。
func sliceThrough(bars []TopicBar, targetDate string) []TopicBar {
	if targetDate == "" {
		return bars
	}
	for index, bar := range bars {
		if bar.Date > targetDate {
			return bars[:index]
		}
	}
	return bars
}
