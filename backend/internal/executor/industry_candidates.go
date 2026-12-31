package executor

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
)

// Search terms are public industry terms only. A narrower, body-only match
// binds an amount to its subject, scope and unit before the model can cite it.
type industryTarget struct {
	topic, query, name, unit string
	maxDays                  int
	match                    *regexp.Regexp
}

func target(topic, query, name, unit string, days int, pattern string) industryTarget {
	return industryTarget{topic, query, name, unit, days, regexp.MustCompile(pattern)}
}

const amount = `(?P<value>-?[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?)`
const asOfDay = `(?:(?P<year>20[0-9]{2})年)?(?P<month>[0-9]{1,2})月(?P<day>[0-9]{1,2})日`
const asOfMonth = `(?:(?P<year>20[0-9]{2})年)?(?P<month>[0-9]{1,2})月`
const yearToDate = `(?P<year>20[0-9]{2})年(?:1[-—至]|前)(?P<month>[0-9]{1,2})个?月`

var industryTargets = []industryTarget{
	target("copper", "铜精矿TC", "铜精矿现货加工费", "美元/干吨", 28, `铜精矿现货TC[^。]{0,54}?`+asOfDay+`当周报`+amount+`美元/干吨`),
	target("copper", "LME铜库存", "伦敦金属交易所铜库存", "吨", 10, `LME铜库存[：为]`+amount+`吨`),
	target("aluminum", "氧化铝周度产量", "氧化铝周产量", "万吨", 14, `氧化铝(?:全国)?周度产量(?:为)?`+amount+`万吨`),
	target("aluminum", "铝锭社会库存", "国内铝锭社会库存", "万吨", 14, `国内铝锭社会库存为`+amount+`万吨`),
	target("gold", "黄金储备", "中国央行黄金储备", "万盎司", 62, `中国央行[^。]{0,40}?`+asOfMonth+`末，(?:官方)?黄金储备[达为]`+amount+`万盎司`),
	target("gold", "黄金ETF持仓", "SPDR黄金持仓", "吨", 10, `SPDR黄金持仓(?:减少|增加)[0-9.]+吨至`+amount+`吨`),
	target("lithium", "碳酸锂周度产量", "碳酸锂周产量（SMM）", "吨", 21, `SMM统计，截至`+asOfDay+`(?:当周)?，碳酸锂周度产量为`+amount+`吨`),
	target("lithium", "碳酸锂社会库存", "碳酸锂社会库存（SMM）", "万吨", 21, `截至`+asOfDay+`，SMM统计的碳酸锂社会库存为`+amount+`万吨`),
	target("lithium", "动力电池装车量", "国内动力电池装车量", "GWh", 62, asOfMonth+`，(?:我国|国内)动力电池装车量(?:为|达)?`+amount+`GWh`),
	target("coal", "动力煤", "55港样本动力煤库存", "万吨", 21, `截至`+asOfDay+`，(?:Mysteel|我的钢铁网)统计55个港口样本动力煤库存`+amount+`万吨`),
	target("steel", "钢厂盈利率", "247家钢厂日均铁水", "万吨/日", 21, `截至`+asOfDay+`当周，调研247家钢厂[^。；]{0,53}?日均铁水产量为`+amount+`万吨`),
	target("steel", "钢厂盈利率", "247家钢厂盈利率", "%", 21, `截至`+asOfDay+`当周，调研247家钢厂[^。；]{0,38}?盈利率为`+amount+`%`),
	target("steel", "钢厂盈利率", "45港进口铁矿库存", "万吨", 21, `截至`+asOfDay+`当周，统计全国45个港口进口铁矿库存总量为`+amount+`万吨`),
	target("chemicals", "甲醇港口库存", "中国甲醇港口库存", "万吨", 21, `截至`+asOfDay+`，中国甲醇港口库存总量[为在]`+amount+`万吨`),
	target("potash", "钾肥", "港口进口氯化钾库存", "万吨", 35, `(?:国内)?港口的?进口氯化钾库存量?(?:达到|为|达)`+amount+`万吨`),
	target("potash", "钾肥", "钾肥进口大合同（到岸价）", "美元/吨", 365, asOfDay+`，中方钾肥进口谈判[^。]{0,50}?确定(?P<contract>20[0-9]{2})年度(?:中国)?钾肥进口大合同价格为`+amount+`美元/吨（CFR）`),
	target("livestock", "生猪屠宰量", "重点企业日均屠宰", "万头/日", 14, `国内生猪重点屠宰企业[^。]{0,30}?周内日均屠宰量`+amount+`万头`),
	target("livestock", "自繁自养", "自繁自养利润", "元/头", 21, asOfDay+`自繁自养、外购仔猪养殖利润分别为`+amount+`元/头`),
	target("pv", "光伏组件产量", "组件产量（累计）", "GW", 92, yearToDate+`光伏制造端[^。]{0,52}。{1,2}同期，[^。]{0,75}?组件产量`+amount+`GW`),
	target("pv", "光伏组件产量", "硅片产量（累计）", "GW", 92, yearToDate+`光伏制造端[^。]{0,52}。{1,2}同期，硅片产量`+amount+`GW`),
	target("pv", "组件报价", "集中式N型182组件报价", "元/瓦", 14, `集中式N型182组件报价`+amount+`元/瓦`),
	target("pv", "多晶硅排产", "多晶硅排产（约）", "万吨", 40, `多晶硅供给[^。]{0,18}?`+asOfMonth+`排产`+amount+`万吨左右`),
	target("wind", "风电机组招标", "风电场分批并网（单项目）", "万千瓦", 30, asOfDay+`[^。]{0,36}?风电场第[一二三四五六七八九十0-9]+批`+amount+`万千瓦风电机组(?:顺利)?并网`),
	target("shipping", "造船完工量", "我国造船完工量（累计）", "万载重吨", 145, yearToDate+`我国造船完工量`+amount+`万载重吨`),
	target("shipping", "造船完工量", "我国新接造船订单（累计）", "万载重吨", 145, yearToDate+`我国造船完工量[^。]{0,36}?新接订单量`+amount+`万载重吨`),
}

