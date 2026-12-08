package indicators

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const goldenTolerance = 1e-12

type goldenFile struct {
	Indicator struct {
		Closes []float64       `json:"closes"`
		Points json.RawMessage `json:"points"`
	} `json:"indicator"`
	DefenseCases []struct {
		Name     string          `json:"name"`
		Window   int             `json:"window"`
		Rows     []DefenseInput  `json:"rows"`
		Expected json.RawMessage `json:"expected"`
	} `json:"defense_cases"`
	ProfileCases []struct {
		Name     string              `json:"name"`
		Bars     []StockCharacterBar `json:"bars"`
		Expected json.RawMessage     `json:"expected"`
	} `json:"profile_cases"`
}

func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "golden.json"))
	if err != nil {
		t.Fatalf("读取黄金样本失败: %v", err)
	}
	var golden goldenFile
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatalf("解析黄金样本失败: %v", err)
	}
	return golden
}

func TestConstants(t *testing.T) {
	if IndicatorCalculationVersion != "正式日线指标三版" {
		t.Fatalf("指标版本不一致: %s", IndicatorCalculationVersion)
	}
	if StockCharacterCalculationVersion != "标的入池五维画像一版" {
		t.Fatalf("股性版本不一致: %s", StockCharacterCalculationVersion)
	}
}

func TestCalculateIndicatorsEmpty(t *testing.T) {
	points, err := CalculateIndicators(nil)
	if err != nil {
		t.Fatalf("空输入不应报错: %v", err)
	}
	if points == nil {
		t.Fatal("空输入应返回非 nil 空切片")
	}
	if len(points) != 0 {
		t.Fatalf("空输入结果长度错误: %d", len(points))
	}
}

func TestCalculateIndicatorsShortInput(t *testing.T) {
	points, err := CalculateIndicators([]float64{1, 2, 3})
	if err != nil {
		t.Fatalf("短输入不应报错: %v", err)
	}
	if len(points) != 3 {
		t.Fatalf("结果长度错误: %d", len(points))
	}
	for index, point := range points {
		if point.MA5 != nil || point.MA10 != nil || point.MA20 != nil || point.MA60 != nil ||
			point.DIF != nil || point.DEA != nil || point.MACDHist != nil || point.RSI14 != nil {
			t.Fatalf("第 %d 根不应有任何指标值", index)
		}
	}
}

func TestCalculateIndicatorsWarmupIndices(t *testing.T) {
	closes := make([]float64, 100)
	for index := range closes {
		closes[index] = float64(index + 1)
	}
	points, err := CalculateIndicators(closes)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	cases := []struct {
		name  string
		index int
		value *float64
	}{
		{"ma5-before", 3, points[3].MA5},
		{"ma5-first", 4, points[4].MA5},
		{"ma10-before", 8, points[8].MA10},
		{"ma10-first", 9, points[9].MA10},
		{"ma20-before", 18, points[18].MA20},
		{"ma20-first", 19, points[19].MA20},
		{"ma60-before", 58, points[58].MA60},
		{"ma60-first", 59, points[59].MA60},
		{"dif-before", 24, points[24].DIF},
		{"dif-first", 25, points[25].DIF},
		{"dea-before", 32, points[32].DEA},
		{"dea-first", 33, points[33].DEA},
		{"macd-first", 33, points[33].MACDHist},
		{"rsi-before", 13, points[13].RSI14},
		{"rsi-first", 14, points[14].RSI14},
	}
	for _, testCase := range cases {
		if strings.HasSuffix(testCase.name, "before") {
			if testCase.value != nil {
				t.Fatalf("%s 应为 nil", testCase.name)
			}
		} else if testCase.value == nil {
			t.Fatalf("%s 不应为 nil", testCase.name)
		}
	}
}

func TestCalculateIndicatorsFlatSeries(t *testing.T) {
	closes := make([]float64, 40)
	for index := range closes {
		closes[index] = 12.5
	}
	points, err := CalculateIndicators(closes)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	for index := 4; index < len(points); index++ {
		if points[index].MA5 == nil || *points[index].MA5 != 12.5 {
			t.Fatalf("第 %d 根 MA5 错误", index)
		}
	}
	for index := 14; index < len(points); index++ {
		if points[index].RSI14 == nil || *points[index].RSI14 != 50 {
			t.Fatalf("第 %d 根全平 RSI14 应为 50", index)
		}
	}
	if points[25].DIF == nil || *points[25].DIF != 0 {
		t.Fatal("全平序列 DIF 应为 0")
	}
	if points[33].DEA == nil || *points[33].DEA != 0 {
		t.Fatal("全平序列 DEA 应为 0")
	}
	if points[33].MACDHist == nil || *points[33].MACDHist != 0 {
		t.Fatal("全平序列 MACD 柱应为 0")
	}
}

