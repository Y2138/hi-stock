package executor

import (
	"reflect"
	"testing"
	"time"
)

func TestValueDiscovery(t *testing.T) {
	ctx, s := t.Context(), maintenanceTestStore(t)
	now := time.Now().In(marketTZ)
	day := now.Format(time.DateOnly)
	const preset = "价值二-企业质量派"
	for _, other := range []string{now.AddDate(0, 0, -1).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly)} {
		if _, err := valueDiscovery(ctx, s, other, preset); err == nil {
			t.Fatal("accepted noncurrent catalog", other)
		}
	}
	read := func() ([]map[string]any, map[string]any) {
		t.Helper()
		d, err := valueDiscovery(ctx, s, day, preset)
		if err != nil {
			t.Fatal(err)
		}
		return d["companies"].([]map[string]any), d["coverage"].(map[string]any)
	}
	if list, _ := read(); len(list) != 0 {
		t.Fatal(list)
	}
	sqlite := func(q string, args ...any) {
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
	sqlite(`WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<30)
 INSERT INTO market_instrument(id,code,name,kind,lifecycle_status,sector_code,created_at) SELECT n,printf('300%03d.SZ',n),'测试','stock','active','881099.TI','2020-01-01' FROM ids`)
	sqlite(`INSERT INTO market_instrument(id,code,name,kind,lifecycle_status,created_at) VALUES
 (31,'688001.SH','未来','stock','active','2099-01-01'),(32,'600001.SH','退市','stock','inactive','2020-01-01'),
 (101,'881001.TI','甲','board','active','2020-01-01'),(102,'881002.TI','乙','board','active','2020-01-01'),
 (103,'884001.TI','其他','board','active','2020-01-01'),(104,'881004.TI','停用','board','active','2020-01-01')`)
	sqlite(`INSERT INTO market_board(instrument_id,board_type,active,source) VALUES (101,'industry',1,'hithink'),(102,'industry',1,'hithink'),(103,'industry',1,'hithink'),(104,'industry',0,'hithink')`)
	sqlite(`INSERT INTO company_disclosure(code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id) VALUES
 ('300030.SZ','1','2024-04-02','更正','url','annual','','2024-04-03',1),('300029.SZ','2','2024-04-02','年报','url','annual','','2099-04-03',2)`)
	duck(`INSERT INTO market_instrument(id,code,kind) SELECT i,printf('300%03d.SZ',i),'stock' FROM range(1,31) t(i)`)
	duck(`INSERT INTO market_board_membership(board_instrument_id,member_instrument_id,effective_from,effective_to,created_at) VALUES
 (101,30,'2020-01-01',NULL,'2020-01-01'),(102,30,'2020-01-01',NULL,'2020-01-01'),(102,29,'2020-01-01',NULL,'2020-01-01'),
 (103,28,'2020-01-01',NULL,'2020-01-01'),(104,27,'2020-01-01',NULL,'2020-01-01'),(101,26,'2020-01-01',?,'2020-01-01'),(101,25,'2020-01-01',NULL,'2099-01-01')`, day)
	duck(`INSERT INTO fundamental_snapshot(id,instrument_id,report_period,as_of_date,source,net_profit,raw_summary,created_at)
 SELECT i,i,'2023-12-31','2024-04-01','hithink',0,CASE WHEN i=28 THEN '{}' ELSE '{"disclosure_date_basis":"reported","report_date_ms":1711929600000}' END,
 CASE WHEN i=29 THEN '2099-01-01' ELSE '2024-04-02' END FROM range(28,31) t(i)`)
	duck(`INSERT INTO valuation_snapshot(id,instrument_id,as_of_date,source,pb,created_at) VALUES (1,30,'2024-04-01','hithink',1,'2024-04-02'),(2,29,'2024-04-01','hithink',1,'2099-01-01')`)
	list, coverage := read()
	if len(list) != 20 || coverage["catalog_count"] != 30 || coverage["mapped_count"] != 2 || coverage["financial_count"] != 1 || coverage["valuation_count"] != 1 || coverage["disclosure_count"] != 1 || coverage["truncated"] != true || coverage["queried_count"] != 0 {
		t.Fatal(coverage)
	}
	if list[0]["code"] != "300030.SZ" || list[0]["financial_period"] != "2023-12-31" || list[0]["industry_code"] != "881001.TI" || list[0]["disclosure_day"] != "2024-04-02" || list[0]["valuation_date"] != "2024-04-01" {
		t.Fatal(list[0])
	}
	groups, shown := map[string]bool{}, map[any]bool{}
	for _, c := range list {
		groups[c["industry_code"].(string)] = true
		if shown[c["code"]] {
			t.Fatal("duplicate company", c)
		}
		shown[c["code"]] = true
	}
	if !groups[""] || !groups["881002.TI"] {
		t.Fatal(groups)
	}
	if again, _ := read(); !reflect.DeepEqual(again, list) {
		t.Fatal("unstable sample")
	}
	sqlite(`INSERT OR IGNORE INTO job_definition(code) VALUES('workbench_value_research')`)
	snapshot := marketJSONString(map[string]any{"value_discovery": map[string]any{preset: map[string]any{"companies": list}}})
	sqlite(`INSERT INTO job_run(job_id,target_date,created_at,run_snapshot) SELECT id,?,?,? FROM job_definition WHERE code='workbench_value_research'`, day, now.UTC().Format(time.RFC3339Nano), snapshot)
	next, _ := read()
	var fresh int
	for _, c := range next {
		if !shown[c["code"]] {
			fresh++
		}
	}
	if fresh != 10 {
		t.Fatalf("only %d unseen companies rotated in", fresh)
	}
}