// Index excerpts are used only to select pages for full-text matching.
var searchHints = map[string]string{
	"铜精矿现货加工费":     "铜精矿现货TC.{0,58}美元",
	"中国央行黄金储备":     "黄金储备[达为][0-9.]+万盎司",
	"碳酸锂周产量（SMM）":  "碳酸锂周度产量为[0-9]",
	"碳酸锂社会库存（SMM）": "碳酸锂社会库存为[0-9]",
	"55港样本动力煤库存":   "港口样本动力煤库存",
	"247家钢厂日均铁水":   "调研247家|247家钢厂高炉开工率",
	"247家钢厂盈利率":    "调研247家|247家钢厂高炉开工率",
	"45港进口铁矿库存":    "调研247家|45个港口进口铁矿库存",
	"钾肥进口大合同（到岸价）": "钾肥进口大合同价格为",
	"组件产量（累计）":     "组件产量[0-9.]+GW",
	"硅片产量（累计）":     "硅片产量[0-9.]+GW",
	"风电场分批并网（单项目）": "万千瓦风电机组(?:顺利)?并网",
	"我国新接造船订单（累计）": "我国造船完工量",
}

// Events stay as attributed quotations, never synthetic indicator values.
var eventTargets = map[string]struct{ subject, query string }{
	"copper": {"铜矿", "铜矿停产"}, "aluminum": {"电解铝", "电解铝减产"}, "gold": {"金矿", "金矿投产"}, "lithium": {"锂矿", "锂矿复产"},
	"coal": {"煤矿", "煤矿停产"}, "steel": {"高炉", "高炉检修"}, "chemicals": {"甲醇", "甲醇装置"}, "potash": {"钾肥", "钾肥大合同"},
	"livestock": {"生猪", "生猪调控"}, "pv": {"光伏", "光伏减产"}, "wind": {"风电", "风电场并网"}, "shipping": {"集装箱船", "集装箱船"},
}
var eventAction = regexp.MustCompile(`停产|复产|停工|开工|投产|检修|限产|减产|签订|签署|中标|交付|并网|关停|核准|新政|发布通知`)
var uncertainEvent = regexp.MustCompile(`预计|有望|拟于|或将|传闻|计划于|将于|预期|可能|传出|建议|有待|若停产|复产仍需|尚未|暂未|将在|拟建|拟投产`)

func validIndustryEvent(topic, text string) bool {
	rule, ok := eventTargets[topic]
	if !ok || uncertainEvent.MatchString(text) {
		return false
	}
	clean := strings.NewReplacer("冶金矿", "冶金行业", "开工率", "负荷", "开工负荷", "负荷", "开工水平", "负荷", "开工情况", "负荷").Replace(text)
	if !strings.Contains(clean, rule.subject) {
		return false
	}
	return eventAction.MatchString(clean)
}

// Keep complete sentences. A match window can cut through a name or a unit.
func eventSentence(body, excerpt string) string {
	start := strings.Index(body, excerpt)
	if start < 0 {
		return ""
	}
	if pos := strings.LastIndexAny(body[:start], "。！？"); pos >= 0 {
		start = pos + len("。")
	} else {
		start = 0
	}
	sentence := body[start:]
	if end := strings.IndexAny(sentence, "。！？"); end >= 0 {
		sentence = sentence[:end]
	}
	if len([]rune(sentence)) > 180 {
		return ""
	}
	return sentence
}

