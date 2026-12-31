package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestSectorFinancialGapSummary(t *testing.T) {
	got := sectorFinancialGapSummary([]string{"002439.SZ:2025-12-31:inventory", "002439.SZ:2024-12-31:inventory", "002439.SZ:2025-09-30:UNVERIFIED_REPORT_DATE", "600271.SH:2026-09-30:NO_QUALIFIED_DATA", "OTHER"})
	if strings.Join(got, ";") != "OTHER;002439.SZ 部分报告期缺项：存货、披露日未核实;600271.SH 部分报告期缺项：无合格财报" {
		t.Fatal(got)
	}
}

func TestSectorOpinionRequiresDeliveredMemberAndCannotNominate(t *testing.T) {
	run := sectorRun{Phase: "postclose"}
	run.Boards = map[string]sectorBoard{"B": {Members: map[string]int64{"X": 1}}}
	run.Daily = &sectorSnapshot{Eligible: map[string]bool{"B": true}, Stocks: map[string]sectorStock{"X": {Code: "X", Ref: "quote-X"}}}
	state := sectorState{Boards: []sectorBoardPick{{BoardCode: "B"}}}
	why := "无合格候选"
	op := sectorOpinion{Code: "X", BoardCode: "B", Decision: "oppose", Reason: "放量未能突破", Ref: "quote-X"}
	req := sectorStageRequest{Stage: "complete", EmptyReason: &why, Opinions: []sectorOpinion{op}}
	visible := map[string]bool{"quote-X": true}
	if _, _, err := validateSectorStage(run, state, req, visible); err == nil {
		t.Fatal("missing board-specific delivery accepted")
	}
	visible["B/quote-X"] = true
	_, next, err := validateSectorStage(run, state, req, visible)
	if err != nil || !next.Completed || len(next.Opinions) != 1 || len(next.Candidates) != 0 {
		t.Fatal(next, err)
	}
	state.Candidates = []sectorCandidate{{Code: "X"}}
	if validateSectorOpinions(run, state, visible, req.Opinions) == nil {
		t.Fatal("conflicting opinion and nomination from one branch")
	}

	// Prefixed boardCode/ref is normalized cleanly; wrong ref echoes actual and expected values.
	state.Candidates = nil
	prefixed := []sectorOpinion{{Code: "X", BoardCode: "B", Decision: "oppose", Reason: "放量未能突破", Ref: "B/quote-X"}}
	if err := validateSectorOpinions(run, state, visible, prefixed); err != nil || prefixed[0].Ref != "quote-X" {
		t.Fatalf("expected prefixed ref normalized, got ref=%q err=%v", prefixed[0].Ref, err)
	}
	wrongRef := []sectorOpinion{{Code: "X", BoardCode: "B", Decision: "oppose", Reason: "放量未能突破", Ref: "wrong-ref"}}
	if err := validateSectorOpinions(run, state, visible, wrongRef); err == nil || !strings.Contains(err.Error(), "wrong-ref") || !strings.Contains(err.Error(), "quote-X") {
		t.Fatalf("expected diagnostic ref error, got %v", err)
	}

	// BOARD_MEMBERSHIP_MISMATCH names matching selected board(s).
	run.Boards["C"] = sectorBoard{Members: map[string]int64{"Y": 2}}
	state.Boards = []sectorBoardPick{{BoardCode: "B"}, {BoardCode: "C"}}
	var cand sectorCandidate
	if err := json.Unmarshal([]byte(`{"code":"Y","board_code":"B","reason":"test","evidence_refs":["quote-Y"],"indicators":[{"name":"收盘价","value":"10","unit":"元","observed_at":"2026-12-30T15:00:00+08:00","evidence_ref":"quote-Y"}],"entry":{"target_date":"2026-12-31","status":"待触发","condition":"c","invalidation":"i"}}`), &cand); err != nil {
		t.Fatal(err)
	}
	mismatchReq := sectorStageRequest{Stage: "candidates", Candidates: []sectorCandidate{cand}}
	if _, _, err := validateSectorStage(run, state, mismatchReq, visible); err == nil || !strings.Contains(err.Error(), "BOARD_MEMBERSHIP_MISMATCH") || !strings.Contains(err.Error(), "C") {
		t.Fatalf("expected BOARD_MEMBERSHIP_MISMATCH with matching board C, got %v", err)
	}
}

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
	if run.Reviewer != nil || run.Agents[0].StockLimit != 1 || run.Agents[0].BoardLimit != 1 {
		t.Fatal("new run should omit main reviewer and freeze limits")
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

func TestSectorRepairCompleteOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		fix   bool
	}{{"candidate limit", 1, true}, {"mixed complete", 2, true}, {"never valid", 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := maintenanceTestStore(t)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var payload struct {
					Tools []struct {
						Function llm.ToolSpec `json:"function"`
					} `json:"tools"`
					Choice any `json:"tool_choice"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				if n > 1 || tc.limit == 1 {
					if len(payload.Tools) != 1 || payload.Choice == nil || payload.Tools[0].Function.Name != sectorSubmit || len(payload.Tools[0].Function.Parameters["properties"].(map[string]any)) != 1 {
						t.Error("not scoped to completion")
					}
				}
				args := `{"stage":"complete","boards":[{"board_code":"A"}],"candidates":[{"code":"forged"}]}`
				if n == 2 {
					args = `{"stage":"complete","candidates":[]}`
				}
				if n == 3 && tc.fix {
					args = `{"stage":"complete"}`
				}
				fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, sectorSubmit, args)
			}))
			defer server.Close()
			for _, q := range []string{
				`INSERT INTO job_run(id,status,attempt_count) VALUES(913,'running',1)`,
				`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + server.URL + `','fixture-only',1)`,
				`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-sector',1)`,
				`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES
				(913,'workbench_sector_analysis','agent:1','sector_boards','v1',1,1,1,72,'{"boards":[{"board_code":"A"}]}'),
				(913,'workbench_sector_analysis','agent:1','sector_candidates','v1',1,1,1,72,'{"candidates":[{"board_code":"A","code":"X"}]}')`,
			} {
				if _, err := store.OLTP.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			at := time.Date(2026, 1, 5, 15, 0, 0, 0, marketTZ)
			run := sectorRun{ID: 913, Attempt: 1, Scope: "global", Policy: "none", Day: "2026-01-05", Anchor: at, Cutoff: at}
			b := sectorIdentity{Branch: "agent:1", Agent: 1, Version: 1, Model: 72, BoardLimit: 1, StockLimit: tc.limit, Tools: []string{"board", sectorSubmit}}
			issue := executeSectorBranch(ctx, store, run, b)
			s, err := loadSectorState(ctx, store, run.ID, b)
			if err != nil || s.Completed != tc.fix || (issue == "") != tc.fix || calls.Load() != 3 || len(s.Candidates) != 1 || s.Candidates[0].Code != "X" {
				t.Fatal(err, issue, s, calls.Load())
			}
		})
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
	// Unmistakable technical failure narratives (such as #419 agent:5) must be blocked.
	techReasons := []string{
		"候选提交因个股与板块归属校验不匹配被拒（本板成分展开输出已被压缩）",
		"触发 TOOL_CIRCUIT_OPEN 后熔断，无法继续验证",
		"BOARD_MEMBERSHIP_MISMATCH 导致无法提交",
	}
	for _, r := range techReasons {
		reason := r
		if _, _, err := validateSectorStage(run, state, sectorStageRequest{Stage: "complete", EmptyReason: &reason}, nil); err == nil || !strings.Contains(err.Error(), "EMPTY_COMPLETION_BLOCKED") {
			t.Fatalf("expected EMPTY_COMPLETION_BLOCKED for %q, got %v", r, err)
		}
	}
	// Legitimate market empty reasons (even mentioning tool names or NO_QUALIFIED_DATA) remain valid.
	for _, clean := range []string{
		"电池化学品板块高开低走，无缩量回踩且上方套牢盘较重；盘后消息工具返回 NO_QUALIFIED_DATA，暂无可核催化，今日不符合筹码短线介入标准，故空选。",
		"已通过 read_board_members 核对成分，并用 verify_research 确认回调幅度未达标，今日无合格候选。",
	} {
		reason := clean
		if _, next, err := validateSectorStage(run, state, sectorStageRequest{Stage: "complete", EmptyReason: &reason}, nil); err != nil || !next.Completed {
			t.Fatalf("legitimate empty reason rejected for %q: %v", clean, err)
		}
	}
}

