package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

// topicToolFixture 建一个含主题配置、标的与 70 个交易日行情的库。
func topicToolFixture(t *testing.T) (*storage.Store, TopicScope) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bars := []string{}
	days := []string{}
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for len(days) < 70 {
		if day.Weekday() != time.Saturday && day.Weekday() != time.Sunday {
			days = append(days, day.Format(time.DateOnly))
		}
		day = day.AddDate(0, 0, 1)
	}
	for index, d := range days {
		closeValue := 10.0 + float64(index)*0.1
		barTime := fmt.Sprintf("%s 07:00:00+00", d)
		fetched := fmt.Sprintf("%s 08:00:00+00", d)
		bars = append(bars, fmt.Sprintf(
			"(%d,'day','%s','%s',%.2f,%.2f,%.2f,%.2f,1000,'none','test','%s')",
			1, d, barTime, closeValue, closeValue, closeValue, closeValue, fetched))
		bars = append(bars, fmt.Sprintf(
			"(%d,'day','%s','%s',%d,%d,%d,%d,5000,'none','test','%s')",
			2, d, barTime, 3000+index, 3000+index, 3000+index, 3000+index, fetched))
	}
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,name,kind) VALUES (1,'601899.SH','紫金矿业','stock'),(2,'881169.TI','贵金属','industry')`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,adjustment,channel,fetched_at) VALUES ` +
			joinStrings(bars, ","),
	} {
		if _, err := store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("insert fixture: %v", err)
		}
	}
	last := days[len(days)-1]
	scope := TopicScope{
		TradeDate:        last,
		CutoffAt:         time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		TargetTopicCodes: []string{"gold"},
		Submission: SubmissionScope{
			RunID: 0, TaskCode: "topic_nonferrous", BranchID: "gold", Stage: "topic_verdict",
		},
	}
	return store, scope
}

func joinStrings(values []string, sep string) string {
	out := ""
	for i, value := range values {
		if i > 0 {
			out += sep
		}
		out += value
	}
	return out
}

