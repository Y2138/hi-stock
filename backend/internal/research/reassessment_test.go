package research

import (
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestReassessmentFrozenScope(t *testing.T) {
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
	day := "2026-01-05"
	start := marketDay(day).Add(10 * time.Hour)
	stamp := func(v time.Time) string { return v.Format(time.RFC3339Nano) }
	for i := 1; i <= 2; i++ {
		a := start.Add(time.Duration(i) * 10 * time.Minute)
		anchor := stamp(a)
		end := stamp(a.Add(2 * time.Minute))
		raw, _ := json.Marshal(map[string]any{"as_of": anchor, "forecast_freeze": map[string]any{"kind": "intraday", "rule": "index_close_v1", "replay": false, "for_date": day, "run_id": i, "snapshot_id": i, "model_id": 14, "agent_version_id": 29, "locked_at": end, "cutoff_at": anchor}, "index_values": []any{map[string]any{"code": "000001.SH", "freq": "quote", "date": day, "bar_time": anchor, "open": 100, "high": 110, "low": 90, "close": 100 + i, "prev_close": 99}}})
		exec(`INSERT INTO job_run(id,attempt_count,status,session_phase,scope_key,target_date,snapshot_id,evidence_anchor_at,evidence_cutoff_at,finished_at) VALUES(?,1,'success','intraday','global',?,?,?,?,?)`, i, day, i, anchor, anchor, end)
		exec(`INSERT INTO analysis_snapshot(id,run_id,trade_date,for_date,domain,as_of) VALUES(?,?,?,?,'market',?)`, i, i, day, day, anchor)
		exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,session_phase,target_date,for_date,snapshot_id,status,published_at,analysis_at) VALUES(?,'market','intraday','intraday',?,?,?,'complete',?,?)`, i, day, day, i, end, anchor)
		exec(`INSERT INTO market_analysis_result(run_id,kind,recap_json,indices_json) VALUES(?,'intraday',?,?)`, i, string(raw), `[{"index_code":"000001.SH","close_forecast":{"point_pct":0.2}}]`)
	}
	exec(`UPDATE market_analysis_result SET indices_json='must not be loaded' WHERE run_id=2`)
	now := start.Add(23 * time.Minute)
	r, table, err := ReassessmentInputs(ctx, s, 2, now)
	if err != nil || r.Historical || r.AgentVersion != 29 || r.ModelID != 14 || len(table.Rows) != 1 || table.Rows[0][8] != 0.2 {
		t.Fatal(r, table, err)
	}
	if _, _, err := ReassessmentInputs(ctx, s, 2, start.Add(21*time.Minute)); err == nil {
		t.Fatal("unpublished included")
	}
	if later, _, err := ReassessmentInputs(ctx, s, 2, now.AddDate(0, 0, 1)); err != nil || !later.Historical {
		t.Fatal(later, err)
	}
	exec(`UPDATE market_analysis_result SET recap_json=json_set(recap_json,'$.forecast_freeze.model_id',11) WHERE run_id=1`)
	if _, _, err := ReassessmentInputs(ctx, s, 2, now); err == nil {
		t.Fatal("different model accepted")
	}
	exec(`UPDATE market_analysis_result SET recap_json=json_set(recap_json,'$.forecast_freeze.model_id',14) WHERE run_id=1`)
	exec(`UPDATE analysis_run_index SET published_at=? WHERE run_id=1`, stamp(now))
	if _, _, err := ReassessmentInputs(ctx, s, 2, now); err == nil {
		t.Fatal("late publication accepted")
	}
	exec(`UPDATE analysis_run_index SET published_at=?,formal=0 WHERE run_id=1`, stamp(start.Add(12*time.Minute)))
	exec(`UPDATE analysis_run_index SET formal=0; UPDATE job_run SET formal=0;UPDATE market_analysis_result SET indices_json='[{"index_code":"000001.SH","facts_refs":["market_bar:000001.SH:2026-01-05:quote"],"close_forecast":{"point_pct":0.3,"low_pct":-1,"high_pct":1}}]',recap_json=json_set(recap_json,'$.for_date','2026-01-05','$.index_values[0].ref','market_bar:000001.SH:2026-01-05:quote') WHERE run_id=2`)
	exec(`INSERT INTO job_run(id,attempt_count,status,session_phase,scope_key,target_date,side_effect_policy,trigger_kind,formal,run_snapshot) VALUES(3,1,'running','intraday','market_shadow',?,'none','manual',0,'{"source_run":"2"}')`, day)
	scope := Scope{RunID: 3, Attempt: 1, At: r.Cutoff.UTC(), Branch: "test", Grant: MarketGrant}
	session, _ := NewSession(s, scope)
	sh := Shadow{Scope: scope, AgentVersion: 29, ModelID: 14, Evidence: session.Manifest()}
	p, err := session.SeedReassessment(ctx, &sh, r, table)
	if err != nil {
		t.Fatal(err)
	}
	sh.Evidence["calc"] = Evidence{Scope: scope, Analysis: &Analysis{}, Sources: map[string]string{p.Handle: p.EvidenceRef}}
	sh.Finding = &Finding{Handles: []string{"calc"}, Revision: &RevisionDecision{Code: "000001.SH", Choice: "adjust", Point: new(0.4), Reason: "test"}}
	if err := sh.Save(ctx, s); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE job_run SET status='success',finished_at=? WHERE id=3`, stamp(now))
	panel, err := IntradayPanel(ctx, s, 3)
	if err != nil || panel.Independent || panel.Release || len(panel.Moves) != 1 || panel.Forecasts[0] != 0.3 || panel.Forecasts[1] != 0.4 {
		t.Fatal(panel, err)
	}
	verify := func(at time.Time, want string, rev int) {
		t.Helper()
		if err := Reconcile(ctx, s, at); err != nil {
			t.Fatal(err)
		}
		var status string
		var n int
		if err := s.OLTP.Reader.QueryRow(`SELECT status,revision FROM research_outcome WHERE claim_id='intraday:3:000001.SH' ORDER BY revision DESC LIMIT 1`).Scan(&status, &n); err != nil || status != want || n != rev {
			t.Fatal(err, status, n)
		}
	}
	verify(now, "pending", 1)
	verify(start.Add(6*time.Hour), "unknown", 2)
	if _, err := s.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'000001.SH','index','2025-01-01T00:00:00Z');INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2026-01-05',true,'2026-01-04T00:00:00Z');INSERT INTO market_bar(instrument_id,bar_date,freq,channel,adjustment,bar_time,open,low,high,close,fetched_at) VALUES(1,'2026-01-05','day','hithink','none','2026-01-05T00:00:00Z',100,90,110,100,'2026-01-05T09:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	verify(start.Add(8*time.Hour), "compared", 3)
	exec(`INSERT INTO agent_run_metric(run_key,input_tokens,output_tokens,cost_amount,total_ms) VALUES('job_run:3:a',4,2,1,50),('job_run:3:b',5,NULL,NULL,40),('job_run:30:a',45,1,1,30)`)
	comp, err := CompareIntraday(ctx, s, start.Add(9*time.Hour))
	if err != nil || comp.Eligible != 1 {
		t.Fatal(comp, err)
	}
	u := comp.Items[0].ShadowUsage
	if u.Calls != 2 || *u.Input != 9 || u.Output != nil || u.Cost != nil || *u.CallMS != 90 || comp.Items[0].OriginalUsage.Input != nil {
		t.Fatal(u)
	}
	verify(start.Add(9*time.Hour), "compared", 3)
	after, err := IntradayPanel(ctx, s, 3)
	if err != nil || panel.Fingerprint != after.Fingerprint {
		t.Fatal("post-close leakage", after, err)
	}
}
