package executor

import (
	"encoding/json"
	"hi-stock/backend/internal/llm"
	"strings"
	"testing"
	"time"
)

func TestSharedResearchNewsScopeAndTime(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 21, 15, 0, 0, 0, marketTZ)
	for _, q := range []string{
		`INSERT INTO research_web_source(code,topic,title,excerpt,url,published_at,fetched_at,fetch_run_id) VALUES ('600001.SH','经营数据','供需','公开资料','https://www.stcn.com/1','2026-12-21T06:00:00Z','2026-12-21T08:00:00Z',1),('600001.SH','经营数据','越过锚点','迟到','https://www.stcn.com/2','2026-12-21T07:30:00Z','2026-12-21T08:00:00Z',2)`,
		`INSERT INTO agent_version(id,agent_id,version_no,tools) VALUES (991,991,1,'["get_news"]')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	allow := func(code string) bool { return code == "600001.SH" }
	if len(researchSourceTools(s, "2026-12-21", at, at, []string{"web_search"}, allow)) != 0 {
		t.Fatal("partial grant")
	}
	if _, err := ReadResearchNews(ctx, s, "600001.SH", "", at, at); err != llm.NoQualifiedData {
		t.Fatal(err)
	}
	tools := researchSourceTools(s, "2026-12-21", at, at.Add(2*time.Hour), []string{"get_news"}, allow)
	if _, err := tools[0].Handler(ctx, json.RawMessage(`{"code":"600002.SH"}`)); err != llm.OutsideScope {
		t.Fatal(err)
	}
	v, err := tools[0].Handler(ctx, json.RawMessage(`{"code":"600001.SH","keyword":"经营"}`))
	if err != nil {
		t.Fatal(err)
	}
	e := v.(llm.EvidenceResult)
	if !e.AvailableAt.Equal(at.Add(time.Hour)) || !strings.Contains(marketJSONString(e.Payload), "公开资料") || strings.Contains(marketJSONString(e.Payload), "迟到") {
		t.Fatal(e)
	}
	p := poolSource{Code: "600001.SH", ReviewerID: 991, ReviewerVersion: 991, Captured: at.Add(2 * time.Hour).Format(time.RFC3339)}
	attachPoolResearch(ctx, s, "2026-12-21", &p)
	if !strings.Contains(marketJSONString(p.Research), "公开资料") || len(p.Research) != 1 {
		t.Fatal(p.Research)
	}
}
