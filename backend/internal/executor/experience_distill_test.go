package executor

import (
	"context"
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

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// distillFixture is one end-to-end scenario: a registered run, real bars and a
// scripted model that proposes all four action types then completes.
type distillFixture struct {
	store      *storage.Store
	exec       func(query string, args ...any)
	execOLAP   func(query string, args ...any)
	secret     string
	proposals  atomic.Int32
	completed  atomic.Bool
	sawToolRef atomic.Bool
	turns      atomic.Int32
}

func newDistillFixture(t *testing.T, viewpoint string) *distillFixture {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &distillFixture{store: store, secret: "fixture-only-distill-key"}
	f.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	f.execOLAP = func(query string, args ...any) {
		t.Helper()
		if _, err := store.OLAP.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// Market facts: an index, the fed symbol, a trading calendar and limit events.
	for _, q := range []string{
		`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2026-12-07',true),('2026-12-08',true)`,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(1,'000001.SH','上证指数','index'),(2,'600519.SH','贵州茅台','stock')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,prev_close,volume,fetched_at)
		 VALUES (1,'day','2026-12-07','2026-12-07 07:00:00+00',3000,3025,2990,3010,3005,320000000,'2026-12-07 08:00:00+00'),
		        (1,'day','2026-12-08','2026-12-08 07:00:00+00',3010,3030,3000,3022,3010,280000000,'2026-12-08 08:00:00+00'),
		        (2,'day','2026-12-07','2026-12-07 07:00:00+00',1500,1520,1495,1510,1502,30000,'2026-12-07 08:00:00+00'),
		        (2,'day','2026-12-08','2026-12-08 07:00:00+00',1512,1540,1508,1538,1510,42000,'2026-12-08 08:00:00+00')`,
		`INSERT INTO market_limit_event(trade_date,event_type,instrument_id,streak_count,industry_name,fetched_at)
		 VALUES ('2026-12-08','up',2,3,'白酒','2026-12-08 08:00:00+00')`,
		`INSERT INTO market_limit_event(trade_date,event_type,instrument_id,streak_count,industry_name,fetched_at)
		 VALUES ('2026-12-08','down',1,1,'银行','2026-12-08 08:00:00+00')`,
	} {
		f.execOLAP(q)
	}
	// An existing active experience so merge/conflict/verify have a real target.
	f.exec(`INSERT INTO agent_memory_artifact(id,title,summary,content,invalidation,status,applies_to,created_at)
		VALUES (5,'缩量反弹不加仓','缩量反弹不跟随','缩量反弹不跟随趋势','成交额放大到 1.2 万亿','active','{"kind":"market"}','2026-11-01T00:00:00Z')`)

	model := httptest.NewServer(http.HandlerFunc(f.serveModel))
	t.Cleanup(model.Close)
	f.exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(10,'fixture','openai-completions',?,?,1)`, model.URL, f.secret)
	f.exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(10,10,'model-distill',1)`)
	f.exec(`INSERT INTO agent(id,name,status,is_main) VALUES(9201,'Main','enabled',1)`)
	f.exec(`INSERT INTO agent_version(id,agent_id,version_no,model_id,tools) VALUES(9201,9201,1,10,'["market"]')`)
	seed := ExperienceDistillSeed()
	if err := EnsureJobDefinitions(ctx, store, seed); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,analysis_at,evidence_cutoff_at,scope_key,run_snapshot)
		SELECT 1,id,'2026-12-08','manual','running',1,'2026-12-08T06:00:00Z','2026-12-08T15:00:00+08:00','global',?
		  FROM job_definition WHERE code=?`,
		fmt.Sprintf(`{"target_date":"2026-12-08","source_label":"博主-复盘","domain":"market","symbols":["600519.SH"],"viewpoint":%q}`, viewpoint),
		experienceDistillTask)
	return f
}

