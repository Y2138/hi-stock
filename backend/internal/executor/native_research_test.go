package executor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
)

func TestPlannedResearchOnlyExposesStageReads(t *testing.T) {
	read := llm.RegisteredTool{Spec: llm.ToolSpec{Name: "query_market"}, Version: "research.v1", FrozenProjection: true, NativeSource: true, Handler: func(context.Context, json.RawMessage) (any, error) {
		t.Fatal("registration executed a read")
		return nil, nil
	}}
	mutable, action, submit := read, read, read
	mutable.Spec.Name, mutable.FrozenProjection = "other_read", false
	action.Spec.Name, action.Kind = "other_action", llm.ToolKindAction
	submit.Spec.Name, submit.Kind = "submit_other", llm.ToolKindSubmit
	for _, cutoff := range []time.Time{{}, time.Now().Add(-time.Hour)} {
		opts := llm.LoopOptions{PlanResearchTools: []string{"stale"}}
		tools, compute := plannedResearch(nil, []llm.RegisteredTool{read, mutable, action, submit}, cutoff, &opts)
		if compute == cutoff.IsZero() || len(opts.PlanResearchTools) != len(tools) || len(tools) == 0 || tools[0].Spec.Name != "query_market" {
			t.Fatal(opts.PlanResearchTools, compute)
		}
		for _, name := range opts.PlanResearchTools[1:] {
			if !compute || !nativeActionName(name) {
				t.Fatal(name)
			}
		}
	}
}

func TestCitedNativeStatements(t *testing.T) {
	const claim = "成交量为 10"
	proofs := map[string][]research.VerifiedReference{claim: {{Handle: "local"}}, "10": {{Handle: "local"}}}
	s := nativeState{proofs: proofs}
	ctx := context.WithValue(t.Context(), citedStatementsKey{}, s.nativeBoundStatements())
	clear(proofs)
	if got := citedNativeStatements(ctx, "背景。成交量为 10。", claim); len(got) != 1 || got[0] != claim {
		t.Fatalf("expected a single matched statement: %v", got)
	}
	if got := citedNativeStatements(ctx, "成交量为 100", "并非成交量为 10", "10"); len(got) != 0 {
		t.Fatalf("incorrect attribution: %v", got)
	}
	if got := citedNativeStatements(t.Context(), claim); len(got) != 0 {
		t.Fatal("proof crossed submission contexts")
	}
}

// The isolated calculation worker re-executes the Go test executable. Route
// that mode before the normal executor suite is started.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == research.WorkerArg {
		research.Worker(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func nativeTestRead(calls *atomic.Int32) llm.RegisteredTool {
	return llm.RegisteredTool{Version: "v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_market_bars", Parameters: map[string]any{"type": "object"}}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		calls.Add(1)
		payload := map[string]any{"rows": []map[string]any{{"code": "600000.SH", "close": 10.5}, {"code": "600001.SH", "close": 21.0}}}
		return payload, nil
	}}
}

func nativeTestTool(tools []llm.RegisteredTool, name string) llm.RegisteredTool {
	for _, t := range tools {
		if t.Spec.Name == name {
			return t
		}
	}
	return llm.RegisteredTool{}
}

func nativeModelJSON(t *testing.T, got any) json.RawMessage {
	t.Helper()
	// Marshal the exact value the loop sends to the model. Untyped []byte
	// encodes as base64 instead of the native JSON object.
	wire, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal model payload: %v", err)
	}
	var visible map[string]json.RawMessage
	if json.Unmarshal(wire, &visible) != nil || visible == nil {
		t.Fatalf("model payload is not a JSON object: %s", wire)
	}
	return json.RawMessage(wire)
}

