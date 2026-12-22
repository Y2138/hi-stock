package executor

import (
	"strings"
	"testing"
	"time"
)

func TestManualWatchSelection(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	for _, sql := range []string{
		`INSERT INTO job_definition(id,code,name) VALUES(81,'workbench_watch_research','自选研究'),(82,'workbench_manual_research','手动研究')`,
		`INSERT INTO workbench_watch_item(id,instrument_code,active,daily_enabled,daily_agent_ids) VALUES(1,'600001.SH',1,1,'["10"]'),(2,'600002.SH',1,0,'["11"]'),(3,'600003.SH',0,1,'["11"]'),(4,'600004.SH',1,1,'["11","10"]')`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(10,'fixture','openai-completions','http://127.0.0.1:1','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(10,10,'one',1),(11,10,'two',1)`,
		`INSERT INTO job_prompt_revision(id,prompt_id,revision_no,content) VALUES(10,10,1,'persona one'),(11,11,1,'persona two'),(12,12,1,'workflow one')`,
		`INSERT INTO agent_task_prompt(agent_id,task_code,prompt_id) VALUES(10,'workbench_watch_research',12)`,
		`INSERT INTO agent(id,name,status) VALUES(10,'one','enabled'),(11,'two','enabled'),(12,'no market','enabled'),(13,'disabled','disabled')`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(20,10,1,11,11,'["market"]'),(21,11,1,11,11,'["market"]'),(22,10,2,10,10,'["market","financial"]'),(23,12,1,11,11,'["financial"]'),(24,13,1,10,10,'["market"]')`,
		`INSERT INTO job_run(id,job_id,target_date,status,finished_at,artifacts) VALUES (1,81,'2026-12-15','partial','2026-12-15T10:00:00Z','[{"kind":"agent_branches","business_key":"workbench_watch_research:manual:2026-12-15:1:123456","slots":{"10":{"agent_id":"10","status":"success","output":{"summary":"old"}}}}]'),(2,82,'2026-12-16','success','2026-12-16T05:00:00Z','[{"kind":"manual_research","domain":"watch","results":[{"id":"watch:4:11","code":"600004.SH","text":"recent","status":"success"},{"id":"watch:1:10","code":"600002.SH","text":"wrong code","status":"success"}]}]'),(3,82,'2026-12-16','success','2026-12-16T06:00:00Z','[{"kind":"manual_research","domain":"watch","results":[{"id":"watch:4:11","code":"600004.SH","text":"future","status":"success"}]}]')`,
	} {
		if _, err := s.OLTP.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	r := manualRequest{Subject: "all", Phase: "intraday", Day: "2026-12-16", Cutoff: time.Date(2026, 12, 16, 13, 30, 0, 0, marketTZ), Question: "不应扩散", AgentIDs: []string{"12"}}
	ts, err := manualWatchTargets(ctx, s, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 3 || ts[0].ID != "watch:1:10" || ts[0].ModelID != 10 || ts[0].VersionID != 22 || ts[0].Prompt != "persona one" || !strings.Contains(ts[0].Instruction, "workflow one") || len(ts[0].Tools) != 2 || ts[1].ID != "watch:4:10" || ts[2].ID != "watch:4:11" {
		t.Fatalf("wrong versions: %+v", ts)
	}
	a, b, c := ts[0].Facts.(*manualWatchFacts), ts[1].Facts.(*manualWatchFacts), ts[2].Facts.(*manualWatchFacts)
	if a.Question != "" || a.Prior == nil || a.Prior.Summary != "old" || b.Prior != nil || c.Prior == nil || c.Prior.Summary != "recent" {
		t.Fatalf("history %s", marketJSONString(ts))
	}
	r.Subject = "2"
	r.AgentIDs = []string{"10", "10", "12", "13"}
	r.Question = " 原因？ "
	ts, err = manualWatchTargets(ctx, s, r)
	if err != nil || len(ts) != 3 || ts[0].AgentID != 10 || ts[0].Facts.(*manualWatchFacts).Question != "原因？" || ts[1].AgentID != 0 || len(ts[1].Gaps) == 0 || ts[2].AgentID != 0 {
		t.Fatalf("single %+v %v", ts, err)
	}
	r.AgentIDs = nil
	ts, err = manualWatchTargets(ctx, s, r)
	if err != nil || len(ts) != 1 || ts[0].AgentID != 11 {
		t.Fatalf("default %+v %v", ts, err)
	}
	for _, key := range []string{"3", "0", "-2", "600001.SH", ""} {
		r.Subject = key
		if _, err = manualWatchTargets(ctx, s, r); err == nil {
			t.Fatalf("accepted %s", key)
		}
	}
}