func TestCalculateIndicatorsMonotonicRSI(t *testing.T) {
	up := make([]float64, 40)
	down := make([]float64, 40)
	for index := 0; index < 40; index++ {
		up[index] = float64(index + 1)
		down[index] = float64(40 - index)
	}
	upPoints, err := CalculateIndicators(up)
	if err != nil {
		t.Fatalf("单边上涨计算失败: %v", err)
	}
	downPoints, err := CalculateIndicators(down)
	if err != nil {
		t.Fatalf("单边下跌计算失败: %v", err)
	}
	if upPoints[14].RSI14 == nil || *upPoints[14].RSI14 != 100 {
		t.Fatal("单边上涨 RSI14 应为 100")
	}
	if upPoints[39].RSI14 == nil || *upPoints[39].RSI14 != 100 {
		t.Fatal("单边上涨末端 RSI14 应为 100")
	}
	if downPoints[14].RSI14 == nil || *downPoints[14].RSI14 != 0 {
		t.Fatal("单边下跌 RSI14 应为 0")
	}
	if downPoints[39].RSI14 == nil || *downPoints[39].RSI14 != 0 {
		t.Fatal("单边下跌末端 RSI14 应为 0")
	}
	if upPoints[39].DIF == nil || *upPoints[39].DIF <= 0 {
		t.Fatal("单边上涨 DIF 应为正")
	}
	if downPoints[39].DIF == nil || *downPoints[39].DIF >= 0 {
		t.Fatal("单边下跌 DIF 应为负")
	}
}

func TestCalculateIndicatorsNonFinite(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"nan", math.NaN()},
		{"positive_inf", math.Inf(1)},
		{"negative_inf", math.Inf(-1)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			closes := []float64{10, 10.1, testCase.value, 10.3}
			points, err := CalculateIndicators(closes)
			if err == nil || err.Error() != "指标输入包含非有限收盘价" {
				t.Fatalf("非有限收盘价应报错，实际: %v", err)
			}
			if points != nil {
				t.Fatal("报错时应返回 nil")
			}
		})
	}
}

func TestCalculateIndicatorsGolden(t *testing.T) {
	golden := loadGolden(t)
	points, err := CalculateIndicators(golden.Indicator.Closes)
	if err != nil {
		t.Fatalf("计算黄金样本失败: %v", err)
	}
	actual := marshalJSON(t, points)
	assertJSONClose(t, golden.Indicator.Points, actual, goldenTolerance, "indicator.points")
}

