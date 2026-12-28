package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
)

func TestEntryModelReadOnly(t *testing.T) {
	ctx, s := t.Context(), maintenanceTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		for _, want := range []string{"利润修复", "产品提价", "submit_entry_review", "缺截止前可核消息", "swing_context", "target_use"} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, bad := range []string{"过期逻辑", "非公开字段", "未授权压力", "web_search", "read_financials"} {
			if strings.Contains(body, bad) {
				t.Errorf("unexpected %s", bad)
			}
		}
		args := `{"decision":"wait","score":60,"reason":"提价传导待核","risk":"销量下降","summary":"观察放量","trend":"量能不足","news":"待核","stop_basis":"无","target_use":"无"}`
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"submit_entry_review","arguments":%q}}]}}],"usage":{"prompt_tokens":80,"completion_tokens":20,"total_tokens":100}}`, args)
	}))
	defer srv.Close()
	for _, q := range []string{
		`INSERT INTO job_run(id,status,attempt_count) VALUES(913,'running',1)`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + srv.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-review',1)`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	const code, day = "600001.SH", "2026-12-22"
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	target := manualTarget{Code: code, ID: code, AgentID: 1, VersionID: 1, ModelID: 72, Tools: []string{"market"}, Facts: map[string]any{"private": "非公开字段", "sources": []map[string]any{{"eligible": true, "reason": "利润修复"}, {"eligible": true, "reason": "产品提价"}, {"eligible": false, "reason": "过期逻辑"}}}}
	stock := manualStock{Code: code, Price: 10, AsOf: at, Facts: manualStockFacts{Phase: "postclose", Price: &marketBar{Code: code, Date: day, At: at, Close: 10, Freq: "day"}, Resistance: 12, Basis: "前高", Evidence: "未授权压力"}}
	out, err := entryModel(ctx, s, 913, day, "postclose", at.Add(time.Hour), target, stock)
	if err != nil || out["decision"] != "wait" || out["target"] != nil {
		t.Fatal(out, err)
	}
	var calls, writes int
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM task_submission WHERE run_id=913) FROM agent_run_metric WHERE model_id=72 AND status='complete' AND run_key LIKE 'job_run:913:600001.SH:turn:%:1'`).Scan(&calls, &writes)
	if err != nil || calls != 1 || writes != 0 {
		t.Fatal(calls, writes, err)
	}
}

func TestEntryModelNativeResearch(t *testing.T) {
	for _, discard := range []bool{true, false} {
		t.Run(map[bool]string{true: "discard", false: "verify"}[discard], func(t *testing.T) {
			ctx := t.Context()
			at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
			used := map[int]string{1: "read_entry_research", 2: "analyze_native", 3: "submit_entry_review", 4: map[bool]string{true: "discard_research", false: "verify_research"}[discard], 5: "submit_entry_review"}
			var source, computed string
			var resolved map[string]any
			_, _, _, calls, s := equityNativeFixture(t, func(call int, tools []string, messages []map[string]any, req map[string]any) (string, string) {
				t.Helper()
				if call > 5 || len(tools) != 6 || strings.Contains(fmt.Sprint(req), "非公开字段") {
					t.Errorf("call %d has unexpected tools or private metadata: %v", call, tools)
					return "", ""
				}
				last := map[string]any{}
				for i := len(messages) - 1; i >= 0; i-- {
					if messages[i]["role"] == "tool" {
						last = messages[i]
						break
					}
				}
				var out map[string]any
				if len(last) > 0 {
					_ = json.Unmarshal([]byte(fmt.Sprint(last["content"])), &out)
				}
				if len(messages) < 2 || !slices.Contains(tools, "submit_entry_review") || !slices.Contains(tools, "read_native_result") || !slices.Contains(tools, "analyze_native") || !slices.Contains(tools, "verify_research") || !slices.Contains(tools, "discard_research") || !slices.Contains(tools, "read_entry_research") {
					t.Errorf("call %d lacks expected tools/history", call)
				}
				name := used[call]
				switch call {
				case 1:
					return name, marketJSONString(map[string]any{"kind": map[bool]string{true: "bars", false: "indicators"}[discard]})
				case 2:
					tables, _ := out["native_tables"].([]any)
					if len(tables) != 1 {
						t.Errorf("missing source table: %v", out)
					}
					table, _ := tables[0].(map[string]any)
					source, _ = table["handle"].(string)
					want := map[bool]float64{true: 2, false: 1}[discard]
					if source == "" || fmt.Sprint(out["rows"]) == "" || out["total_rows"] != want {
						t.Errorf("missing source data: %v", out)
					}
					if discard {
						return name, marketJSONString(map[string]any{"inputs": []any{map[string]any{"name": "bars", "handle": source}}, "sql": "SELECT close FROM bars", "purpose": "核对冻结日线"})
					}
					return name, marketJSONString(map[string]any{"inputs": []any{map[string]any{"name": "bars", "handle": source}}, "sql": "SELECT ma20 FROM bars", "purpose": "复核冻结均线"})
				case 3:
					computed, _ = out["handle"].(string)
					if computed == "" || out["rows"] != map[bool]float64{true: 2, false: 1}[discard] || out["truncated"] != false {
						t.Errorf("compute receipt missing: %v", out)
					}
					return name, `{"decision":"wait","score":60,"reason":"提价传导待核","risk":"销量下降","summary":"观察放量","trend":"量能不足","news":"待核","stop_basis":"无","target_use":"无"}`
				case 4:
					if !strings.Contains(fmt.Sprint(out["error"]), "NATIVE_FOLLOWUP_REQUIRED") {
						t.Errorf("premature submit not rejected: %v", out)
					}
					if discard {
						return name, marketJSONString(map[string]any{"handle": computed, "reason": "不用计算结果"})
					}
					return name, marketJSONString(map[string]any{"statement": "冻结均线值为 {{1}}", "evidence": []any{map[string]any{"handle": computed, "row": 0, "col": "ma20", "value": "10.6"}}})
				case 5:
					resolved = out
					if discard && out["status"] != "discarded_for_submission" {
						t.Errorf("discard did not succeed: %v", out)
					}
					if !discard && (out["error"] != nil || out["replayed"] != float64(1) || !strings.Contains(fmt.Sprint(out["bound_statement"]), "10.6")) {
						t.Errorf("verification did not succeed: %v", out)
					}
				}
				return name, `{"decision":"wait","score":60,"reason":"均线核对","risk":"销量下降","summary":"观察放量","trend":"量能不足","news":"待核","stop_basis":"无","target_use":"无"}`
			})
			const code = "600001.SH"
			high, low, volume := 11.2, 9.9, 17800000.0
			available := at.Add(-time.Minute)
			previous := manualBar{marketBar: marketBar{Code: code, Name: "测试公司", Date: "2026-12-21", Freq: "day", At: at.Add(-24 * time.Hour), Open: &high, High: &high, Low: &low, Close: 10.6, AvailableAt: &available}, Adjustment: "raw", Source: "hithink", Volume: &volume, VolumeUnit: "股", RawClose: &low}
			prior := 10.6
			f := manualStockFacts{Phase: "postclose", Price: &marketBar{Code: code, Name: "测试公司", Date: "2026-12-22", Freq: "day", At: at, High: &high, Low: &low, Close: 10}, History: []manualBar{previous}, Indicators: &indicators.IndicatorPoint{MA20: &prior}, Volume: &volume, VolumeUnit: "股"}
			target := manualTarget{Code: code, ID: code, AgentID: 1, VersionID: 1, ModelID: 72, Tools: []string{"market", "indicator"}, Facts: map[string]any{"private": "非公开字段", "sources": []map[string]any{{"eligible": true, "reason": "利润修复"}}}}
			out, err := entryModel(ctx, s, 913, "2026-12-22", f.Phase, at.Add(time.Hour), target, manualStock{Code: code, Price: 10, AsOf: at, Facts: f})
			if err != nil || out["decision"] != "wait" || calls.Load() != 5 || len(resolved) == 0 {
				t.Fatalf("discard=%v out=%v calls=%d err=%v", discard, out, calls.Load(), err)
			}
			var writes int
			if err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM task_submission WHERE run_id=913`).Scan(&writes); err != nil || writes != 0 {
				t.Fatal("unexpected business submission:", writes, err)
			}
		})
	}
}
func TestEntryResearchFrozenAccess(t *testing.T) {
	ctx, check := t.Context(), t
	const code, day = "600001.SH", "2026-12-22"
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	cutoff := at.Add(time.Hour)
	price := 12.34
	indicatorPoint := &indicators.IndicatorPoint{MA5: &price}
	f := manualStockFacts{Phase: "postclose", Price: &marketBar{Code: code, Date: day, Freq: "day", At: at, Open: &price, Close: price, Name: "测试授权公司"}, Indicators: indicatorPoint}
	for i := range 110 {
		bar := manualBar{marketBar: marketBar{Code: code, Date: fmt.Sprintf("2026-%02d-%02d", i/28+1, i%28+1), Freq: "day", At: at, Open: &price, Close: price}, Adjustment: "forward", Source: "hithink"}
		f.History = append(f.History, bar)
	}
	target := manualTarget{Code: code, Tools: []string{"market"}, Facts: map[string]any{"private": "非公开字段"}}
	stock := manualStock{Code: code, Price: price, AsOf: at, Facts: f}
	tool := entryResearchTool(day, f.Phase, cutoff, target, stock, f)
	if tool.Version != "entry-research.v1" || tool.Kind != llm.ToolKindEvidence || !tool.FrozenProjection {
		t.Fatalf("wrong bridge boundary: %#v", tool)
	}
	responseTable := func(t *testing.T, got any, err error) map[string]any {
		t.Helper()
		if err != nil {
			return nil
		}
		r, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("not JSON table: %#v", got)
		}
		encoded, _ := json.Marshal(r)
		if len(encoded) > 255<<10 {
			t.Fatalf("oversize browser response: %d", len(encoded))
		}
		if strings.Contains(string(encoded), "非公开字段") || strings.Contains(string(encoded), "测试授权公司") {
			t.Fatalf("raw metadata leak: %s", encoded)
		}
		return r
	}
	call := func(tool llm.RegisteredTool, input string) (map[string]any, error) {
		check.Helper()
		got, err := tool.Handler(ctx, json.RawMessage(input))
		if err != nil {
			return nil, err
		}
		return responseTable(check, got, err), nil
	}
	r, err := call(tool, `{"kind":"bars"}`)
	rows, _ := r["rows"].([]map[string]any)
	if err != nil || len(rows) != 111 || rows[1]["close"] != price || rows[1]["adjustment"] != "forward" || r["total_rows"] != 111 || r["truncated"] != false || rows[0]["date"] != day {
		t.Fatalf("frozen bars missing: n=%d (%T) total=%v truncated=%v err=%v", len(rows), r["rows"], r["total_rows"], r["truncated"], err)
	}
	r, err = call(tool, `{"kind":"indicators"}`)
	if err != nil || len(r["rows"].([]map[string]any)) != 0 {
		t.Fatalf("ungranted indicators available: %#v %v", r, err)
	}
	target.Tools = append(target.Tools, "indicator")
	tool = entryResearchTool(day, f.Phase, cutoff, target, stock, f)
	r, err = call(tool, `{"kind":"indicators"}`)
	if err != nil || len(r["rows"].([]map[string]any)) != 1 {
		t.Fatalf("authorized indicators missing: %#v %v", r, err)
	}
	for _, bad := range []string{`{"kind":"bars","code":"600002.SH"}`, `{"kind":"news"}`, `{"kind":"bars","sql":"select secret"}`, `null`} {
		if _, err := call(tool, bad); err == nil {
			t.Fatalf("invalid read accepted: %s", bad)
		}
	}
	target.Code, f.Temporary = "600003.SH", nil
	r, err = call(tool, `{"kind":"bars"}`)
	if err != nil || len(r["rows"].([]map[string]any)) != 111 || r["rows"].([]map[string]any)[0]["code"] != code {
		t.Fatalf("original tool must stay frozen to original stock: rows=%v err=%v", r["rows"], err)
	}
	if _, err := call(entryResearchTool(day, f.Phase, cutoff, target, stock, f), `{"kind":"bars","code":"600003.SH"}`); err == nil {
		t.Fatal("rebuilt tool accepted mismatched stock")
	}
	target.Code = code
	for label, stock := range map[string]manualStock{"cross stock": {Code: "600002.SH", Price: price, AsOf: at, Facts: f}, "future quote": {Code: code, Price: price, AsOf: cutoff.Add(time.Nanosecond), Facts: f}} {
		if _, err := call(entryResearchTool(day, f.Phase, cutoff, target, stock, f), `{"kind":"bars"}`); err == nil {
			t.Fatal(label)
		}
	}
	f.Phase, f.Price.Date, f.Price.At = "intraday", "2026-12-23", time.Date(2026, 12, 23, 14, 0, 0, 0, marketTZ)
	f.Price.Freq = "quote"
	cutoff = f.Price.At.Add(5 * time.Second)
	stock.AsOf = f.Price.At
	target.Tools = []string{"market"}
	f.Indicators, f.Temporary = nil, indicatorPoint
	stock.Facts = f
	for _, kind := range []string{"indicators", "bars"} {
		r, err = call(entryResearchTool(f.Price.Date, "intraday", cutoff, target, stock, f), `{"kind":"`+kind+`"}`)
		rows, ok := r["rows"].([]map[string]any)
		wantRows := len(f.History) + 1 + len(f.Intervals)
		if kind == "indicators" {
			wantRows = 0
		}
		if err != nil || !ok || r["rows"] == nil || len(rows) != wantRows {
			t.Fatalf("fresh intraday %s with ungranted indicators: %#v err=%v", kind, r, err)
		}
		if kind == "indicators" && (r["total_rows"] != 0 || r["as_of"] != f.Price.At.UTC().Format(time.RFC3339Nano) || r["available_at"] != cutoff.UTC().Format(time.RFC3339Nano)) {
			t.Fatalf("ungranted indicators must return an empty dated table: %#v", r)
		}
	}
	target.Tools = append(target.Tools, "indicator")
	r, err = call(entryResearchTool(f.Price.Date, "intraday", cutoff, target, stock, f), `{"kind":"indicators"}`)
	if rows := r["rows"].([]map[string]any); err != nil || len(rows) != 1 || rows[0]["label"] != "provisional" {
		t.Fatalf("authorized provisional indicators: %#v err=%v", r, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := entryResearchTool(f.Price.Date, "intraday", cutoff, target, stock, f).Handler(canceled, json.RawMessage(`{"kind":"bars"}`)); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestEntryResearchBoundedRows(t *testing.T) {
	responseTable := func(t *testing.T, got any, err error) map[string]any {
		t.Helper()
		if err != nil {
			return map[string]any{}
		}
		r, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("not response rows: %#v", got)
		}
		return r
	}
	day, code := "2026-12-22", "600001.SH"
	at := time.Date(2026, 12, 22, 14, 0, 0, 0, marketTZ)
	cutoff := at.Add(5 * time.Second)
	price := 12.34
	available := at.Add(time.Second)
	f := manualStockFacts{Phase: "intraday", Price: &marketBar{Code: code, Date: day, At: at, Freq: "quote", Close: price, Name: "隐藏别名"}, Indicators: &indicators.IndicatorPoint{MA20: &price}, Temporary: &indicators.IndicatorPoint{MA5: &price}}
	for i := range 2 {
		source := fmt.Sprintf("hithink-cache-%03d", i)
		b := manualBar{marketBar: marketBar{Code: code, Date: fmt.Sprint("2026-12-", 21-i), Name: "无关公司名", At: at.Add(-time.Duration(i+1) * 24 * time.Hour), Freq: "day", Open: &price, Close: price, AvailableAt: &available}, Adjustment: "forward", Source: source}
		if i == 1 {
			b.Source = strings.Repeat("x", 140000)
		}
		f.History = append(f.History, b)
	}
	tool := entryResearchTool(day, f.Phase, cutoff, manualTarget{Code: code, Tools: []string{"market", "indicator"}}, manualStock{Code: code, AsOf: at, Price: price, Facts: f}, f)
	var got any
	var err error
	got, err = tool.Handler(t.Context(), json.RawMessage(`{"kind":"bars"}`))
	r := responseTable(t, got, err)
	payload := got.(map[string]any)
	encoded, _ := json.Marshal(payload)
	rows := payload["rows"].([]map[string]any)
	total, _ := payload["total_rows"].(int)
	truncated, _ := payload["truncated"].(bool)
	if len(encoded) > 128<<10 || total != 3 || !truncated || len(rows) != 2 || !bytes.Contains(encoded, []byte(`"source":"hithink-cache-000"`)) || bytes.Contains(encoded, []byte("xxxxxxxxxx")) {
		t.Fatalf("oversize source must drop the oldest rows and preserve the newest after projection: size=%d n=%d total=%d truncated=%v err=%v", len(encoded), len(rows), total, truncated, err)
	}
	gotAvailable, parseErr := time.Parse(time.RFC3339Nano, fmt.Sprint(rows[1]["available_at"]))
	if r["available_at"] != cutoff.UTC().Format(time.RFC3339Nano) || r["as_of"] != at.UTC().Format(time.RFC3339Nano) || rows[0]["freq"] != "quote" || rows[0]["code"] != code || rows[0]["date"] != day || !rows[0]["bar_time"].(time.Time).Equal(at) || rows[1]["date"] != "2026-12-21" || !rows[1]["bar_time"].(time.Time).Equal(at.Add(-24*time.Hour)) || parseErr != nil || !gotAvailable.Equal(available) {
		t.Fatalf("intraday projection changed dates or supplied rows: %#v", r)
	}
	if bytes.Contains(encoded, []byte("隐藏别名")) || bytes.Contains(encoded, []byte("无关公司名")) {
		t.Fatal("raw names leaked into projected bars")
	}
	got, err = tool.Handler(t.Context(), json.RawMessage(`{"kind":"indicators"}`))
	if err != nil {
		t.Fatal("intraday indicators: ", err)
	}
	r = got.(map[string]any)
	rows = r["rows"].([]map[string]any)
	if len(rows) != 2 || rows[0]["label"] != "completed_day" || rows[1]["label"] != "provisional" || r["available_at"] != cutoff.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("intraday must retain both dated snapshots: %#v", r)
	}
}