func TestNativeResearchNoDataPreservesOriginalContract(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	var calls atomic.Int32
	read := nativeTestRead(&calls)
	submit := llm.RegisteredTool{Version: "v1", Spec: llm.ToolSpec{Name: "submit_research"}, Handler: func(context.Context, json.RawMessage) (any, error) { return map[string]any{"accepted": true}, nil }}
	opts := llm.LoopOptions{}
	// Only reads plus original submission is still an unmodified submit.
	tools := withNativeResearch([]llm.RegisteredTool{read, submit}, at, &opts)
	if len(tools) != 6 {
		t.Fatalf("tool count = %d", len(tools))
	}
	got, err := opts.Invoke(t.Context(), read, json.RawMessage(`{}`))
	if err != nil || calls.Load() != 1 {
		t.Fatalf("data/source = %d %v", calls.Load(), err)
	}
	model := nativeModelJSON(t, got)
	var modelPayload map[string]json.RawMessage
	if json.Unmarshal(model, &modelPayload) != nil {
		t.Fatalf("invalid model payload: %s", model)
	}
	var tables []map[string]any
	if json.Unmarshal(modelPayload["native_tables"], &tables) != nil || len(tables) != 1 || len(tables[0]["columns"].([]any)) != 2 || tables[0]["rows"] != float64(2) {
		t.Fatalf("handle discovery=%#v", tables)
	}
	var originalRows []map[string]any
	if json.Unmarshal(modelPayload["rows"], &originalRows) != nil || len(originalRows) != 2 {
		t.Fatalf("original rows lost: %#v", modelPayload)
	}
	// Original typed response remains unchanged. Model receives a copy with an
	// untrusted stale native_tables field replaced by real handles only.
	payload := map[string]any{"rows": []map[string]any{{"close": 10.5}}, "native_tables": []any{map[string]any{"handle": "forged"}}}
	otherOpts := llm.LoopOptions{Invoke: func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		return llm.EvidenceResult{Payload: payload}, nil
	}}
	readHandler := read
	readHandler.Handler = func(context.Context, json.RawMessage) (any, error) { return payload, nil }
	otherTools := withNativeResearch([]llm.RegisteredTool{readHandler}, at, &otherOpts)
	modelCopy, err := otherOpts.Invoke(t.Context(), readHandler, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(payload["native_tables"].([]any)) != 1 || payload["native_tables"].([]any)[0].(map[string]any)["handle"] != "forged" {
		t.Fatal("source map was modified")
	}
	modelCopyJSON := nativeModelJSON(t, modelCopy)
	if strings.Contains(string(modelCopyJSON), "forged") || len(otherTools) != 5 {
		t.Fatalf("model table metadata=%s", modelCopyJSON)
	}
	replayed := json.RawMessage(`{"rows":[{"close":7.5,"code":"600002.SH"}],"native_tables":[{"handle":"forged"}],"extra":"keep"}`)
	replayedOpts := llm.LoopOptions{Invoke: func(context.Context, llm.RegisteredTool, json.RawMessage) (any, error) { return replayed, nil }}
	replayedTools := withNativeResearch([]llm.RegisteredTool{readHandler}, at, &replayedOpts)
	replayedModel, err := replayedOpts.Invoke(t.Context(), readHandler, json.RawMessage(`{}`))
	replayedModelJSON := nativeModelJSON(t, replayedModel)
	if err != nil || !strings.Contains(string(replayed), "forged") || !strings.Contains(string(replayed), "keep") || strings.Contains(string(replayedModelJSON), "forged") || !strings.Contains(string(replayedModelJSON), "keep") || len(replayedTools) != 5 {
		t.Fatalf("replayed envelope copy: %s %v %s", replayedModel, err, replayed)
	}
	var envelope struct {
		Rows   []map[string]any `json:"rows"`
		Tables []map[string]any `json:"native_tables"`
	}
	if json.Unmarshal(replayedModelJSON, &envelope) != nil || len(envelope.Rows) != 1 || len(envelope.Tables) != 1 || len(envelope.Rows[0]) != 2 || envelope.Rows[0]["close"] != 7.5 || envelope.Rows[0]["code"] != "600002.SH" {
		t.Fatalf("replayed rows=%s", replayedModelJSON)
	}
	catalog, err := nativeTestTool(replayedTools, "read_native_result").Handler(t.Context(), json.RawMessage(`{"handle":"","offset":0,"limit":1}`))
	h := envelope.Tables[0]["handle"].(string)
	rv, err2 := nativeTestTool(replayedTools, "read_native_result").Handler(t.Context(), json.RawMessage(`{"handle":"`+h+`","offset":0,"limit":1}`))
	if err != nil || err2 != nil || !strings.Contains(string(nativeModelJSON(t, catalog)), h) || rv.(map[string]any)["columns"].([]string)[0] != "close" || len(rv.(map[string]any)["preview"].([][]any)) != 1 {
		t.Fatalf("replayed table read=%#v %#v %v %v", catalog, rv, err, err2)
	}
	readOut, err := nativeTestTool(tools, "read_native_result").Handler(t.Context(), json.RawMessage(`{"handle":"","offset":0,"limit":1}`))
	if err != nil || len(readOut.(map[string]any)["tables"].([]map[string]any)) != 1 {
		t.Fatalf("source catalog=%#v %v", readOut, err)
	}
	catalogHandle := readOut.(map[string]any)["tables"].([]map[string]any)[0]["handle"].(string)
	page, err := nativeTestTool(tools, "read_native_result").Handler(t.Context(), json.RawMessage(`{"handle":"`+catalogHandle+`","offset":1,"limit":1}`))
	pageRows := page.(map[string]any)["preview"].([][]any)
	if err != nil || page.(map[string]any)["rows"] != 2 || len(pageRows) != 1 || pageRows[0][1] != "600001.SH" || page.(map[string]any)["next_offset"] != 2 {
		t.Fatalf("paging=%#v %v", page, err)
	}
	accepted, err := opts.Invoke(t.Context(), submit, json.RawMessage(`{}`))
	if err != nil || accepted.(map[string]any)["accepted"] != true {
		t.Fatalf("unchanged submit = %#v %v", accepted, err)
	}
}

