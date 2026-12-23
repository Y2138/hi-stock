package executor

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSectorReviewCoverage(t *testing.T) {
	states := []sectorState{{Completed: true, Candidates: []sectorCandidate{{Code: "A"}, {Code: "B"}}}, {Completed: true, Candidates: []sectorCandidate{{Code: "A"}, {Code: "C"}, {Code: "D"}}}}
	item := func(code string, rank int) sectorReviewItem {
		return sectorReviewItem{Code: code, Rank: rank, Reason: "依据", Condition: "条件", Risk: "风险"}
	}
	for _, tc := range []struct {
		name      string
		items     []sectorReviewItem
		shortfall string
		ok        bool
	}{
		{"three", []sectorReviewItem{item("D", 2), item("B", 0), item("C", 3), item("A", 1)}, "", true},
		{"none", []sectorReviewItem{item("A", 0), item("B", 0), item("C", 0), item("D", 0)}, "没有合适机会", true},
		{"duplicate", []sectorReviewItem{item("A", 1), item("B", 0), item("A", 0), item("D", 0)}, "少两只", false},
		{"outsider", []sectorReviewItem{item("A", 1), item("B", 0), item("C", 0), item("X", 0)}, "少两只", false},
		{"missing", []sectorReviewItem{item("A", 1), item("B", 2), item("C", 3)}, "", false},
		{"over", []sectorReviewItem{item("A", 1), item("B", 2), item("C", 3), item("D", 4)}, "", false},
		{"negative", []sectorReviewItem{item("A", 1), item("B", 2), item("C", 3), item("D", -1)}, "", false},
		{"gap", []sectorReviewItem{item("A", 1), item("B", 3), item("C", 0), item("D", 0)}, "不足", false},
		{"tie", []sectorReviewItem{item("A", 1), item("B", 1), item("C", 0), item("D", 0)}, "不足", false},
		{"shortfall", []sectorReviewItem{item("A", 1), item("B", 2), item("C", 0), item("D", 0)}, " ", false},
		{"missing reason", []sectorReviewItem{item("A", 1), item("B", 2), item("C", 3), {Code: "D"}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := (sectorRun{Phase: "intraday"}).validateReview(&sectorReview{Items: tc.items, Shortfall: tc.shortfall}, states); (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
	if err := validateSectorReview(nil, states, 3); err == nil {
		t.Fatal("nil accepted")
	}
}

func TestSectorReviewEmptyAndIncomplete(t *testing.T) {
	run := sectorRun{sectorFrozen: sectorFrozen{Agents: []sectorIdentity{{Branch: "a"}}}}
	if r, err := reviewSectorCandidates(t.Context(), nil, run, []sectorState{{Completed: true}}); err != nil || r.Items == nil || len(r.Items) != 0 || r.Shortfall == "" {
		t.Fatal(r, err)
	}
	for _, states := range [][]sectorState{nil, {{Completed: false}}, {{Completed: true, Candidates: []sectorCandidate{{Code: "x"}}}}} {
		if r, err := reviewSectorCandidates(t.Context(), nil, run, states); err == nil || r != nil {
			t.Fatal("missing reviewer, invalid scope or incomplete branch", r, err)
		}
	}
}

func TestSectorReviewPlanLimitsAndEvidence(t *testing.T) {
	daily := &sectorSnapshot{ResearchVersion: "entry.v1", Stocks: map[string]sectorStock{}}
	run := sectorRun{Phase: "postclose", sectorFrozen: sectorFrozen{Daily: daily}}
	states := []sectorState{{Completed: true}}
	r := &sectorReview{}
	for i, code := range []string{"A", "B", "C", "D", "E", "F"} {
		states[0].Candidates = append(states[0].Candidates, sectorCandidate{Code: code})
		daily.Stocks[code] = sectorStock{Name: "测试股", Price: 10, Streak: 2, Resistance: 12, Basis: "均线", Evidence: "观察位"}
		r.Items = append(r.Items, sectorReviewItem{Code: code, Rank: i + 1, Reason: "今日二连板", Risk: "突破失败", Condition: "放量突破", Plan: &sectorPlan{Quality: 90, EntryScore: 80, Comparison: "优于空仓", Window: "早盘", Low: 10, High: 10.2, Stop: 9}})
	}
	check := func(ok bool) {
		t.Helper()
		if err := run.validateReview(r, states); (err == nil) != ok {
			t.Fatalf("expected valid=%v: %v", ok, err)
		}
	}
	check(false) // six picks
	r.Items[5].Rank = 0
	check(true)
	r.Items[4].Rank = 0
	check(false) // four without shortfall
	r.Shortfall = "其余无明确机会"
	check(true)
	row := &r.Items[0]
	p := row.Plan
	for _, invalidate := range []func(*sectorPlan){
		func(p *sectorPlan) { p.Quality = 101 },
		func(p *sectorPlan) { p.EntryScore = 0 },
		func(p *sectorPlan) { p.Comparison = " " },
		func(p *sectorPlan) { p.Window = "仅观察" },
		func(p *sectorPlan) { p.Low, p.High = 0, 0 },
		func(p *sectorPlan) { p.High = 9.9 },
		func(p *sectorPlan) { p.High = 10.201 },
		func(p *sectorPlan) { p.Stop = 10 },
		func(p *sectorPlan) { p.Comparison = "测试股今日首板" },
	} {
		bad := *p
		invalidate(&bad)
		row.Plan = &bad
		check(false)
	}
	row.Plan = p
	row.describePlan(run.Day, daily.Stocks[row.Code])
	if !strings.Contains(row.Risk, "强压力未核") || strings.Count(row.Risk, "不可算") != 2 {
		t.Fatal(row.Risk)
	}
	check(true)
	for i := range r.Items {
		r.Items[i].Plan = nil
	}
	check(false)
	daily.ResearchVersion = ""
	check(false) // legacy still caps at three
	r.Items[3].Rank, r.Shortfall = 0, ""
	check(true)
}

func TestSectorPlanRejectsConflictingBreakout(t *testing.T) {
	if !closeTriggerOutside("站回今日收盘附近", 34.98, 34.7) || !closeTriggerOutside("收回今日收盘上方", 90.5, 90.5) || closeTriggerOutside("缩量企稳", 90.5, 89) {
		t.Fatal("relative trigger outside plan")
	}
	run := sectorRun{Phase: "postclose", sectorFrozen: sectorFrozen{Daily: &sectorSnapshot{ResearchVersion: "entry.v1", Stocks: map[string]sectorStock{"B": {Price: 14.51}}}}}
	r := sectorReview{Items: []sectorReviewItem{{Code: "A", Rank: 1, Condition: "放量过今日高点35.26", Plan: &sectorPlan{High: 35}}, {Code: "B", Rank: 2, Condition: "以回封价确认", Plan: &sectorPlan{High: 14.51}}, {Code: "C", Rank: 3, Condition: "区间内缩量止跌", Plan: &sectorPlan{High: 90}}}}
	run.screenEntryConflicts(&r)
	if r.Items[0].Rank != 0 || r.Items[1].Rank != 0 || r.Items[2].Rank != 1 || r.Shortfall == "" {
		t.Fatal(r)
	}
	if !exceedsPlan("回踩企稳；或放量过35.26", 34.63) || !exceedsPlan("突破93.39", 90.62) || exceedsPlan("10:30站回34.63，量比1.2，未收复则放弃", 34.63) {
		t.Fatal("plan upper bound")
	}
}

func TestSectorStreakConflict(t *testing.T) {
	for _, text := range []string{"首板涨停", "今日收盘为一板", "涨停，已晋级3连板", "该股今日首板"} {
		if !sectorStreakConflict(text, 2) {
			t.Error(text)
		}
	}
	for _, text := range []string{"今日两连板", "2板", "昨日首板，今日二板", "12-21:首板", "不是首板", "首板说法不实", "首板次日", "其他股票首板", "三板块共振"} {
		if sectorStreakConflict(text, 2) {
			t.Error(text)
		}
	}
	if !sectorStreakConflict("首板", 0) || sectorStreakConflict("首板", 1) {
		t.Fatal("首板必须有当日事件")
	}
}

func TestSectorReviewFrozenRoleAndIsolatedSubmission(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	if r, err := freezeSectorReviewer(ctx, s); r != nil || err == nil {
		t.Fatal(r, err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		text := string(raw)
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.Unmarshal(raw, &req) != nil || len(req.Tools) != 1 || req.Tools[0].Function.Name != sectorReviewTool {
			t.Error("unexpected tools")
		}
		for _, want := range []string{"冻结主审角色", "分支一依据", "分支二依据", "支撑失效", "强压力依据", "盘后大盘判断", "冻结板块证据", "123.45", "原条件", "惯性下杀"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, bad := range []string{"新版本提示词", "其他未选股票", "未选板块理由", "分支私有提示"} {
			if strings.Contains(text, bad) {
				t.Errorf("unexpected %s", bad)
			}
		}
		args := `{"items":[{"code":"600001.SH","rank":1,"reason":"可核实","risk":"破位","condition":"缩量"}],"shortfall":"仅有一只"}`
		switch calls.Add(1) {
		case 1, 4, 5, 6:
			args = strings.Replace(args, `"rank":1,`, "", 1)
		case 2:
			args = strings.Replace(args, "600001.SH", "600002.SH", 1)
		case 7, 8:
			for _, want := range []string{"精选 0 至 5 只", "不要求回踩", "各派交易风格", "独立日线证据", "entry_score", "跳空", "空仓"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing %s", want)
				}
			}
			if calls.Load() == 8 {
				args = strings.Replace(args, `"rank":1`, `"rank":1,"plan":{"quality":86,"entry_score":67,"comparison":"优于空仓","window":"早盘","low":119,"high":120,"stop":115}`, 1)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":%q,"arguments":%q}}]}}],"usage":{"prompt_tokens":80,"completion_tokens":20,"total_tokens":100}}`, sectorReviewTool, args)
	}))
	defer srv.Close()
	for _, q := range []string{
		`INSERT INTO job_run(id,status,attempt_count) VALUES(913,'running',2)`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + srv.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-review',1)`,
		`INSERT INTO agent(id,status,is_main) VALUES(71,'enabled',1)`,
		`INSERT INTO job_prompt_revision(id,prompt_id,revision_no,content) VALUES(73,71,1,'冻结主审角色'),(74,71,2,'新版本提示词')`,
		`INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(72,71,1,90,74,'[]'),(73,71,2,72,73,'["market"]')`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	reviewer, err := freezeSectorReviewer(ctx, s)
	if err != nil || reviewer.Branch != "sector:review" || reviewer.Agent != 71 || reviewer.Version != 73 || reviewer.Model != 72 || reviewer.VersionNo != 2 || reviewer.Prompt != "冻结主审角色" {
		t.Fatal(reviewer, err)
	}
	if _, err = s.OLTP.Exec(ctx, `INSERT INTO agent_version(id,agent_id,version_no,model_id,prompt_revision_id,tools) VALUES(74,71,3,92,74,'[]')`); err != nil {
		t.Fatal(err)
	}
	run := sectorRun{ID: 913, Attempt: 2, Replay: true, Day: "2026-12-16", Phase: "postclose", sectorFrozen: sectorFrozen{ForDate: "2026-12-17", Reviewer: reviewer, Agents: []sectorIdentity{{Branch: "one", Prompt: "分支私有提示"}, {Branch: "two"}}, Market: &sectorMarketContext{Summary: "盘后大盘判断"}, Daily: &sectorSnapshot{Stocks: map[string]sectorStock{"600001.SH": {Code: "600001.SH", Price: 123.45, Evidence: "强压力依据"}, "600002.SH": {Name: "其他未选股票"}}}}}
	c := sectorCandidate{Code: "600001.SH", BoardCode: "A", Reason: "分支一依据"}
	c.Entry.Condition = "原条件"
	c.Entry.Invalidation = "支撑失效"
	d := c
	d.Reason = "分支二依据"
	states := []sectorState{{Completed: true, Boards: []sectorBoardPick{{BoardCode: "A", Reason: "冻结板块证据"}, {BoardCode: "B", Reason: "未选板块理由"}}, Candidates: []sectorCandidate{c}}, {Completed: true, Candidates: []sectorCandidate{d}}}
	result, err := reviewSectorCandidates(ctx, s, run, states)
	if err != nil || calls.Load() != 3 || len(result.Items) != 1 || result.Items[0].Rank != 1 {
		t.Fatal(err, calls.Load(), result)
	}
	var n, writes int
	if err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM task_submission WHERE run_id=913) FROM agent_run_metric WHERE model_id=72 AND status='complete' AND run_key LIKE 'job_run:913:sector:review:turn:%:2'`).Scan(&n, &writes); err != nil || n != 3 || writes != 0 {
		t.Fatal(n, writes, err)
	}
	if out, err := reviewSectorCandidates(ctx, s, run, states); out != nil || err == nil || calls.Load() != 6 {
		t.Fatal("invalid reviews must never fall back to a shortlist", out, err, calls.Load())
	}
	run.Daily.ResearchVersion = "v1"
	run.Daily.Stocks[c.Code] = sectorStock{Price: 123.45, Deep: "独立日线证据", Streak: 2, Resistance: 135, Basis: "前高", Evidence: "强压力依据"}
	run.Review, err = reviewSectorCandidates(ctx, s, run, states)
	if err != nil || calls.Load() != 8 || run.Review == nil {
		t.Fatal(err, calls.Load(), run.Review)
	}
	row := run.Review.Items[0]
	for _, want := range []string{"收盘 123.45", "2连板", "质量 86/100", "进场推荐度 67/100", "优于空仓", "次日早盘", "119.00–120.00", "跳空", "止损 115.00", "强压力依据", "现价（收盘）1.37:1", "计划（区间上沿）3.00:1"} {
		if !strings.Contains(row.Reason+row.Condition+row.Risk, want) {
			t.Errorf("missing %s: %+v", want, row)
		}
	}
	run.ReviewHash = sha256.Sum256([]byte(marketJSONString(states)))
	if _, selected := run.checkedReview(states, 0); selected[c.Code] != 1 {
		t.Fatal(selected)
	}
	row.Plan.Stop = 120
	if _, selected := run.checkedReview(states, 0); len(selected) != 0 {
		t.Fatal("invalid plan at publication", selected)
	}
	row.Plan.Stop = 115
	states[0].Candidates[0].Reason = "回执已变更"
	if _, selected := run.checkedReview(states, 0); len(selected) != 0 {
		t.Fatal("stale review", selected)
	}
	if _, err = s.OLTP.Exec(ctx, `UPDATE llm_model SET enabled=0 WHERE id=72`); err != nil {
		t.Fatal(err)
	}
	if out, err := reviewSectorCandidates(ctx, s, run, states); out != nil || err == nil || calls.Load() != 8 {
		t.Fatal("model fallback", out, err)
	}
}
