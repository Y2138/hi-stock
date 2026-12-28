package executor

import (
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

func TestMarketCompletedTurnover(t *testing.T) {
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, marketTZ).UTC()
	last := at.Add(30 * time.Minute)
	a, b, c := 120., 80., 100.
	bars := map[time.Time]marketBar{at: {Turnover: &a}, last: {Turnover: &b}}
	prior := map[uint8]*float64{1: &c, 2: &c}
	if !compareCompletedTurnover(bars, prior, "2026-12-11", last.Add(28*time.Minute)) {
		t.Fatal("完整时段未比较")
	}
	x := bars[last].TurnoverComparison
	if x == nil || x.Today != 200 || x.Previous != 200 || x.Change != 0 || *bars[at].PriorTurnover != 100 {
		t.Fatal(x)
	}
	delete(prior, 1)
	bars[last] = marketBar{Turnover: &b}
	if compareCompletedTurnover(bars, prior, "2026-12-11", last) || bars[last].TurnoverComparison != nil {
		t.Fatal("不应比较缺段数据")
	}
}

func TestMarketIntradayBreadth(t *testing.T) {
	at := time.Date(2026, 12, 14, 10, 28, 0, 0, marketTZ)
	raw := fmt.Sprintf(`{"timestamp":%d,"total":4,"item":[{"thscode":"A","price_change":1},{"thscode":"B","price_change":-1},{"thscode":"C","price_change":0},{"thscode":"D","price_change":null}]}`, at.UnixMilli())
	if got := intradayBreadth([]byte(raw), at); got["rising"] != 1 || got["falling"] != 1 || got["ref"] != "breadth:2026-12-14" {
		t.Fatal(got)
	}
	for _, bad := range []string{strings.Replace(raw, `"total":4`, `"total":5`, 1), strings.Replace(raw, `"B"`, `"A"`, 1), `{}`} {
		if intradayBreadth([]byte(bad), at) != nil {
			t.Fatal(bad)
		}
	}
	for _, delta := range []time.Duration{-time.Second, 5 * time.Minute} {
		if intradayBreadth([]byte(raw), at.Add(delta)) != nil {
			t.Fatal(delta)
		}
	}
}

func TestMarketAnalysisPublishesFrozenReceipts(t *testing.T) {
	marketAnalysisPublishesFrozenReceipts(t, false)
}

func TestPostcloseNativeVerifiedPublication(t *testing.T) {
	marketAnalysisPublishesFrozenReceipts(t, true)
}