func topicToolByName(t *testing.T, tools []RegisteredTool, name string) RegisteredTool {
	t.Helper()
	for _, tool := range tools {
		if tool.Spec.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %s not registered", name)
	return RegisteredTool{}
}

func TestTopicToolsExposeRequiredSpecs(t *testing.T) {
	store, scope := topicToolFixture(t)
	tools := TopicTools(store, scope)
	want := []string{ToolCalcTopicMetrics, ToolGetTopicHistory, ToolSubmitTopicVerdict, ToolGetDailyTopicResults, ToolSubmitTopicDigest}
	if len(tools) != len(want) {
		t.Fatalf("topic tools = %d, want %d", len(tools), len(want))
	}
	for _, name := range want {
		tool := topicToolByName(t, tools, name)
		if tool.Version == "" || tool.Handler == nil || tool.Spec.Parameters == nil {
			t.Fatalf("tool %s is not fully configured: %+v", name, tool)
		}
	}
}

func TestCalcTopicMetricsReadsLocalBars(t *testing.T) {
	store, scope := topicToolFixture(t)
	tools := TopicTools(store, scope)
	calc := topicToolByName(t, tools, ToolCalcTopicMetrics)

	result, err := calc.Handler(context.Background(), json.RawMessage(`{"topic_code":"gold","symbol_code":"601899.SH"}`))
	if err != nil {
		t.Fatalf("calc_topic_metrics: %v", err)
	}
	evidence, ok := result.(EvidenceResult)
	if !ok {
		t.Fatalf("calc_topic_metrics must return evidence provenance, got %T", result)
	}
	if evidence.Source != "market_bar" || evidence.DataKind != "historical_bar" || evidence.DataVersion == "" {
		t.Fatalf("provenance = %+v", evidence)
	}
	payload, ok := evidence.Payload.(map[string]any)
	if !ok {
		t.Fatalf("payload = %T", evidence.Payload)
	}
	metricsRaw, err := json.Marshal(payload["metrics"])
	if err != nil {
		t.Fatalf("marshal metrics: %v", err)
	}
	var metrics map[string]any
	if err := json.Unmarshal(metricsRaw, &metrics); err != nil {
		t.Fatalf("decode metrics: %v", err)
	}
	if metrics["ma20"] == nil || metrics["ma60"] == nil || metrics["tech_score"] == nil {
		t.Fatalf("metrics missing mandatory indicators: %v", metrics)
	}
	if payload["industry_code"] != "881169.TI" {
		t.Fatalf("industry fallback = %v", payload["industry_code"])
	}

	// The tool must refuse a symbol that is not in the topic configuration.
	if _, err := calc.Handler(context.Background(), json.RawMessage(`{"topic_code":"gold","symbol_code":"000001.SZ"}`)); err == nil {
		t.Fatal("calc_topic_metrics accepted an unconfigured symbol")
	}
	// A topic outside the run scope is rejected before any read.
	if _, err := calc.Handler(context.Background(), json.RawMessage(`{"topic_code":"copper","symbol_code":"601899.SH"}`)); err == nil {
		t.Fatal("calc_topic_metrics accepted an out-of-scope topic")
	}
	// A future target date is refused rather than silently clamped.
	if _, err := calc.Handler(context.Background(), json.RawMessage(`{"topic_code":"gold","symbol_code":"601899.SH","target_date":"2030-01-01"}`)); err == nil {
		t.Fatal("calc_topic_metrics accepted a future target date")
	}
}

func TestSubmitTopicVerdictIsRevisionedAndValidated(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	day := scope.TradeDate
	// The submission receipt needs a live run row.
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code,name,job_type) VALUES (1,'topic_nonferrous','有色','analysis')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,status,attempt_count,created_at,analysis_at) VALUES (1,1,?,'running',1,'2026-12-10T12:00:00Z','2026-12-10T12:00:00Z')`, day); err != nil {
		t.Fatal(err)
	}
	scope.Submission = SubmissionScope{
		RunID: 1, Attempt: 1, TaskCode: "topic_nonferrous", BranchID: "gold", Stage: "topic_verdict",
	}
	tools := TopicTools(store, scope)
	submit := topicToolByName(t, tools, ToolSubmitTopicVerdict)

	body := fmt.Sprintf(`{"topic_code":"gold","symbol_code":"601899.SH","trade_date":%q,"recommend_score":72,
		"verdict":"small_try","close_price":16.9,"ma_position":"60日线上方","tech_score":66,
		"rr_summary":"2.1:1","summary_md":"铜金双主业，金价直锚但铜占比更高","metrics":{"ma20":16.4},
		"four_dims":{"fundamental":"中性"},"data_gaps":["缺季度产量"],"evidence_refs":[]}`, day)

	// SubmissionTool returns only its receipt; the validated payload (with the
	// persistence step) is what the executor persists on the execute path, so the
	// test exercises validation and persistence separately.
	submitAndPersist := func(raw string) map[string]any {
		t.Helper()
		if _, err := submit.Handler(ctx, json.RawMessage(raw)); err != nil {
			t.Fatalf("submit_topic_verdict: %v", err)
		}
		var in topicVerdictSubmission
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatalf("decode submission: %v", err)
		}
		if in.TradeDate == "" {
			in.TradeDate = day
		}
		revision, err := PersistTopicVerdict(ctx, store, scope.Submission, in)
		if err != nil {
			t.Fatalf("persist: %v", err)
		}
		return map[string]any{"revision_no": revision, "accepted": true}
	}

	first := submitAndPersist(body)
	if first["revision_no"] != 1 || first["accepted"] != true {
		t.Fatalf("receipt = %v", first)
	}

	// A second same-day submission keeps history: revision_no increments.
	second := submitAndPersist(body)
	if second["revision_no"] != 2 {
		t.Fatalf("second receipt = %v", second)
	}
	var rows, maxRevision int
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*), MAX(revision_no) FROM research_daily_verdict WHERE topic_code='gold' AND symbol_code='601899.SH'`,
	).Scan(&rows, &maxRevision); err != nil {
		t.Fatalf("count verdicts: %v", err)
	}
	if rows != 2 || maxRevision != 2 {
		t.Fatalf("verdict rows=%d max revision=%d, want 2/2", rows, maxRevision)
	}

	// Degenerate scores and verdicts are rejected before anything is written.
	for _, bad := range []string{
		`{"topic_code":"gold","symbol_code":"601899.SH","recommend_score":0,"verdict":"watch","summary_md":"x","data_gaps":[]}`,
		`{"topic_code":"gold","symbol_code":"601899.SH","recommend_score":50,"verdict":"strong_buy","summary_md":"x","data_gaps":[]}`,
		`{"topic_code":"gold","symbol_code":"601899.SH","recommend_score":50,"verdict":"watch","summary_md":"","data_gaps":[]}`,
		`{"topic_code":"gold","symbol_code":"NOPE.SH","recommend_score":50,"verdict":"watch","summary_md":"x","data_gaps":[]}`,
	} {
		if _, err := submit.Handler(ctx, json.RawMessage(bad)); err == nil {
			t.Fatalf("submit accepted invalid verdict: %s", bad)
		}
	}
}