func TestValidateInput(t *testing.T) {
	validStock := func(date string, open, high, low, close float64) BarInput {
		return BarInput{
			BarDate:    date,
			BarTime:    "15:00:00",
			Open:       open,
			High:       high,
			Low:        low,
			Close:      close,
			Adjustment: "forward",
			Kind:       "stock",
		}
	}
	validBar := func(date string) BarInput {
		return validStock(date, 10, 10.5, 9.8, 10.2)
	}

	t.Run("valid_stock", func(t *testing.T) {
		gaps := ValidateInput([]BarInput{validBar("2026-01-01"), validBar("2026-01-02")}, "day")
		if len(gaps) != 0 {
			t.Fatalf("合法 stock 不应有缺口: %+v", gaps)
		}
	})

	for _, kind := range []string{"index", "board", "etf"} {
		t.Run("valid_"+kind, func(t *testing.T) {
			bar := validStock("2026-01-01", 10, 10.5, 9.8, 10.2)
			bar.Kind = kind
			bar.Adjustment = "none"
			gaps := ValidateInput([]BarInput{bar}, "day")
			if len(gaps) != 0 {
				t.Fatalf("合法 %s 不应有缺口: %+v", kind, gaps)
			}
		})
	}

	t.Run("nan_open", func(t *testing.T) {
		bar := validBar("2026-01-01")
		bar.Open = math.NaN()
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{
			"2026-01-01 OHLC 包含非有限数值",
			"2026-01-01 五维股性 OHLC 包含非有限或非正数值",
		})
	})

	t.Run("infinite_close", func(t *testing.T) {
		bar := validBar("2026-01-01")
		bar.Close = math.Inf(1)
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{
			"2026-01-01 OHLC 包含非有限数值",
			"2026-01-01 五维股性 OHLC 包含非有限或非正数值",
		})
	})

	t.Run("low_above_open_close", func(t *testing.T) {
		bar := validStock("2026-01-01", 10, 10.5, 10.05, 10.2)
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"2026-01-01 OHLC 价格关系非法"})
	})

	t.Run("high_below_open_close", func(t *testing.T) {
		bar := validStock("2026-01-01", 10, 10.1, 9.8, 10.2)
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"2026-01-01 OHLC 价格关系非法"})
	})

	t.Run("low_above_high", func(t *testing.T) {
		bar := validStock("2026-01-01", 10, 9.9, 10.1, 10)
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"2026-01-01 OHLC 价格关系非法"})
	})

	t.Run("missing_adjustment", func(t *testing.T) {
		bar := validBar("2026-01-01")
		bar.Adjustment = ""
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"stock 日线复权口径应为 forward，实际存在缺失或混用"})
	})

	t.Run("mixed_adjustment", func(t *testing.T) {
		first := validBar("2026-01-01")
		second := validBar("2026-01-02")
		second.Adjustment = "none"
		gaps := ValidateInput([]BarInput{first, second}, "day")
		assertGapReasons(t, gaps, []string{"stock 日线复权口径应为 forward，实际存在缺失或混用"})
	})

	t.Run("index_wrong_adjustment", func(t *testing.T) {
		bar := validStock("2026-01-01", 10, 10.5, 9.8, 10.2)
		bar.Kind = "index"
		bar.Adjustment = "forward"
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"index 日线复权口径应为 none，实际存在缺失或混用"})
	})

	t.Run("unknown_kind_skips_adjustment", func(t *testing.T) {
		bar := validStock("2026-01-01", 10, 10.5, 9.8, 10.2)
		bar.Kind = "futures"
		bar.Adjustment = "anything"
		gaps := ValidateInput([]BarInput{bar}, "day")
		if len(gaps) != 0 {
			t.Fatalf("未知 kind 不应检查复权: %+v", gaps)
		}
	})

	t.Run("etf_non_positive_recent", func(t *testing.T) {
		bar := validStock("2026-01-01", -1.2, -0.9, -1.3, -1.0)
		bar.Kind = "etf"
		bar.Adjustment = "none"
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{"2026-01-01 五维股性 OHLC 包含非有限或非正数值"})
	})

	t.Run("old_non_positive_ignored", func(t *testing.T) {
		rows := make([]BarInput, 253)
		old := validStock("2015-01-01", -1.2, -0.9, -1.3, -1.0)
		old.Kind = "etf"
		old.Adjustment = "none"
		rows[0] = old
		for index := 1; index < len(rows); index++ {
			bar := validBar(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, index).Format("2006-01-02"))
			bar.Kind = "etf"
			bar.Adjustment = "none"
			rows[index] = bar
		}
		gaps := ValidateInput(rows, "day")
		if len(gaps) != 0 {
			t.Fatalf("252 日窗口外非正价格不应产生缺口: %+v", gaps)
		}
	})

	t.Run("recent_non_positive_checked", func(t *testing.T) {
		rows := make([]BarInput, 253)
		for index := 0; index < len(rows); index++ {
			bar := validBar(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, index).Format("2006-01-02"))
			bar.Kind = "etf"
			bar.Adjustment = "none"
			rows[index] = bar
		}
		rows[1] = validStock("2025-01-02", -1.2, -0.9, -1.3, -1.0)
		rows[1].Kind = "etf"
		rows[1].Adjustment = "none"
		gaps := ValidateInput(rows, "day")
		assertGapReasons(t, gaps, []string{"2025-01-02 五维股性 OHLC 包含非有限或非正数值"})
	})

	t.Run("intraday_skips_daily_checks", func(t *testing.T) {
		bar := validStock("2026-01-01", -1.2, -0.9, -1.3, -1.0)
		bar.Adjustment = ""
		gaps := ValidateInput([]BarInput{bar}, "30m")
		if len(gaps) != 0 {
			t.Fatalf("30m 不应执行日线复权/正价检查: %+v", gaps)
		}
	})

	t.Run("empty", func(t *testing.T) {
		if gaps := ValidateInput(nil, "day"); len(gaps) != 0 {
			t.Fatalf("空输入不应有缺口: %+v", gaps)
		}
	})

	t.Run("multiple_gaps", func(t *testing.T) {
		bar := validBar("2026-01-01")
		bar.Open = math.NaN()
		bar.Adjustment = ""
		gaps := ValidateInput([]BarInput{bar}, "day")
		assertGapReasons(t, gaps, []string{
			"2026-01-01 OHLC 包含非有限数值",
			"stock 日线复权口径应为 forward，实际存在缺失或混用",
			"2026-01-01 五维股性 OHLC 包含非有限或非正数值",
		})
	})
}

func TestCalculateDefenseRecoveryGolden(t *testing.T) {
	golden := loadGolden(t)
	for _, testCase := range golden.DefenseCases {
		t.Run(testCase.Name, func(t *testing.T) {
			metric := CalculateDefenseRecovery(testCase.Rows, testCase.Window)
			assertJSONClose(t, testCase.Expected, marshalJSON(t, metric), goldenTolerance, testCase.Name)
		})
	}
}

