package indicators

import (
	"fmt"
	"math"
	"testing"
)

// buildBars 生成按日升序的 K 线序列；bars 元素为 (high, low, close, volume)。
func buildBars(highs, lows, closes, volumes []float64) []TopicBar {
	count := len(closes)
	bars := make([]TopicBar, count)
	for index := 0; index < count; index++ {
		bars[index] = TopicBar{
			Date:   fmt.Sprintf("%04d", index),
			Open:   closes[index],
			High:   highs[index],
			Low:    lows[index],
			Close:  closes[index],
			Volume: volumes[index],
		}
	}
	return bars
}

// flatBars 生成平盘序列，价格为 price，波动幅度为 spread。
func flatBars(count int, price, spread, volume float64) []TopicBar {
	highs := make([]float64, count)
	lows := make([]float64, count)
	closes := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		highs[index] = price + spread
		lows[index] = price - spread
		closes[index] = price
		volumes[index] = volume
	}
	return buildBars(highs, lows, closes, volumes)
}

// rampBars 生成线性收盘序列，从 start 到 end。
func rampBars(count int, start, end, spread, volume float64) []TopicBar {
	highs := make([]float64, count)
	lows := make([]float64, count)
	closes := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		ratio := 0.0
		if count > 1 {
			ratio = float64(index) / float64(count-1)
		}
		closeValue := start + (end-start)*ratio
		closes[index] = closeValue
		highs[index] = closeValue + spread
		lows[index] = closeValue - spread
		volumes[index] = volume
	}
	return buildBars(highs, lows, closes, volumes)
}

func nearlyEqual(a, b, tolerance float64) bool {
	return math.Abs(a-b) <= tolerance
}

func TestComputeTopicMetricsTechScoreVectors(t *testing.T) {
	// 四个基准向量：全 0 → 1、全 1 → 100、全 0.5 → 51、给定样例 → 60。
	//
	// 逐项构造：均线位置由收盘数列落位，20 日位置由高低点落位，
	// 量能由最后一日成交量落位，行业相对强弱由行业收盘落位。
	cases := []struct {
		name     string
		stocks   []TopicBar
		industry []TopicBar
		wantA    float64
		wantB    float64
		wantD    float64
		wantE    float64
		wantF    float64
		want     int
	}{
		{
			// A=0（C 低于 M60 超过 10%）、B=0（M20 低于 M60 超过 5%）、D=0（p=1.0）、
			// E=0（量比 2.4）、F=0（行业 20/60 日跌幅均超阈值）。
			name:     "全0向量",
			stocks:   techScoreStocks(100, 95, 112, 80, 84, 2.4),
			industry: techScoreIndustry(100, 90, 80),
			wantA:    0, wantB: 0, wantD: 0, wantE: 0, wantF: 0,
			want: 1,
		},
		{
			// A=1（C 高于 M60 约 10%）、B=1（M20 高于 M60 超过 5%）、D=1（p=0.6）、
			// E=1（量比 1.2）、F=1（行业 20/60 日涨幅均超阈值）。
			name:     "全1向量",
			stocks:   techScoreStocks(110, 120, 100, 104, 114, 1.2),
			industry: techScoreIndustry(100, 109, 120),
			wantA:    1, wantB: 1, wantD: 1, wantE: 1, wantF: 1,
			want: 100,
		},
		{
			// A=0.5（C=M60）、B=0.5（M20=M60）、D=0.5（p=0.8）、E=0.5（量比 1.8）、F=0.5（行业持平）。
			name:     "全0.5向量",
			stocks:   techScoreStocks(100, 100, 100, 92, 102, 1.8),
			industry: techScoreIndustry(100, 100, 100),
			wantA:    0.5, wantB: 0.5, wantD: 0.5, wantE: 0.5, wantF: 0.5,
			want: 51,
		},
		{
			// A=0.7（C 高于 M60 4%）、B=0.5（M20=M60）、D=0.5（p=0.8）、
			// E=0.5（量比 1.8）、F=0.7（行业 20 日 +4%、60 日 +8%）。
			name:     "样例向量",
			stocks:   techScoreStocks(104, 100, 100, 96, 106, 1.8),
			industry: techScoreIndustry(100, 103.84615384615384, 108),
			wantA:    0.7, wantB: 0.5, wantD: 0.5, wantE: 0.5, wantF: 0.7,
			want: 60,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := ComputeTopicMetrics(testCase.stocks, testCase.industry, "")
			if *result.MA60 <= 0 {
				t.Fatalf("MA60 必须为正，实际 %f", *result.MA60)
			}
			got := topicScoreComponents(result)
			if !nearlyEqual(got.a, testCase.wantA, 1e-9) ||
				!nearlyEqual(got.b, testCase.wantB, 1e-9) ||
				!nearlyEqual(got.d, testCase.wantD, 1e-9) ||
				!nearlyEqual(got.e, testCase.wantE, 1e-9) ||
				!nearlyEqual(got.f, testCase.wantF, 1e-9) {
				t.Fatalf("分项 = %+v, want a=%.2f b=%.2f d=%.2f e=%.2f f=%.2f",
					got, testCase.wantA, testCase.wantB, testCase.wantD, testCase.wantE, testCase.wantF)
			}
			if result.TechScore == nil {
				t.Fatalf("TechScore = nil, gaps = %v", result.DataGaps)
			}
			if *result.TechScore != testCase.want {
				t.Fatalf("TechScore = %d, want %d", *result.TechScore, testCase.want)
			}
		})
	}
}