func TestSectorRetryBranchDiscoveryAllowed(t *testing.T) {
	at := time.Date(2026, 12, 30, 15, 0, 0, 0, marketTZ)
	base := sectorRun{
		Attempt: 3, Replay: false, RetryBranch: "agent:5", Phase: "postclose", Day: "2026-12-30", Anchor: at, Cutoff: at,
		sectorFrozen: sectorFrozen{Daily: &sectorSnapshot{AsOf: at, CapturedAt: at, ResearchVersion: "entry.v2"}},
	}
	if !base.discoveryAllowed() {
		t.Fatal("expected single-branch non-replay rerun to allow discovery")
	}
	replay := base
	replay.Replay = true
	if replay.discoveryAllowed() {
		t.Fatal("expected replay run to disallow discovery")
	}
	normalRetry := base
	normalRetry.RetryBranch = ""
	if normalRetry.discoveryAllowed() {
		t.Fatal("expected attempt>1 without RetryBranch to disallow discovery")
	}
}

func TestSectorBranchGuardBlocksFakeEmpty(t *testing.T) {
	setupFixture := func(t *testing.T, handler http.HandlerFunc) (*storage.Store, sectorRun, sectorIdentity, *httptest.Server) {
		t.Helper()
		ctx := t.Context()
		store := maintenanceTestStore(t)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		for _, q := range []string{
			`INSERT INTO job_run(id,status,attempt_count,evidence_scope_key,evidence_anchor_at,evidence_cutoff_at) VALUES(914,'running',1,'global','2026-12-30T07:00:00Z','2026-12-30T07:30:00Z')`,
			`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(81,'fixture','openai-completions','` + srv.URL + `','fixture-only',1)`,
			`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(82,81,'fixture-sector',1)`,
			`INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES
			(914,'workbench_sector_analysis','agent:5','sector_boards','v1',1,5,50,82,'{"boards":[{"board_code":"B","reason":"ok","evidence_refs":["sector:B:2026-12-30"]}]}')`,
		} {
			if _, err := store.OLTP.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		anchor := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
		cutoff := time.Date(2026, 12, 30, 7, 30, 0, 0, time.UTC)
		run := sectorRun{
			ID: 914, Attempt: 1, Scope: "global", Policy: "none", Day: "2026-12-30", Anchor: anchor, Cutoff: cutoff,
			sectorFrozen: sectorFrozen{
				ForDate: "2026-12-31",
				Boards:  map[string]sectorBoard{"B": {Members: map[string]int64{"600001.SH": 1}}},
				Daily: &sectorSnapshot{
					AsOf: anchor, CapturedAt: cutoff, Eligible: map[string]bool{"B": true},
					Stocks: map[string]sectorStock{"600001.SH": {Code: "600001.SH", Name: "示例股", Price: 10, Ref: "market_bar:600001.SH:2026-12-30"}},
				},
			},
		}
		branch := sectorIdentity{Branch: "agent:5", Agent: 5, Version: 50, Model: 82, BoardLimit: 1, StockLimit: 2, Tools: []string{"board", "market", "financial", "news", sectorSubmit}}
		return store, run, branch, srv
	}

	writeToolCall := func(w http.ResponseWriter, id, name, args string) {
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, id, name, args)
	}

	// Case A: non-data-gap tool trips circuit breaker; even whitewashed empty complete is blocked.
	t.Run("circuit_breaker_blocks_empty", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			switch {
			case n <= 4:
				// Repeated malformed native query trips analyze_native (non-data-gap tool).
				writeToolCall(w, fmt.Sprintf("c%d", n), "analyze_native", `{"inputs":[],"sql":"SELECT 1","purpose":"bad"}`)
			case n == 5:
				writeToolCall(w, "c5", sectorSubmit, `{"stage":"complete","empty_reason":"verify_research 连续失败熔断，本轮不提名"}`)
			default:
				writeToolCall(w, fmt.Sprintf("c%d", n), sectorSubmit, `{"stage":"complete","empty_reason":"今日市场整体偏弱，暂无符合标准的股票"}`)
			}
		})
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if s.Completed || !strings.Contains(issue, "EMPTY_COMPLETION_BLOCKED") || calls.Load() > 6 {
			t.Fatalf("expected fake-empty completion blocked and stopped early, completed=%v calls=%d issue=%q", s.Completed, calls.Load(), issue)
		}
		var n int
		if err := store.OLTP.Reader.QueryRow(`SELECT count(*) FROM task_submission WHERE run_id=914 AND stage='sector_complete'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("expected 0 sector_complete rows, got %d err=%v", n, err)
		}
	})

	// Case B1: a single candidate rejection still allows clean empty completion;
	// 2+ technical rejections block empty completion and stop early.
	t.Run("single_candidate_reject_allows_clean_empty", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				writeToolCall(w, "c1", sectorSubmit, `{"stage":"candidates","candidates":[{"code":"600999.SH","board_code":"B","reason":"wrong board","evidence_refs":["market_bar:600999.SH:2026-12-30"],"indicators":[{"name":"收盘价","value":"10","observed_at":"2026-12-30T15:00:00+08:00","evidence_ref":"market_bar:600999.SH:2026-12-30"}],"entry":{"target_date":"2026-12-31","status":"待触发","condition":"c","invalidation":"i"}}]}`)
				return
			}
			writeToolCall(w, fmt.Sprintf("c%d", n), sectorSubmit, `{"stage":"complete","empty_reason":"今日市场整体偏弱，暂无符合标准的股票"}`)
		})
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if issue != "" || !s.Completed {
			t.Fatalf("expected clean empty allowed after single rejection, issue=%q completed=%v", issue, s.Completed)
		}
	})

	t.Run("repeated_candidate_reject_blocks_empty_and_stops_early", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			switch n {
			case 1, 2:
				writeToolCall(w, fmt.Sprintf("c%d", n), sectorSubmit, `{"stage":"candidates","candidates":[{"code":"600999.SH","board_code":"B","reason":"wrong board","evidence_refs":["market_bar:600999.SH:2026-12-30"],"indicators":[{"name":"收盘价","value":"10","observed_at":"2026-12-30T15:00:00+08:00","evidence_ref":"market_bar:600999.SH:2026-12-30"}],"entry":{"target_date":"2026-12-31","status":"待触发","condition":"c","invalidation":"i"}}]}`)
			default:
				writeToolCall(w, fmt.Sprintf("c%d", n), sectorSubmit, `{"stage":"complete","empty_reason":"今日市场整体偏弱，暂无符合标准的股票"}`)
			}
		})
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if s.Completed || !strings.Contains(issue, "EMPTY_COMPLETION_BLOCKED") || calls.Load() > 5 {
			t.Fatalf("expected repeated reject blocked & stopped early, completed=%v calls=%d issue=%q", s.Completed, calls.Load(), issue)
		}
	})

	t.Run("explicit_blocked_stage_exits_immediately", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeToolCall(w, "c1", sectorSubmit, `{"stage":"blocked","empty_reason":"隔离计算不可用，无法核实成交中枢"}`)
		})
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if s.Completed || !strings.HasPrefix(issue, "BRANCH_TECH_BLOCKED:") || calls.Load() != 1 {
			t.Fatalf("expected immediate BRANCH_TECH_BLOCKED exit, completed=%v calls=%d issue=%q", s.Completed, calls.Load(), issue)
		}
		var n int
		if err := store.OLTP.Reader.QueryRow(`SELECT count(*) FROM task_submission WHERE run_id=914 AND stage='sector_complete'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("expected 0 sector_complete rows, got %d err=%v", n, err)
		}
	})

	// Case B2: candidate fails once, then agent fixes and submits valid candidate -> succeeds!
	t.Run("candidate_reject_then_recover_succeeds", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			switch n {
			case 1:
				writeToolCall(w, "c1", "read_board_members", `{"board_code":"B"}`)
			case 2:
				writeToolCall(w, "c2", sectorSubmit, `{"stage":"candidates","candidates":[{"code":"600999.SH","board_code":"B","reason":"wrong board","evidence_refs":["market_bar:600999.SH:2026-12-30"],"indicators":[{"name":"收盘价","value":"10","observed_at":"2026-12-30T15:00:00+08:00","evidence_ref":"market_bar:600999.SH:2026-12-30"}],"entry":{"target_date":"2026-12-31","status":"待触发","condition":"c","invalidation":"i"}}]}`)
			case 3:
				writeToolCall(w, "c3", sectorSubmit, `{"stage":"candidates","candidates":[{"code":"600001.SH","board_code":"B","reason":"ok","evidence_refs":["market_bar:600001.SH:2026-12-30"],"indicators":[{"name":"收盘价","value":"10","observed_at":"2026-12-30T15:00:00+08:00","evidence_ref":"market_bar:600001.SH:2026-12-30"}],"entry":{"target_date":"2026-12-31","status":"待触发","condition":"c","invalidation":"i"}}]}`)
			case 4:
				writeToolCall(w, "c4", sectorSubmit, `{"stage":"complete"}`)
			default:
				writeToolCall(w, fmt.Sprintf("c%d", n), branchShortlistTool, `{"items":[{"code":"600001.SH","rank":1,"reason":"ok","risk":"drop","condition":"hold"}],"shortfall":"仅1只"}`)
			}
		})
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if issue != "" || !s.Completed || len(s.Candidates) != 1 || s.Candidates[0].Code != "600001.SH" {
			t.Fatalf("expected recovery success, issue=%q completed=%v cands=%+v", issue, s.Completed, s.Candidates)
		}
	})

	// Case C: optional news tool trips on NO_QUALIFIED_DATA -> clean empty completion allowed.
	t.Run("data_gap_trip_allows_clean_empty", func(t *testing.T) {
		var calls atomic.Int32
		store, run, branch, _ := setupFixture(t, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			switch {
			case n == 1:
				writeToolCall(w, "c1", "read_board_members", `{"board_code":"B"}`)
			case n <= 5:
				writeToolCall(w, fmt.Sprintf("c%d", n), "query_research_news", `{"code":"600001.SH"}`)
			default:
				writeToolCall(w, fmt.Sprintf("c%d", n), sectorSubmit, `{"stage":"complete","empty_reason":"盘后消息工具返回 NO_QUALIFIED_DATA，且板块量价分化不符合介入标准，故空选"}`)
			}
		})
		branch.Tools = append(branch.Tools, "get_news")
		issue := executeSectorBranch(t.Context(), store, run, branch)
		s, err := loadSectorState(t.Context(), store, run.ID, branch)
		if err != nil {
			t.Fatal(err)
		}
		if issue != "" || !s.Completed {
			t.Fatalf("expected clean empty completion allowed after NO_QUALIFIED_DATA trip, issue=%q completed=%v", issue, s.Completed)
		}
	})
}