func TestCalculateDefenseRecoveryWindow(t *testing.T) {
	rows := make([]DefenseInput, 30)
	for index := range rows {
		ma10 := 10.0
		rows[index] = DefenseInput{Close: 10.5, MA10: &ma10}
	}
	rows[5].Close = 9.5
	rows[26].Close = 9.5
	longMetric := CalculateDefenseRecovery(rows, 252)
	shortMetric := CalculateDefenseRecovery(rows, 10)
	if longMetric.EventCount != 2 {
		t.Fatalf("252 窗口应统计两次事件，实际 %d", longMetric.EventCount)
	}
	if shortMetric.EventCount != 1 {
		t.Fatalf("10 窗口应只统计末端事件，实际 %d", shortMetric.EventCount)
	}
	if shortMetric.InputRowCount != 10 {
		t.Fatalf("窗口输入根数错误: %d", shortMetric.InputRowCount)
	}
}

func TestCalculateStockCharacterProfileGolden(t *testing.T) {
	golden := loadGolden(t)
	for _, testCase := range golden.ProfileCases {
		t.Run(testCase.Name, func(t *testing.T) {
			profile, err := CalculateStockCharacterProfile(testCase.Bars)
			if err != nil {
				t.Fatalf("计算画像失败: %v", err)
			}
			assertJSONClose(t, testCase.Expected, marshalJSON(t, profile), goldenTolerance, testCase.Name)
		})
	}
}

func TestCalculateStockCharacterProfileErrors(t *testing.T) {
	valid := StockCharacterBar{
		Open:   10,
		High:   10.5,
		Low:    9.5,
		Close:  10.2,
		Volume: float64Pointer(1000),
		MA10:   float64Pointer(10),
		MA20:   float64Pointer(9.9),
		MA60:   float64Pointer(9.8),
	}
	badMA := func(value float64) *float64 { return &value }
	tests := []struct {
		name string
		bar  StockCharacterBar
	}{
		{"zero_open", StockCharacterBar{Open: 0, High: 10, Low: 9, Close: 10}},
		{"negative_close", StockCharacterBar{Open: 10, High: 10, Low: 9, Close: -1}},
		{"nan_high", StockCharacterBar{Open: 10, High: math.NaN(), Low: 9, Close: 10}},
		{"inf_low", StockCharacterBar{Open: 10, High: 10, Low: math.Inf(-1), Close: 10}},
		{"nan_ma10", StockCharacterBar{Open: 10, High: 10, Low: 9, Close: 10, MA10: badMA(math.NaN())}},
		{"inf_ma20", StockCharacterBar{Open: 10, High: 10, Low: 9, Close: 10, MA20: badMA(math.Inf(1))}},
		{"nan_ma60", StockCharacterBar{Open: 10, High: 10, Low: 9, Close: 10, MA60: badMA(math.NaN())}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			profile, err := CalculateStockCharacterProfile([]StockCharacterBar{valid, testCase.bar})
			if err == nil || err.Error() != "五维股性输入包含非有限或非正价格" {
				t.Fatalf("应报输入错误，实际: %v", err)
			}
			if profile != nil {
				t.Fatal("报错时应返回 nil")
			}
		})
	}
}

func TestScoreHelpers(t *testing.T) {
	clampCases := []struct {
		input    float64
		expected float64
	}{
		{-10, 0},
		{0, 0},
		{0.004, 0},
		{0.005, 0.01},
		{12.345, 12.35},
		{40, 40},
		{99.999, 100},
		{100.5, 100},
	}
	for _, testCase := range clampCases {
		if actual := clampScore(testCase.input); actual != testCase.expected {
			t.Fatalf("clampScore(%v) = %v，期望 %v", testCase.input, actual, testCase.expected)
		}
	}
	if !math.IsNaN(clampScore(math.NaN())) {
		t.Fatal("clampScore(NaN) 应为 NaN")
	}

	if ratioOrNeutral(0, 0) != 0.5 {
		t.Fatal("无样本应返回中性 0.5")
	}
	if ratioOrNeutral(2, 4) != 0.5 {
		t.Fatal("2/4 应为 0.5")
	}
	if ratioOrNeutral(1, 3) != 1.0/3.0 {
		t.Fatal("1/3 比值错误")
	}

	strengthCases := map[float64]string{
		100: "强", 70: "强", 69.999: "中", 40: "中", 39.999: "弱", 0: "弱",
	}
	for score, expected := range strengthCases {
		if actual := strengthLabel(score); actual != expected {
			t.Fatalf("strengthLabel(%v) = %s，期望 %s", score, actual, expected)
		}
	}
	riskCases := map[float64]string{
		100: "高", 60: "高", 59.999: "中", 30: "中", 29.999: "低", 0: "低",
	}
	for score, expected := range riskCases {
		if actual := riskLabel(score); actual != expected {
			t.Fatalf("riskLabel(%v) = %s，期望 %s", score, actual, expected)
		}
	}
}