// topicComponents 是技术趋势分的五项与加权值。
type topicComponents struct {
	a, b, d, e, f, weighted float64
}

// topicScoreComponents 用与实现相同的公式复算五项分项，用于断言向量落位是否精准。
func topicScoreComponents(result TopicMetricsResult) topicComponents {
	a := clip01((result.Close/(*result.MA60) - 1 + 0.10) / 0.20)
	b := clip01((*result.MA20/(*result.MA60) - 1 + 0.05) / 0.10)
	position := (result.Close - *result.Low20) / (*result.High20 - *result.Low20)
	d := clip01(1 - math.Abs(position-0.60)/0.40)
	volumeRatio := 1.2
	if result.VolumeRatio != nil {
		volumeRatio = *result.VolumeRatio
	}
	e := clip01(1 - math.Abs(volumeRatio-1.20)/1.20)
	r20, r60 := 0.0, 0.0
	if result.IndustryReturn20 != nil {
		r20 = *result.IndustryReturn20
	}
	if result.IndustryReturn60 != nil {
		r60 = *result.IndustryReturn60
	}
	f := 0.5*clip01((r20+0.10)/0.20) + 0.5*clip01((r60+0.20)/0.40)
	weighted := 0.25*a + 0.20*b + 0.20*d + 0.10*e + 0.25*f
	return topicComponents{a: a, b: b, d: d, e: e, f: f, weighted: weighted}
}

// techScoreStocks 构造技术趋势分测试用股票 K 线（共 61 根）。
//
// 收盘数列：前 40 根为 price0、第 40..58 根为 priceB、最后两根为 close。
// MA20 窗口为最后 20 根（18 根 priceB + 2 根 close），MA60 窗口为全部 61 根，因此：
//
//	priceB = (20*ma20 - 2*close) / 18
//	price0 = (60*ma60 - 19*priceB - 2*close) / 40
//
// 20 日窗口内其余 K 线的高低点收缩到 close 附近，最后由倒数第三根落位 low20/high20，
// 保证位置项 p=(close-low20)/(high20-low20) 精确可控；末根成交量决定量比。
func techScoreStocks(close, ma20, ma60, low20, high20, volumeRatio float64) []TopicBar {
	// 最后 20 根为 18 根 priceB + 2 根 close，因此 MA20 = (18*priceB + 2*close)/20。
	priceB := (20*ma20 - 2*close) / 18
	// MA60 取最后 60 根（39 根 price0 + 19 根 priceB + 2 根 close），由 price0 对齐。
	price0 := (60*ma60 - 19*priceB - 2*close) / 39

	count := 61
	closes := make([]float64, count)
	highs := make([]float64, count)
	lows := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		switch {
		case index < 40:
			closes[index] = price0
		case index < count-2:
			closes[index] = priceB
		default:
			closes[index] = close
		}
		highs[index] = closes[index] + 1
		lows[index] = closes[index] - 1
		volumes[index] = 1000
	}
	// 20 日窗口（最后 20 根）统一落位到 low20/high20 区间，
	// 保证位置项 p=(close-low20)/(high20-low20) 精确可控。
	for index := count - 20; index < count; index++ {
		highs[index] = high20
		lows[index] = low20
	}
	volumes[count-1] = 1000 * volumeRatio
	return buildBars(highs, lows, closes, volumes)
}

