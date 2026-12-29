package executor

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const sectorPlanRules = `主审按次日盘中可执行性排序，不按标的质量排序。保留各派交易风格，分别核对其入场逻辑、触发难度和反证；不要求回踩，不给任何形态或派别预留名额。独立核对 quotes 的实际量价及可用的 radar、deep，纠正 sources 的错判，不照搬派别结论。streak=1 才是首板，>1 为对应连板，缺失不推断。板数、收盘价、强压力及盈亏比由系统展示，文字只说明影响，不重复填数。
每只都填 plan：quality 标的质量、entry_score 次日进场推荐度各 1–100，均非概率。comparison 用本批同板块替代股优先对比，其次其他候选或空仓，点明为何选或不选。reason 写事实依据与缺项；risk 写结构失效、跳空放弃及反证。condition 按对应风格写盘中可观察的触发信号及板块配合；不能只等收盘确认或用当日全天量，不能预设次日成交或新买当日可卖出止损。
精选必须有可执行时段 window（早盘/午后/盘中）及可达区间 low、high（元，最多两位小数），区间上沿为最差计划买价，跳空越过不追。仅收盘可知、暂无明确机会则 rank=0，window=仅观察，缺区间省略上下沿。stop 仅有独立结构依据时填，在 risk 解释，否则省略；缺止损或强压力不编盈亏比，也不单项否决。宁可空仓。`

type sectorPlan struct {
	Setup      string  `json:"setup,omitempty"`
	Quality    int     `json:"quality"`
	EntryScore int     `json:"entry_score"`
	Comparison string  `json:"comparison"`
	Window     string  `json:"window"`
	Low        float64 `json:"low,omitempty"`
	High       float64 `json:"high,omitempty"`
	Stop       float64 `json:"stop,omitempty"`
}

var sectorPlanWindows = []string{"早盘", "午后", "盘中", "仅观察"}

// Only check explicit upside triggers, not a peer quote, time, volume or a cancellation price.
var sectorUpsideTrigger = regexp.MustCompile(`(?:站上|站回|突破|放量过|上破|收复|越过)(?:今日高点|前高|日高|高点|昨日高点)?\s*([0-9]+\.[0-9]+)`)

func exceedsPlan(condition string, high float64) bool {
	for _, m := range sectorUpsideTrigger.FindAllStringSubmatch(condition, -1) {
		v, err := strconv.ParseFloat(m[1], 64)
		if err == nil && v > high {
			return true
		}
	}
	return false
}

// Preserve the assessment, but do not promote an internally inconsistent
// entry to the pool. Never invent a wider zone to accommodate a second path.
func (run sectorRun) screenEntryConflicts(r *sectorReview) {
	if !run.requiresSectorPlan() {
		return
	}
	var removed []int
	for i := range r.Items {
		item := &r.Items[i]
		p := item.Plan
		if item.Rank <= 0 || p == nil || p.High <= 0 {
			continue
		}
		why := ""
		if exceedsPlan(item.Condition, p.High) || closeTriggerOutside(item.Condition, run.Daily.Stocks[item.Code].Price, p.High) {
			why = "确认价超过计划上沿"
		}
		if p.High <= run.Daily.Stocks[item.Code].Price && (strings.Contains(item.Condition, "回封涨停") || strings.Contains(item.Condition, "回封价确认")) {
			why = "次日回封要求与限价区间冲突"
		}
		if why != "" {
			removed = append(removed, item.Rank)
			item.Rank = 0
			item.Condition = why + "，仅观察，须重新核实盘中可执行区间。"
			p.Window, p.Low, p.High, p.Stop = "仅观察", 0, 0, 0
		}
	}
	if len(removed) == 0 {
		return
	}
	for i, item := range r.Items {
		for _, rank := range removed {
			if item.Rank > rank {
				r.Items[i].Rank--
			}
		}
	}
	r.Shortfall = fmt.Sprintf("有 %d 只触发条件与价格区间冲突，降为观察，不补位。", len(removed))
}

func closeTriggerOutside(text string, close, high float64) bool {
	if close < high {
		return false
	}
	for _, action := range []string{"站回", "收回", "收复", "站上", "突破"} {
		for _, anchor := range []string{"今日收盘", "今天收盘", "基准日收盘", "前收"} {
			if strings.Contains(text, action+anchor) && (close > high || strings.Contains(text, anchor+"上方") || strings.Contains(text, anchor+"价上方")) {
				return true
			}
		}
	}
	return false
}

// Match direct assertions only: history, negations and another stock's count are not today's claim.
var sectorBoardClaim = regexp.MustCompile(`^(?:本股|该股|个股)?(?:今天|今日|当日|收盘|为|是|已|走出|录得|实现|封住|晋级|涨停|收获|确认|属于|完成|斩获|[：:\s])*(首|[一二三四五六七八九十两]|[0-9]+)\s*(?:连)?板`)

func sectorStreakConflict(text string, streak int) bool {
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("，,。；;\n｜", r) }) {
		part = strings.TrimSpace(part)
		m := sectorBoardClaim.FindStringSubmatch(part)
		if m == nil || strings.Contains(part, "未核") || strings.Contains(part, "存疑") || strings.Contains(part, "不实") || strings.Contains(part, "错误") {
			continue
		}
		suffix := part[len(m[0]):]
		if strings.HasPrefix(suffix, "块") || strings.HasPrefix(suffix, "次日") || strings.HasPrefix(suffix, "后") || strings.HasPrefix(suffix, "价") {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			n = map[string]int{"首": 1, "一": 1, "两": 2, "二": 2, "三": 3, "四": 4, "五": 5, "六": 6, "七": 7, "八": 8, "九": 9, "十": 10}[m[1]]
		}
		if streak <= 0 || n != streak {
			return true
		}
	}
	return false
}