func TestNativeResearchInheritsNoPrerequisitesOrImpersonations(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	read := nativeTestRead(new(atomic.Int32))
	for _, name := range []string{"search_experiences", "search_experiences", "read_portfolio_positions", "query_disclosures", "submit_research"} {
		bad := read
		bad.Spec.Name = name
		bad.Version = "v1"
		bad.NativeSource = false
		opts := llm.LoopOptions{}
		tools := withNativeResearch([]llm.RegisteredTool{bad}, at, &opts)
		if len(tools) != 1 || opts.Invoke != nil {
			t.Fatalf("denied tool %s=%d", name, len(tools))
		}
	}
	bad := read
	bad.Version = "sector-finance.v1"
	bad.Spec.Name = "query_fundamentals"
	bad.NativeSource = false
	if got := withNativeResearch([]llm.RegisteredTool{bad}, at, new(llm.LoopOptions)); len(got) != 1 {
		t.Fatal("unapproved version exposed research tools")
	}
	if got := withNativeResearch([]llm.RegisteredTool{read}, time.Time{}, new(llm.LoopOptions)); len(got) != 1 {
		t.Fatal("missing asOf exposed research tools")
	}
}

func TestNativeResearchCaptureFollowsSuccessfulOriginalInvoke(t *testing.T) {
	var calls atomic.Int32
	read := nativeTestRead(&calls)
	at := time.Now().Add(-time.Minute)
	submit := llm.RegisteredTool{Version: "v1", Spec: llm.ToolSpec{Name: "submit_research"}, Handler: func(context.Context, json.RawMessage) (any, error) { return "ok", nil }}
	opts := llm.LoopOptions{Invoke: func(context.Context, llm.RegisteredTool, json.RawMessage) (any, error) {
		calls.Add(10)
		return nil, errors.New("EVIDENCE_NOT_FOUND")
	}}
	submit.Kind = llm.ToolKindSubmit
	tools := withNativeResearch([]llm.RegisteredTool{read, submit}, at, &opts)
	if _, err := opts.Invoke(t.Context(), read, json.RawMessage(`{}`)); err == nil || calls.Load() != 10 {
		t.Fatalf("original rejection not retained: %v %d", err, calls.Load())
	}
	if _, err := tools[len(tools)-3].Handler(t.Context(), json.RawMessage(`{"handle":"n_0123456789ab","offset":0,"limit":1}`)); err == nil {
		t.Fatal("rejected source response created a readable table")
	}
}

func TestNativeResearchRejectsCancelledContextBeforeInvoking(t *testing.T) {
	var calls atomic.Int32
	read := nativeTestRead(&calls)
	opts := llm.LoopOptions{}
	tools := withNativeResearch([]llm.RegisteredTool{read}, time.Now().Add(-time.Minute), &opts)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := opts.Invoke(ctx, read, json.RawMessage(`{}`)); err == nil {
		t.Fatal("cancelled source succeeded")
	}
	for _, tool := range tools[1:] {
		if tool.Spec.Name == "read_market_bars" {
			continue
		}
		raw, _ := json.Marshal(map[string]any{"statement": "计{{1}}", "evidence": []any{map[string]any{"handle": "n_000000000000", "row": 0, "col": "close", "value": "10.5"}}})
		if _, err := tool.Handler(ctx, raw); err == nil {
			t.Fatalf("cancelled %s succeeded", tool.Spec.Name)
		}
	}
}

func TestNativeResearchLoopCacheHitAndVerifyBeforeSubmit(t *testing.T) {
	for _, tc := range []struct{ name, version string }{{"submit_research", "v1"}, {valueSubmit, valueReceiptVersion}, {"submit_market_commentary", marketSubmissionSchema}} {
		t.Run(tc.name+"/"+tc.version, func(t *testing.T) { nativeResearchLoopCheck(t, tc.name, tc.version) })
	}
}

