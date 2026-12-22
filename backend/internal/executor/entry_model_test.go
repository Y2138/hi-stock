package executor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	if out, err = check(strings.NewReplacer("wait", "blocked", "70", "null").Replace(noPlan)); err != nil || out["score"] != nil {
		t.Fatalf("blocked: %+v %v", out, err)
	}
}