type industryCandidate struct {
	Topic            string `json:"topic"`
	Indicator        string `json:"indicator"`
	Period           string `json:"period"`
	Unit             string `json:"unit"`
	Published        string `json:"published"`
	Publisher        string `json:"publisher"`
	Text             string `json:"text"`
	End, URL, Number string `json:"-"`
	Body             string `json:"-"`
}

func (t industryTarget) candidate(a datasource.IndustryArticle, match []string, now time.Time) (industryCandidate, bool) {
	c := industryCandidate{Topic: t.topic, Indicator: t.name, Unit: t.unit, Published: a.Day, Publisher: a.Publisher, Text: match[0], URL: a.URL}
	capture := func(group string) string {
		if i := t.match.SubexpIndex(group); i >= 0 {
			return match[i]
		}
		return ""
	}
	pub, err := time.Parse(time.DateOnly, a.Day)
	if err != nil || pub.After(now) {
		return c, false
	}
	c.End, c.Period = a.Day, a.Day+" 报道"
	if month := capture("month"); month != "" {
		y := pub.Year()
		if raw := capture("year"); raw != "" {
			y, _ = strconv.Atoi(raw)
		}
		m, _ := strconv.Atoi(month)
		if m < 1 || m > 12 {
			return c, false
		}
		if capture("year") == "" && m > int(pub.Month()) {
			y--
		}
		at := time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC)
		c.Period = at.Format("2006-01")
		if t.name == "多晶硅排产（约）" {
			c.Period += " 排产"
			at = pub
		} else if day := capture("day"); day != "" {
			n, _ := strconv.Atoi(day)
			if n < 1 || n > at.Day() {
				return c, false
			}
			at = time.Date(y, time.Month(m), n, 0, 0, 0, 0, time.UTC)
			c.Period = at.Format(time.DateOnly)
		}
		if contract := capture("contract"); contract != "" {
			c.Period = contract + " 年度 · " + c.Period + " 签订"
		}
		if at.After(pub) || at.AddDate(0, 0, t.maxDays).Before(now) {
			return c, false
		}
		c.End = at.Format(time.DateOnly)
	}
	c.Number = capture("value")
	c.Body = a.Text
	if t.unit == "" {
		c.Text = eventSentence(c.Body, c.Text)
	}
	return c, true
}

func searchIndustryCandidates(ctx context.Context, targets []industryTarget, now time.Time) ([]industryCandidate, []string) {
	var out []industryCandidate
	var gaps []string
	var search datasource.IndustrySearch
	var potash []datasource.IndustryArticle
	for _, t := range targets {
		if ctx.Err() != nil {
			break
		}
		since := now.AddDate(0, 0, -t.maxDays).Format(time.DateOnly)
		// Index excerpts often omit time qualifiers or the preceding sentence.
		pattern := t.match
		if hint := searchHints[t.name]; hint != "" {
			pattern = regexp.MustCompile(hint)
		}
		articles, err := search.Search(ctx, t.query, pattern, since)
		if t.topic == "potash" {
			if potash == nil {
				potash, _ = datasource.PotashArticles(ctx, now.AddDate(0, 0, -60).Format(time.DateOnly))
			}
			articles = append(articles, potash...)
		}
		if err != nil && len(articles) == 0 {
			gaps = append(gaps, t.name+"检索失败")
			continue
		}
		seen := map[string]bool{}
		count := 0
		for _, a := range articles {
			if a.Day < since || seen[a.URL] {
				continue
			}
			seen[a.URL] = true
			var latest industryCandidate
			for _, match := range t.match.FindAllStringSubmatch(a.Text, -1) {
				c, ok := t.candidate(a, match, now)
				if !ok || (t.unit == "" && !validIndustryEvent(t.topic, c.Text)) {
					continue
				}
				if c.End > latest.End {
					latest = c
				}
			}
			if latest.Text != "" {
				out = append(out, latest)
				count++
			}
			if count >= 4 {
				break
			}
		}
	}
	return out, gaps
}

func supplementTargets(active map[string]string) []industryTarget {
	var targets []industryTarget
	for _, t := range industryTargets {
		if active[t.topic] != "" {
			targets = append(targets, t)
		}
	}
	for topic, rule := range eventTargets {
		if active[topic] == "" {
			continue
		}
		pattern := `[^。！？]{0,48}` + rule.subject + `[^。！？]{0,38}(?:` + eventAction.String() + `)[^。！？]{0,45}`
		targets = append(targets, target(topic, rule.query, "产业事件", "", 14, pattern))
	}
	return targets
}