// techScoreIndustry 构造行业收盘：61 根，index 0 为 base、index 40（即倒数第 21 根）为 mid、最后一根为 latest。
func techScoreIndustry(base, mid, latest float64) []TopicBar {
	count := 61
	closes := make([]float64, count)
	for index := range closes {
		closes[index] = base
	}
	closes[count-21] = mid
	closes[count-1] = latest
	highs := make([]float64, count)
	lows := make([]float64, count)
	volumes := make([]float64, count)
	for index := range closes {
		highs[index] = closes[index] + 1
		lows[index] = closes[index] - 1
		volumes[index] = 1000
	}
	return buildBars(highs, lows, closes, volumes)
}

func TestComputeTopicMetricsMissingBars(t *testing.T) {
	result := ComputeTopicMetrics(nil, nil, "2026-12-10")
	if result.TechScore != nil {
		t.Fatal("空行情的技术趋势分应为 nil")
	}
	if !result.TargetOpen {
		t.Fatal("空行情应标记目标开放")
	}
	if len(result.DataGaps) == 0 {
		t.Fatal("空行情必须显式记录缺口")
	}

	short := flatBars(30, 100, 1, 1000)
	shortResult := ComputeTopicMetrics(short, nil, "")
	if shortResult.MA20 == nil {
		t.Fatal("30 根应可算 MA20")
	}
	if shortResult.MA60 != nil {
		t.Fatal("30 根不应有 MA60")
	}
	if shortResult.TechScore != nil {
		t.Fatal("不足 61 根时技术趋势分应为 nil")
	}
	if len(shortResult.DataGaps) == 0 {
		t.Fatal("缺 MA60 必须记录缺口")
	}
}

func TestComputeTopicMetricsFlatRangeGap(t *testing.T) {
	// H20 == L20 时位置项不可算，技术趋势分置空。
	bars := flatBars(80, 100, 0, 1000)
	for index := range bars {
		bars[index].High = 100
		bars[index].Low = 100
	}
	result := ComputeTopicMetrics(bars, nil, "")
	if result.TechScore != nil {
		t.Fatal("H20==L20 时技术趋势分应为 nil")
	}
	joined := ""
	for _, gap := range result.DataGaps {
		joined += gap
	}
	if !contains(joined, "H20==L20") {
		t.Fatalf("缺口应说明 H20==L20，实际 %v", result.DataGaps)
	}
}

func TestStrongResistanceConfirmedAndNewHigh(t *testing.T) {
	bars := flatBars(12, 10, 1, 100)
	bars[2].High = 15
	bars[6].High = 12 // 普通区间震荡高点不作目标。
	bars[8].High = 17
	bars[11].High = 19
	for _, tc := range []struct {
		price, want float64
		basis, date string
	}{
		{10, 15, "前高", "0002"}, {15, 17, "前高", "0008"}, {17, 19, "新高", "0011"}, {19, 0, "", ""}, {math.NaN(), 0, "", ""},
	} {
		got, basis, why := StrongResistance(bars, tc.price)
		if got != tc.want || basis != tc.basis || !contains(why, tc.date) || got == 0 && why != "" {
			t.Fatalf("%+v: %v %s %s", tc, got, basis, why)
		}
	}
	bars[1] = TopicBar{}
	if target, _, _ := StrongResistance(bars[:5], 10); target != 0 {
		t.Fatal("缺少分型左侧确认")
	}
}

func TestStrongResistanceVolumeRequiresContinuousEvidence(t *testing.T) {
	bars := flatBars(27, 10, 1, 100)
	bars[2].High = 20
	for i := 20; i <= 22; i++ {
		bars[i].High = 14
		bars[i].Low = 12
		bars[i].Open = 13
		bars[i].Close = 13
		bars[i].Volume = 200
	}
	bars[22].Close = 14
	got, basis, why := StrongResistance(bars, 10)
	if got != 13.11 || basis != "连续放量交易日价格中枢" || !contains(why, "0020") || !contains(why, "0022") || !contains(why, "1.5") {
		t.Fatalf("%v %s %s", got, basis, why)
	}
	for _, i := range []int{12, 21} {
		old := bars[i]
		bars[i].Volume = 0
		if got, _, _ := StrongResistance(bars, 10); got != 20 {
			t.Fatalf("第 %d 日缺量仍拼出中枢: %v", i, got)
		}
		bars[i] = TopicBar{}
		if got, _, _ := StrongResistance(bars, 10); got != 20 {
			t.Fatalf("第 %d 日中断仍拼出中枢: %v", i, got)
		}
		bars[i] = old
	}
}

