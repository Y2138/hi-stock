package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValueAdoption(t *testing.T) {
	const path = "/api/workbench/value/adopt"
	const preset = "价值一-便宜与预期派"
	h := newHarness(t)
	w := &Workbench{store: h.store}
	ctx := context.Background()
	today := beijingDate(w.now())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.store.OLTP.Writer.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO agent(id,name,status) VALUES(81,'价值测试','enabled')`)
	exec(`INSERT INTO agent_preset(agent_id,preset_key,kind) VALUES(81,?,'subagent')`, preset)
	exec(`INSERT INTO agent_version(id,agent_id,version_no) VALUES(811,81,1)`)
	run := func(day, code, status string, formal, simulated bool) string {
		t.Helper()
		finding := map[string]any{"code": code, "name": "测试", "role": "watch", "status": status, "reason": "验证", "hypothesis": "现金流改善", "counterexample": "回款放缓", "next_check": "年报", "watch_reason": "应收回落"}
		id, _, err := w.insertRun(ctx, insertRunInput{
			JobCode: "workbench_value_research", JobName: "价值研究", TargetDate: day, Formal: formal, TriggerKind: "cron",
			ScopeKey: "global", SessionPhase: "intraday", PipelineProtocol: evidenceSchema, SideEffectPolicy: "none", Status: "success",
			RunSnapshot: map[string]any{"value_protocol": "value.v2", "simulation": simulated},
			Artifacts:   []any{map[string]any{"kind": "value_branch", "status": "completed", "cutoff_at": w.now().Format(time.RFC3339Nano), "preset": preset, "agent_id": 81, "agent_version_id": 811, "conclusions": []any{finding}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return strconvFormat(id)
	}
	const code = "600000.SH"
	id := run("2025-01-02", code, "opportunity", true, false)
	ref := "value:formal:81:" + code + ":" + id
	body := map[string]any{"source_ref": ref, "run_id": id, "confirm": false}
	h.post(t, path, body, 400)
	body["confirm"] = true
	h.post(t, path, body, 409)
	trial := run(today, code, "opportunity", false, false)
	h.post(t, path, map[string]any{"source_ref": "value:trial:81:" + code + ":" + trial, "run_id": trial, "confirm": true}, 409)
	body["run_id"] = run(today, code, "opportunity", true, true)
	h.post(t, path, body, 409)
	body["run_id"] = run(today, code, "pending", true, false)
	h.post(t, path, body, 409)
	body["run_id"] = run(today, code, "opportunity", true, false)
	latest := run(today, code, "opportunity", true, false)
	h.post(t, path, body, 409)
	body["run_id"] = latest
	h.post(t, "/api/workbench/pool/entries", map[string]any{"instrument_code": code, "agent_id": "81", "agent_version_id": "811", "source_run_id": latest, "entry_date": today, "board_code": "A"}, 409)
	exec(`UPDATE agent SET status='disabled' WHERE id=81`)
	h.post(t, path, body, 409)
	exec(`UPDATE agent SET status='enabled' WHERE id=81`)
	exec(`INSERT INTO workbench_pool_entry(pool,instrument_code,agent_id,entry_date,entry_origin,status,source_ref) VALUES ('attention','600001.SH',81,?,'postclose_auto','invalidated','prior')`, today)
	sources, err := w.valueSources(ctx, h.store.OLTP.Reader)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(sources, func(s valueSource) bool { return s.SourceRef == ref })
	if i < 0 {
		t.Fatalf("missing source: %+v", sources)
	}
	if ok, pooled, left, reason, err := w.valueEligibility(ctx, sources[i]); err != nil || !ok || pooled || left != 1 {
		t.Fatalf("preview: %v %v %v %s %v", ok, pooled, left, reason, err)
	}
	// A notice arriving between preview and confirmation must block the write.
	exec(`INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES(?, 'n1', ?, '产销数据', 'url','operating','',?,1)`, code, today, w.now().Format(time.RFC3339Nano))
	h.post(t, path, body, 409)
	latest = run(today, code, "opportunity", true, false)
	body["run_id"] = latest
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan int, 2)
	for range 2 {
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
			req.Header.Set("Content-Type", "application/json")
			h.mux.ServeHTTP(rec, req)
			results <- rec.Code
		}()
	}
	statuses := []int{<-results, <-results}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{200, 201}) {
		t.Fatalf("concurrent adoption: %v", statuses)
	}
	var evidence, invalid string
	if err := h.store.OLTP.Reader.QueryRowContext(ctx, `SELECT evidence,invalidation FROM workbench_pool_entry WHERE entry_origin='value_confirmed' AND source_ref=? AND agent_id=81 AND agent_version_id=811 AND source_run_id=? AND entry_date=?`, ref, latest, today).Scan(&evidence, &invalid); err != nil || !strings.Contains(evidence, "现金流改善") || invalid != "回款放缓" {
		t.Fatalf("evidence=%q invalid=%q err=%v", evidence, invalid, err)
	}
	body["run_id"] = run(today, code, "opportunity", true, false)
	if mapValue(t, h.post(t, path, body, 200), "created") != false {
		t.Fatal("revision re-added")
	}
	other := run(today, "000001.SZ", "opportunity", true, false)
	h.post(t, path, map[string]any{"source_ref": "value:formal:81:000001.SZ:" + other, "run_id": other, "confirm": true}, 409)
	if err := h.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		result, err := AddFormalSectorPoolEntry(ctx, h.store, tx, 99, 81, 811, today, "000001.SZ", "A", "依据", "反例")
		if result.RejectedReason == nil {
			t.Error("sector ignored value quota")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO agent_version(id,agent_id,version_no) VALUES(812,81,2)`)
	h.post(t, path, body, 409)
}