func marketAnalysisPublishesFrozenReceipts(t *testing.T, verified bool) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	duck := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLAP.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const date = "2026-01-05"
	cutoff := "2026-01-05T09:00:00Z"
	duck(`INSERT INTO market_trading_day VALUES ('2026-01-02',true,'fixture','2026-01-01T00:00:00Z'),('2026-01-05',true,'fixture','2026-01-01T00:00:00Z'),('2026-01-06',true,'fixture','2026-01-01T00:00:00Z')`)
	for i, code := range marketFive {
		duck(`INSERT INTO market_instrument (id,code,name,kind) VALUES (?,?,?,'index')`, i+1, code, code)
		duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,open,high,low,close,prev_close,adjustment) VALUES (?,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',100,110,95,105,100,'none'),(?,'30m','2026-01-05','2026-01-05T06:00:00Z','2026-01-05T08:00:00Z',101,104,100,103,100,'none'),(?,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T10:00:00Z',100,999,95,999,100,'none')`, i+1, i+1, i+1)
	}
	// A later fetch with an after-close source timestamp must not supersede
	// the real daily close when the snapshot normalizes its label to 15:00.
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close,adjustment) VALUES (1,'day','2026-01-05','2026-01-05T07:01:00Z','2026-01-05T08:30:00Z',999,100,'none'),(1,'day','2026-01-02','2026-01-02T00:00:00Z','2026-01-02T06:59:00Z',999,100,'none')`)
	if verified {
		duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,adjustment) VALUES (1,'day','2026-01-02','2026-01-02T07:00:00Z','2026-01-02T08:00:00Z',101,'none')`)
	}
	duck(`UPDATE market_bar SET bar_time='2026-01-05T02:00:00Z' WHERE instrument_id=1 AND freq='30m'`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,turnover,adjustment) VALUES (1,'30m','2026-01-02','2026-01-02T02:00:00Z','2026-01-02T08:00:00Z',99,42,'none')`)
	duck(`INSERT INTO market_instrument (id,code,name,kind) VALUES (10,'600519.SH','fixture','stock'),(11,'600000.SH','late','stock')`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close) VALUES (10,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',105,NULL),(10,'day','2026-01-02','2026-01-02T07:00:00Z','2026-01-02T08:00:00Z',100,NULL),(11,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T10:00:00Z',95,100)`)
	duck(`UPDATE market_bar SET adjustment='none' WHERE instrument_id=10`)
	exec(`INSERT INTO market_instrument(id,code,name,kind) VALUES (20,'IND','行业','board'),(21,'CON','概念','board')`)
	exec(`INSERT INTO market_board(instrument_id,board_type,active,created_at) VALUES (20,'industry',1,'2026-01-01'),(21,'concept',1,'2026-01-01')`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close) VALUES (20,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',105,100),(21,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',95,100),(21,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T10:00:00Z',999,100)`)
	for _, dataset := range []string{"limit_up", "limit_down", "limit_break", "limit_ladder", "dragon_tiger_all"} {
		exec(`INSERT INTO market_special_sync_run(dataset,target_date,status,row_count,finished_at) VALUES (?,'2026-01-05','ok',0,'2026-01-05T08:00:00Z')`, dataset)
	}
	exec(`INSERT INTO agent_memory_artifact(id,title,content,scope,status,memory_version,created_at,updated_at,last_verified_at) VALUES (1,'frozen-memory','frozen-memory','market_sector','active',1,'2026-01-02','2026-01-02','2026-01-02')`)
	var calls, checks atomic.Int32
	var nativeMu sync.Mutex
	var nativeInput, nativeOutput, bound string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages   []llm.Message
			Tools      []marketTestTool
			ToolChoice struct{ Function struct{ Name string } } `json:"tool_choice"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if len(req.Messages) == 0 || strings.Contains(req.Messages[0].Content, `"close":999`) || !strings.Contains(req.Messages[0].Content, `"close":105`) || !strings.Contains(req.Messages[0].Content, `"comparable":1`) || !strings.Contains(req.Messages[0].Content, `"falling":0`) {
			t.Error("model saw wrong cutoff")
		}
		if !strings.Contains(req.Messages[0].Content, `breadth:2026-01-05`) {
			t.Error("frozen breadth reference missing")
		}
		if calls.Load() == 0 && !strings.Contains(req.Messages[0].Content, "frozen-memory") {
			t.Error("approved market context lost without optional memory search grant")
		}
		if calls.Load() == 0 && (!strings.Contains(req.Messages[0].Content, `board:CON:2026-01-05`) || !strings.Contains(req.Messages[0].Content, `structure:limit_up:2026-01-05`)) {
			t.Error("market context missing")
		}
		if calls.Load() == 0 && (!strings.Contains(req.Messages[0].Content, `"interval_shanghai":"09:30–10:00"`) || !strings.Contains(req.Messages[0].Content, `"prior_day_same_interval_turnover":42`)) {
			t.Error("first interval or same-slot turnover missing")
		}
		if verified {
			if replyNativeMarketCheck(w, req.Messages, req.Tools, &calls, &checks, &nativeMu, &nativeInput, &nativeOutput, &bound) {
				return
			}
		}
		n := calls.Add(1)
		if n == 2 {
			// A model that emits prose instead of the requested index must stay on that stage.
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"not a submission"}}]}`)
			return
		}
		name := "submit_market_commentary"
		ref := "rotation:industry:" + date
		var args any = map[string]any{"summary": "按时点解释", "invalidation": "跌破", "findings": []any{map[string]any{"title": "观察", "detail": "证据事实", "evidence_refs": []string{ref}}}}
		if verified {
			args.(map[string]any)["summary"] = fmt.Sprint("按时点解释，上证前收经核验为 ", bound)
		}
		if n > 2 {
			code := marketCore[n-3]
			name = "submit_market_conclusion"
			scoped := true
			if len(req.Tools) == 1 {
				scoped = req.Tools[0].Function.Name == name
			} else if len(req.Tools) == 0 || req.Tools[0].Function.Name != name || req.ToolChoice.Function.Name != "" {
				scoped = false
			}
			scoped = scoped && strings.Contains(req.Messages[0].Content, "只提交指数 "+code)
			if !scoped || !strings.Contains(req.Messages[0].Content, "按时点解释") {
				t.Errorf("missing scoped context for %s", code)
			}
			fields := req.Tools[0].Function.Parameters["properties"].(map[string]any)
			if fields["judgement"] == nil || !strings.Contains(marketJSONString(fields["scenarios"]), `"title"`) || !strings.Contains(req.Messages[0].Content, "judgement") {
				t.Error("missing structured forecast contract")
			}
			scenarios := []map[string]any{testMarketScenario("base", 50), testMarketScenario("bull", 25), testMarketScenario("bear", 25)}
			for i, mid := range []float64{100, 103, 97} {
				scenarios[i]["path_points"] = scenarioPath{Open: 100, Low: 95, High: 105, CloseLow: mid - 1, CloseHigh: mid + 1}
			}
			item := map[string]any{"index_code": code, "trend_summary": "震荡", "facts_refs": []string{"market_bar:" + code + ":" + date}, "scenarios": scenarios}
			if n == 3 {
				scenarios[0]["title"] = "回踩前低企稳"
				item["judgement"] = marketJudgement{Outlook: "区间震荡", Action: "等待止跌", Risk: "跌破前低", Drivers: []string{"尾盘回升"}, Levels: []marketLevel{{"支撑", 95, 95, "当日最低价"}, {"压力", 999, 999, "不可用的晚到数据"}}}
			}
			args = item
		}
		if len(req.Tools) != 1 {
			if len(req.Tools) == 0 || req.Tools[0].Function.Name != name {
				t.Errorf("wrong planned tool: %+v, expected %s", req.Tools, name)
			}
			if req.ToolChoice.Function.Name != "" {
				t.Errorf("research turn forced a tool: %+v", req.ToolChoice)
			}
			for _, tool := range req.Tools[1:] {
				switch tool.Function.Name {
				case "query_market", "query_research", "validate_hypothesis", "query_events", "query_fundamentals", "read_market_bars":
					if len(tool.Function.Parameters) == 0 {
						t.Errorf("research tool missing schema: %s", tool.Function.Name)
					}
				case "analyze_native", "read_native_result", "verify_research", "discard_research":
					if len(tool.Function.Parameters) == 0 {
						t.Errorf("native tool missing schema: %s", tool.Function.Name)
					}
				default:
					t.Errorf("research exposed %s", tool.Function.Name)
				}
			}
		} else if len(req.Tools) != 1 || req.Tools[0].Function.Name != name || req.ToolChoice.Function.Name != name {
			t.Errorf("wrong forced tool: %+v, expected %s", req.ToolChoice, name)
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, n, name, marketJSONString(args))
	}))
	defer model.Close()
	exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES (1,'fixture','openai-completions',?,'fixture-only',1)`, model.URL)
	exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES (1,1,'fixture',1)`)
	exec(`INSERT INTO job_definition(id,code,name) VALUES (1,'market_postclose_expectation','postclose')`)
	exec(`INSERT INTO job_run(id,job_id,target_date,status,analysis_at,trigger_kind,attempt_count,formal,side_effect_policy,run_snapshot) VALUES (1,1,?,'running',?,'cron',1,1,'full','{"agents":[{"branch_id":"main","agent_id":1,"agent_version_id":1,"model_id":1,"tools":["market"]}]}')`, date, cutoff)
	h := NewMarketAnalysisHandlers(s)["market_postclose_expectation"]
	md, err := h(ctx, 1, nil)
	if err != nil || !strings.Contains(md, "按时点解释") {
		t.Fatalf("run = %q %v", md, err)
	}
	var formal, count int
	var next string
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT i.formal,i.for_date,json_array_length(m.indices_json) FROM analysis_run_index i JOIN market_analysis_result m ON m.run_id=i.run_id WHERE i.run_id=1`).Scan(&formal, &next, &count)
	if err != nil || formal != 1 || next != "2026-01-06" || count != 4 || calls.Load() != 6 {
		t.Fatalf("publish = %d %s %d (%d calls), %v", formal, next, count, calls.Load(), err)
	}
	if verified && (!strings.Contains(md, "按时点解释") || !strings.Contains(md, bound)) {
		t.Fatalf("verified calculation missing from publication: %q", md)
	}
	checkPublication := func() {
		t.Helper()
		var raw string
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT indices_json FROM market_analysis_result WHERE run_id=1`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var rows []marketConclusion
		if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 4 || rows[0].Judgement == nil || len(rows[0].Judgement.Levels) != 1 || rows[0].Judgement.Levels[0].Low != 95 || rows[0].Scenarios[0].Title != "回踩前低企稳" || rows[1].Judgement != nil || rows[1].Scenarios[0].Title != "" {
			t.Fatal(raw, err)
		}
		if !strings.Contains(rows[0].Scenarios[0].PathHint, "收 99.00–101.00") {
			t.Fatal("missing projected range")
		}
	}
	checkPublication()
	duck(`UPDATE market_bar SET close=1 WHERE instrument_id=10`)
	exec(`UPDATE job_run SET attempt_count=2,evidence_replay_only=1 WHERE id=1`)
	if _, err := h(ctx, 1, nil); err != nil || calls.Load() != 6 {
		t.Fatalf("receipt replay called model or failed: %d %v", calls.Load(), err)
	}
	checkPublication()
	exec(`UPDATE analysis_snapshot_part SET payload_sha256='broken' WHERE part_key='research.v1'`)
	if _, err := h(ctx, 1, nil); err == nil || calls.Load() != 6 {
		t.Fatal("corrupt research part accepted or model invoked")
	}
	if (!verified && checks.Load() != 0) || (verified && checks.Load() != 3) {
		t.Fatalf("native verification = %d calls", checks.Load())
	}
}

