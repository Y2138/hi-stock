package datasource

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// More precise series take precedence over reports quoting similar numbers.
func (b *IndustryBatch) livestock(ctx context.Context) {
	const base = "https://www.stats.gov.cn/sj/sjjd/"
	links := regexp.MustCompile(`href="\./([0-9]{6}/t[0-9]{8}_[0-9]+\.html)"[^>]*title=['"][^'"]*(?:农业经济|畜牧|农业生产|农业农村经济)[^'"]*['"]`)
	seen := map[string]bool{}
	for _, path := range []string{"", "index_1.html", "index_2.html", "index_3.html", "index_4.html"} {
		list := b.page(ctx, "国家统计局农业解读", base+path)
		if list == "" {
			break
		}
		for _, link := range links.FindAllStringSubmatch(list, -1) {
			if seen[link[1]] {
				continue
			}
			seen[link[1]] = true
			address := base + link[1]
			page := b.page(ctx, "国家统计局农业解读", address)
			published := statsMeta.FindStringSubmatch(page)
			if published == nil {
				continue
			}
			d := IndustryDocument{Source: "国家统计局", URL: address, Published: strings.ReplaceAll(published[1], "/", "-"), Body: []byte(page)}
			text := compactIndustry(newsScript.ReplaceAllString(page, ""))
			sales := regexp.MustCompile(`(一季度|上半年|前三季度|全年)，全国生猪出栏([0-9.]+)万头`).FindStringSubmatch(text)
			if sales == nil {
				continue
			}
			year, _ := time.Parse(time.DateOnly, d.Published)
			if sales[1] == "全年" {
				year = year.AddDate(-1, 0, 0)
			}
			end := monthEnd(year.Format("2006"), map[string]string{"一季度": "3", "上半年": "6", "前三季度": "9", "全年": "12"}[sales[1]])
			d.add("livestock", "全国生猪出栏（累计）", year.Format("2006")+"年"+sales[1], end, sales[2], "万头")
			stock := regexp.MustCompile(`全国生猪存栏([0-9.]+)万头.{0,60}?能繁母猪存栏([0-9.]+)万头`).FindStringSubmatch(text)
			if stock != nil {
				d.add("livestock", "全国生猪存栏", end, end, stock[1], "万头")
				d.add("livestock", "能繁母猪存栏", end, end, stock[2], "万头")
			} else {
				b.Gaps = append(b.Gaps, "农业解读缺存栏明细")
			}
			b.accept(d)
			return
		}
	}
	b.Gaps = append(b.Gaps, "国家统计局：未获得生猪季度产能指标")
}

func (b *IndustryBatch) dryBulk(ctx context.Context) {
	const address = "https://datacenter-web.eastmoney.com/api/data/v1/get?reportName=RPT_INDUSTRY_INDEX&columns=ALL&filter=%28INDICATOR_ID%3D%22EMI00107664%22%29&pageNumber=1&pageSize=3&sortTypes=-1&sortColumns=REPORT_DATE&source=WEB&client=WEB"
	const source = "东方财富数据中心"
	var response struct {
		Code    *int `json:"code"`
		Success bool `json:"success"`
		Result  struct {
			Data []struct {
				ID    string   `json:"INDICATOR_ID"`
				Name  string   `json:"INDICATOR_NAME"`
				Date  string   `json:"REPORT_DATE"`
				Value float64  `json:"INDICATOR_VALUE"`
				Rate  *float64 `json:"CHANGE_RATE"`
			} `json:"data"`
		} `json:"result"`
	}
	raw := b.page(ctx, source, address)
	if json.Unmarshal([]byte(raw), &response) != nil || !response.Success || response.Code == nil || *response.Code != 0 || len(response.Result.Data) == 0 {
		b.Gaps = append(b.Gaps, "波罗的海干散货指数未取得")
		return
	}
	for _, row := range response.Result.Data {
		date, err := time.Parse(time.DateTime, row.Date)
		if err != nil || row.ID != "EMI00107664" || !strings.Contains(row.Name, "波罗的海干散货指数") || row.Value <= 0 {
			b.Gaps = append(b.Gaps, "干散货指数口径或日期异常")
			continue
		}
		day := date.Format(time.DateOnly)
		p := IndustryPoint{Topic: "shipping", Indicator: "波罗的海干散货指数（BDI）", PeriodEnd: day, Period: day, Value: row.Value, Unit: "点", ChangeLabel: "较上期", ChangePct: row.Rate}
		b.accept(IndustryDocument{Source: source, URL: "https://data.eastmoney.com/cjsj/hyzs_list_EMI00107664.html", Published: day, Body: []byte(raw), Points: []IndustryPoint{p}})
	}
}
