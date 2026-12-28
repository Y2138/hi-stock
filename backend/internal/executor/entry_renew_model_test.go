package executor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/indicators"
)

const renewSubmission = `{"entry_id":"8","code":"600001.SH","day":"2026-12-22","next":"2026-12-23","close":10,"decision":"ready","anchor":"最高价","focus":"回款改善能否延续","intraday":"观察缩量回踩后的承接","check":"年报核实应收周转","cancel":"若应收恶化则暂停","reason":"缩量回落，需放量确认趋势，回款改善仍须经营现金流印证。","gaps":[]}`

func TestEntryRenewModelSingleSource(t *testing.T) {
	ctx, s := t.Context(), maintenanceTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{"负责人提示", "现金转化", "回款改善", "旧条件过期", "核实现金流", "completed_days", "net_profit", "submit_entry_renew"} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, bad := range []string{"不应出现", "600002.SH", "web_search", "read_financials"} {
			if strings.Contains(string(body), bad) {
				t.Errorf("unexpected %s", bad)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"submit_entry_renew","arguments":%q}}]}}],"usage":{"prompt_tokens":80,"completion_tokens":20,"total_tokens":100}}`, renewSubmission)
	}))
	defer srv.Close()
	for _, q := range []string{
		`INSERT INTO job_run(id,status,attempt_count) VALUES(915,'running',1)`,
		`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES(71,'fixture','openai-completions','` + srv.URL + `','fixture-only',1)`,
		`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES(72,71,'fixture-renew',1)`,
	} {
		if _, err := s.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	const code, day, next = "600001.SH", "2026-12-22", "2026-12-23"
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, marketTZ)
	target := manualTarget{ID: "8", Code: code, AgentID: 1, VersionID: 1, ModelID: 72, Tools: []string{"market", "financial"}, Prompt: "负责人提示", Facts: map[string]any{"entry_id": int64(8), "preset": "价值二-企业质量派", "instrument_code": code, "entry_evidence": "回款改善", "review_reason": "旧条件过期", "review_next_check": "核实现金流", "private": "不应出现"}}
	target.Tools = []string{"market", "financial", "indicator"}
	target.Finance = map[string]any{"financial": map[string]any{"rows": []map[string]any{{"code": code, "available_at": at, "net_profit": 100}, {"code": "600002.SH", "available_at": at, "ref": "不应出现"}, {"code": code, "available_at": at.Add(time.Hour), "ref": "不应出现"}}}}
	high, low, volume := 10.4, 9.8, 12345678.0
	f := manualStockFacts{Price: &marketBar{Code: code, Date: day, Freq: "day", At: at, Close: 10, High: &high, Low: &low}, Phase: "postclose", Volume: &volume, VolumeUnit: "股", Indicators: &indicators.IndicatorPoint{MA60: &high}}
	st := manualStock{Code: code, Price: 10, AsOf: at, Facts: f}
	out, err := entryRenewModel(ctx, s, 915, day, next, at, target, st)
	if err != nil || !strings.Contains(out["condition"].(string), "最高价 10.4 元") || out["focus"] != "回款改善能否延续" || out["gaps"].([]string) == nil {
		t.Fatal(out, err)
	}
	var calls int
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM agent_run_metric WHERE model_id=72 AND status='complete' AND run_key LIKE 'job_run:915:renew:8:turn:%:1'`).Scan(&calls); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	out, err = entryRenewModel(ctx, nil, 915, day, next, at, target, manualStock{})
	if err != nil || out["decision"] != "verify" || out["condition"] != "" || len(out["gaps"].([]string)) == 0 {
		t.Fatal(out, err)
	}
	if _, err := entryRenewModel(ctx, nil, 915, day, day, at, target, st); err == nil {
		t.Fatal("accepted expired plan")
	}
	for _, pair := range [][2]string{{`"8"`, `"9"`}, {code, "600002.SH"}, {day, "2026-12-21"}, {next, day}, {`"close":10`, `"close":11`}, {"ready", "verify"}, {"最高价", "目标价"}, {"回款改善能否延续", ""}, {"缩量回落", "立即买入"}, {"缩量回落", "跌破即证伪"}, {"缩量回落", "上看13元"}, {"缩量回落", "昨日已触发"}, {`[]`, `null`}} {
		if _, err := entryRenewResult([]byte(strings.Replace(renewSubmission, pair[0], pair[1], 1)), target, next, f); err == nil {
			t.Fatal("accepted", pair)
		}
	}
	verify := strings.NewReplacer("ready", "verify", "最高价", "无", "[]", `["缺经营证据"]`).Replace(renewSubmission)
	zone := strings.Replace(renewSubmission, `"gaps"`, `"setup":"pullback","zone_from":"最低价","zone_to":"收盘价","gaps"`, 1)
	if got, err := entryRenewResult([]byte(zone), target, next, f); err != nil || got["price_zone"] != "9.8-10" {
		t.Fatal(got, err)
	}
	if _, err := entryRenewResult([]byte(strings.Replace(zone, "最低价", "最高价", 1)), target, next, f); err == nil {
		t.Fatal("accepted inverted range")
	}
	if got, err := entryRenewResult([]byte(verify), target, next, f); err != nil || got["decision"] != "verify" || got["condition"] != "" {
		t.Fatal(got, err)
	}
	if got, err := entryRenewResult([]byte(strings.Replace(renewSubmission, "最高价", "无", 1)), target, next, f); err != nil || strings.Contains(got["condition"].(string), "参考") {
		t.Fatal(got, err)
	}
	f.Price.High = nil
	if _, err := entryRenewResult([]byte(renewSubmission), target, next, f); err == nil {
		t.Fatal("missing high")
	}
	if len(entryStyle) != 6 {
		t.Fatal(entryStyle)
	}
	target.Tools = nil
	if _, err := entryRenewModel(ctx, nil, 915, day, next, at, target, st); err == nil {
		t.Fatal("accepted missing market permission")
	}
}
