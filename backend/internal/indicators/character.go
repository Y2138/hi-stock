package indicators

import (
	"errors"
	"math"
)

// CalculateDefenseRecovery 统计最近 window 个交易日内跌破 MA10 后在三个交易日内收回的事件；
// window 小于等于 0 时按正式口径 252 日处理。
func CalculateDefenseRecovery(rows []DefenseInput, window int) DefenseRecoveryMetric {
	if window <= 0 {
		window = 252
	}
	start := 1
	if len(rows)-window > start {
		start = len(rows) - window
	}
	eventCount := 0
	recoveredCount := 0
	for index := start; index <= len(rows)-4; index++ {
		previous := rows[index-1]
		current := rows[index]
		if previous.MA10 == nil || current.MA10 == nil ||
			previous.Close < *previous.MA10 ||
			current.Close >= *current.MA10 {
			continue
		}
		eventCount++
		for next := index + 1; next <= index+3; next++ {
			if rows[next].MA10 != nil && rows[next].Close >= *rows[next].MA10 {
				recoveredCount++
				break
			}
		}
	}
	inputRowCount := window
	if len(rows) < inputRowCount {
		inputRowCount = len(rows)
	}
	metric := DefenseRecoveryMetric{
		InputRowCount:  inputRowCount,
		EventCount:     eventCount,
		RecoveredCount: recoveredCount,
	}
	if eventCount > 0 {
		metric.RecoveryRate = float64Pointer(float64(recoveredCount) / float64(eventCount))
	}
	return metric
}

