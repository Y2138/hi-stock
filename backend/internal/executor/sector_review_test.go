package executor

import (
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
			if err := validateSectorReview(&sectorReview{Items: tc.items, Shortfall: tc.shortfall}, states); (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
	if err := validateSectorReview(nil, states); err == nil {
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
		for _, want := range []string{"冻结主审角色", "分支一依据", "分支二依据", "支撑失效", "强压力依据", "盘后大盘判断", "冻结板块证据", "123.45", "原条件"} {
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
	if _, err = s.OLTP.Exec(ctx, `UPDATE llm_model SET enabled=0 WHERE id=72`); err != nil {
		t.Fatal(err)
	}
	if out, err := reviewSectorCandidates(ctx, s, run, states); out != nil || err == nil || calls.Load() != 6 {
		t.Fatal("model fallback", out, err)
	}
}
