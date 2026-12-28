package research

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestHandoverInventory(t *testing.T) {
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
	check := func(at time.Time) HandoverReport {
		t.Helper()
		r, err := Handover(ctx, s, at)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	base := "2025-12-22"
	day := "2025-12-23"
	cut := marketDay(base).Add(17 * time.Hour)
	published := cut.Add(time.Minute)
	stamp := published.Format(time.RFC3339Nano)
	at := cut.Add(2 * time.Hour)
	if r := check(at); r.Reconciled || len(r.Items) != 0 {
		t.Fatal(r)
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(321,'market_postclose_expectation');
 INSERT INTO job_run(id,job_id,formal,trigger_kind,attempt_count,status,side_effect_policy,target_date,finished_at,evidence_cutoff_at,snapshot_id,scope_key,session_phase) VALUES
 (1,321,1,'cron',1,'success','full','2025-12-22','2025-12-22T09:01:00Z','2025-12-22T09:00:00Z',1,'global','postclose'),
 (2,321,0,'manual',1,'success','none','2025-12-22','2025-12-22T09:01:00Z',NULL,NULL,'market_shadow','postclose'),
 (3,321,0,'manual',1,'success','none','2025-12-22','2025-12-22T09:01:00Z',NULL,NULL,'global','intraday'),
 (4,321,0,'manual',1,'success','none','2025-12-22','2025-12-22T09:01:00Z',NULL,NULL,'global','postclose')`)
	exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,trigger_kind,snapshot_id,formal,status,published_at) VALUES(1,'market','postclose',?,?,'cron',1,1,'partial',?)`, base, day, stamp)
	exec(`INSERT INTO analysis_snapshot(id,run_id,domain,trade_date,for_date,complete,digest_sha256) VALUES(1,1,'market',?,?,1,?)`, base, day, strings.Repeat("a", 64))
	var indices, values []any
	for _, code := range []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"} {
		ref := "market_bar:" + code + ":" + base
		indices = append(indices, map[string]any{"index_code": code, "facts_refs": []string{ref}, "close_forecast": map[string]any{"point_pct": 1, "low_pct": -2, "high_pct": 2, "up_probability_pct": 70}})
		values = append(values, map[string]any{"code": code, "date": base, "freq": "day", "ref": ref, "close": 100, "available_at": cut})
	}
	meta, _ := json.Marshal(map[string]any{"formal": true, "for_date": day, "index_values": values, "forecast_freeze": map[string]any{"kind": "postclose", "run_id": 1, "snapshot_id": 1, "for_date": day, "formal": true, "rule": "index_close_v1", "model_id": 14, "agent_version_id": 1, "cutoff_at": cut, "locked_at": published, "replay": false}})
	list, _ := json.Marshal(indices)
	exec(`INSERT INTO market_analysis_result(run_id,kind,recap_json,indices_json) VALUES(1,'postclose',?,?)`, string(meta), string(list))
	if r := check(at); r.Missing != 4 || r.Expected != 4 || r.Mapped != 0 || r.ShadowRuns != 1 || r.IntradayRuns != 1 || r.NonformalRuns != 1 || r.FormalRuns != 1 || r.Reconciled {
		t.Fatal(r)
	}
	claims, _, err := ReadMarketClaims(ctx, s, 0, 50, at)
	if err != nil || len(claims) != 4 {
		t.Fatal(err, claims)
	}
	for _, c := range claims {
		raw, _ := json.Marshal(c)
		exec(`INSERT INTO research_claim VALUES(?,1,'market',?,?,?)`, c.ID, day, stamp, string(raw))
	}
	if r := check(at); r.Missing != 4 || r.Items[0].Reason != "outcome_missing" {
		t.Fatal(r)
	}
	for _, c := range claims {
		o := MarketOutcome{Status: "pending", Reason: "before_close"}
		if err := recordOutcome(ctx, s, c.ID, o.Status, "", "market.daily.v1", o, at); err != nil {
			t.Fatal(err)
		}
	}
	if r := check(at); !r.Reconciled || r.Mapped != 4 || r.Pending != 4 {
		t.Fatal(r)
	}
	later := marketDay(day).Add(17 * time.Hour)
	if r := check(later); r.Reconciled || r.Unresolved != 4 {
		t.Fatal(r)
	}
	for _, c := range claims {
		o := (indexObservation{ok: true, n: 1, price: sql.NullFloat64{Valid: true, Float64: 101}, fetched: sql.NullTime{Valid: true, Time: later}}).evaluate(c)
		if err := recordOutcome(ctx, s, c.ID, o.Status, o.FactVersion, "market.daily.v1", o, later); err != nil {
			t.Fatal(err)
		}
	}
	if r := check(at); !r.Reconciled || r.Pending != 4 || r.Items[0].Revision != 1 {
		t.Fatal(r)
	}
	if r := check(later); !r.Reconciled || r.Pending != 0 || r.Items[0].Revision != 2 || r.Items[0].Outcome != "supported" {
		t.Fatal(r)
	}
	exec(`UPDATE research_claim SET body=json_set(body,'$.point_pct',-1) WHERE claim_id=?`, claims[0].ID)
	exec(`UPDATE research_outcome SET body=json_set(body,'$.brier',0) WHERE claim_id=? AND revision=2`, claims[1].ID)
	exec(`INSERT INTO research_claim SELECT 'duplicate',run_id,domain,for_date,published_at,body FROM research_claim WHERE claim_id=?`, claims[2].ID)
	if r := check(later); r.Reconciled || r.Conflicts != 3 || r.Mapped != 2 {
		t.Fatal(r)
	}
	exec(`UPDATE market_analysis_result SET indices_json='[{"index_code":"000001.SH","trend_summary":"上涨1%"}]'`)
	if r := check(later); r.Reconciled || r.Excluded != 4 || r.Expected != 0 || r.Conflicts != 5 {
		t.Fatal(r)
	}
}