type marketTestTool struct {
	Function struct {
		Name       string
		Parameters map[string]any
	}
}

func replyNativeMarketCheck(w http.ResponseWriter, messages []llm.Message, _ []marketTestTool, calls, checks *atomic.Int32, mu *sync.Mutex, input, output, bound *string) bool {
	mu.Lock()
	defer mu.Unlock()
	name, args := "", ""
	turn := checks.Load()
	if calls.Load() == 0 {
		switch turn {
		case 0:
			name, args = "read_market_bars", `{"codes":["000001.SH"],"days":1}`
		case 1, 2, 3:
			last := messages[len(messages)-1]
			if last.Role != "tool" || last.ToolCallID != fmt.Sprintf("native_%d", turn-1) {
				http.Error(w, "missing tool response", http.StatusBadRequest)
				return true
			}
			if turn == 1 {
				var rows struct {
					Tables []struct {
						Handle string `json:"handle"`
						Rows   int    `json:"rows"`
					} `json:"native_tables"`
				}
				if json.Unmarshal([]byte(last.Content), &rows) != nil || len(rows.Tables) != 1 || rows.Tables[0].Rows != 1 || !strings.HasPrefix(rows.Tables[0].Handle, "n_") {
					http.Error(w, "missing frozen source row", http.StatusBadRequest)
					return true
				}
				*input = rows.Tables[0].Handle
				name, args = "analyze_native", marketJSONString(map[string]any{"inputs": []any{map[string]string{"name": "bars", "handle": *input}}, "sql": "SELECT close FROM bars", "purpose": "核对上证前收"})
			} else {
				var result struct {
					Handle   string `json:"handle"`
					Rows     int    `json:"rows"`
					Bound    string `json:"bound_statement"`
					Replayed int    `json:"replayed"`
				}
				if json.Unmarshal([]byte(last.Content), &result) != nil {
					http.Error(w, "invalid native response", http.StatusBadRequest)
					return true
				}
				if turn == 2 {
					if result.Rows != 1 || result.Handle == "" || result.Handle == *input {
						http.Error(w, "native computation failed", http.StatusBadRequest)
						return true
					}
					*output = result.Handle
					name, args = "verify_research", marketJSONString(map[string]any{"statement": "冻结上证前收 {{1}}", "evidence": []any{map[string]any{"handle": *output, "row": 0, "col": "close", "value": "101"}}})
				} else {
					if result.Replayed < 1 || !strings.Contains(result.Bound, "101") {
						http.Error(w, "native verification failed", http.StatusBadRequest)
						return true
					}
					*bound = result.Bound
				}
			}
		}
	}
	if name == "" {
		return false
	}
	fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"native_%d","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, turn, name, args)
	checks.Add(1)
	return true
}

