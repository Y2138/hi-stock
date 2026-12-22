package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Disclosure.Day is the disclosure date, not an intraday availability timestamp.
type Disclosure struct {
	Code   string `json:"code"`
	ID     string `json:"id"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Day    string `json:"day"`
	Kind   string `json:"kind"`
	Period string `json:"period"`
}

type cnNotice struct {
	Code  string `json:"secCode"`
	ID    string `json:"announcementId"`
	Title string `json:"announcementTitle"`
	Time  int64  `json:"announcementTime"`
	Path  string `json:"adjunctUrl"`
	Board string `json:"pageColumn"`
}

type cnPage struct {
	Total   *int       `json:"totalAnnouncement"`
	More    *bool      `json:"hasMore"`
	Notices []cnNotice `json:"announcements"`
}

var (
	cnCode      = regexp.MustCompile(`^[0-9]{6}$`)
	cnID        = regexp.MustCompile(`^[0-9]+$`)
	cnReport    = regexp.MustCompile(`(20[0-9]{2})年?(年度|半年度|半年|第?[一1]季度?|第?[三3]季度?|度)报(?:告|报告)?(?:全文)?(（(?:更正|修订|更新|补充)(?:后|稿|版)?）)?(?:20[0-9]{10})?）?$`)
	cnOperating = regexp.MustCompile(`销售简报|产销快报|产销数据|经营数据|经营简报|运营数据|生产经营情况|发电量|销售情况简报|销量快报|产销情况|业务数据`)
)

func cnKind(title string) (string, string) {
	t := strings.NewReplacer(" ", "", "　", "", "(", "（", ")", "）", "_", "", "年度第", "年第").Replace(title)
	if strings.Contains(t, "摘要") {
		return "other", ""
	}
	if m := cnReport.FindStringSubmatch(t); m != nil && !strings.Contains(t, "关于") && !strings.Contains(t, "审议") && !strings.Contains(t, "：附件") {
		end := "-12-31"
		switch m[2] {
		case "半年度", "半年":
			end = "-06-30"
		case "第一季度", "一季度", "第1季度", "1季度", "第一季", "一季", "第1季", "1季":
			end = "-03-31"
		case "第三季度", "三季度", "第3季度", "3季度", "第三季", "三季", "第3季", "3季":
			end = "-09-30"
		}
		if m[3] != "" {
			return "correction", m[1] + end
		}
		return "report", m[1] + end
	}
	if strings.Contains(t, "更正") || strings.Contains(t, "修正") || strings.Contains(t, "修订后") {
		return "correction", ""
	}
	if cnOperating.MatchString(t) && !strings.Contains(t, "说明会") {
		return "operating", ""
	}
	return "other", ""
}

func (n cnNotice) stockCode() string {
	switch n.Code[:3] {
	case "600", "601", "603", "605", "688":
		return n.Code + ".SH"
	case "000", "001", "002", "003", "300", "301", "302":
		return n.Code + ".SZ"
	case "920":
		return n.Code + ".BJ"
	}
	if n.Board == "BJS" && (n.Code[0] == '4' || n.Code[0] == '8') {
		return n.Code + ".BJ"
	}
	return ""
}

// FetchCNInfoDay returns only A shares, but counts all source rows before filtering.
// The provider repeats page one past page 100. Split first, fail closed on overflow.
func FetchCNInfoDay(ctx context.Context, day string) ([]Disclosure, int, error) {
	return fetchCNInfo(ctx, day, "")
}

// FetchCNInfoReports covers only the four periodic filing categories, never the
// full disclosure day. The source count includes abstracts and translations.
func FetchCNInfoReports(ctx context.Context, day string) ([]Disclosure, int, error) {
	const categories = "category_ndbg_szsh;category_yjdbg_szsh;category_bndbg_szsh;category_sjdbg_szsh;"
	rows, total, err := fetchCNInfo(ctx, day, categories)
	if err != nil {
		return nil, total, err
	}
	reports, err := cnReportBodies(rows)
	return reports, total, err
}

func cnReportBodies(rows []Disclosure) ([]Disclosure, error) {
	reports := make([]Disclosure, 0, len(rows))
	for _, row := range rows {
		switch {
		case row.Period != "" && (row.Kind == "report" || row.Kind == "correction"):
			reports = append(reports, row)
		case strings.Contains(row.Title, "摘要"), strings.Contains(row.Title, "英文"), strings.Contains(strings.ToLower(row.Title), "english"), strings.HasSuffix(row.Title, "的议案"):
			continue
		default:
			return nil, fmt.Errorf("巨潮定期报告 %s 无法确认正文类型或报告期: %s", row.ID, row.Title)
		}
	}
	return reports, nil
}

func fetchCNInfo(ctx context.Context, day, category string) ([]Disclosure, int, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	var next time.Time
	return cnDay(day, func(plate string, page int) (cnPage, error) {
		if wait := time.Until(next); wait > 0 {
			select {
			case <-ctx.Done():
				return cnPage{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		next = time.Now().Add(400 * time.Millisecond)
		form := url.Values{"pageNum": {strconv.Itoa(page)}, "pageSize": {"30"}, "column": {"szse"}, "tabName": {"fulltext"}, "seDate": {day + "~" + day}, "plate": {plate}}
		if category != "" {
			form.Set("category", category)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.cninfo.com.cn/new/hisAnnouncement/query", strings.NewReader(form.Encode()))
		if err != nil {
			return cnPage{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			return cnPage{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return cnPage{}, fmt.Errorf("巨潮 HTTP %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if err != nil {
			return cnPage{}, err
		}
		var p cnPage
		err = json.Unmarshal(raw, &p)
		return p, err
	})
}

func cnDay(day string, fetch func(string, int) (cnPage, error)) ([]Disclosure, int, error) {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return nil, 0, err
	}
	seen := map[string]bool{}
	out := []Disclosure{}
	var scan func(string) (int, error)
	scan = func(plate string) (int, error) {
		total := 0
		for page := 1; ; page++ {
			p, err := fetch(plate, page)
			if err != nil {
				return total, fmt.Errorf("巨潮 %s 第%d页: %w", plate, page, err)
			}
			if p.Total == nil || *p.Total < 0 || p.More == nil {
				return total, fmt.Errorf("巨潮 %s 第%d页缺总量或分页标志", plate, page)
			}
			if page == 1 {
				total = *p.Total
			}
			remaining := total - (page-1)*30
			if *p.Total != total || len(p.Notices) != min(30, remaining) || *p.More != (remaining > 30) {
				return total, fmt.Errorf("巨潮 %s 第%d页总数、条数或 hasMore 不一致", plate, page)
			}
			if total > 3000 {
				parts := map[string][]string{"": {"sh", "sz", "bj"}, "sh": {"shmb", "shkcp"}, "sz": {"szmb", "szcy"}}[plate]
				if len(parts) == 0 {
					return total, fmt.Errorf("巨潮 %s 单板 %d 条超出100页上限", plate, total)
				}
				sum := 0
				for _, part := range parts {
					n, err := scan(part)
					if err != nil {
						return total, err
					}
					sum += n
				}
				if sum != total {
					return total, fmt.Errorf("巨潮 %s 分板合计 %d 与总数 %d 不符", plate, sum, total)
				}
				return total, nil
			}
			for _, n := range p.Notices {
				if !cnID.MatchString(n.ID) || !cnCode.MatchString(n.Code) || time.UnixMilli(n.Time).In(shanghaiLoc).Format(time.DateOnly) != day {
					return total, fmt.Errorf("巨潮 %s 第%d页公告身份或日期异常", plate, page)
				}
				if seen[n.ID] {
					return total, fmt.Errorf("巨潮 %s 第%d页重复公告 %s", plate, page, n.ID)
				}
				seen[n.ID] = true
				code := n.stockCode()
				if code == "" {
					continue
				}
				title := strings.TrimSpace(html.UnescapeString(n.Title))
				if title == "" || !strings.EqualFold(n.Path, "finalpage/"+day+"/"+n.ID+".pdf") {
					return total, fmt.Errorf("巨潮公告 %s 标题或附件异常", n.ID)
				}
				kind, period := cnKind(title)
				out = append(out, Disclosure{Code: code, ID: n.ID, Title: title, URL: "https://static.cninfo.com.cn/" + n.Path, Day: day, Kind: kind, Period: period})
			}
			if !*p.More {
				return total, nil
			}
		}
	}
	total, err := scan("")
	if err != nil {
		return nil, total, err
	}
	return out, total, nil
}
