package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// IndustryDocument preserves the source independently of the extracted values.
// Only locally defined indicators and numeric facts enter the research context.
type IndustryDocument struct {
	Source, URL, Published string
	Body                   []byte
	Points                 []IndustryPoint
}

type IndustryPoint struct {
	Topic       string   `json:"-"`
	Indicator   string   `json:"indicator"`
	PeriodEnd   string   `json:"period_end"`
	Period      string   `json:"period"`
	Value       float64  `json:"value"`
	Unit        string   `json:"unit"`
	ChangeLabel string   `json:"change_label,omitempty"`
	ChangePct   *float64 `json:"change_pct,omitempty"`
}

type IndustryBatch struct {
	Documents []IndustryDocument
	Gaps      []string
	today     string
}

var industryHTTP = &http.Client{
	Timeout:       14 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Links below are constructed solely from fixed origins and validated path fragments.
func industryFetch(ctx context.Context, address string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	res, err := industryHTTP.Do(req)
	if err != nil {
		return nil, errors.New("来源连接失败")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, errors.New("正文为空、过大或下载未完成")
	}
	return raw, nil
}

func (b *IndustryBatch) page(ctx context.Context, source, address string) string {
	raw, err := industryFetch(ctx, address, 3<<20)
	if err != nil {
		b.Gaps = append(b.Gaps, source+"："+err.Error())
		return ""
	}
	return string(raw)
}

func compactIndustry(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(newsHTMLTag.ReplaceAllString(s, ""))), "")
}

func industryNumber(s string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64)
	return n, err == nil && !math.IsInf(n, 0) && !math.IsNaN(n)
}

func (d *IndustryDocument) add(topic, name, period, end, value, unit string) {
	n, ok := industryNumber(value)
	if !ok || n < 0 {
		return
	}
	d.Points = append(d.Points, IndustryPoint{Topic: topic, Indicator: name, PeriodEnd: end, Period: period, Value: n, Unit: unit})
}

func (b *IndustryBatch) accept(d IndustryDocument) {
	_, err := time.Parse(time.DateOnly, d.Published)
	if err != nil || d.Published > b.today || len(d.Points) == 0 {
		b.Gaps = append(b.Gaps, d.Source+"：未核实发布日期或指标")
		return
	}
	seen := map[string]float64{}
	var points []IndustryPoint
	for _, p := range d.Points {
		if _, err := time.Parse(time.DateOnly, p.PeriodEnd); err != nil || p.PeriodEnd > d.Published {
			b.Gaps = append(b.Gaps, d.Source+"：统计期异常")
			return
		}
		key := p.Topic + "/" + p.Indicator + "/" + p.PeriodEnd
		if value, exists := seen[key]; exists {
			if value != p.Value {
				b.Gaps = append(b.Gaps, d.Source+"："+p.Indicator+" 同期数值冲突")
				return
			}
			continue
		}
		seen[key] = p.Value
		points = append(points, p)
	}
	d.Points = points
	b.Documents = append(b.Documents, d)
}

func FetchIndustry(ctx context.Context, active map[string]string, windCodes map[string]bool, today string) IndustryBatch {
	b := IndustryBatch{today: today, Gaps: []string{}}
	if active["wind"] != "" || active["pv"] != "" {
		b.energy(ctx)
	}
	if active["wind"] != "" {
		b.windWeekly(ctx)
		b.windReports(ctx, windCodes)
	}
	b.statistics(ctx, active)
	if active["copper"] != "" || active["aluminum"] != "" {
		b.metalInventory(ctx, active)
	}
	if active["gold"] != "" {
		b.gold(ctx)
	}
	if active["livestock"] != "" {
		b.livestock(ctx)
	}
	if active["shipping"] != "" {
		b.dryBulk(ctx)
		b.freight(ctx, "ccfi")
		b.freight(ctx, "ctfi")
	}
	return b
}

