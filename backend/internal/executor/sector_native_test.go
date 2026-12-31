package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
)

type sectorNativeFixture struct {
	mode, name, historyBranch string
	postclose                 bool
}

func TestDiscoveryUniverseBoundToAuthorizedRows(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	run := sectorRun{Attempt: 1, Phase: "postclose", Day: "2026-12-22", Anchor: at, Cutoff: at}
	members := map[string]int64{}
	run.Boards = map[string]sectorBoard{"B": {Members: members}, "A": {Members: map[string]int64{"X00": 1}}, "C": {Members: map[string]int64{"X31": 32}}}
	run.Daily = &sectorSnapshot{AsOf: at, CapturedAt: at, ResearchVersion: "entry.v1", Eligible: map[string]bool{"A": true, "B": true}, Stocks: map[string]sectorStock{}}
	for i := 0; i < 32; i++ {
		code := fmt.Sprintf("X%02d", i)
		if i < 31 {
			members[code] = int64(i + 1)
		}
		run.Daily.Stocks[code] = sectorStock{Code: code, Price: 10, Ref: "market_bar:" + code + ":" + run.Day}
	}
	ctx := t.Context()
	corrupt := false
	opts := llm.LoopOptions{Invoke: func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		if corrupt {
			return json.RawMessage(`{"total":31,"digest":"wrong"}`), nil
		}
		out, err := tool.Handler(ctx, args)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(mustNativeJSON(out.(llm.EvidenceResult).Payload)), nil
	}}
	lookup := run.stockFirstTool(ctx, &opts)
	// Stub the same raw JSON shape returned by EvidenceHook.
	args := json.RawMessage(`{"universe":true}`)
	if _, err := opts.Invoke(ctx, lookup, args); err == nil {
		t.Fatal("universe available without computation")
	}
	if _, err := opts.Invoke(ctx, lookup, json.RawMessage(`{}`)); err != nil {
		t.Fatal("pagination should remain available", err)
	}
	opts.PlanResearchTools = []string{"analyze_native"}
	got, err := opts.Invoke(ctx, lookup, args)
	if err != nil {
		t.Fatal(err)
	}
	table := got.(discoveryTable)
	var rows []map[string]any
	if json.Unmarshal(table.rows, &rows) != nil || len(rows) != 31 || rows[0]["board_codes"] != "A,B" || rows[30]["code"] != "X30" || rows[0]["volume"] != nil || rows[0]["streak"] != nil {
		t.Fatal("wrong coverage or missing value")
	}
	if _, err := opts.Invoke(ctx, lookup, json.RawMessage(`{"universe":true,"offset":1}`)); err == nil {
		t.Fatal("accepted pagination as universe")
	}
	corrupt = true
	if _, err := opts.Invoke(ctx, lookup, args); err == nil {
		t.Fatal("accepted mismatched manifest")
	}
}