func TestSubmitTopicVerdictForcesWatchForUntradableSymbol(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	// Insert an explicit untradable symbol fixture to verify the watch-only guard.
	if _, err := store.OLTP.Exec(ctx, `INSERT OR REPLACE INTO research_topic_symbol(topic_code,symbol_code,symbol_name,industry_code,anchor_type,anchor_note,tradable,sort_order) VALUES ('pv','300751.SZ','迈为股份','881279.TI','none','测试不可交易',0,99)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code,name,job_type) VALUES (2,'topic_pv','光伏','analysis')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,status,attempt_count,created_at,analysis_at) VALUES (2,2,?,'running',1,'2026-12-10T12:00:00Z','2026-12-10T12:00:00Z')`, scope.TradeDate); err != nil {
		t.Fatal(err)
	}
	scope.TargetTopicCodes = []string{"pv"}
	scope.Submission = SubmissionScope{RunID: 2, Attempt: 1, TaskCode: "topic_pv", BranchID: "main", Stage: "topic_verdict"}
	submit := topicToolByName(t, TopicTools(store, scope), ToolSubmitTopicVerdict)

	entry := fmt.Sprintf(`{"topic_code":"pv","symbol_code":"300751.SZ","trade_date":%q,"recommend_score":88,"verdict":"worth_entry","summary_md":"x","data_gaps":[]}`, scope.TradeDate)
	if _, err := submit.Handler(ctx, json.RawMessage(entry)); err == nil {
		t.Fatal("untradable symbol must not accept worth_entry")
	}
	watch := fmt.Sprintf(`{"topic_code":"pv","symbol_code":"300751.SZ","trade_date":%q,"recommend_score":40,"verdict":"watch","summary_md":"不可交易、仅观察","data_gaps":[]}`, scope.TradeDate)
	if _, err := submit.Handler(ctx, json.RawMessage(watch)); err != nil {
		t.Fatalf("untradable symbol should accept watch: %v", err)
	}
}

func TestGetTopicHistoryReturnsPreviousVerdicts(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	day := scope.TradeDate
	for _, row := range []struct {
		day   string
		score int
		rev   int
	}{
		{"2026-11-25", 55, 1},
		{"2026-11-26", 60, 1},
		{"2026-11-26", 63, 2},
		{day, 70, 1},
	} {
		if _, err := store.OLTP.Exec(ctx, `
			INSERT INTO research_daily_verdict (topic_code, symbol_code, trade_date, revision_no, recommend_score, verdict, summary_md)
			VALUES ('gold', '601899.SH', ?, ?, ?, 'watch', '摘要')
		`, row.day, row.rev, row.score); err != nil {
			t.Fatal(err)
		}
	}
	history := topicToolByName(t, TopicTools(store, scope), ToolGetTopicHistory)
	result, err := history.Handler(ctx, json.RawMessage(`{"topic_code":"gold","limit":5}`))
	if err != nil {
		t.Fatalf("get_topic_history: %v", err)
	}
	rows, _ := result.(map[string]any)["rows"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("history rows = %d, want 2 earlier dates: %v", len(rows), rows)
	}
	// Only the latest revision of each earlier date is returned, and the run's
	// own trade date is excluded so today's call compares against history.
	if rows[0]["trade_date"] != "2026-11-26" || rows[0]["recommend_score"] != 63 {
		t.Fatalf("first history row = %v", rows[0])
	}
	if rows[1]["trade_date"] != "2026-11-25" {
		t.Fatalf("second history row = %v", rows[1])
	}
}

