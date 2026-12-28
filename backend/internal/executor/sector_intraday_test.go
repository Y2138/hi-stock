package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestSectorDiscoveryIsolation(t *testing.T) {
	run := sectorRun{Phase: "postclose"}
	run.Boards = map[string]sectorBoard{"B": {Members: map[string]int64{"X": 1, "Y": 2}}}
	run.Daily = &sectorSnapshot{ResearchVersion: "entry.v1", Eligible: map[string]bool{"B": true}, Stocks: map[string]sectorStock{
		"X": {Code: "X", Change: -1, Radar: &sectorRadar{Rank: 3}}, "Y": {Code: "Y", Change: 4},
	}}
	state := sectorState{Boards: []sectorBoardPick{{BoardCode: "B"}}}
	run.Daily.Summary = "I B 已选\nI Z 未选"
	run.Daily.TrendDiscovery = "候选 X B offset=0"
	for _, name := range []string{"筹码短线派", "趋势交易派", "A 股情绪接力派", "趋势波段派", "自定义"} {
		branch := sectorIdentity{Name: name}
		run.trendBranch = run.requiresSectorPlan() && branch.trendStyle()
		v, err := run.frozenMemberTool(&state).Handler(t.Context(), json.RawMessage(`{"board_code":"B"}`))
		if err != nil {
			t.Fatal(err)
		}
		rows := v.(llm.EvidenceResult).Payload.(map[string]any)["rows"].([]sectorStock)
		want := strings.HasPrefix(name, "趋势")
		prompt := run.memberStagePrompt(branch, state)
		if strings.Contains(prompt, "未选") || !strings.Contains(prompt, "I B 已选") || strings.Contains(prompt, "候选 X B") != want {
			t.Fatal(prompt)
		}
		if (rows[0].Code == "X") != want || strings.Contains(marketJSONString(rows), `"radar"`) != want || strings.Contains(branch.nextSessionResearch(), "可从个股反查行业与同行") != want {
			t.Fatalf("%s 错误应用趋势筛选", name)
		}
	}
}

