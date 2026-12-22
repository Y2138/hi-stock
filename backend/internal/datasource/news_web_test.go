package datasource

import (
	"strings"
	"testing"
	"time"
)

func TestWebNewsArticleHeaders(t *testing.T) {
	for domain, header := range map[string]string{
		"finance.eastmoney.com": `<div class="infos"><div class=" item">2026年12月15日 07:00</div></div>`,
		"www.stcn.com":          `<div class="detail-info"><span>来源：财经</span><span>作者：记者</span><span>2026-12-15 07:00</span></div>`,
	} {
		item := WebNews{Domain: domain}
		if err := parseWebNewsBody(header, &item); err == nil || item.BodyVerified || !item.Published.Equal(time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)) {
			t.Fatalf("bad header verification %+v", item)
		}
		body := `<p>` + strings.Repeat("公开消息", 40) + `</p><span>2026-12-17 08:45</span>`
		if err := parseWebNewsBody(header+body, &item); err != nil || !item.BodyVerified {
			t.Fatalf("%+v %v", item, err)
		}
		other := WebNews{Domain: "gov.cn"}
		if err := parseWebNewsBody(header+body, &other); err != nil || other.BodyVerified || !other.Published.IsZero() {
			t.Fatalf("unrelated timestamp accepted %+v", other)
		}
	}
}