func TestDailyTopicResultsComparesWithPreviousDay(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	day := scope.TradeDate
	// previousTradeDate resolves the prior open day from the trading calendar.
	prev := "2026-12-04"
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO market_trading_day(trade_date,is_open) VALUES ('%s',true)`, prev),
		fmt.Sprintf(`INSERT INTO market_trading_day(trade_date,is_open) VALUES ('%s',true)`, day),
	} {
		if _, err := store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("insert trading day: %v", err)
		}
	}
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,name,job_type) VALUES (1,'topic_nonferrous','有色','analysis'),(2,'topic_steel','钢铁','analysis')`,
		fmt.Sprintf(`INSERT INTO job_run(id,job_id,target_date,status,attempt_count,created_at,analysis_at) VALUES (1,1,'%s','success',1,'2026-12-10T12:00:00Z','2026-12-10T12:00:00Z')`, day),
		fmt.Sprintf(`INSERT INTO research_daily_verdict (topic_code, symbol_code, trade_date, revision_no, recommend_score, verdict, summary_md)
			VALUES ('gold','601899.SH','%s',1,58,'watch','前日'),
			       ('gold','601899.SH','%s',1,72,'small_try','今日'),
			       ('gold','600547.SH','%s',1,62,'void','今日')`, prev, day, prev),
	} {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	tool := topicToolByName(t, TopicTools(store, scope), ToolGetDailyTopicResults)
	result, err := tool.Handler(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("get_daily_topic_results: %v", err)
	}
	payload, _ := result.(map[string]any)
	if payload["previous_date"] != prev {
		t.Fatalf("previous_date = %v", payload["previous_date"])
	}
	topics, _ := payload["topics"].([]map[string]any)
	if len(topics) != 1 {
		t.Fatalf("topics = %d, want only the in-scope gold topic: %v", len(topics), topics)
	}
	if topics[0]["topic_code"] != "gold" {
		t.Fatalf("topic = %v", topics[0]["topic_code"])
	}
	// The current date has one verdict; the other case exists only as history.
	verdicts, _ := topics[0]["verdicts"].([]map[string]any)
	if len(verdicts) != 1 {
		t.Fatalf("verdicts = %v", verdicts)
	}
	change, _ := verdicts[0]["change"].(map[string]any)
	if change["score_delta"] != 14 || change["verdict_change"] != "watch→small_try" {
		t.Fatalf("change = %v", change)
	}
	if change["previous_score"] != 58 || change["previous_verdict"] != "watch" {
		t.Fatalf("previous values = %v", change)
	}
	runs, _ := payload["job_runs"].([]map[string]any)
	if len(runs) != 5 {
		t.Fatalf("job runs = %d, want the 5 theme jobs", len(runs))
	}
	unfinished, _ := payload["unfinished_jobs"].([]string)
	if len(unfinished) != 4 {
		t.Fatalf("unfinished jobs = %v, want the 4 that never ran", unfinished)
	}
}