func (b *IndustryBatch) metalInventory(ctx context.Context, active map[string]string) {
	day, _ := time.Parse(time.DateOnly, b.today)
	friday := day.AddDate(0, 0, -(int(day.Weekday())+2)%7)
	for i := 0; i < 2; i++ {
		week := friday.AddDate(0, 0, -7*i)
		reportDate := week.Format(time.DateOnly)
		url := "https://www.shfe.com.cn/data/tradedata/future/stockdata/weeklystock_" + week.Format("20060102") + "/ZH/all.html"
		raw, err := industryFetch(ctx, url, 8<<20)
		if err != nil {
			continue
		}
		d := IndustryDocument{Source: "上海期货交易所", URL: url, Published: reportDate, Body: raw}
		for _, metal := range []struct{ code, name string }{{"copper", "铜"}, {"aluminum", "铝"}} {
			if active[metal.code] == "" {
				continue
			}
			inv, err := parseSHFEWeeklyInventoryHTML(string(raw), reportDate, url, metal.name)
			if err != nil || inv.WarehouseWarrant > inv.Inventory {
				b.Gaps = append(b.Gaps, "上期所"+metal.name+"周库存未核实")
				continue
			}
			p := IndustryPoint{Topic: metal.code, Indicator: metal.name + "周库存小计", Period: reportDate, PeriodEnd: reportDate, Value: inv.Inventory, Unit: inv.Unit}
			if inv.PreviousInventory > 0 {
				pct := math.Round((inv.Inventory/inv.PreviousInventory-1)*10000) / 100
				p.ChangeLabel, p.ChangePct = "较上期", &pct
			}
			d.Points = append(d.Points, p)
		}
		b.accept(d)
		return
	}
	b.Gaps = append(b.Gaps, "上期所：近两周库存报告未获取")
}

var (
	industryRow  = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	industryCell = regexp.MustCompile(`(?is)<td\b[^>]*>(.*?)</td>`)
)

func industryRows(page string) [][]string {
	var rows [][]string
	for _, row := range industryRow.FindAllStringSubmatch(page, -1) {
		var fields []string
		for _, cell := range industryCell.FindAllStringSubmatch(row[1], -1) {
			fields = append(fields, compactIndustry(cell[1]))
		}
		if len(fields) > 0 {
			rows = append(rows, fields)
		}
	}
	return rows
}