// Follow an actual OpenAI-protocol tool loop: cached source read, calculation,
// rejection of premature and bad-reference submissions, verification, original submit.
func nativeResearchLoopCheck(t *testing.T, name, version string) {
	var reads atomic.Int32
	var submits atomic.Int32
	at := time.Now().Add(-time.Minute)
	read := llm.RegisteredTool{Version: "v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_market_bars", Parameters: map[string]any{"type": "object"}}, Handler: func(context.Context, json.RawMessage) (any, error) {
		reads.Add(1)
		return nil, errors.New("cache fixture should not invoke source handler")
	}}
	submit := llm.RegisteredTool{Version: version, Spec: llm.ToolSpec{Name: name}, Handler: func(context.Context, json.RawMessage) (any, error) {
		submits.Add(1)
		return map[string]any{"native": false, "accepted": true}, nil
	}}
	cached := map[string]any{"rows": []map[string]any{{"close": 10.5, "code": "600000.SH"}, {"close": 21.0, "code": "600001.SH"}}}
	opts := llm.LoopOptions{MaxSteps: 12, RequiredSubmission: name, Invoke: func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		if tool.Spec.Name == read.Spec.Name && tool.Version == read.Version {
			return cached, nil
		}
		return tool.Handler(ctx, args)
	}}
	tools := withNativeResearch([]llm.RegisteredTool{read, submit}, at, &opts)
	if len(tools) != 6 || submits.Load() != 0 {
		t.Fatalf("tools = %d", len(tools))
	}
	var mu sync.Mutex
	seen := map[string]string{}
	initial := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		mu.Lock()
		defer mu.Unlock()
		clear(seen)
		for k, v := range initial {
			seen[k] = v
		}
		for _, m := range request.Messages {
			if m.Role == "tool" && m.ToolCallID != "" {
				seen[m.ToolCallID] = m.Content
				initial[m.ToolCallID] = m.Content
			}
		}
		_, hasCompute := seen["compute"]
		_, hasBlocked := seen["blocked"]
		var calls []llm.ToolCall
		send := func(id, name, args string) { calls = append(calls, llm.ToolCall{ID: id, Name: name, Arguments: args}) }
		var computedResult struct {
			Handle string `json:"handle"`
		}
		var sourceSummary struct {
			Tables []struct {
				Handle string `json:"handle"`
			} `json:"native_tables"`
		}
		_ = json.Unmarshal([]byte(seen["read"]), &sourceSummary)
		_ = json.Unmarshal([]byte(seen["compute"]), &computedResult)
		switch {
		case seen["read"] == "":
			send("read", "read_market_bars", `{}`)
		case len(sourceSummary.Tables) != 1 || len(sourceSummary.Tables[0].Handle) != 14:
			t.Logf("source message=%+v toolcalls=%+v", initial, request.Messages)
			send("refused", name, `{}`)
		case !hasCompute:
			send("compute", "analyze_native", `{"inputs":[{"name":"bars","handle":"`+sourceSummary.Tables[0].Handle+`"}],"sql":"select code, close from bars order by code","purpose":"核对价格"}`)
		case computedResult.Handle == "":
			send("discard", "discard_research", `{"handle":"`+sourceSummary.Tables[0].Handle+`","reason":"计算失败"}`)
		case !hasBlocked:
			send("blocked", name, `{}`)
		case seen["badverify"] == "":
			send("badverify", "verify_research", `{"statement":"数值{{1}}","evidence":[{"handle":"`+computedResult.Handle+`","row":0,"col":"close","value":"99.0"}]}`)
		case seen["verify"] == "":
			send("verify", "verify_research", `{"statement":"对照 {{1}} 与 {{2}}。","evidence":[{"handle":"`+computedResult.Handle+`","row":0,"col":"close","value":"10.5"},{"handle":"`+computedResult.Handle+`","row":1,"col":"close","value":"21.0"}]}`)
		default:
			send("done", name, `{"answer":"original"}`)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"finish_reason": "tool_calls", "message": map[string]any{"tool_calls": mapToolCalls(calls)}}}, "usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1}})
	}))
	defer srv.Close()
	res, err := llm.RunAgentLoopWithOptions(t.Context(), llm.NewClient(2*time.Second), &llm.ModelConfig{APIProtocol: "openai", BaseURL: srv.URL, APIKey: "test-only", ModelKey: "fake", MaxTokens: 128}, "", "test", tools, opts)
	var final map[string]any
	var initialBad map[string]any
	badErr := json.Unmarshal([]byte(initial["badverify"]), &initialBad)
	if err != nil || res == nil || json.Unmarshal([]byte(res.FinalText), &final) != nil || len(final) != 2 || final["native"] != false || final["accepted"] != true || submits.Load() != 1 || reads.Load() != 0 {
		t.Fatalf("loop=%#v err=%v submits=%d", res, err, submits.Load())
	}
	var trace []llm.ToolCall
	for _, step := range res.Steps {
		trace = append(trace, step.ToolCalls...)
	}
	wantTrace := []string{"read", "compute", "blocked", "badverify", "verify", "done"}
	badMsg, _ := initialBad["error"].(string)
	if len(trace) != len(wantTrace) || len(initial) != len(wantTrace)-1 || len(cached["rows"].([]map[string]any)) != 2 || strings.Contains(string(nativeModelJSON(t, cached)), "native_tables") ||
		!strings.Contains(initial["blocked"], "NATIVE_FOLLOWUP_REQUIRED") || strings.Contains(initial["verify"], "NATIVE_FOLLOWUP_REQUIRED") ||
		badErr != nil || len(initialBad) != 4 || !strings.HasPrefix(badMsg, "CITATION_MISMATCH") || initialBad["code"] != "TOOL_ERROR" ||
		initialBad["retryable"] != true || initialBad["hint"] == "" ||
		!strings.Contains(initial["verify"], `"bound_statement":"对照 10.5 与 21。"`) || !strings.Contains(initial["verify"], `"replayed":1`) {
		t.Fatalf("gates/verification=%+v", initial)
	}
	for i, call := range trace {
		if call.ID != wantTrace[i] {
			t.Fatalf("tool trace=%v", trace)
		}
	}
}

