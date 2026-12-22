package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSectorLimitsFrozenByAgent(t *testing.T) {
	cfg := map[string]json.RawMessage{"2": json.RawMessage(`{"boards":30,"stocks":10}`), "3": json.RawMessage(`{"stocks":3}`)}
	for agent, want := range map[int64]sectorLimits{2: {30, 10}, 3: {1, 3}, 4: {1, 1}} {
		b := sectorIdentity{Agent: agent, Workflow: "本派别每次运行跨板块、跨批次合计最多推荐 2 只，同一标的只选一个板块。每派每日最多新增两只。"}
		if err := b.freezeLimits(cfg); err != nil || b.limits() != want {
			t.Fatal(agent, b, err)
		}
		if text := b.systemPrompt(); strings.Contains(text, "最多推荐 2 只") || !strings.Contains(text, want.rule()) || !strings.Contains(text, "每日最多新增两只") {
			t.Fatal(text)
		}
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		var replay sectorIdentity
		if err = json.Unmarshal(raw, &replay); err != nil || replay.limits() != want {
			t.Fatal(replay, err)
		}
	}
	var old sectorIdentity
	if old.limits() != (sectorLimits{30, 2}) {
		t.Fatal("legacy limits changed")
	}
	for _, raw := range []string{`{"boards":0}`, `{"boards":31}`, `{"stocks":0}`, `{"stocks":11}`, `{"stocks":1.5}`, `{"boards":"3"}`} {
		cfg["2"] = json.RawMessage(raw)
		b := sectorIdentity{Agent: 2}
		if err := b.freezeLimits(cfg); err == nil {
			t.Fatal(raw)
		}
	}
}

func TestSectorLimitsSchemasAreBranchLocal(t *testing.T) {
	for _, limits := range []sectorLimits{{1, 1}, {4, 7}, {30, 10}} {
		t.Run(limits.rule(), func(t *testing.T) {
			t.Parallel()
			b := sectorIdentity{BoardLimit: limits.Boards, StockLimit: limits.Stocks}
			for _, snap := range []*sectorSnapshot{nil, {}, {PriceBasis: "forward.v1"}} {
				run := sectorRun{}
				run.Live = snap
				tool := sectorSubmissionTool(nil, run, b, &sectorState{}, nil)
				props := tool.Spec.Parameters["properties"].(map[string]any)
				if props["boards"].(map[string]any)["maxItems"] != float64(limits.Boards) || props["candidates"].(map[string]any)["maxItems"] != float64(limits.Stocks) || !strings.Contains(tool.Spec.Description, limits.rule()) {
					t.Fatal(tool.Spec)
				}
				for _, k := range []string{"candidates", "items", "properties", "entry", "properties"} {
					props = props[k].(map[string]any)
				}
				if (props["target_price"] != nil) != (snap != nil && snap.PriceBasis == "") || (props["stop_price"] != nil) != (snap != nil) {
					t.Fatal(props)
				}
			}
		})
	}
}

func TestSectorLimitsReceiptsUseFrozenIdentity(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,config) VALUES(800,'workbench_sector_analysis','{"agents":[2],"sector_limits":{"2":{"boards":30,"stocks":10}}}')`,
		`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,session_phase,scope_key,evidence_anchor_at,evidence_cutoff_at,run_snapshot) VALUES(801,800,'2026-12-07','manual','running',2,'postclose','global','2026-12-07T07:00:00Z','2026-12-07T08:00:00Z','{"sector_runtime":{"agents":[{"agent_id":2,"branch_id":"agent:2","agent_version_id":21,"model_id":22,"board_limit":1,"stock_limit":1}]}}')`,
		`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES(801,'workbench_sector_analysis','agent:2','sector_candidates','v1',1,2,21,22,'{"candidates":[{"code":"X"},{"code":"Y"}]}')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run, err := loadSectorRun(ctx, s, 801)
	if err != nil || !run.Replay || len(run.Agents) != 1 || run.Agents[0].limits() != (sectorLimits{1, 1}) {
		t.Fatal(run, err)
	}
	if _, err := loadSectorState(ctx, s, 801, run.Agents[0]); err == nil || !strings.Contains(err.Error(), "SECTOR_CANDIDATE_LIMIT") {
		t.Fatal("replay accepted receipts above frozen limit", err)
	}
}

func TestSectorLimitsStockBatchesAndEmptyResults(t *testing.T) {
	run := sectorRun{Anchor: time.Date(2026, 12, 7, 15, 0, 0, 0, marketTZ)}
	run.ForDate = "2026-12-08"
	run.Boards = map[string]sectorBoard{"A": {Members: map[string]int64{"X": 1, "Y": 2}}, "B": {Members: map[string]int64{"Z": 3, "W": 4}}}
	visible := map[string]bool{"sector:A:2026-12-07": true, "sector:B:2026-12-07": true}
	a := sectorBoardPick{BoardCode: "A", Reason: "A", Refs: []string{"sector:A:2026-12-07"}}
	b := sectorBoardPick{BoardCode: "B", Reason: "B", Refs: []string{"sector:B:2026-12-07"}}
	one := sectorLimits{1, 1}
	three := sectorLimits{2, 3}
	boards := sectorStageRequest{Stage: "boards", Boards: []sectorBoardPick{a, b}}
	if val, state, err := one.validateStage(run, sectorState{}, boards, visible); err == nil || !strings.Contains(err.Error(), "SECTOR_BOARD_LIMIT") || val != nil || state.Boards != nil {
		t.Fatal(state, err)
	}
	_, state, err := three.validateStage(run, sectorState{}, boards, visible)
	if err != nil {
		t.Fatal(err)
	}
	pick := func(board, code string) sectorCandidate {
		ref := "market_bar:" + code + ":2026-12-07"
		visible[ref], visible[board+"/"+ref] = true, true
		var c sectorCandidate
		if err := json.Unmarshal([]byte(`{"reason":"观察","indicators":[{"name":"收盘","value":"11"}],"entry":{"target_date":"2026-12-08","status":"待触发","condition":"确认","invalidation":"跌破"}}`), &c); err != nil {
			t.Fatal(err)
		}
		c.BoardCode, c.Code, c.Refs = board, code, []string{ref}
		return c
	}
	batch := func(p ...sectorCandidate) sectorStageRequest {
		return sectorStageRequest{Stage: "candidates", Candidates: p}
	}
	_, state, err = three.validateStage(run, state, batch(pick("A", "X"), pick("B", "Z")), visible)
	if err != nil {
		t.Fatal(err)
	}
	if val, next, err := three.validateStage(run, state, batch(pick("A", "Y"), pick("B", "W")), visible); err == nil || !strings.Contains(err.Error(), "SECTOR_CANDIDATE_LIMIT") || val != nil || len(next.Candidates) != 2 {
		t.Fatal(next, err)
	}
	_, state, err = three.validateStage(run, state, batch(pick("A", "Y")), visible)
	if err != nil || len(state.Candidates) != 3 {
		t.Fatal(state, err)
	}
	if _, _, err = three.validateStage(run, state, sectorStageRequest{Stage: "complete"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err = (sectorLimits{2, 1}).validateStage(run, state, sectorStageRequest{Stage: "complete"}, nil); err == nil {
		t.Fatal("completed over limit")
	}
	_, empty, err := one.validateStage(run, sectorState{}, sectorStageRequest{Stage: "boards", Boards: []sectorBoardPick{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	why := "无符合条件的板块"
	if _, next, err := one.validateStage(run, empty, sectorStageRequest{Stage: "complete", EmptyReason: &why}, nil); err != nil || !next.Completed {
		t.Fatal(next, err)
	}
}