func TestComputeTopicMetricsPriorHighResistance(t *testing.T) {
	// 构造：前段抬高到 122 的确认前高，随后回落至现价 100。
	count := 120
	closes := make([]float64, count)
	highs := make([]float64, count)
	lows := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		closes[index] = 100
		highs[index] = 101
		lows[index] = 99
		volumes[index] = 1000
	}
	// 在 index 40 造一个孤立高点 122，两侧 41/42、38/39 依次降低。
	peaks := map[int]float64{40: 122, 41: 115, 42: 111, 38: 114, 39: 118}
	for index, high := range peaks {
		highs[index] = high
		closes[index] = high - 2
		lows[index] = high - 4
	}
	bars := buildBars(highs, lows, closes, volumes)

	result := ComputeTopicMetrics(bars, nil, "")
	if result.ResistanceTarget == nil {
		t.Fatalf("应识别确认前高作为强压力位，缺口 %v", result.DataGaps)
	}
	if *result.ResistanceTarget != 122 {
		t.Fatalf("强压力位 = %f, want 122", *result.ResistanceTarget)
	}
	if result.ResistanceKind != "prior_high" {
		t.Fatalf("压力位类型 = %q, want prior_high", result.ResistanceKind)
	}
	if result.TargetOpen {
		t.Fatal("有强压力位时不应标记目标开放")
	}
	if result.OverRange {
		t.Fatal("22% 距离不应标记超量程")
	}
}

func TestComputeTopicMetricsDenseVWAPResistance(t *testing.T) {
	// 构造：前段连续 4 日放量，典型价约 130，之后缩量回落到现价 100。
	count := 120
	highs := make([]float64, count)
	lows := make([]float64, count)
	closes := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		closes[index] = 100
		highs[index] = 101
		lows[index] = 99
		volumes[index] = 1000
	}
	dense := []int{40, 41, 42, 43}
	for _, index := range dense {
		highs[index] = 132
		lows[index] = 128
		closes[index] = 131
		volumes[index] = 2000
	}
	bars := buildBars(highs, lows, closes, volumes)

	result := ComputeTopicMetrics(bars, nil, "")
	if result.ResistanceTarget == nil {
		t.Fatalf("应识别放量密集区中枢，缺口 %v", result.DataGaps)
	}
	wantVWAP := (130.0 + 130.0) / 2
	if !nearlyEqual(*result.ResistanceTarget, wantVWAP, 0.5) {
		t.Fatalf("放量密集区中枢 = %f, want ≈%f", *result.ResistanceTarget, wantVWAP)
	}
	if result.ResistanceKind != "dense_vwap" {
		t.Fatalf("压力位类型 = %q, want dense_vwap", result.ResistanceKind)
	}
}

func TestComputeTopicMetricsTargetOpenAndOverRange(t *testing.T) {
	open := flatBars(120, 100, 1, 1000)
	openResult := ComputeTopicMetrics(open, nil, "")
	if !openResult.TargetOpen {
		t.Fatalf("上方无强压力位应标记目标开放，实际目标 %v", openResult.ResistanceTarget)
	}
	if openResult.ResistanceTarget != nil {
		t.Fatal("目标开放时不应有目标价")
	}

	// 超量程：前高 140，现价 100，距离 40% > 25%。
	count := 120
	highs := make([]float64, count)
	lows := make([]float64, count)
	closes := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		closes[index] = 100
		highs[index] = 101
		lows[index] = 99
		volumes[index] = 1000
	}
	for index, high := range map[int]float64{40: 140, 41: 132, 42: 128, 38: 131, 39: 136} {
		highs[index] = high
	}
	overBars := buildBars(highs, lows, closes, volumes)
	overResult := ComputeTopicMetrics(overBars, nil, "")
	if overResult.ResistanceTarget == nil || !nearlyEqual(*overResult.ResistanceTarget, 140, 0.001) {
		t.Fatalf("强压力位 = %v, want 140", overResult.ResistanceTarget)
	}
	if !overResult.OverRange {
		t.Fatal("目标距离 40% 应标记超量程")
	}
}

