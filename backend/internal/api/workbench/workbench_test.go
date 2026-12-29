package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

type workbenchHarness struct {
	store *storage.Store
	mux   *http.ServeMux
}

func newHarness(t *testing.T) *workbenchHarness {
	t.Helper()
	t.Setenv("WORKBENCH_MODE", "takeover")
	t.Setenv("WORKBENCH_READONLY", "")
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	mux := http.NewServeMux()
	Register(mux, store, nil)
	h := &workbenchHarness{store: store, mux: mux}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	h.seedMarket(t)
	return h
}

func (h *workbenchHarness) do(t *testing.T, method, path string, body any) (int, any, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		raw = encoded
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	h.mux.ServeHTTP(recorder, req)
	responseRaw := recorder.Body.Bytes()
	var decoded any
	if len(bytes.TrimSpace(responseRaw)) > 0 {
		if err := json.Unmarshal(responseRaw, &decoded); err != nil {
			t.Fatalf("decode %s %s (%d): %v\n%s", method, path, recorder.Code, err, responseRaw)
		}
	}
	return recorder.Code, decoded, responseRaw
}

func (h *workbenchHarness) get(t *testing.T, path string) any {
	t.Helper()
	status, value, _ := h.do(t, http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s = %d: %v", path, status, value)
	}
	return value
}

func (h *workbenchHarness) post(t *testing.T, path string, body any, want int) any {
	t.Helper()
	status, value, _ := h.do(t, http.MethodPost, path, body)
	if status != want {
		t.Fatalf("POST %s = %d, want %d: %v", path, status, want, value)
	}
	return value
}

func (h *workbenchHarness) seedMarket(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	instruments := []marketInstrument{
		{ID: 1, Code: "000001.SH", Name: "上证指数", Kind: "index", LifecycleStatus: "active"},
		{ID: 2, Code: "000300.SH", Name: "沪深300", Kind: "index", LifecycleStatus: "active"},
		{ID: 3, Code: "000852.SH", Name: "中证1000", Kind: "index", LifecycleStatus: "active"},
		{ID: 4, Code: "399006.SZ", Name: "创业板指", Kind: "index", LifecycleStatus: "active"},
		{ID: 5, Code: "000688.SH", Name: "科创50", Kind: "index", LifecycleStatus: "active"},
		{ID: 6, Code: "000016.SH", Name: "上证50", Kind: "index", LifecycleStatus: "active"},
		{ID: 10, Code: "600000.SH", Name: "浦发银行", Kind: "stock", LifecycleStatus: "active"},
		{ID: 11, Code: "000001.SZ", Name: "平安银行", Kind: "stock", LifecycleStatus: "active"},
		{ID: 20, Code: "881001.SH", Name: "银行行业", Kind: "industry", LifecycleStatus: "active"},
	}
	for _, item := range instruments {
		if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument
			(id, code, name, kind, lifecycle_status) VALUES (?, ?, ?, ?, ?)`,
			item.ID, item.Code, item.Name, item.Kind, item.LifecycleStatus); err != nil {
			t.Fatalf("insert instrument %s: %v", item.Code, err)
		}
	}
	days := tradingWeekdays(t, "2024-10-01", "2025-01-03", "2025-01-01")
	for _, day := range days {
		if _, err := h.store.OLAP.DB.ExecContext(ctx,
			"INSERT INTO market_trading_day (trade_date, is_open, source) VALUES (?, TRUE, 'test')",
			mustDate(t, day)); err != nil {
			t.Fatalf("insert trading day %s: %v", day, err)
		}
	}
	var stockDays []string
	for _, day := range days {
		if day <= "2025-01-02" {
			stockDays = append(stockDays, day)
		}
	}
	start := len(stockDays) - 61
	if start < 0 {
		start = 0
	}
	for index, day := range stockDays[start:] {
		price := 10.0 + float64(index)*0.02
		h.insertBar(t, 10, "600000.SH", "day", day, "15:00", price, price*10000, time.Date(2025, 1, 2, 7, 0, 0, 0, time.UTC))
		h.insertBar(t, 11, "000001.SZ", "day", day, "15:00", 12.0+float64(index)*0.01, 9000000, time.Date(2025, 1, 2, 7, 0, 0, 0, time.UTC))
	}
	for _, day := range []string{"2024-12-31", "2025-01-02"} {
		for _, item := range []struct {
			id    int64
			code  string
			price float64
		}{
			{1, "000001.SH", 3000}, {2, "000300.SH", 3600}, {3, "000852.SH", 5800},
			{4, "399006.SZ", 2200}, {5, "000688.SH", 1000}, {6, "000016.SH", 2500},
		} {
			h.insertBar(t, item.id, item.code, "day", day, "15:00", item.price, item.price*1e8, time.Date(2025, 1, 2, 7, 0, 0, 0, time.UTC))
		}
	}
	for _, clock := range []string{"10:00", "10:30", "11:00", "13:30", "14:00", "14:30", "15:00"} {
		hourMinute := strings.Split(clock, ":")
		hour := 0
		minute := 0
		_, _ = fmt.Sscanf(hourMinute[0], "%d", &hour)
		_, _ = fmt.Sscanf(hourMinute[1], "%d", &minute)
		barTime := time.Date(2025, 1, 2, hour-8, minute, 0, 0, time.UTC)
		h.insertBar(t, 1, "000001.SH", "30m", "2025-01-02", clock, 3000+float64(hour), 1000, barTime)
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_board_membership
		(board_instrument_id, member_instrument_id, effective_from) VALUES (20, 10, ?)`, mustDate(t, "2024-01-01")); err != nil {
		t.Fatalf("insert board membership: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_board
		(instrument_id, board_type, source, active) VALUES (20, 'industry', 'test', 1)`); err != nil {
		t.Fatalf("insert market_board: %v", err)
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_limit_event
		(trade_date, event_type, instrument_id, event_price, streak_count) VALUES (?, 'up', 10, 10.5, 1)`,
		mustDate(t, "2025-01-02")); err != nil {
		t.Fatalf("insert limit event: %v", err)
	}
}

func (h *workbenchHarness) insertBar(
	t *testing.T, instrumentID int64, code, freq, day, clock string,
	closeValue, turnover float64, barTime time.Time,
) {
	t.Helper()
	ctx := context.Background()
	fetched := barTime.Add(10 * time.Minute)
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_bar
		(instrument_id, freq, bar_date, bar_time, close, turnover, adjustment, channel, fetched_at, volume_unit)
		VALUES (?, ?, ?, ?, ?, ?, 'none', 'test', ?, '股')`,
		instrumentID, freq, mustDate(t, day), barTime, closeValue, turnover, fetched); err != nil {
		t.Fatalf("insert bar %s %s %s: %v", code, freq, day, err)
	}
}

func mustDate(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		t.Fatalf("parse date %s: %v", value, err)
	}
	return parsed
}

func tradingWeekdays(t *testing.T, start, end, skip string) []string {
	t.Helper()
	current := mustDate(t, start)
	last := mustDate(t, end)
	var out []string
	for !current.After(last) {
		day := current.Format("2006-01-02")
		if current.Weekday() != time.Saturday && current.Weekday() != time.Sunday && day != skip {
			out = append(out, day)
		}
		current = current.AddDate(0, 0, 1)
	}
	return out
}

func mapValue(t *testing.T, value any, keys ...string) any {
	t.Helper()
	current := value
	for _, key := range keys {
		mapped, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("value at %s is not an object: %T", key, current)
		}
		current = mapped[key]
	}
	return current
}

func arrayValue(t *testing.T, value any) []any {
	t.Helper()
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("value is not an array: %T", value)
	}
	return list
}

func stringValue(t *testing.T, value any) string {
	t.Helper()
	text, ok := value.(string)
	if !ok {
		t.Fatalf("value is not a string: %T", value)
	}
	return text
}

func TestInstanceHomeReadinessCoverage(t *testing.T) {
	h := newHarness(t)
	instance := h.get(t, "/api/workbench/instance")
	if got := mapValue(t, instance, "service"); got != "asset-allocation" {
		t.Fatalf("service = %v", got)
	}
	if got := mapValue(t, instance, "can_write"); got != true {
		t.Fatalf("can_write = %v", got)
	}

	board := h.get(t, "/api/workbench/index-board?date=2025-01-02")
	if got := mapValue(t, board, "target_date"); got != "2025-01-02" {
		t.Fatalf("index-board target_date = %v", got)
	}
	indices := arrayValue(t, mapValue(t, board, "indices"))
	if len(indices) != 8 {
		t.Fatalf("index-board indices = %d", len(indices))
	}
	if got := mapValue(t, indices[0], "status"); got != "ok" {
		t.Fatalf("first index status = %v", got)
	}

	readiness := h.get(t, "/api/workbench/readiness?date=2025-01-02")
	if got := mapValue(t, readiness, "status"); got != "ready" {
		t.Fatalf("readiness status = %v, response=%#v", got, readiness)
	}
	if got := mapValue(t, readiness, "target_date"); got != "2025-01-02" {
		t.Fatalf("readiness target_date = %v", got)
	}

	coverage := h.get(t, "/api/workbench/coverage?limit=2")
	items := arrayValue(t, mapValue(t, coverage, "items"))
	if len(items) != 2 {
		t.Fatalf("coverage items = %d", len(items))
	}
	if _, err := (&Workbench{store: h.store}).buildHomeIndexBoard(context.Background(), "2025-01-02", false); err != nil {
		t.Fatalf("buildHomeIndexBoard: %v", err)
	}

	homeIndices := h.get(t, "/api/workbench/home/indices?date=2025-01-02")
	homeRows := arrayValue(t, mapValue(t, homeIndices, "indices"))
	if len(homeRows) != 4 {
		t.Fatalf("home indices = %d", len(homeRows))
	}
	if got := mapValue(t, homeRows[0], "code"); got != "000001.SH" {
		t.Fatalf("home main code = %v", got)
	}

	briefing := h.get(t, "/api/workbench/home/briefing?date=2025-01-02")
	if got := mapValue(t, briefing, "view_date"); got != "2025-01-02" {
		t.Fatalf("briefing view_date = %v", got)
	}
	for _, key := range []string{"blocks", "indices", "latest_market", "news_bias", "daily_results", "quick_entries"} {
		if _, ok := briefing.(map[string]any)[key]; !ok {
			t.Fatalf("briefing missing %s: %#v", key, briefing)
		}
	}
}

func TestRecapDecisionProjectionIsRunScoped(t *testing.T) {
	h := newHarness(t)
	w := &Workbench{store: h.store}
	ctx := t.Context()
	if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO experience_proposal(run_id,source_type,title,action,status,created_at) VALUES (66,'recap','same','create','pending','2026-12-14'),(67,'recap','same','create','rejected','2026-12-15')`); err != nil {
		t.Fatal(err)
	}
	aka := map[string]any{"title": "same"}
	report := map[string]any{"kind": "recap", "memory_candidates": []any{aka}}
	w.attachRecapDecisions(ctx, 66, report)
	if report["proposal_states"].(map[string]string)["same"] != "待审批" {
		t.Fatal(report)
	}
	if _, err := h.store.OLTP.Exec(ctx, `UPDATE experience_proposal SET status='approved' WHERE run_id=66`); err != nil {
		t.Fatal(err)
	}
	w.attachRecapDecisions(ctx, 66, report)
	if report["proposal_states"].(map[string]string)["same"] != "已批准" || len(aka) != 1 {
		t.Fatal(report)
	}
}

