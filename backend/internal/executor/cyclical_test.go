package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestIndustryEvidenceAndConflict(t *testing.T) {
	if validIndustryEvent("gold", "冶金矿山设备中标") || validIndustryEvent("steel", "高炉开工率下降") || validIndustryEvent("coal", "煤矿将在下月复产") || !validIndustryEvent("wind", "风电项目已完成并网") {
		t.Fatal("industry event scope or completion mismatch")
	}
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	spec := industryTargets[0]
	a := datasource.IndustryArticle{Day: "2026-01-02", Publisher: "甲", URL: "https://example.com/a", Text: "铜精矿现货TC在上月回落，12月31日当周报-12美元/干吨"}
	now, _ := time.Parse(time.DateOnly, a.Day)
	c, ok := spec.candidate(a, spec.match.FindStringSubmatch(a.Text), now)
	if !ok || c.End != "2025-12-31" {
		t.Fatalf("wrong period: %+v", c)
	}
	items := verifyIndustryChoices([]industryCandidate{c}, []industryChoice{{1, "12"}, {2, "-12"}, {1, "-12"}, {1, "-12"}})
	if len(items) != 1 || items[0].Number != "-12" {
		t.Fatalf("unchecked amount: %+v", items)
	}
	other := c
	other.Number, other.URL, other.Publisher = "-13", "https://example.com/b", "乙"
	other.Text = strings.Replace(c.Text, "-12", "-13", 1)
	other.Body = other.Text
	_, err = persistSupplements(ctx, s, 1, 1, append(items, other), nil, []industryTarget{spec}, a.Day)
	if err == nil {
		t.Fatal("conflicting reports should be marked partial")
	}
	rows, err := readSupplement(ctx, s, spec, a.Day, time.Now())
	if err != nil || len(rows) != 1 || !rows[0].Conflict || rows[0].Value != nil {
		t.Fatalf("conflict leaked: %+v %v", rows, err)
	}
	rows, err = readSupplement(ctx, s, spec, "2026-01-01", time.Now())
	if err != nil || len(rows) > 0 {
		t.Fatal("future publication leaked into review")
	}
}

func TestIndustryReplayUsesVisibleRevision(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg := CyclicalTopicConfig{Code: "wind"}
	store := func(id int64, value float64) {
		d := datasource.IndustryDocument{Source: "风电头条周报", URL: "https://example.com", Published: "2025-01-10", Body: []byte("test")}
		d.Points = []datasource.IndustryPoint{{Topic: "wind", Indicator: "风机开标（周）", PeriodEnd: "2025-01-05", Period: "2025年第一周", Unit: "MW", Value: value}}
		if _, err := saveIndustry(ctx, s, id, datasource.IndustryBatch{Documents: []datasource.IndustryDocument{d}}, map[string]string{"wind": "风电"}); err != nil {
			t.Fatal(err)
		}
	}
	store(1, 100)
	store(2, 100)
	cutoff := time.Now()
	store(3, 120)
	check := func(day string, at time.Time, want float64) {
		t.Helper()
		got, _, err := industryReadings(ctx, s, cfg, day, at)
		if err != nil || (want == 0 && len(got) > 0) || (want != 0 && (len(got) != 1 || got[0].Value != want)) {
			t.Fatalf("read %s at %v: %+v, %v", day, at, got, err)
		}
	}
	check("2025-01-09", time.Now(), 0)
	check("2025-01-10", cutoff, 100)
	check("2025-01-10", time.Now(), 120)
	var n int
	if err = s.OLTP.Reader.QueryRowContext(ctx, "SELECT count(*) FROM industry_observation").Scan(&n); err != nil || n != 2 {
		t.Fatalf("revisions=%d err=%v", n, err)
	}
}

