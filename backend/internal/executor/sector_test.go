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
		`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,analysis_at,session_phase,scope_key,formal,side_effect_policy) VALUES(1,1,'2026-12-07','manual','running',1,'2026-12-07T09:00:00Z','postclose','global',0,'none')`,
		`INSERT INTO agent(id,status) VALUES(7,'enabled')`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES(70,7,1,9,'["board","submit_sector_selection"]')`,
		`INSERT INTO market_instrument(id,code,name) VALUES(23,'BOARD','板块')`,
		`INSERT INTO market_board(instrument_id,board_type,active) VALUES(23,'industry',1)`,
	} {
		if _, err = store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2026-12-08',true)`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(23,'BOARD','板块','board'),(24,'600001.SH','成员','stock')`,
		`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,created_at) VALUES(23,24,'2026-12-01','2026-12-01T06:00:00Z')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,close,prev_close,fetched_at) VALUES(23,'day','2026-12-07',11,10,'2026-12-07T08:00:00Z'),(23,'day','2026-12-07',999,10,'2026-12-07T10:00:00Z'),(24,'day','2026-12-07',11,10,'2026-12-07T08:00:00Z')`,
	} {
		if _, err = store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run, err := loadSectorRun(ctx, store, 1)
	if err != nil {
		t.Fatal(err)
	}
	if run.ForDate != "2026-12-08" || run.Boards["BOARD"].Members["600001.SH"] != 24 || len(run.Agents) != 2 {
		t.Fatalf("bad frozen scope: %+v", run)
	}
	tools := sectorReadTools(store, run)
	scope := llm.EvidenceScope{RunID: 1, BranchID: "agent:7", Attempt: 1, ScopeKey: run.Scope, AnchorAt: run.Anchor, CutoffAt: run.Cutoff}
	hook := llm.EvidenceHook(store, scope, sectorSubmit)
	first, err := hook(ctx, tools[0], json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if raw := string(first.(json.RawMessage)); !strings.Contains(raw, `"close":11`) || strings.Contains(raw, `999`) {
		t.Fatalf("cutoff leak: %s", raw)
	}
	if _, err = hook(ctx, tools[1], json.RawMessage(`{"board_code":"BOARD"}`)); err != nil {
		t.Fatal(err)
	}
	visible := map[string]bool{}
	state := sectorState{}
	submit := sectorSubmissionTool(store, run, run.Agents[0], &state, visible)
	boards := json.RawMessage(`{"stage":"boards","boards":[{"board_code":"BOARD","reason":"理由","evidence_refs":["sector:BOARD:2026-12-07"]}]}`)
	if _, err = hook(ctx, submit, boards); err == nil {
		t.Fatal("accepted unseen evidence")
	}
	visible["sector:BOARD:2026-12-07"] = true
	if _, err = hook(ctx, submit, boards); err != nil {
		t.Fatal(err)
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
	if err := store.OLTP.Reader.QueryRow(`SELECT branches_json FROM sector_analysis_result WHERE run_id=1`).Scan(&raw); err != nil {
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
	replay, err := loadSectorRun(ctx, store, 1)
	if err != nil || !replay.Replay || len(replay.Agents) != 2 {
		t.Fatalf("re-froze replay: %+v %v", replay, err)
	}
	scope.Attempt = 2
	scope.ReplayOnly = true
	hook = llm.EvidenceHook(store, scope, sectorSubmit)
	again, err := hook(ctx, tools[0], json.RawMessage(`{}`))
	if err != nil || string(again.(json.RawMessage)) != string(first.(json.RawMessage)) {
		t.Fatalf("evidence replay differs: %v", err)
	}
	if _, err = hook(ctx, tools[0], json.RawMessage(`{"offset":1}`)); err == nil || err.Error() != "EVIDENCE_NOT_FOUND" {
		t.Fatalf("unexpected first read on replay: %v", err)
	}
	if errCode := executeSectorBranch(ctx, store, replay, replay.Agents[0]); errCode != "" {
		t.Fatalf("completed replay called model: %s", errCode)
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
