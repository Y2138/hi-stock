package executor

import (
	"strings"
	"testing"
	"time"
)

func TestManualBoundariesAndFinance(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	day := "2026-12-16"
	at := time.Date(2026, 12, 16, 14, 30, 0, 0, marketTZ)
	r := manualRequest{Day: day, Cutoff: at, Phase: "intraday"}
	if !manualWindow(r, at) || manualWindow(r, at.Add(30*time.Minute)) || manualWindow(r, at.Add(24*time.Hour)) {
		t.Fatal("intraday boundary")
	}
	if manualWindow(r, at.Add(-4*time.Hour)) {
		t.Fatal("cannot cross lunch")
	}
	r.Phase = "postclose"
	if manualWindow(r, at) || !manualWindow(r, at.Add(30*time.Minute)) {
		t.Fatal("close boundary")
	}
	_, err := s.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id,code,kind) VALUES(101,'600001.SH','stock'); INSERT INTO valuation_snapshot(id,instrument_id,as_of_date,pe_ttm,source,created_at) VALUES(1,101,'2026-12-15',21,'fixture','2026-12-15 09:00:00+00'),(2,101,'2026-12-16',999,'fixture','2026-12-16 09:00:00+00')`)
	if err != nil {
		t.Fatal(err)
	}
	f := manualFrozen{Request: r, Stocks: map[string]manualStock{"600001.SH": {Price: 12}}, Targets: []manualTarget{{Code: "600001.SH", AgentID: 2, Tools: []string{"market", "valuation"}}, {Code: "600001.SH", AgentID: 3, Tools: []string{"market", "financial"}}}}
	manualFinance(ctx, s, &f)
	x := marketJSONString(f.Targets[0].Finance)
	if !strings.Contains(x, `"pe_ttm":21`) || strings.Contains(x, "999") || len(f.Targets[1].Finance) > 0 || len(f.Targets[1].Gaps) == 0 {
		t.Fatal(x, f.Targets[1])
	}
}

func TestManualDigestOnlyReadsMatchingPhase(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	for _, query := range []string{`INSERT INTO job_definition(id,code) VALUES (901,'workbench_manual_research')`, `INSERT INTO job_run(id,job_id,target_date,status,started_at,finished_at,session_phase,scope_key,evidence_anchor_at,artifacts) VALUES(500,901,'2026-12-16','success','2026-12-16T06:00:00Z','2026-12-16T06:01:00Z','intraday','manual:topic:copper','2026-12-16T06:00:10Z','[{"kind":"manual_research","subject":"copper","domain":"topic","results":[{"status":"success","text":"same phase"}]}]')`} {
		if _, err := s.OLTP.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	r := manualRequest{Day: "2026-12-16", Phase: "intraday", Cutoff: time.Date(2026, 12, 16, 14, 5, 0, 0, marketTZ)}
	latest, gaps, err := manualTopicLatest(ctx, s, r, "copper", "topic_nonferrous")
	if err != nil || latest.RunID != 500 || len(gaps) == 0 {
		t.Fatal(latest, gaps, err)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_run SET evidence_anchor_at=NULL WHERE id=500`); err != nil {
		t.Fatal(err)
	}
	if missing, _, e := manualTopicLatest(ctx, s, r, "copper", "topic_nonferrous"); e != nil || missing.RunID != 0 {
		t.Fatal("missing anchor accepted", missing, e)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_run SET evidence_anchor_at='2026-12-16T06:00:10Z' WHERE id=500`); err != nil {
		t.Fatal(err)
	}
	r.Phase = "postclose"
	r.Cutoff = r.Cutoff.Add(3 * time.Hour)
	latest, _, err = manualTopicLatest(ctx, s, r, "copper", "topic_nonferrous")
	if err != nil || latest.RunID != 0 {
		t.Fatal(latest, err)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_run SET session_phase='postclose',finished_at='2026-12-16T08:00:00Z' WHERE id=500`); err != nil {
		t.Fatal(err)
	}
	if wrong, _, e := manualTopicLatest(ctx, s, r, "copper", "topic_nonferrous"); e != nil || wrong.RunID != 0 {
		t.Fatal("intraday price relabelled", wrong, e)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_run SET evidence_anchor_at='2026-12-16T07:00:00Z' WHERE id=500`); err != nil {
		t.Fatal(err)
	}
	if closed, _, e := manualTopicLatest(ctx, s, r, "copper", "topic_nonferrous"); e != nil || closed.RunID != 500 {
		t.Fatal("close missing", closed, e)
	}
}

func TestManualRetryKeepsFrozenSuccessAndRefusesMissingInput(t *testing.T) {
	ctx := t.Context()
	s := maintenanceTestStore(t)
	day := "2026-12-16"
	f := manualFrozen{Request: manualRequest{Day: day, Phase: "intraday", Kind: "pool", Subject: "all"}, Targets: []manualTarget{{ID: "1", Code: "600001.SH"}, {ID: "2", Code: "600002.SH"}}}
	prior := manualReport{Kind: "manual_research", Domain: "pool", Subject: "all", Results: []manualResult{{ID: "2", Code: "600002.SH", Status: "success", Text: "冻结成功"}}}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES(901,'workbench_manual_research')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,target_date,status,started_at,session_phase,scope_key,attempt_count,trigger_kind,formal,side_effect_policy,run_snapshot,artifacts) VALUES (500,901,?,'running','2026-12-16T06:01:00Z','intraday','manual:pool:all',2,'manual',0,'none',?,?)`, day, marketJSONString(map[string]any{"manual_frozen": f}), marketJSONString([]manualReport{prior})); err != nil {
		t.Fatal(err)
	}
	if msg, err := runManual(ctx, s, 500, nil); err == nil || !strings.Contains(msg, "1/2") {
		t.Fatalf("%s %v", msg, err)
	}
	var raw string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=500`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var results []manualReport
	if err := sectorDecode(s, raw, &results); err != nil || len(results) != 1 || len(results[0].Results) != 2 || results[0].Results[0].Text != "冻结成功" {
		t.Fatal(err, results)
	}
	if _, err := s.OLTP.Exec(ctx, `UPDATE job_run SET run_snapshot='{}' WHERE id=500`); err != nil {
		t.Fatal(err)
	}
	if _, err := runManual(ctx, s, 500, nil); err == nil || !strings.Contains(err.Error(), "禁止用新行情") {
		t.Fatalf("missing evidence: %v", err)
	}
}