func TestSubmitCyclicalReportRequiresAllSymbolsAndPersists(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if err := EnsureTopicJobDefinitions(ctx, store); err != nil {
		t.Fatalf("ensure jobs: %v", err)
	}
	var jobID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM job_definition WHERE code = ?`, CyclicalWeeklyJobCode).Scan(&jobID); err != nil {
		t.Fatalf("query job_id: %v", err)
	}
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO job_run(id, job_id, target_date, status, attempt_count, created_at, analysis_at)
		VALUES (101, ?, '2026-12-28', 'running', 1, '2026-12-28T11:30:00Z', '2026-12-28T11:30:00Z')
	`, jobID); err != nil {
		t.Fatalf("insert job_run: %v", err)
	}

	configs, err := LoadCyclicalTopicConfigs(ctx, store, "livestock")
	if err != nil || len(configs) != 1 {
		t.Fatalf("load livestock config: err=%v len=%d", err, len(configs))
	}
	cfg := configs[0]
	var submitted *CyclicalReportSubmission
	tool := submitCyclicalReportTool(store, topicRun{ID: 101, Day: "2026-12-28", Attempt: 1}, topicAgentBranch{AgentID: 1, AgentVersionID: 1, ModelID: 1}, cfg, "weekly", &submitted)

	// 1. 只提交 1 只股（遗漏神农集团 605296.SH）必须被拒绝，杜绝旧版单股早退。
	incomplete := `{
		"cycle_stage": "bottoming",
		"profit_transmission_md": "猪价承压、产能去化加速",
		"weekly_delta_md": "较上周远月升水小幅走阔",
		"core_hypothesis": "亏损倒逼母猪去化，低成本龙头率先受益",
		"counter_evidence": "若二次育肥拉长供给释放，底会延后",
		"falsification_triggers": ["月度出栏均价持续跌破现金成本"],
		"value_handoff": {"recommended": true, "reason": "底部右侧窗口临近", "priority_codes": ["002714.SZ"]},
		"symbols": [{"symbol_code": "002714.SZ", "stance": "left_watch", "recommend_score": 68, "valuation_note": "PB 处于窗口低位", "cost_edge": "完全成本领先", "price_note": "40.91 震荡磨底", "entry_trigger": "缩量回踩企稳", "risk_note": "猪价二次探底"}],
		"summary_md": "生猪周期左侧筑底"
	}`
	if _, err := tool.Handler(ctx, json.RawMessage(incomplete)); err == nil || !strings.Contains(err.Error(), "605296.SH") {
		t.Fatalf("expected missing symbol rejection mentioning 605296.SH, got err=%v", err)
	}

	// 2. 补齐全部 2 只标的，提交应通过并写入 cyclical_cycle_report。
	complete := `{
		"cycle_stage": "bottoming",
		"profit_transmission_md": "猪价承压、产能去化加速，低成本养殖端熬底优势扩大",
		"weekly_delta_md": "较上周远月升水走阔，龙头抗跌",
		"core_hypothesis": "亏损倒逼母猪去化，龙头市占与盈利弹性领先",
		"counter_evidence": "若行业补栏超预期则反转延后",
		"falsification_triggers": ["月度出栏均价跌破现金成本且出栏下滑"],
		"value_handoff": {"recommended": true, "reason": "底部抗跌且低成本龙头估值合适", "priority_codes": ["002714.SZ"]},
		"symbols": [
			{"symbol_code": "002714.SZ", "stance": "left_watch", "recommend_score": 68, "valuation_note": "PB 相对低位", "cost_edge": "完全成本领先", "price_note": "40.91 筑底", "entry_trigger": "缩量企稳", "risk_note": "猪价反复"},
			{"symbol_code": "605296.SH", "stance": "hold_watch", "recommend_score": 55, "valuation_note": "估值中性", "cost_edge": "区域低成本扩张", "price_note": "箱体震荡", "entry_trigger": "放量突破", "risk_note": "扩张期现金流波动"}
		],
		"summary_md": "生猪处于左侧筑底期，建议重点跟踪牧原股份并推送价值研究复核。"
	}`
	out, err := tool.Handler(ctx, json.RawMessage(complete))
	if err != nil {
		t.Fatalf("complete submit failed: %v", err)
	}
	val, ok := llm.SubmittedValue(out)
	if !ok {
		t.Fatal("expected persistable SubmittedValue")
	}
	if _, err := val.Persist(ctx); err != nil {
		t.Fatalf("persist cyclical report: %v", err)
	}
	if submitted == nil || len(submitted.Symbols) != 2 {
		t.Fatalf("expected 2 symbols persisted, got %+v", submitted)
	}

	// 3. 验证 C4：周期线索仅注入 A 股价值派与便宜与预期派，不塞给企业质量派；且只读背景受 cutoff 约束。
	cutoff := time.Now().UTC().Add(time.Minute)
	cuesA := cyclicalValueCues(ctx, store, "2026-12-28", "A股-价值派", cutoff.Format(time.RFC3339Nano))
	if len(cuesA) == 0 || cuesA[0].Code != "002714.SZ" {
		t.Fatalf("expected 002714.SZ cue for A股-价值派, got %+v", cuesA)
	}
	cuesCheap := cyclicalValueCues(ctx, store, "2026-12-28", "价值一-便宜与预期派", cutoff.Format(time.RFC3339Nano))
	if len(cuesCheap) == 0 {
		t.Fatalf("expected cue for 价值一-便宜与预期派")
	}
	cuesQuality := cyclicalValueCues(ctx, store, "2026-12-28", "价值二-企业质量派", cutoff.Format(time.RFC3339Nano))
	if len(cuesQuality) != 0 {
		t.Fatalf("quality branch must not receive cyclical cues, got %+v", cuesQuality)
	}

	bg := cyclicalContextForValueCodes(ctx, store, []string{"002714.SZ"}, "2026-12-28", cutoff)
	if !strings.Contains(bg, "农牧生猪") || !strings.Contains(bg, "bottoming") {
		t.Fatalf("expected cyclical context for 002714.SZ, got %q", bg)
	}
	// cutoff 早于写入时间时必须不可见，严防未来数据泄漏。
	pastBg := cyclicalContextForValueCodes(ctx, store, []string{"002714.SZ"}, "2026-12-28", time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC))
	if pastBg != "" {
		t.Fatalf("expected empty context before cutoff, got %q", pastBg)
	}
}