func TestPostclosePathConsistency(t *testing.T) {
	c := marketConclusion{IndexCode: marketCore[0], TrendSummary: "下探", FactsRefs: []string{"today"}}
	for i, k := range []string{"bear", "base", "bull"} {
		var s marketScenario
		if err := json.Unmarshal([]byte(marketJSONString(testMarketScenario(k, []float64{25, 50, 25}[i]))), &s); err != nil {
			t.Fatal(err)
		}
		mid := float64(98 + 2*i)
		s.Path = &scenarioPath{Open: 100, Low: 95, High: 105, CloseLow: mid - 1, CloseHigh: mid + 1}
		c.Scenarios = append(c.Scenarios, s)
	}
	f := marketFacts{Indices: []marketBar{{Code: c.IndexCode, Ref: "today", Close: 100}}}
	check := func() error { return c.validate("postclose", f, func([]string) error { return nil }) }
	p := c.Scenarios[0].Path
	p.Low = 99
	if check() == nil {
		t.Fatal("accepted close below low")
	}
	p.Low = 95
	p.CloseHigh = 105
	if check() == nil {
		t.Fatal("accepted reversed scenarios")
	}
	p.CloseHigh = 99
	if err := json.Unmarshal([]byte(`{"point_pct":-6,"low_pct":-7,"high_pct":1,"up_probability_pct":20}`), &c.Forecast); err != nil {
		t.Fatal(err)
	}
	if check() == nil {
		t.Fatal("accepted point outside all scenarios")
	}
	*c.Forecast.Point = -1.5
	if err := check(); err != nil {
		t.Fatal(err)
	}
}

