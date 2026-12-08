package indicators

import (
	"fmt"
	"math"
)

// ValidateInput 严格复刻 service.ts 的行情门禁。
func ValidateInput(rows []BarInput, freq string) []ValidationGap {
	gaps := make([]ValidationGap, 0, 2)

	for _, row := range rows {
		if !isFinite(row.Open) || !isFinite(row.High) || !isFinite(row.Low) || !isFinite(row.Close) {
			gaps = append(gaps, ValidationGap{Reason: fmt.Sprintf("%s OHLC 包含非有限数值", row.BarDate)})
			break
		}
		if row.Low > math.Min(row.Open, row.Close) ||
			row.High < math.Max(row.Open, row.Close) ||
			row.Low > row.High {
			gaps = append(gaps, ValidationGap{Reason: fmt.Sprintf("%s OHLC 价格关系非法", row.BarDate)})
			break
		}
	}

	if freq != "day" || len(rows) == 0 {
		return gaps
	}

	firstKind := rows[0].Kind
	expectedAdjustment := ""
	switch firstKind {
	case "stock":
		expectedAdjustment = "forward"
	case "index", "board", "etf":
		expectedAdjustment = "none"
	}
	if expectedAdjustment != "" {
		for _, row := range rows {
			if row.Adjustment != expectedAdjustment {
				gaps = append(gaps, ValidationGap{
					Reason: fmt.Sprintf("%s 日线复权口径应为 %s，实际存在缺失或混用", firstKind, expectedAdjustment),
				})
				break
			}
		}
	}

	if firstKind == "stock" || firstKind == "etf" {
		start := 0
		if len(rows) > 252 {
			start = len(rows) - 252
		}
		for _, row := range rows[start:] {
			if !isFinite(row.Open) || row.Open <= 0 ||
				!isFinite(row.High) || row.High <= 0 ||
				!isFinite(row.Low) || row.Low <= 0 ||
				!isFinite(row.Close) || row.Close <= 0 {
				gaps = append(gaps, ValidationGap{
					Reason: fmt.Sprintf("%s 五维股性 OHLC 包含非有限或非正数值", row.BarDate),
				})
				break
			}
		}
	}

	return gaps
}
