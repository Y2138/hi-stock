package indicators

import (
	"errors"
	"math"
)

const indicatorColumnCount = 8

// CalculateIndicators 按正式日线指标三版计算 SMA、MACD 与 Wilder RSI14。
//
// 所有可用值写入同一块连续 float64 缓冲，IndicatorPoint 仅持有缓冲内指针，
// 避免逐值堆分配；空值与未成熟窗口保持 nil。
func CalculateIndicators(closes []float64) ([]IndicatorPoint, error) {
	for _, closeValue := range closes {
		if !isFinite(closeValue) {
			return nil, errors.New("指标输入包含非有限收盘价")
		}
	}

	count := len(closes)
	if count == 0 {
		return []IndicatorPoint{}, nil
	}

	values := make([]float64, count*indicatorColumnCount)
	points := make([]IndicatorPoint, count)

	var sum5, sum10, sum20, sum60 float64
	for index, closeValue := range closes {
		base := index * indicatorColumnCount
		sum5 += closeValue
		sum10 += closeValue
		sum20 += closeValue
		sum60 += closeValue
		if index >= 5 {
			sum5 -= closes[index-5]
		}
		if index >= 10 {
			sum10 -= closes[index-10]
		}
		if index >= 20 {
			sum20 -= closes[index-20]
		}
		if index >= 60 {
			sum60 -= closes[index-60]
		}
		if index+1 >= 5 {
			values[base] = sum5 / 5
			points[index].MA5 = &values[base]
		}
		if index+1 >= 10 {
			values[base+1] = sum10 / 10
			points[index].MA10 = &values[base+1]
		}
		if index+1 >= 20 {
			values[base+2] = sum20 / 20
			points[index].MA20 = &values[base+2]
		}
		if index+1 >= 60 {
			values[base+3] = sum60 / 60
			points[index].MA60 = &values[base+3]
		}
	}

	alpha12 := 2.0 / (12.0 + 1.0)
	alpha26 := 2.0 / (26.0 + 1.0)
	var state12, state26 float64
	for index, closeValue := range closes {
		if index == 0 {
			state12 = closeValue
			state26 = closeValue
		} else {
			state12 = alpha12*closeValue + (1-alpha12)*state12
			state26 = alpha26*closeValue + (1-alpha26)*state26
		}
		if index+1 >= 12 && index+1 >= 26 {
			base := index * indicatorColumnCount
			values[base+4] = state12 - state26
			points[index].DIF = &values[base+4]
		}
	}

	alpha9 := 2.0 / (9.0 + 1.0)
	var state9 float64
	valid9 := 0
	for index := 0; index < count; index++ {
		difPointer := points[index].DIF
		if difPointer == nil {
			continue
		}
		difValue := *difPointer
		if valid9 == 0 {
			state9 = difValue
		} else {
			state9 = alpha9*difValue + (1-alpha9)*state9
		}
		valid9++
		if valid9 < 9 {
			continue
		}
		base := index * indicatorColumnCount
		values[base+5] = state9
		points[index].DEA = &values[base+5]
		values[base+6] = difValue - state9
		points[index].MACDHist = &values[base+6]
	}

	const rsiPeriod = 14
	if count > rsiPeriod {
		var averageGain, averageLoss float64
		for index := 1; index <= rsiPeriod; index++ {
			change := closes[index] - closes[index-1]
			averageGain += math.Max(change, 0)
			averageLoss += math.Max(-change, 0)
		}
		averageGain /= rsiPeriod
		averageLoss /= rsiPeriod
		setRSI(values, points, rsiPeriod, averageGain, averageLoss)
		for index := rsiPeriod + 1; index < count; index++ {
			change := closes[index] - closes[index-1]
			averageGain = (averageGain*(rsiPeriod-1) + math.Max(change, 0)) / rsiPeriod
			averageLoss = (averageLoss*(rsiPeriod-1) + math.Max(-change, 0)) / rsiPeriod
			setRSI(values, points, index, averageGain, averageLoss)
		}
	}

	return points, nil
}

func setRSI(values []float64, points []IndicatorPoint, index int, averageGain, averageLoss float64) {
	var rsiValue float64
	if averageLoss == 0 {
		if averageGain == 0 {
			rsiValue = 50
		} else {
			rsiValue = 100
		}
	} else {
		rsiValue = 100 - 100/(1+averageGain/averageLoss)
	}
	base := index * indicatorColumnCount
	values[base+7] = rsiValue
	points[index].RSI14 = &values[base+7]
}

func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func float64Pointer(value float64) *float64 {
	return &value
}

func cloneFloat64Pointer(value *float64) *float64 {
	if value == nil {
		return nil
	}
	return float64Pointer(*value)
}

func stringPointer(value string) *string {
	return &value
}
