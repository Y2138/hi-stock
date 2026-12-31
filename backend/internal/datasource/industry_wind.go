package datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"
)

func (b *IndustryBatch) windWeekly(ctx context.Context) {
	const source = "风电头条周报"
	list := b.page(ctx, source, "https://wind.in-en.com/market/")
	links := regexp.MustCompile(`(?s)<h5[^>]*>\s*<a href="(https://wind\.in-en\.com/html/wind-[0-9]+\.shtml)"[^>]*>(.*?)</a>`)
	seen := map[string]bool{}
	for _, m := range links.FindAllStringSubmatch(list, -1) {
		if !strings.Contains(m[2], "风电项目·周分析") || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		page := b.page(ctx, source, m[1])
		if page == "" {
			continue
		}
		d, conflict := parseWindWeekly(page, m[1])
		b.accept(d)
		if conflict {
			b.Gaps = append(b.Gaps, source+" "+d.Published+" 标题与正文报价冲突，已剔除该价格")
		}
		if len(seen) >= 4 {
			break
		}
	}
	if len(seen) == 0 {
		b.Gaps = append(b.Gaps, source+"：未找到周分析")
	}
}

func parseWindWeekly(page, address string) (IndustryDocument, bool) {
	d := IndustryDocument{Source: "风电头条周报", URL: address, Body: []byte(page)}
	date := regexp.MustCompile(`日期：([0-9-]{10})`).FindStringSubmatch(page)
	title, body, found := strings.Cut(page, `id="article">`)
	if date == nil || !found {
		return d, false
	}
	d.Published = date[1]
	text := compactIndustry(body)
	m := regexp.MustCompile(`据风电头条统计，(20[0-9]{2})年([0-9]{1,2})月([0-9]{1,2})日[-—至](?:(20[0-9]{2})年)?([0-9]{1,2})月([0-9]{1,2})日风电整机采购开标总计([0-9.,]+)MW，风电机组招标总计([0-9.,]+)MW`).FindStringSubmatch(text)
	if m == nil {
		return d, false
	}
	if m[4] == "" {
		m[4] = m[1]
	}
	start, e1 := time.Parse("2006-1-2", strings.Join(m[1:4], "-"))
	end, e2 := time.Parse("2006-1-2", strings.Join(m[4:7], "-"))
	if e1 != nil || e2 != nil || end.Sub(start) != 6*24*time.Hour {
		return d, false
	}
	period := start.Format(time.DateOnly) + " 至 " + end.Format("01-02")
	day := end.Format(time.DateOnly)
	d.add("wind", "风机招标（周）", period, day, m[8], "MW")
	d.add("wind", "风机开标（周）", period, day, m[7], "MW")
	// Only explicit segment averages in the body qualify. Unit prices and
	// extremes are not period averages. Never merge towers into bare turbines.
	prices := regexp.MustCompile(`本周(不含塔筒|含塔筒)(陆上|海上)风电项目共计[0-9]+个，规模总计[0-9.,]+MW，项目中标均价为([0-9.,]+)元/kW`)
	conflict := false
	for _, p := range prices.FindAllStringSubmatch(text, -1) {
		segment := p[2] + p[1]
		headline := regexp.MustCompile(segment + `(?:中标均价)?([0-9.,]+)元/kW`).FindStringSubmatch(title)
		if headline != nil && headline[1] != p[3] {
			conflict = true
			continue
		}
		d.add("wind", segment+"中标均价", period, day, p[3], "元/kW")
	}
	return d, conflict
}

// Match the security, report period and issuer in the filing itself. Links
// from the directory are never followed directly or mixed into CNINFO data.
type windFiling struct {
	Code  string `json:"art_code"`
	Date  string `json:"notice_date"`
	Title string `json:"title"`
	Codes []struct {
		Stock string `json:"stock_code"`
	} `json:"codes"`
}

