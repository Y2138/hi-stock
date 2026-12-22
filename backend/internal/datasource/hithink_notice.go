package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Notice struct {
	Seq      string  `json:"seq"`
	GUID     *string `json:"guid"`
	Title    string  `json:"title"`
	Time     string  `json:"time"`
	Date     *string `json:"date"`
	URL      string  `json:"pc_url"`
	Type     *string `json:"type"`
	NoteType *string `json:"note_type"`
}

type NoticePage struct {
	Items     []Notice `json:"items"`
	Total     int      `json:"total"`
	NextCTime *string  `json:"next_ctime"`
}

type NoticeDetail struct {
	Seq                         string         `json:"seq"`
	GUID                        *string        `json:"guid"`
	Title                       string         `json:"title"`
	ReportPeriod                *string        `json:"report_period"`
	Summary                     map[string]any `json:"summary"`
	MonthlyReportInterpretation map[string]any `json:"monthly_report_interpretation"`
}

var noticeSeqRE = regexp.MustCompile(`^[A-Za-z0-9._~+=-]+$`)

func validNoticeSeq(seq string) bool {
	return seq != "." && seq != ".." && noticeSeqRE.MatchString(seq)
}

// FetchNotices reads one page. The time fields are opaque cursors, not publication timestamps.
func (c *HithinkClient) FetchNotices(ctx context.Context, code, ctime string, limit int) (NoticePage, error) {
	if !aShareCodeRe.MatchString(code) || strings.TrimSpace(ctime) == "" || limit < 1 || limit > 100 {
		return NoticePage{}, errors.New("公告查询需要完整 A 股代码、非空游标（首屏 0）和 1–100 条页长")
	}
	raw, err := c.Get(ctx, "/api/news/notice/list", map[string]string{
		"thscode": code, "ctime": ctime, "limit": strconv.Itoa(limit), "classify": "all",
	})
	if err != nil {
		return NoticePage{}, err
	}
	var page NoticePage
	if json.Unmarshal(raw, &page) != nil || page.Items == nil || len(page.Items) > limit || page.Total < 0 {
		return NoticePage{}, errors.New("公告列表格式异常")
	}
	for _, item := range page.Items {
		u, err := url.Parse(item.URL)
		if !validNoticeSeq(item.Seq) || strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Time) == "" || err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return NoticePage{}, errors.New("公告条目无效")
		}
		if item.Date != nil {
			if _, err := time.Parse(time.DateOnly, *item.Date); err != nil {
				return NoticePage{}, errors.New("公告日期格式异常")
			}
		}
	}
	if n := len(page.Items); n > 0 && (page.NextCTime == nil || *page.NextCTime != page.Items[n-1].Time || *page.NextCTime == ctime) {
		return NoticePage{}, errors.New("公告分页游标缺失、不一致或未前进")
	}
	return page, nil
}

func (c *HithinkClient) FetchNoticeDetail(ctx context.Context, seq string) (NoticeDetail, error) {
	if !validNoticeSeq(seq) {
		return NoticeDetail{}, errors.New("公告序号无效")
	}
	raw, err := c.Get(ctx, "/api/news/notice/detail", map[string]string{"seq": seq})
	if err != nil {
		return NoticeDetail{}, err
	}
	var detail NoticeDetail
	if json.Unmarshal(raw, &detail) != nil || detail.Seq != seq || strings.TrimSpace(detail.Title) == "" {
		return NoticeDetail{}, errors.New("公告详情格式异常或序号不匹配")
	}
	return detail, nil
}