func TestNativePaginationOutOfBoundsRejected(t *testing.T) {
	for _, offset := range []int{-1, 3, 100000} {
		ev := research.NativeEvidence{Rows: 2, Columns: []string{"close"}, Handle: "n_000000000000", Table: &research.Table{Columns: []string{"close"}, Types: []string{"DOUBLE"}, Rows: [][]any{{10.5}, {21.0}}}}
		if _, err := nativePublicEvidence(ev, offset, 12); err == nil {
			t.Fatalf("bad offset %d permitted", offset)
		}
	}
	ev := research.NativeEvidence{Rows: 2, Columns: []string{"close"}, Handle: "n_000000000000", Table: &research.Table{Columns: []string{"close"}, Types: []string{"DOUBLE"}}}
	if _, err := nativePublicEvidence(ev, 2, 12); err == nil {
		t.Fatal("end-of-table offset permitted")
	}
	rows := [][]any{{0}, {1}, {2}, {3}, {4}, {5}, {6}, {7}, {8}}
	for _, tc := range []struct {
		name                        string
		count, start, offset, limit int
	}{{"read full middle", 7, 0, 1, 24}, {"read short middle", 1, 2, 2, 24}, {"read truncated", 3, 0, 0, 3}, {"run full middle", 7, 1, 1, 24}, {"run first preview trim", 6, 0, 0, 6}} {
		t.Run(tc.name, func(t *testing.T) {
			ev := research.NativeEvidence{Rows: len(rows), Columns: []string{"value"}, Handle: "n_000000000000", Table: &research.Table{Columns: []string{"value"}, Types: []string{"BIGINT"}, Rows: rows[tc.start : tc.start+tc.count]}}
			got, err := nativePublicEvidence(ev, tc.offset, tc.limit)
			preview := got["preview"].([][]any)
			if err != nil || len(preview) != tc.count || preview[0][0] != tc.start || preview[tc.count-1][0] != tc.start+tc.count-1 || got["offset"] != tc.offset || got["next_offset"] != tc.offset+tc.count ||
				got["truncated"] != (tc.offset+tc.count < len(rows)) || got["rows"] != len(rows) {
				t.Fatalf("page=%#v %v", got, err)
			}
		})
	}
}

