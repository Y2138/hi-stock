package executor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestMarketAnalysisPublishesFrozenReceipts(t *testing.T) {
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
	duck(`UPDATE market_bar SET bar_time='2026-01-05T02:00:00Z' WHERE instrument_id=1 AND freq='30m'`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,turnover,adjustment) VALUES (1,'30m','2026-01-02','2026-01-02T02:00:00Z','2026-01-02T08:00:00Z',99,42,'none')`)
	duck(`INSERT INTO market_instrument (id,code,name,kind) VALUES (10,'600519.SH','fixture','stock'),(11,'600000.SH','late','stock')`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close) VALUES (10,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',105,NULL),(10,'day','2026-01-02','2026-01-02T07:00:00Z','2026-01-02T08:00:00Z',100,NULL),(11,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T10:00:00Z',95,100)`)
	exec(`INSERT INTO market_instrument(id,code,name,kind) VALUES (20,'IND','行业','board'),(21,'CON','概念','board')`)
	exec(`INSERT INTO market_board(instrument_id,board_type,active,created_at) VALUES (20,'industry',1,'2026-01-01'),(21,'concept',1,'2026-01-01')`)
	duck(`INSERT INTO market_bar (instrument_id,freq,bar_date,bar_time,fetched_at,close,prev_close) VALUES (20,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',105,100),(21,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T08:00:00Z',95,100),(21,'day','2026-01-05','2026-01-05T07:00:00Z','2026-01-05T10:00:00Z',999,100)`)
	for _, dataset := range []string{"limit_up", "limit_down", "limit_break", "limit_ladder", "dragon_tiger_all"} {
		exec(`INSERT INTO market_special_sync_run(dataset,target_date,status,row_count,finished_at) VALUES (?,'2026-01-05','ok',0,'2026-01-05T08:00:00Z')`, dataset)
	}
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
			Tools    []struct {
				Function struct {
					Name       string
					Parameters map[string]any
				}
			}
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
		if !strings.Contains(req.Messages[0].Content, `board:CON:2026-01-05`) || !strings.Contains(req.Messages[0].Content, `structure:limit_up:2026-01-05`) {
			t.Error("market context missing")
		}
		if calls.Load() == 0 && (!strings.Contains(req.Messages[0].Content, `"interval_shanghai":"09:30–10:00"`) || !strings.Contains(req.Messages[0].Content, `"prior_day_same_interval_turnover":42`)) {
			t.Error("first interval or same-slot turnover missing")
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
		if n > 2 {
			code := marketCore[n-3]
			name = "submit_market_conclusion"
			if len(req.Tools) != 1 || !strings.Contains(req.Messages[0].Content, "只提交指数 "+code) || !strings.Contains(req.Messages[0].Content, "按时点解释") {
				t.Errorf("missing scoped context for %s", code)
			}
			args = map[string]any{"index_code": code, "trend_summary": "震荡", "facts_refs": []string{"market_bar:" + code + ":" + date}, "scenarios": []map[string]any{testMarketScenario("base", 50), testMarketScenario("bull", 25), testMarketScenario("bear", 25)}}
		}
		if len(req.Tools) != 1 || req.Tools[0].Function.Name != name || req.ToolChoice.Function.Name != name {
			t.Errorf("wrong forced tool: %+v, expected %s", req.ToolChoice, name)
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, n, name, marketJSONString(args))
	}))
	defer model.Close()
	exec(`INSERT INTO llm_provider(id,provider_key,api_protocol,base_url,api_key,enabled) VALUES (1,'fixture','openai-completions',?,'fixture-only',1)`, model.URL)
	exec(`INSERT INTO llm_model(id,provider_id,model_key,enabled) VALUES (1,1,'fixture',1)`)
	exec(`INSERT INTO job_definition(id,code,name) VALUES (1,'market_postclose_expectation','postclose')`)
	exec(`INSERT INTO job_run(id,job_id,target_date,status,analysis_at,trigger_kind,attempt_count,formal,side_effect_policy,run_snapshot) VALUES (1,1,?,'running',?,'cron',1,1,'full','{"agents":[{"branch_id":"main","agent_id":1,"agent_version_id":1,"model_id":1}]}')`, date, cutoff)
	h := NewMarketAnalysisHandlers(s)["market_postclose_expectation"]
	if md, err := h(ctx, 1, nil); err != nil || !strings.Contains(md, "按时点解释") {
		t.Fatalf("run = %q %v", md, err)
	}
	var formal, count int
	var next string
	err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT i.formal,i.for_date,json_array_length(m.indices_json) FROM analysis_run_index i JOIN market_analysis_result m ON m.run_id=i.run_id WHERE i.run_id=1`).Scan(&formal, &next, &count)
	if err != nil || formal != 1 || next != "2026-01-06" || count != 4 || calls.Load() != 6 {
		t.Fatalf("publish = %d %s %d (%d calls), %v", formal, next, count, calls.Load(), err)
	}
	exec(`UPDATE job_run SET attempt_count=2,evidence_replay_only=1 WHERE id=1`)
	if _, err := h(ctx, 1, nil); err != nil || calls.Load() != 6 {
		t.Fatalf("receipt replay called model or failed: %d %v", calls.Load(), err)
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
