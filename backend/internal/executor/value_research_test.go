package executor

import (
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/scheduler"
)

func TestValueShadowMembershipAndFreeze(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,config) VALUES(9100,'workbench_sector_analysis','{"agents":["81",82,84]}'),(9110,'workbench_value_research','{}')`,
		`INSERT INTO agent(id,status) VALUES(81,'enabled'),(82,'disabled'),(83,'enabled'),(84,'enabled')`,
		`INSERT INTO agent_preset(agent_id,preset_key,kind) VALUES(81,'价值一-便宜与预期派','subagent'),(82,'价值二-企业质量派','subagent'),(83,'A股-价值派','subagent'),(84,'自定义派','subagent')`,
		`INSERT INTO agent_version(id,agent_id,version_no,tools) VALUES(810,81,1,'[]'),(811,81,2,'["financial"]'),(820,82,1,'[]'),(830,83,1,'[]'),(840,84,1,'[]')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	members, err := valueMembers(ctx, s)
	if err != nil || len(members) != 1 || members["价值一-便宜与预期派"].Version != 811 {
		t.Fatalf("membership: %v %v", members, err)
	}
	day := time.Now().In(marketTZ).Format(time.DateOnly)
	if _, err = s.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,session_phase,run_snapshot,status,trigger_kind,formal,side_effect_policy,scope_key,attempt_count) VALUES(9120,9110,?,'postclose','{}','running','manual',1,'none','global',1)`, day); err != nil {
		t.Fatal(err)
	}
	h := NewValueResearchHandler(s)
	if _, err = h(ctx, 9120, nil); err == nil || !strings.Contains(err.Error(), "非正式") {
		t.Fatalf("formal: %v", err)
	}
	if _, err = s.OLTP.Exec(ctx, `UPDATE job_run SET formal=0 WHERE id=9120`); err != nil {
		t.Fatal(err)
	}
	if _, err = h(ctx, 9120, nil); err == nil || !strings.Contains(err.Error(), "分支均未完成") {
		t.Fatalf("empty database: %v", err)
	}
	if _, err = h(ctx, 9120, nil); err == nil || !strings.Contains(err.Error(), "冻结") {
		t.Fatalf("repeat: %v", err)
	}
	var artifacts string
	if err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=9120`).Scan(&artifacts); err != nil || !strings.Contains(artifacts, "failed") {
		t.Fatalf("artifacts: %s %v", artifacts, err)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_definition SET config='{"agents":["83"],"value_independent":true}',enabled=1,cron='40 11 * * 1-5' WHERE id=9110`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureJobDefinitions(ctx, s, JobSeed{Code: scheduler.ValueResearchJobCode, TriggerMode: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	var cron string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT cron FROM job_definition WHERE id=9110`).Scan(&cron); err != nil || cron != "40 11 * * 1-5" {
		t.Fatal(cron, err)
	}
	members, err = valueMembers(ctx, s)
	if err != nil || len(members) != 1 || members["A股-价值派"].Agent != 83 {
		t.Fatal(members, err)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_definition SET config='{"agents":[],"value_independent":true}' WHERE id=9110`); err != nil {
		t.Fatal(err)
	}
	if _, err := valueMembers(ctx, s); err == nil {
		t.Fatal("empty independent task fell back to sector")
	}
}

func TestValueReportDistinguishesGaps(t *testing.T) {
	item := map[string]any{"status": "completed", "preset": "派别", "summary": "核验完毕", "counts": map[string]int{"no_opportunity": 1}}
	if text, err := valueReport([]map[string]any{item}); err != nil || !strings.Contains(text, "暂无机会 1") {
		t.Fatal(text, err)
	}
	item["counts"] = map[string]int{"opportunity": 1, "blocked": 1}
	item["formal"] = true
	if text, _ := valueReport([]map[string]any{item}); !strings.Contains(text, "正式研究") || strings.Contains(text, "试跑") {
		t.Fatal(text)
	}
	if text, err := valueReport([]map[string]any{item}); err != scheduler.PartialResult("部分分支未完成或有公司研究受阻") || !strings.Contains(text, "发现机会 1") || !strings.Contains(text, "研究受阻 1") {
		t.Fatal(text, err)
	}
}

func TestValueProfitPairs(t *testing.T) {
	rows := []map[string]any{{"code": "A", "report_period": "2026-09-30", "prior_ref": "old", "deducted_parent_profit": 120000.0, "deducted_parent_profit_yoy_pct": 20.0}, {"code": "A", "ref": "old", "report_period": "2025-09-30", "deducted_parent_profit": 100000.0}}
	if got := valueProfitPairs(rows)["A"]; got != "扣非归母：2025-09-30 10.00 万元 → 2026-09-30 12.00 万元，同比 +20.00%" {
		t.Fatal(got)
	}
	rows[1]["code"] = "B"
	if len(valueProfitPairs(rows)) != 0 {
		t.Fatal("cross-company comparison")
	}
}
