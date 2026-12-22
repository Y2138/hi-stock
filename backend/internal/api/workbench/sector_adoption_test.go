package workbench

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
)

func TestSectorAdoption(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := &Workbench{store: h.store}
	today := beijingDate(w.now())
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := h.store.OLTP.Writer.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	newRun := func(day, phase string) (int64, string) {
		t.Helper()
		id, _, err := w.insertRun(ctx, insertRunInput{JobCode: "workbench_sector_analysis", JobName: "板块分析", JobType: "analysis", TargetDate: day, SessionPhase: phase, ScopeKey: "global", PipelineProtocol: evidenceSchema, TriggerKind: "manual", Status: "success",
			RunSnapshot: map[string]any{"agents": []any{map[string]any{"branch_id": "agent:5", "agent_id": 5, "agent_version_id": 51, "model_id": 3}}, "sector_runtime": map[string]any{"boards": map[string]any{"A": map[string]any{"members": map[string]int{"600000.SH": 10, "000001.SZ": 11}}}}},
			Artifacts:   []any{map[string]any{"kind": branchArtifactKind, "slots": map[string]any{"51": map[string]any{"status": "success", "agent_id": "5"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,analysis_at,session_phase,trigger_kind,scope_key,formal,status,headline_json,published_at,data_mode) VALUES (?,'sector',?,?,?,?,'manual','global',0,'complete','{}',?,'tool_evidence')`, id, phase, day, nowISO(w.now()), phase, nowISO(w.now()))
		pick := `{"code":"600000.SH","board_code":"A","reason":"趋势","indicators":[{"name":"涨幅","value":"1.2"}],"entry":{"condition":"放量","invalidation":"破位"},"evidence_refs":["market_bar:600000.SH:2025-01-02"]}`
		for _, stage := range []string{"sector_candidates", "sector_complete"} {
			content := `{"stage":"complete","candidates_count":2}`
			if stage == "sector_candidates" {
				content = `{"candidates":[` + pick + `,` + strings.ReplaceAll(pick, "600000.SH", "000001.SZ") + `]}`
			}
			exec(`INSERT INTO task_submission (run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content,received_at) VALUES (?,'workbench_sector_analysis','agent:5',?,'v1',1,5,51,3,?,?)`, id, stage, content, nowISO(w.now()))
		}
		return id, "/api/workbench/sectors/" + strconvFormat(id) + "/adoption"
	}
	through := today
	if w.now().In(beijingLocation()).Hour() < 15 {
		through = beijingDate(w.now().AddDate(0, 0, -1))
	}
	if _, err := h.store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_trading_day (trade_date,is_open,source) VALUES (?, FALSE, 'test')`, through); err != nil {
		t.Fatal(err)
	}
	id, path := newRun("2025-01-02", "postclose")
	body := map[string]any{"branch_id": "agent:5", "board_code": "A", "instrument_code": "600000.SH", "confirm": true}
	view := h.get(t, path)
	if mapValue(t, view, "historical") != true || mapValue(t, arrayValue(t, mapValue(t, view, "items"))[0], "eligible") != false {
		t.Fatalf("missing latest price: %v", view)
	}
	h.post(t, path, body, 409)
	for i, code := range []string{"600000.SH", "000001.SZ"} {
		h.insertBar(t, int64(10+i), code, "day", "2025-01-03", "15:00", 12, 1e7, time.Date(2025, 1, 3, 7, 0, 0, 0, time.UTC))
	}
	exec(`INSERT INTO workbench_pool_entry(pool,instrument_code,agent_id,entry_date,entry_origin,status,source_ref) VALUES ('attention','600001.SH',5,?,'postclose_auto','active','prior')`, today)
	body["confirm"] = false
	h.post(t, path, body, 400)
	body["confirm"] = true
	body["board_code"] = "B"
	h.post(t, path, body, 409)
	body["board_code"] = "A"
	if mapValue(t, h.post(t, path, body, 201), "created") != true || mapValue(t, h.post(t, path, body, 200), "created") != false {
		t.Fatal("expected idempotent result")
	}
	body["instrument_code"] = "000001.SZ"
	h.post(t, path, body, 409)
	if err := h.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		result, err := AddFormalSectorPoolEntry(ctx, h.store, tx, id+10, 5, 51, today, "000001.SZ", "A", "依据", "失效")
		if result.RejectedReason == nil {
			t.Error("automatic addition did not count manual entry")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	intra, intraPath := newRun(today, "intraday")
	exec(`INSERT INTO workbench_pool_entry(pool,instrument_code,agent_id,entry_date,entry_origin,status,source_ref,adopted_from_run_id,source_run_id) VALUES ('attention','600001.SH',7,?,'intraday_confirmed','active','other',?,?)`, today, intra, intra)
	exec(`UPDATE task_submission SET content=replace(content,'"condition":"放量"','"condition":"放量","price_zone":"19.5–20元","stop_price":19,"target_price":23,"target_basis":"前高"') WHERE run_id=?`, intra)
	now, _ := time.ParseInLocation("2006-01-02 15:04", today+" 14:07", beijingLocation())
	bar := datasource.BarRecord{Close: 20, BarTime: now.Format(time.RFC3339)}
	intraPath = "/recheck/" + strconvFormat(intra)
	h.mux.HandleFunc("/recheck/{run_id}", httpserver.WrapStatus(func(_ http.ResponseWriter, r *http.Request) (int, any, error) {
		return w.adoptSector(r, func() time.Time { return now }, func(_ context.Context, codes []string, _ time.Time) map[string]datasource.BarRecord {
			if r.Method == http.MethodPost && (len(codes) != 1 || codes[0] != body["instrument_code"]) {
				t.Fatalf("unexpected recheck %v", codes)
			}
			return map[string]datasource.BarRecord{"000001.SZ": bar, "600000.SH": bar}
		})
	}))
	check := arrayValue(t, mapValue(t, h.get(t, intraPath), "items"))[1]
	if mapValue(t, check, "risk_reward") != float64(3) || mapValue(t, check, "zone_position") != "介入区间内" || mapValue(t, check, "quote_at") != bar.BarTime {
		t.Fatalf("preview: %v", check)
	}
	bar.Close = 0
	if missing := arrayValue(t, mapValue(t, h.get(t, intraPath), "items"))[1]; mapValue(t, missing, "eligible") != false || !strings.Contains(asString(mapValue(t, missing, "reason")), "盘中行情") {
		t.Fatalf("missing quote: %v", missing)
	}
	h.post(t, intraPath, body, 409)
	bar.Close = 21
	bar.BarTime = now.Add(-4 * time.Minute).Format(time.RFC3339)
	h.post(t, intraPath, body, 409)
	bar.BarTime = now.Format(time.RFC3339)
	confirmed := mapValue(t, h.post(t, intraPath, body, 201), "item")
	if mapValue(t, confirmed, "latest_price") != float64(21) || mapValue(t, confirmed, "risk_reward") != float64(1) || mapValue(t, confirmed, "zone_position") != "高于介入区间" {
		t.Fatalf("confirmation: %v", confirmed)
	}
	body["instrument_code"] = "600000.SH"
	h.post(t, intraPath, body, 409)
	bad, badPath := newRun(today, "postclose")
	if item := arrayValue(t, mapValue(t, h.get(t, badPath), "items"))[0]; mapValue(t, item, "eligible") != true || mapValue(t, item, "consumes_quota") != false {
		t.Fatalf("existing code: %v", item)
	}
	exec(`INSERT INTO run_timeline_event(run_id,stage,kind,payload,occurred_at) VALUES (?,'start','lifecycle','{"simulation":true}',?)`, bad, nowISO(w.now()))
	h.post(t, badPath, body, 409)
	exec(`DELETE FROM run_timeline_event WHERE run_id=?`, bad)
	exec(`UPDATE task_submission SET content=replace(content,'"evidence_refs"','"missing_refs"') WHERE run_id=?`, bad)
	h.post(t, badPath, body, 409)
	exec(`DELETE FROM task_submission WHERE run_id=? AND stage='sector_complete'`, bad)
	if len(arrayValue(t, mapValue(t, h.get(t, badPath), "items"))) != 0 {
		t.Fatal("incomplete branch exposed")
	}
	for _, key := range []string{"simulation", "shadow_product"} {
		exec(`UPDATE job_run SET run_snapshot=? WHERE id=?`, `{"`+key+`":true}`, bad)
		h.post(t, badPath, body, 409)
	}
}

func TestSectorAdoptionRiskReward(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, beijingLocation())
	for _, tc := range []struct {
		basis string
		price float64
		note  string
	}{{"MA20", 20, "缺有效止损或强压力目标"}, {"前高", 19, "已触及或跌破止损"}, {"新高", 23, "已达到或超过目标"}} {
		item := sectorAdoptionItem{entry: map[string]any{"stop_price": 19, "target_price": 23, "target_basis": tc.basis, "price_zone": "放量突破20"}}
		item.recheck(datasource.BarRecord{BarTime: now.Format(time.RFC3339), Close: tc.price}, now)
		if item.RiskReward != 0 || item.RiskRewardNote != tc.note || item.ZonePosition != "缺少明确介入区间" || item.Reason != "" {
			t.Errorf("%+v", item)
		}
	}
}
