package executor

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestReadFormalPrior(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Writer.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const fri, mon = "2026-12-11", "2026-12-14"
	cutoff := time.Date(2026, 12, 11, 18, 0, 0, 0, marketTZ)
	exec(`INSERT INTO job_definition(id,code,name) VALUES (1,'market_postclose_expectation','盘后'),(2,'market_preopen_adjust','盘前')`)
	seed := func(id int, at time.Time, legacy bool) {
		date, kind, job := fri, "postclose", 1
		if at.In(marketTZ).Format(time.DateOnly) == mon {
			date, kind, job = mon, "preopen", 2
			if at.In(marketTZ).Hour() >= 10 {
				kind, job = "intraday", 1
			}
		}
		stamp := at.UTC().Format(time.RFC3339Nano)
		var indices []any
		for _, code := range marketCore {
			indices = append(indices, map[string]any{"index_code": code, "scenarios": []any{testMarketScenario("base", 50), testMarketScenario("bull", 25), testMarketScenario("bear", 25)}})
		}
		a := storedMarketArtifact{Schema: marketExpectationSchema, Kind: kind, TargetDate: date, ForDate: mon, Generator: "model", Formal: true, Version: fmt.Sprintf("v%d", id), Created: stamp, Indices: json.RawMessage(marketJSONString(indices))}
		exec(`INSERT INTO job_run(id,job_id,target_date,status,artifacts,created_at,finished_at) VALUES (?,?,?,'partial',?,?,?)`, id, job, date, marketJSONString([]any{map[string]any{"expectation": a}}), stamp, stamp)
		if legacy {
			return
		}
		exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,session_phase,formal,status,published_at) VALUES (?,'market',?,?,?,?,1,'partial',?)`, id, kind, date, mon, kind, stamp)
		receipt := func(stage string, n int, body any) {
			exec(`INSERT INTO task_submission(run_id,task_code,branch_id,agent_version_id,stage,schema_version,version_no,content,received_at) SELECT ?,code,'main',1,?,?,?,?,? FROM job_definition WHERE id=?`, id, stage, marketSubmissionSchema, n, marketJSONString(body), stamp, job)
		}
		if kind != "preopen" {
			exec(`INSERT INTO market_analysis_result(run_id,kind,indices_json) VALUES (?,?,?)`, id, kind, string(a.Indices))
			receipt("market_commentary", 1, marketCommentary{Summary: "盘面"})
			if kind == "intraday" {
				exec(`UPDATE analysis_run_index SET analysis_at=?,formal=0 WHERE run_id=?`, at.Add(-time.Minute).Format(time.RFC3339Nano), id)
			}
		}
		for n, body := range indices {
			receipt("market_conclusion", n+1, body)
		}
	}
	check := func(kind, date, want string) {
		t.Helper()
		got, err := readFormalPrior(ctx, s, kind, date, mon, cutoff)
		if err != nil || got.Version != want {
			t.Fatalf("got %s (%s), want %s: %v", got.Ref, got.Version, want, err)
		}
	}
	seed(10, cutoff.Add(-time.Hour), false)
	seed(9, cutoff.Add(-30*time.Minute), true)
	check("postclose", fri, "v9")
	seed(1, cutoff.Add(-time.Minute), false)
	seed(2, cutoff.Add(-time.Minute), false)
	seed(3, cutoff.Add(time.Nanosecond), false)
	for i, q := range []string{
		`UPDATE analysis_run_index SET formal=0 WHERE run_id=?`,
		`UPDATE analysis_run_index SET for_date='2026-12-12' WHERE run_id=?`,
		`UPDATE analysis_run_index SET session_phase='intraday' WHERE run_id=?`,
		`UPDATE job_run SET evidence_replay_only=1 WHERE id=?`,
		`DELETE FROM task_submission WHERE stage='market_conclusion' AND version_no=4 AND run_id=?`,
		`DELETE FROM task_submission WHERE stage='market_commentary' AND run_id=?`,
		`UPDATE task_submission SET branch_id='other' WHERE version_no=2 AND run_id=?`,
		`UPDATE task_submission SET received_at='2026-12-11T10:00:01Z' WHERE run_id=?`,
	} {
		seed(20+i, cutoff, false)
		exec(q, 20+i)
		check("postclose", fri, "run:2")
	}
	seed(40, cutoff, true)
	exec(`UPDATE job_run SET artifacts=json_set(artifacts,'$[0].expectation.indices',json('[]')) WHERE id=40`)
	check("postclose", fri, "run:2")
	cutoff = time.Date(2026, 12, 14, 15, 0, 0, 0, marketTZ)
	open := cutoff.Add(-5*time.Hour - 30*time.Minute)
	seed(50, open.Add(-time.Second), false)
	seed(51, open, false)
	check("preopen", mon, "v50")
	exec(`UPDATE analysis_run_index SET formal=0 WHERE run_id=50`)
	check("preopen", mon, "")
	stamp := open.Add(time.Hour)
	seed(60, stamp, false)
	seed(61, stamp.Add(time.Nanosecond), false)
	seed(62, stamp, false)
	exec(`UPDATE job_run SET status='running' WHERE id=62`)
	seed(63, stamp, false)
	exec(`DELETE FROM task_submission WHERE run_id=63 AND stage='market_commentary'`)
	got, err := readIntradayPrior(ctx, s, mon, stamp)
	if err != nil || got.RunID != 60 || !got.PublishedAt.Equal(stamp) || !got.AnalysisAt.Equal(stamp.Add(-time.Minute)) {
		t.Fatalf("intraday prior=%+v: %v", got, err)
	}
	check("intraday", mon, "")
}
