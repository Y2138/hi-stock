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
	if p := get(at); p.Pending != 1 || p.NextDay != "2027-01-11" || p.Due["801"] == nil || p.Latest["802"]["decision"] != "verify" {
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

func TestPoolPreparationFromFrozenRun(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	w := &Workbench{store: h.store}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(780,'workbench_entry_check'),(781,'workbench_sector_analysis')`)
	exec(`INSERT INTO job_run(id,job_id,status,target_date,artifacts) VALUES(800,781,'success','2027-01-08',?)`, `[{"kind":"agent_branches","review":{"status":"complete","items":[
		{"code":"600001.SH","rank":5,"condition":"放量确认","risk":"破位","plan":{"window":"早盘","low":10,"high":11,"stop":9,"setup":"pullback"}},
		{"code":"600002.SH","rank":0,"condition":"放量确认","risk":"破位","plan":{"window":"早盘","low":10,"high":11}}
	]}}]`)
	exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,analysis_at,session_phase,trigger_kind,scope_key,formal,status,headline_json,published_at,data_mode) VALUES (800,'sector','postclose','2027-01-08','2027-01-11','2027-01-08T15:30:00+08:00','postclose','manual','global',0,'complete','{}','2027-01-08T15:30:00+08:00','tool_evidence')`)
	exec(`INSERT INTO job_run(id,job_id,status,target_date,artifacts) VALUES(802,781,'success','2027-01-08',?)`, `[{"kind":"agent_branches","slots":{"40":{"status":"success","output":{"shortlist":{"items":[{"code":"600003.SH","rank":1,"condition":"回踩MA20缩量企稳","risk":"跌破前低","plan":{"window":"早盘","low":20,"high":21,"stop":19,"setup":"pullback","entry_score":78}},{"code":"600004.SH","rank":0,"condition":"仅观察","risk":"追高","plan":{"window":"仅观察"}}],"shortfall":"只选1只"}}}}}]`)
	exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,analysis_at,session_phase,trigger_kind,scope_key,formal,status,headline_json,published_at,data_mode) VALUES (802,'sector','postclose','2027-01-08','2027-01-11','2027-01-08T15:30:00+08:00','postclose','manual','global',0,'complete','{}','2027-01-08T15:30:00+08:00','tool_evidence')`)
	plans, err := PoolSectorPlans(ctx, h.store, []int64{800, 800, 801, 802})
	p := plans[800]["600001.SH"]
	if err != nil || len(plans[800]) != 1 || p["for_date"] != "2027-01-11" || p["price_zone"] != "10.00-11.00" || p["stop_price"] != float64(9) || p["setup"] != "pullback" {
		t.Fatal(plans, err)
	}
	p2 := plans[802]["600003.SH"]
	if len(plans[802]) != 1 || p2["price_zone"] != "20.00-21.00" || p2["stop_price"] != float64(19) || p2["setup"] != "pullback" {
		t.Fatalf("branch shortlist plan missing: %+v", plans[802])
	}
	add := func(id int, ref string) {
		exec(`INSERT INTO job_run(id,job_id,scope_key,trigger_kind,formal,side_effect_policy,session_phase,status,target_date,started_at,finished_at,artifacts) VALUES(?,780,'global','manual',0,'none','intraday','partial','2027-01-11','2027-01-11T10:30:00+08:00','2027-01-11T10:31:00+08:00',?)`, id, `[{"kind":"entry_check","phase":"intraday","day":"2027-01-11","code":"600001.SH","price":10,"quote_at":"2027-01-11T10:30:00+08:00","sources":[{"entry_id":"801","source_ref":"`+ref+`","plan_run_id":"800","eligible":true}]}]`)
	}
	add(901, "a")
	add(902, "b")
	at := time.Date(2027, 1, 11, 10, 32, 0, 0, beijingLocation())
	src := poolEntryRow{SourceRef: "a", InstrumentCode: "600001.SH", UpdatedAt: "2027-01-08T17:00:00+08:00"}
	checks, err := w.poolChecks(ctx, at, map[string]poolEntryRow{"801": src, "802": src})
	if err != nil || len(checks) != 1 || checks["801"]["run_id"] != "901" || checks["801"]["plan_run_id"] != "800" {
		t.Fatal(checks, err)
	}
	src.UpdatedAt = "2027-01-11T10:31:00+08:00"
	checks, err = w.poolChecks(ctx, at, map[string]poolEntryRow{"801": src})
	if err != nil || len(checks) > 0 {
		t.Fatal(checks, err)
	}
}
