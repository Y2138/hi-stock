package executor

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func equityNativeFixture(t *testing.T, script func(call int, tools []string, messages []map[string]any, req map[string]any) (name, args string)) (*sectorRun, sectorIdentity, map[string]any, *atomic.Int32, *storage.Store) {
	t.Helper()
	store := maintenanceTestStore(t)
	ctx := t.Context()
	var calls atomic.Int32
	at := time.Now().In(marketTZ).Add(-2 * time.Minute)
	at = time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), 30, 0, marketTZ)
	day := at.Format(time.DateOnly)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var tools, messages []string
		var parsed []map[string]any
		for _, m := range req["messages"].([]any) {
			msg := m.(map[string]any)
			parsed = append(parsed, msg)
			c, _ := msg["content"].(string)
			messages = append(messages, c)
		}
		for _, tool := range req["tools"].([]any) {
			tools = append(tools, tool.(map[string]any)["function"].(map[string]any)["name"].(string))
		}
		name, args := script(int(calls.Add(1)), tools, parsed, req)
		w.Header().Set("Content-Type", "application/json")
		if name == "" {
			_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, args)
			return
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, name, args)
	}))
	t.Cleanup(server.Close)
	queries := []string{
		`INSERT INTO job_run(id,status,attempt_count,created_at) VALUES(913,'running',1,'` + at.Format(time.RFC3339Nano) + `')`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + server.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-equity',1)`,
		`INSERT INTO company_disclosure(id,notice_id,code,disclosure_day,title,fetched_at,source_url,kind,report_period,fetch_run_id) VALUES(1,'fixture-notice-1','600001.SH','` + day + `','定期报告标题','` + at.Add(-time.Hour).Format(time.RFC3339Nano) + `','https://example.invalid/1','report','2025-12-31',1)`,
	}
	for _, q := range queries {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,name,kind) VALUES (1,'600001.SH','甲','stock'),(2,'600002.SH','乙','stock'),(3,'600003.SH','丙','stock');