func TestSectorIntradayFreezeAndProjection(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, query := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT CAST('2026-12-12' AS DATE)-CAST(i AS INT),true,'2026-01-01' FROM range(1,9) AS t(i)`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(10,'X','测试股','stock')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,high,low,close,fetched_at,channel,adjustment) SELECT 10,'day',trade_date,trade_date::TIMESTAMP AT TIME ZONE 'UTC',CASE WHEN trade_date='2026-12-08' THEN 13 ELSE 11 END,9,10,'2026-12-11T09:00:00Z','hithink','forward' FROM market_trading_day`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,high,close,fetched_at) VALUES(10,'day','2026-12-14',999,998,'2026-12-14T05:00:00Z')`,
	} {
		if _, err := store.OLAP.DB.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 14, 14, 7, 0, 0, marketTZ)
	day := at.Format(time.DateOnly)
	run := sectorRun{ID: 1, Day: day, Phase: "intraday", Scope: "global", Attempt: 1}
	run.ForDate = day
	run.Boards = map[string]sectorBoard{"A": {Kind: "industry", Name: "行业", Members: map[string]int64{"X": 10, "Y": 11}}, "B": {Kind: "concept"}, "C": {Kind: "concept"}}
	prev := 100.0
	bar := func(price float64) datasource.BarRecord {
		return datasource.BarRecord{BarDate: day, BarTime: at.Format(time.RFC3339), Close: price, PrevClose: &prev}
	}
	x := bar(11)
	previous := 10.0
	x.PrevClose = &previous
	y := bar(99)
	y.BarTime = at.Add(-5 * time.Minute).Format(time.RFC3339)
	q := &intradayQuotes{AsOf: at, CapturedAt: at.Add(time.Second), Indices: map[string]datasource.BarRecord{"000300.SH": bar(101)}, Boards: map[string]datasource.BarRecord{"A": bar(103), "B": bar(104)}, Stocks: map[string]datasource.BarRecord{"X": x, "Y": y}}
	for _, now := range []time.Time{at.Add(-time.Minute), at.Add(4 * time.Minute), at.AddDate(0, 0, 1)} {
		if err := run.bindSectorQuotes(q, now); err == nil {
			t.Fatal("accepted future, expired or cross-day quote")
		}
	}
	if err := run.bindSectorQuotes(q, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := run.freezeSectorQuotes(ctx, store, q); err != nil {
		t.Fatal(err)
	}
	visible := map[string]bool{}
	prompt := run.summaryPrompt(visible)
	if !strings.Contains(prompt, "I A 行业 3.00 2.00 - 1/1/2") || !strings.Contains(prompt, "×缺有效成分") || !strings.Contains(prompt, "×缺实时涨跌") || len(visible) != 1 || !visible["sector:A:"+day] {
		t.Fatalf("invalid summary: %s", prompt)
	}
	stock := run.Live.Stocks["X"]
	if stock.Resistance != 13 || stock.Basis != "前高" || !strings.Contains(stock.Evidence, "2026-12-08") || stock.Price != 11 || stock.Change != 10 || len(run.Live.Stocks) != 1 {
		t.Fatalf("unexpected frozen stocks %+v", run.Live.Stocks)
	}
	t.Run("mismatched previous close keeps candidate without target", func(t *testing.T) {
		check := run
		check.Gaps = nil
		check.Live = &sectorSnapshot{AsOf: run.Anchor, CapturedAt: q.CapturedAt, Stocks: map[string]sectorStock{}}
		copyQ := *q
		copyQ.Stocks = map[string]datasource.BarRecord{"X": bar(11)}
		if err := check.freezeSectorQuotes(ctx, store, &copyQ); err != nil {
			t.Fatal(err)
		}
		if check.Live.Stocks["X"].Resistance != 0 || !strings.Contains(strings.Join(check.Gaps, ""), "0/1") {
			t.Fatalf("unverified high or missing warning: %v", check.Gaps)
		}
	})
	state := sectorState{}
	tool := run.frozenMemberTool(&state)
	args := json.RawMessage(`{"board_code":"A"}`)
	if _, err := tool.Handler(ctx, args); err == nil {
		t.Fatal("unselected members exposed")
	}
	req := sectorStageRequest{Stage: "boards", Boards: []sectorBoardPick{{BoardCode: "A", Reason: "领先", Refs: []string{"sector:A:" + day}}}}
	_, state, err = validateSectorStage(run, state, req, visible)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"sector_runtime": run.sectorFrozen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES(1,'workbench_sector_analysis')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,session_phase,scope_key,evidence_scope_key,evidence_anchor_at,evidence_cutoff_at,evidence_replay_only,run_snapshot) VALUES(1,1,?,'manual','running',2,'intraday','global','global',?,?,1,?)`, day, run.Anchor.Format(time.RFC3339), run.Cutoff.Format(time.RFC3339), string(raw)); err != nil {
		t.Fatal(err)
	}
	delete(q.Stocks, "X")
	replay, err := loadSectorRun(ctx, store, 1)
	if err != nil || !replay.Replay || replay.Live.Summary != run.Live.Summary {
		t.Fatalf("frozen replay: %v", err)
	}
	hook := llm.EvidenceHook(store, llm.EvidenceScope{RunID: 1, BranchID: "agent:7", Attempt: 2, ScopeKey: "global", AnchorAt: run.Anchor, CutoffAt: run.Cutoff, ReplayOnly: true}, sectorSubmit)
	out, err := hook(ctx, replay.frozenMemberTool(&state), args)
	if err != nil || !strings.Contains(string(out.(json.RawMessage)), `"price":11`) {
		t.Fatalf("unread frozen member on retry: %v %s", err, out)
	}
	ref := stock.Ref
	visible[ref], visible["A/"+ref] = true, true
	var c sectorCandidate
	if err := json.Unmarshal([]byte(`{"code":"X","board_code":"A","reason":"相对强势","indicators":[{"name":"最新价","value":"11"}],"entry":{"target_date":"2026-12-14","status":"待触发","condition":"确认","invalidation":"跌破","stop_price":10,"target_price":13,"target_basis":"前高"}}`), &c); err != nil {
		t.Fatal(err)
	}
	c.Refs = []string{ref}
	req = sectorStageRequest{Stage: "candidates", Candidates: []sectorCandidate{c}}
	if _, _, err := validateSectorStage(run, state, req, visible); err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{10, 14} {
		*c.Entry.Target = v
		if _, next, err := validateSectorStage(run, state, req, visible); err != nil || *next.Candidates[0].Entry.Target != 13 || *next.Candidates[0].Entry.RiskReward != 2 {
			t.Fatal("did not replace unsupported target with frozen resistance", err)
		}
	}
	*c.Entry.Target = 13
	*c.Entry.Stop = 11
	if _, next, err := validateSectorStage(run, state, req, visible); err != nil || next.Candidates[0].Entry.Stop != nil || next.Candidates[0].Entry.RiskReward != nil {
		t.Fatal("invalid stop should omit ratio without blocking", err)
	}
	*c.Entry.Stop = 10
	c.Indicators[0].Value = "10"
	if _, _, err := validateSectorStage(run, state, req, visible); err == nil {
		t.Fatal("accepted previous close as live price")
	}
}