// serveModel replays a fixed tool script: read bars, search experiences, file
// one proposal of each action, then complete.
func (f *distillFixture) serveModel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		Messages []rawMessage
		Tools    []struct {
			Function struct{ Name string }
		}
	}
	rawAll, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(rawAll, &body); err != nil {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(400)
		io.WriteString(w, "decode: "+err.Error())
		return
	}
	_ = ctx
	if r.Header.Get("Authorization") != "Bearer "+f.secret {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(401)
		io.WriteString(w, "auth")
		return
	}
	if len(body.Messages) == 0 {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(400)
		io.WriteString(w, "empty messages")
		return
	}

	toolNames := make([]string, 0, len(body.Tools))
	for _, tool := range body.Tools {
		toolNames = append(toolNames, tool.Function.Name)
	}
	for _, want := range []string{
		"search_experiences", "propose_experience_create", "propose_experience_merge",
		"propose_experience_conflict", "propose_experience_verify", "complete_experience_distill",
		"read_index_daily_bars", "read_symbol_technicals", "read_limit_structure", "read_market_breadth",
	} {
		if !stringInSlice(toolNames, want) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(400)
			io.WriteString(w, "missing tool "+want)
			return
		}
	}
	// Count tool results already returned: the last message carries text when
	// the previous turn was a tool result turn.
	turn := 0
	for _, message := range body.Messages {
		if message.Role == "tool" || message.Role == "user" {
			turn++
		}
	}
	lastIdx := len(body.Messages) - 1
	if lastIdx < 0 {
		w.WriteHeader(400)
		io.WriteString(w, "empty messages")
		return
	}
	last := body.Messages[lastIdx]
	if last.Role == "tool" || (last.Role == "user" && turn > 1) {
		if strings.Contains(last.Content, `"close"`) {
			f.sawToolRef.Store(true)
		}
	}
	// Every replay turn is a scripted tool call; the model-side tool set must
	// stay on the scripts the fixture knows.
	if f.completed.Load() || f.proposals.Load() > 4 || f.turns.Load() > 15 {
		// A runaway script is a fixture bug: answer in text so the loop ends and
		// the missing-proposal assertion reports the real step count.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"script exhausted at step %d"}}]}`, f.turns.Load())
		return
	}
	// Script the provider by the run's progress instead of a mutable counter:
	// the assistant turns already on the wire tell which step comes next.
	// The script follows the wire: one assistant turn per scripted step, and the
	// proposal count only tells the verification turn where it is.
	step := 0
	for _, message := range body.Messages {
		if message.Role == "assistant" {
			step++
		}
	}

	f.turns.Add(1)

	// The arguments must stay a JSON string, so each part is encoded
	// separately and then assembled: a %q into the braces would escape them.
	call := func(id, name, args string) {
		idJSON, _ := json.Marshal(id)
		nameJSON, _ := json.Marshal(name)
		argsJSON, _ := json.Marshal(args)
		out := fmt.Sprintf(`{"choices":[{"message":{"content":"","tool_calls":[{"id":%s,"type":"function","function":{"name":%s,"arguments":%s}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`,
			idJSON, nameJSON, argsJSON)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, out)
	}
	switch step {
	case 0:
		call("call_bars", "read_index_daily_bars", `{"codes":["000001.SH"],"days":5}`)
	case 1:
		call("call_sym", "read_symbol_technicals", `{"codes":["600519.SH"],"days":5}`)
	case 2:
		call("call_limit", "read_limit_structure", `{}`)
	case 3:
		call("call_breadth", "read_market_breadth", `{}`)
	case 4:
		call("call_search", "search_experiences", `{"domain":"market","query":"缩量反弹"}`)
	case 5:
		f.proposals.Add(1)
		call("call_create", "propose_experience_create", `{"domain":"market","title":"高位放量拉升不追","summary":"指数阳线放量但涨幅收窄时不追高",
			"content":"触发条件：指数放量阳线但涨幅收窄。判断：分歧换手。动作：当日不追高，等回踩 MA5。观察位：MA5 与 3020 前高。",
			"invalidation":"成交额连续两日放大且指数创新高","tags":["量能","分歧"],"rationale":"12-08 指数收 3022，量能 2.8 亿较前日下降，观点中的追高指引不成立",
			"evidence_refs":["bar:000001.SH:day:2026-12-08"]}`)
	case 6:
		f.proposals.Add(1)
		call("call_merge", "propose_experience_merge", `{"target_memory_id":5,"title":"缩量反弹不加仓（补充）","summary":"叠加分歧量能判断",
			"content":"缩量反弹不跟随趋势，且放量阳线涨幅收窄也不追。","invalidation":"成交额放大到 1.2 万亿以上","tags":["量能"],
			"rationale":"本次盘面与 EXP#5 同类，属补充","evidence_refs":["bar:000001.SH:day:2026-12-07"]}`)
	case 7:
		f.proposals.Add(1)
		call("call_conflict", "propose_experience_conflict", `{"target_memory_id":5,"title":"缩量反弹也可参与的条件化版本","summary":"与 EXP#5 对立的条件分支",
			"content":"当白酒板块连板高度≥3 且指数守住 MA20 时，缩量反弹可轻仓参与。","invalidation":"连板高度回落至 1",
			"rationale":"EXP#5 主张缩量反弹不做趋势跟随，本次 600519.SH 涨停 3 连板并带动指数守住 MA20，二者在情绪主线明确时分歧",
			"evidence_refs":["structure:limit_up:2026-12-08"]}`)
	case 8:
		f.proposals.Add(1)
		call("call_verify", "propose_experience_verify", `{"target_memory_id":5,"verdict":"confirmed",
			"rationale":"12-08 指数缩量收 3022 而未放量突破，EXP#5 的缩量反弹不跟随被证实","evidence_refs":["bar:000001.SH:day:2026-12-08"]}`)
	default:
		f.completed.Store(true)
		call("call_done", "complete_experience_distill", `{"summary":"观点中仅「缩量不追」被 12-08 指数缩量收 3022 证实；「追高」指引被证伪并剔除。"}`)
	}
}

