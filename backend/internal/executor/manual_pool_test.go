package executor

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestManualPoolTargets(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	exec := func(stmt string) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM agent_version`)
	exec(`DELETE FROM agent`)
	exec(`INSERT INTO agent(id,status,is_main) VALUES (1,'enabled',1),(2,'enabled',0),(3,'disabled',0)`)
	exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES (10,1,1,1,'["market"]'),(20,2,1,2,'["market","financial"]'),(30,3,1,3,'[]')`)
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,agent_id,agent_version_id,review_owner,status,evidence,invalidation,entry_date,source_run_id,source_ref,updated_at) VALUES
 (1,'attention','600001.SH',2,20,'source_agent','active','原始理由','原始失效','2026-12-15',88,'sector:88:2:20:B:600001.SH','2026-12-15T09:00:00Z'),
 (2,'attention','600001.SH',3,30,'source_agent','review_required','第二来源','第二失效','2026-12-15',89,NULL,'2026-12-15T09:00:00Z'),
 (3,'attention','600002.SH',2,20,'source_agent','invalidated','已失效','','2026-12-15',89,NULL,'2026-12-15T09:00:00Z'),
 (4,'other','600003.SH',2,20,'source_agent','active','其他','','2026-12-15',89,NULL,'2026-12-15T09:00:00Z'),
 (5,'attention','600004.SH',2,20,'source_agent','active','未来','','2026-12-16',89,NULL,'2026-12-16T08:00:00Z')`)
	exec(`INSERT INTO task_submission(run_id,task_code,agent_id,agent_version_id,stage,received_at,content) VALUES (88,'workbench_sector_analysis',2,20,'sector_candidates','2026-12-15T08:00:00Z','{"candidates":[{"code":"600002.SH","board_code":"B","reason":"错误股票"},{"code":"600001.SH","board_code":"C","reason":"错误板块"},{"code":"600001.SH","board_code":"B","entry":{"condition":"放量确认","target_date":"2026-12-16"}}]}')`)
	r := manualRequest{Subject: "all", Day: "2026-12-16", Phase: "intraday", Cutoff: time.Date(2026, 12, 16, 10, 0, 0, 0, marketTZ), AgentIDs: []string{"3"}}
	targets, err := manualPoolTargets(ctx, s, r)
	if err != nil || len(targets) != 2 {
		t.Fatalf("%+v %v", targets, err)
	}
	a, b := targets[0], targets[1]
	if a.ID != "1" || b.ID != "2" || a.AgentID != 2 || a.VersionID != 20 || a.ModelID != 2 || len(a.Tools) != 2 || b.AgentID != 1 || a.Code != b.Code || len(a.Gaps) != 0 || len(b.Gaps) == 0 {
		t.Fatalf("%+v", targets)
	}
	raw := marketJSONString(a.Facts)
	if !strings.Contains(raw, "放量确认") || strings.Contains(raw, "错误") || strings.Contains(raw, "第二来源") || strings.Contains(marketJSONString(b.Facts), "放量确认") {
		t.Fatalf("source leak: %s", raw)
	}
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,agent_id,agent_version_id,status,evidence,entry_date,entry_origin,source_ref,updated_at) VALUES (7,'attention','600001.SH',2,20,'active','经营改善','2026-12-15','value_confirmed','value:7','2026-12-15T09:00:00Z')`)
	r.Subject = "7"
	value, err := manualPoolTargets(ctx, s, r)
	if err != nil || len(value) != 1 || len(value[0].Gaps) != 0 || !strings.Contains(value[0].Instruction, "经营假设") || value[0].Facts.(map[string]any)["source_ref"] != "value:7" {
		t.Fatalf("value review: %+v %v", value, err)
	}
	exec(`UPDATE agent_version SET tools='[]' WHERE id=20`)
	r.Subject = "1"
	blocked, err := manualPoolTargets(ctx, s, r)
	if err != nil || len(blocked) != 1 || blocked[0].AgentID != 0 || !strings.Contains(strings.Join(blocked[0].Gaps, ""), "行情权限") {
		t.Fatalf("authorization: %v %v", blocked, err)
	}
	exec(`UPDATE agent SET status='disabled' WHERE id=1`)
	r.Subject = "2"
	r.Phase = "postclose"
	target, err := manualPoolTargets(ctx, s, r)
	if err != nil || len(target) != 1 || target[0].AgentID != 0 || !strings.Contains(strings.Join(target[0].Gaps, ""), "待复核") {
		t.Fatalf("pending: %+v %v", target, err)
	}
	for _, subject := range []string{"3", "4", "5", "6"} {
		r.Subject = subject
		if _, err := manualPoolTargets(ctx, s, r); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s: %v", subject, err)
		}
	}
	var owner string
	if err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT review_owner FROM workbench_pool_entry WHERE id=2`).Scan(&owner); err != nil || owner != "source_agent" {
		t.Fatal("review changed ownership")
	}
}
