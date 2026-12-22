package datasource

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestCNInfoClassification(t *testing.T) {
	for _, c := range []struct{ title, kind, period string }{
		{"2024年第一季度报告全文（更正后）", "correction", "2024-03-31"}, {"2025年年度报告全文", "report", "2025-12-31"}, {"2026年_一季度报告202604291115", "report", "2026-03-31"}, {"2026年第一季报报告", "report", "2026-03-31"}, {"2026年度第一季度报告", "report", "2026-03-31"}, {"2026第一季度报告", "report", "2026-03-31"}, {"2026年一季报", "report", "2026-03-31"}, {"2026年第一季度报告的议案", "other", ""},
		{"公司2025年年度报告", "report", "2025-12-31"}, {"2026年半年度报告", "report", "2026-06-30"}, {"2026年第一季度报告（更正后）", "correction", "2026-03-31"}, {"2026年三季度报告", "report", "2026-09-30"}, {"关于2025年年度报告的更正公告", "correction", ""}, {"2026年半年报摘要", "other", ""}, {"关于召开2026年第三季度业绩说明会的公告", "other", ""}, {"关于延期披露2025年年度报告", "other", ""}, {"2026年8月份销售简报", "operating", ""}, {"2026年第三季度主要经营数据公告", "operating", ""},
	} {
		if k, p := cnKind(c.title); k != c.kind || p != c.period {
			t.Errorf("%s got %s %s", c.title, k, p)
		}
	}
}

func TestCNInfoDay(t *testing.T) {
	const day = "2026-12-20"
	page := func(num int) cnPage {
		n := 32
		more := num == 1
		p := cnPage{Total: &n, More: &more}
		for i := (num - 1) * 30; i < min(n, num*30); i++ {
			id := strconv.Itoa(i + 1)
			p.Notices = append(p.Notices, cnNotice{Code: []string{"600001", "000001", "920001", "200001"}[i%4], ID: id, Title: "公告", Time: 1797696000000, Path: "finalpage/" + day + "/" + id + ".PDF"})
		}
		return p
	}
	rows, n, err := cnDay(day, func(_ string, num int) (cnPage, error) { return page(num), nil })
	if err != nil || n != 32 || len(rows) != 24 || rows[0].Code != "600001.SH" || rows[1].Code != "000001.SZ" || rows[2].Code != "920001.BJ" {
		t.Fatal(n, len(rows), err)
	}
	for _, bad := range []func(*cnPage){func(p *cnPage) { p.Notices[0] = page(1).Notices[0] }, func(p *cnPage) { *p.Total = 30 }, func(p *cnPage) { *p.More = true }, func(p *cnPage) { p.Notices = p.Notices[:1] }, func(p *cnPage) { p.Notices[0].Time = 0 }, func(p *cnPage) { p.More = nil }, func(p *cnPage) { p.Notices[0].Path = "https://example.com" }} {
		rows, n, err = cnDay(day, func(_ string, num int) (cnPage, error) {
			p := page(num)
			if num == 2 {
				bad(&p)
			}
			return p, nil
		})
		if err == nil || rows != nil || n != 32 {
			t.Fatal(n, len(rows), err)
		}
	}
}

func TestCNInfoReportScope(t *testing.T) {
	var rows []Disclosure
	for _, title := range []string{"2025年年度报告摘要", "2026年一季度报告（英文版）", "2026年一季度报告", "2025年半年度报告（更新后）", "2025年年度报告", "2025年第三季度报告（修订后）"} {
		kind, period := cnKind(title)
		rows = append(rows, Disclosure{Title: title, Kind: kind, Period: period})
	}
	reports, err := cnReportBodies(rows)
	if err != nil || len(reports) != 4 || reports[0].Period != "2026-03-31" || reports[1].Kind != "correction" || reports[3].Period != "2025-09-30" {
		t.Fatal(reports, err)
	}
	if got, err := cnReportBodies(append(rows, Disclosure{Title: "未知披露"})); err == nil || got != nil {
		t.Fatal("不明正文不得静默漏报", got, err)
	}
}

func TestCNInfoReportLive(t *testing.T) {
	day := os.Getenv("CNINFO_REPORT_TEST_DAY")
	if day == "" {
		t.Skip("optional read-only reports-only sample")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	rows, total, err := FetchCNInfoReports(ctx, day)
	if err != nil {
		t.Fatal(total, err)
	}
	t.Log(day, total, len(rows))
}

func TestCNInfoLive(t *testing.T) {
	day := os.Getenv("CNINFO_TEST_DAY")
	if day == "" {
		t.Skip("optional read-only live sample")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	rows, n, err := FetchCNInfoDay(ctx, day)
	if err != nil {
		t.Fatal(n, err)
	}
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.Code[7:]]++
		counts[r.Kind]++
	}
	t.Log(day, n, len(rows), counts)
}