func stringInSlice(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestExperienceDistillEndToEndProposals(t *testing.T) {
	const viewpoint = "今天指数缩量收阳，白酒主线接力，明天可以继续追高做多。"
	f := newDistillFixture(t, viewpoint)
	ctx := t.Context()
	md, err := ExperienceDistill(f.store)(ctx, 1, map[string]any{"target_date": "2026-12-08"})
	if err != nil {
		t.Fatalf("distill: %v\n%s", err, md)
	}
	if !f.completed.Load() || f.proposals.Load() != 4 {
		t.Fatalf("model script incomplete: proposals=%d completed=%v", f.proposals.Load(), f.completed.Load())
	}
	if !f.sawToolRef.Load() {
		t.Fatal("the market tool results never reached the model")
	}
	// Report content: counts, proposal ids, core attribution and the审核 note.
	for _, want := range []string{"经验提炼完成", "新增 1", "合并 1", "冲突 1", "验证 1", "核心归因", "待审核", "博主-复盘"} {
		if !strings.Contains(md, want) {
			t.Fatalf("report missing %q:\n%s", want, md)
		}
	}
	rows := readProposals(t, f.store)
	if len(rows) != 4 {
		t.Fatalf("proposals = %d", len(rows))
	}
	wantActions := []string{"create", "merge", "conflict", "verify"}
	for i, action := range wantActions {
		row := rows[i]
		if row.Action != action || row.Status != "pending" || row.SourceType != "distill" {
			t.Fatalf("proposal %d = %+v", i, row)
		}
		if row.RunID != 1 || row.TargetDate != "2026-12-08" || row.SourceLabel != "博主-复盘" {
			t.Fatalf("proposal %d provenance = %+v", i, row)
		}
		if row.Rationale == "" || len(row.Evidence) == 0 {
			t.Fatalf("proposal %d missing rationale/evidence: %+v", i, row)
		}
	}
	if rows[0].Title != "高位放量拉升不追" || rows[0].Content == "" || rows[0].Invalidation == "" {
		t.Fatalf("create fields = %+v", rows[0])
	}
	if string(rows[0].Tags) != `["量能","分歧"]` || rows[0].Evidence[0] != "bar:000001.SH:day:2026-12-08" {
		t.Fatalf("create tags/evidence = %s / %v", rows[0].Tags, rows[0].Evidence)
	}
	for _, row := range rows[1:3] {
		if row.TargetMemoryID.Int64 != 5 {
			t.Fatalf("%s target = %+v", row.Action, row.TargetMemoryID)
		}
	}
	if rows[3].Verdict != "confirmed" || !rows[3].TargetMemoryID.Valid {
		t.Fatalf("verify row = %+v", rows[3])
	}
	// The approved library must be untouched: proposals only.
	var active int
	if err := f.store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM agent_memory_artifact WHERE status='active'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("active experiences = %d, %v", active, err)
	}
	// The run report lands in job_run.result_md through the scheduler, so the
	// handler output is the source of truth; no model-call slot may leak.
	var slots int
	if err := f.store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM model_call_slot`).Scan(&slots); err != nil || slots != 0 {
		t.Fatalf("model slots leaked: %d, %v", slots, err)
	}
}

func TestExperienceDistillRejectsUnknownTarget(t *testing.T) {
	f := newDistillFixture(t, "缩量反弹，明日观望。")
	ctx := t.Context()
	usage := &distillUsage{}
	_, feed, err := loadDistillRun(ctx, f.store, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if feed.SourceLabel != "博主-复盘" || feed.TargetDate != "2026-12-08" || len(feed.Symbols) != 1 || feed.Symbols[0] != "600519.SH" {
		t.Fatalf("feed = %+v", feed)
	}
	run := distillRun{id: 1, day: feed.TargetDate, cutoff: distillDayEnd(feed.TargetDate), attempt: 1, scope: "global", symbols: feed.Symbols}
	tools := distillTools(f.store, run, feed, usage)
	handler := func(name string) func(string) (any, error) {
		for _, tool := range tools {
			if tool.Spec.Name != name {
				continue
			}
			return func(args string) (any, error) {
				return tool.Handler(ctx, json.RawMessage(args))
			}
		}
		t.Fatalf("tool %s not registered", name)
		return nil
	}
	// merge/conflict must refuse a memory id that does not exist.
	for _, name := range []string{"propose_experience_merge", "propose_experience_conflict"} {
		if _, err := handler(name)(`{"target_memory_id":999,"title":"t","summary":"s","content":"c","invalidation":"i","rationale":"r"}`); err == nil {
			t.Fatalf("%s accepted an unknown target", name)
		}
	}
	if _, err := handler("propose_experience_verify")(`{"target_memory_id":5,"verdict":"maybe","rationale":"r"}`); err == nil {
		t.Fatal("verify accepted an invalid verdict")
	}
	// Missing rationale is refused: every proposal must be attributable.
	if _, err := handler("propose_experience_create")(`{"title":"t","summary":"s","content":"c","invalidation":"i"}`); err == nil {
		t.Fatal("create accepted a proposal without rationale")
	}
	// Missing content is refused too.
	if _, err := handler("propose_experience_merge")(`{"target_memory_id":5,"title":"t","summary":"s","content":"","rationale":"r"}`); err == nil {
		t.Fatal("merge accepted a proposal without content")
	}
	var count int
	if err := f.store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM experience_proposal`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rejected proposals were written: %d, %v", count, err)
	}
	out, err := handler("complete_experience_distill")(`{"summary":"没有可靠数据，不提案。"}`)
	if err != nil {
		t.Fatal(err)
	}
	if view, _ := out.(map[string]any); view["proposals_count"] != 0 || view["completed"] != true {
		t.Fatalf("completion = %v", out)
	}
}