func TestJSONContract(t *testing.T) {
	bar := BarInput{
		BarDate:    "2026-12-08",
		BarTime:    "15:00:00",
		Open:       10,
		High:       10.5,
		Low:        9.5,
		Close:      10.2,
		Volume:     float64Pointer(1000),
		Adjustment: "forward",
		Kind:       "stock",
	}
	var barMap map[string]any
	if err := json.Unmarshal(marshalJSON(t, bar), &barMap); err != nil {
		t.Fatalf("解析行情 JSON 失败: %v", err)
	}
	for _, key := range []string{"bar_date", "bar_time", "open", "high", "low", "close", "volume", "adjustment", "kind"} {
		if _, ok := barMap[key]; !ok {
			t.Fatalf("行情 JSON 缺少字段 %s", key)
		}
	}

	point := IndicatorPoint{
		MA5:      float64Pointer(1),
		MA10:     nil,
		MA20:     nil,
		MA60:     nil,
		DIF:      nil,
		DEA:      nil,
		MACDHist: float64Pointer(2),
		RSI14:    nil,
	}
	data := marshalJSON(t, point)
	var pointMap map[string]any
	if err := json.Unmarshal(data, &pointMap); err != nil {
		t.Fatalf("解析指标 JSON 失败: %v", err)
	}
	expectedKeys := []string{"ma5", "ma10", "ma20", "ma60", "dif", "dea", "macd_hist", "rsi14"}
	if len(pointMap) != len(expectedKeys) {
		t.Fatalf("指标 JSON 字段数错误: %v", pointMap)
	}
	for _, key := range expectedKeys {
		if _, ok := pointMap[key]; !ok {
			t.Fatalf("指标 JSON 缺少字段 %s: %v", key, pointMap)
		}
	}
	if _, ok := pointMap["macdHist"]; ok {
		t.Fatal("指标 JSON 不应使用 macdHist")
	}

	profile := &StockCharacterProfile{
		Dimensions: StockCharacterDimensions{
			Washout:       StockCharacterDimension{Score: 1, Label: "强", Evidence: map[string]*float64{}},
			Markup:        StockCharacterDimension{Score: 2, Label: "中", Evidence: map[string]*float64{}},
			FalseBreakout: StockCharacterDimension{Score: 3, Label: "低", Evidence: map[string]*float64{}},
			Defense:       StockCharacterDimension{Score: 4, Label: "弱", Evidence: map[string]*float64{}},
			Volatility:    StockCharacterDimension{Score: 5, Label: "高", Evidence: map[string]*float64{}},
		},
		Stage:          stringPointer("主升"),
		StockCharacter: "画像",
		Tags:           []string{"标签"},
		KeyLevels: StockCharacterKeyLevels{
			Close:         float64Pointer(10),
			Support20D:    float64Pointer(9),
			Resistance20D: float64Pointer(11),
			MA20:          float64Pointer(9.5),
			MA60:          float64Pointer(9.2),
		},
	}
	var profileMap map[string]any
	if err := json.Unmarshal(marshalJSON(t, profile), &profileMap); err != nil {
		t.Fatalf("解析画像 JSON 失败: %v", err)
	}
	for _, key := range []string{"dimensions", "stage", "stock_character", "tags", "key_levels"} {
		if _, ok := profileMap[key]; !ok {
			t.Fatalf("画像 JSON 缺少字段 %s", key)
		}
	}
	dimensions := profileMap["dimensions"].(map[string]any)
	for _, key := range []string{"washout", "markup", "false_breakout", "defense", "volatility"} {
		if _, ok := dimensions[key]; !ok {
			t.Fatalf("画像维度缺少字段 %s", key)
		}
	}
	keyLevels := profileMap["key_levels"].(map[string]any)
	for _, key := range []string{"close", "support_20d", "resistance_20d", "ma20", "ma60"} {
		if _, ok := keyLevels[key]; !ok {
			t.Fatalf("关键价位缺少字段 %s", key)
		}
	}

	series := &SeriesResult{
		Status:  "success",
		Gaps:    []ValidationGap{},
		Points:  []IndicatorPoint{point},
		Profile: profile,
		Defense: &DefenseRecoveryMetric{
			InputRowCount:  252,
			EventCount:     2,
			RecoveredCount: 1,
			RecoveryRate:   float64Pointer(0.5),
		},
	}
	var seriesMap map[string]any
	if err := json.Unmarshal(marshalJSON(t, series), &seriesMap); err != nil {
		t.Fatalf("解析序列结果 JSON 失败: %v", err)
	}
	for _, key := range []string{"status", "gaps", "points", "profile", "defense"} {
		if _, ok := seriesMap[key]; !ok {
			t.Fatalf("序列结果 JSON 缺少字段 %s", key)
		}
	}
	defenseMap := seriesMap["defense"].(map[string]any)
	for _, key := range []string{"input_row_count", "event_count", "recovered_count", "recovery_rate"} {
		if _, ok := defenseMap[key]; !ok {
			t.Fatalf("护盘指标 JSON 缺少字段 %s", key)
		}
	}
}