func TestComputeTopicMetricsSupportLevelsAndRR(t *testing.T) {
	// 现价 100，前高 120，20 日低点 92，5 日确认低点 94，ATR 约 2。
	count := 120
	highs := make([]float64, count)
	lows := make([]float64, count)
	closes := make([]float64, count)
	volumes := make([]float64, count)
	for index := 0; index < count; index++ {
		closes[index] = 100
		highs[index] = 101
		lows[index] = 99
		volumes[index] = 1000
	}
	for index, high := range map[int]float64{40: 120, 41: 113, 42: 109, 38: 112, 39: 116} {
		highs[index] = high
	}
	// 倒数第 6 根造一个 5 日分型低点 94。
	fractal := count - 6
	lows[fractal] = 94
	lows[fractal-1] = 96
	lows[fractal-2] = 97
	lows[fractal+1] = 96
	lows[fractal+2] = 97
	// 20 日低点 92。
	lows[count-10] = 92
	bars := buildBars(highs, lows, closes, volumes)

	result := ComputeTopicMetrics(bars, nil, "")
	if result.ResistanceTarget == nil || !nearlyEqual(*result.ResistanceTarget, 120, 0.001) {
		t.Fatalf("目标 = %v, want 120", result.ResistanceTarget)
	}
	if len(result.SupportLevels) == 0 {
		t.Fatalf("应输出多档参考支撑，缺口 %v", result.DataGaps)
	}

	kinds := map[string]SupportLevel{}
	for _, level := range result.SupportLevels {
		kinds[level.Kind] = level
		if !(level.Price > 0 && level.Price < result.Close) {
			t.Fatalf("%s 支撑价 %f 必须落在 0 与现价之间", level.Kind, level.Price)
		}
		if level.RR == nil {
			t.Fatalf("%s 支撑应有扣费盈亏比", level.Kind)
		}
	}

	confirmed, ok := kinds["confirmed_low"]
	if !ok {
		t.Fatal("应输出最近确认低点支撑")
	}
	atr := *result.ATR14
	wantConfirmed := 94 - 0.5*atr
	if !nearlyEqual(confirmed.Price, wantConfirmed, 0.01) {
		t.Fatalf("确认低点支撑 = %f, want %f", confirmed.Price, wantConfirmed)
	}

	low20Level, ok := kinds["low20"]
	if !ok {
		t.Fatal("应输出 20 日最低价支撑")
	}
	if !nearlyEqual(low20Level.Price, 92, 0.001) {
		t.Fatalf("20 日低点支撑 = %f, want 92", low20Level.Price)
	}

	// 扣费盈亏比：买 15bp、卖 20bp。
	price := result.Close
	target := *result.ResistanceTarget
	cost := price * (1 + 0.0015)
	wantRR := (target*0.998 - cost) / (cost - 92*0.998)
	if !nearlyEqual(*low20Level.RR, wantRR, 1e-9) {
		t.Fatalf("20 日低点盈亏比 = %v, want %v", *low20Level.RR, wantRR)
	}

	// 支撑按价格从高到低排列。
	for index := 1; index < len(result.SupportLevels); index++ {
		if result.SupportLevels[index-1].Price < result.SupportLevels[index].Price {
			t.Fatalf("支撑未按价格降序排列: %+v", result.SupportLevels)
		}
	}
}

func TestComputeTopicMetricsMAPosition(t *testing.T) {
	cases := []struct {
		name string
		bars []TopicBar
		want string
	}{
		{"站上双均线", rampBars(80, 90, 120, 1, 1000), "站上MA20/MA60"},
		{"跌破双均线", rampBars(80, 120, 90, 1, 1000), "位于MA20/MA60下方"},
	}
	for _, testCase := range cases {
		result := ComputeTopicMetrics(testCase.bars, nil, "")
		if result.MAPosition != testCase.want {
			t.Fatalf("%s: MAPosition = %q, want %q", testCase.name, result.MAPosition, testCase.want)
		}
	}
}

func TestComputeTopicMetricsFiltersByTargetDate(t *testing.T) {
	bars := flatBars(80, 100, 1, 1000)
	firstDate := bars[0].Date
	result := ComputeTopicMetrics(bars, nil, firstDate)
	if result.TradeDate != firstDate {
		t.Fatalf("TradeDate = %q, want %q", result.TradeDate, firstDate)
	}
	if result.TechScore != nil {
		t.Fatal("目标日只有 1 根 K 线时技术趋势分应为 nil")
	}
}

func contains(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	for index := 0; index+len(needle) <= len(haystack); index++ {
		if haystack[index:index+len(needle)] == needle {
			return true
		}
	}
	return false
}