INSERT INTO fundamental_snapshot(id,instrument_id,as_of_date,report_period,revenue,source,created_at,raw_summary) SELECT 71,1,'2026-01-04',DATE '2025-12-31',10,'hithink','2026-01-04 08:00:00+00',json_object('disclosure_date_basis','reported','report_date_ms',epoch_ms(TIMESTAMP '2026-01-04'));
INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2026-01-02',true,'2026-01-01 00:00:00+00'),('2026-01-05',true,'2026-01-01 00:00:00+00');
INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,fetched_at,adjustment) VALUES (1,'day','2026-01-02','2026-01-02 07:15:00+00',10,'2026-01-02 08:00:00+00','raw'),(1,'day','2026-01-05','2026-01-05 07:15:00+00',11,'2026-01-05 08:00:00+00','raw');`); err != nil {
		t.Fatal(err)
	}
	run := &sectorRun{ID: 913, Attempt: 1, Scope: "global", Policy: "none", Day: day, Anchor: at, Cutoff: at, Formal: true, Trigger: "cron", Phase: "intraday"}
	b := sectorIdentity{Branch: "agent:1", Agent: 1, Version: 1, Model: 72, Tools: []string{"financial", "valuation"}, Prompt: "只读经营研究"}
	discovery := map[string]any{"companies": []map[string]any{{"code": "600001.SH", "name": "甲"}, {"code": "600002.SH", "name": "乙"}}}
	return run, b, discovery, &calls, store
}

func TestEquityNativeValueStagePlan(t *testing.T) {
	const (
		evidenceRef        = "fundamental_snapshot:600001.SH:71"
		initialConclusions = `{"stage":"conclusions","conclusions":[{"code":"600001.SH","status":"pending","role":"watch","watch_reason":"收入增长，观察下季回款","reason":"已核收入","hypothesis":"回款改善","counterexample":"应收恶化","next_check":"下季应收","evidence_refs":["` + evidenceRef + `"]}]}`
		selection          = `{"stage":"shortlist","shortlist":[{"code":"600001.SH","reason":"甲","comparison":"乙","gap":"原值待核"}]}`
	)
	conclusions := initialConclusions
	var handle, outputHandle, verifiedHandle, verifiedReason string
	run, b, discovery, calls, store := equityNativeFixture(t, func(call int, tools []string, messages []map[string]any, req map[string]any) (string, string) {
		var root map[string]any
		lastTool := ""
		if len(messages) > 0 && messages[len(messages)-1]["role"] == "tool" {
			lastTool, _ = messages[len(messages)-1]["content"].(string)
			if err := json.Unmarshal([]byte(lastTool), &root); err != nil {
				t.Errorf("call %d invalid tool receipt: %v", call, err)
				return "", ""
			}
		}
		if call == 1 || call == 8 {
			if !slices.Equal(tools, []string{valueSubmit}) || req["tool_choice"] == nil || strings.Contains(fmt.Sprint(req), "native_tables") || strings.Contains(fmt.Sprint(req), "analyze_native") {
				t.Errorf("call %d must expose only required original submission: %v, choice %v", call, tools, req["tool_choice"])
				return "", ""
			}
		}
		for _, name := range []string{"query_fundamentals", "analyze_native", "verify_research", valueSubmit} {
			if call > 1 && call < 8 && !slices.Contains(tools, name) {
				t.Errorf("call %d lacks original/native tool %s: %v", call, name, tools)
				return "", ""
			}
		}
		switch call {
		case 1:
			return valueSubmit, selection
		case 2:
			if len(messages) < 2 || messages[0]["role"] != "system" || messages[1]["role"] != "user" || !strings.Contains(messages[1]["content"].(string), "仅核查短名单") {
				t.Error("conclusion lacked analyst stage prompt")
				return "", ""
			}
			for _, msg := range messages[2:] {
				if msg["role"] == "user" && (strings.Contains(fmt.Sprint(msg), `"code":"600002.SH"`) || strings.Contains(fmt.Sprint(msg), `"name":"乙"`)) {
					t.Error("shortlist feedback included unselected market candidates")
				}
			}
			return "query_fundamentals", `{"kind":"financial_panel","codes":["600002.SH"]}`
		case 3:
			if e, _ := root["error"].(string); !strings.Contains(e, "OUT_OF_SCOPE") && !strings.Contains(e, "EVIDENCE_SCOPE_INVALID") || root["native_tables"] != nil {
				t.Errorf("out-of-scope financial query was not refused: %#v", root["error"])
				return "", ""
			}
			return "query_fundamentals", `{"kind":"financial_panel","codes":["600001.SH"]}`
		case 4:
			tables, _ := root["native_tables"].([]any)
			if len(tables) != 1 {
				t.Errorf("expected actual authorized financial table: %s", lastTool)
				return "", ""
			}
			table, _ := tables[0].(map[string]any)
			handle, _ = table["handle"].(string)
			if len(handle) != 14 || !strings.HasPrefix(handle, "n_") || handle == "n_" {
				t.Errorf("financial bridge lacks valid native source: %s", lastTool)
				return "", ""
			}
			rows, _ := root["rows"].([]any)
			found := false
			for _, v := range rows {
				row, ok := v.(map[string]any)
				if ok && row["code"] == "600001.SH" && row["ref"] == evidenceRef && row["report_period"] == "2025-12-31" && row["revenue"] == float64(10) {
					found = true
				}
			}
			if !found {
				t.Errorf("financial source lacks fixture evidence ref/value: expected revenue 10 and ref=%q", evidenceRef)
				return "", ""
			}
			return "analyze_native", fmt.Sprintf(`{"inputs":[{"name":"f","handle":%q}],"sql":"SELECT revenue FROM f WHERE revenue IS NOT NULL","purpose":"核实短名单公司营业收入原值"}`, handle)
		case 5:
			outputHandle, _ = root["handle"].(string)
			preview, _ := root["preview"].([]any)
			var first []any
			if len(preview) > 0 {
				first, _ = preview[0].([]any)
			}
			cols, _ := root["columns"].([]any)
			if len(outputHandle) != 14 || !strings.HasPrefix(outputHandle, "n_") || outputHandle == handle || outputHandle == "n_" || root["rows"] != float64(1) || len(preview) != 1 || !slices.Equal(cols, []any{"revenue"}) || len(first) != 1 || first[0] != float64(10) {
				t.Errorf("native financial calculation expected 1 row (revenue=10), got %d rows, columns %v, preview %v, handle %q", root["rows"], root["columns"], root["preview"], outputHandle)
				return "", ""
			}
			return valueSubmit, conclusions
		case 6:
			if e, _ := root["error"].(string); !strings.HasPrefix(e, "NATIVE_FOLLOWUP_REQUIRED") {
				t.Errorf("unverified conclusions were not refused: %v", root)
				return valueSubmit, `{"stage":"complete","summary":"test stopped"}`
			}
			if !strings.Contains(fmt.Sprint(messages), "收入增长，观察下季回款") {
				t.Errorf("missing original conclusions in feedback: %s", lastTool)
			}
			return "verify_research", fmt.Sprintf(`{"statement":"已核实营业收入为{{1}}","evidence":[{"handle":%q,"row":0,"col":"revenue","value":"10"}]}`, outputHandle)
		case 7:
			refs, _ := root["evidence"].([]any)
			var ev map[string]any
			if len(refs) > 0 {
				ev, _ = refs[0].(map[string]any)
			}
			verifiedHandle, _ = ev["handle"].(string)
			verifiedReason, _ = root["bound_statement"].(string)
			handles, _ := root["handles"].([]any)
			sourceIDs, _ := root["source_ids"].([]any)
			if verifiedHandle != outputHandle || len(sourceIDs) != 1 || sourceIDs[0] != handle || !slices.Contains(handles, any(outputHandle)) || root["bound_statement"] != "已核实营业收入为10" || root["replayed"] != float64(1) || ev["value"] != "10" {
				t.Errorf("verification lost real calculation or provenance: %s", lastTool)
				return "", ""
			}
			if verifiedReason == "" || !strings.Contains(verifiedReason, "10") {
				t.Errorf("verification returned no bound numeric statement: %s", lastTool)
				return "", ""
			}
			conclusions = strings.Replace(initialConclusions, `"reason":"已核收入"`, fmt.Sprintf(`"reason":%q`, verifiedReason), 1)
			return valueSubmit, conclusions
		case 8:
			if len(messages) < 2 || messages[len(messages)-1]["role"] != "user" || !strings.Contains(fmt.Sprint(messages[len(messages)-1]), verifiedReason) || !strings.Contains(fmt.Sprint(messages[len(messages)-1]), evidenceRef) || strings.Contains(fmt.Sprint(messages[len(messages)-1]), handle) || strings.Contains(fmt.Sprint(messages[len(messages)-1]), outputHandle) || strings.Contains(fmt.Sprint(messages[len(messages)-1]), verifiedHandle) {
				t.Errorf("accepted conclusion lacks computation, provenance or original ref: %s", lastTool)
				return "", ""
			}
			return valueSubmit, `{"stage":"complete","summary":"已核实营业收入10，关注下季回款"}`
		default:
			t.Errorf("unexpected model call %d, tools %v", call, tools)
		}
		return "", ""
	})
	out, err := executeValueBranch(t.Context(), store, *run, b, "价值二-企业质量派", discovery)
	if !t.Failed() && (err != nil || out["status"] != "completed" || out["summary"] != "已核实营业收入10，关注下季回款" || out["checked_count"] != 1 || out["verified_count"] != 1 || calls.Load() != 8 || handle == "" || outputHandle == "" || verifiedHandle != outputHandle) {
		t.Fatalf("value result = %v, error = %v, calls = %d, handles = %q/%q/%q", out, err, calls.Load(), handle, outputHandle, verifiedHandle)
	}
	if !t.Failed() {
		counts, _ := out["counts"].(map[string]int)
		findings, _ := out["conclusions"].([]map[string]any)
		if counts["pending"] != 1 || len(counts) != 4 || len(findings) != 1 || findings[0]["code"] != "600001.SH" || findings[0]["status"] != "pending" || findings[0]["role"] != "watch" || findings[0]["watch_reason"] != "收入增长，观察下季回款" || verifiedReason == "" || findings[0]["reason"] != verifiedReason || !strings.Contains(fmt.Sprint(verifiedReason), "10") || findings[0]["hypothesis"] != "回款改善" || findings[0]["counterexample"] != "应收恶化" || findings[0]["next_check"] != "下季应收" || !slices.Equal(findings[0]["evidence_refs"].([]string), []string{evidenceRef}) {
			t.Fatalf("unexpected accepted counts or pending/watch receipt: %v, %#v", counts, findings)
		}
	}
}

func TestEquityNativeWatchDispatch(t *testing.T) {
	for _, test := range []struct{ name, summary, point, followUp string }{
		{"verify", "本股两个交易日收盘价的最大值为11，不是盘中最高价", "本股两交易日收盘价最大值为11，不是盘中最高价", "verify_research"},
		{"discard", "本股日线仅作流程验证，未采用计算", "两交易日行情已取，不采用计算值", "discard_research"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var outputHandle string
			_, _, _, calls, store := equityNativeFixture(t, func(call int, tools []string, messages []map[string]any, req map[string]any) (string, string) {
				var root map[string]any
				lastRole, lastContent := "", ""
				if len(messages) > 0 {
					last := messages[len(messages)-1]
					lastRole, _ = last["role"].(string)
					lastContent, _ = last["content"].(string)
					if lastRole == "tool" {
						if err := json.Unmarshal([]byte(lastContent), &root); err != nil {
							t.Errorf("call %d invalid tool receipt: %v", call, err)
							return "", ""
						}
						if root["secrets"] != nil || (root["error"] == "OUT_OF_SCOPE" && root["native_tables"] != nil) {
							t.Errorf("call %d captured an unauthorized source: %s", call, lastContent)
							return "", ""
						}
					}
				}
				if !slices.Contains(tools, watchSubmit) || slices.Contains(tools, "read_watch_panel") || slices.Contains(tools, "read_watch_financials") || slices.Contains(tools, "query_disclosures") {
					t.Errorf("call %d exposed ungranted financial tools or omitted original submit: %v", call, tools)
					return "", ""
				}
				if call == 1 {
					if !slices.Contains(tools, "read_instrument_bars") || !slices.Contains(tools, "analyze_native") || strings.Contains(fmt.Sprint(req), "native_tables") {
						t.Errorf("market-only round must expose the native tools without captured tables: %v", tools)
						return "", ""
					}
					if len(messages) < 2 || !strings.Contains(messages[1]["content"].(string), "无财报工具权限") {
						t.Errorf("missing original financial permission gap: %v", messages)
						return "", ""
					}
					return "read_instrument_bars", `{}`
				}
				if call == 2 {
					tables, _ := root["native_tables"].([]any)
					if len(tables) != 1 {
						t.Errorf("expected one native table for authorized market bars: %s", lastContent)
						return "", ""
					}
					handle, _ := tables[0].(map[string]any)["handle"].(string)
					if !strings.HasPrefix(handle, "n_") || len(handle) < 8 {
						t.Errorf("invalid opaque source handle: %s", lastContent)
						return "", ""
					}
					return "analyze_native", fmt.Sprintf(`{"inputs":[{"name":"bars","handle":%q}],"sql":"SELECT max(close) AS price FROM bars","purpose":"核对本股两交易日收盘价最大值，不是盘中最高价"}`, handle)
				}
				if call == 3 {
					outputHandle, _ = root["handle"].(string)
					cols, _ := root["columns"].([]any)
					preview, _ := root["preview"].([]any)
					var first []any
					if len(preview) > 0 {
						first, _ = preview[0].([]any)
					}
					if !strings.HasPrefix(outputHandle, "n_") || len(outputHandle) < 8 || root["rows"] != float64(1) || !slices.Equal(cols, []any{"price"}) || len(first) != 1 || first[0] != float64(11) {
						t.Errorf("expected one computed price row of 11: %s", lastContent)
						return "", ""
					}
				}
				if call == 3 || call == 5 {
					return watchSubmit, fmt.Sprintf(`{"summary":%q,"points":[%q],"evidence":["bar:600001.SH:2026-01-05:raw"],"counter_evidence":[],"invalidation":"低于观察范围","gaps":[]}`, test.summary, test.point)
				}
				if call == 4 {
					e, _ := root["error"].(string)
					if lastRole != "tool" || !strings.Contains(e, "NATIVE_FOLLOWUP_REQUIRED") {
						t.Errorf("original watch submission passed before resolution: %#v", root["error"])
					}
					if test.followUp == "discard_research" {
						return test.followUp, fmt.Sprintf(`{"handle":%q,"reason":"只验证隔离流程，不采用计算"}`, outputHandle)
					}
					return test.followUp, fmt.Sprintf(`{"statement":"本股两交易日收盘价最大值为{{1}}","evidence":[{"handle":%q,"row":0,"col":"price","value":"11"}]}`, outputHandle)
				}
				if call == 5 {
					if test.followUp == "discard_research" {
						if root["status"] != "discarded_for_submission" || root["source_unchanged"] != true || root["handle"] != outputHandle {
							t.Errorf("expected explicit discard of the computed handle: %s", lastContent)
						}
					} else {
						proof, _ := root["evidence"].([]any)
						if root["bound_statement"] != "本股两交易日收盘价最大值为11" || root["replayed"] != float64(1) || len(proof) != 1 || proof[0].(map[string]any)["value"] != "11" {
							t.Errorf("expected original verification of 11: %s", lastContent)
						}
					}
					return watchSubmit, fmt.Sprintf(`{"summary":%q,"points":[%q],"evidence":["bar:600001.SH:2026-01-05:raw"],"counter_evidence":[],"invalidation":"低于观察范围","gaps":[]}`, test.summary, test.point)
				}
				t.Errorf("unexpected model call %d, tools %v", call, tools)
				return "", ""
			})
			cutoff := time.Date(2026, 1, 5, 18, 0, 0, 0, marketTZ)
			v := agentTaskVersion{agent: "21", id: "1", number: 1, modelID: 72, tools: []string{"market"}, prompt: "只读自选"}
			out, issue := (&WatchExecutors{store: store}).watchBranch(t.Context(), 913, 1, "2026-01-05", "2026-01-02", "600001.SH", "test", cutoff, false, nil, v)
			if issue != "" || out == nil || out.Summary != test.summary || !slices.Equal(out.Points, []string{test.point}) || !slices.Equal(out.Evidence, []string{"bar:600001.SH:2026-01-05:raw"}) || !slices.Contains(out.Gaps, "无财报工具权限") || calls.Load() != 5 {
				t.Errorf("original watch acceptance failed: out=%+v issue=%q calls=%d", out, issue, calls.Load())
			}
		})
	}
}

func TestEquityNativeTopicOriginalVerdict(t *testing.T) {
	const verdict = `{"topic_code":"copper","symbol_code":"600001.SH","trade_date":"2026-01-05","recommend_score":60,"verdict":"watch","summary_md":"铜主连收盘为70000，仅作观察","data_gaps":["仅验证流程"]}`
	var handle, outputHandle, verifiedText string
	run, _, _, calls, store := equityNativeFixture(t, func(call int, tools []string, messages []map[string]any, req map[string]any) (string, string) {
		var root map[string]any
		lastTool, lastRole := "", ""
		if len(messages) > 0 {
			last := messages[len(messages)-1]
			lastRole, _ = last["role"].(string)
			if lastTool, _ = last["content"].(string); lastRole == "tool" {
				if err := json.Unmarshal([]byte(lastTool), &root); err != nil {
					t.Errorf("call %d invalid tool receipt: %v", call, err)
					return "", ""
				}
				if (root["secrets"] != nil || root["error"] == "OUT_OF_SCOPE") && root["native_tables"] != nil {
					t.Errorf("call %d captured an unauthorized source: %s", call, lastTool)
					return "", ""
				}
				if data, ok := root["data"].(map[string]any); ok && data["secrets"] != nil {
					t.Errorf("call %d captured an unauthorized source: %s", call, lastTool)
					return "", ""
				}
			}
		}
		if strings.Contains(fmt.Sprint(req), `"secrets":"DENIED"`) {
			t.Errorf("call %d exposed unauthorized data: %v", call, req)
			return "", ""
		}
		isError := func(expected string) bool {
			e, _ := root["error"].(string)
			if lastRole != "tool" || !strings.Contains(e, expected) {
				t.Errorf("call %d expected error %q, got %#v (%s)", call, expected, root["error"], lastTool)
				return false
			}
			return true
		}
		hasNested := func(want string) bool {
			var schema map[string]any
			for _, raw := range req["tools"].([]any) {
				function := raw.(map[string]any)["function"].(map[string]any)
				if function["name"] == "submit_topic_verdict" {
					schema, _ = function["parameters"].(map[string]any)
				}
			}
			props, _ := schema["properties"].(map[string]any)
			return schema != nil && props[want] != nil
		}
		switch call {
		case 1:
			if submit := slices.Index(tools, "submit_topic_verdict"); submit < 0 || slices.Index(tools, "analyze_native") < 0 || slices.Index(tools, "query_commodity") < 0 || slices.Index(tools, "query_disclosures") < 0 ||
				!slices.Contains(tools, "search_experiences") || !slices.Contains(tools, "get_market_bars") ||
				slices.Contains(tools, "query_research_news") {
				t.Errorf("expected original tools, allowed sources and native tools: %v", tools)
				return "", ""
			}
			if !hasNested("recommend_score") || hasNested("conclusions") || req["tool_choice"] != nil {
				t.Errorf("topic must keep original verdict schema and allow source reads in the same round: %s / %v", lastTool, req["tool_choice"])
				return "", ""
			}
			return "query_commodity", `{"symbol":"AU"}`
		case 2:
			if !isError("OUT_OF_SCOPE") || root["native_tables"] != nil {
				t.Errorf("out-of-topic AU must remain refused: %#v", root)
			}
			return "query_commodity", `{"symbol":"CU"}`
		case 3:
			tables, _ := root["native_tables"].([]any)
			rows, _ := root["rows"].([]any)
			if len(tables) != 1 || len(rows) != 1 {
				t.Errorf("expected exactly the authorized CU row with a native source handle: %s", lastTool)
				return "", ""
			}
			table, _ := tables[0].(map[string]any)
			row, _ := rows[0].(map[string]any)
			handle, _ = table["handle"].(string)
			if !strings.HasPrefix(handle, "n_") || len(handle) < 8 || table["source"] != "query_commodity" || row["close"] != float64(70000) || row["ref"] != "commodity:CUZL.SHFE:2026-01-05" || row["code"] != "CUZL.SHFE" {
				t.Errorf("captured CU table lacks actual handle or source row: %s", lastTool)
				return "", ""
			}
			return "analyze_native", fmt.Sprintf(`{"inputs":[{"name":"bars","handle":%q}],"sql":"SELECT close FROM bars","purpose":"核对铜主连收盘价"}`, handle)
		case 4:
			if req["tool_choice"] != nil {
				t.Error("native calculation should be callable in original round")
			}
			outputHandle, _ = root["handle"].(string)
			preview, _ := root["preview"].([]any)
			var first []any
			if len(preview) > 0 {
				first, _ = preview[0].([]any)
			}
			cols, _ := root["columns"].([]any)
			if !strings.HasPrefix(outputHandle, "n_") || len(outputHandle) < 8 || outputHandle == handle || root["rows"] != float64(1) || len(preview) != 1 || !slices.Equal(cols, []any{"close"}) || len(first) != 1 || first[0] != float64(70000) {
				t.Errorf("expected isolated SELECT close to return one 70000 row: %s", lastTool)
				return "", ""
			}
			return "submit_topic_verdict", verdict
		case 5:
			if !isError("NATIVE_FOLLOWUP_REQUIRED") {
				t.Errorf("original submit must reject an unverified calculation: %#v", root)
			}
			return "verify_research", fmt.Sprintf(`{"statement":"铜主连收盘为{{1}}","evidence":[{"handle":%q,"row":0,"col":"close","value":"70000"}]}`, outputHandle)
		case 6:
			verifiedText, _ = root["bound_statement"].(string)
			proofs, _ := root["evidence"].([]any)
			if verifiedText != "铜主连收盘为70000" || root["replayed"] != float64(1) || len(proofs) != 1 {
				t.Errorf("unexpected verification receipt for 70000: %s", lastTool)
				return "", ""
			}
			proof, _ := proofs[0].(map[string]any)
			if proof["handle"] != outputHandle || proof["row"] != float64(0) || proof["col"] != "close" || proof["value"] != "70000" {
				t.Errorf("verification must retain the actual computed row: %s", lastTool)
				return "", ""
			}
			return "submit_topic_verdict", verdict
		default:
			t.Errorf("unexpected model call %d, tools %v", call, tools)
		}
		return "", ""
	})
	cutoff := time.Date(2026, 1, 5, 18, 0, 0, 0, marketTZ)
	run.Day, run.Anchor, run.Cutoff = "2026-01-05", cutoff, cutoff
	if _, err := store.OLTP.Exec(t.Context(), `INSERT OR REPLACE INTO research_topic(code, name, job_code, branch_id, category, enabled) VALUES ('copper','铜','topic_nonferrous','copper','commodity',1);
