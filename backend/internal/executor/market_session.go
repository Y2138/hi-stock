package executor

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Derive from the actual submission input, including during replay. An unfinished
// interval and the lunch break are never missing bars.
type marketSession struct {
	Code      string   `json:"code"`
	Intervals []string `json:"completed"`
	Missing   []string `json:"missing"`
	High      []string `json:"high_intervals,omitempty"`
	Low       []string `json:"low_intervals,omitempty"`
	Morning   *float64 `json:"morning_turnover,omitempty"`
	Afternoon *float64 `json:"afternoon_turnover,omitempty"`
	Tail      *float64 `json:"tail_turnover,omitempty"`
	History   int      `json:"history_days"`
}

func marketSessions(f marketFacts, index string) []marketSession {
	day, err := time.ParseInLocation(time.DateOnly, f.TradeDate, marketTZ)
	if err != nil || f.AsOf.Before(day) {
		return nil
	}
	codes := marketCore
	if index != "" {
		codes = []string{index}
	}
	var out []marketSession
	for _, code := range codes {
		s := marketSession{Code: code, Intervals: []string{}, Missing: []string{}}
		for _, b := range f.History {
			if b.Code == code {
				s.History++
			}
		}
		bars := map[uint8]marketBar{}
		for _, b := range f.Intraday {
			if b.Code == code && b.Freq == "30m" && b.At.In(marketTZ).Format(time.DateOnly) == f.TradeDate && !b.At.After(f.AsOf) {
				bars[dailySlot(b.At)] = b
			}
		}
		var high, low float64
		var morning, afternoon float64
		goodHigh, goodLow, am, pm := true, true, true, true
		for i, clock := range dailySlots {
			at, _ := time.ParseInLocation("2006-01-02 15:04", f.TradeDate+" "+clock, marketTZ)
			if at.After(f.AsOf) {
				break
			}
			label := marketBarInterval(at)
			b, ok := bars[1<<i]
			if i < 4 {
				am = am && validIntervalAmount(b.Turnover)
				if am {
					morning += *b.Turnover
				}
			} else {
				pm = pm && validIntervalAmount(b.Turnover)
				if pm {
					afternoon += *b.Turnover
				}
			}
			if !ok {
				s.Missing = append(s.Missing, label)
				continue
			}
			s.Intervals = append(s.Intervals, label)
			if b.High == nil || *b.High <= 0 {
				goodHigh = false
			} else {
				if *b.High > high {
					high = *b.High
					s.High = nil
				}
				if *b.High == high {
					s.High = append(s.High, label)
				}
			}
			if b.Low == nil || *b.Low <= 0 {
				goodLow = false
			} else {
				if low == 0 || *b.Low < low {
					low = *b.Low
					s.Low = nil
				}
				if *b.Low == low {
					s.Low = append(s.Low, label)
				}
			}
		}
		if !goodHigh || len(s.Missing) > 0 {
			s.High = nil
		}
		if !goodLow || len(s.Missing) > 0 {
			s.Low = nil
		}
		if am && f.AsOf.Sub(day) >= 11*time.Hour+30*time.Minute {
			s.Morning = &morning
		}
		if f.AsOf.Sub(day) >= 15*time.Hour {
			if pm {
				s.Afternoon = &afternoon
			}
			if v := bars[128].Turnover; validIntervalAmount(v) {
				s.Tail = v
			}
		}
		out = append(out, s)
	}
	return out
}

// Supply the same grouped intervals to the model and to readers. Do not infer
// the order of transactions within a bar, or extrema for an incomplete day.
func marketTurningPoints(f marketFacts, sessions []marketSession) string {
	if len(sessions) != len(marketCore) {
		return ""
	}
	var parts []string
	for _, label := range []string{"低点", "高点"} {
		groups := map[string][]string{}
		var intervals []string
		for _, s := range sessions {
			if len(s.Intervals) != len(dailySlots) || len(s.High) != 1 || len(s.Low) != 1 {
				return ""
			}
			at := s.High[0]
			if label == "低点" {
				at = s.Low[0]
			}
			name := s.Code
			for _, b := range f.Indices {
				if b.Code == s.Code && b.Name != "" {
					name = b.Name
					break
				}
			}
			if len(groups[at]) == 0 {
				intervals = append(intervals, at)
			}
			groups[at] = append(groups[at], name)
		}
		slices.Sort(intervals)
		for _, at := range intervals {
			who := strings.Join(groups[at], "、")
			if len(groups[at]) == len(marketCore) {
				who = "四个核心指数"
			}
			parts = append(parts, who+"的日内"+label+"在 "+at)
		}
	}
	return strings.Join(parts, "，") + "。"
}

func rankedMarketReturns(f marketFacts) []marketBar {
	rows := slices.DeleteFunc(slices.Clone(f.Indices), func(b marketBar) bool { return b.Return == nil || b.Name == "" || b.Date != f.TradeDate })
	slices.SortStableFunc(rows, func(a, b marketBar) int { return cmp.Compare(*b.Return, *a.Return) })
	return rows
}

// Check only explicit, unqualified return rankings, not qualitative forecasts.
var rankClaim = regexp.MustCompile(`(上证指数|上证50|上证|中证1000|中证500|深证成指|创业板指?|科创50|沪深300)\s*[+\-−]?\d+(?:\.\d+)?[%％]\s*(最弱|最强|跌幅最大|涨幅最大)`)