// CalculateStockCharacterProfile 计算最近 252 日五维股性、阶段与研究标签。
func CalculateStockCharacterProfile(input []StockCharacterBar) (*StockCharacterProfile, error) {
	rows := input
	if len(rows) > 252 {
		rows = rows[len(rows)-252:]
	}

	for _, row := range rows {
		if !(isFinite(row.Open) && row.Open > 0 &&
			isFinite(row.High) && row.High > 0 &&
			isFinite(row.Low) && row.Low > 0 &&
			isFinite(row.Close) && row.Close > 0) {
			return nil, errors.New("五维股性输入包含非有限或非正价格")
		}
		if (row.MA10 != nil && !isFinite(*row.MA10)) ||
			(row.MA20 != nil && !isFinite(*row.MA20)) ||
			(row.MA60 != nil && !isFinite(*row.MA60)) {
			return nil, errors.New("五维股性输入包含非有限或非正价格")
		}
	}

	washoutEvents := 0
	washoutRecovered := 0
	breakoutEvents := 0
	falseBreakouts := 0
	for index := 20; index <= len(rows)-4; index++ {
		row := rows[index]
		previousClose := rows[index-1].Close
		if row.Low/previousClose-1 <= -0.03 {
			washoutEvents++
			for next := index; next <= index+3; next++ {
				if rows[next].Close >= previousClose {
					washoutRecovered++
					break
				}
			}
		}

		previousHigh := rows[index-20].High
		for previous := index - 19; previous < index; previous++ {
			if rows[previous].High > previousHigh {
				previousHigh = rows[previous].High
			}
		}
		if row.High > previousHigh {
			breakoutEvents++
			recoveredHigh := false
			for next := index; next <= index+3; next++ {
				if rows[next].Close >= previousHigh {
					recoveredHigh = true
					break
				}
			}
			if !recoveredHigh {
				falseBreakouts++
			}
		}
	}

	defenseInputs := make([]DefenseInput, len(rows))
	for index, row := range rows {
		defenseInputs[index] = DefenseInput{Close: row.Close, MA10: row.MA10}
	}
	defense := CalculateDefenseRecovery(defenseInputs, 252)

	var latest *StockCharacterBar
	if len(rows) > 0 {
		latest = &rows[len(rows)-1]
	}
	return20 := 0.0
	if len(rows) >= 21 {
		return20 = latest.Close/rows[len(rows)-21].Close - 1
	}
	return60 := 0.0
	if len(rows) >= 61 {
		return60 = latest.Close/rows[len(rows)-61].Close - 1
	}

	washoutScore := clampScore(ratioOrNeutral(washoutRecovered, washoutEvents) * 100)

	ma20Boost := -10.0
	if latest != nil && latest.MA20 != nil && *latest.MA20 != 0 && latest.Close >= *latest.MA20 {
		ma20Boost = 10
	}
	trendBoost := -10.0
	if latest != nil && latest.MA20 != nil && latest.MA60 != nil &&
		*latest.MA20 != 0 && *latest.MA60 != 0 &&
		*latest.MA20 >= *latest.MA60 {
		trendBoost = 10
	}
	markupScore := clampScore(50 + return20*120 + return60*60 + ma20Boost + trendBoost)

	falseBreakoutScore := clampScore(ratioOrNeutral(falseBreakouts, breakoutEvents) * 100)

	defenseRate := defense.RecoveryRate
	defenseScore := 0.5
	if defenseRate != nil {
		defenseScore = *defenseRate
	}
	defenseScore = clampScore(defenseScore * 100)

	volatilityRows := rows
	if len(volatilityRows) > 121 {
		volatilityRows = volatilityRows[len(volatilityRows)-121:]
	}
	returnCount := len(volatilityRows) - 1
	if returnCount < 0 {
		returnCount = 0
	}
	returns := make([]float64, 0, returnCount)
	for index := 1; index < len(volatilityRows); index++ {
		returns = append(returns, volatilityRows[index].Close/volatilityRows[index-1].Close-1)
	}
	averageReturn := 0.0
	for _, value := range returns {
		averageReturn += value
	}
	if len(returns) > 0 {
		averageReturn /= float64(len(returns))
	}
	variance := 0.0
	if len(returns) > 1 {
		for _, value := range returns {
			difference := value - averageReturn
			variance += difference * difference
		}
		variance /= float64(len(returns) - 1)
	}
	annualizedVolatility := math.Sqrt(variance * 252)
	volatilityScore := clampScore((annualizedVolatility - 0.1) / 0.4 * 100)

	var ma20, ma60 *float64
	if latest != nil {
		ma20 = cloneFloat64Pointer(latest.MA20)
		ma60 = cloneFloat64Pointer(latest.MA60)
	}

	var high60 *float64
	if len(rows) > 0 {
		start := 0
		if len(rows) > 60 {
			start = len(rows) - 60
		}
		highest := rows[start].High
		for index := start + 1; index < len(rows); index++ {
			if rows[index].High > highest {
				highest = rows[index].High
			}
		}
		high60 = float64Pointer(highest)
	}

	var stage *string
	if latest != nil && ma20 != nil && ma60 != nil {
		switch {
		case latest.Close > *ma20 && *ma20 > *ma60:
			if return20 >= 0.08 && high60 != nil && latest.Close >= *high60*0.95 {
				stage = stringPointer("主升")
			} else {
				stage = stringPointer("上升")
			}
		case latest.Close < *ma20 && *ma20 < *ma60:
			stage = stringPointer("下行")
		case latest.Close < *ma20 && latest.Close >= *ma60:
			stage = stringPointer("调整")
		default:
			stage = stringPointer("震荡筑底")
		}
	}

	washoutLabel := strengthLabel(washoutScore)
	markupLabel := strengthLabel(markupScore)
	falseBreakoutLabel := riskLabel(falseBreakoutScore)
	defenseLabel := strengthLabel(defenseScore)
	volatilityLabel := riskLabel(volatilityScore)

	stockCharacter := "洗盘恢复" + washoutLabel +
		"·拉升" + markupLabel +
		"·假突破风险" + falseBreakoutLabel +
		"·护盘" + defenseLabel +
		"·波动" + volatilityLabel

	tags := []string{
		"画像版本：" + StockCharacterCalculationVersion,
		"洗盘：" + washoutLabel,
		"拉升：" + markupLabel,
		"假突破风险：" + falseBreakoutLabel,
		"护盘：" + defenseLabel,
		"波动：" + volatilityLabel,
	}
	if defense.RecoveryRate != nil {
		if *defense.RecoveryRate >= 0.5 {
			tags = append(tags, "止损：买入价×0.90")
		} else {
			tags = append(tags, "止损：买入价×0.93")
		}
	}

	keyLevels := StockCharacterKeyLevels{
		MA20: ma20,
		MA60: ma60,
	}
	if latest != nil {
		keyLevels.Close = float64Pointer(latest.Close)
	}
	if len(rows) > 0 {
		supportStart := 0
		if len(rows) > 20 {
			supportStart = len(rows) - 20
		}
		lowest := rows[supportStart].Low
		highest := rows[supportStart].High
		for index := supportStart + 1; index < len(rows); index++ {
			if rows[index].Low < lowest {
				lowest = rows[index].Low
			}
			if rows[index].High > highest {
				highest = rows[index].High
			}
		}
		keyLevels.Support20D = float64Pointer(lowest)
		keyLevels.Resistance20D = float64Pointer(highest)
	}

	return &StockCharacterProfile{
		Dimensions: StockCharacterDimensions{
			Washout: StockCharacterDimension{
				Score: washoutScore,
				Label: washoutLabel,
				Evidence: map[string]*float64{
					"events":        float64Pointer(float64(washoutEvents)),
					"recovered":     float64Pointer(float64(washoutRecovered)),
					"recovery_rate": ratioPointer(washoutRecovered, washoutEvents),
				},
			},
			Markup: StockCharacterDimension{
				Score: markupScore,
				Label: markupLabel,
				Evidence: map[string]*float64{
					"return_20d": float64Pointer(return20),
					"return_60d": float64Pointer(return60),
				},
			},
			FalseBreakout: StockCharacterDimension{
				Score: falseBreakoutScore,
				Label: falseBreakoutLabel,
				Evidence: map[string]*float64{
					"events":       float64Pointer(float64(breakoutEvents)),
					"failed":       float64Pointer(float64(falseBreakouts)),
					"failure_rate": ratioPointer(falseBreakouts, breakoutEvents),
				},
			},
			Defense: StockCharacterDimension{
				Score: defenseScore,
				Label: defenseLabel,
				Evidence: map[string]*float64{
					"events":        float64Pointer(float64(defense.EventCount)),
					"recovered":     float64Pointer(float64(defense.RecoveredCount)),
					"recovery_rate": cloneFloat64Pointer(defense.RecoveryRate),
				},
			},
			Volatility: StockCharacterDimension{
				Score: volatilityScore,
				Label: volatilityLabel,
				Evidence: map[string]*float64{
					"annualized_volatility": float64Pointer(annualizedVolatility),
				},
			},
		},
		Stage:          stage,
		StockCharacter: stockCharacter,
		Tags:           tags,
		KeyLevels:      keyLevels,
	}, nil
}

func ratioPointer(success, total int) *float64 {
	if total == 0 {
		return nil
	}
	return float64Pointer(float64(success) / float64(total))
}

func clampScore(value float64) float64 {
	return math.Round(math.Max(0, math.Min(100, value))*100) / 100
}

func ratioOrNeutral(success, total int) float64 {
	if total > 0 {
		return float64(success) / float64(total)
	}
	return 0.5
}

func strengthLabel(score float64) string {
	if score >= 70 {
		return "强"
	}
	if score >= 40 {
		return "中"
	}
	return "弱"
}

func riskLabel(score float64) string {
	if score >= 60 {
		return "高"
	}
	if score >= 30 {
		return "中"
	}
	return "低"
}