func TestExpectationsListNextOpenAndQueuedFallback(t *testing.T) {
	h := newHarness(t)
	w := &Workbench{store: h.store}
	now := nowISO(time.Now())
	envelope := map[string]any{
		"schema": expectationSchema, "namespace": "workbench", "output_type": "market_expectation",
		"kind": "postclose", "artifact_class": "formal", "version_id": randomUUID(),
		"business_key": "postclose:2025-01-02:test", "target_date": "2025-01-02",
		"plan_date": "2025-01-02", "for_date": "2025-01-03", "rules_version": "test",
		"generator": "model", "scenarios": []any{}, "indices": []any{}, "facts": []any{},
		"formal": true, "non_formal_reason": nil, "late": false,
		"created_at": now, "gaps": []any{},
	}
	runID, _, err := w.insertRun(context.Background(), insertRunInput{
		JobCode: "market_postclose_expectation", JobName: "盘后大盘预期", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success",
		Artifacts: []any{envelope}, Gaps: []string{}, Formal: true,
	})
	if err != nil {
		t.Fatalf("insert expectation: %v", err)
	}
	list := arrayValue(t, h.get(t, "/api/workbench/expectations?date=2025-01-02&kind=postclose&formal=true"))
	if len(list) != 1 {
		t.Fatalf("expectations = %d", len(list))
	}
	if got := stringValue(t, mapValue(t, list[0], "run_id")); got != strconvFormat(runID) {
		t.Fatalf("expectation run_id = %s", got)
	}
	next := h.get(t, "/api/workbench/expectations/next-open?date=2025-01-02")
	if got := mapValue(t, next, "for_date"); got != "2025-01-03" {
		t.Fatalf("next-open for_date = %v", got)
	}
	versions := arrayValue(t, mapValue(t, next, "versions"))
	if len(versions) != 1 {
		t.Fatalf("next-open versions = %d", len(versions))
	}

	created := h.post(t, "/api/workbench/expectations/postclose", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	if got := mapValue(t, created, "status"); got != "queued" {
		t.Fatalf("postclose status = %v", got)
	}
	if got := mapValue(t, created, "run_id"); got == "" {
		t.Fatal("postclose missing run_id")
	}
	h.post(t, "/api/workbench/expectations/preopen", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	h.post(t, "/api/workbench/expectations/recap", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
}

func TestPipelineExpectationsAndHomeReport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "market_postclose_expectation", JobName: "盘后大盘预期", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success",
		SessionPhase: "postclose", ScopeKey: "global", PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", Formal: true, Artifacts: []any{},
	})
	if err != nil {
		t.Fatalf("insert pipeline run: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO analysis_run_index
		(run_id, domain, sub_kind, target_date, for_date, analysis_at, session_phase,
		 trigger_kind, scope_key, formal, status, headline_json, published_at, data_mode)
		VALUES (?, 'market', 'postclose', '2025-01-02', '2025-01-03', ?, 'postclose',
		        'manual', 'global', 1, 'complete', '{"title":"盘后结论"}', ?, 'snapshot')`,
		runID, nowISO(time.Now()), nowISO(time.Now())); err != nil {
		t.Fatalf("insert pipeline index: %v", err)
	}
	commentary := `{"summary":"盘后盘面解读","findings":[{"title":"权重护盘","detail":"银行走强"}],"invalidation":"跌破支撑","gaps":[]}`
	storedCommentary, _, err := h.store.Blobs.MaybeOffload(commentary+strings.Repeat(" ", 5000), storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload commentary: %v", err)
	}
	indices := `[{"index_code":"000001.SH","trend_summary":"震荡偏强","scenarios":[]}]`
	storedIndices, _, err := h.store.Blobs.MaybeOffload(indices+strings.Repeat(" ", 5000), storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload indices: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_analysis_result
		(run_id, kind, commentary_json, indices_json, recap_json, gaps_json, created_at)
		VALUES (?, 'postclose', ?, ?, '{"formal":true,"for_date":"2025-01-03","non_formal_reason":null}', '[]', ?)`,
		runID, storedCommentary, storedIndices, nowISO(time.Now())); err != nil {
		t.Fatalf("insert pipeline result: %v", err)
	}
	list := arrayValue(t, h.get(t, "/api/workbench/expectations?date=2025-01-02&kind=postclose&formal=true"))
	if len(list) != 1 {
		t.Fatalf("pipeline expectations = %d", len(list))
	}
	if got := mapValue(t, list[0], "schema"); got != expectationSchema {
		t.Fatalf("pipeline expectation schema = %v", got)
	}
	next := h.get(t, "/api/workbench/expectations/next-open?date=2025-01-02")
	if got := mapValue(t, next, "for_date"); got != "2025-01-03" {
		t.Fatalf("pipeline next-open = %v", got)
	}
	briefing := h.get(t, "/api/workbench/home/briefing?date=2025-01-02")
	latest := mapValue(t, briefing, "latest_market")
	if got := mapValue(t, latest, "source"); got != "pipeline" {
		t.Fatalf("latest market source = %v", got)
	}
	if got := mapValue(t, latest, "commentary"); got != "盘后盘面解读" {
		t.Fatalf("latest market commentary = %v", got)
	}
	if got := mapValue(t, latest, "for_date"); got != "2025-01-03" {
		t.Fatalf("latest market for_date = %v", got)
	}
	detail := h.get(t, "/api/workbench/analysis/market/runs/"+strconvFormat(runID))
	result := mapValue(t, detail, "result")
	if got := mapValue(t, result, "commentary_json", "summary"); got != "盘后盘面解读" {
		t.Fatalf("run result commentary = %v", got)
	}
}

func TestSectorFormalRerunRequiresConfirmedEligibleSource(t *testing.T) {
	h := newHarness(t)
	const path = "/api/workbench/sectors/formal-rerun"
	status, data, _ := h.do(t, http.MethodGet, path, nil)
	if status != http.StatusOK || mapValue(t, data, "source_run_id") != "" || mapValue(t, data, "reason") == "" {
		t.Fatalf("preview: %d %v", status, data)
	}
	for _, tc := range []struct {
		body   map[string]any
		status int
	}{
		{map[string]any{"source_run_id": "43"}, http.StatusBadRequest},
		{map[string]any{"source_run_id": "43", "confirm": true, "scheduled_for": "2026-12-11T09:55:00Z", "trigger_kind": "cron", "formal": true}, http.StatusConflict},
	} {
		if code, _, raw := h.do(t, http.MethodPost, path, tc.body); code != tc.status {
			t.Fatalf("response: %d %s", code, raw)
		}
	}
}

func TestShadowDoesNotReplaceMarketTimeline(t *testing.T) {
	h := newHarness(t)
	for _, mode := range []string{"market_shadow", "intraday_shadow"} {
		got := h.post(t, "/api/workbench/analysis/market/trigger", map[string]any{"mode": mode, "source_run": 701}, 400)
		if !strings.Contains(fmt.Sprint(got), "intraday 或 postclose_rerun") {
			t.Fatal(got)
		}
	}
	w := &Workbench{store: h.store}
	for _, scope := range []string{"global", "market_shadow"} {
		_, _, err := w.insertRun(t.Context(), insertRunInput{JobCode: "market_postclose_expectation", JobName: "盘后预期", JobType: "analysis", TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success", SessionPhase: "postclose", ScopeKey: scope, SideEffectPolicy: "none"})
		if err != nil {
			t.Fatal(err)
		}
	}
	items := arrayValue(t, mapValue(t, h.get(t, "/api/workbench/analysis/market/timeline?date=2025-01-02"), "items"))
	if len(items) != 1 {
		t.Fatal(items)
	}
	for _, scope := range []string{"global", "trend_shadow", "relay_shadow", "chip_shadow"} {
		_, _, err := w.insertRun(t.Context(), insertRunInput{JobCode: "workbench_sector_analysis", JobName: "板块分析", JobType: "analysis", TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success", SessionPhase: "postclose", ScopeKey: scope, SideEffectPolicy: "none"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := arrayValue(t, h.get(t, "/api/workbench/sectors/runs?date=2025-01-02")); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestAnalysisTimelineRunSnapshotAndTrigger(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success",
		SessionPhase: "postclose", ScopeKey: "global", PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", Formal: true, Artifacts: []any{map[string]any{
			"kind": branchArtifactKind, "business_key": "sector:test", "slots": map[string]any{},
		}},
	})
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO analysis_run_index
		(run_id, domain, sub_kind, target_date, analysis_at, session_phase, trigger_kind, scope_key,
		 snapshot_id, formal, status, headline_json, published_at, data_mode)
		VALUES (?, 'sector', 'analysis', '2025-01-02', ?, 'postclose', 'manual', 'global',
		        NULL, 0, 'complete', '{"title":"板块结论"}', ?, 'snapshot')`,
		runID, nowISO(time.Now()), nowISO(time.Now())); err != nil {
		t.Fatalf("insert analysis index: %v", err)
	}
	res, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO analysis_snapshot
		(run_id, domain, trade_date, for_date, session_phase, as_of, captured_at, complete,
		 coverage_json, gaps_json, digest_sha256)
		VALUES (?, 'sector', '2025-01-02', '2025-01-03', 'postclose', ?, ?, 1,
		        '{}', '["snapshot gap"]', 'digest-test')`,
		runID, nowISO(time.Now()), nowISO(time.Now()))
	if err != nil {
		t.Fatalf("insert snapshot: %v", err)
	}
	snapshotID, _ := res.LastInsertId()
	payload := `{"items":[` + strings.Repeat(`{"reason":"offloaded-payload"},`, 300) + `{}]}`
	storedPayload, _, err := h.store.Blobs.MaybeOffload(payload, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload payload: %v", err)
	}
	if !strings.HasPrefix(storedPayload, storage.BlobPrefix) {
		t.Fatalf("payload was not offloaded: %d bytes", len(payload))
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO analysis_snapshot_part
		(snapshot_id, part_key, data_source, as_of, row_count, payload_json, payload_sha256,
		 algo_version, fetched_at)
		VALUES (?, 'members', 'stored_db', ?, 300, ?, 'sha', 'v1', ?)`,
		snapshotID, nowISO(time.Now()), storedPayload, nowISO(time.Now())); err != nil {
		t.Fatalf("insert snapshot part: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx,
		"UPDATE job_run SET snapshot_id = ? WHERE id = ?", snapshotID, runID); err != nil {
		t.Fatalf("bind snapshot: %v", err)
	}

	timeline := mapValue(t, h.get(t, "/api/workbench/analysis/sector/timeline?date=2025-01-02"), "items")
	if len(arrayValue(t, timeline)) != 1 {
		t.Fatalf("timeline items = %#v", timeline)
	}
	detail := h.get(t, "/api/workbench/analysis/sector/runs/"+strconvFormat(runID))
	if got := mapValue(t, detail, "run", "formal"); got != false {
		t.Fatalf("sector detail should reflect published status, not job intent: %v", got)
	}
	if mapValue(t, detail, "snapshot") == nil {
		t.Fatal("run detail snapshot is nil")
	}
	parts := arrayValue(t, mapValue(t, detail, "snapshot", "parts"))
	if len(parts) != 1 {
		t.Fatalf("snapshot parts = %d", len(parts))
	}
	part := h.get(t, "/api/workbench/analysis/snapshots/"+strconvFormat(snapshotID)+"?part=members")
	if got := len(arrayValue(t, mapValue(t, part, "payload", "items"))); got < 300 {
		t.Fatalf("resolved payload items = %d", got)
	}
	summary := h.get(t, "/api/workbench/analysis/snapshots/"+strconvFormat(snapshotID))
	if got := mapValue(t, summary, "snapshot_id"); int64(got.(float64)) != snapshotID {
		t.Fatalf("snapshot_id = %v", got)
	}

	triggered := h.post(t, "/api/workbench/analysis/sector/trigger",
		map[string]any{"mode": "postclose_rerun", "target_date": "2025-01-02"}, http.StatusAccepted)
	if got := mapValue(t, triggered, "status"); got != "queued" {
		t.Fatalf("trigger status = %v", got)
	}
	quota := h.get(t, "/api/workbench/analysis/runs/"+strconvFormat(runID)+"/adopt")
	if got := mapValue(t, quota, "limit"); int(got.(float64)) != intradayAdoptLimit {
		t.Fatalf("adopt limit = %v", got)
	}

	failedID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "failed",
		SessionPhase: "postclose", ScopeKey: "retry-scope", PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", SnapshotID: &snapshotID,
	})
	if err != nil {
		t.Fatalf("insert failed run: %v", err)
	}
	retried := h.post(t, "/api/workbench/analysis/sector/runs/"+strconvFormat(failedID)+"/retry",
		nil, http.StatusAccepted)
	if got := mapValue(t, retried, "retried"); got != true {
		t.Fatalf("retry response = %#v", retried)
	}
	// A formal cron preopen failure must reach the original executor, including
	// a Go claim from before the evidence protocol was registered.
	marketID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "market_preopen_adjust", JobName: "盘前调整", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "cron", Status: "failed",
		SessionPhase: "preopen", ScopeKey: "market_preopen_adjust", Formal: true,
		SideEffectPolicy: "full", SnapshotID: &snapshotID,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.mux = http.NewServeMux()
	Register(h.mux, h.store, func(_ context.Context, action string, params map[string]any) (any, error) {
		if action != "analysis.retry" || params["job_code"] != "market_preopen_adjust" || params["run_id"] != strconvFormat(marketID) {
			t.Fatalf("unexpected retry dispatch: %q %#v", action, params)
		}
		return map[string]any{"run_id": params["run_id"], "status": "running"}, nil
	})
	h.post(t, "/api/workbench/analysis/market/runs/"+strconvFormat(marketID)+"/retry", nil, http.StatusAccepted)
}

func TestSectorCounterLabelsPreserveLegacyText(t *testing.T) {
	labels := sectorCounterLabels([]any{"历史反证", map[string]any{"text": "冲高回落", "evidence_ref": "market_bar:600001.SH:2026-12-22"}, map[string]any{"text": "无来源"}})
	if len(labels) != 2 || labels[0] != "历史反证" || labels[1] != "日线行情 · 冲高回落" || sectorCounterLabels(nil) == nil {
		t.Fatal(labels)
	}
}

func TestSectorDetailUsesLatestCumulativeCandidates(t *testing.T) {
	h := newHarness(t)
	w := &Workbench{store: h.store}
	ctx := context.Background()
	id, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: "2026-12-11", TriggerKind: "manual", Status: "success", PipelineProtocol: evidenceSchema,
		RunSnapshot: map[string]any{"agents": []any{map[string]any{"branch_id": "agent:2", "agent_version_id": "20"}}},
		Artifacts:   []any{map[string]any{"kind": branchArtifactKind, "slots": map[string]any{"20": map[string]any{"status": "success"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, content := range []string{`{"candidates":[{"code":"600000.SH"}]}`, `{"candidates":[{"code":"600000.SH"},{"code":"600001.SH"}]}`} {
		if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,content,received_at)
			VALUES (?, 'workbench_sector_analysis','agent:2','sector_candidates','v1',?,?,?)`, id, i+1, content, nowISO(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	run, err := w.loadRunByID(ctx, id, []string{"workbench_sector_analysis"})
	if err != nil {
		t.Fatal(err)
	}
	_, picks := w.readAnalysisSectorBranches(ctx, run, true)
	if len(picks) != 2 || picks[0]["submission_id"] != picks[1]["submission_id"] {
		t.Fatalf("expected only latest cumulative receipt: %+v", picks)
	}
}

func TestAnalysisIntradayAdoptCandidate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	today := beijingDate(time.Now())
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: today, TriggerKind: "manual", Status: "success",
		SessionPhase: "intraday", ScopeKey: "global", PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", Formal: true,
		RunSnapshot: map[string]any{
			"schema": "run_snapshot.v1",
			"agents": []any{map[string]any{
				"branch_id": "agent:501", "agent_id": "501",
				"agent_version_id": "501", "version_no": 1,
			}},
		},
		Artifacts: []any{map[string]any{
			"kind": branchArtifactKind, "business_key": "sector:adopt",
			"slots": map[string]any{"501": map[string]any{
				"agent_id": "501", "agent_version_id": "501",
				"status": "success", "version_no": 1,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("insert intraday run: %v", err)
	}
	res, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO analysis_snapshot
		(run_id, domain, trade_date, for_date, session_phase, as_of, captured_at, complete,
		 coverage_json, gaps_json, digest_sha256)
		VALUES (?, 'sector', ?, ?, 'intraday', ?, ?, 1, '{}', '[]', 'adopt-digest')`,
		runID, today, today, nowISO(time.Now()), nowISO(time.Now()))
	if err != nil {
		t.Fatalf("insert adopt snapshot: %v", err)
	}
	snapshotID, _ := res.LastInsertId()
	if _, err := h.store.OLTP.Writer.ExecContext(ctx,
		"UPDATE job_run SET snapshot_id = ? WHERE id = ?", snapshotID, runID); err != nil {
		t.Fatalf("bind adopt snapshot: %v", err)
	}
	submissionContent := `{"candidates":[{"code":"600000.SH","board_code":"881001.SH","reason":"盘中确认","indicators":[{"name":"涨幅","value":"3.2","unit":"%"}],"entry":{"condition":"放量","invalidation":"跌破均线"},"evidence_refs":["market_bar:600000.SH:2025-01-02"]}]}` + strings.Repeat(" ", 5000)
	storedContent, _, err := h.store.Blobs.MaybeOffload(submissionContent, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload adopt submission: %v", err)
	}
	submission, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO task_submission
		(run_id, task_code, branch_id, stage, schema_version, version_no, agent_id,
		 agent_version_id, content, received_at)
		VALUES (?, 'workbench_sector_analysis', 'agent:501', 'sector_candidates', 'v1', 1, 501, 501, ?, ?)`,
		runID, storedContent, nowISO(time.Now()))
	if err != nil {
		t.Fatalf("insert adopt submission: %v", err)
	}
	submissionID, _ := submission.LastInsertId()
	body := map[string]any{
		"action": "add_to_pool", "instrument_code": "600000.SH", "board_code": "881001.SH",
		"branch_id": "agent:501", "submission_id": strconvFormat(submissionID),
	}
	adopted := h.post(t, "/api/workbench/analysis/runs/"+strconvFormat(runID)+"/adopt", body, http.StatusCreated)
	if got := mapValue(t, adopted, "created"); got != true {
		t.Fatalf("adopt created = %v", got)
	}
	if got := mapValue(t, adopted, "entry_id"); got == nil {
		t.Fatal("adopt entry_id is nil")
	}
	again := h.post(t, "/api/workbench/analysis/runs/"+strconvFormat(runID)+"/adopt", body, http.StatusOK)
	if got := mapValue(t, again, "created"); got != false {
		t.Fatalf("second adopt created = %v", got)
	}
	quota := h.get(t, "/api/workbench/analysis/runs/"+strconvFormat(runID)+"/adopt")
	if got := mapValue(t, quota, "used"); int(got.(float64)) != 1 {
		t.Fatalf("adopt quota used = %v", got)
	}
}

func TestWatchRefreshAfterCommittedAddition(t *testing.T) {
	h := newHarness(t)
	h.mux = http.NewServeMux()
	w := Register(h.mux, h.store, nil)
	calls := 0
	w.OnStockAdded = func(code string) {
		var n int
		if err := h.store.OLTP.Reader.QueryRow(`SELECT count(*) FROM workbench_watch_item WHERE instrument_code=? AND active=1`, code).Scan(&n); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		calls++
	}
	add := func() any {
		return h.post(t, "/api/workbench/watch/items", map[string]any{"instrument_code": "600000.SH"}, http.StatusCreated)
	}
	id := stringValue(t, mapValue(t, add(), "item", "id"))
	add()
	if calls != 1 {
		t.Fatal(calls)
	}
	h.post(t, "/api/workbench/watch/items/"+id+"/remove", nil, http.StatusOK)
	add()
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestWatchLifecycleAndResearch(t *testing.T) {
	h := newHarness(t)
	added := h.post(t, "/api/workbench/watch/items", map[string]any{
		"instrument_code": "600000.SH", "note": "测试自选",
	}, http.StatusCreated)
	item := mapValue(t, added, "item")
	itemID := stringValue(t, mapValue(t, item, "id"))
	if got := mapValue(t, item, "instrument_name"); got != "浦发银行" {
		t.Fatalf("watch instrument_name = %v", got)
	}
	if got := mapValue(t, item, "quote", "date"); got != "2025-01-02" {
		t.Fatalf("watch quote date = %v", got)
	}
	boards := arrayValue(t, mapValue(t, item, "boards"))
	if len(boards) != 1 || mapValue(t, boards[0], "code") != "881001.SH" {
		t.Fatalf("watch boards = %#v", boards)
	}
	if mapValue(t, item, "change_pct_60d") == nil {
		t.Fatal("watch change_pct_60d is nil after 61 daily bars")
	}
	list := arrayValue(t, h.get(t, "/api/workbench/watch"))
	if len(list) != 1 {
		t.Fatalf("watch list = %d", len(list))
	}
	daily := h.post(t, "/api/workbench/watch/items/"+itemID+"/daily", map[string]any{
		"enabled": true, "agent_ids": []string{"101"},
	}, http.StatusOK)
	if got := mapValue(t, daily, "daily_enabled"); got != true {
		t.Fatalf("daily_enabled = %v", got)
	}
	run := h.post(t, "/api/workbench/watch/items/"+itemID+"/run", map[string]any{
		"date": "2025-01-02", "agent_ids": []string{"101"}, "question": "趋势如何",
		"rerun_token": "rerun-token-123",
	}, http.StatusCreated)
	runID := stringValue(t, mapValue(t, run, "run_id"))
	if runID == "" {
		t.Fatal("watch run_id empty")
	}
	history := arrayValue(t, h.get(t, "/api/workbench/watch/items/"+itemID+"/history"))
	if len(history) != 1 {
		t.Fatalf("watch history = %d", len(history))
	}
	if got := mapValue(t, history[0], "question"); got != "趋势如何" {
		t.Fatalf("history question = %v", got)
	}
	retry := h.post(t, "/api/workbench/watch/runs/"+runID+"/retry", nil, http.StatusCreated)
	if got := mapValue(t, retry, "run_id"); got != runID {
		t.Fatalf("watch retry run_id = %v", got)
	}
	due := h.post(t, "/api/workbench/watch/due", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	if got := mapValue(t, due, "date"); got != "2025-01-02" {
		t.Fatalf("watch due date = %v", got)
	}
	removed := h.post(t, "/api/workbench/watch/items/"+itemID+"/remove", nil, http.StatusOK)
	if got := mapValue(t, removed, "active"); got != false {
		t.Fatalf("removed active = %v", got)
	}
	all := arrayValue(t, h.get(t, "/api/workbench/watch?include_removed=1"))
	if len(all) != 1 || mapValue(t, all[0], "active") != false {
		t.Fatalf("include_removed list = %#v", all)
	}
}

func TestPoolLifecycleReviewAndConfirm(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO agent_version
		(id, agent_id, version_no, tools, created_at) VALUES (201, 101, 1, '[]', ?)`,
		nowISO(time.Now())); err != nil {
		t.Fatalf("insert agent_version: %v", err)
	}
	sourceID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success",
		Artifacts: []any{map[string]any{
			"kind": branchArtifactKind, "business_key": "sector:pool-source",
			"slots": map[string]any{"201": map[string]any{
				"agent_id": "101", "agent_version_id": "201", "status": "success",
				"output": map[string]any{"instruments": []any{map[string]any{"code": "600000.SH"}}},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("insert source run: %v", err)
	}
	submissionContent := `{"candidates":[{"code":"600000.SH","board_code":"881001.SH","reason":"趋势确认","evidence_refs":["market_bar:600000.SH:2025-01-02"],"indicators":[{"name":"MA20","value":"10.5","unit":"元","observed_at":"2025-01-02","evidence_ref":"market_bar:600000.SH:2025-01-02"}],"entry":{"target_date":"2025-01-03","status":"待触发","price_zone":"10-11","condition":"站上均线","invalidation":"跌破支撑"}}]}` + strings.Repeat(" ", 5000)
	storedContent, _, err := h.store.Blobs.MaybeOffload(submissionContent, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload pool submission: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO task_submission
		(run_id, task_code, branch_id, stage, schema_version, version_no, content, received_at)
		VALUES (?, 'workbench_sector_analysis', 'agent:101', 'sector_candidates', 'v1', 1, ?, ?)`,
		sourceID, storedContent, nowISO(time.Now())); err != nil {
		t.Fatalf("insert submission: %v", err)
	}
	added := h.post(t, "/api/workbench/pool/entries", map[string]any{
		"instrument_code": "600000.SH", "agent_id": "101", "agent_version_id": "201",
		"source_run_id": strconvFormat(sourceID), "board_code": "881001.SH",
		"entry_date": "2025-01-02", "evidence": "趋势确认", "invalidation": "跌破支撑",
	}, http.StatusCreated)
	entryID := stringValue(t, mapValue(t, added, "id"))
	page := h.get(t, "/api/workbench/pool?page=1&page_size=20")
	items := arrayValue(t, mapValue(t, page, "items"))
	if len(items) != 1 {
		t.Fatalf("pool items = %d", len(items))
	}
	sources := arrayValue(t, mapValue(t, items[0], "sources"))
	if len(sources) != 1 {
		t.Fatalf("pool sources = %d", len(sources))
	}
	if got := mapValue(t, sources[0], "evidence_detail", "reason"); got != "趋势确认" {
		t.Fatalf("evidence detail reason = %v", got)
	}
	review := h.post(t, "/api/workbench/pool/entries/"+entryID+"/review",
		map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	reviewID := stringValue(t, mapValue(t, review, "run_id"))
	if got := mapValue(t, review, "in_flight"); got != true {
		t.Fatalf("entry review in_flight = %v", got)
	}
	view := h.get(t, "/api/workbench/pool/entries/"+entryID+"/reviews")
	if got := mapValue(t, view, "action"); got != "in_flight" {
		t.Fatalf("entry review action = %v", got)
	}
	handover := h.post(t, "/api/workbench/pool/entries/"+entryID+"/handover", nil, http.StatusOK)
	if got := mapValue(t, handover, "review_owner"); got != "source_agent" {
		t.Fatalf("handover review_owner = %v", got)
	}
	invalidated := h.post(t, "/api/workbench/pool/entries/"+entryID+"/invalidate",
		map[string]any{"reason": "条件失效"}, http.StatusOK)
	if got := mapValue(t, invalidated, "status"); got != "invalidated" {
		t.Fatalf("invalidate status = %v", got)
	}
	removed := h.post(t, "/api/workbench/pool/instruments/000001.SZ/remove", nil, http.StatusNotFound)
	_ = removed

	run := h.post(t, "/api/workbench/pool/review", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	poolRunID := stringValue(t, mapValue(t, run, "run_id"))
	if poolRunID == "" {
		t.Fatal("pool review run_id empty")
	}
	retry := h.post(t, "/api/workbench/pool/review/retry", map[string]any{
		"run_id": poolRunID, "date": "2025-01-02",
	}, http.StatusCreated)
	if got := mapValue(t, retry, "run_id"); got != poolRunID {
		t.Fatalf("pool retry run_id = %v", got)
	}
	confirmStatus, confirm, _ := h.do(t, http.MethodPost,
		"/api/workbench/pool/entries/"+entryID+"/reviews/"+reviewID+"/confirm-invalidation", nil)
	if confirmStatus != http.StatusConflict {
		t.Fatalf("confirm queued suggestion = %d: %v", confirmStatus, confirm)
	}
}

func TestSectorsRadarMembersAnalyzeAndRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument
		(id, code, name, kind, lifecycle_status) VALUES (30, '885000.SH', '测试概念', 'concept', 'active')`); err != nil {
		t.Fatalf("insert concept instrument: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_concept
		(id, source, source_code, instrument_id, name, status, created_at, updated_at)
		VALUES (1, 'hithink', 'C001', 30, '测试概念', 'active', ?, ?)`,
		nowISO(time.Now()), nowISO(time.Now())); err != nil {
		t.Fatalf("insert market_concept: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_concept_snapshot
		(id, concept_id, observed_at, available_at, effective_date, member_count, created_at)
		VALUES (1, 1, ?, ?, '2025-01-02', 1, ?)`,
		"2024-12-31T00:00:00Z", "2024-12-31T00:00:00Z", nowISO(time.Now())); err != nil {
		t.Fatalf("insert concept snapshot: %v", err)
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_concept_snapshot_member
		(id, snapshot_id, member_instrument_id) VALUES (1, 1, 10)`); err != nil {
		t.Fatalf("insert concept member: %v", err)
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_dragon_tiger_entry
		(id, trade_date, dataset_type, instrument_id) VALUES (1, '2025-01-02', 'all', 10), (2, '2025-01-02', 'hot_money', NULL)`); err != nil {
		t.Fatalf("insert dragon tiger entries: %v", err)
	}
	coverage := h.get(t, "/api/workbench/sectors?date=2025-01-02")
	if got := mapValue(t, coverage, "summary", "total"); int(got.(float64)) < 1 {
		t.Fatalf("sector coverage summary = %v", got)
	}
	radar := h.get(t, "/api/workbench/sector-radar?date=2025-01-02")
	industries := arrayValue(t, mapValue(t, radar, "industries"))
	if len(industries) != 1 {
		t.Fatalf("industries = %d", len(industries))
	}
	if got := mapValue(t, industries[0], "board_code"); got != "881001.SH" {
		t.Fatalf("industry board_code = %v", got)
	}
	if got := mapValue(t, radar, "concepts", "catalog_count"); int(got.(float64)) != 1 {
		t.Fatalf("concept catalog_count = %v", got)
	}
	conceptBoards := arrayValue(t, mapValue(t, radar, "concept_boards"))
	if len(conceptBoards) != 1 {
		t.Fatalf("concept boards = %d", len(conceptBoards))
	}
	members := h.get(t, "/api/workbench/sector-members?code=881001.SH&date=2025-01-02")
	if got := mapValue(t, members, "summary", "total"); int(got.(float64)) != 1 {
		t.Fatalf("members total = %v", got)
	}
	memberRows := arrayValue(t, mapValue(t, members, "members"))
	if got := mapValue(t, memberRows[0], "effective_from"); got != "2024-01-01" {
		t.Fatalf("member effective_from = %v", got)
	}
	conceptMembers := h.get(t, "/api/workbench/sector-members?code=885000.SH&date=2025-01-02")
	if got := mapValue(t, conceptMembers, "board_type"); got != "concept" {
		t.Fatalf("concept members board_type = %v", got)
	}

	w := &Workbench{store: h.store}
	if ids, err := w.sectorDragonSet(ctx, "2025-01-02"); err != nil || len(ids) != 1 || !ids[10] {
		t.Fatalf("stock-linked dragon tiger entries = %v, err %v", ids, err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO agent_version
		(id, agent_id, version_no, tools, created_at) VALUES (301, 201, 1, '["submit_sector_selection"]', ?)`,
		nowISO(time.Now())); err != nil {
		t.Fatalf("insert sector agent_version: %v", err)
	}
	if _, err := h.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO job_definition
		(id, code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only)
		VALUES (900, 'workbench_sector_analysis', '板块分析与筛选', '0 18 * * *', 'analysis', '{"agents":["201"]}', 1, ?, ?, 1)`,
		nowISO(time.Now()), nowISO(time.Now())); err != nil {
		t.Fatalf("insert sector job definition: %v", err)
	}
	analyze := h.post(t, "/api/workbench/sectors/analyze", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	if got := mapValue(t, analyze, "date"); got != "2025-01-02" {
		t.Fatalf("analyze date = %v", got)
	}
	runs := arrayValue(t, h.get(t, "/api/workbench/sectors/runs?date=2025-01-02"))
	if len(runs) < 1 {
		t.Fatalf("sector runs = %d", len(runs))
	}
	resume := h.post(t, "/api/workbench/sectors/runs/"+stringValue(t, mapValue(t, analyze, "run_id"))+"/resume-pool", nil, http.StatusOK)
	if _, ok := resume.(map[string]any)["patched_slots"]; !ok {
		t.Fatalf("resume-pool response = %#v", resume)
	}
}

func TestResearchAndAttention(t *testing.T) {
	h := newHarness(t)
	added := h.post(t, "/api/workbench/attention/change", map[string]any{
		"action": "add", "object_type": "stock", "code": "600000.SH", "note": "进入关注",
	}, http.StatusCreated)
	attentionRunID := stringValue(t, mapValue(t, added, "run_id"))
	attentionVersionID := stringValue(t, mapValue(t, added, "version_id"))
	if got := mapValue(t, added, "revision"); int(got.(float64)) != 1 {
		t.Fatalf("attention revision = %v", got)
	}
	page := h.get(t, "/api/workbench/attention?limit=20&offset=0")
	if got := mapValue(t, page, "total"); int(got.(float64)) != 1 {
		t.Fatalf("attention total = %v", got)
	}
	detail := h.get(t, "/api/workbench/attention/stock/600000.SH")
	if got := mapValue(t, detail, "status"); got != "active" {
		t.Fatalf("attention detail status = %v", got)
	}
	history := arrayValue(t, h.get(t, "/api/workbench/attention/stock/600000.SH/history"))
	if len(history) != 1 {
		t.Fatalf("attention history = %d", len(history))
	}
	paused := h.post(t, "/api/workbench/attention/change", map[string]any{
		"action": "pause", "object_type": "stock", "code": "600000.SH", "expected_revision": 1,
	}, http.StatusOK)
	if got := mapValue(t, paused, "revision"); int(got.(float64)) != 2 {
		t.Fatalf("pause revision = %v", got)
	}
	h.post(t, "/api/workbench/attention/change", map[string]any{
		"action": "resume", "object_type": "stock", "code": "600000.SH", "expected_revision": 2,
	}, http.StatusOK)

	bigSummary := strings.Repeat("盈利修复", 2000)
	saved := h.post(t, "/api/workbench/research/save", map[string]any{
		"object_type": "stock", "code": "600000.SH", "target_date": "2025-01-02",
		"research_type": "cyclical", "type_rationale": "价格周期驱动",
		"thesis": map[string]any{"summary": bigSummary, "cycle_path": []string{"补库"},
			"demand": "稳定", "financial": "改善", "valuation": "偏低"},
		"evidence": []any{
			map[string]any{"kind": "price", "ref": "market_bar:600000.SH:2025-01-02", "label": "收盘价"},
			map[string]any{"kind": "price", "ref": "market_bar:000001.SZ:2025-01-02", "label": "同业价格"},
		},
		"trigger": []string{"站上均线"}, "invalidation": []string{"跌破支撑"},
		"risks": []string{"行业下行"},
		"attention": map[string]any{
			"run_id": attentionRunID, "version_id": attentionVersionID,
		},
		"verification": map[string]any{
			"basis": "next_open_day", "window": "", "trigger_rules": []string{"站上均线"},
			"invalidation_rules": []string{"跌破支撑"}, "note": "等待次日",
		},
	}, http.StatusCreated)
	researchRunID := stringValue(t, mapValue(t, saved, "run_id"))
	researchVersionID := stringValue(t, mapValue(t, saved, "version_id"))
	if got := mapValue(t, saved, "status"); got != "verified" {
		t.Fatalf("research status = %v", got)
	}
	list := arrayValue(t, h.get(t, "/api/workbench/research?limit=20&offset=0&type=cyclical"))
	if len(list) != 1 {
		t.Fatalf("research list = %d", len(list))
	}
	version := h.get(t, "/api/workbench/research/"+researchRunID+"/"+researchVersionID)
	if got := mapValue(t, version, "schema"); got != researchSchema {
		t.Fatalf("research schema = %v", got)
	}
	if got := mapValue(t, version, "thesis", "summary"); got != bigSummary {
		t.Fatalf("research thesis summary was not resolved from offload")
	}
	var storedArtifacts string
	if err := h.store.OLTP.Reader.QueryRow("SELECT artifacts FROM job_run WHERE id = ?", researchRunID).Scan(&storedArtifacts); err != nil {
		t.Fatalf("read stored research artifacts: %v", err)
	}
	if !strings.HasPrefix(storedArtifacts, storage.BlobPrefix) {
		t.Fatalf("large research artifacts were not Zstd-offloaded")
	}
	verify := h.get(t, "/api/workbench/research/"+researchRunID+"/"+researchVersionID+"/verify")
	if got := mapValue(t, verify, "status"); got != "unverifiable" {
		t.Fatalf("research verify status = %v", got)
	}
	researchHistory := arrayValue(t, h.get(t, "/api/workbench/research/stock/600000.SH/history"))
	if len(researchHistory) != 1 {
		t.Fatalf("research history = %d", len(researchHistory))
	}
}

func TestResearchStructuredContractSpreadVerification(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument
		(id, code, name, kind, lifecycle_status) VALUES
		(40, 'CU2601.SH', '沪铜2601', 'futures', 'active'),
		(41, 'CU2602.SH', '沪铜2602', 'futures', 'active')`); err != nil {
		t.Fatalf("insert futures instruments: %v", err)
	}
	h.insertBar(t, 40, "CU2601.SH", "futures_day", "2025-01-03", "15:00", 72000, 1000, time.Date(2025, 1, 3, 7, 0, 0, 0, time.UTC))
	h.insertBar(t, 41, "CU2602.SH", "futures_day", "2025-01-03", "15:00", 73000, 1000, time.Date(2025, 1, 3, 7, 0, 0, 0, time.UTC))
	attention := h.post(t, "/api/workbench/attention/change", map[string]any{
		"action": "add", "object_type": "industry", "code": "885000.SH",
	}, http.StatusCreated)
	saved := h.post(t, "/api/workbench/research/save", map[string]any{
		"object_type": "industry", "code": "885000.SH", "target_date": "2025-01-02",
		"research_type": "cyclical", "type_rationale": "铜价周期",
		"thesis": map[string]any{"summary": "铜价升水"},
		"evidence": []any{
			map[string]any{"kind": "commodity", "ref": "market_bar:CU2601.SH:2025-01-03", "label": "锚定合约"},
			map[string]any{"kind": "commodity", "ref": "market_bar:CU2602.SH:2025-01-03", "label": "近月合约"},
		},
		"trigger": []string{"升水扩大"}, "invalidation": []string{"升水收敛"},
		"attention": map[string]any{
			"run_id":     stringValue(t, mapValue(t, attention, "run_id")),
			"version_id": mapValue(t, attention, "version_id"),
		},
		"verification": map[string]any{
			"basis": "next_open_day", "window": "", "trigger_rules": []string{"升水扩大"},
			"invalidation_rules": []string{"升水收敛"},
			"rule_spec": map[string]any{
				"kind": "contract_spread", "anchor_contract": "CU2601.SH",
				"near_contract": "CU2602.SH", "anchor_trigger_above": 70000,
				"premium_trigger_above": 500, "anchor_invalid_below": 65000,
				"premium_invalid_below": 0,
			},
		},
	}, http.StatusCreated)
	runID := mapValue(t, saved, "run_id")
	versionID := mapValue(t, saved, "version_id")
	verify := h.get(t, "/api/workbench/research/"+stringValue(t, runID)+"/"+stringValue(t, versionID)+"/verify")
	if got := mapValue(t, verify, "status"); got != "triggered" {
		t.Fatalf("contract spread status = %v: %#v", got, verify)
	}
	checks := arrayValue(t, mapValue(t, verify, "checks"))
	if len(checks) != 2 {
		t.Fatalf("contract spread checks = %d", len(checks))
	}
}

func TestResearchStructuredPeriodicReportVerification(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	periods := []struct {
		id      int
		period  string
		asOf    string
		revenue float64
		profit  float64
		cash    float64
	}{
		{1, "2024-03-31", "2024-04-30", 100, 10, 20},
		{2, "2024-06-30", "2024-08-30", 120, 20, 25},
		{3, "2023-06-30", "2023-08-30", 110, 15, 10},
	}
	for _, item := range periods {
		if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO fundamental_snapshot
			(id, instrument_id, as_of_date, report_period, revenue, net_profit,
			 operating_cashflow, source, raw_summary, created_at)
			VALUES (?, 10, ?, ?, ?, ?, ?, 'fuyao', ?, ?)`,
			item.id, mustDate(t, item.asOf), mustDate(t, item.period),
			item.revenue, item.profit, item.cash,
			`{"period":"cumulative","fiscal_period":"H1","disclosure_date_basis":"announcement","statement_scope":"consolidated"}`,
			time.Now()); err != nil {
			t.Fatalf("insert fundamental %s: %v", item.period, err)
		}
	}
	attention := h.post(t, "/api/workbench/attention/change", map[string]any{
		"action": "add", "object_type": "stock", "code": "600000.SH",
	}, http.StatusCreated)
	saved := h.post(t, "/api/workbench/research/save", map[string]any{
		"object_type": "stock", "code": "600000.SH", "target_date": "2024-06-30",
		"research_type": "growth", "type_rationale": "业绩恢复",
		"thesis": map[string]any{"summary": "利润增长"},
		"evidence": []any{
			map[string]any{"kind": "financial", "ref": "fundamental_snapshot:1", "label": "锚定财报"},
			map[string]any{"kind": "financial", "ref": "fundamental_snapshot:2", "label": "新财报"},
		},
		"trigger": []string{"利润增长"}, "invalidation": []string{"利润下降"},
		"attention": map[string]any{
			"run_id":     stringValue(t, mapValue(t, attention, "run_id")),
			"version_id": mapValue(t, attention, "version_id"),
		},
		"verification": map[string]any{
			"basis": "next_report", "window": "下一报告期",
			"trigger_rules": []string{"利润增长"}, "invalidation_rules": []string{"利润下降"},
			"rule_spec": map[string]any{
				"kind": "periodic_report", "anchor_report_period": "2024-03-31",
				"anchor_as_of": "2024-04-30",
			},
		},
	}, http.StatusCreated)
	runID := stringValue(t, mapValue(t, saved, "run_id"))
	versionID := stringValue(t, mapValue(t, saved, "version_id"))
	verify := h.get(t, "/api/workbench/research/"+runID+"/"+versionID+"/verify")
	if got := mapValue(t, verify, "status"); got != "triggered" {
		t.Fatalf("periodic report status = %v: %#v", got, verify)
	}
	checks := arrayValue(t, mapValue(t, verify, "checks"))
	if len(checks) != 4 {
		t.Fatalf("periodic checks = %d", len(checks))
	}
}

func TestBlobOffloadAndSnapshotMissingErrors(t *testing.T) {
	h := newHarness(t)
	status, value, _ := h.do(t, http.MethodGet, "/api/workbench/analysis/snapshots/9999", nil)
	if status != http.StatusNotFound {
		t.Fatalf("missing snapshot status = %d: %v", status, value)
	}
	status, value, _ = h.do(t, http.MethodGet, "/api/workbench/readiness?date=not-a-date", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad readiness date status = %d: %v", status, value)
	}
}

func TestTriggerFuncHook(t *testing.T) {
	t.Setenv("WORKBENCH_MODE", "takeover")
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer store.Close()
	if _, err := store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_trading_day (trade_date,is_open) VALUES ('2025-01-02',true)`); err != nil {
		t.Fatal(err)
	}
	var gotKind string
	mux := http.NewServeMux()
	Register(mux, store, func(_ context.Context, kind string, params map[string]any) (any, error) {
		gotKind = kind
		return map[string]any{"run_id": "99", "status": "queued", "params": params}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/api/workbench/analysis/market/trigger",
		strings.NewReader(`{"mode":"postclose_rerun","target_date":"2025-01-02"}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("trigger status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if gotKind != "analysis.trigger" {
		t.Fatalf("trigger kind = %s", gotKind)
	}
}

func TestSQLiteHelpers(t *testing.T) {
	h := newHarness(t)
	var value int
	if err := h.store.OLTP.Reader.QueryRow("SELECT COUNT(*) FROM market_board").Scan(&value); err != nil {
		t.Fatalf("sqlite query: %v", err)
	}
	if value == 0 {
		t.Fatal("market_board seed missing")
	}
	if _, err := h.store.OLTP.Writer.Exec("INSERT INTO agent (name, status) VALUES ('a', 'enabled')"); err != nil {
		t.Fatalf("sqlite write: %v", err)
	}
	var one int
	if err := h.store.OLAP.DB.QueryRow("SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("duckdb query: %v", err)
	}
}

func TestInstanceUsesEffectiveCronFlag(t *testing.T) {
	t.Setenv("WORKBENCH_SCHEDULER", "on")
	enabled := false
	w := &Workbench{CronEnabled: &enabled}
	inst, err := w.instance(nil, nil)
	if err != nil || inst.(map[string]any)["scheduler"].(map[string]any)["running"] != false {
		t.Fatal(inst, err)
	}
}

func TestWorkbenchParityFixes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}

	// 1. WORKBENCH_SCHEDULER=off reflected in /api/workbench/instance
	t.Setenv("WORKBENCH_SCHEDULER", "off")
	inst := h.get(t, "/api/workbench/instance")
	if got := mapValue(t, inst, "scheduler", "running"); got != false {
		t.Fatalf("scheduler.running with WORKBENCH_SCHEDULER=off = %v, want false", got)
	}
	if got := mapValue(t, inst, "scheduler", "declared"); got != "off" {
		t.Fatalf("scheduler.declared = %v, want off", got)
	}

	// 2. Empty sector_today returns structured unpublished object & pool_review includes counts:nil
	briefing := h.get(t, "/api/workbench/home/briefing?date=2025-01-02")
	if got := mapValue(t, briefing, "sector_today", "status"); got != "unpublished" {
		t.Fatalf("empty sector_today.status = %v, want unpublished", got)
	}
	if got := mapValue(t, briefing, "sector_today", "reason"); got != "no_run" {
		t.Fatalf("empty sector_today.reason = %v, want no_run", got)
	}
	poolReview := mapValue(t, briefing, "daily_results", "pool_review").(map[string]any)
	if counts, exists := poolReview["counts"]; !exists || counts != nil {
		t.Fatalf("missing pool_review counts = (%v, %v), want (nil, true)", counts, exists)
	}

	// 3. sector_today deduplicates candidates by code and caps unique boards at 3
	_, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: "2025-01-02", TriggerKind: "manual", Status: "success",
		Formal: true,
		Artifacts: []any{map[string]any{
			"kind": branchArtifactKind, "business_key": "sector:parity",
			"slots": map[string]any{
				"1": map[string]any{
					"status": "success",
					"output": map[string]any{
						"instruments": []any{
							map[string]any{"code": "600000.SH"},
							map[string]any{"code": "000001.SZ"},
						},
						"sectors": []any{
							map[string]any{"board_code": "881001.SH", "board_name": "银行"},
							map[string]any{"board_code": "881002.SH", "board_name": "证券"},
						},
					},
				},
				"2": map[string]any{
					"status": "success",
					"output": map[string]any{
						"instruments": []any{
							map[string]any{"code": "600000.SH"}, // duplicate across branches
						},
						"sectors": []any{
							map[string]any{"board_code": "881001.SH", "board_name": "银行"}, // duplicate
							map[string]any{"board_code": "881003.SH", "board_name": "保险"},
							map[string]any{"board_code": "881004.SH", "board_name": "多元金融"},
						},
					},
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("insert sector run: %v", err)
	}
	briefing = h.get(t, "/api/workbench/home/briefing?date=2025-01-02")
	if got := int(mapValue(t, briefing, "sector_today", "candidates").(float64)); got != 2 {
		t.Fatalf("sector_today.candidates = %d, want 2 (deduped)", got)
	}
	boards := arrayValue(t, mapValue(t, briefing, "sector_today", "boards"))
	if len(boards) != 3 {
		t.Fatalf("sector_today.boards len = %d, want 3 (capped & deduped)", len(boards))
	}
}

func TestHomeIndicesRelayPostCloseAndFallback(t *testing.T) {
	h := newHarness(t)

	// Seeded market has daily bars up to 2025-01-02 (prev close 3000 for 000001.SH) and trading day 2025-01-03.
	// Simulate 2025-01-03 15:30 Beijing time (after close, no 2025-01-03 daily bar in DuckDB).
	origNow := homeNowFunc
	origRelay := relayIndexQuotesFn
	t.Cleanup(func() {
		homeNowFunc = origNow
		relayIndexQuotesFn = origRelay
	})

	postClose := time.Date(2025, 1, 3, 15, 30, 0, 0, beijingLocation())
	homeNowFunc = func() time.Time { return postClose }

	t.Run("post-close missing today bar triggers relay and overlays without writing DuckDB", func(t *testing.T) {
		var called int
		var gotForce bool
		snapAt := time.Date(2025, 1, 3, 15, 0, 0, 0, beijingLocation())
		prevCloseSH := 3000.0
		relayIndexQuotesFn = func(_ context.Context, _ *storage.Store, codes []string, forceRefresh bool) datasource.RelayResult[string, datasource.SnapshotQuote] {
			called++
			gotForce = forceRefresh
			return datasource.RelayResult[string, datasource.SnapshotQuote]{
				Items: map[string]datasource.SnapshotQuote{
					"000001.SH": {
						Code:           "000001.SH",
						TradeDate:      "2025-01-03",
						Close:          3060.0,
						PrevClose:      &prevCloseSH,
						TimestampMs:    snapAt.UnixMilli(),
						TimestampKnown: true,
					},
				},
				Meta: datasource.RelayMeta{
					Source:    "hithink",
					AsOf:      snapAt.Format(time.RFC3339),
					FetchedAt: postClose.Format(time.RFC3339),
					Freshness: datasource.FreshnessLive,
				},
			}
		}

		resp := h.get(t, "/api/workbench/home/indices?refresh=1")
		if called != 1 {
			t.Fatalf("relay called = %d, want 1", called)
		}
		if !gotForce {
			t.Fatalf("forceRefresh = false, want true")
		}
		indices := arrayValue(t, mapValue(t, resp, "indices"))
		if len(indices) == 0 {
			t.Fatalf("expected non-empty indices")
		}
		first := asMap(indices[0])
		if got := asString(first["bar_date"]); got != "2025-01-03" {
			t.Fatalf("bar_date = %q, want 2025-01-03", got)
		}
		if got := first["price"].(float64); got != 3060.0 {
			t.Fatalf("price = %v, want 3060.0", got)
		}
		if first["change_pct"] == nil || first["change_pct"].(float64) != 2.0 {
			t.Fatalf("change_pct = %v, want 2.0", first["change_pct"])
		}
		if got := asString(first["price_source"]); got != "close" {
			t.Fatalf("price_source = %q, want close", got)
		}
		if got := asString(first["gap"]); !strings.Contains(got, "实时中转") {
			t.Fatalf("gap = %q, want source note containing 实时中转", got)
		}
		if got := asString(mapValue(t, resp, "status", "state")); got != "ok" {
			t.Fatalf("status.state = %q, want ok", got)
		}

		// Verify DuckDB was NOT written with 2025-01-03 bar.
		var cnt int
		if err := h.store.OLAP.DB.QueryRow(`SELECT COUNT(*) FROM market_bar WHERE bar_date = CAST('2025-01-03' AS DATE)`).Scan(&cnt); err != nil {
			t.Fatalf("query market_bar: %v", err)
		}
		if cnt != 0 {
			t.Fatalf("market_bar 2025-01-03 count = %d, want 0 (relay must not write DuckDB)", cnt)
		}
	})

	t.Run("relay fallback degrades smoothly to latest local close without breaking briefing", func(t *testing.T) {
		relayIndexQuotesFn = func(_ context.Context, _ *storage.Store, _ []string, _ bool) datasource.RelayResult[string, datasource.SnapshotQuote] {
			return datasource.RelayResult[string, datasource.SnapshotQuote]{
				Items: map[string]datasource.SnapshotQuote{},
				Meta: datasource.RelayMeta{
					Source:    "hithink",
					Freshness: datasource.FreshnessFallback,
					Warning:   "upstream timeout",
				},
			}
		}

		briefing := h.get(t, "/api/workbench/home/briefing")
		if got := asString(mapValue(t, briefing, "blocks", "indices", "state")); got != "ok" {
			t.Fatalf("blocks.indices.state = %q, want ok", got)
		}
		msg := asString(mapValue(t, briefing, "blocks", "indices", "message"))
		if !strings.Contains(msg, "2025-01-02") || !strings.Contains(msg, "upstream timeout") {
			t.Fatalf("blocks.indices.message = %q, want fallback notice with local date and warning", msg)
		}
		indices := arrayValue(t, mapValue(t, briefing, "indices"))
		first := asMap(indices[0])
		if got := asString(first["bar_date"]); got != "2025-01-02" {
			t.Fatalf("fallback bar_date = %q, want 2025-01-02", got)
		}
		if got := first["price"].(float64); got != 3000.0 {
			t.Fatalf("fallback price = %v, want 3000.0", got)
		}
	})
}
