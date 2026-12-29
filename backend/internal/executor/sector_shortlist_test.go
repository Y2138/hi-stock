package executor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestBranchShortlistComparisonRubrics(t *testing.T) {
	trend := (sectorIdentity{Name: "趋势交易派"}).shortlistComparisonRules()
	chip := (sectorIdentity{Name: "筹码短线派"}).shortlistComparisonRules()
	relay := (sectorIdentity{Name: "A 股情绪接力派"}).shortlistComparisonRules()
	if !strings.Contains(trend, "MA20/MA60") || !strings.Contains(trend, "缩量回踩") {
		t.Fatalf("trend rubric missing expected criteria: %s", trend)
	}
	if !strings.Contains(chip, "筹码结构") || !strings.Contains(chip, "换手健康度") {
		t.Fatalf("chip rubric missing expected criteria: %s", chip)
	}
	if !strings.Contains(relay, "涨停梯队") || !strings.Contains(relay, "弱转强") {
		t.Fatalf("relay rubric missing expected criteria: %s", relay)
	}
	if trend == chip || chip == relay || trend == relay {
		t.Fatal("branch comparison rubrics must differ per style")
	}
}

func TestBranchShortlistEndToEndAndPoolAdoption(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	anchor := time.Date(2026, 12, 28, 15, 0, 0, 0, marketTZ)
	cutoff := anchor.Add(time.Hour)
	for _, stmt := range []string{
		`INSERT INTO llm_provider(id,provider_key,name,api_protocol,base_url,enabled) VALUES(1,'mock','Mock','openai-chat','http://127.0.0.1',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,name,enabled) VALUES(72,1,'mock-m','Mock M',1)`,
		`INSERT INTO job_definition(id,code,name,enabled) VALUES(1,'workbench_sector_analysis','板块',1)`,
		`INSERT INTO job_run(id,job_id,target_date,session_phase,side_effect_policy,scope_key,trigger_kind,formal,status,attempt_count,scheduled_for,analysis_at,evidence_anchor_at,evidence_cutoff_at,run_snapshot,artifacts) VALUES(501,1,'2026-12-28','postclose','full','global','cron',1,'running',1,'2026-12-28T17:30:00+08:00','2026-12-28T15:00:00+08:00','2026-12-28T15:00:00+08:00','2026-12-28T16:00:00+08:00','{}','[]')`,
		`INSERT INTO agent(id,name,status,is_main) VALUES(4,'趋势交易派','enabled',0)`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES(40,4,1,72,'["board","submit_sector_selection"]')`,
	} {
		if _, err := store.OLTP.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	codes := []string{"600001.SH", "600002.SH", "600003.SH", "600004.SH", "600005.SH"}
	stocks := map[string]sectorStock{}
	members := map[string]int64{}
	cands := make([]sectorCandidate, 0, len(codes))
	for i, code := range codes {
		members[code] = int64(i + 1)
		stocks[code] = sectorStock{
			Code: code, Name: fmt.Sprintf("测试股%d", i+1), Price: 10 + float64(i),
			Ref: "market_bar:" + code + ":2026-12-28", Resistance: 13 + float64(i), Basis: "前高", Evidence: "2026-12-10 前高",
		}
		var c sectorCandidate
		c.Code, c.BoardCode, c.Reason = code, "881101.TI", "大趋势缩量回踩初选"
		c.Refs = []string{stocks[code].Ref}
		c.Entry.Date, c.Entry.Status, c.Entry.Condition, c.Entry.Invalidation = "2026-12-29", "待触发", "回踩企稳", "跌破MA20"
		cands = append(cands, c)
	}
	branch := sectorIdentity{
		Name: "趋势交易派", Branch: "agent:4", Agent: 4, Version: 40, Model: 72, VersionNo: 1,
		Prompt: "趋势交易派角色", BoardLimit: 5, StockLimit: 5, Tools: []string{"board", sectorSubmit},
	}
	run := sectorRun{
		ID: 501, Attempt: 1, Formal: true, Day: "2026-12-28", Phase: "postclose", Policy: "full", Scope: "global", Trigger: "cron",
		Anchor: anchor, Cutoff: cutoff,
		sectorFrozen: sectorFrozen{
			ForDate: "2026-12-29",
			Agents:  []sectorIdentity{branch},
			Boards:  map[string]sectorBoard{"881101.TI": {ID: 1, Name: "半导体", Kind: "industry", Members: members}},
			Daily:   &sectorSnapshot{AsOf: anchor, CapturedAt: cutoff, ResearchVersion: "entry.v2", Stocks: stocks, Eligible: map[string]bool{"881101.TI": true}},
		},
	}
	state := sectorState{
		Boards:     []sectorBoardPick{{BoardCode: "881101.TI", Reason: "趋势回踩集中", Refs: []string{"sector:881101.TI:2026-12-28"}}},
		Candidates: cands,
	}
	// Persist initial boards + 5 candidates in task_submission so publishSectorRun reads them cleanly.
	for _, row := range []struct {
		stage   string
		payload any
	}{
		{"sector_boards", map[string]any{"stage": "boards", "boards": state.Boards}},
		{"sector_candidates", map[string]any{"stage": "candidates", "candidates": state.Candidates}},
	} {
		if _, err := store.OLTP.Exec(ctx, `INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES(?,?,?,?, 'v1',1,?,?,?,?)`,
			run.ID, sectorTask, branch.Branch, row.stage, branch.Agent, branch.Version, branch.Model, marketJSONString(row.payload)); err != nil {
			t.Fatal(err)
		}
	}

	var gotSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			gotSystem = req.Messages[0].Content
		}
		items := []sectorReviewItem{
			{Code: "600001.SH", Rank: 1, Reason: "MA20多头回踩缩量最干净", Risk: "跌破前低失效", Condition: "区间内缩量止跌企稳", Plan: &sectorPlan{Setup: "pullback", Quality: 82, EntryScore: 76, Comparison: "优于同派其余4只初选股", Window: "早盘", Low: 9.8, High: 10.1, Stop: 9.4}},
			{Code: "600003.SH", Rank: 2, Reason: "主升后首次缩量回踩支撑", Risk: "放量跌破MA20失效", Condition: "区间内缩量承接", Plan: &sectorPlan{Setup: "pullback", Quality: 78, EntryScore: 70, Comparison: "结构次于600001.SH但优于其余3只", Window: "盘中", Low: 11.7, High: 12.1, Stop: 11.2}},
			{Code: "600002.SH", Rank: 0, Reason: "回踩量能偏大未缩到位", Risk: "存在补跌风险", Condition: "仅观察缩量", Plan: &sectorPlan{Setup: "pullback", Quality: 62, EntryScore: 42, Comparison: "回踩质量弱于前两名", Window: "仅观察"}},
			{Code: "600004.SH", Rank: 0, Reason: "距前高压力空间偏窄", Risk: "盈亏比不足", Condition: "仅观察突破后回踩", Plan: &sectorPlan{Setup: "pullback", Quality: 65, EntryScore: 45, Comparison: "赔率弱于前两名", Window: "仅观察"}},
			{Code: "600005.SH", Rank: 0, Reason: "当日已大涨远离均线", Risk: "追高回撤风险", Condition: "仅观察后续缩量回踩", Plan: &sectorPlan{Setup: "pullback", Quality: 68, EntryScore: 38, Comparison: "短期已加速不追高", Window: "仅观察"}},
		}
		args := marketJSONString(sectorReview{Items: items, Shortfall: ""})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"sl1","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, branchShortlistTool, args)
	}))
	defer srv.Close()
	if _, err := store.OLTP.Exec(ctx, `UPDATE llm_provider SET base_url=? WHERE id=1`, srv.URL); err != nil {
		t.Fatal(err)
	}
	cfg, err := llm.ResolveActiveModel(ctx, store, 72)
	if err != nil {
		t.Fatal(err)
	}
	if err := runBranchShortlist(ctx, store, run, branch, &state, cfg); err != nil {
		t.Fatalf("runBranchShortlist failed: %v", err)
	}
	if !state.Completed || state.Shortlist == nil || len(state.Shortlist.Items) != 5 {
		t.Fatalf("unexpected state after shortlist: completed=%v shortlist=%+v", state.Completed, state.Shortlist)
	}
	if !strings.Contains(gotSystem, "趋势交易派 · 派内横向对比维度") {
		t.Fatalf("expected trend rubric in system prompt, got: %s", gotSystem)
	}

	// Verify reload from DB recovers shortlist cleanly.
	reloaded, err := loadSectorState(ctx, store, run.ID, branch)
	if err != nil || !reloaded.Completed || reloaded.Shortlist == nil || len(reloaded.Shortlist.Items) != 5 {
		t.Fatalf("reloaded state mismatch: %+v err=%v", reloaded, err)
	}

	// Publish formal run and verify shortlist artifacts are stored without writing to retired pool.
	report, err := publishSectorRun(ctx, store, run, map[string]string{})
	if err != nil {
		t.Fatalf("publishSectorRun failed: %v", err)
	}
	if !strings.Contains(report, "本派精选 2 只（初选 5 只）") || !strings.Contains(report, "600001.SH") || !strings.Contains(report, "600003.SH") {
		t.Fatalf("report missing shortlist summary: %s", report)
	}
	var poolCount int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM workbench_pool_entry WHERE source_run_id=?`, run.ID).Scan(&poolCount); err != nil || poolCount != 0 {
		t.Fatalf("retired pool should stay untouched, got count=%d err=%v", poolCount, err)
	}
	var headline string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT headline_json FROM analysis_run_index WHERE run_id=?`, run.ID).Scan(&headline); err != nil || !strings.Contains(headline, `"shortlist_mode":"branch"`) || !strings.Contains(headline, `"shortlisted":2`) {
		t.Fatalf("headline missing branch shortlist counts: %s err=%v", headline, err)
	}
}
