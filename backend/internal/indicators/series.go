package indicators

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// ComputeSeries 完成单只标的的行情门禁、日正式指标与可选五维画像。
func ComputeSeries(rows []BarInput, freq string, withCharacter bool) (*SeriesResult, error) {
	gaps := ValidateInput(rows, freq)
	if gaps == nil {
		gaps = []ValidationGap{}
	}

	closes := make([]float64, len(rows))
	for index := range rows {
		closes[index] = rows[index].Close
	}
	points, err := CalculateIndicators(closes)
	if err != nil {
		return nil, err
	}

	status := "success"
	if len(gaps) > 0 {
		status = "untrusted"
	}
	result := &SeriesResult{
		Status: status,
		Gaps:   gaps,
		Points: points,
	}

	if !withCharacter || freq != "day" || status != "success" || len(rows) == 0 {
		return result, nil
	}
	kind := rows[0].Kind
	if kind != "stock" && kind != "etf" {
		return result, nil
	}

	defenseCount := len(rows)
	if defenseCount > 253 {
		defenseCount = 253
	}
	defenseStart := len(rows) - defenseCount
	defenseInputs := make([]DefenseInput, defenseCount)
	for index := defenseStart; index < len(rows); index++ {
		defenseInputs[index-defenseStart] = DefenseInput{
			Close: rows[index].Close,
			MA10:  points[index].MA10,
		}
	}
	defense := CalculateDefenseRecovery(defenseInputs, 252)

	profileCount := len(rows)
	if profileCount > 252 {
		profileCount = 252
	}
	profileStart := len(rows) - profileCount
	profileBars := make([]StockCharacterBar, profileCount)
	for index := profileStart; index < len(rows); index++ {
		profileBars[index-profileStart] = StockCharacterBar{
			Open:   rows[index].Open,
			High:   rows[index].High,
			Low:    rows[index].Low,
			Close:  rows[index].Close,
			Volume: rows[index].Volume,
			MA10:   points[index].MA10,
			MA20:   points[index].MA20,
			MA60:   points[index].MA60,
		}
	}
	profile, err := CalculateStockCharacterProfile(profileBars)
	if err != nil {
		return nil, err
	}
	result.Defense = &defense
	result.Profile = profile
	return result, nil
}

// FilterWarmupWindow 保留最近 years 个自然年内的日线，用于六年预热。
func FilterWarmupWindow(rows []BarInput, years int) []BarInput {
	if len(rows) == 0 || years <= 0 {
		return rows
	}
	latestDate, err := time.Parse("2006-01-02", rows[len(rows)-1].BarDate)
	if err != nil {
		return rows
	}
	cutoff := latestDate.AddDate(-years, 0, 0).Format("2006-01-02")
	for index := range rows {
		if rows[index].BarDate >= cutoff {
			return rows[index:]
		}
	}
	return rows[len(rows):]
}

// ComputeBatchParallel 使用固定 worker pool 并行计算全市场单序列结果。
func ComputeBatchParallel(series map[int64][]BarInput, freq string, withCharacter bool, workers int) map[int64]*SeriesResult {
	results := make(map[int64]*SeriesResult, len(series))
	if len(series) == 0 {
		return results
	}
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers > len(series) {
		workers = len(series)
	}

	ids := make([]int64, 0, len(series))
	inputs := make([][]BarInput, 0, len(series))
	for id, rows := range series {
		ids = append(ids, id)
		inputs = append(inputs, rows)
	}
	indexed := make([]*SeriesResult, len(ids))

	var cursor atomic.Int64
	var waiting sync.WaitGroup
	waiting.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer waiting.Done()
			for {
				index := int(cursor.Add(1)) - 1
				if index >= len(ids) {
					return
				}
				result, err := ComputeSeries(inputs[index], freq, withCharacter)
				if err != nil {
					result = &SeriesResult{
						Status: "untrusted",
						Gaps:   []ValidationGap{{Reason: err.Error()}},
						Points: []IndicatorPoint{},
					}
				}
				indexed[index] = result
			}
		}()
	}
	waiting.Wait()

	for index, id := range ids {
		results[id] = indexed[index]
	}
	return results
}
