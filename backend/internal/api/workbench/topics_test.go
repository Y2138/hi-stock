package workbench

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

// topicHarness 在标准工作台 harness 上补主题研究所需的市场事实与结论。
func topicHarness(t *testing.T) (*workbenchHarness, []string) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()

	// 紫金矿业与贵金属行业各自 70 个交易日日线，供归一化走势使用。
	days := tradingWeekdays(t, "2024-10-01", "2025-01-03", "2025-01-01")
	var bars []string
	for index, day := range days {
		barTime := fmt.Sprintf("%s 07:00:00+00", day)
		fetched := fmt.Sprintf("%s 08:00:00+00", day)
		bars = append(bars,
			fmt.Sprintf(`(101,'day','%s','%s',%.2f,%.2f,%.2f,%.2f,1000,'none','test','%s')`,
				day, barTime, 16+float64(index)*0.05, 17.0, 15.0, 16+float64(index)*0.05, fetched),
			fmt.Sprintf(`(201,'day','%s','%s',%.2f,%.2f,%.2f,%.2f,1000,'none','test','%s')`,
				day, barTime, 3000+float64(index)*10, 3100.0, 2900.0, 3000+float64(index)*10, fetched),
		)
	}
	query := `INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,open,high,low,close,volume,adjustment,channel,fetched_at) VALUES `
	for i := 0; i < len(bars); i += 7 {
		end := i + 7
		if end > len(bars) {
			end = len(bars)
		}
		chunk := bars[i]
		for _, extra := range bars[i+1 : end] {
			chunk += "," + extra
		}
		if _, err := h.store.OLAP.DB.ExecContext(ctx, query+chunk); err != nil {
			t.Fatalf("insert topic bars: %v", err)
		}
	}
	// seedMarket already inserted instrument id 1 as 上证指数; clear it first so
	// the topic instruments below own their ids without a primary-key clash.
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `DELETE FROM market_instrument`); err != nil {
		t.Fatalf("reset instruments: %v", err)
	}
	// The topic instruments are inserted on their own first: DuckDB resolves the
	// market_bar join in the same batch before the new dimension rows are visible.
	if _, err := h.store.OLAP.DB.ExecContext(ctx,
		`INSERT INTO market_instrument(id,code,name,kind) VALUES (101,'601899.SH','紫金矿业','stock'),(201,'881169.TI','贵金属','industry'),(301,'CU0','沪铜主连','future')`); err != nil {
		t.Fatalf("insert topic instruments: %v", err)
	}
	var seeded int
	if err := h.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM market_instrument`).Scan(&seeded); err != nil || seeded == 0 {
		t.Fatalf("topic instruments not visible: count=%d err=%v", seeded, err)
	}
	for _, q := range []string{
		`INSERT INTO job_definition(id,code,name,job_type,enabled) VALUES (1,'workbench_cyclical_weekly','周期行业周度深度研究','analysis',1)`,
		`INSERT INTO job_run(id,job_id,target_date,trigger_kind,status,attempt_count,created_at,analysis_at)
			VALUES (77,1,'2025-01-02','cron','success',1,'2025-01-02T13:00:00Z','2025-01-02T13:00:00Z')`,
		`INSERT INTO research_daily_verdict (topic_code, symbol_code, trade_date, run_id, revision_no, close_price,
			ma_position, tech_score, recommend_score, verdict, rr_summary, metrics_json, four_dims_json, summary_md, data_gaps_json)
			VALUES ('gold','601899.SH','2025-01-02',77,1,19.2,'60日线上方',71,78,'small_try','2.4:1','{"ma20":18.6}','{"fundamental":"中性"}','金价新高但铜占比更高','["缺季度产量"]'),
			       ('copper','601899.SH','2025-01-02',77,1,19.2,'60日线上方',71,62,'watch','1.6:1','{}','{}','铜价传导偏弱','[]'),
			       ('gold','601899.SH','2024-12-31',77,1,18.9,'60日线上方',68,70,'watch','2.0:1','{}','{}','前日结论','[]')`,
		`INSERT INTO research_daily_digest (trade_date, run_id, title, summary_md, highlights_json, missing_topics_json,
			mail_status, mail_sent_at, created_at, updated_at)
			VALUES ('2025-01-02',77,'主题研究晚间汇总','## 今日重点关注','["601899.SH 小仓试"]','[]','sent','2025-01-02T14:00:00Z','2025-01-02T13:30:00Z','2025-01-02T14:00:00Z')`,
	} {
		if _, err := h.store.OLTP.Writer.ExecContext(ctx, q); err != nil {
			t.Fatalf("insert topic fixture %q: %v", q[:40], err)
		}
	}
	return h, days
}

func TestTopicsListIncludesDigestAndScores(t *testing.T) {
	h, _ := topicHarness(t)
	if _, err := h.store.OLTP.Writer.ExecContext(context.Background(), `
		INSERT INTO cyclical_cycle_report(topic_code, trade_date, run_id)
		VALUES ('wind', '2025-01-02', 77);
		INSERT INTO job_run(id, job_id, target_date, scope_key, trigger_kind, status)
		VALUES (78, 1, '2025-01-02', 'cyclical:wind', 'manual', 'running')`); err != nil {
		t.Fatal(err)
	}
	value := h.get(t, "/api/workbench/topics")
	date := stringValue(t, mapValue(t, value, "date"))
	if date != "2025-01-02" {
		t.Fatalf("date = %q, want the latest verdict date", date)
	}
	topics := arrayValue(t, mapValue(t, value, "topics"))
	if len(topics) != 12 {
		t.Fatalf("topics = %d, want all 12 seeded cyclical topics", len(topics))
	}
	wind := findTopicItem(t, topics, "wind")
	if mapValue(t, wind, "symbol_count") != float64(4) || len(arrayValue(t, mapValue(t, wind, "commodity_codes"))) != 0 {
		t.Fatalf("expected four wind stocks without commodity anchors: %v", wind)
	}
	if mapValue(t, wind, "latest_run_id") != "78" || mapValue(t, wind, "run_status") != "running" {
		t.Fatalf("wind run = %v", wind)
	}
	// sort_order keeps 有色金属 branches first: copper, lithium, gold, aluminum.
	if stringValue(t, mapValue(t, topics[0], "topic_code")) != "copper" {
		t.Fatalf("first topic = %v", mapValue(t, topics[0], "topic_code"))
	}
	gold := findTopicItem(t, topics, "gold")
	if stringValue(t, mapValue(t, gold, "latest_date")) != "2025-01-02" {
		t.Fatalf("gold latest_date = %v", mapValue(t, gold, "latest_date"))
	}
	if mapValue(t, gold, "top_score").(float64) != 78 {
		t.Fatalf("gold top score = %v", mapValue(t, gold, "top_score"))
	}
	counts := mapValue(t, gold, "verdict_counts")
	if mapValue(t, counts, "small_try").(float64) != 1 || mapValue(t, counts, "watch").(float64) != 0 {
		t.Fatalf("gold verdict counts = %v", counts)
	}
	if stringValue(t, mapValue(t, gold, "latest_run_id")) != "77" {
		t.Fatalf("gold run id = %v", mapValue(t, gold, "latest_run_id"))
	}
	series := arrayValue(t, mapValue(t, gold, "score_series"))
	if len(series) != 2 {
		t.Fatalf("score series = %v, want two verdict dates", series)
	}
	digest := mapValue(t, value, "digest")
	if stringValue(t, mapValue(t, digest, "mail_status")) != "sent" {
		t.Fatalf("digest = %v", digest)
	}
}

func TestTopicsDetailReturnsHistoryAndTrends(t *testing.T) {
	h, _ := topicHarness(t)
	value := h.get(t, "/api/workbench/topics/gold?date=2025-01-02")
	if stringValue(t, mapValue(t, value, "topic_code")) != "gold" {
		t.Fatalf("topic = %v", value)
	}
	if stringValue(t, mapValue(t, value, "date")) != "2025-01-02" {
		t.Fatalf("date = %v", mapValue(t, value, "date"))
	}
	symbols := arrayValue(t, mapValue(t, value, "symbols"))
	if len(symbols) != 3 {
		t.Fatalf("gold symbols = %d, want 3", len(symbols))
	}
	verdicts := arrayValue(t, mapValue(t, value, "verdicts"))
	if len(verdicts) != 1 {
		t.Fatalf("verdicts for 2025-01-02 = %v", verdicts)
	}
	if mapValue(t, verdicts[0], "recommend_score").(float64) != 78 {
		t.Fatalf("verdict = %v", verdicts[0])
	}
	if mapValue(t, verdicts[0], "metrics") == nil {
		t.Fatalf("verdict metrics missing: %v", verdicts[0])
	}
	gaps := arrayValue(t, mapValue(t, verdicts[0], "data_gaps"))
	if len(gaps) != 1 {
		t.Fatalf("data gaps = %v", gaps)
	}
	history := arrayValue(t, mapValue(t, value, "score_history"))
	if len(history) != 2 || mapValue(t, history[1], "score").(float64) != 78 {
		t.Fatalf("score history = %v", history)
	}
	series := arrayValue(t, mapValue(t, value, "score_series"))
	if len(series) < 2 {
		t.Fatalf("score series = %v, want per-symbol plus topic series", series)
	}
	trends := arrayValue(t, mapValue(t, value, "trends"))
	kinds := map[string]int{}
	for _, trend := range trends {
		kinds[stringValue(t, mapValue(t, trend, "kind"))]++
		if len(arrayValue(t, mapValue(t, trend, "norm"))) == 0 {
			t.Fatalf("trend without normalised series: %v", trend)
		}
	}
	if kinds["symbol"] < 1 || kinds["industry"] < 1 {
		t.Fatalf("trend kinds = %v", kinds)
	}

	// Default date falls back to the latest date that has a verdict.
	latest := h.get(t, "/api/workbench/topics/gold")
	if stringValue(t, mapValue(t, latest, "date")) != "2025-01-02" {
		t.Fatalf("default date = %v", mapValue(t, latest, "date"))
	}
}

func TestTopicsDigestEndpoint(t *testing.T) {
	h, _ := topicHarness(t)
	value := h.get(t, "/api/workbench/topics/digest")
	if stringValue(t, mapValue(t, value, "date")) != "2025-01-02" {
		t.Fatalf("digest date = %v", value)
	}
	digest := mapValue(t, value, "digest")
	if stringValue(t, mapValue(t, digest, "run_id")) != "77" {
		t.Fatalf("digest run id = %v", digest)
	}
	if stringValue(t, mapValue(t, digest, "mail_status")) != "sent" {
		t.Fatalf("mail status = %v", digest)
	}
	if stringValue(t, mapValue(t, digest, "mail_sent_at")) == "" {
		t.Fatalf("mail sent_at missing: %v", digest)
	}

	// A day with no digest returns null instead of inventing one.
	empty := h.get(t, "/api/workbench/topics/digest?date=2024-12-30")
	if mapValue(t, empty, "digest") != nil {
		t.Fatalf("empty digest = %v", empty)
	}
	// Malformed dates are rejected.
	status, value, _ := h.do(t, http.MethodGet, "/api/workbench/topics/digest?date=2025-13-01", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad date status = %d: %v", status, value)
	}
}

func TestTopicsUnknownCodeAndBadDate(t *testing.T) {
	h, _ := topicHarness(t)
	status, value, _ := h.do(t, http.MethodGet, "/api/workbench/topics/unknown", nil)
	if status != http.StatusNotFound {
		t.Fatalf("unknown topic status = %d: %v", status, value)
	}
	status, value, _ = h.do(t, http.MethodGet, "/api/workbench/topics/gold?date=bad", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad date status = %d: %v", status, value)
	}
}

func TestTopicsRunWithoutExecutorConflicts(t *testing.T) {
	h, _ := topicHarness(t)
	// newHarness wires no trigger hook, so the endpoint must report that the
	// executor is missing instead of pretending a run started.
	status, value, _ := h.do(t, http.MethodPost, "/api/workbench/topics/gold/run", map[string]any{"date": "2025-01-02"})
	if status != http.StatusConflict {
		t.Fatalf("run status = %d: %v", status, value)
	}
	status, value, _ = h.do(t, http.MethodPost, "/api/workbench/topics/unknown/run", map[string]any{})
	if status != http.StatusNotFound {
		t.Fatalf("unknown run status = %d: %v", status, value)
	}
}

func TestTopicsRunDispatchesTrigger(t *testing.T) {
	t.Setenv("WORKBENCH_MODE", "takeover")
	t.Setenv("WORKBENCH_READONLY", "")
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var receivedKind string
	var received map[string]any
	mux := http.NewServeMux()
	Register(mux, store, func(_ context.Context, kind string, params map[string]any) (any, error) {
		receivedKind, received = kind, params
		return map[string]any{"run_id": int64(4321), "status": "running", "reused": false, "run_table": "job_run"}, nil
	})
	h := &workbenchHarness{store: store, mux: mux}

	value := h.post(t, "/api/workbench/topics/gold/run", map[string]any{"date": "2025-01-02"}, http.StatusCreated)
	if receivedKind != "topics.run" {
		t.Fatalf("trigger kind = %q", receivedKind)
	}
	if received["job_code"] != "workbench_cyclical_weekly" || received["topic_code"] != "gold" || received["date"] != "2025-01-02" {
		t.Fatalf("trigger params = %v", received)
	}
	if stringValue(t, mapValue(t, value, "run_id")) != "4321" {
		t.Fatalf("run id = %v", value)
	}
	if stringValue(t, mapValue(t, value, "job_code")) != "workbench_cyclical_weekly" {
		t.Fatalf("job code = %v", value)
	}
	if stringValue(t, mapValue(t, value, "date")) != "2025-01-02" {
		t.Fatalf("date = %v", value)
	}

	// Without a date the run defaults to the Beijing business date.
	h.post(t, "/api/workbench/topics/gold/run", map[string]any{}, http.StatusCreated)
	if received["date"] != beijingDate(time.Now()) {
		t.Fatalf("default run date = %v", received["date"])
	}
}

func TestTopicsConfigUpdateAndMetricsRefresh(t *testing.T) {
	t.Setenv("WORKBENCH_MODE", "takeover")
	t.Setenv("WORKBENCH_READONLY", "")
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var receivedKind string
	var received map[string]any
	mux := http.NewServeMux()
	Register(mux, store, func(_ context.Context, kind string, params map[string]any) (any, error) {
		receivedKind, received = kind, params
		return map[string]any{"run_id": int64(9001), "status": "running", "reused": false}, nil
	})
	h := &workbenchHarness{store: store, mux: mux}

	refresh := h.post(t, "/api/workbench/topics/metrics/refresh", map[string]any{"date": "2026-12-28", "topic_code": "steel"}, http.StatusCreated)
	if receivedKind != "topics.metrics.refresh" {
		t.Fatalf("refresh trigger kind = %q, want topics.metrics.refresh", receivedKind)
	}
	if received["date"] != "2026-12-28" || received["topic_code"] != "steel" {
		t.Fatalf("refresh trigger params = %v", received)
	}
	if stringValue(t, mapValue(t, refresh, "run_id")) != "9001" {
		t.Fatalf("refresh run id = %v", refresh)
	}

	// Reject unsupported driver_mode.
	badStatus, _, _ := h.do(t, http.MethodPut, "/api/workbench/topics/potash/config", map[string]any{"driver_mode": "invalid"})
	if badStatus != http.StatusBadRequest {
		t.Fatalf("invalid driver_mode status = %d, want 400", badStatus)
	}

	// Update driver_mode, commodity_codes, and symbols.
	status, updated, _ := h.do(t, http.MethodPut, "/api/workbench/topics/potash/config", map[string]any{
		"driver_mode":     "futures",
		"commodity_codes": []string{"URZL.CZC"},
		"symbols": []map[string]any{
			{
				"symbol_code":   "000792.SZ",
				"symbol_name":   "盐湖股份",
				"industry_code": "881263.TI",
				"anchor_type":   "semi",
				"anchor_note":   "测试更新",
				"chain_role":    "cost_leader",
				"tradable":      true,
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("config update status = %d: %v", status, updated)
	}
	det := h.get(t, "/api/workbench/topics/potash")
	if stringValue(t, mapValue(t, det, "driver_mode")) != "futures" {
		t.Fatalf("updated driver_mode = %v", mapValue(t, det, "driver_mode"))
	}
	commCodes := arrayValue(t, mapValue(t, det, "commodity_codes"))
	if len(commCodes) != 1 || commCodes[0] != "URZL.CZC" {
		t.Fatalf("updated commodity_codes = %v", commCodes)
	}
	syms := arrayValue(t, mapValue(t, det, "symbols"))
	if len(syms) != 1 || stringValue(t, mapValue(t, syms[0], "symbol_code")) != "000792.SZ" || stringValue(t, mapValue(t, syms[0], "chain_role")) != "cost_leader" {
		t.Fatalf("updated symbols = %v", syms)
	}
}

func findTopicItem(t *testing.T, topics []any, code string) map[string]any {
	t.Helper()
	for _, item := range topics {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("topic item is not an object: %T", item)
		}
		if stringValue(t, mapValue(t, entry, "topic_code")) == code {
			return entry
		}
	}
	t.Fatalf("topic %s not in list", code)
	return nil
}