func TestSectorCountersValidation(t *testing.T) {
	const quote = "quote-X"
	validRefs := []string{quote, "fundamental_snapshot:600001.SH:metric", "valuation_snapshot:600001.SH:pe", "disclosure:600001.SH:2026-12-07", "research_news:600001.SH:n1"}
	for _, c := range []sectorCandidate{{}, {Counter: []sectorCounter{}}} {
		if err := validateSectorCounters(c, quote); err != nil {
			t.Fatalf("omitted or empty counters rejected: %v", err)
		}
	}
	for _, c := range []sectorCandidate{
		{Refs: validRefs, Counter: []sectorCounter{{Text: "上涨", Ref: quote}, {Text: strings.Repeat("界", 180), Ref: validRefs[1]}, {Text: "  利好  ", Ref: validRefs[2]}}},
		{Refs: validRefs, Counter: []sectorCounter{{Text: "新闻", Ref: validRefs[3]}, {Text: "公告", Ref: validRefs[4]}}},
	} {
		c.Code = "600001.SH"
		if err := validateSectorCounters(c, quote); err != nil {
			t.Fatalf("valid counters rejected: %v", err)
		}
	}
	bad := []struct {
		name string
		c    sectorCandidate
	}{
		{"blank", sectorCandidate{Refs: validRefs, Counter: []sectorCounter{{Text: "  ", Ref: quote}}}},
		{"count", sectorCandidate{Refs: validRefs, Counter: []sectorCounter{{Text: "一", Ref: quote}, {Text: "二", Ref: quote}, {Text: "三", Ref: quote}, {Text: "四", Ref: quote}}}},
		{"duplicates trim", sectorCandidate{Refs: validRefs, Counter: []sectorCounter{{Text: " 利好 ", Ref: quote}, {Text: "利好", Ref: validRefs[1]}}}},
		{"length", sectorCandidate{Refs: validRefs, Counter: []sectorCounter{{Text: strings.Repeat("界", 181), Ref: quote}}}},
		{"length after trim", sectorCandidate{Refs: validRefs, Counter: []sectorCounter{{Text: " " + strings.Repeat("界", 181) + " ", Ref: quote}}}},
		{"unreferenced quote", sectorCandidate{Refs: validRefs[1:], Counter: []sectorCounter{{Text: "利好", Ref: quote}}}},
		{"unreferenced", sectorCandidate{Refs: []string{quote}, Counter: []sectorCounter{{Text: "利好", Ref: validRefs[1]}}}},
		{"other stock", sectorCandidate{Refs: []string{"valuation_snapshot:600002.SH:pe"}, Counter: []sectorCounter{{Text: "利好", Ref: "valuation_snapshot:600002.SH:pe"}}}},
		{"stock segment", sectorCandidate{Refs: []string{"valuation_snapshot:X:metric", "valuation_snapshot:600001.SH:metric"}, Counter: []sectorCounter{{Text: "利好", Ref: "valuation_snapshot:X:metric"}}}},
		{"unsupported type", sectorCandidate{Refs: []string{"market_bar:600001.SH:2026-12-07"}, Counter: []sectorCounter{{Text: "利好", Ref: "market_bar:600001.SH:2026-12-07"}}}},
		{"raw nonquote ref", sectorCandidate{Refs: []string{"quote-X-ref"}, Counter: []sectorCounter{{Text: "利好", Ref: "quote-X-ref"}}}},
		{"missing identifier", sectorCandidate{Refs: []string{"disclosure:600001.SH:"}, Counter: []sectorCounter{{Text: "公告", Ref: "disclosure:600001.SH:"}}}},
		{"extra segment", sectorCandidate{Refs: []string{"disclosure:600001.SH:2026-12-07:extra"}, Counter: []sectorCounter{{Text: "公告", Ref: "disclosure:600001.SH:2026-12-07:extra"}}}},
	}
	for _, tc := range bad {
		tc.c.Code = "600001.SH"
		if err := validateSectorCounters(tc.c, quote); err == nil {
			t.Errorf("%s accepted", tc.name)
		}
	}
	if err := validateSectorCounters(sectorCandidate{Refs: []string{quote}, Counter: []sectorCounter{{Text: "利好", Ref: quote}}}, "quote-600002.SH"); err == nil {
		t.Error("other stock quote accepted")
	}
}