func TestComputeSeries(t *testing.T) {
	rows := syntheticBars(320)
	result, err := ComputeSeries(rows, "day", true)
	if err != nil {
		t.Fatalf("计算单序列失败: %v", err)
	}
	if result.Status != "success" {
		t.Fatalf("状态错误: %s", result.Status)
	}
	if len(result.Gaps) != 0 {
		t.Fatalf("不应有缺口: %+v", result.Gaps)
	}
	if len(result.Points) != len(rows) {
		t.Fatalf("指标根数错误: %d", len(result.Points))
	}
	if result.Profile == nil || result.Defense == nil {
		t.Fatal("stock day 应生成画像与护盘指标")
	}
	if result.Profile.Stage == nil {
		t.Fatal("长序列应给出阶段")
	}
	expectedPoints, err := CalculateIndicators(rowCloses(rows))
	if err != nil {
		t.Fatalf("指标重算失败: %v", err)
	}
	assertJSONClose(t, marshalJSON(t, expectedPoints), marshalJSON(t, result.Points), goldenTolerance, "compute-series-points")
	defenseInputs := make([]DefenseInput, len(rows))
	for index := range rows {
		defenseInputs[index] = DefenseInput{Close: rows[index].Close, MA10: result.Points[index].MA10}
	}
	directDefense := CalculateDefenseRecovery(defenseInputs, 252)
	assertJSONClose(t, marshalJSON(t, directDefense), marshalJSON(t, result.Defense), goldenTolerance, "compute-series-defense")
	profileInputs := make([]StockCharacterBar, 252)
	for index := 0; index < 252; index++ {
		source := len(rows) - 252 + index
		profileInputs[index] = StockCharacterBar{
			Open:   rows[source].Open,
			High:   rows[source].High,
			Low:    rows[source].Low,
			Close:  rows[source].Close,
			Volume: rows[source].Volume,
			MA10:   result.Points[source].MA10,
			MA20:   result.Points[source].MA20,
			MA60:   result.Points[source].MA60,
		}
	}
	directProfile, err := CalculateStockCharacterProfile(profileInputs)
	if err != nil {
		t.Fatalf("直接画像重算失败: %v", err)
	}
	assertJSONClose(t, marshalJSON(t, directProfile), marshalJSON(t, result.Profile), goldenTolerance, "compute-series-profile")

	withoutCharacter, err := ComputeSeries(rows, "day", false)
	if err != nil {
		t.Fatalf("不计算画像失败: %v", err)
	}
	if withoutCharacter.Profile != nil || withoutCharacter.Defense != nil {
		t.Fatal("关闭五维画像后不应产生 profile/defense")
	}

	intraday, err := ComputeSeries(rows, "30m", true)
	if err != nil {
		t.Fatalf("30m 计算失败: %v", err)
	}
	if intraday.Profile != nil || intraday.Defense != nil {
		t.Fatal("30m 不应产生日线五维画像")
	}

	indexRows := append([]BarInput(nil), rows...)
	for index := range indexRows {
		indexRows[index].Kind = "index"
		indexRows[index].Adjustment = "none"
	}
	indexResult, err := ComputeSeries(indexRows, "day", true)
	if err != nil {
		t.Fatalf("指数计算失败: %v", err)
	}
	if indexResult.Profile != nil || indexResult.Defense != nil {
		t.Fatal("指数不应产生个股五维画像")
	}

	untrustedRows := append([]BarInput(nil), rows...)
	untrustedRows[3].Adjustment = "none"
	untrusted, err := ComputeSeries(untrustedRows, "day", true)
	if err != nil {
		t.Fatalf("口袋校验失败: %v", err)
	}
	if untrusted.Status != "untrusted" || len(untrusted.Gaps) != 1 {
		t.Fatalf("复权混用应为 untrusted: %+v", untrusted)
	}
	if len(untrusted.Points) != len(rows) || untrusted.Profile != nil || untrusted.Defense != nil {
		t.Fatal("untrusted 仍应计算指标，但不生成画像")
	}

	empty, err := ComputeSeries(nil, "day", true)
	if err != nil {
		t.Fatalf("空序列计算失败: %v", err)
	}
	if empty.Status != "success" || len(empty.Points) != 0 || empty.Gaps == nil || empty.Points == nil {
		t.Fatalf("空序列结果错误: %+v", empty)
	}
	if empty.Profile != nil || empty.Defense != nil {
		t.Fatal("空序列不应生成画像")
	}

	nanRows := append([]BarInput(nil), rows...)
	nanRows[10].Close = math.NaN()
	if result, err := ComputeSeries(nanRows, "day", true); err == nil || result != nil {
		t.Fatalf("非有限收盘价应返回错误: %+v", result)
	}
}