func TestSubmitTopicDigestSendsOnce(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	day := scope.TradeDate

	var sends int
	var subject string
	original := TopicDigestMailer
	TopicDigestMailer = func(context.Context, *storage.Store, string, string) error {
		sends++
		subject = "ok"
		return nil
	}
	t.Cleanup(func() { TopicDigestMailer = original })

	tool := topicToolByName(t, TopicTools(store, scope), ToolSubmitTopicDigest)
	body := fmt.Sprintf(`{"trade_date":%q,"title":"主题研究晚间汇总","summary_md":"## 今日重点关注\n- 601899.SH","highlights":["601899.SH 小仓试"],"missing_topics":[]}`, day)
	if _, err := tool.Handler(ctx, json.RawMessage(body)); err != nil {
		t.Fatalf("submit_topic_digest: %v", err)
	}
	if sends != 1 || subject == "" {
		t.Fatalf("mail sends = %d, want 1", sends)
	}
	var status, sentAt string
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT mail_status, COALESCE(mail_sent_at,'') FROM research_daily_digest WHERE trade_date = ?`, scope.TradeDate,
	).Scan(&status, &sentAt); err != nil {
		t.Fatalf("read digest: %v", err)
	}
	if status != "sent" || sentAt == "" {
		t.Fatalf("mail status = %q sent_at = %q", status, sentAt)
	}

	// Same-day idempotency: the second call reports skipped and does not resend.
	out, err := tool.Handler(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if sends != 1 {
		t.Fatalf("mail resent: sends = %d", sends)
	}
	if out.(map[string]any)["skipped"] != true {
		t.Fatalf("second submit = %v", out)
	}
}

func TestSubmitTopicDigestRecordsMailFailure(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	original := TopicDigestMailer
	TopicDigestMailer = func(context.Context, *storage.Store, string, string) error {
		return fmt.Errorf("smtp configuration incomplete")
	}
	t.Cleanup(func() { TopicDigestMailer = original })

	tool := topicToolByName(t, TopicTools(store, scope), ToolSubmitTopicDigest)
	body := fmt.Sprintf(`{"title":"主题研究晚间汇总","summary_md":"正文","highlights":[],"missing_topics":[]}`)
	out, err := tool.Handler(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("submit_topic_digest: %v", err)
	}
	if out.(map[string]any)["mail_status"] != "failed" {
		t.Fatalf("mail status = %v", out)
	}
	var digestStatus, mailErr string
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT mail_status, COALESCE(mail_error,'') FROM research_daily_digest WHERE trade_date = ?`, scope.TradeDate,
	).Scan(&digestStatus, &mailErr); err != nil {
		t.Fatalf("read digest: %v", err)
	}
	if digestStatus != "failed" || mailErr == "" {
		t.Fatalf("digest mail status=%q error=%q", digestStatus, mailErr)
	}
}

func TestSubmitTopicDigestRejectsForeignDate(t *testing.T) {
	store, scope := topicToolFixture(t)
	tool := topicToolByName(t, TopicTools(store, scope), ToolSubmitTopicDigest)
	if _, err := tool.Handler(context.Background(), json.RawMessage(`{"trade_date":"2020-01-01","title":"x","summary_md":"y"}`)); err == nil {
		t.Fatal("submit_topic_digest accepted a different trade date")
	}
}