func TestEntryModelEvidence(t *testing.T) {
	const day, code = "2026-12-22", "600001.SH"
	at := time.Date(2026, 12, 22, 14, 0, 0, 0, marketTZ)
	p := marketBar{Code: code, Date: day, At: at, Close: 10, Freq: "quote"}
	f := manualStockFacts{Phase: "intraday", Price: &p, Resistance: 12, Basis: "前高", Evidence: "已核前高", Industries: []marketBar{{Code: "industry"}}}
	target := manualTarget{Code: code, Tools: []string{"market"}}
	read := func(cutoff time.Time) (manualStockFacts, error) {
		return entryStockFacts(day, f.Phase, cutoff, target, manualStock{Code: code, Price: 10, AsOf: p.At, Facts: f})
	}
	if got, err := read(at); err != nil || got.Resistance != 0 || got.Industries != nil {
		t.Fatalf("ungranted facts: %+v %v", got, err)
	}
	target.Tools = []string{"market", "indicator"}
	if got, err := read(at); err != nil || got.Resistance != 12 {
		t.Fatalf("missing target: %+v %v", got, err)
	}
	for _, basis := range []string{"均线", "震荡高点", ""} {
		f.Basis = basis
		if got, err := read(at); err != nil || got.Resistance != 0 || got.Evidence != "" {
			t.Fatalf("weak target: %+v %v", got, err)
		}
	}
	for _, cutoff := range []time.Time{at.Add(-time.Second), at.Add(3 * time.Minute), at.Add(time.Hour)} {
		if _, err := read(cutoff); err == nil {
			t.Fatalf("accepted wrong cutoff %s", cutoff)
		}
	}
	p.Freq, f.Phase, p.At = "day", "postclose", at.Add(time.Hour)
	if _, err := read(p.At.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	p.Code = "600002.SH"
	if _, err := read(p.At); err == nil {
		t.Fatal("cross-stock quote accepted")
	}
}

func entrySwingFixture(price, low, pressure float64) manualStockFacts {
	f := manualStockFacts{Phase: "postclose", Resistance: pressure, Basis: "前高", Evidence: "已核前高"}
	for i, l := range []float64{price - 0.01, price - 0.01, low, price - 0.01, price - 0.01} {
		high := price + 0.2
		if i == 1 {
			high = price + 1
		}
		f.History = append(f.History, manualBar{marketBar: marketBar{Freq: "day", Date: fmt.Sprintf("2026-12-%d", 18-i), High: &high, Low: &l, Close: price}})
	}
	f.Price = &f.History[0].marketBar
	return f
}

func TestEntryModelResult(t *testing.T) {
	f := entrySwingFixture(10, 9, 12)
	const pivot = "2026-12-16确认回踩低点"
	const valid = `{"decision":"wait","score":70,"reason":"利润有望恢复","news":"订单增长","trend":"缩量回调","risk":"需求不足","summary":"等待放量验证","stop_basis":"2026-12-16确认回踩低点","target_use":"波段目标"}`
	check := func(s string) (map[string]any, error) { return entryResult([]byte(s), f, entrySwingFacts(f), false) }
	out, err := check(valid)
	if err != nil || out["score"] != 70 || out["stop"] != 9.0 || out["target"] != 12.0 || out["rr"] != 2.0 || !strings.HasPrefix(out["summary"].(string), "盘后观察，非当前买点") || !strings.Contains(out["reason"].(string), entryNewsGap) || strings.Contains(out["reason"].(string), "订单增长") {
		t.Fatalf("%+v %v", out, err)
	}
	for _, pair := range [][2]string{{"wait", "consider"}, {"70", "101"}, {"70", "0"}, {"70", "null"}, {"wait", "blocked"}, {pivot, "当日低点"}, {pivot, "前收"}, {pivot, "开盘价"}, {pivot, "均线"}, {"等待放量验证", "现在就买"}, {"缩量回调", "目标为九十九元"}, {"缩量回调", "突破99"}, {`"score":70`, `"score":70,"target":15`}, {`"score":70`, `"score":70,"rr":3`}} {
		if _, err := check(strings.Replace(valid, pair[0], pair[1], 1)); err == nil {
			t.Fatalf("accepted %s", pair[1])
		}
	}
	if out, err = check(strings.Replace(valid, pivot, "无", 1)); err != nil || out["rr"] != nil || out["stop"] != nil {
		t.Fatalf("missing stop: %+v %v", out, err)
	}
	noTarget := strings.Replace(valid, "波段目标", "无", 1)
	if out, err = check(noTarget); err != nil || out["target"] != nil || out["reference_pressure"] != 12.0 || out["rr"] != nil {
		t.Fatalf("declined target: %+v %v", out, err)
	}
	f = entrySwingFixture(6.16, 6.14, 6.59)
	if len(entrySwingFacts(f).stops) != 1 {
		t.Fatal("two-cent noise became a stop")
	}
	if _, err = check(valid); err == nil {
		t.Fatal("inflated RR accepted")
	}
	f = entrySwingFixture(32.96, 31, 68.18)
	if _, err = check(valid); err == nil {
		t.Fatal("distant high became a target")
	}
	if out, err = check(noTarget); err != nil || out["reference_pressure"] != 68.18 || out["reference_basis"] != "前高：已核前高" || out["target"] != nil || out["rr"] != nil || !strings.Contains(out["rr_note"].(string), "超出近期反弹空间") {
		t.Fatalf("distant pressure: %+v %v", out, err)
	}
	f.Resistance, f.Phase = 0, "intraday"
	noPlan := strings.Replace(noTarget, pivot, "无", 1)
	if out, err = check(strings.Replace(noPlan, "wait", "consider", 1)); err != nil || out["rr"] != nil || out["target"] != nil || out["decision"] != "consider" {
		t.Fatalf("missing target: %+v %v", out, err)
	}
	if out, err = check(strings.NewReplacer("wait", "blocked", "70", "null").Replace(noPlan)); err != nil || out["score"] != nil || out["decision"] != "blocked" {
		t.Fatalf("blocked: %+v %v", out, err)
	}
}