func TestMarketJudgementOnlyUsesCitedIndexLevels(t *testing.T) {
	at := time.Now()
	late := at.Add(time.Second)
	code := marketCore[0]
	f := marketFacts{Cutoff: at, Indices: []marketBar{{Code: code, Ref: "today", Close: 105.123}, {Code: marketCore[1], Ref: "other", Close: 110}}, History: []marketBar{{Code: code, Ref: "history", Close: 95}, {Code: code, Ref: "uncited", Close: 94}, {Code: code, Ref: "late", Close: 93, AvailableAt: &late}}, Intraday: []marketBar{{Code: code, Ref: "intraday", Close: 102}}}
	c := marketConclusion{IndexCode: code, FactsRefs: []string{"today", "other", "history", "late", "intraday"}, Judgement: &marketJudgement{Drivers: []string{" 量能回落 ", "量能回落", " "}, Levels: []marketLevel{
		{"支撑", 95, 102, "前收至分时确认位"}, {"支撑", 95, 102, "同一区间重复"}, {"确认", 105.12, 105.12, "收复前收"},
		{"压力", 105.12, 110, "外指数"}, {"支撑", 94, 95, "未引用"}, {"支撑", 93, 95, "晚到"}, {"压力", 102, 95, "倒置"}, {"目标", 95, 95, "未知类别"}, {"失效", 95, 95, " "}, {"支撑", 0, 95, "缺价"},
	}}}
	c.cleanJudgement(f)
	if len(c.Judgement.Levels) != 2 || len(c.Judgement.Drivers) != 1 || c.Judgement.Levels[1].Low != 105.12 || c.Judgement.Drivers[0] != "量能回落" {
		t.Fatal(c.Judgement)
	}
	c.Judgement = &marketJudgement{Levels: []marketLevel{{"压力", 8, 8, "不可核"}}}
	c.cleanJudgement(f)
	if c.Judgement != nil || strings.Contains(marketJSONString(c), `"judgement"`) {
		t.Fatal("invalid optional content replaced an absent legacy field")
	}
	low := 105.0
	f.Indices[0].Low = &low
	f.Indices[0].High = new(float64)
	*f.Indices[0].High = 111
	f.PostcloseStats = []postcloseStat{{Code: code, Range: map[string]float64{"n": 15, "median_points": 3}}}
	c.Judgement = &marketJudgement{Levels: []marketLevel{{"支撑", 105, 105, "贴收盘低点"}, {"失效", 105, 105, "放量破低"}, {"支撑", 95, 102, "历史区间"}}}
	c.Judgement.Levels = append(c.Judgement.Levels, marketLevel{"支撑", 111, 111, "已跌破"}, marketLevel{"压力", 95, 95, "已突破"})
	c.cleanJudgement(f)
	if len(c.Judgement.Levels) != 2 || c.Judgement.Levels[0].Kind != "失效" {
		t.Fatal(c.Judgement)
	}
}