func TestSectorNativeMemberProjectionIncludesRadar(t *testing.T) {
	at := time.Now().Add(-time.Minute).UTC()
	volume, turnover, high := 10.0, 11.0, 11.5
	radar := &sectorRadar{Signal: "fixture", Rank: 3.5}
	original := map[string]any{
		"board_code": "000001.SZ", "as_of": at.Format(time.RFC3339Nano),
		"rows": []sectorStock{
			{Code: "000001.SZ", Name: "平安银行", Price: 11, Change: 1.2, Volume: &volume, Turnover: &turnover, High: high, Ref: "quote:000001.SZ:" + at.Format(time.RFC3339Nano), Radar: radar, Streak: 2, Deep: "已核背景"},
			{Code: "000002.SZ", Name: "无雷达", Price: 9.5, Change: -0.3, Ref: "market_bar:000002.SZ:2026-12-22"},
		},
	}
	opts := llm.LoopOptions{}
	read := llm.RegisteredTool{
		Version: "sector-daily.v3", NativeSource: true, Spec: llm.ToolSpec{Name: "read_board_members"},
		Handler: func(context.Context, json.RawMessage) (any, error) { return original, nil },
	}
	tools := withNativeResearch([]llm.RegisteredTool{read}, at, &opts)
	got, err := opts.Invoke(t.Context(), read, json.RawMessage(`{"board_code":"000001.SZ"}`))
	if err != nil {
		t.Fatal(err)
	}
	wire := nativeModelJSON(t, got)
	var model struct {
		Board  string           `json:"board_code"`
		Rows   []map[string]any `json:"rows"`
		Tables []map[string]any `json:"native_tables"`
	}
	if json.Unmarshal(wire, &model) != nil || model.Board != "000001.SZ" || len(model.Rows) != 2 || len(model.Tables) != 1 {
		t.Fatalf("member projection missing model data: %s", wire)
	}
	radarSeen, _ := model.Rows[0]["radar"].(map[string]any)
	if model.Rows[0]["volume"] != 10.0 || model.Rows[0]["turnover"] != 11.0 || model.Rows[0]["high"] != 11.5 || radarSeen["signal"] != "fixture" || radarSeen["rank"] != 3.5 || model.Rows[0]["name"] != "平安银行" || model.Rows[0]["deep"] != "已核背景" || model.Rows[1]["radar"] != nil {
		t.Fatalf("visible model response lost radar or original scalar fields: %#v", model.Rows[0])
	}
	for _, key := range []string{"volume", "turnover", "high", "low", "streak"} {
		if val, present := model.Rows[1][key]; present && val != nil {
			t.Errorf("original second row has a fabricated missing scalar: %q=%#v", key, val)
		}
	}
	handle, _ := model.Tables[0]["handle"].(string)
	readResult := llm.RegisteredTool{}
	for _, candidate := range tools {
		if candidate.Spec.Name == "read_native_result" {
			readResult = candidate
		}
	}
	page, err := readResult.Handler(t.Context(), json.RawMessage(mustNativeJSON(map[string]any{"handle": handle, "offset": 0, "limit": 2})))
	if err != nil || strings.Contains(string(mustNativeJSON(page)), "fixture") {
		t.Fatalf("visible source handle is unusable or leaks excluded fields: %s %v", mustNativeJSON(page), err)
	}
	var preview struct {
		Rows    int      `json:"rows"`
		Columns []string `json:"columns"`
		Preview [][]any  `json:"preview"`
	}
	if json.Unmarshal(mustNativeJSON(page), &preview) != nil || preview.Rows != 2 || len(preview.Preview) != 2 || !slices.IsSorted(preview.Columns) {
		t.Fatalf("unexpected source table: %s", mustNativeJSON(page))
	}
	schema := map[string]bool{}
	for _, column := range preview.Columns {
		if slices.Contains(nativeSectorMemberColumns, column) {
			schema[column] = true
		} else if column == "radar" || column == "name" || column == "deep" {
			t.Errorf("nested or excluded field leaked into native table: %s", column)
		}
	}
	if len(schema) != len(nativeSectorMemberColumns) {
		t.Fatalf("missing fixed native member columns: %v", preview.Columns)
	}
	if strings.Contains(string(mustNativeJSON(page)), `"radar":`) {
		t.Fatal("raw nested radar was embedded in native preview")
	}
	for row, missing := range map[int][]string{0: {"low"}, 1: {"volume", "turnover", "streak", "high", "low"}} {
		for _, col := range missing {
			i := slices.Index(preview.Columns, col)
			if i < 0 || preview.Preview[row][i] != nil {
				t.Errorf("missing %s was omitted or turned into a numeric value", col)
			}
		}
	}
	index := slices.Index(preview.Columns, "change_pct")
	if index < 0 || preview.Preview[1][index] != -0.3 {
		t.Fatalf("present negative change lost: %v", preview.Preview[1][index])
	}
	modelRow, _ := original["rows"].([]sectorStock)
	if len(modelRow) != 2 || modelRow[0].Radar != radar || radar.Signal != "fixture" || modelRow[0].Deep != "已核背景" || modelRow[0].Volume != &volume || modelRow[0].Streak != 2 || modelRow[1].Volume != nil || modelRow[1].High != 0 || modelRow[1].Change != -0.3 {
		t.Fatalf("original response was modified: %#v", original)
	}
}