func validateMarketRank(f marketFacts, summary string) error {
	rows := rankedMarketReturns(f)
	if len(rows) < 2 {
		return nil
	}
	for _, m := range rankClaim.FindAllStringSubmatch(summary, -1) {
		best := rows[0]
		if m[2] == "最弱" || m[2] == "跌幅最大" {
			best = rows[len(rows)-1]
		}
		name := m[1]
		if name == "上证" {
			name = "上证指数"
		}
		if name == "创业板" {
			name = "创业板指"
		}
		for _, b := range rows {
			if b.Name == name && fmt.Sprintf("%.2f", *best.Return) != fmt.Sprintf("%.2f", *b.Return) {
				return fmt.Errorf("按本次指数涨跌幅排序，%s为%s（%+.2f%%），请修正或注明比较范围", m[2], best.Name, *best.Return)
			}
		}
	}
	return nil
}

func marketStageInput(f marketFacts, sessions []marketSession) string {
	note := "\n本阶段核心指数已完成30分钟线核对（上海时间，成交额为元，尾段14:30–15:00）。只按 missing 报缺，不把观察区间高低当作未收盘全天高低。"
	if len(f.IntradayIndicators) > 0 {
		note += "intraday_indicators 仅是30分钟周期，引用MA、MACD必须标明30分钟，不能当作日线指标。"
	}
	if len(f.DailyIndicators) > 0 {
		note += "daily_indicators 按 date 截至的连续收盘日线计算MA、MACD、RSI14与区间涨跌幅，null表示窗口不足。引用其ref作趋势证据，不能代替实际高低价。"
	}
	var ranks []string
	for _, b := range rankedMarketReturns(f) {
		ranks = append(ranks, fmt.Sprintf("%s %+.2f%%", b.Name, *b.Return))
	}
	if len(ranks) > 1 {
		note += "本次指数按涨跌幅从高到低排列为" + strings.Join(ranks, "、") + "。"
	}
	if times := marketTurningPoints(f, sessions); times != "" {
		note += "系统自动列出以下时段，摘要不要重复列举或合并不同的高低点，直接分析影响。" + times
	}
	note += "融资余额、北向成交额、ETF份额按次晨披露处理，T日盘后未见T日值属正常时差，不列异常或缺口。各系列分别取截止前最新已披露值，注明所属日 trade_date，与 prior_observation_date 对照；过期仅作背景，不能冒充当日或跨日合计。北向成交额不是净流入，ETF份额不是资金金额。"
	return marketJSONString(f) + note + "\n" + marketJSONString(sessions)
}

var (
	invalidStockTail = regexp.MustCompile(`(?:A股|个股|股票|沪深|上证|创业板|科创板)[^。；\n]{0,24}(?:14[:：]30|尾盘|最后半小时)\s*(?:至|到|[-~—–～])?\s*15[:：]30`)
	invalidTail      = regexp.MustCompile(`(?:14[:：]30|尾盘|最后半小时)\s*(?:至|到|[-~—–～])?\s*15[:：]30`)
	falseGap         = regexp.MustCompile(`(?:分时|30\s*分钟线).{0,9}仅覆盖\s*11:00|(?:09:30|9:30)\s*[-—–至~]\s*11:00.{0,12}(?:未给出|缺失|缺段|无数据)|(?:早盘|上午)分时(?:缺失|缺段|未提供)`)
	falseHistory     = regexp.MustCompile(`(?i)history\s*(?:为|=|是|:)\s*null|(?:无|缺少|未提供)(?:此前|前期|T日之前的)?历史日线`)
	extremumClaim    = regexp.MustCompile(`(四(?:个)?(?:核心|重点)?指数|上证指数|上证|沪深300|创业板指?|科创50|000001\.SH|000300\.SH|399006\.SZ|000688\.SH)(?:一致[：:][^。；除外]{0,32}?)?(?:均|都)?(?:在|于)?\s*(\d{1,2}:\d\d)\s*[-—–至~]\s*(\d{1,2}:\d\d)[^。；]{0,7}?(?:日内|全天|当日)(高|低)点`)
)

func validateMarketText(sessions []marketSession, text string) error {
	var conflicts []error
	if invalidTail.MatchString(text) {
		conflicts = append(conflicts, errors.New("A股尾盘最后半小时为14:30–15:00，请修正时间"))
	}
	if len(sessions) == 0 {
		return errors.Join(conflicts...)
	}
	complete, history := true, true
	for _, s := range sessions {
		complete = complete && len(s.Intervals) == len(dailySlots) && len(s.Missing) == 0
		history = history && s.History > 0
	}
	if complete && falseGap.MatchString(text) {
		conflicts = append(conflicts, errors.New("本阶段标的09:30–15:00均有8根30分钟线，请删除早盘缺失说法并重新核对"))
	}
	if history && falseHistory.MatchString(text) {
		conflicts = append(conflicts, errors.New("已提供历史日线，请按实际覆盖期修正"))
	}
	if !complete {
		return errors.Join(conflicts...)
	}
	for _, m := range extremumClaim.FindAllStringSubmatch(text, -1) {
		code := map[string]string{"上证": "000001.SH", "上证指数": "000001.SH", "沪深300": "000300.SH", "创业板": "399006.SZ", "创业板指": "399006.SZ", "科创50": "000688.SH"}[m[1]]
		interval := m[2] + "–" + m[3]
		if len(m[2]) == 4 {
			interval = "0" + interval
		}
		if !slices.Contains(sessions[0].Intervals, interval) {
			continue
		}
		for _, s := range sessions {
			if !strings.HasPrefix(m[1], "四") && code != s.Code && m[1] != s.Code {
				continue
			}
			actual := s.High
			if m[4] == "低" {
				actual = s.Low
			}
			if len(actual) > 0 && !slices.Contains(actual, interval) {
				return errors.Join(append(conflicts, fmt.Errorf("%s 日内%s点在 %s，请分别核对各指数", s.Code, m[4], strings.Join(actual, "、")))...)
			}
		}
	}
	return errors.Join(conflicts...)
}