func TestExperienceDistillProposalCapAndSafety(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	ctx := t.Context()
	usage := &distillUsage{}
	_, feed, err := loadDistillRun(ctx, f.store, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := distillRun{id: 1, day: feed.TargetDate, cutoff: distillDayEnd(feed.TargetDate), attempt: 1, scope: "global"}
	body := `{"title":"标题","summary":"摘要","content":"正文","invalidation":"失效","rationale":"归因"}`
	// A proposal carrying a secret must be written without the secret text.
	if _, err := storeDistillProposal(f.store, run, feed, usage, "create", map[string]any{
		"title": "带密钥的标题", "summary": "摘要", "content": "正文", "invalidation": "失效",
		"rationale": "归因 sk-abcdefghijklmnopqrstuvwx",
	}, 0, ""); err != nil {
		t.Fatal(err)
	}
	rows := readProposals(t, f.store)
	var rationale string
	if err := f.store.OLTP.Reader.QueryRowContext(ctx, `SELECT rationale FROM experience_proposal WHERE id=?`, rows[0].ID).Scan(&rationale); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rationale, "sk-") {
		t.Fatalf("secret persisted: %q", rationale)
	}
	// Fill the remaining capacity, then the cap must refuse further proposals.
	distinct := []string{
		"放量突破前高回踩均线低吸",
		"缩量连阴地量十字星企稳",
		"北向资金连续净流入权重护盘",
		"涨停封板率骤降高位分歧兑现",
		"板块轮动加速主线退潮控仓",
		"跌停家数收敛情绪冰点试错",
		"尾盘抢筹次日高开承接观察",
		"季报业绩预增机构抱团趋势",
		"外资流出权重补跌防御避险",
		"新股破发情绪低迷等待冰点",
		"券商异动冲高回落谨慎追涨",
		"煤炭电力高股息震荡托底",
	}
	for i := usage.total(); i < distillProposalsMax; i++ {
		text := distinct[i%len(distinct)]
		if _, err := storeDistillProposal(f.store, run, feed, usage, "create", map[string]any{
			"title": text, "summary": text, "content": text, "invalidation": "", "rationale": "归因",
		}, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	_ = body
	if _, err := storeDistillProposal(f.store, run, feed, usage, "create", map[string]any{
		"title": "超限", "summary": "摘要", "content": "正文", "invalidation": "失效", "rationale": "归因",
	}, 0, ""); err == nil {
		t.Fatal("proposal cap was not enforced")
	}
}

func TestDistillToolsContract(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	ctx := t.Context()
	_, feed, err := loadDistillRun(ctx, f.store, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := distillRun{id: 1, day: feed.TargetDate, cutoff: distillDayEnd(feed.TargetDate), attempt: 1, scope: "global", symbols: []string{"600519.SH"}}
	tools := distillTools(f.store, run, feed, &distillUsage{})
	byName := map[string]llm.RegisteredTool{}
	for _, tool := range tools {
		if tool.Spec.Name == "" || tool.Version == "" || tool.Handler == nil {
			t.Fatalf("invalid tool registration: %+v", tool.Spec.Name)
		}
		if _, dup := byName[tool.Spec.Name]; dup {
			t.Fatalf("duplicate tool: %s", tool.Spec.Name)
		}
		byName[tool.Spec.Name] = tool
	}
	for _, actionName := range []string{
		"search_experiences",
		"read_symbol_technicals",
		"read_limit_structure",
		"read_index_intraday",
		"read_sector_digest",
		"propose_experience_create",
		"propose_experience_merge",
		"propose_experience_conflict",
		"propose_experience_verify",
	} {
		tool, ok := byName[actionName]
		if !ok {
			t.Fatalf("missing expected distill tool %q", actionName)
		}
		if tool.Kind != llm.ToolKindAction {
			t.Fatalf("tool %q must have Kind=ToolKindAction to avoid EVIDENCE_PROVENANCE_REQUIRED, got %q", actionName, tool.Kind)
		}
	}
	if byName["complete_experience_distill"].Kind != llm.ToolKindSubmit {
		t.Fatalf("complete_experience_distill must have Kind=ToolKindSubmit")
	}
	// Verify invoking search_experiences through EvidenceHook succeeds without EVIDENCE_PROVENANCE_REQUIRED.
	invoke := llm.EvidenceHook(f.store, distillEvidenceScope(run), "complete_experience_distill")
	if _, err := invoke(t.Context(), byName["search_experiences"], json.RawMessage(`{}`)); err != nil {
		t.Fatalf("search_experiences via EvidenceHook failed: %v", err)
	}
}

func TestDistillWithoutMarketKeepsManualProposal(t *testing.T) {
	f := newDistillFixture(t, "先写下判断依据，事后再核对。")
	ctx := t.Context()
	run, feed, err := loadDistillRun(ctx, f.store, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &storage.Store{OLTP: f.store.OLTP, Blobs: f.store.Blobs}
	run.freezeMarket(ctx, store, func() time.Time { return run.cutoff }, nil)
	usage := &distillUsage{}
	invoke := llm.EvidenceHook(store, distillEvidenceScope(run), "complete_experience_distill")
	for _, tool := range distillTools(store, run, feed, usage) {
		if tool.Spec.Name != "propose_experience_create" {
			continue
		}
		if _, err := invoke(ctx, tool, json.RawMessage(`{"title":"先记录后核对","summary":"判断留痕","content":"先记录依据，再核对实际结果。","invalidation":"没有原始记录时不核验","rationale":"依据投喂观点，行情未核实"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if rows := readProposals(t, store); len(rows) != 1 || rows[0].Status != "pending" {
		t.Fatalf("proposals: %+v", rows)
	}
}

func TestDistillFrozenMarket(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	ctx := t.Context()
	day := "2026-12-08"
	at := time.Date(2026, 12, 8, 14, 1, 0, 0, marketTZ)
	now := at.Add(time.Second)
	clock := func() time.Time { return now }
	run := distillRun{id: 1, scope: "global", day: day, cutoff: at, symbols: []string{"600519.SH"}}
	bar := func(mins int, price float64) datasource.BarRecord {
		return datasource.BarRecord{BarDate: day, BarTime: at.Add(time.Duration(mins) * time.Minute).Format(time.RFC3339), Freq: "30m", Close: price, Open: price, Low: price, High: price}
	}
	prev := 100.0
	board := bar(-1, 102)
	board.PrevClose = &prev
	q := &intradayQuotes{CapturedAt: now, AsOf: now,
		Indices: map[string]datasource.BarRecord{marketFive[0]: bar(-1, 3020), marketFive[1]: bar(-4, 9999)},
		Stocks:  map[string]datasource.BarRecord{"600519.SH": bar(-1, 1525)},
		Boards:  map[string]datasource.BarRecord{"BK": board}, catalog: []intradayBoard{{fact: marketBoardFact{Code: "BK", Kind: "industry"}}},
		breadth: map[string]any{"bar_time": board.BarTime, "rising": 1234},
	}
	calls := 0
	run.freezeMarket(ctx, f.store, clock, func(context.Context, *storage.Store, string) (*intradayQuotes, [][]datasource.BarRecord) {
		calls++
		return q, [][]datasource.BarRecord{{bar(-1, 3019), bar(29, 9999)}}
	})
	tools := distillMarketTools(f.store, run, distillInput{})
	invoke := llm.EvidenceHook(f.store, distillEvidenceScope(run), "complete_experience_distill")
	for _, tool := range tools {
		if tool.Spec.Name == "read_market_breadth" {
			if _, err := invoke(ctx, tool, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(name string) string {
		t.Helper()
		for _, tool := range tools {
			if tool.Spec.Name != name {
				continue
			}
			out, err := tool.Handler(ctx, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
		t.Fatalf("missing %s", name)
		return ""
	}
	want := map[string]string{"read_index_intraday": "3019", "read_limit_structure": "NO_LIMIT_EVENT", "read_market_breadth": "1234", "read_symbol_technicals": "1525", "read_sector_digest": "BK"}
	before := map[string]string{}
	for name, marker := range want {
		before[name] = read(name)
		if !strings.Contains(before[name], marker) || !strings.Contains(before[name], `"as_of":"2026-12-08T14:00:00+08:00"`) || strings.Contains(before[name], "9999") {
			t.Fatalf("%s: %s", name, before[name])
		}
	}
	now = at.Add(2 * time.Hour)
	clear(q.Indices)
	clear(q.Stocks)
	clear(q.Boards)
	clear(q.breadth)
	f.execOLAP(`UPDATE market_limit_event SET fetched_at='2026-12-08 05:30:00+00'`)
	f.execOLAP(`UPDATE market_bar SET close=9999 WHERE instrument_id=2`)
	for name, original := range before {
		if got := read(name); got != original {
			t.Fatalf("%s changed: %s", name, got)
		}
	}
	if calls != 1 {
		t.Fatalf("fetched %d times", calls)
	}
}

func TestDistillColdBatchFreezesAtSourceTime(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	start := time.Date(2026, 12, 8, 13, 2, 0, 0, marketTZ)
	now := start
	run := distillRun{day: "2026-12-08", cutoff: start, attempt: 1}
	stamp := start.Add(2 * time.Second)
	run.freezeMarket(t.Context(), f.store, func() time.Time { return now }, func(context.Context, *storage.Store, string) (*intradayQuotes, [][]datasource.BarRecord) {
		now = start.Add(3 * time.Second)
		return &intradayQuotes{CapturedAt: now, AsOf: stamp, Indices: map[string]datasource.BarRecord{
			marketFive[0]: {BarDate: run.day, BarTime: stamp.Format(time.RFC3339), Close: 123},
			marketFive[1]: {BarDate: run.day, BarTime: now.Format(time.RFC3339), Close: 999},
		}, breadth: map[string]any{"bar_time": stamp.Format(time.RFC3339), "rising": 1234}}, nil
	})
	if run.live == nil || !run.cutoff.Equal(stamp) || len(run.live.indices) != 1 || run.live.indices[marketFive[0]].Close != 123 || run.live.breadth["rising"] != 1234 {
		t.Fatalf("bad freeze: %+v", run.live)
	}
}

func TestDistillRejectsCrossSessionAndHistoricalFetch(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	ctx := t.Context()
	for _, tc := range []struct {
		start, end string
		calls      int
	}{
		{"2026-12-08T11:29:59", "2026-12-08T11:30:00", 1},
		{"2026-12-08T12:59:59", "2026-12-08T13:00:00", 1},
		{"2026-12-08T14:59:59", "2026-12-08T15:00:00", 1},
		{"2026-12-09T10:00:00", "2026-12-09T10:00:01", 0},
	} {
		now, _ := time.Parse(time.RFC3339, tc.start+"+08:00")
		run := distillRun{day: "2026-12-08", cutoff: now}
		calls := 0
		run.freezeMarket(ctx, f.store, func() time.Time { return now }, func(context.Context, *storage.Store, string) (*intradayQuotes, [][]datasource.BarRecord) {
			calls++
			now, _ = time.Parse(time.RFC3339, tc.end+"+08:00")
			return &intradayQuotes{}, nil
		})
		if calls != tc.calls {
			t.Fatalf("%s: calls=%d", tc.start, calls)
		}
		if tc.calls > 0 && (run.live == nil || !run.live.asOf.IsZero() || run.live.gaps[0] != "INTRADAY_UNAVAILABLE") {
			t.Fatalf("%s: %+v", tc.start, run.live)
		}
		if tc.calls == 0 && run.live != nil {
			t.Fatal("historical run used live market")
		}
		if _, err := distillSymbolBarsTool(f.store, run).Handler(ctx, json.RawMessage(`{"codes":["999999.SH"]}`)); err != nil {
			t.Fatal(err)
		}
	}
}

// readProposals returns every proposal row in insertion order.
type proposalRow struct {
	ID             int64
	RunID          int64
	SourceType     string
	SourceLabel    string
	TargetDate     string
	Action         string
	TargetMemoryID sql.NullInt64
	Domain         string
	Title, Summary string
	Content        string
	Invalidation   string
	Rationale      string
	Verdict        string
	Status         string
	Tags           string
	EvidenceJSON   string
	Evidence       []string
}

func readProposals(t *testing.T, store *storage.Store) []proposalRow {
	t.Helper()
	rows, err := store.OLTP.Reader.QueryContext(t.Context(), `SELECT id,COALESCE(run_id,0),source_type,source_label,target_date,action,
		target_memory_id,domain,title,summary,content,invalidation,rationale,verdict,status,tags_json,evidence_json
		FROM experience_proposal ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []proposalRow{}
	for rows.Next() {
		var row proposalRow
		if err := rows.Scan(&row.ID, &row.RunID, &row.SourceType, &row.SourceLabel, &row.TargetDate, &row.Action,
			&row.TargetMemoryID, &row.Domain, &row.Title, &row.Summary, &row.Content, &row.Invalidation,
			&row.Rationale, &row.Verdict, &row.Status, &row.Tags, &row.EvidenceJSON); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(row.EvidenceJSON), &row.Evidence); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEnsureJobDefinitionsSeedsExperienceDistill(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := EnsureJobDefinitions(ctx, store, ExperienceDistillSeed()); err != nil {
		t.Fatal(err)
	}
	read := func() (name, cron, jobType, config string, enabled int) {
		t.Helper()
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(name,''),COALESCE(cron,''),COALESCE(job_type,''),COALESCE(config,''),COALESCE(enabled,0)
			FROM job_definition WHERE code=?`, experienceDistillTask).Scan(&name, &cron, &jobType, &config, &enabled); err != nil {
			t.Fatal(err)
		}
		return
	}
	name, cron, jobType, config, enabled := read()
	if name != "经验提炼" || cron != "" || jobType != "analysis" || enabled != 1 || !strings.Contains(config, `"realtime"`) {
		t.Fatalf("seed = %q %q %q %q %d", name, cron, jobType, config, enabled)
	}
	// A pre-existing row (old库升级) keeps its name but must lose any cron: a
	// realtime task must never fire unattended.
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_definition SET name='运维改名',cron='0 9 * * *',config='{"x":1}' WHERE code=?`, experienceDistillTask); err != nil {
		t.Fatal(err)
	}
	if err := EnsureJobDefinitions(ctx, store, ExperienceDistillSeed()); err != nil {
		t.Fatal(err)
	}
	name, cron, _, config, enabled = read()
	if name != "运维改名" || cron != "" || config != `{"x":1}` || enabled != 1 {
		t.Fatalf("upgrade overwrote operator edits: %q %q %q %d", name, cron, config, enabled)
	}
	var total int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_definition WHERE code=?`, experienceDistillTask).Scan(&total); err != nil || total != 1 {
		t.Fatalf("duplicate definitions: %d, %v", total, err)
	}
}

func TestExperienceDistillRequiresActiveRun(t *testing.T) {
	f := newDistillFixture(t, "观点。")
	ctx := t.Context()
	if _, err := ExperienceDistill(f.store)(ctx, 999, nil); err == nil {
		t.Fatal("missing run accepted")
	}
	if _, err := ExperienceDistill(nil)(ctx, 1, nil); err == nil {
		t.Fatal("nil store accepted")
	}
	// A run without a fed viewpoint must fail before any model call.
	if _, err := f.store.OLTP.Exec(ctx, `UPDATE job_run SET run_snapshot='{}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := ExperienceDistill(f.store)(ctx, 1, map[string]any{"viewpoint": ""}); err == nil {
		t.Fatal("run without a viewpoint accepted")
	}
}

// distillClientStub documents the scripted-model seam used by the fixture.
var _ = func() *llm.Client { return nil }

var _ = io.Discard
var _ = time.Second

func roleList(messages []llm.Message) string {
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		names := make([]string, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			names = append(names, tc.Name)
		}
		out = append(out, m.Role+":"+strings.Join(names, "|"))
	}
	return strings.Join(out, ",")
}

func dump(messages []llm.Message) string {
	raw, _ := json.Marshal(messages[len(messages)-1])
	return string(raw)
}

// rawMessage mirrors the OpenAI wire shape the provider actually sends: tool
// calls carry the function object, not a flat name.
type rawMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// lastToolCallName reports the name the model called in the newest turn, or ""
// when the newest turn carried text instead of a tool call.
func lastToolCallName(messages []rawMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		if len(messages[i].ToolCalls) == 0 {
			return ""
		}
		return messages[i].ToolCalls[0].Function.Name
	}
	return ""
}