func TestNativeResearchNoActiveSourceLeavesOriginalSlice(t *testing.T) {
	var calls atomic.Int32
	read := nativeTestRead(&calls)
	opts := llm.LoopOptions{}
	tools := []llm.RegisteredTool{read}
	unapproved := read
	unapproved.Version = "unapproved"
	unapproved.NativeSource = false
	out := withNativeResearch([]llm.RegisteredTool{unapproved}, time.Now().Add(-time.Minute), &opts)
	if len(out) != 1 || opts.Invoke != nil {
		t.Fatal("unwhitelisted source changed registration")
	}
	// Another wrapper's source handle or native output is never accepted here.
	other := llm.LoopOptions{}
	wrapped := withNativeResearch(tools, time.Now().Add(-time.Minute), &other)
	page, err := other.Invoke(t.Context(), wrapped[0], json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var pageMap struct {
		Tables []struct {
			Handle string `json:"handle"`
		} `json:"native_tables"`
	}
	if err := json.Unmarshal(nativeModelJSON(t, page), &pageMap); err != nil || len(pageMap.Tables) != 1 {
		t.Fatalf("page=%s %v", nativeModelJSON(t, page), err)
	}
	handle := pageMap.Tables[0].Handle
	reading := wrapped[2]
	// The other loop cannot read the handle; its list is empty.
	if out, err := other.Invoke(t.Context(), reading, json.RawMessage(`{"handle":"","offset":0,"limit":1}`)); err != nil || len(out.(map[string]any)["tables"].([]map[string]any)) != 1 {
		t.Fatalf("own catalog = %#v %v", out, err)
	}
	fresh := llm.LoopOptions{}
	freshRead := nativeTestRead(&calls)
	freshTools := withNativeResearch([]llm.RegisteredTool{freshRead}, time.Now().Add(-time.Minute), &fresh)
	if _, err := fresh.Invoke(t.Context(), freshTools[2], json.RawMessage(`{"handle":"`+handle+`","offset":0,"limit":1}`)); err == nil {
		t.Fatal("handle transfer between invocations succeeded")
	}
}

func mapToolCalls(tcs []llm.ToolCall) []map[string]any {
	out := []map[string]any{}
	for _, tc := range tcs {
		out = append(out, map[string]any{"id": tc.ID, "type": "function", "function": map[string]any{"name": tc.Name, "arguments": tc.Arguments}})
	}
	return out
}

// Pure source check: no table capture, service call, or calculation worker.
func TestNativeDiscoveryCatalogContract(t *testing.T) {
	if nativeDiscoveryCatalog("read_market_bars") != nil {
		t.Fatal("discovery-only metadata leaked to another tool")
	}
	entry := nativeDiscoveryCatalog("discover_sector_stocks")
	semantics, ok := entry["field_semantics"].(map[string]string)
	if !ok || len(semantics) != 8 {
		t.Fatalf("discovery field semantics = %#v", entry)
	}
	for _, field := range []string{"code", "price", "change_pct", "volume", "volume_unit", "turnover", "streak", "board_codes"} {
		if strings.TrimSpace(semantics[field]) == "" {
			t.Fatalf("missing semantics for %s", field)
		}
	}
	note := marketJSONString(entry)
	for _, term := range []string{"不是行情时点", "盘后日线", "百分比", "volume_unit", "允许缺值", "0 按缺值", "逗号分隔", "授权", "total", "offset", "筛选后", "不能证明"} {
		if !strings.Contains(note, term) {
			t.Fatalf("missing contract term %q", term)
		}
	}
}

func TestNativeSourceFlagConsistency(t *testing.T) {
	store := maintenanceTestStore(t)
	now := time.Now().Add(-time.Hour)
	day := now.In(marketTZ).Format(time.DateOnly)
	scope := llm.ToolScope{TradeDate: day, CutoffAt: now, AccountID: 1, AuthorizedCodes: []string{"600001.SH"}}
	check := func(suite string, tools []llm.RegisteredTool, wantTrue, wantFalse []string) {
		t.Helper()
		seen := map[string]bool{}
		for _, tool := range tools {
			seen[tool.Spec.Name] = tool.NativeSource
			if tool.NativeSource && !nativeSourceAllowed(tool) {
				t.Errorf("%s: tool %s has NativeSource=true but nativeSourceAllowed returned false", suite, tool.Spec.Name)
			}
		}
		for _, name := range wantTrue {
			if !seen[name] {
				t.Errorf("%s: expected %s NativeSource=true", suite, name)
			}
		}
		for _, name := range wantFalse {
			if seen[name] {
				t.Errorf("%s: expected %s NativeSource=false", suite, name)
			}
		}
	}
	check("DomainTools", llm.DomainTools(store, scope),
		[]string{"read_index_daily_bars", "read_market_breadth", "read_market_funds", "read_financials", "read_valuation", "read_sector_boards"},
		[]string{"get_market_bars", "read_postclose_messages", "read_portfolio_positions"},
	)
	wx := &WatchExecutors{store: store}
	check("watchTools", wx.watchTools(day, "600001.SH", now, []string{"market", "financial", "valuation", "board", "get_news"}),
		[]string{"read_instrument_bars", "read_watch_intraday", "read_watch_valuation", "read_watch_financials", "read_watch_industry", "read_watch_panel", "query_disclosures", "query_commodity"},
		[]string{"query_research_news"},
	)
	check("sectorReadTools", sectorReadTools(store, sectorRun{Day: day, Anchor: now, Cutoff: now}, nil),
		[]string{"read_sector_boards", "read_board_members"}, nil,
	)
	check("researchSourceTools", researchSourceTools(store, day, now, now, []string{"financial", "market"}, func(string) bool { return true }),
		[]string{"query_disclosures", "query_commodity"}, nil,
	)
	run := sectorRun{Day: day, Anchor: now, Cutoff: now, sectorFrozen: sectorFrozen{Daily: &sectorSnapshot{Stocks: map[string]sectorStock{"600001.SH": {Ref: "market_bar:600001.SH:" + day}}}}}
	if fin, ok := sectorFinanceTool(store, run, sectorIdentity{Tools: []string{"financial", "valuation"}}, map[string]bool{}); !ok || !nativeSourceAllowed(fin) {
		t.Fatalf("expected sector query_fundamentals native-allowed, ok=%v", ok)
	}
	facts := marketFacts{TradeDate: day, AsOf: now, Cutoff: now, Indices: []marketBar{{Code: "000001.SH", Freq: "day", Date: day, Close: 3000, At: now, Ref: "r1"}}}
	check("marketNativeTables", marketNativeTables(facts), []string{"query_market"}, nil)
	if exp := llm.ExperienceSearchTool(store); exp.NativeSource {
		t.Fatal("ExperienceSearchTool must not be NativeSource")
	}
}

func TestNativePromptAndToolNamesConsistent(t *testing.T) {
	tools := nativeTools(&nativeState{})
	for _, tool := range tools {
		if !strings.Contains(nativeResearchPrompt, tool.Spec.Name) {
			t.Fatalf("nativeResearchPrompt missing registered tool %q", tool.Spec.Name)
		}
	}
	raw, err := os.ReadFile("market_analysis.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "query_native_table") {
		t.Fatal("market_analysis.go still references retired tool name query_native_table")
	}
}

func TestDiscardResearchPreservesUnrelatedProofs(t *testing.T) {
	if !research.IsolatedComputeAvailable() {
		t.Skip("isolated compute unavailable")
	}
	at := time.Now().Add(-time.Minute)
	read := nativeTestRead(new(atomic.Int32))
	opts := llm.LoopOptions{}
	tools := withNativeResearch([]llm.RegisteredTool{read}, at, &opts)
	out, err := opts.Invoke(t.Context(), read, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Tables []struct {
			Handle string `json:"handle"`
		} `json:"native_tables"`
	}
	if err := json.Unmarshal(nativeModelJSON(t, out), &envelope); err != nil || len(envelope.Tables) != 1 {
		t.Fatalf("envelope=%s err=%v", out, err)
	}
	src := envelope.Tables[0].Handle
	analyze := nativeTestTool(tools, "analyze_native")
	verify := nativeTestTool(tools, "verify_research")
	discard := nativeTestTool(tools, "discard_research")

	resA, err := opts.Invoke(t.Context(), analyze, mustNativeJSON(map[string]any{
		"inputs": []any{map[string]any{"name": "bars", "handle": src}}, "sql": "SELECT min(close) AS v FROM bars", "purpose": "A",
	}))
	if err != nil {
		t.Fatal(err)
	}
	hA := resA.(map[string]any)["handle"].(string)
	resB, err := opts.Invoke(t.Context(), analyze, mustNativeJSON(map[string]any{
		"inputs": []any{map[string]any{"name": "bars", "handle": src}}, "sql": "SELECT max(close) AS v FROM bars", "purpose": "B",
	}))
	if err != nil {
		t.Fatal(err)
	}
	hB := resB.(map[string]any)["handle"].(string)

	if _, err := opts.Invoke(t.Context(), verify, mustNativeJSON(map[string]any{
		"statement": "最低 {{1}}", "evidence": []any{map[string]any{"handle": hA, "row": 0, "col": "v", "value": "10.5"}},
	})); err != nil {
		t.Fatal(err)
	}
	// Discard B without touching A's verified proof.
	if _, err := opts.Invoke(t.Context(), discard, mustNativeJSON(map[string]any{"handle": hB, "reason": "unused"})); err != nil {
		t.Fatal(err)
	}
	submit := llm.RegisteredTool{Version: "v1", Kind: llm.ToolKindSubmit, Spec: llm.ToolSpec{Name: "submit_test"}, Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
		return "ok", nil
	}}
	// Confirm A's proof survived discarding B by checking verify's statement survives in nativeState via a fresh dependent check.
	resC, err := opts.Invoke(t.Context(), analyze, mustNativeJSON(map[string]any{
		"inputs": []any{map[string]any{"name": "a", "handle": hA}}, "sql": "SELECT v AS v2 FROM a", "purpose": "C",
	}))
	if err != nil {
		t.Fatal(err)
	}
	_ = submit
	hC := resC.(map[string]any)["handle"].(string)
	if _, err := opts.Invoke(t.Context(), verify, mustNativeJSON(map[string]any{
		"statement": "复用 {{1}}", "evidence": []any{map[string]any{"handle": hC, "row": 0, "col": "v2", "value": "10.5"}},
	})); err != nil {
		t.Fatal(err)
	}
	// Direct unit check on nativeState.proofs retention: discard hC keeps hA's proof, discard hA drops hA's proof.
	sess, err := research.NewNativeSession(research.Scope{At: at})
	if err != nil {
		t.Fatal(err)
	}
	inH, err := sess.AcceptJSON(t.Context(), "bars", json.RawMessage(`{"rows":[{"v":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	outA, err := sess.Run(t.Context(), research.NativeQuery{Inputs: []research.NativeInput{{Name: "bars", Handle: inH[0]}}, SQL: "SELECT v FROM bars", Purpose: "A"})
	if err != nil {
		t.Fatal(err)
	}
	outB, err := sess.Run(t.Context(), research.NativeQuery{Inputs: []research.NativeInput{{Name: "bars", Handle: inH[0]}}, SQL: "SELECT v+1 AS v FROM bars", Purpose: "B"})
	if err != nil {
		t.Fatal(err)
	}
	st := &nativeState{
		session: sess,
		outputs: map[string]nativeOutputRef{outA.Handle: {purpose: "A"}, outB.Handle: {purpose: "B"}},
		proofs:  map[string][]research.VerifiedReference{"stmtA": {{Handle: outA.Handle}}, "stmtB": {{Handle: outB.Handle}}},
		discard: map[string]bool{},
	}
	if err := st.discardOutput(t.Context(), outB.Handle); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.proofs["stmtA"]; !ok {
		t.Fatal("discarding B unexpectedly cleared unrelated proof A")
	}
	if _, ok := st.proofs["stmtB"]; ok {
		t.Fatal("discarding B kept proof B")
	}
	if err := st.protect(t.Context()); err != nil {
		t.Fatalf("protect should pass when A remains verified and B is discarded: %v", err)
	}
}

func TestNativeResearchDisabledWhenIsolationUnavailable(t *testing.T) {
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "1")
	read := nativeTestRead(new(atomic.Int32))
	read.FrozenProjection = true
	opts := llm.LoopOptions{}
	if got := withNativeResearch([]llm.RegisteredTool{read}, time.Now().Add(-time.Minute), &opts); len(got) != 1 || opts.Invoke != nil {
		t.Fatalf("expected native tools skipped when disabled, got len=%d invoke=%v", len(got), opts.Invoke != nil)
	}
	pOpts := llm.LoopOptions{}
	tools, compute := plannedResearch(nil, []llm.RegisteredTool{read}, time.Now().Add(-time.Minute), &pOpts)
	if compute || len(tools) != 1 || len(pOpts.PlanResearchTools) != 1 {
		t.Fatalf("expected plannedResearch compute=false when disabled, compute=%v tools=%d plan=%v", compute, len(tools), pOpts.PlanResearchTools)
	}
}

func TestCaptureModelExplicitGapOnOversizeOrBudget(t *testing.T) {
	if !research.IsolatedComputeAvailable() {
		t.Skip("isolated compute unavailable")
	}
	at := time.Now().Add(-time.Minute)
	huge := map[string]any{"rows": []map[string]any{{"note": strings.Repeat("x", 260<<10)}}}
	read := llm.RegisteredTool{Version: "v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_financials"}, Handler: func(context.Context, json.RawMessage) (any, error) {
		return huge, nil
	}}
	opts := llm.LoopOptions{}
	_ = withNativeResearch([]llm.RegisteredTool{read}, at, &opts)
	out, err := opts.Invoke(t.Context(), read, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, mutated := huge["native_capture_gap"]; mutated {
		t.Fatal("source map mutated")
	}
	if !strings.Contains(string(nativeModelJSON(t, out)), "native_capture_gap") {
		t.Fatalf("expected native_capture_gap on oversize payload, got %s", string(nativeModelJSON(t, out))[:min(200, len(nativeModelJSON(t, out)))])
	}
}
