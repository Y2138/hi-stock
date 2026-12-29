package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

func TestMarketNativeFrozenProjection(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-01-05T09:00:00Z")
	f := marketFacts{AsOf: at, Cutoff: at, TradeDate: "2026-01-05", ForDate: "2026-01-06", ResearchVersion: "fixture", Indices: []marketBar{{Code: marketCore[0], Close: 105}}, History: []marketBar{
		{Code: marketCore[0], Date: "2026-01-05", Freq: "day", At: at, Close: 106, Ref: "not-history"},
		{Code: marketCore[0], Date: "2026-01-05", Freq: "day", At: at, Close: 108, Ref: "today-close"},
		{Code: marketCore[0], Date: "2026-01-02", Freq: "day", At: at.Add(time.Hour), Close: 107, Ref: "late"},
		{Code: marketCore[0], Date: "2026-01-03", Freq: "day", At: at.Add(-time.Hour), Close: 104, Ref: "bar"},
		{Code: marketCore[0], Date: "2026-01-02", Freq: "day", At: at.Add(-time.Hour), Close: 102, Ref: "older-bar"},
		{Code: "600000.SH", Date: "2026-01-02", Freq: "day", At: at.Add(-time.Hour), Close: 10, Ref: "wrong-kind"},
		{Code: marketCore[0], Date: "2026-01-02", Freq: "30m", At: at.Add(-time.Hour), Close: 103, Ref: "intraday"},
	}}
	byName := map[string]llm.ToolHandler{}
	for _, tool := range marketNativeTables(f) {
		byName[tool.Spec.Name] = tool.Handler
	}
	if len(byName) != 2 {
		t.Fatal(len(byName))
	}
	before := marketJSONString(f)
	for name, args := range map[string]string{"read_market_bars": `{}`, "query_market": `{"kind":"breadth"}`} {
		out, err := byName[name](t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		value, ok := out.(llm.EvidenceResult)
		if !ok || !value.AsOf.Equal(at) || !value.AvailableAt.Equal(at) || value.Source != "frozen.market_facts" {
			t.Fatal(name, value)
		}
		raw := marketJSONString(value.Payload)
		if strings.Contains(raw, "not-history") || strings.Contains(raw, "late") || strings.Contains(raw, "600000") || strings.Contains(raw, "wrong-kind") || strings.Contains(raw, "intraday") {
			t.Fatal(raw)
		}
		if name == "read_market_bars" && !strings.Contains(raw, "bar") {
			t.Fatal(raw)
		}
		if name == "query_market" && !strings.Contains(raw, "缺可引用的市场广度") {
			t.Fatal(raw)
		}
	}
	for _, query := range []string{`{"codes":["600000.SH"]}`, `{"out-of-scope":true}`} {
		if _, err := byName["read_market_bars"](t.Context(), json.RawMessage(query)); err == nil {
			t.Fatal(query)
		}
	}
	if before != marketJSONString(f) {
		t.Fatal("frozen market facts mutated")
	}
	for _, tool := range marketNativeTables(f) {
		if !tool.FrozenProjection || tool.Version != "research.v1" && tool.Version != "market.frozen-bars.v2" {
			t.Fatal(tool.Spec.Name, tool.Version, tool.FrozenProjection)
		}
	}
	out, err := byName["read_market_bars"](t.Context(), json.RawMessage(`{"codes":["000001.SH"],"days":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := out.(llm.EvidenceResult); !ok || value.DataVersion != "market.frozen-bars.v2" || !strings.Contains(marketJSONString(value.Payload), `"ref":"bar"`) || strings.Contains(marketJSONString(value.Payload), "older-bar") {
		t.Fatal(out)
	}
	filtered, err := byName["read_market_bars"](t.Context(), json.RawMessage(`{"codes":["000001.SH"],"days":2,"through":"2026-01-02"}`))
	if err != nil || !strings.Contains(marketJSONString(filtered), `"refs":["older-bar"]`) {
		t.Fatal(filtered, err)
	}
	for _, bad := range []string{`{"days":0}`, `{"through":"2026-01-05"}`, `{"through":"not-a-day"}`} {
		if _, err := byName["read_market_bars"](t.Context(), json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := byName["read_market_bars"](t.Context(), json.RawMessage(`{"codes":["000001.SH","000001.SH"],"days":1}`)); err == nil {
		t.Fatal("duplicate codes accepted")
	}
	if before != marketJSONString(f) {
		t.Fatal("frozen market facts mutated")
	}
}

// This local fake OpenAI model exercises the real original market entry point
// through frozen sources, calculation, verification, correction and publication.
// It uses no live model, runtime db, or external network service.
func TestMarketNativeResearchSubmissionAndPublication(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns the isolated calculation engine")
	}
	for _, mode := range []string{"postclose", "preopen", "recap", "intraday"} {
		t.Run(mode, func(t *testing.T) { marketNativeRoundTrip(t, mode) })
	}
}

func marketNativeRoundTrip(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "0")
	ctx := context.Background()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at, _ := time.Parse(time.RFC3339, "2026-01-05T09:00:00Z")
	preopen := mode == "preopen"
	intraday := mode == "intraday"
	if preopen {
		at = time.Date(2026, 1, 5, 8, 30, 0, 0, marketTZ)
	} else if intraday {
		at = time.Date(2026, 1, 5, 10, 30, 0, 0, marketTZ)
	}
	tradingDays := []string{"2026-01-02", "2026-01-05", "2026-01-06"}
	if preopen {
		// 上一交易日供盘前指数及前收使用；更早一日供历史计算，均在盘前截止前采集。
		tradingDays = append(tradingDays, "2025-12-31")
	}
	for _, date := range tradingDays {
		if _, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_trading_day(trade_date,is_open,source,fetched_at) VALUES (?::DATE,true,'fixture','2026-01-01T00:00:00Z')`, date); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range marketFive {
		if _, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,name,kind) VALUES (?,?,?,'index')`, i+1, c, c); err != nil {
			t.Fatal(err)
		}
		stamps := []struct {
			date, fetchedAt string
			close           float64
			prevClose       float64
		}{
			{"2026-01-02", "2026-01-05T09:00:00Z", 101, 100},
			{"2026-01-05", "2026-01-05T09:00:00Z", 105, 101},
		}
		if preopen {
			// 目标日尚无完成日线；前两日均在 15:00 收盘后、盘前截止前采集。
			stamps = []struct {
				date, fetchedAt string
				close           float64
				prevClose       float64
			}{
				{"2025-12-31", "2025-12-31T08:00:00Z", 101, 100},
				{"2026-01-02", "2026-01-02T08:00:00Z", 105, 100},
			}
		}
		for _, stamp := range stamps {
			if _, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,fetched_at,open,high,low,close,prev_close,volume,turnover,adjustment) VALUES (?,'day',?::DATE,?::TIMESTAMPTZ,?::TIMESTAMPTZ,100,110,95,?,?,1,1,'none')`, i+1, stamp.date, stamp.date+"T06:00:00Z", stamp.fetchedAt, stamp.close, stamp.prevClose); err != nil {
				t.Fatal(err)
			}
		}
	}
	r := marketRun{id: 88, kind: mode, phase: mode, date: "2026-01-05", trigger: "manual", scope: "native-fixture", policy: "none", attempt: 1, at: at, cutoff: at, evidenceCutoff: at}
	day := r.date
	code := "market_postclose_expectation" // intraday 也通过原盘后 entry 进入。
	if mode == "preopen" {
		code = "market_preopen_adjust"
	} else if mode == "recap" {
		code = "market_postclose_review"
	}
	mu := sync.Mutex{}
	var calls, checks atomic.Int32
	var input, output, bound string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages   []llm.Message
			Tools      []marketTestTool
			ToolChoice json.RawMessage `json:"tool_choice"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) == 0 || len(req.Messages) == 0 || len(req.Tools[0].Function.Parameters) == 0 {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		name := req.Tools[0].Function.Name
		if replyNativeMarketCheck(w, req.Messages, req.Tools, &calls, &checks, &mu, &input, &output, &bound) {
			return
		}
		n := int(calls.Load())
		if mode == "postclose" || intraday {
			n-- // 首条 n=-1 是盘面解读，其后依次为四个指数。
		}
		args := marketSubmitFixtureJSON(mode, day, n, bound)
		var payload bytes.Buffer
		_ = json.NewEncoder(&payload).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{map[string]any{"id": fmt.Sprintf("receipt_%d", n), "type": "function", "function": map[string]any{"name": name, "arguments": args}}}}}}})
		_, _ = w.Write(payload.Bytes())
		calls.Add(1)
	}))
	defer server.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES (88,'fixture','openai-completions',?,'fixture-only',1)`, server.URL)
	exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES (88,88,'fixture',1)`)
	if preopen {
		// 临时库中与 #88 隔离的 legacy 正式盘后基线；供盘前通过 readFormalPrior 真实读取。
		priorAt := time.Date(2026, 1, 2, 18, 0, 0, 0, marketTZ)
		priorStamp := priorAt.UTC().Format(time.RFC3339Nano)
		var indices []any
		for _, index := range marketCore {
			indices = append(indices, map[string]any{"index_code": index, "scenarios": []any{
				testMarketScenario("base", 50), testMarketScenario("bull", 25), testMarketScenario("bear", 25),
			}})
		}
		artifact := storedMarketArtifact{
			Schema: marketExpectationSchema, Kind: "postclose", TargetDate: "2026-01-02", ForDate: "2026-01-05",
			Generator: "model", Formal: true, Version: "v87", Created: priorStamp, Indices: json.RawMessage(marketJSONString(indices)),
		}
		exec(`INSERT INTO job_definition(id,code,name) VALUES (87,'market_postclose_expectation','fixture postclose')`)
		exec(`INSERT INTO job_run(id,job_id,target_date,status,artifacts,created_at,finished_at) VALUES (87,87,'2026-01-02','partial',?,?,?)`, marketJSONString([]any{map[string]any{"expectation": artifact}}), priorStamp, priorStamp)
		if prior, err := readFormalPrior(ctx, s, "postclose", "2026-01-02", "2026-01-05", at); err != nil || prior.Version != "v87" || prior.RunID != 87 {
			t.Fatalf("seeded formal prior=%+v (%v)", prior, err)
		}
	}
	exec(`INSERT INTO job_definition(id,code,name) VALUES (88,?,?)`, code, mode)
	exec(`INSERT INTO job_run(id,job_id,target_date,status,analysis_at,evidence_anchor_at,evidence_cutoff_at,session_phase,evidence_scope_key,trigger_kind,attempt_count,formal,side_effect_policy,run_snapshot) VALUES (88,88,?,'running',?,?,?,?,?,'manual',1,0,'none',?)`, day, at.Format(time.RFC3339), at.Format(time.RFC3339), at.Format(time.RFC3339), mode, r.scope, `{"agents":[{"branch_id":"fixture","agent_id":88,"agent_version_id":88,"model_id":88,"prompt_content":"原研报提示","workflow":"原研判流程","tools":["market"]}]}`)
	if intraday {
		// 先把真实时点的冻结证据交给原 handler 经 freezeMarketFacts 回读，不触发实时采集。
		open, high, low, previous, turnover := 100.0, 110.0, 95.0, 101.0, 42.0
		f := marketFacts{
			AsOf: at, Cutoff: at, TradeDate: day, ForDate: day, Indices: []marketBar{}, History: []marketBar{}, Intraday: []marketBar{}, Messages: []marketMessage{}, Previous: []marketPrior{}, Gaps: []string{},
		}
		for _, index := range marketCore {
			f.Indices = append(f.Indices, marketBar{Code: index, Name: index, Date: day, Freq: "day", Ref: "market_bar:" + index + ":" + day, At: at, Open: &open, High: &high, Low: &low, Close: 105, PrevClose: &previous, Turnover: &turnover})
		}
		previousAt := time.Date(2026, 1, 2, 15, 0, 0, 0, marketTZ)
		availableAt := previousAt.Add(time.Hour)
		f.History = append(f.History, marketBar{Code: marketCore[0], Date: "2026-01-02", Freq: "day", Ref: "market_bar:" + marketCore[0] + ":2026-01-02", At: previousAt, AvailableAt: &availableAt, Close: 101})
		if err := writeMarketSnapshot(ctx, s, &r, f); err != nil {
			t.Fatal("intraday frozen snapshot:", err)
		}
	}
	md, err := NewMarketAnalysisHandlers(s)[code](ctx, 88, nil)
	if err != nil {
		t.Fatalf("original market handler: %v", err)
	}
	if !strings.Contains(md, "复盘已核路径") && mode == "recap" {
		t.Fatalf("missing published recap: %s", md)
	}
	t.Logf("mode=%s calls=%d checks=%d verified=%s", mode, calls.Load(), checks.Load(), bound)
	if calls.Load() != map[string]int32{"postclose": 5, "preopen": 4, "recap": 1, "intraday": 5}[mode] || checks.Load() != 3 {
		t.Fatalf("unexpected tool counts for %s: calls=%d checks=%d", mode, calls.Load(), checks.Load())
	}
	if preopen || intraday {
		query := `SELECT formal, sub_kind FROM analysis_run_index WHERE run_id=88 AND domain='market'`
		var formal int
		var publishedKind string
		if err := s.OLTP.Reader.QueryRowContext(ctx, query).Scan(&formal, &publishedKind); err != nil {
			t.Fatal(err)
		}
		if formal != 0 || publishedKind != mode {
			t.Fatalf("published kind/formal=%s/%d, want %s/0", publishedKind, formal, mode)
		}
	}
	if intraday {
		var kind, raw string
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT kind,indices_json FROM market_analysis_result WHERE run_id=88`).Scan(&kind, &raw); err != nil {
			t.Fatal(err)
		}
		var indices []marketConclusion
		if err := json.Unmarshal([]byte(raw), &indices); err != nil {
			t.Fatal(err)
		}
		if kind != "intraday" || len(indices) != len(marketCore) {
			t.Fatalf("published intraday kind=%s indices=%d want %d", kind, len(indices), len(marketCore))
		}
		for i, index := range indices {
			if index.IndexCode != marketCore[i] {
				t.Fatalf("published intraday indices[%d]=%s want %s", i, index.IndexCode, marketCore[i])
			}
		}
	}
	if preopen {
		var raw string
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=88`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var artifacts []struct {
			Indices        []marketConclusion `json:"indices"`
			ForecastFreeze struct {
				ParentRunID *int64 `json:"parent_run_id"`
			} `json:"forecast_freeze"`
		}
		if err := json.Unmarshal([]byte(raw), &artifacts); err != nil {
			t.Fatal(err)
		}
		if len(artifacts) != 1 || len(artifacts[0].Indices) != len(marketCore) || artifacts[0].ForecastFreeze.ParentRunID == nil || *artifacts[0].ForecastFreeze.ParentRunID != 87 {
			t.Fatalf("preopen artifacts/parent: %s", raw)
		}
		for i, index := range artifacts[0].Indices {
			if index.IndexCode != marketCore[i] {
				t.Fatalf("preopen indices[%d]=%s want %s", i, index.IndexCode, marketCore[i])
			}
		}
		if !strings.Contains(artifacts[0].Indices[0].AdjustReason, "101") {
			t.Fatalf("preopen first adjust reason: %q", artifacts[0].Indices[0].AdjustReason)
		}
	}
	t.Logf("published=%s", md)
}
func marketSubmitFixtureJSON(mode, day string, index int, bound string) string {
	values := []float64{25, 50, 25}
	keys := []string{"bull", "base", "bear"}
	rows := []any{}
	for i, k := range keys {
		row := testMarketScenario(k, values[i])
		if mode == "postclose" {
			mid := []float64{103, 100, 97}[i]
			row["path_points"] = scenarioPath{Open: 100, Low: 95, High: 105, CloseLow: mid - 1, CloseHigh: mid + 1}
		}
		rows = append(rows, row)
	}
	if mode == "recap" {
		return marketJSONString(map[string]any{"rationale": "复盘已核路径", "evidence_refs": []string{"market_bar:" + marketCore[0] + ":" + day}, "deviations": []string{"原路径偏差"}, "gaps": []string{}})
	}
	if index < 0 {
		return marketJSONString(map[string]any{"summary": "按时点解释市场广度", "invalidation": "跌破", "findings": []any{map[string]any{"title": "广度", "detail": "样本", "evidence_refs": []string{"market_bar:000001.SH:" + day}}}})
	}
	if index >= len(marketCore) {
		return ""
	}
	code := marketCore[index]
	refs := []string{"market_bar:" + code + ":" + day}
	data := map[string]any{"index_code": code, "trend_summary": "按时点解释", "facts_refs": []string{"market_bar:" + code + ":" + day}, "scenarios": rows, "evidence_refs": refs}
	if mode == "preopen" {
		refs = []string{"postclose:run:87"}
		data["facts_refs"] = []string{"market_bar:" + code + ":2026-01-02"}
		data["evidence_refs"] = refs
		data["decision"] = "maintain"
		data["opening_outlook"] = "随冻结开盘事件"
		data["adjust_reason"] = "只依已核事实"
		if index == 0 {
			data["adjust_reason"] = "只依已核事实：" + bound
		}
	} else {
		data["trend_summary"] = "按时点解释。数字复核：" + bound
	}
	return marketJSONString(data)
}