func monthEnd(year, month string) string {
	y, _ := strconv.Atoi(year)
	m, _ := strconv.Atoi(month)
	if m < 1 || m > 12 {
		return ""
	}
	return time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

type industryField struct{ topic, name, unit string }

var spotFields = map[string]industryField{
	"电解铜（1#）":            {"copper", "电解铜（1#）", "吨"},
	"铝锭（A00）":            {"aluminum", "铝锭（A00）", "吨"},
	"磷酸铁锂（普通动力型）":        {"lithium", "磷酸铁锂（动力型）", "吨"},
	"山西优混（5500大卡）":       {"coal", "山西优混（5500大卡）", "吨"},
	"焦煤（主焦煤）":            {"coal", "主焦煤", "吨"},
	"螺纹钢（Φ20mm，HRB400E）": {"steel", "螺纹钢（Φ20mm）", "吨"},
	"普通中板（20mm，Q235）":    {"steel", "普通中板（20mm）", "吨"},
	"甲醇（优等品）":            {"chemicals", "甲醇", "吨"},
	"聚丙烯（拉丝料）":           {"chemicals", "聚丙烯（拉丝料）", "吨"},
	"液化天然气（LNG）":         {"chemicals", "液化天然气", "吨"},
	"钾肥（港口62%白色氯化钾）":     {"potash", "港口氯化钾（62%白钾）", "吨"},
	"生猪（外三元）":            {"livestock", "外三元生猪", "千克"},
	"玉米（黄玉米二等）":          {"livestock", "二等黄玉米", "吨"},
	"豆粕（粗蛋白含量≥43%）":      {"livestock", "豆粕（粗蛋白≥43%）", "吨"},
	"多晶硅（致密料）":           {"pv", "多晶硅（致密料）", "千克"},
}
var outputFields = map[string]industryField{
	"其中：原铝（电解铝）（万吨）":   {"aluminum", "规上电解铝产量", "万吨"},
	"其中：新能源汽车（万辆）":     {"lithium", "规上新能源汽车产量", "万辆"},
	"原煤（万吨）":           {"coal", "规上原煤产量", "万吨"},
	"粗钢（万吨）":           {"steel", "规上粗钢产量", "万吨"},
	"乙烯（万吨）":           {"chemicals", "规上乙烯产量", "万吨"},
	"原油加工量（万吨）":        {"chemicals", "规上原油加工量", "万吨"},
	"太阳能电池（光伏电池）（万千瓦）": {"pv", "规上光伏电池产量", "万千瓦"},
	"风力发电量（亿千瓦时）":      {"wind", "规上风力发电量", "亿千瓦时"},
}

var statsLink = regexp.MustCompile(`href="\./([0-9]{6}/t[0-9]{8}_[0-9]+\.html)"[^>]+title=['"]([0-9]{4}年[0-9]{1,2}月(?:[上中下]旬流通领域重要生产资料市场价格变动情况|份规模以上工业增加值)[^'"]*)`)
var statsMeta = regexp.MustCompile(`name="PubDate" content="([0-9]{4}/[0-9]{2}/[0-9]{2})`)
var statsPeriod = regexp.MustCompile(`name="ArticleTitle" content="([0-9]{4})年([0-9]{1,2})月([上中下]旬流通领域重要生产资料市场价格变动情况|份规模以上工业增加值)`)

func (b *IndustryBatch) statistics(ctx context.Context, active map[string]string) {
	const base = "https://www.stats.gov.cn/sj/zxfb/"
	limits := map[string]int{}
	for _, field := range spotFields {
		if active[field.topic] != "" || (field.name == "普通中板（20mm）" && active["wind"] != "") {
			limits["旬报"] = 4
		}
	}
	for _, field := range outputFields {
		if active[field.topic] != "" {
			limits["月报"] = 2
		}
	}
	if len(limits) == 0 {
		return
	}
	seen := map[string]bool{}
	counts := map[string]int{}
	for _, path := range []string{"", "index_1.html", "index_2.html", "index_3.html"} {
		list := b.page(ctx, "国家统计局目录", base+path)
		if list == "" {
			break
		}
		for _, a := range statsLink.FindAllStringSubmatch(list, -1) {
			kind := "月报"
			if strings.Contains(a[2], "流通领域") {
				kind = "旬报"
			}
			if seen[a[1]] || counts[kind] >= limits[kind] {
				continue
			}
			seen[a[1]] = true
			address := base + a[1]
			page := b.page(ctx, "国家统计局"+kind, address)
			if page == "" {
				continue
			}
			d := parseStats(page, address)
			if counts[kind] == 0 {
				fields := outputFields
				if kind == "旬报" {
					fields = spotFields
				}
				present := map[string]bool{}
				for _, p := range d.Points {
					present[p.Indicator] = true
				}
				for _, f := range fields {
					if active[f.topic] != "" && !present[f.name] {
						b.Gaps = append(b.Gaps, "国家统计局"+kind+"缺项："+f.name)
					}
				}
			}
			b.accept(d)
			counts[kind]++
		}
		if counts["旬报"] >= limits["旬报"] && counts["月报"] >= limits["月报"] {
			break
		}
	}
	for kind := range limits {
		if counts[kind] == 0 {
			b.Gaps = append(b.Gaps, "国家统计局"+kind+"目录未匹配")
		}
	}
}

func parseStats(page, address string) IndustryDocument {
	d := IndustryDocument{Source: "国家统计局", URL: address, Body: []byte(page)}
	date, period := statsMeta.FindStringSubmatch(page), statsPeriod.FindStringSubmatch(page)
	if date == nil || period == nil {
		return d
	}
	d.Published = strings.ReplaceAll(date[1], "/", "-")
	end := monthEnd(period[1], period[2])
	if end == "" {
		return d
	}
	label := end[:7]
	fields := outputFields
	change := "同比"
	spot := strings.Contains(period[3], "旬")
	if spot {
		fields = spotFields
		change = "较前一旬"
		segment := string([]rune(period[3])[:2])
		label += segment
		if segment == "上旬" {
			end = end[:8] + "10"
		}
		if segment == "中旬" {
			end = end[:8] + "20"
		}
	}
	for _, cells := range industryRows(page) {
		if len(cells) != 5 {
			continue
		}
		f, ok := fields[cells[0]]
		if !ok {
			continue
		}
		v, delta := cells[1], cells[2]
		if spot {
			if cells[1] != f.unit {
				continue
			}
			v, delta = cells[2], cells[4]
			f.unit = "元/" + f.unit
		}
		n, ok := industryNumber(v)
		if !ok || n <= 0 {
			continue
		}
		p := IndustryPoint{Topic: f.topic, Indicator: f.name, Period: label, PeriodEnd: end, Value: n, Unit: f.unit}
		if pct, ok := industryNumber(delta); ok {
			p.ChangeLabel, p.ChangePct = change, &pct
		}
		d.Points = append(d.Points, p)
		if cells[0] == "普通中板（20mm，Q235）" {
			p.Topic, p.Indicator = "wind", "普通中板（成本参考）"
			d.Points = append(d.Points, p)
		}
	}
	return d
}

func (b *IndustryBatch) gold(ctx context.Context) {
	const address = "https://www.cngold.org.cn/news-333.html"
	const source = "中国黄金协会"
	page := b.page(ctx, source, address)
	if page == "" {
		return
	}
	re := regexp.MustCompile(`(?s)<a href="(/news/show-[0-9]+\.html)"[^>]*>\s*<div[^>]*>(20[0-9]{2})年(一季度|上半年|前三季度|全年)?我国黄金产量([0-9.]+)吨[^<]*?黄金消费量([0-9.]+)吨[^<]*</div>\s*<div[^>]*>([0-9-]+)`)
	matches := re.FindAllStringSubmatch(page, 4)
	if len(matches) == 0 {
		b.Gaps = append(b.Gaps, source+"：产销统计未匹配")
	}
	for _, m := range matches {
		end := monthEnd(m[2], map[string]string{"一季度": "3", "上半年": "6", "前三季度": "9", "全年": "12", "": "12"}[m[3]])
		d := IndustryDocument{Source: source, URL: "https://www.cngold.org.cn" + m[1], Published: m[6], Body: []byte(m[0])}
		d.add("gold", "国内原料产金（累计）", m[2]+"年"+m[3], end, m[4], "吨")
		d.add("gold", "黄金消费量（累计）", m[2]+"年"+m[3], end, m[5], "吨")
		b.accept(d)
	}
}

func (b *IndustryBatch) freight(ctx context.Context, code string) {
	address := "https://www.sse.net.cn/index/singleIndex?indexType=" + code
	page := b.page(ctx, "航运指数 "+code, address)
	if page == "" {
		return
	}
	d := IndustryDocument{Source: "上海航运交易研究所（筹）", URL: address}
	datePattern := `本期<br>([0-9-]{10})`
	name := "中国出口集装箱运价综合指数"
	if code == "ctfi" {
		d.Source = "上海航运交易所"
		datePattern = `(?s)CHINA IMPORT CRUDE OIL TANKER FREIGHT INDEX.{0,100}?<br>([0-9-]{10})`
		name = "综合指数"
	}
	date := regexp.MustCompile(datePattern).FindStringSubmatch(page)
	if date != nil {
		d.Published = date[1]
		for _, r := range industryRows(page) {
			if r[0] != name {
				continue
			}
			d.Body = []byte(date[0] + "\n" + strings.Join(r, " | "))
			if code == "ccfi" && len(r) == 4 {
				d.add("shipping", "中国出口集装箱运价（CCFI）", date[1], date[1], r[2], "点")
				if pct, ok := industryNumber(r[3]); ok && len(d.Points) > 0 {
					d.Points[0].ChangeLabel, d.Points[0].ChangePct = "较上期", &pct
				}
			}
			if code == "ctfi" && len(r) == 7 && r[3] == "点" {
				d.add("shipping", "中国进口原油运价（CTFI）", date[1], date[1], r[5], "点")
			}
			break
		}
	}
	b.accept(d)
}

const energyList = "https://www.nea.gov.cn/xwfb/ds_4f3484af7ea244e7ab18d094856c82a6.json"

func (b *IndustryBatch) energy(ctx context.Context) {
	const source = "国家能源局"
	var list struct {
		Entries []struct {
			Title      string
			PublishURL string
		} `json:"datasource"`
	}
	if json.Unmarshal([]byte(b.page(ctx, source, energyList)), &list) != nil {
		b.Gaps = append(b.Gaps, source+"：目录解析失败")
		return
	}
	path := regexp.MustCompile(`^\.\./([0-9]{8}/[0-9a-f]{32}/c\.html)$`)
	monthly, quarterly, transcripts := 0, 0, 0
	for _, entry := range list.Entries {
		link := path.FindStringSubmatch(entry.PublishURL)
		if link == nil {
			continue
		}
		isMonth := strings.Contains(entry.Title, "全国电力统计数据")
		if isMonth {
			if monthly >= 2 {
				continue
			}
		} else {
			if !strings.Contains(entry.Title, "新闻发布会文字实录") || quarterly >= 3 || transcripts >= 6 {
				continue
			}
			transcripts++
		}
		address := "https://www.nea.gov.cn/" + link[1]
		page := b.page(ctx, source, address)
		if page == "" {
			continue
		}
		d := parseEnergy(page, address, isMonth)
		if len(d.Points) == 0 && !isMonth && !strings.Contains(page, "全国风电新增并网") {
			continue
		}
		b.accept(d)
		if isMonth {
			monthly++
		} else {
			quarterly++
		}
		if monthly == 2 && quarterly == 3 {
			break
		}
	}
	if monthly == 0 || quarterly == 0 {
		b.Gaps = append(b.Gaps, "国家能源局：缺装机月报或分海陆并网数据")
	}
}

func parseEnergy(page, address string, monthly bool) IndustryDocument {
	d := IndustryDocument{Source: "国家能源局", URL: address, Body: []byte(page)}
	date := regexp.MustCompile(`name="publishdate" content="([0-9-]{10})"`).FindStringSubmatch(page)
	if date == nil {
		return d
	}
	d.Published = date[1]
	text := compactIndustry(page)
	if monthly {
		period := regexp.MustCompile(`(20[0-9]{2})年(?:1[-—至])?([0-9]{1,2})月份?全国电力统计数据`).FindStringSubmatch(text)
		if period == nil {
			return d
		}
		end := monthEnd(period[1], period[2])
		if end == "" {
			return d
		}
		for _, field := range []industryField{{"wind", "风电", "亿千瓦"}, {"pv", "太阳能发电", "亿千瓦"}} {
			m := regexp.MustCompile(field.name + `装机容量([0-9.]+)亿千瓦，同比增长([0-9.]+)%`).FindStringSubmatch(text)
			if m == nil {
				continue
			}
			n, valid := industryNumber(m[1])
			pct, ok := industryNumber(m[2])
			if ok && valid && n > 0 {
				d.Points = append(d.Points, IndustryPoint{Topic: field.topic, Indicator: field.name + "累计装机", Period: end[:7], PeriodEnd: end, Value: n, Unit: field.unit, ChangeLabel: "同比", ChangePct: &pct})
			}
		}
		return d
	}
	m := regexp.MustCompile(`(今年|20[0-9]{2}年)(一季度|上半年|前三季度|全年)?，全国风电新增并网容量([0-9.]+)万千瓦，其中陆上风电([0-9.]+)万千瓦，海上风电([0-9.]+)万千瓦`).FindStringSubmatch(text)
	if m == nil {
		return d
	}
	year := strings.TrimSuffix(m[1], "年")
	if m[1] == "今年" {
		year = date[1][:4]
	}
	end := monthEnd(year, map[string]string{"一季度": "3", "上半年": "6", "前三季度": "9", "全年": "12", "": "12"}[m[2]])
	for i, name := range []string{"全国", "陆上", "海上"} {
		d.add("wind", name+"风电新增并网（累计）", year+"年"+m[2], end, m[3+i], "万千瓦")
	}
	if len(d.Points) != 3 || math.Abs(d.Points[0].Value-d.Points[1].Value-d.Points[2].Value) > 1 {
		d.Points = nil
	}
	return d
}