func TestFilterWarmupWindow(t *testing.T) {
	rows := make([]BarInput, 0, 5000)
	start := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	for date := start; !date.After(last); date = date.AddDate(0, 0, 1) {
		rows = append(rows, BarInput{BarDate: date.Format("2006-01-02")})
	}
	filtered := FilterWarmupWindow(rows, 6)
	if len(filtered) == 0 {
		t.Fatal("六年窗口不应为空")
	}
	if filtered[0].BarDate < "2020-12-08" {
		t.Fatalf("窗口起点错误: %s", filtered[0].BarDate)
	}
	if filtered[0].BarDate >= "2020-12-09" {
		t.Fatalf("窗口起点过晚: %s", filtered[0].BarDate)
	}
	if filtered[len(filtered)-1].BarDate != "2026-12-08" {
		t.Fatalf("窗口终点错误: %s", filtered[len(filtered)-1].BarDate)
	}
	if got := FilterWarmupWindow(rows, 0); len(got) != len(rows) {
		t.Fatal("0 年应原样返回")
	}
	if got := FilterWarmupWindow(nil, 6); len(got) != 0 {
		t.Fatal("空输入应原样返回")
	}
	invalid := []BarInput{{BarDate: "not-a-date"}}
	if got := FilterWarmupWindow(invalid, 6); len(got) != 1 {
		t.Fatal("非法日期应原样返回")
	}
}

func TestComputeBatchParallel(t *testing.T) {
	rows := syntheticBars(320)
	series := make(map[int64][]BarInput)
	for id := int64(1); id <= 12; id++ {
		series[id] = rows
	}
	series[99] = func() []BarInput {
		broken := append([]BarInput(nil), rows...)
		broken[0].Close = math.NaN()
		return broken
	}()

	results := ComputeBatchParallel(series, "day", true, 4)
	if len(results) != len(series) {
		t.Fatalf("结果数量错误: %d", len(results))
	}
	for id := int64(1); id <= 12; id++ {
		result := results[id]
		if result == nil || result.Status != "success" {
			t.Fatalf("标的 %d 结果错误: %+v", id, result)
		}
		if result.Profile == nil || result.Defense == nil {
			t.Fatalf("标的 %d 缺少画像", id)
		}
	}
	broken := results[99]
	if broken == nil || broken.Status != "untrusted" || len(broken.Gaps) != 1 {
		t.Fatalf("异常标的应隔离为 untrusted: %+v", broken)
	}
	if !strings.Contains(broken.Gaps[0].Reason, "非有限收盘价") {
		t.Fatalf("异常原因错误: %s", broken.Gaps[0].Reason)
	}

	defaultWorkers := ComputeBatchParallel(map[int64][]BarInput{1: rows, 2: rows}, "day", false, 0)
	if len(defaultWorkers) != 2 {
		t.Fatalf("默认 worker 数量结果错误: %d", len(defaultWorkers))
	}
	if empty := ComputeBatchParallel(nil, "day", false, 4); empty == nil || len(empty) != 0 {
		t.Fatal("空批次应返回非 nil 空 map")
	}
}

func assertGapReasons(t *testing.T, gaps []ValidationGap, expected []string) {
	t.Helper()
	if len(gaps) != len(expected) {
		t.Fatalf("缺口数量错误: got=%+v want=%v", gaps, expected)
	}
	for index, reason := range expected {
		if gaps[index].Reason != reason {
			t.Fatalf("第 %d 个缺口错误: got=%q want=%q", index, gaps[index].Reason, reason)
		}
	}
}

func marshalJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return data
}

func assertJSONClose(t *testing.T, expected, actual json.RawMessage, tolerance float64, path string) {
	t.Helper()
	var expectedValue, actualValue any
	if err := json.Unmarshal(expected, &expectedValue); err != nil {
		t.Fatalf("%s 解析期望值失败: %v", path, err)
	}
	if err := json.Unmarshal(actual, &actualValue); err != nil {
		t.Fatalf("%s 解析实际值失败: %v", path, err)
	}
	compareJSON(t, expectedValue, actualValue, tolerance, path)
}

