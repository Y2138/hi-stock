package executor

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEntryTargets(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM agent_version`)
	exec(`DELETE FROM agent`)
	exec(`INSERT INTO agent(id,status,is_main) VALUES (1,'enabled',1),(2,'enabled',0),(3,'enabled',0)`)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES (10,1,1,1,'["market"]'),(20,2,1,2,'["market","indicator"]'),(30,3,1,3,'["market","financial"]')`)
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,agent_id,agent_version_id,status,evidence,entry_date,source_run_id,source_ref,entry_origin,updated_at) VALUES
 (1,'attention','600001.SH',2,20,'active','原始理由','2026-12-15',88,'sector:88:2:20:B:600001.SH','postclose_auto','2026-12-15T09:00:00Z'),
 (2,'attention','600001.SH',3,30,'review_required','不可引用旧逻辑','2026-12-15',89,NULL,NULL,'2026-12-15T09:00:00Z'),
 (3,'attention','600002.SH',2,20,'invalidated','已失效','2026-12-15',89,NULL,NULL,NULL),
 (4,'holdings','600003.SH',2,20,'active','私人持仓','2026-12-15',89,NULL,NULL,NULL),
 (5,'attention','600004.SH',2,20,'active','旧计划','2026-12-15',88,'sector:88:2:20:B:600004.SH','postclose_auto',NULL),
 (6,'attention','600001.SH',3,30,'active','旧版采纳','2026-12-15',901,'value:formal:3:600001.SH:901','value_confirmed',NULL)`)
	exec(`INSERT INTO task_submission(run_id,task_code,agent_id,agent_version_id,stage,received_at,content) VALUES(88,'workbench_sector_analysis',2,20,'sector_candidates','2026-12-15T08:00:00Z','{"candidates":[{"code":"600001.SH","board_code":"B","entry":{"condition":"放量确认","target_date":"2026-12-16","price_zone":"10-11"}},{"code":"600004.SH","board_code":"B","entry":{"condition":"旧条件","target_date":"2026-12-15"}}]}')`)
	exec(`INSERT INTO job_definition(id,code) VALUES(831,'workbench_value_research')`)
	add := func(id int, code, reason, review, finished string, formal bool) {
		raw := fmt.Sprintf(`[{"kind":"value_branch","status":"completed","preset":"质量派","agent_id":3,"agent_version_id":30,"cutoff_at":"2026-12-15T11:40:00+08:00","conclusions":[{"code":%q,"name":"甲","role":"watch","status":"opportunity","hypothesis":"修复","counterexample":"应收恶化","watch_reason":%q,"next_check":"季报","review_on":%q}]}]`, code, reason, review)
		exec(`INSERT INTO job_run(id,job_id,target_date,started_at,finished_at,trigger_kind,status,scope_key,pipeline_protocol,formal,side_effect_policy,run_snapshot,artifacts) VALUES(?,831,'2026-12-15','2026-12-15T11:40:00+08:00',?,'cron','partial','global','analysis_pipeline.tool_evidence.v1',?,'none','{"value_protocol":"value.v2"}',?)`, id, finished, formal, raw)
	}
	add(901, "600001.SH", "正式逻辑", "", "2026-12-15T13:00:00+08:00", true)
	add(902, "600001.SH", "重复试跑", "", "2026-12-15T14:00:00+08:00", false)
	add(903, "600005.SH", "试跑逻辑", "", "2026-12-15T13:00:00+08:00", false)
	add(904, "600006.SH", "到期逻辑", "2026-12-16", "2026-12-15T13:00:00+08:00", false)
	add(905, "600005.SH", "未来逻辑", "", "2026-12-16T14:00:00+08:00", false)
	cutoff := time.Date(2026, 12, 16, 10, 30, 0, 0, marketTZ)
	got, err := entryTargets(ctx, s, "2026-12-16", cutoff)
	if err != nil {
		t.Fatal(err)
	}
	a := got["600001.SH"]
	b := got["600005.SH"]
	if len(got) != 4 || a.AgentID != 2 || a.VersionID != 20 || a.ModelID != 2 || !slices.Equal(a.Tools, []string{"market", "indicator"}) || b.AgentID != 3 || got["600004.SH"].AgentID != 0 || got["600006.SH"].AgentID != 0 {
		t.Fatalf("scope: %+v", got)
	}
	f := a.Facts.(map[string]any)
	if len(f["sources"].([]map[string]any)) != 3 || f["priority"] != true || f["eligible"] != true {
		t.Fatal(f)
	}
	raw := marketJSONString(got)
	for _, want := range []string{"正式逻辑", "试跑逻辑", "放量确认", "已到复核日", "10-11"} {
		if !strings.Contains(raw, want) {
			t.Fatal(want, raw)
		}
	}
	for _, bad := range []string{"重复试跑", "未来逻辑", "旧条件", "旧版采纳", "私人持仓", "不可引用旧逻辑", "到期逻辑"} {
		if strings.Contains(raw, bad) {
			t.Fatal(bad, raw)
		}
	}
	exec(`INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES
	 ('600001.SH','1','2026-12-16','年报','url','report','','2026-12-16T02:00:00Z',1)`)
	exec(`DELETE FROM task_submission WHERE run_id=88`)
	got, err = entryTargets(ctx, s, "2026-12-16", cutoff)
	if err != nil {
		t.Fatal(err)
	}
	f = got["600001.SH"].Facts.(map[string]any)
	if f["eligible"] != false || f["priority"] != false || !strings.Contains(marketJSONString(f), "新财报") || strings.Contains(marketJSONString(f), "正式逻辑") {
		t.Fatal(f)
	}
}

func TestEntryFocus(t *testing.T) {
	targets := map[string]manualTarget{}
	stocks := map[string]manualStock{}
	add := func(code, status, zone string, pct, volume float64) {
		targets[code] = manualTarget{Facts: map[string]any{"eligible": status != "review_required", "priority": status == "opportunity", "sources": []map[string]any{{"eligible": true, "status": status, "price_zone": zone}}}}
		stocks[code] = manualStock{Code: code, Price: 10, AsOf: time.Now(), Facts: manualStockFacts{Price: &marketBar{Return: &pct}, Volume: &volume}}
	}
	add("near", "active", "9-11", 1, 10)
	add("far", "active", "12-13", 1, 10)
	add("value", "opportunity", "", 1, 10)
	add("halt", "opportunity", "", 10, 0)
	add("quiet", "pending", "", 2, 10)
	add("move", "pending", "", -6, 10)
	add("due", "review_required", "", 10, 10)
	if got := entryFocus(targets, stocks, 2); !slices.Equal(got, []string{"move", "value"}) {
		t.Fatal(got)
	}
	if got := entryFocus(targets, stocks, 3); !slices.Equal(got, []string{"move", "near", "value"}) {
		t.Fatal(got)
	}
	if got := entryFocus(targets, stocks, 10); !slices.Equal(got, []string{"move", "near", "value", "far"}) {
		t.Fatal(got)
	}
}