func TestCyclicalToolsPassEvidenceHook(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if err := EnsureTopicJobDefinitions(ctx, store); err != nil {
		t.Fatalf("ensure jobs: %v", err)
	}
	var jobID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM job_definition WHERE code = ?`, CyclicalWeeklyJobCode).Scan(&jobID); err != nil {
		t.Fatalf("query job_id: %v", err)
	}
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO job_run(id, job_id, target_date, status, attempt_count, created_at, analysis_at)
		VALUES (201, ?, '2026-12-28', 'running', 1, '2026-12-28T11:30:00Z', '2026-12-28T11:30:00Z'),
		       (202, ?, '2026-12-28', 'running', 1, '2026-12-28T11:30:00Z', '2026-12-28T11:30:00Z')
	`, jobID, jobID); err != nil {
		t.Fatalf("insert job_run: %v", err)
	}

	configs, err := LoadCyclicalTopicConfigs(ctx, store, "potash")
	if err != nil || len(configs) != 1 {
		t.Fatalf("load potash config: err=%v len=%d", err, len(configs))
	}
	cfg := configs[0]
	allowedSym := func(code string) bool {
		for _, s := range cfg.Symbols {
			if strings.EqualFold(s.Code, strings.TrimSpace(code)) {
				return true
			}
		}
		return false
	}
	sampleCode := cfg.Symbols[0].Code

	cases := []struct {
		name   string
		runID  int64
		anchor time.Time
		cutoff time.Time
	}{
		{
			name:   "anchor_eq_cutoff",
			runID:  201,
			anchor: time.Date(2026, 12, 28, 11, 30, 0, 0, time.UTC),
			cutoff: time.Date(2026, 12, 28, 11, 30, 0, 0, time.UTC),
		},
		{
			name:   "cutoff_before_anchor",
			runID:  202,
			anchor: time.Date(2026, 12, 28, 11, 30, 0, 0, time.UTC),
			cutoff: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evAsOf := minMarketTime(tc.anchor, tc.cutoff)
			evAvail := tc.cutoff
			snap := CyclicalTopicSnapshot{TopicCode: cfg.Code, TradeDate: "2026-12-28", DataGaps: []string{}}
			hook := llm.EvidenceHook(store, llm.EvidenceScope{
				RunID:      tc.runID,
				BranchID:   cfg.Code,
				Attempt:    1,
				ScopeKey:   "cyclical:" + cfg.Code,
				AnchorAt:   tc.anchor,
				CutoffAt:   tc.cutoff,
				ReplayOnly: false,
			}, ToolSubmitCyclicalReport)

			calls := []struct {
				tool llm.RegisteredTool
				args string
			}{
				{getCyclicalDashboardTool(snap, "2026-12-28", evAsOf, evAvail), `{}`},
				{getCyclicalHistoryTool(store, cfg.Code, "2026-12-28", evAsOf, evAvail), `{}`},
				{getCyclicalFundamentalsTool(store, cfg.Code, "2026-12-28", evAsOf, evAvail, allowedSym), `{"code":"` + sampleCode + `"}`},
			}
			for _, c := range calls {
				if _, err := hook(ctx, c.tool, json.RawMessage(c.args)); err != nil {
					t.Fatalf("tool %s failed through EvidenceHook: %v", c.tool.Spec.Name, err)
				}
			}
		})
	}
}