func compareJSON(t *testing.T, expected, actual any, tolerance float64, path string) {
	t.Helper()
	switch expectedValue := expected.(type) {
	case map[string]any:
		actualValue, ok := actual.(map[string]any)
		if !ok {
			t.Fatalf("%s 类型错误: got=%T", path, actual)
		}
		if len(expectedValue) != len(actualValue) {
			t.Fatalf("%s 字段数错误: got=%v want=%v", path, actualValue, expectedValue)
		}
		for key, expectedChild := range expectedValue {
			actualChild, ok := actualValue[key]
			if !ok {
				t.Fatalf("%s 缺少字段 %s", path, key)
			}
			compareJSON(t, expectedChild, actualChild, tolerance, path+"."+key)
		}
	case []any:
		actualValue, ok := actual.([]any)
		if !ok {
			t.Fatalf("%s 类型错误: got=%T", path, actual)
		}
		if len(expectedValue) != len(actualValue) {
			t.Fatalf("%s 长度错误: got=%d want=%d", path, len(actualValue), len(expectedValue))
		}
		for index := range expectedValue {
			compareJSON(t, expectedValue[index], actualValue[index], tolerance, path+"["+jsonIndex(index)+"]")
		}
	case float64:
		actualValue, ok := actual.(float64)
		if !ok {
			t.Fatalf("%s 类型错误: got=%T", path, actual)
		}
		if math.Abs(expectedValue-actualValue) > tolerance {
			t.Fatalf("%s 数值误差超限: got=%v want=%v", path, actualValue, expectedValue)
		}
	case string:
		if actual != expectedValue {
			t.Fatalf("%s 字符串不一致: got=%v want=%v", path, actual, expectedValue)
		}
	case nil:
		if actual != nil {
			t.Fatalf("%s 应为 nil: got=%v", path, actual)
		}
	case bool:
		if actual != expectedValue {
			t.Fatalf("%s 布尔值不一致: got=%v want=%v", path, actual, expectedValue)
		}
	default:
		if !reflect.DeepEqual(expected, actual) {
			t.Fatalf("%s 值不一致: got=%v want=%v", path, actual, expected)
		}
	}
}

func jsonIndex(index int) string {
	return strconv.Itoa(index)
}

func rowCloses(rows []BarInput) []float64 {
	closes := make([]float64, len(rows))
	for index := range rows {
		closes[index] = rows[index].Close
	}
	return closes
}

func syntheticCloses(count int) []float64 {
	closes := make([]float64, count)
	state := uint64(20261208)
	next := func() float64 {
		state = state*6364136223846793005 + 1442695040888963407
		return float64(state>>11) / float64(uint64(1)<<53)
	}
	price := 21.5
	for index := 0; index < count; index++ {
		drift := 0.0006 + 0.0012*math.Sin(float64(index)/19) + (next()-0.5)*0.024
		price *= 1 + drift
		if price < 2 {
			price = 2
		}
		closes[index] = price
	}
	return closes
}

func syntheticBars(count int) []BarInput {
	closes := syntheticCloses(count)
	rows := make([]BarInput, count)
	start := time.Date(2021, 1, 4, 0, 0, 0, 0, time.UTC)
	for index := 0; index < count; index++ {
		previous := closes[index]
		if index > 0 {
			previous = closes[index-1]
		}
		open := previous
		high := math.Max(open, closes[index]) * 1.008
		low := math.Min(open, closes[index]) * 0.992
		volume := float64(1000000 + index*317)
		rows[index] = BarInput{
			BarDate:    start.AddDate(0, 0, index).Format("2006-01-02"),
			BarTime:    "15:00:00",
			Open:       open,
			High:       high,
			Low:        low,
			Close:      closes[index],
			Volume:     &volume,
			Adjustment: "forward",
			Kind:       "stock",
		}
	}
	return rows
}

var (
	benchmarkPoints []IndicatorPoint
	benchmarkSeries *SeriesResult
	benchmarkBatch  map[int64]*SeriesResult
)

func BenchmarkCalculateIndicators_1500Bars(b *testing.B) {
	closes := syntheticCloses(1500)
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		points, err := CalculateIndicators(closes)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkPoints = points
	}
}

func BenchmarkComputeSeries_WithCharacter_1500Bars(b *testing.B) {
	rows := syntheticBars(1500)
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		result, err := ComputeSeries(rows, "day", true)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkSeries = result
	}
}

func BenchmarkComputeBatchParallel_5000Stocks_1500Bars(b *testing.B) {
	rows := syntheticBars(1500)
	// 5000 个标的共用同一确定性只读序列，避免基准输入本身占用近 1GB；
	// 每个标的仍完整计算 1500 根日线并生成独立结果。
	series := make(map[int64][]BarInput, 5000)
	for id := int64(1); id <= 5000; id++ {
		series[id] = rows
	}
	b.SetBytes(int64(len(series) * len(rows) * 8))
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		benchmarkBatch = ComputeBatchParallel(series, "day", true, 0)
	}
}
