package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestSectorPipelineEvidenceReceiptsAndReplay(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,config) VALUES(1,'workbench_sector_analysis','{"agents":[7,8]}')`,
		`INSERT INTO job_definition(id,code) VALUES(2,'market_postclose_expectation')`,
		`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,analysis_at,session_phase,scope_key,formal,side_effect_policy) VALUES(1,1,'2026-12-07','manual','running',1,'2026-12-07T09:00:00Z','postclose','global',0,'none')`,
		`INSERT INTO agent(id,status,is_main) VALUES(7,'enabled',1)`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES(70,7,1,9,'["board","submit_sector_selection"]')`,
		`INSERT INTO market_instrument(id,code,name) VALUES(23,'BOARD','板块')`,
		`INSERT INTO market_board(instrument_id,board_type,active) VALUES(23,'industry',1)`,
		`INSERT INTO market_instrument(id,code,name) VALUES(25,'TAIL','无成分概念')`,
		`INSERT INTO market_board(instrument_id,board_type,active) VALUES(25,'concept',1)`,
	} {
		if _, err = store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2026-12-08',true,'2026-12-01T00:00:00Z'),('2026-12-07',true,'2026-12-01T00:00:00Z')`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(23,'BOARD','板块','board'),(24,'600001.SH','成员','stock')`,
		`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,created_at) VALUES(23,24,'2026-12-01','2026-12-01T06:00:00Z')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,close,prev_close,fetched_at) VALUES(23,'day','2026-12-07',11,10,'2026-12-07T08:00:00Z'),(23,'day','2026-12-07',999,10,'2026-12-07T10:00:00Z'),(24,'day','2026-12-07',11,10,'2026-12-07T08:00:00Z')`,
		`UPDATE market_bar SET bar_time='2026-12-07T07:00:00Z',low=10.99,high=12`,
	} {
		if _, err = store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var indices []any
	for _, code := range marketCore {
		base := testMarketScenario("base", 50)
		base["label"], base["path_points"] = "基准", scenarioPath{Open: 100, Low: 95, High: 103, CloseLow: 98, CloseHigh: 101}
		indices = append(indices, map[string]any{"index_code": code, "trend_summary": "震荡偏强", "evidence_refs": []string{"upstream-private-ref"}, "scenarios": []any{base, testMarketScenario("bull", 30), testMarketScenario("bear", 20)}})
	}
	a := storedMarketArtifact{Schema: marketExpectationSchema, Kind: "postclose", TargetDate: "2026-12-07", ForDate: "2026-12-08", Generator: "model", Formal: true, Version: "v2", Created: "2026-12-07T08:30:00Z", Indices: json.RawMessage(marketJSONString(indices))}
	if _, err = store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,status,artifacts,created_at) VALUES(2,2,?,'success',?,?)`, a.TargetDate, marketJSONString([]any{map[string]any{"expectation": a}}), a.Created); err != nil {
		t.Fatal(err)
	}
	live := sectorRun{Phase: "intraday", Day: a.ForDate, Cutoff: time.Date(2026, 12, 8, 10, 0, 0, 0, marketTZ)}
	live.ForDate = live.Day
	if err := live.freezeSectorMarket(ctx, store); err != nil || live.Market.RunID != 0 || !strings.Contains(live.Market.Summary, "postclose:run:2") || !strings.Contains(strings.Join(live.Gaps, ""), "独立分析") {
		t.Fatalf("baseline became intraday judgement: %+v %v", live, err)
	}
	run, err := loadSectorRun(ctx, store, 1)
	if err != nil {
		t.Fatal(err)
	}
	if run.ForDate != "2026-12-08" || run.Boards["BOARD"].Members["600001.SH"] != 24 || len(run.Agents) != 2 {
		t.Fatalf("bad frozen scope: %+v", run)
	}
	if run.Reviewer == nil || run.Reviewer.Agent != 7 || run.Agents[0].StockLimit != 1 || run.Agents[0].BoardLimit != 1 {
		t.Fatal("reviewer and limits not frozen")
	}
	state := sectorState{}
	tools := sectorReadTools(store, run, &state)
	if len(tools) != 1 || tools[0].Spec.Name != "read_board_members" || !tools[0].FrozenProjection {
		t.Fatal("new run still scans rankings")
	}
	args := json.RawMessage(`{"board_code":"BOARD"}`)
	if _, err = tools[0].Handler(ctx, args); err == nil {
		t.Fatal("unselected members exposed")
	}
	for range 6 {
		refs := map[string]bool{}
		prompt := run.summaryPrompt(refs)
		if !strings.Contains(prompt, "1/1/1 10.99/11/12") || !strings.Contains(prompt, "惯性下杀") || !strings.Contains(prompt, "不能直接当支撑") || !strings.Contains(prompt, "基准预估低点95、收98–101") {
			t.Fatal(prompt)
		}
		if !strings.Contains(prompt, "postclose:run:2 版本v2 发布2026-12-07T16:30:00+08:00") || strings.Count(prompt, "震荡偏强 多/基准/空% 30/50/20") != 4 || strings.Contains(prompt, "upstream-private-ref") || !strings.Contains(prompt, "独立反证") {
			t.Fatal(prompt)
		}
		if !strings.Contains(prompt, "research.v1 SHA256 "+run.Daily.Hash) || !strings.Contains(prompt, "I BOARD 板块 10.00 - - 1/1/1") || !strings.Contains(prompt, "C TAIL 无成分概念 - - - 0/0/0") || !strings.Contains(prompt, "沪深300缺失") || strings.Contains(prompt, "600001.SH") || len(refs) != 1 || !refs["sector:BOARD:2026-12-07"] {
			t.Fatal(prompt)
		}
	}
	scope := llm.EvidenceScope{RunID: 1, BranchID: "agent:7", Attempt: 1, ScopeKey: run.Scope, AnchorAt: run.Anchor, CutoffAt: run.Cutoff}
	hook := llm.EvidenceHook(store, scope, sectorSubmit)
	visible := map[string]bool{}
	submit := sectorSubmissionTool(store, run, run.Agents[0], &state, visible)
	boards := json.RawMessage(`{"stage":"boards","boards":[{"board_code":"BOARD","reason":"理由","evidence_refs":["sector:BOARD:2026-12-07"]}]}`)
	if _, err = hook(ctx, submit, boards); err == nil {
		t.Fatal("accepted unseen evidence")
	}
	run.summaryPrompt(visible)
	if _, err = hook(ctx, submit, boards); err != nil {
		t.Fatal(err)
	}
	first, err := hook(ctx, tools[0], args)
	if err != nil || !strings.Contains(string(first.(json.RawMessage)), `"price":11`) || !strings.Contains(string(first.(json.RawMessage)), `"low":10.99`) {
		t.Fatalf("frozen member: %v %s", err, first)
	}
	candidate := json.RawMessage(`{"stage":"candidates","candidates":[{"code":"600001.SH","board_code":"BOARD","reason":"理由","evidence_refs":["market_bar:600001.SH:2026-12-07"],"indicators":[{"name":"收盘","value":"11","observed_at":"2026-12-07T15:00:00+08:00","evidence_ref":"market_bar:600001.SH:2026-12-07"}],"entry":{"target_date":"2026-12-08","status":"待触发","condition":"确认","invalidation":"跌破"}}]}`)
	visible["market_bar:600001.SH:2026-12-07"] = true
	if _, err = hook(ctx, submit, candidate); err == nil {
		t.Fatal("accepted member evidence without matching board context")
	}
	visible["BOARD/market_bar:600001.SH:2026-12-07"] = true
	if _, err = hook(ctx, submit, candidate); err != nil {
		t.Fatal(err)
	}
	if report, err := publishSectorRun(ctx, store, run, nil); err == nil || report != "" || !strings.Contains(err.Error(), "SECTOR_NO_BRANCH_COMPLETED") {
		t.Fatalf("intermediate receipts published: %q %v", report, err)
	}
	if _, err = hook(ctx, submit, json.RawMessage(`{"stage":"complete"}`)); err != nil {
		t.Fatal(err)
	}
	report, err := publishSectorRun(ctx, store, run, map[string]string{"agent:8": "TOOL_NOT_AUTHORIZED"})
	if err == nil || !strings.Contains(report, "600001.SH") {
		t.Fatalf("partial publication missing: %q %v", report, err)
	}
	var raw, status, mode string
	if err := store.OLTP.Reader.QueryRow(`SELECT branches_json FROM sector_analysis_result WHERE run_id=1 AND market_context_run_id=2`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	want := `{"branches":[{"branch_id":"agent:7","status":"success"},{"branch_id":"agent:8","status":"failed","error":"该分支没有最终完成回执（sector_complete）；执行报告：TOOL_NOT_AUTHORIZED"}],"submissions":3}`
	if raw != want {
		t.Fatalf("legacy contract differs:\n%s\n%s", raw, want)
	}
	if err := store.OLTP.Reader.QueryRow(`SELECT status,data_mode FROM analysis_run_index WHERE run_id=1`).Scan(&status, &mode); err != nil || status != "partial" || mode != "tool_evidence" {
		t.Fatalf("index %s/%s: %v", status, mode, err)
	}
	if _, err = store.OLTP.Exec(ctx, `UPDATE job_run SET attempt_count=2,evidence_replay_only=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err = store.OLTP.Exec(ctx, `UPDATE job_definition SET config='{}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_run SET status='failed' WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	replay, err := loadSectorRun(ctx, store, 1)
	if err != nil || !replay.Replay || len(replay.Agents) != 2 || replay.Market == nil || *replay.Market != *run.Market {
		t.Fatalf("re-froze replay: %+v %v", replay, err)
	}
	scope.Attempt = 2
	scope.ReplayOnly = true
	hook = llm.EvidenceHook(store, scope, sectorSubmit)
	tools = sectorReadTools(store, replay, &state)
	again, err := hook(ctx, tools[0], args)
	if err != nil || string(again.(json.RawMessage)) != string(first.(json.RawMessage)) {
		t.Fatalf("evidence replay differs: %v", err)
	}
	if _, err = store.OLAP.DB.ExecContext(ctx, `UPDATE market_bar SET close=999`); err != nil {
		t.Fatal(err)
	}
	page, err := hook(ctx, tools[0], json.RawMessage(`{"board_code":"BOARD","offset":0}`))
	if err != nil || string(page.(json.RawMessage)) != string(first.(json.RawMessage)) {
		t.Fatalf("frozen projection: %v %s", err, page)
	}
	legacy := replay
	legacy.Daily = nil
	tools = sectorReadTools(store, legacy, nil)
	if len(tools) != 2 || tools[0].Spec.Name != "read_sector_boards" {
		t.Fatal("legacy board tool lost")
	}
	if _, err = hook(ctx, tools[0], json.RawMessage(`{"offset":1}`)); err == nil || err.Error() != "EVIDENCE_NOT_FOUND" {
		t.Fatalf("unexpected first read on replay: %v", err)
	}
	if errCode := executeSectorBranch(ctx, store, replay, replay.Agents[0]); errCode != "" {
		t.Fatalf("completed replay called model: %s", errCode)
	}
	replay.Market.RunID++
	if replay.validateSectorSummary() == nil {
		t.Fatal("accepted changed market binding")
	}
}

func TestSectorCandidateLimitAcrossBoardsAndBatches(t *testing.T) {
	props := sectorSubmitSpec.Parameters["properties"].(map[string]any)
	if props["candidates"].(map[string]any)["maxItems"] != float64(sectorCandidateLimit) {
		t.Fatal("candidate schema disagrees with branch limit")
	}
	run := sectorRun{Anchor: time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)}
	run.ForDate = "2026-12-08"
	run.Boards = map[string]sectorBoard{"A": {Members: map[string]int64{"X": 1}}, "B": {Members: map[string]int64{"X": 1, "Y": 2, "Z": 3}}}
	state := sectorState{Boards: []sectorBoardPick{{BoardCode: "A"}, {BoardCode: "B"}}}
	visible := map[string]bool{}
	pick := func(board, code string) sectorCandidate {
		ref := "market_bar:" + code + ":2026-12-07"
		visible[ref], visible[board+"/"+ref] = true, true
		var c sectorCandidate
		if err := json.Unmarshal([]byte(`{"reason":"理由","indicators":[{"name":"收盘","value":"11"}],"entry":{"target_date":"2026-12-08","status":"待触发","condition":"确认","invalidation":"跌破"}}`), &c); err != nil {
			t.Fatal(err)
		}
		c.BoardCode, c.Code, c.Refs = board, code, []string{ref}
		return c
	}
	submit := func(wantErr string, picks ...sectorCandidate) {
		t.Helper()
		value, next, err := validateSectorStage(run, state, sectorStageRequest{Stage: "candidates", Candidates: picks}, visible)
		if wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), wantErr) || value != nil || len(next.Candidates) != len(state.Candidates) {
				t.Fatalf("expected atomic rejection %s, got %+v %v", wantErr, next, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		state = next
	}
	x, y, z := pick("A", "X"), pick("B", "Y"), pick("B", "Z")
	submit("SECTOR_CANDIDATE_LIMIT", x, y, z)
	submit("", x)
	submit("CANDIDATE_ALREADY_RECEIVED", pick("B", "X"))
	submit("SECTOR_CANDIDATE_LIMIT", y, z)
	submit("", z)
	submit("SECTOR_CANDIDATE_LIMIT", y)
	if len(state.Candidates) != 2 || state.Candidates[1].Code != "Z" {
		t.Fatalf("did not retain model's revised choice: %+v", state)
	}
	state.Candidates = append(state.Candidates, y)
	if _, _, err := validateSectorStage(run, state, sectorStageRequest{Stage: "complete"}, nil); err == nil {
		t.Fatal("completed an oversized pre-upgrade branch")
	}
}

func TestSectorEmptyCompletionRequiresReason(t *testing.T) {
	run := sectorRun{Anchor: time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)}
	state := sectorState{Boards: []sectorBoardPick{}}
	if _, _, err := validateSectorStage(run, state, sectorStageRequest{Stage: "complete"}, nil); err == nil {
		t.Fatal("empty completion missing reason accepted")
	}
	why := "没有合格候选"
	if _, next, err := validateSectorStage(run, state, sectorStageRequest{Stage: "complete", EmptyReason: &why}, nil); err != nil || !next.Completed {
		t.Fatalf("valid empty completion rejected: %v", err)
	}
}