INSERT INTO research_topic_symbol(topic_code,symbol_code,symbol_name,industry_code,tradable) VALUES('copper','600001.SH','甲','881101.TI',1);
INSERT INTO market_instrument(id,code,name,kind,updated_at) VALUES(15,'CUZL.SHFE','沪铜主连','futures','2026-01-05T07:00:00Z');
INSERT INTO market_futures_contract(instrument_id,commodity_code,contract_kind,price_unit,updated_at) VALUES(15,'CU','main_continuous','元/吨','2026-01-05T07:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLAP.DB.ExecContext(t.Context(), `INSERT INTO market_instrument(id,code,name,kind) VALUES(15,'CUZL.SHFE','沪铜主连','futures');
INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,fetched_at,channel) VALUES(15,'futures_day','2026-01-05','2026-01-05 07:15:00+00',70000,'2026-01-05 08:00:00+00','fixture');`); err != nil {
		t.Fatal(err)
	}
	item := topicBranch{TopicCode: "copper", TopicName: "铜", BranchID: "copper", Category: "commodity", CommodityCodes: []string{"CUZL.SHFE"}, Symbols: []topicBranchSymbol{{Code: "600001.SH", Name: "甲", Tradable: true}}}
	branch := topicAgentBranch{AgentID: 1, AgentVersionID: 1, ModelID: 72, Tools: []string{"get_commodity_macro", "financial"}, Prompt: "只读主题"}
	tr := topicRun{ID: 913, Code: "topic_nonferrous", Day: run.Day, Attempt: 1, Anchor: cutoff, Cutoff: cutoff}
	_, issue := runTopicBranch(t.Context(), store, tr, branch, item)
	if issue != "" || calls.Load() != 6 {
		t.Fatalf("topic must preserve original verdict and rejection semantics: issue=%q calls=%d", issue, calls.Load())
	}
	var count, recommend int
	var summary string
	if err := store.OLTP.Reader.QueryRow(`SELECT COUNT(*), MAX(recommend_score), MAX(summary_md) FROM research_daily_verdict WHERE topic_code='copper' AND symbol_code='600001.SH'`).Scan(&count, &recommend, &summary); err != nil || count != 1 || recommend != 60 || !strings.Contains(summary, verifiedText) {
		t.Fatalf("expected one persisted verdict carrying the verification: count=%d score=%d summary=%q err=%v", count, recommend, summary, err)
	}
}
