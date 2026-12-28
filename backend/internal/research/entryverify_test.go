package research

import (
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestEntryVerifyScope(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, v := range []string{"≤27.0元", "53.78元上方为确认位；回踩不破53.78元", "7.56-7.20", "0-7", "7.20–7.56 回踩", "7.2%–7.56%"} {
		if _, _, ok := parseEntryBand(v); ok {
			t.Fatal(v)
		}
	}
	exec := func(q string, a ...any) {
		t.Helper()
		if _, e := s.OLTP.Exec(ctx, q, a...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(11,'workbench_sector_analysis');
 INSERT INTO job_run(id,job_id,target_date,formal,trigger_kind,scope_key,session_phase,side_effect_policy,status,attempt_count,finished_at,evidence_anchor_at,evidence_cutoff_at)
 VALUES(208,11,'2026-12-18',1,'cron','global','postclose','full','success',1,'2026-12-18T09:58:43Z','2026-12-18T07:00:00Z','2026-12-18T09:55:00Z');
 INSERT INTO analysis_run_index(run_id,domain,sub_kind,formal,trigger_kind,status,target_date,for_date,published_at) VALUES(208,'sector','postclose',1,'cron','complete','2026-12-18','2026-12-21','2026-12-18T09:58:42Z');
 INSERT INTO sector_analysis_result(run_id,pool_receipts_json) VALUES(208,'[{"branch_id":"agent:7","code":"000572.SZ","board_code":"885894.TI","pooled":true,"entry_id":"46"}]');
 INSERT INTO workbench_pool_entry(id,pool,entry_origin,entry_date,instrument_code,source_run_id,source_ref,agent_id,agent_version_id) VALUES(46,'attention','postclose_auto','2026-12-18','000572.SZ',208,'sector:208:7:15:885894.TI:000572.SZ',7,15)`)
	body := `{"stage":"candidates","candidates":[{"code":"000572.SZ","board_code":"885894.TI","entry":{"target_date":"2026-12-21","price_zone":"3.50–3.62"},"evidence_refs":["market_bar:000572.SZ:2026-12-18"],"indicators":[{"name":"收盘价","unit":"元","value":"3.50","observed_at":"2026-12-18T07:00:00Z","evidence_ref":"market_bar:000572.SZ:2026-12-18"}]}]}`
	final := `{"stage":"complete","candidates_count":1}`
	for i, stage := range []string{"sector_candidates", "sector_complete"} {
		text := []string{body, final}[i]
		exec(`INSERT INTO task_submission(id,run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content,digest,received_at) VALUES(?,208,'workbench_sector_analysis','agent:7',?,'v1',1,7,15,11,?,?,'2026-12-18T09:57:00Z')`, 525+i, stage, text, digest([]byte(text)))
	}
	asOf := marketDay("2026-12-21").Add(18 * time.Hour)
	check := func(count int) {
		t.Helper()
		cs, cursor, err := ReadEntryClaims(ctx, s, 0, 1, asOf)
		if err != nil || cursor != 208 || len(cs) != count {
			t.Fatal(err, cs, cursor)
		}
		if count > 0 && (cs[0].BaseClose != 3.5 || cs[0].Low != 3.5 || cs[0].High != 3.62) {
			t.Fatal(cs)
		}
	}
	check(1)
	exec(`UPDATE workbench_pool_entry SET agent_id=3`)
	check(0)
	exec(`UPDATE workbench_pool_entry SET agent_id=7`)
	exec(`UPDATE task_submission SET digest='bad' WHERE id=525`)
	check(0)
	exec(`UPDATE job_run SET formal=0`)
	cs, _, err := ReadEntryClaims(ctx, s, 0, 10, asOf)
	if err != nil || len(cs) != 0 {
		t.Fatal(err, cs)
	}
}

func TestEntryVerifyPrices(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	exec := func(q string) {
		t.Helper()
		if _, e := db.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	c := EntryClaim{Day: "2026-12-18", ForDate: "2026-12-21", Code: "000572.SZ", Low: 3.5, High: 3.62, BaseClose: 3.50, PublishedAt: marketDay("2026-12-18").Add(18 * time.Hour), FinishedAt: marketDay("2026-12-18").Add(18*time.Hour + time.Minute)}
	at := marketDay(c.ForDate).Add(18 * time.Hour)
	check := func(asOf time.Time, status, reason string) EntryOutcome {
		t.Helper()
		o, err := EvaluateEntry(ctx, db, c, asOf)
		if err != nil || o.Status != status || o.Reason != reason || o.Version == "" {
			t.Fatal(o, err)
		}
		return o
	}
	check(at.Add(-4*time.Hour), "pending", "awaiting_close")
	check(at, "unknown", "calendar_unverified")
	exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES('2026-12-18',true,'2026-12-17T00:00:00Z'),('2026-12-21',true,'2026-12-17T00:00:00Z');
 INSERT INTO market_instrument(id,kind,code,created_at) VALUES(7,'stock','000572.SZ','2025-12-18T01:00:00Z');
 INSERT INTO market_bar(instrument_id,bar_date,freq,channel,adjustment,bar_time,open,high,low,close,volume,volume_unit,fetched_at) VALUES(7,'2026-12-18','day','hithink','forward','2026-12-18T00:00:00Z',3.3,3.5,3.2,3.5,15,'股','2026-12-18T09:00:00Z'),(7,'2026-12-21','day','hithink','forward','2026-12-21T00:00:00Z',3.55,3.68,3.40,3.50,17,'股','2026-12-21T09:15:11Z')`)
	check(at.Add(-time.Hour), "unknown", "no_valid_bar")
	a := check(at, "observed", "overlap")
	if a.Opening != "inside" || a.SinglePrice != "" || *a.Low != 3.4 || *a.High != 3.68 || a.Version != check(at.Add(time.Hour), "observed", "overlap").Version {
		t.Fatal(a)
	}
	exec(`UPDATE market_bar SET open=3.80,high=3.82,low=3.65,close=3.72 WHERE bar_date='2026-12-21'`)
	if check(at, "not_triggered", "above_zone").Version == a.Version {
		t.Fatal("same-time revision was lost")
	}
	c.Low = 3.51
	if o := check(at, "not_triggered", "above_zone"); o.Opening != "cross_above" {
		t.Fatal(o)
	}
	exec(`UPDATE market_bar SET open=3.85,high=3.85,low=3.85,close=3.85 WHERE bar_date='2026-12-21'`)
	flat := check(at, "not_triggered", "above_zone")
	if flat.SinglePrice != "unverified" {
		t.Fatal(flat)
	}
	exec(`INSERT INTO market_limit_event(instrument_id,trade_date,event_type,event_price,open_count,fetched_at) VALUES(7,'2026-12-21','up',3.85,0,'2026-12-21T10:30:00Z')`)
	if o := check(at, "not_triggered", "above_zone"); o.Version != flat.Version {
		t.Fatal("future event")
	}
	if o := check(at.Add(time.Hour), "not_triggered", "above_zone"); o.SinglePrice != "up" || o.Version == flat.Version {
		t.Fatal(o)
	}
	exec(`UPDATE market_limit_event SET open_count=1`)
	if o := check(at.Add(time.Hour), "not_triggered", "above_zone"); o.SinglePrice != "unverified" {
		t.Fatal(o)
	}
	exec(`UPDATE market_bar SET fetched_at='2026-12-22T09:00:00Z' WHERE bar_date='2026-12-21'`)
	check(at.AddDate(0, 0, 1), "unknown", "adjustment_unverified")
	exec(`UPDATE market_bar SET fetched_at='2026-12-21T09:15:11Z' WHERE bar_date='2026-12-21'; INSERT INTO market_corporate_action(instrument_id,ex_date,fetched_at) VALUES(7,'2026-12-21','2026-12-21T01:00:00Z')`)
	check(at, "unknown", "adjustment_unverified")
}
