package executor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValueFilingWindow(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	at := time.Date(2026, 12, 23, 16, 0, 0, 0, marketTZ)
	w := &filingWindow{ReportPeriod: "2026-12-31", ForDate: "2027-04-30"}
	b := sectorIdentity{Agent: 2, Tools: []string{"financial"}}
	save := func(b sectorIdentity, role string) error {
		return s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			return registerValueFilings(ctx, tx, 19, b, []map[string]any{{"role": role, "code": "600001.SH", "filing": w}, {"role": "watch", "code": "600002.SH", "review_on": "2027-03-01"}}, at)
		})
	}
	if save(sectorIdentity{}, "watch") == nil || save(b, "compare") == nil {
		t.Fatal("unapproved scope")
	}
	if err := save(b, "watch"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM research_claim WHERE domain='disclosure_shadow'`).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	w.ReportPeriod = "2026-09-30"
	if _, err := w.claim("600001.SH", at); err == nil {
		t.Fatal("past report")
	}
}

func TestValueBranchMixedReceiptsAndReplay(t *testing.T) {
	ctx := t.Context()
	store := maintenanceTestStore(t)
	var calls atomic.Int32
	const conclusions = `{"stage":"conclusions","conclusions":[{"code":"600001.SH","status":"pending","role":"watch","watch_reason":"收入增长，观察下季回款","reason":"已核收入","hypothesis":"回款改善","counterexample":"应收恶化","next_check":"下季应收","evidence_refs":["fundamental_snapshot:600001.SH:71"]},{"code":"600002.SH","status":"blocked","role":"exclude","reason":"面板缺失","next_check":"年报后复核","gap":"缺年报","evidence_refs":[]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		for _, bad := range []string{"submit_sector_selection", "read_board_members", "web_fetch", "quote_price", "valuation_date", "未授权资料"} {
			if strings.Contains(string(raw), bad) {
				t.Errorf("leaked %s", bad)
			}
		}
		tool, args := valueSubmit, conclusions
		n := calls.Add(1)
		var req struct {
			Tools []struct {
				Function struct {
					Name       string
					Parameters struct{ Properties map[string]any }
				}
			}
			Choice any `json:"tool_choice"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Error(err)
		}
		field := "conclusions"
		if n == 1 {
			field = "shortlist"
		} else if n >= 5 {
			field = "summary"
		}
		if field != "conclusions" && (len(req.Tools) != 1 || req.Choice == nil) {
			t.Error("receipt stage is not forced")
		}
		for _, tool := range req.Tools {
			if tool.Function.Name == valueSubmit {
				props := tool.Function.Parameters.Properties
				if len(props) != 2 || props[field] == nil {
					t.Error("schema leaked unrelated stage", props)
				}
			}
		}
		switch n {
		case 1:
			args = `{"stage":"shortlist","shortlist":[{"code":"600001.SH","reason":"甲","comparison":"乙","gap":"年报"},{"code":"600002.SH","reason":"乙","comparison":"甲","gap":"年报"}]}`
		case 2:
			tool, args = "query_fundamentals", `{"kind":"financial_panel","codes":["600001.SH","600002.SH"]}`
		case 3:
			if !strings.Contains(string(raw), "fundamental_snapshot:600001.SH:71") || !strings.Contains(string(raw), "available_periods_by_code") {
				t.Error("missing scoped panel")
			}
			args = strings.Replace(conclusions, "fundamental_snapshot:600001.SH:71", "fundamental_snapshot:600002.SH:71", 1)
		case 4:
			if !strings.Contains(string(raw), "SUBMISSION_REJECTED") {
				t.Error("cross-company ref accepted")
			}
		case 5:
			args = `{"stage":"complete","summary":"重交","shortlist":[]}`
		case 6:
			if !strings.Contains(string(raw), "SUBMISSION_REJECTED") {
				t.Error("accepted conflicting receipt")
			}
			args = `{"stage":"complete","summary":""}`
		case 7:
			args = `{"stage":"complete","summary":" "}`
		case 8:
			args = `{"stage":"complete","summary":"甲待验证，乙受阻"}`
		default:
			t.Error("unexpected call")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":%q,"arguments":%q}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, tool, args)
	}))
	defer server.Close()
	for _, q := range []string{
		`INSERT INTO job_run(id,status,attempt_count) VALUES(913,'running',1)`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + server.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-value',1)`,
	} {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind) VALUES (1,'600001.SH','stock');INSERT INTO fundamental_snapshot(id,instrument_id,as_of_date,report_period,revenue,source,created_at,raw_summary) SELECT 71,1,'2026-01-04','2025-12-31',10,'hithink','2026-01-04 08:00:00+00',json_object('disclosure_date_basis','reported','report_date_ms',epoch_ms(TIMESTAMP '2026-01-04'))`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 5, 11, 30, 0, 0, marketTZ)
	run := sectorRun{ID: 913, Attempt: 1, Scope: "global", Policy: "none", Day: "2026-01-05", Anchor: at, Cutoff: at}
	b := sectorIdentity{Branch: "agent:1", Agent: 1, Version: 1, Model: 72, Tools: []string{"financial"}}
	discovery := map[string]any{"companies": []map[string]any{{"code": "600001.SH", "name": "甲", "quote_price": 2.0, "quote_at": at.Format(time.RFC3339), "valuation_date": "未授权资料"}, {"code": "600002.SH", "name": "乙"}}}
	run.Formal = true
	if _, err := executeValueBranch(ctx, store, run, b, "价值二-企业质量派", discovery); err == nil || calls.Load() != 0 {
		t.Fatal("unplanned formal run")
	}
	run.Trigger, run.Phase = "cron", "intraday"
	out, err := executeValueBranch(ctx, store, run, b, "价值二-企业质量派", discovery)
	if err == nil || !strings.Contains(err.Error(), "VALUE_COMPLETE_MISSING: complete") || out["status"] != "failed" || out["verified_count"] != 1 || calls.Load() != 7 {
		t.Fatal(err, out, calls.Load())
	}
	for range 2 {
		out, err := executeValueBranch(ctx, store, run, b, "价值二-企业质量派", discovery)
		if err != nil || out["verified_count"] != 1 || out["checked_count"] != 2 || out["counts"].(map[string]int)["blocked"] != 1 || calls.Load() != 8 {
			t.Fatal(err, out, calls.Load())
		}
	}
	b.Version++
	if _, err := executeValueBranch(ctx, store, run, b, "价值二-企业质量派", discovery); err == nil || calls.Load() != 8 {
		t.Fatal("version mismatch")
	}
}

func TestValueBranchRejectEmptyAndUnseen(t *testing.T) {
	s := valueBranchState{names: map[string]string{"a": "A"}, selected: map[string]bool{"a": true}}
	r := valueReceipt{Stage: "shortlist", Shortlist: make([]valuePick, 6)}
	if s.validate(&r) == nil {
		t.Fatal("accepted six")
	}
	s.Stage = "shortlist"
	r = valueReceipt{Stage: "conclusions", Conclusions: []valueFinding{{Code: "a", Role: "compare", Status: "no_opportunity", Reason: "缺数", NextCheck: "明日", Refs: []string{"fundamental_snapshot:a:42"}}}}
	if s.validate(&r) == nil {
		t.Fatal("unseen ref")
	}
	r.Conclusions[0].Refs = nil
	if s.validate(&r) == nil || s.validate(&r) != nil || r.Conclusions[0].Status != "blocked" || r.Conclusions[0].Role != "exclude" {
		t.Fatal(r)
	}
	s.visible = map[string]bool{"fundamental_snapshot:a:42": true}
	r.Conclusions[0].Gap = "财务面板无数据"
	if s.validate(&r) == nil {
		t.Fatal("ignored available period")
	}
	r.Conclusions[0].Gap = "2025年三季度财务面板无数据"
	if err := s.validate(&r); err != nil {
		t.Fatal(err)
	}
}

func TestValueFindingRole(t *testing.T) {
	s := valueBranchState{selected: map[string]bool{"a": true}, visible: map[string]bool{"fundamental_snapshot:a:1": true}}
	s.Stage = "shortlist"
	for _, tc := range []struct {
		status, role, why string
		valid             bool
	}{
		{"pending", "", "", false}, {"pending", "watch", "", false}, {"pending", "compare", "", true}, {"pending", "watch", "现金流回升", true}, {"no_opportunity", "watch", "便宜", false}, {"blocked", "compare", "", false}, {"opportunity", "exclude", "", false},
	} {
		r := valueReceipt{Stage: "conclusions", Conclusions: []valueFinding{{Code: "a", Role: tc.role, Status: tc.status, WatchReason: tc.why, Reason: "事实", Hypothesis: "回款", Counterexample: "应收", NextCheck: "下季", Gap: "缺口", Refs: []string{"fundamental_snapshot:a:1"}}}}
		if err := s.validate(&r); (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestValueReviewDate(t *testing.T) {
	s := valueBranchState{day: "2026-12-22", selected: map[string]bool{"a": true}, visible: map[string]bool{"fundamental_snapshot:a:1": true}}
	s.Stage = "shortlist"
	for date, want := range map[string]bool{"": true, "2026-12-22": false, "2026-12-21": false, "2027-02-29": false, "2027-01-08": true, "下季": false} {
		r := valueReceipt{Stage: "conclusions", Conclusions: []valueFinding{{Code: "a", Role: "watch", Status: "pending", WatchReason: "现金流改善", Reason: "事实", Hypothesis: "回款", Counterexample: "应收", NextCheck: "下季", ReviewOn: date, Refs: []string{"fundamental_snapshot:a:1"}}}}
		if err := s.validate(&r); (err == nil) != want {
			t.Errorf("%s: %v", date, err)
		}
	}
}
