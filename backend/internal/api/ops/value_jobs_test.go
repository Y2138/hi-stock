package ops

import (
	"fmt"
	"slices"
	"testing"
)

func TestIndependentValueJob(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	insertModel(t, h.store)
	const code = "workbench_value_research"
	const path = "/api/jobs/" + code
	const sector = "/api/jobs/workbench_sector_analysis/agents"
	request := func(method, url string, body map[string]any, want int) any {
		t.Helper()
		status, raw := requestJSON(t, h.mux, method, url, body)
		requireStatus(t, status, want, raw)
		return raw
	}
	if asMap(t, request("GET", path+"/agents", nil, 200))["owner_resolved"] != true {
		t.Fatal("未注册时应继续按板块归属解析")
	}
	request("POST", "/api/tasks/register", nil, 201)
	request("POST", "/api/agents/presets/subagents", map[string]any{}, 201)
	custom := asMap(t, request("POST", "/api/agents", map[string]any{
		"name": "自定义价值派", "tools": []string{"market"}, "prompt_content": "研究", "model_id": "1",
	}, 201))["id"].(string)
	var id string
	if err := h.store.OLTP.Reader.QueryRow(`SELECT agent_id FROM agent_preset WHERE preset_key='A股-价值派'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	execSQL(t, h.store, fmt.Sprintf(`UPDATE job_definition SET config='{"agents":["%s"],"sector_limits":{"keep":42}}' WHERE code='workbench_sector_analysis'`, custom))
	execSQL(t, h.store, `UPDATE job_definition SET config='{"value_independent":true,"agents":[]}',cron='40 11 * * 1-5',trading_day_only=1 WHERE code='workbench_value_research'`)
	job := findByCode(t, asSlice(t, request("GET", "/api/jobs?group=scheduled", nil, 200)), code)
	if job["task_group"] != "scheduled" || job["manual_only"] != false || job["trading_day_only"] != true || job["cron"] != "40 11 * * 1-5" {
		t.Fatal(job)
	}
	for _, item := range asSlice(t, request("GET", "/api/jobs?group=realtime", nil, 200)) {
		if asMap(t, item)["code"] == code {
			t.Fatal(item)
		}
	}
	for _, body := range []map[string]any{{"cron": "41 11 * * 1-5"}, {"trading_day_only": false}} {
		body["base_updated_at"] = job["updated_at"]
		request("PATCH", path+"/schedule", body, 400)
	}
	request("POST", path+"/trigger", map[string]any{"formal": true}, 400)
	request("PATCH", path+"/control", map[string]any{"enabled": true, "base_updated_at": job["updated_at"]}, 200)
	get := func(url string) map[string]any { return asMap(t, request("GET", url, nil, 200)) }
	v, s := get(path+"/agents"), get(sector)
	if v["owner_resolved"] != false || v["value_independent"] != true || len(asSlice(t, v["eligible_agent_ids"])) != 3 || slices.Contains(asSlice(t, s["eligible_agent_ids"]), any(id)) {
		t.Fatal(v, s)
	}
	bind := func(url string, base any, agent string, want int) {
		t.Helper()
		request("PATCH", url, map[string]any{"base_updated_at": base, "agent_ids": []string{agent}}, want)
	}
	bind(path+"/agents", v["updated_at"], custom, 400)
	bind(sector, s["updated_at"], id, 400)
	bind(path+"/agents", v["updated_at"], id, 200)
	bind(path+"/agents", v["updated_at"], id, 409)
	request("POST", "/api/tasks/register", nil, 201)
	job = findByCode(t, asSlice(t, request("GET", "/api/jobs?group=scheduled", nil, 200)), code)
	if job["enabled"] != true || asSlice(t, get(path + "/agents")["agent_ids"])[0] != id || asSlice(t, get(sector)["agent_ids"])[0] != custom {
		t.Fatal(job)
	}
	request("PATCH", path+"/schedule", map[string]any{"enabled": false, "base_updated_at": job["updated_at"]}, 200)
	execSQL(t, h.store, `UPDATE agent SET status='disabled' WHERE id=`+id)
	bind(path+"/agents", get(path + "/agents")["updated_at"], id, 400)
	var n int
	if err := h.store.OLTP.Reader.QueryRow(`SELECT json_extract(config,'$.sector_limits.keep') FROM job_definition WHERE code='workbench_sector_analysis'`).Scan(&n); err != nil || n != 42 {
		t.Fatal(n, err)
	}
}