func TestTopicBarsRespectCutoff(t *testing.T) {
	store, _ := topicToolFixture(t)
	ctx := context.Background()
	// A bar fetched after the cutoff must never reach the metrics tool.
	if _, err := store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,adjustment,channel,fetched_at)
		VALUES (1,'day','2026-12-30','2026-12-30 07:00:00+00',99,99,99,999,1,'none','test','2026-12-31 08:00:00+00')
	`); err != nil {
		t.Fatalf("insert late bar: %v", err)
	}
	cutoff := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	bars, err := topicBars(ctx, store.OLAP.DB, "601899.SH", "2026-12-30", cutoff, 260)
	if err != nil {
		t.Fatalf("topicBars: %v", err)
	}
	for _, bar := range bars {
		if bar.Close == 999 {
			t.Fatal("topicBars returned a bar fetched after the cutoff")
		}
	}
}

// TestSubmitTopicVerdictWritesVerdictThroughHandler 走真实执行路径：提交工具的
// Handler 返回的回执必须同时透传待落库载荷，否则 research_daily_verdict 一行都不会写，
// 页面永远停在「暂无结论」。这条断言直接锁住该回归。
func TestSubmitTopicVerdictWritesVerdictThroughHandler(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	day := scope.TradeDate
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code,name,job_type) VALUES (3,'topic_nonferrous','有色','analysis')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,status,attempt_count,created_at,analysis_at) VALUES (3,3,?,'running',1,'2026-12-10T12:00:00Z','2026-12-10T12:00:00Z')`, day); err != nil {
		t.Fatal(err)
	}
	scope.Submission = SubmissionScope{
		RunID: 3, Attempt: 1, TaskCode: "topic_nonferrous", BranchID: "gold", Stage: "topic_verdict",
	}
	submit := topicToolByName(t, TopicTools(store, scope), ToolSubmitTopicVerdict)
	body := fmt.Sprintf(`{"topic_code":"gold","symbol_code":"601899.SH","trade_date":%q,"recommend_score":64,
		"verdict":"watch","close_price":16.88,"ma_position":"20日线上方","summary_md":"金价直锚，等待回踩确认",
		"data_gaps":[]}`, day)
	out, err := submit.Handler(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("submit_topic_verdict: %v", err)
	}
	// 模型看到的仍是回执 JSON，不含载荷内部结构。
	payload, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	if !strings.Contains(string(payload), `"schema_version"`) {
		t.Fatalf("receipt payload = %s", payload)
	}
	value, ok := SubmittedValue(out)
	if !ok {
		t.Fatal("submission did not carry a persistable value: research_daily_verdict would stay empty")
	}
	if _, err := value.Persist(ctx); err != nil {
		t.Fatalf("persist: %v", err)
	}
	var rows int
	var score int
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(recommend_score), 0) FROM research_daily_verdict WHERE topic_code='gold' AND symbol_code='601899.SH' AND trade_date=?`, day,
	).Scan(&rows, &score); err != nil {
		t.Fatalf("count verdicts: %v", err)
	}
	if rows != 1 || score != 64 {
		t.Fatalf("verdict rows=%d score=%d, want 1/64", rows, score)
	}
}

// TestSubmitTopicDigestWithRunRecordsRunID 校验汇总行带上产生它的运行号：
// 简报条的 #run_id 要能直开全局执行抽屉，不能永远是空的。
func TestSubmitTopicDigestWithRunRecordsRunID(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	original := TopicDigestMailer
	TopicDigestMailer = func(context.Context, *storage.Store, string, string) error { return nil }
	t.Cleanup(func() { TopicDigestMailer = original })

	if _, err := SubmitTopicDigestWithRun(ctx, store, 4242, scope.TradeDate, "汇总", "## 结论", []string{"要点"}, []string{}); err != nil {
		t.Fatalf("submit digest: %v", err)
	}
	var runID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(run_id, 0) FROM research_daily_digest WHERE trade_date = ?`, scope.TradeDate).Scan(&runID); err != nil {
		t.Fatalf("read digest: %v", err)
	}
	if runID != 4242 {
		t.Fatalf("digest run_id = %d, want 4242", runID)
	}
	// 空 run id 的再次提交不得清空已记录运行号（邮件已发送时本来就跳过整体写入）。
	if _, err := SubmitTopicDigestWithRun(ctx, store, 0, scope.TradeDate, "汇总", "## 结论", nil, nil); err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(run_id, 0) FROM research_daily_digest WHERE trade_date = ?`, scope.TradeDate).Scan(&runID); err != nil {
		t.Fatalf("re-read digest: %v", err)
	}
	if runID != 4242 {
		t.Fatalf("digest run_id cleared: %d", runID)
	}
}

// TestSubmitTopicDigestBackfillsRunIDWhenAlreadySent 校验当日邮件已发送后，
// 后续汇总运行仍会把运行号回填，简报条的 #run_id 才能直开执行抽屉。
func TestSubmitTopicDigestBackfillsRunIDWhenAlreadySent(t *testing.T) {
	store, scope := topicToolFixture(t)
	ctx := context.Background()
	original := TopicDigestMailer
	TopicDigestMailer = func(context.Context, *storage.Store, string, string) error { return nil }
	t.Cleanup(func() { TopicDigestMailer = original })

	if _, err := SubmitTopicDigestWithRun(ctx, store, 0, scope.TradeDate, "汇总", "## 结论", nil, nil); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	out, err := SubmitTopicDigestWithRun(ctx, store, 777, scope.TradeDate, "汇总", "## 结论", nil, nil)
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if out["skipped"] != true {
		t.Fatalf("second submit did not report idempotent skip: %v", out)
	}
	var runID int64
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(run_id, 0) FROM research_daily_digest WHERE trade_date = ?`, scope.TradeDate).Scan(&runID); err != nil {
		t.Fatalf("read digest: %v", err)
	}
	if runID != 777 {
		t.Fatalf("digest run_id = %d, want 777 backfilled while mail already sent", runID)
	}
}
