package executor

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

var firstHourClaim = regexp.MustCompile(`(?:首小时|开盘后一小时|首个小时|首根30m|首个30分钟)(?:冲高|上冲|高点|最高点)?(?:但)?(?:未过|未能突破|未突破|未超过|没有超过)(?:前收|昨收)`)
var hypotheticalHour = regexp.MustCompile(`假设|若|如果|预计|明天|次日|明日|可能|能否|并非|不能说|反例|假如|假使|预期|不代表|昨日|前日`)
var insideMain = regexp.MustCompile(`(?:综合点估计|点预测|点估计|综合预测)[^。；？！\n]{0,45}(?:落在|处于|位于)主情景(?:的)?收盘区间内`)

func validateFirstHour(f marketFacts, text string) error {
	if !firstHourClaim.MatchString(text) {
		return nil
	}
	names := map[string]string{"上证指数": "000001.SH", "上证综指": "000001.SH", "沪指": "000001.SH", "沪深300": "000300.SH", "创业板指": "399006.SZ", "科创50": "000688.SH"}
	for _, clause := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("。；;，,！？\n", r) }) {
		if !firstHourClaim.MatchString(clause) || hypotheticalHour.MatchString(clause) {
			continue
		}
		codes := marketCore
		for name, code := range names {
			if strings.Contains(clause, name) {
				codes = []string{code}
				break
			}
		}
		if len(codes) > 1 && strings.Contains(clause, "上证首") {
			codes = []string{"000001.SH"}
		}
		if len(codes) > 1 {
			trimmed := strings.TrimSpace(clause)
			broad := strings.HasPrefix(trimmed, "首小时") || strings.Contains(clause, "核心指数") ||
				strings.Contains(clause, "早盘") || strings.Contains(clause, "大盘") ||
				strings.Contains(clause, "全天") || strings.Contains(clause, "盘初") ||
				strings.Contains(clause, "市场")
			if !broad {
				continue
			}
		}
		all := true
		for _, code := range codes {
			prev, high := 0.0, 0.0
			for _, b := range f.Indices {
				if b.Code == code && b.PrevClose != nil {
					prev = *b.PrevClose
				}
			}
			for _, b := range f.Intraday {
				if b.Code != code || b.Freq != "30m" || b.High == nil || b.At.After(f.AsOf) || !f.Cutoff.IsZero() && (b.At.After(f.Cutoff) || b.AvailableAt != nil && b.AvailableAt.After(f.Cutoff)) {
					continue
				}
				at := b.At.In(marketTZ)
				clock := at.Format(time.TimeOnly)
				if at.Format(time.DateOnly) == f.TradeDate && (clock == "10:00:00" || clock == "10:30:00" && !strings.Contains(clause, "30")) {
					high = math.Max(high, *b.High)
				}
			}
			if !(prev > 0 && high > prev) || math.IsInf(high, 0) {
				all = false
				break
			}
			if len(codes) == 1 {
				return fmt.Errorf("首小时事实冲突：%s 已完成分时高点 %.2f 超过前收 %.2f，请区分冲高与站稳", code, high, prev)
			}
		}
		if all {
			return fmt.Errorf("首小时事实冲突：四个核心指数均曾超过前收；请明确所指指数及回落时点")
		}
	}
	return nil
}

func (c *marketConclusion) checkMainPoint(point float64) error {
	text := c.TrendSummary
	if c.Judgement != nil {
		text += "。" + c.Judgement.Outlook
	}
	if !insideMain.MatchString(text) {
		return nil
	}
	var main *marketScenario
	for i := range c.Scenarios {
		s := &c.Scenarios[i]
		if main == nil || *s.Probability > *main.Probability || *s.Probability == *main.Probability && s.Key == "base" {
			main = s
		}
	}
	if main != nil && main.Path != nil && (point < main.Path.CloseLow-0.005 || point > main.Path.CloseHigh+0.005) {
		return fmt.Errorf("综合点估计 %.2f 不在主情景收盘区间 %.2f–%.2f 内。可保留预测，改正文字并说明概率权衡", point, main.Path.CloseLow, main.Path.CloseHigh)
	}
	return nil
}
