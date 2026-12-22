package ops

import (
	"strings"
	"testing"
	"time"
)

func TestValueSplit(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	const path = "/api/jobs/workbench_value_research/split"
	const sector = `{"agents":["101",102,"103"],"sector_limits":{"101":{"boards":2}},"private":9007199254740993}`
	const value = `{"category":"trial","note":"keep"}`
	execSQL(t, h.store, `INSERT INTO job_definition(id,code,config,enabled,cron,trading_day_only,updated_at) VALUES (901,'workbench_sector_analysis',?,1,'55 17 * * 1-5',1,'s'),(902,'workbench_value_research',?,0,'',0,'v')`, sector, value)
	execSQL(t, h.store, `INSERT INTO agent(id,name,status) VALUES (101,'自定义名字','enabled'),(102,'交易','enabled'),(103,'价值一-便宜与预期派','enabled'),(104,'质量','disabled'),(105,'未绑定','enabled')`)
	execSQL(t, h.store, `INSERT INTO agent_preset(preset_key,agent_id,kind) VALUES ('价值一-便宜与预期派',101,'subagent'),('交易一-趋势交易派',102,'subagent'),('价值二-企业质量派',104,'subagent'),('A股-价值派',105,'subagent')`)
	execSQL(t, h.store, `INSERT INTO agent_version(agent_id,version_no,tools) VALUES (101,1,'["market","financial"]')`)
	now := time.Now().In(shanghaiLocation())
	today, next := now.Format(time.DateOnly), now.AddDate(0, 0, 2).Format(time.DateOnly)
	execSQL(t, h.store, `INSERT INTO market_trading_day(trade_date,is_open) VALUES (?,1),(?,0),(?,1)`, today, now.AddDate(0, 0, 1).Format(time.DateOnly), next)
	body := map[string]any{"action": "split", "confirm": false, "sector_version": "s", "value_version": "v"}
	post := func(want int) any {
		t.Helper()
		status, raw := requestJSON(t, h.mux, "POST", path, body)
		requireStatus(t, status, want, raw)
		return raw
	}
	post(400)
	body["confirm"] = true
	t.Setenv("WORKBENCH_READONLY", "1")
	post(403)
	t.Setenv("WORKBENCH_READONLY", "")
	post(409) // missing valuation
	tools, _, err := h.store.Blobs.MaybeOffload(`["market", "valuation", "financial"]`, 1)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, h.store, `INSERT INTO agent_version(agent_id,version_no,tools) VALUES (101,2,?)`, tools)
	execSQL(t, h.store, `UPDATE job_definition SET config=json_insert(config,'$.agents[#]','104') WHERE id=901`)
	if !strings.Contains(marshalJSON(post(409)), "VALUE_MEMBER_DISABLED") {
		t.Fatal("disabled value preset must block split")
	}
	execSQL(t, h.store, `UPDATE job_definition SET config=? WHERE id=901`, sector)
	body["value_version"] = "old"
	post(409)
	body["value_version"] = "v"
	execSQL(t, h.store, `INSERT INTO job_run(id,job_id,status,formal,target_date) VALUES (901,901,'prechecking',1,?)`, today)
	post(409)
	execSQL(t, h.store, `UPDATE job_run SET status='success' WHERE id=901`)
	execSQL(t, h.store, `INSERT INTO job_run(id,job_id,status,formal,target_date) VALUES (902,902,'running',0,?)`, today)
	post(409)
	execSQL(t, h.store, `UPDATE job_run SET status='success',formal=1 WHERE id=902`)
	post(409)
	execSQL(t, h.store, `UPDATE job_run SET formal=0 WHERE id=902`)
	check := func(id int, expected string) {
		t.Helper()
		var got string
		if err := h.store.OLTP.Reader.QueryRow(`SELECT config||'|'||cron||'|'||enabled||'|'||trading_day_only FROM job_definition WHERE id=?`, id).Scan(&got); err != nil || got != expected {
			t.Fatalf("job %d: %s %v", id, got, err)
		}
	}
	execSQL(t, h.store, `CREATE TRIGGER reject_split BEFORE UPDATE ON job_definition WHEN NEW.id=902 BEGIN SELECT RAISE(IGNORE); END`)
	post(409)
	check(901, sector+"|55 17 * * 1-5|1|1")
	execSQL(t, h.store, `DROP TRIGGER reject_split`)
	result := asMap(t, post(200))
	if result["effective_day"] != next || marshalJSON(result["agents"]) != `["101"]` {
		t.Fatal(result)
	}
	check(901, `{"agents":[102,"103"],"private":9007199254740993,"sector_limits":{"101":{"boards":2}}}|55 17 * * 1-5|1|1`)
	var config string
	if err := h.store.OLTP.Reader.QueryRow(`SELECT config FROM job_definition WHERE id=902`).Scan(&config); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(config, "private") || !strings.Contains(config, `"category":"value"`) || !strings.Contains(config, `"value_independent":true`) {
		t.Fatal(config)
	}
	check(902, config+"|40 11 * * 1-5|1|1")
	body["sector_version"], body["value_version"] = result["sector_version"], result["value_version"]
	post(409)
	body["action"] = "rollback"
	execSQL(t, h.store, `UPDATE job_definition SET updated_at='edited' WHERE id=901`)
	body["sector_version"] = "edited"
	post(409) // even a refreshed caller cannot overwrite an intervening edit
	execSQL(t, h.store, `UPDATE job_definition SET updated_at=? WHERE id=901`, result["sector_version"])
	body["sector_version"] = result["sector_version"]
	post(200)
	check(901, `{"agents":["101",102,"103"],"private":9007199254740993,"sector_limits":{"101":{"boards":2}}}|55 17 * * 1-5|1|1`)
	check(902, value+"||0|0")
	post(409)
}