func TestMarketPreopenPublishesJudgementAlongsideOldReceipts(t *testing.T) {
	ctx := t.Context()
	store := maintenanceTestStore(t)
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count) VALUES(910,'running',2)`); err != nil {
		t.Fatal(err)
	}
	day := "2026-01-05"
	r := marketRun{id: 910, kind: "preopen", phase: "preopen", date: day, attempt: 2, at: time.Now(), replay: true}
	result := marketResult{Indices: map[string]marketConclusion{}}
	for i, code := range marketCore {
		c := marketConclusion{IndexCode: code, TrendSummary: "震荡", Decision: "maintain", AdjustReason: "无新增证据"}
		if i == 3 {
			c.Decision, c.AdjustReason, c.TrendSummary = "adjust", "海外科技股回落", "低开后观察承接"
			c.Judgement = &marketJudgement{Outlook: "等待方向", Drivers: []string{}, Levels: []marketLevel{}}
		}
		result.Indices[code] = c
	}
	if _, err := publishMarketResult(ctx, store, r, marketFacts{TradeDate: "2026-01-02", ForDate: day, AsOf: r.at}, result); err != nil {
		t.Fatal(err)
	}
	var ok bool
	var original, after string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=910`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	result.Indices[marketCore[0]] = marketConclusion{IndexCode: marketCore[0], TrendSummary: "不得覆盖原预测"}
	if _, err := publishMarketResult(ctx, store, r, marketFacts{ForDate: day, AsOf: r.at}, result); err != nil {
		t.Fatal(err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=910`).Scan(&after); err != nil || after != original {
		t.Fatal("forecast overwritten", err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT json_extract(artifacts,'$[0].forecast_freeze.replay')=1 AND json_extract(artifacts,'$[0].forecast_freeze.run_id')=910 FROM job_run WHERE id=910`).Scan(&ok); err != nil || !ok {
		t.Fatal("missing forecast freeze", err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT json_extract(artifacts,'$[0].decision')='adjust' AND json_extract(artifacts,'$[0].indices[0].decision')='maintain' AND json_extract(artifacts,'$[0].adjust_reason') LIKE '%低开后观察承接%' FROM job_run WHERE id=910`).Scan(&ok); err != nil || !ok {
		t.Fatal("盘前摘要遗漏后续指数调整", err)
	}
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT json_extract(artifacts,'$[0].formal')=0 AND json_type(artifacts,'$[0].indices[0].judgement') IS NULL AND json_extract(artifacts,'$[0].indices[3].judgement.outlook')='等待方向' AND json_array_length(artifacts,'$[0].indices[3].judgement.levels')=0 FROM job_run WHERE id=910`).Scan(&ok); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestRecapMemoryReviewMustBeVisible(t *testing.T) {
	memories := []marketMemory{{Ref: "memory:5:v1"}}
	row := memoryReview{Ref: "memory:5:v1", Decision: "不适用", Reason: "条件不成立"}
	if err := validateMemoryReview([]memoryReview{row}, memories); err != nil {
		t.Fatal(err)
	}
	if validateMemoryReview([]memoryReview{row, row}, memories) == nil {
		t.Fatal("duplicate review")
	}
	row.Ref = "memory:5:v2"
	if validateMemoryReview([]memoryReview{row}, memories) == nil {
		t.Fatal("unseen version")
	}
}

func TestMarketRecapPublishesConsumableEnvelope(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count) VALUES (1,'running',1)`); err != nil {
		t.Fatal(err)
	}
	day := "2026-01-05"
	r := marketRun{id: 1, kind: "recap", phase: "postclose", date: day, attempt: 1, at: time.Now()}
	f := marketFacts{TradeDate: day, ForDate: day, Complete: true, AsOf: r.at, Gaps: []string{"缺上一正式盘后预期"}}
	md, err := publishMarketResult(ctx, s, r, f, marketResult{Recap: &marketRecap{Rationale: "按实盘复盘", Deviations: []string{"实际路径"}}})
	if err != nil || !strings.Contains(md, "按实盘复盘") {
		t.Fatalf("expected published success even with data gaps, got %q %v", md, err)
	}
	var schema, kind, deviation string
	var formal int
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT json_extract(artifacts,'$[0].schema'),json_extract(artifacts,'$[0].kind'),json_extract(artifacts,'$[0].deviations[0]'), json_extract(artifacts,'$[0].formal') FROM job_run WHERE id=1`).Scan(&schema, &kind, &deviation, &formal)
	if err != nil || schema != marketExpectationSchema || kind != "recap" || deviation != "实际路径" || formal != 0 {
		t.Fatalf("artifact = %s %s %s %d %v", schema, kind, deviation, formal, err)
	}
}