func TestSectorNativeActualBranchAndCompleteValidity(t *testing.T) {
	scenarios := []sectorNativeFixture{
		{mode: "discard", name: "趋势交易派", historyBranch: "trend"},
		{mode: "verify", name: "趋势交易派", historyBranch: "trend"},
		{mode: "wrong-repair", name: "趋势波段派", historyBranch: "trend"},
		{mode: "verify", name: "趋势波段派", historyBranch: "trend", postclose: true},
		{mode: "verify", name: "筹码短线派", historyBranch: "chip", postclose: true},
		{mode: "verify", name: "情绪接力派", historyBranch: "relay", postclose: true},
	}
	for _, tc := range scenarios {
		t.Run(tc.mode+"/"+tc.name, func(t *testing.T) {
			mode := tc.mode
			t.Setenv("HISTOCK_DISABLE_ISOLATED", "0")
			store := maintenanceTestStore(t)
			ctx := t.Context()
			anchor := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
			if !tc.postclose {
				anchor = anchor.Add(-4*time.Hour - 30*time.Minute)
			}
			cutoff := anchor.Add(time.Hour)
			previous := anchor.In(marketTZ).Format(time.DateOnly)
			run := sectorRun{ID: 911, Attempt: 1, Scope: "global", Phase: "intraday", Day: previous, Anchor: anchor, Cutoff: cutoff}
			run.ForDate = anchor.In(marketTZ).AddDate(0, 0, 1).Format(time.DateOnly)
			run.Boards = map[string]sectorBoard{"000001.SZ": {ID: 1, Name: "平安银行", Members: map[string]int64{"000001.SZ": 1}}}
			run.Reviewer = &sectorIdentity{Name: "复核", Branch: sectorReviewBranch, Agent: 1, Version: 1, Model: 72, Workflow: "非趋势、非筹码、非接力：不注入三派历史；仅作结构化复核。"}
			entry, exit := 10.0, 11.0
			ref, indicatorName := "quote:000001.SZ:"+anchor.Format(time.RFC3339Nano), "最新价"
			summary := "I 000001.SZ 平安银行 0 0 1 1/1/1 10/11/11"
			if tc.postclose {
				run.Phase = "postclose"
				run.ForDate = anchor.In(marketTZ).AddDate(0, 0, 1).Format(time.DateOnly)
				ref, indicatorName = "market_bar:000001.SZ:"+run.Day, "收盘价"
				summary = "I 000001.SZ 平安银行 1 0 1 1/1/1 10/11/11"
				run.Daily = &sectorSnapshot{AsOf: anchor, CapturedAt: cutoff, Summary: summary}
				run.Daily.ResearchVersion = "entry.v1"
			} else {
				run.Live = &sectorSnapshot{AsOf: anchor, CapturedAt: cutoff}
			}
			snapshot := run.snapshot()
			snapshot.Eligible = map[string]bool{"000001.SZ": true}
			snapshot.Summary = summary
			snapshot.Stocks = map[string]sectorStock{"000001.SZ": {Code: "000001.SZ", Name: "平安银行", Price: 11, Volume: &entry, Turnover: &exit, Ref: ref}}
			branch := sectorIdentity{Name: tc.name, Branch: "agent:1", Agent: 1, Version: 1, Model: 72, BoardLimit: 1, StockLimit: map[string]int{"wrong-repair": 2}[mode] + 1, Tools: []string{"board", "memory", sectorSubmit}}
			var handle, stateHandle string
			var steps []string
			boardSent := !tc.postclose
			discovered := !tc.postclose
			boardArgs := marketJSONString(map[string]any{"stage": "boards", "boards": []map[string]any{{"board_code": "000001.SZ", "focus_codes": []string{"000001.SZ"}, "reason": "核查量价承接", "evidence_refs": []string{"sector:000001.SZ:" + run.Day}}}})
			replyTool := func(w http.ResponseWriter, id, name, args string) {
				fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, id, name, args)
			}
			var candReason string
			candidate := func(reason string) string {
				return marketJSONString(struct {
					Stage      string           `json:"stage"`
					Candidates []map[string]any `json:"candidates"`
				}{"candidates", []map[string]any{{"code": "000001.SZ", "board_code": "000001.SZ", "reason": reason, "evidence_refs": []string{ref}, "counter_evidence": []sectorCounter{{Text: "量能不足", Ref: ref}}, "indicators": []map[string]string{{"name": indicatorName, "value": "11"}}, "entry": map[string]string{"target_date": run.ForDate, "status": "待触发", "condition": "确认", "invalidation": "破位"}}}})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Tools    []marketTestTool `json:"tools"`
					Messages []llm.Message    `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(steps) >= 8 {
					t.Errorf("native loop exceeded the bounded planned sequence")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				log := marketJSONString(payload.Messages)
				last := payload.Messages[len(payload.Messages)-1]
				if tc.postclose && !discovered {
					var names []string
					for _, candidate := range payload.Tools {
						names = append(names, candidate.Function.Name)
					}
					slices.Sort(names)
					if !slices.Equal(names, []string{"analyze_native", "discard_research", "discover_sector_stocks", "read_native_result", "read_sector_peers", sectorSubmit, "verify_research"}) || !strings.Contains(log, "当前仅提交 stage=boards") || strings.Contains(log, "【既往核验背景") || strings.Contains(log, ref) {
						t.Errorf("postclose discovery must precede board submission and member evidence")
					}
					discovered = true
					replyTool(w, "discover", "discover_sector_stocks", `{"universe":true}`)
					return
				}
				if tc.postclose && !boardSent {
					var discoveredOut struct {
						Rows   json.RawMessage `json:"rows"`
						Tables []struct {
							Handle string
							Rows   int
						} `json:"native_tables"`
					}
					if last.Role != "tool" || last.ToolCallID != "discover" || json.Unmarshal([]byte(last.Content), &discoveredOut) != nil || len(discoveredOut.Tables) != 1 || discoveredOut.Tables[0].Rows != 1 || discoveredOut.Tables[0].Handle == "" || len(discoveredOut.Rows) > 0 || strings.Contains(last.Content, "000001.SZ") || strings.Contains(log, ref) {
						t.Errorf("postclose discovery must return native tables without raw stock rows or stock evidence: id=%s", last.ToolCallID)
					}
					boardSent = true
					replyTool(w, "board", sectorSubmit, boardArgs)
					return
				}
				var tool struct {
					Error string `json:"error"`
					Stage string `json:"stage"`
				}
				if last.Role == "tool" {
					if json.Unmarshal([]byte(last.Content), &tool) != nil || tool.Error != "" && !strings.HasPrefix(tool.Error, "NATIVE_FOLLOWUP_REQUIRED") {
						t.Errorf("tool %s returned %s", last.ToolCallID, tool.Error)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
				}
				name, args := "", ""
				next := len(steps)
				switch next {
				case 0:
					if !strings.Contains(log, "既往核验 sector-native-history 标的=000001.SZ") || !strings.Contains(log, "事实版本=sector-fixture.v1") || !strings.Contains(log, "修订=1 状态=observed") || !strings.Contains(log, "日线最低价=10.1 日线最高价=10.5 日线开盘价=10.4 日线收盘价=10.2") || strings.Contains(log, "状态=unverified") || strings.Contains(log, "600001.SH") {
						t.Errorf("wrong or missing scoped history in member prompt")
					}
					if !boardSent {
						t.Errorf("missing board receipt before starting member research")
					}
					name, args = "read_board_members", `{"board_code":"000001.SZ","offset":0}`
					if tc.postclose {
						if !strings.Contains(log, "核查量价承接") || !strings.Contains(last.Content, "focus_codes") {
							t.Error("missing discovery handoff")
						}
						args = `{"board_code":"000001.SZ","codes":["000001.SZ"]}`
					}
				case 1:
					var rows struct {
						Tables []struct {
							Handle, Source string
						} `json:"native_tables"`
					}
					if last.Role != "tool" || last.ToolCallID != fmt.Sprintf("c%d", next) || json.Unmarshal([]byte(last.Content), &rows) != nil || len(rows.Tables) != 1 || rows.Tables[0].Source != "read_board_members" || !strings.HasPrefix(rows.Tables[0].Handle, "n_") {
						t.Errorf("missing native source returned by read_board_members: id=%s", last.ToolCallID)
						break
					}
					stateHandle = rows.Tables[0].Handle
					name, args = "analyze_native", marketJSONString(map[string]any{"inputs": []map[string]string{{"name": "bars", "handle": stateHandle}}, "sql": "SELECT volume FROM bars", "purpose": "核对冻结成员量"})
				case 2:
					var out struct {
						Handle  string
						Preview [][]float64
					}
					if last.Role != "tool" || last.ToolCallID != fmt.Sprintf("c%d", next) || json.Unmarshal([]byte(last.Content), &out) != nil || out.Handle == "" || len(out.Preview) != 1 || !slices.Equal(out.Preview[0], []float64{10}) {
						t.Errorf("missing returned native computation")
						break
					}
					handle = out.Handle
					name, args = sectorSubmit, marketJSONString(map[string]any{"stage": "candidates"})
					if mode == "wrong-repair" {
						name, args = sectorSubmit, candidate("未核验的新计算")
					} else {
						args = candidate("不引用未核验计算")
						break
					}
					fallthrough
				case 3, 4, 5, 6:
					switch next {
					case 3:
						if last.Role != "tool" || !strings.Contains(tool.Error, "NATIVE_FOLLOWUP_REQUIRED") {
							t.Errorf("unchecked candidates did not require verify/discard")
							break
						}
						if mode == "verify" {
							name, args = "verify_research", marketJSONString(map[string]any{"statement": "{{1}}", "evidence": []map[string]any{{"handle": handle, "row": 0, "col": "volume", "value": "10"}}})
						} else {
							name, args = "discard_research", marketJSONString(map[string]string{"handle": handle, "reason": "舍弃，不引用计算值"})
						}
					case 4:
						if mode == "verify" {
							var verified struct {
								Bound    string `json:"bound_statement"`
								Replayed int    `json:"replayed"`
							}
							if last.Role != "tool" || json.Unmarshal([]byte(last.Content), &verified) != nil || verified.Bound != "10" || verified.Replayed < 1 {
								t.Errorf("actual value not verified: %s", tool.Error)
							}
						} else if last.Role != "tool" || !strings.Contains(last.Content, `"status":"discarded_for_submission"`) {
							t.Errorf("actual computation not discarded: %s", tool.Error)
						}
						if mode == "verify" {
							candReason = "已核验成交量 10，不引用未核验计算"
						} else {
							candReason = "舍弃未采用计算，不引用计算数值"
						}
						name, args = sectorSubmit, candidate(candReason)
					case 5:
						if mode == "wrong-repair" {
							if len(payload.Tools) < 2 {
								t.Errorf("mixed completion was not issued within the candidate-capable stage")
							}
							name, args = sectorSubmit, marketJSONString(map[string]any{"stage": "complete", "candidates": []map[string]string{{"code": "000001.SZ"}}})
						} else {
							if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != sectorSubmit || !strings.Contains(log, "已验收候选") || !strings.Contains(log, "000001.SZ") {
								t.Errorf("normal follow-up was not completion-only with accepted candidate")
							}
							name, args = sectorSubmit, `{"stage":"complete"}`
						}
					case 6:
						if mode != "wrong-repair" || len(payload.Tools) != 1 || payload.Tools[0].Function.Name != sectorSubmit || !strings.Contains(log, "已验收候选") || !strings.Contains(log, "000001.SZ") {
							t.Errorf("expected completion-only stage with stored candidate")
						}
						name, args = sectorSubmit, `{"stage":"complete"}`
					}
				}
				if name == "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				steps = append(steps, name)
				replyTool(w, fmt.Sprintf("c%d", next+1), name, args)
			}))
			defer server.Close()
			histAt := anchor.Add(-36 * time.Hour).UTC().Truncate(time.Second)
			histOutcomeAt := histAt.Add(time.Hour)
			seedAt := histAt.Format(time.RFC3339Nano)
			histEntry := research.EntryClaim{ID: "sector-native-history", RunID: 912, EntryID: 71, SubmissionID: 72, ReceiptDigest: "fixture-digest", Branch: tc.historyBranch, Code: "000001.SZ", Day: previous, Low: 10, High: 11, BaseClose: 10.5, PublishedAt: histAt, FinishedAt: histAt}
			histEntry.ForDate = histEntry.Day
			entryRaw, err := json.Marshal(histEntry)
			if err != nil {
				t.Fatal(err)
			}
			histLow, histHigh, histOpen, histClose := 10.1, 10.5, 10.4, 10.2
			entryOutcome := research.EntryOutcome{Low: &histLow, High: &histHigh, Open: &histOpen, Close: &histClose, Status: "observed", Reason: "overlap", Version: "sector-fixture.v1", Evaluator: research.EntryEvaluatorVersion, AvailableAt: histOutcomeAt}
			for _, q := range []string{
				`INSERT INTO job_definition(id,code,name) VALUES(910,'sector_native_fixture','fixture'),(912,'sector_native_history','fixture'),(913,'sector_native_history_in','fixture')`,
				fmt.Sprintf(`INSERT INTO job_run(id,job_id,target_date,status,formal,side_effect_policy,finished_at) VALUES(912,912,'%s','partial',1,'full','%s')`, previous, seedAt),
				fmt.Sprintf(`INSERT INTO task_submission(run_id,task_code,branch_id,agent_id,agent_version_id,model_id,stage,schema_version,version_no,content,received_at) VALUES(912,'fixture','frozen-branch',71,1,72,'fixture','v1',1,'{}','%s')`, histAt.UTC().Format(time.RFC3339Nano)),
				fmt.Sprintf(`INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES('%s',912,'entry_range','%s','%s','%s')`, histEntry.ID, histEntry.ForDate, histEntry.PublishedAt.UTC().Format(time.RFC3339Nano), string(entryRaw)),
				fmt.Sprintf(`INSERT INTO job_run(id,status,attempt_count,session_phase,scope_key,evidence_scope_key,evidence_anchor_at,evidence_cutoff_at,target_date) VALUES(911,'running',1,'%s','global','global','%s','%s','%s')`, run.Phase, anchor.Format(time.RFC3339Nano), cutoff.Format(time.RFC3339Nano), run.ForDate),
				fmt.Sprintf(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','%s','fixture-only',1)`, server.URL),
				`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-sector',1)`,
			} {
				if _, err := store.OLTP.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.postclose {
				if _, err := store.OLTP.Exec(ctx, `INSERT INTO task_submission(run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content) VALUES(911,'workbench_sector_analysis','agent:1','sector_boards','v1',1,1,1,72,'{"boards":[{"board_code":"000001.SZ"}]}')`); err != nil {
					t.Fatal(err)
				}
			}
			outcomeRaw, err := json.Marshal(entryOutcome)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.OLTP.Exec(ctx, `INSERT INTO research_outcome(claim_id,revision,status,fact_version,evaluator,observed_at,body) VALUES(?,1,?,?,?,?,?)`, histEntry.ID, entryOutcome.Status, entryOutcome.Version, entryOutcome.Evaluator, histOutcomeAt.Format(time.RFC3339Nano), string(outcomeRaw)); err != nil {
				t.Fatalf("seed evaluated history: %v", err)
			}
			branch.Prompt = "原板块研选流程"
			issue := executeSectorBranch(ctx, store, run, branch)
			got, err := loadSectorState(ctx, store, run.ID, branch)
			if err != nil || issue != "" || !got.Completed || len(got.Candidates) != 1 || (tc.postclose && (got.Candidates[0].Reason != candReason || (mode == "verify" && !strings.Contains(got.Candidates[0].Reason, "10")) || (mode != "verify" && strings.Contains(got.Candidates[0].Reason, "10")))) {
				t.Fatalf("branch=%q completed=%t candidates=%d err=%v", issue, got.Completed, len(got.Candidates), err)
			}
			if !slices.Equal(got.Candidates[0].Counter, []sectorCounter{{Text: "量能不足", Ref: ref}}) {
				t.Fatal("counter lost on reload")
			}
			run.Agents = []sectorIdentity{branch}
			data, codes, err := sectorReviewInput(run, []sectorState{got})
			if err != nil || len(codes) != 1 || !strings.Contains(string(data), `"counter_evidence":[{"text":"量能不足","evidence_ref":"`+ref+`"}]`) {
				t.Fatal("review lost candidate counter", err)
			}
			for _, stage := range []string{"boards", "candidates", "complete"} {
				var count int
				if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM task_submission WHERE run_id=? AND stage=?`, run.ID, "sector_"+stage).Scan(&count); err != nil || count != 1 {
					t.Fatalf("stage=%s receipts=%d err=%v calls=%d", stage, count, err, len(steps))
				}
			}
		})
	}
}
