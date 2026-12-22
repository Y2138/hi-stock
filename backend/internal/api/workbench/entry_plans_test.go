package workbench

import (
	"testing"
	"time"
)

func TestEntryPlansStayScoped(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	db := h.store.OLTP
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(780,'workbench_entry_check')`)
	exec(`INSERT INTO market_trading_day(trade_date,is_open) VALUES('2027-01-09',0),('2027-01-10',0),('2027-01-11',1)`)
	exec(`INSERT INTO workbench_pool_entry(id,pool,instrument_code,source_ref,status,updated_at) VALUES(801,'attention','600001.SH','a','active','2027-01-06T09:00:00+08:00'),(802,'attention','600001.SH','b','active','2027-01-06T09:00:00+08:00')`)
	add := func(id int, scope, rows string) {
		exec(`INSERT INTO job_run(id,job_id,scope_key,trigger_kind,formal,side_effect_policy,session_phase,status,target_date,started_at,finished_at,artifacts) VALUES(?,780,?,'manual',0,'none','postclose','partial','2027-01-08','2027-01-08T15:20:00+08:00','2027-01-08T15:21:00+08:00',?)`, id, scope, rows)
	}
	at := time.Date(2027, 1, 8, 16, 0, 0, 0, beijingLocation())
	get := func(now time.Time) EntryPlanState {
		t.Helper()
		p, e := EntryPlansAt(ctx, h.store, now)
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	add(901, "pool-review", `[{"kind":"entry_review","entry_id":"801","code":"600001.SH","source_ref":"a","day":"2027-01-08","decision":"renew"},{"kind":"entry_review","entry_id":"802","code":"600001.SH","source_ref":"b","day":"2027-01-08","decision":"verify"}]`)
	if p := get(at); p.Pending != 1 || p.NextDay != "2027-01-11" || p.Due["801"] == nil {
		t.Fatal(p)
	}
	add(902, "pool-review:901", `[{"kind":"entry_review","entry_id":"802","code":"600001.SH","source_ref":"b","day":"2027-01-08","decision":"renew"}]`)
	if p := get(at); p.Pending != 2 {
		t.Fatal(p)
	}
	add(903, "pool-renew", `[{"kind":"entry_plan","entry_id":"801","code":"600001.SH","source_ref":"a","day":"2027-01-08","decision":"ready","for_date":"2027-01-11","condition":"量价确认","invalidation":"跌破观察区"}]`)
	if p := get(at); p.Pending != 1 || len(p.Current) != 0 || len(p.Plans) != 1 {
		t.Fatal(p)
	}
	if p := get(at.Add(67 * time.Hour)); p.Pending != 0 || len(p.Current) != 1 || p.Current["801"]["run_id"] != "903" {
		t.Fatal(p)
	}
	if p := get(at.Add(72 * time.Hour)); p.Expired != 1 || len(p.Current) != 0 {
		t.Fatal(p)
	}
	exec(`UPDATE workbench_pool_entry SET status='invalidated' WHERE id=801`)
	if p := get(at.Add(67 * time.Hour)); len(p.Plans) != 0 {
		t.Fatal(p)
	}
}