func testMarketScenario(key string, p float64) map[string]any {
	return map[string]any{"key": key, "probability": p, "path_hint": "观察前收", "invalidation": "破位", "b_point": map[string]any{"state": "暂无", "missing": "缺触发信号"}}
}

func TestMarketNewsPublishesOnlyFrozenSource(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count) VALUES (1,'running',1)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r := marketRun{id: 1, date: now.In(marketTZ).Format(time.DateOnly), attempt: 1}
	facts := marketNewsFacts{AsOf: now, Items: []marketNewsSource{{Ref: "jin10:real", Title: "源标题", Text: "源事实", Published: now.Add(-time.Hour)}}}
	sub := marketNewsSubmission{MarketBias: "neutral", Summary: "摘要", Items: []marketNewsPick{{Ref: "fake", Category: "macro", Direction: "neutral", Impact: "low", ImpactNote: "影响"}}}
	if _, err := publishMarketNews(ctx, s, r, facts, sub); err == nil {
		t.Fatal("fabricated source accepted")
	}
	sub.Items[0].Ref = facts.Items[0].Ref
	if md, err := publishMarketNews(ctx, s, r, facts, sub); !strings.Contains(md, "摘要") || err != nil {
		t.Fatalf("want published success even with data gaps: %s %v", md, err)
	}
	var title, url, status string
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT n.title,n.source_url,q.status FROM market_news_item n JOIN market_news_snapshot q ON q.id=n.snapshot_id WHERE q.run_id=1`).Scan(&title, &url, &status)
	if err != nil || title != "源标题" || url != marketNewsFeed || status != "partial" {
		t.Fatalf("news = %s %s %s %v", title, url, status, err)
	}
	cut := time.Now().UTC()
	if _, err := s.OLTP.Exec(ctx, `UPDATE market_news_item SET impact_level='high'`); err != nil {
		t.Fatal(err)
	}
	if messages, err := marketReadMessages(ctx, s, r.date, cut, false); err != nil || len(messages) != 1 {
		t.Fatalf("eligible event %v %v", messages, err)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE market_news_item SET fetched_at=?`, cut.Add(time.Nanosecond).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if messages, err := marketReadMessages(ctx, s, r.date, cut, false); err != nil || len(messages) != 0 {
		t.Fatalf("too late event %v %v", messages, err)
	}
}

func TestMarketNewsCoverageAndUnverifiedSource(t *testing.T) {
	f := marketNewsFacts{CoverageVersion: 1, CheckedCodes: []string{"000001.SZ"}, Items: []marketNewsSource{{Ref: "web:real", URL: "https://www.pbc.gov.cn/disclosure", Level: "primary", Code: "000001.SZ"}}}
	v := marketNewsSubmission{MarketBias: "neutral", Summary: "摘要", Items: []marketNewsPick{{Ref: "web:real", Category: "company", Direction: "unknown", Impact: "low", ImpactNote: "待核"}}}
	if v.validate(f) == nil {
		t.Fatal("missing checked codes accepted")
	}
	v.CheckedCodes = f.CheckedCodes
	if err := v.validate(f); err != nil {
		t.Fatal(err)
	}
	v.Items[0].Impact = "high"
	if v.validate(f) == nil {
		t.Fatal("high impact unverified source accepted")
	}
}