func sectorPlanSchema() map[string]any {
	score := map[string]any{"type": "integer", "minimum": 1, "maximum": 100}
	price := map[string]any{"type": "number", "exclusiveMinimum": 0}
	return marketObject(map[string]any{
		"quality": score, "entry_score": score, "comparison": marketJSONType("string"), "window": marketEnum(sectorPlanWindows...),
		"low": price, "high": price, "stop": price, "setup": marketEnum("pullback", "breakout", "other"),
	}, "quality", "entry_score", "comparison", "window")
}

func (run sectorRun) requiresSectorPlan() bool {
	return run.Phase == "postclose" && run.Daily != nil && run.Daily.ResearchVersion != ""
}

// Apply the same contract on model submission and on the reloaded branch receipts.
func (run sectorRun) validateReview(r *sectorReview, states []sectorState) error {
	if err := validateSectorReview(r, states, run.reviewLimit()); err != nil {
		return err
	}
	return run.validateReviewPlans(r)
}

func (run sectorRun) validateReviewPlans(r *sectorReview) error {
	for _, item := range r.Items {
		p := item.Plan
		if !run.requiresSectorPlan() {
			if p != nil {
				return fmt.Errorf("%s 本次不提交 plan", item.Code)
			}
			continue
		}
		if p == nil || p.Quality < 1 || p.Quality > 100 || p.EntryScore < 1 || p.EntryScore > 100 || strings.TrimSpace(p.Comparison) == "" || !slices.Contains(sectorPlanWindows, p.Window) {
			return fmt.Errorf("%s 需提交 plan：质量与进场推荐度应为 1–100，注明对比取舍及时段", item.Code)
		}
		q := run.Daily.Stocks[item.Code]
		if p.Setup != "" && p.Setup != "pullback" && p.Setup != "breakout" && p.Setup != "other" {
			return fmt.Errorf("%s 的 setup 必须为 pullback、breakout 或 other", item.Code)
		}
		claims := strings.ReplaceAll(item.Reason+"；"+item.Condition+"；"+item.Risk+"；"+p.Comparison, q.Name, "")
		if sectorStreakConflict(claims, q.Streak) {
			return fmt.Errorf("%s 当日板数与冻结事件不符或未核，请删除自行标注的板数", item.Code)
		}
		if item.Rank > 0 && (p.Window == "仅观察" || p.Low <= 0 || q.Price <= 0) {
			return fmt.Errorf("%s 精选需有收盘报价、盘中时段和信号区间，否则 rank 填 0", item.Code)
		}
		if item.Rank > 0 && exceedsPlan(item.Condition, p.High) {
			return fmt.Errorf("%s 确认价超出计划上沿。只保留区间内的一条路径，用区间上下沿指代价格，不附加突破追价方案", item.Code)
		}
		if p.Low < 0 || p.High < p.Low || p.Low == 0 && p.High != 0 || p.Stop < 0 || p.Stop > 0 && p.Low > 0 && p.Stop >= p.Low {
			return fmt.Errorf("%s 区间应满足 0 < low ≤ high；止损须低于区间，无依据则省略", item.Code)
		}
		for _, price := range []float64{p.Low, p.High, p.Stop} {
			if math.Round(price*100)/100 != price {
				return fmt.Errorf("%s 计划价格最多两位小数", item.Code)
			}
		}
	}
	return nil
}

func (item *sectorReviewItem) describePlan(day string, q sectorStock) {
	p := item.Plan
	quote := "收盘价缺失"
	if q.Price > 0 {
		quote = fmt.Sprintf("收盘 %.2f", q.Price)
	}
	if q.Streak == 1 {
		quote += " · 首板"
	} else if q.Streak > 1 {
		quote += fmt.Sprintf(" · %d连板", q.Streak)
	}
	item.Reason = fmt.Sprintf("%s %s｜质量 %d/100 · 进场推荐度 %d/100。%s 对比：%s", day, quote, p.Quality, p.EntryScore, item.Reason, p.Comparison)
	zone := "区间待核"
	if p.Low > 0 {
		zone = fmt.Sprintf("%.2f–%.2f，跳空越过上沿不追", p.Low, p.High)
	}
	item.Condition = fmt.Sprintf("次日%s · %s；%s", p.Window, zone, item.Condition)
	stop := "止损位未核"
	if p.Stop > 0 {
		stop = fmt.Sprintf("止损 %.2f", p.Stop)
	}
	verified := q.Price > 0 && q.Resistance > q.Price && strings.TrimSpace(q.Evidence) != "" && (q.Basis == "前高" || q.Basis == "新高" || q.Basis == "连续放量交易日价格中枢")
	target := "强压力未核"
	if verified {
		target = fmt.Sprintf("强压力 %.2f（%s）", q.Resistance, q.Evidence)
	}
	ratio := func(price float64) string {
		if !verified || p.Stop <= 0 || price <= p.Stop || price >= q.Resistance {
			return "不可算"
		}
		return fmt.Sprintf("%.2f:1", (q.Resistance-price)/(price-p.Stop))
	}
	item.Risk = fmt.Sprintf("%s；%s，%s。盈亏比：现价（收盘）%s，计划（区间上沿）%s。", item.Risk, stop, target, ratio(q.Price), ratio(p.High))
}