func (b *IndustryBatch) windReports(ctx context.Context, enabled map[string]bool) {
	for _, company := range []struct{ code, name string }{
		{"002202.SZ", "金风科技"}, {"601615.SH", "明阳智能"}, {"002487.SZ", "大金重工"}, {"603218.SH", "日月股份"},
	} {
		if !enabled[company.code] {
			continue
		}
		ticker := company.code[:6]
		address := "https://np-anotice-stock.eastmoney.com/api/security/ann?sr=-1&page_size=100&page_index=1&ann_type=A&stock_list=" + ticker + "&client_source=web&f_node=1&s_node=1"
		var directory struct {
			Success int `json:"success"`
			Data    struct {
				List []windFiling `json:"list"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(b.page(ctx, company.name, address)), &directory) != nil || directory.Success != 1 {
			b.Gaps = append(b.Gaps, company.name+"：定期报告目录不可用")
			continue
		}
		found := false
		for _, r := range directory.Data.List {
			if len(r.Codes) != 1 || r.Codes[0].Stock != ticker || !strings.HasPrefix(r.Title, company.name+":") || !regexp.MustCompile(`^AN[0-9]{18}$`).MatchString(r.Code) {
				continue
			}
			kind, period := cnKind(r.Title)
			if kind != "report" && kind != "correction" || period == "" || len(r.Date) < 10 || r.Date[:10] > b.today || r.Date[:10] < period {
				continue
			}
			// These two firms normally disclose the operating breakdown semiannually.
			if (ticker == "601615" || ticker == "603218") && !strings.HasSuffix(period, "06-30") && !strings.HasSuffix(period, "12-31") {
				continue
			}
			address := "https://pdf.dfcfw.com/pdf/H2_" + r.Code + "_1.pdf"
			raw, err := industryFetch(ctx, address, 24<<20)
			if err != nil || !bytes.HasPrefix(raw, []byte("%PDF-")) {
				b.Gaps = append(b.Gaps, company.name+"：报告附件获取失败")
				break
			}
			pages, err := extractDisclosure(ctx, raw)
			if err != nil || len(pages) == 0 {
				b.Gaps = append(b.Gaps, company.name+"：未识别报告文本")
				break
			}
			clean := func(s string) string { return strings.ReplaceAll(strings.Join(strings.Fields(s), ""), "�", "") }
			cover := clean(pages[0])
			if !strings.Contains(cover, ticker) || !strings.Contains(cover, company.name) || !strings.Contains(cover, period[:4]+"年"+reportNames[period[5:]]) {
				break
			}
			d := IndustryDocument{Source: company.name + "定期报告", URL: address, Published: r.Date[:10], Body: raw}
			d.extractWindReport(ticker, period, clean(strings.Join(pages[:min(40, len(pages))], "")))
			if len(d.Points) > 0 {
				b.accept(d)
				found = true
			}
			break
		}
		if !found {
			b.Gaps = append(b.Gaps, company.name+"：本期报告未核实经营指标")
		}
	}
}

var reportNames = map[string]string{"03-31": "第一季度报告", "06-30": "半年度报告", "09-30": "第三季度报告", "12-31": "年度报告"}

func (d *IndustryDocument) extractWindReport(ticker, end, text string) {
	const n = `([0-9][0-9,.]*)`
	switch ticker {
	case "002202":
		date, _ := time.Parse(time.DateOnly, end)
		idx := strings.Index(text, "截至"+date.Format("2006年1月2日")+"，公司外部待执行订单")
		if idx < 0 {
			return
		}
		s := []rune(text[idx:])
		orders := regexp.MustCompile(`外部待执行订单总量为` + n + `MW.{0,350}?外部中标未签订单为` + n + `MW.{0,350}?在手外部订单共计` + n + `MW`).FindStringSubmatch(string(s[:min(len(s), 900)]))
		if orders == nil {
			return
		}
		a, okA := industryNumber(orders[1])
		b, okB := industryNumber(orders[2])
		c, okC := industryNumber(orders[3])
		if !okA || !okB || !okC || math.Abs(a+b-c) > 0.02 {
			return
		}
		for i, name := range []string{"外部待执行订单", "外部中标未签", "在手外部订单合计"} {
			d.add("wind", "金风科技 · "+name, end, end, orders[i+1], "MW")
		}
	case "601615":
		m := regexp.MustCompile(`报告期内，公司实现风机对外销售` + n + `GW，其中陆上风机` + n + `GW，海上风机` + n + `GW`).FindStringSubmatch(text)
		if m == nil {
			return
		}
		for i, name := range []string{"风机对外销售", "陆上风机对外销售", "海上风机对外销售"} {
			d.add("wind", "明阳智能 · "+name+"（累计）", end, end, m[i+1], "GW")
		}
		if len(d.Points) != 3 || math.Abs(d.Points[0].Value-d.Points[1].Value-d.Points[2].Value) > 0.02 {
			d.Points = nil
		}
	case "002487":
		m := regexp.MustCompile(`公司(?:海外海工产品|出口海工)交付量近` + n + `万吨`).FindStringSubmatch(text)
		if m != nil {
			d.add("wind", "大金重工 · 海外交付（累计约数）", end, end, m[1], "万吨")
		}
	case "603218":
		m := regexp.MustCompile(`公司已形成年产` + n + `万吨铸件、` + n + `万吨精加工的产能`).FindStringSubmatch(text)
		if m != nil {
			d.add("wind", "日月股份 · 铸件产能", end, end, m[1], "万吨/年")
			d.add("wind", "日月股份 · 精加工产能", end, end, m[2], "万吨/年")
		}
	}
}
