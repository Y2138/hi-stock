package scheduler

import (
	"testing"

	"hi-stock/backend/internal/storage"
)

func TestDependenciesUseFactsAndDoNotBlockOptionalInputs(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := New(store)
	defer s.Stop()
	const day = "2026-12-08"
	assertReady := func(code string, want bool) {
		t.Helper()
		ready, gaps := s.CheckDependencies(ctx, code, day)
		if ready != want {
			t.Fatalf("%s ready=%v gaps=%v", code, ready, gaps)
		}
	}
	assertReady("market_preopen_adjust", true)
	assertReady("workbench_watch_daily", true)
	assertReady("market_postclose_expectation", false)
	if err := PublishDataReadiness(ctx, store, day, "facts", true, 5, nil, nil, 0, "fixture"); err != nil {
		t.Fatal(err)
	}
	assertReady("market_postclose_expectation", true)
	assertReady("market_postclose_review", true)
	assertReady("workbench_sector_analysis", false)
	// Datasource pulls publish into data_job_run, agent runs into job_run.
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code,job_type) VALUES(1,'data_market_catalog','datasource')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO data_job_run(job_id,job_code,target_date,status,created_at,updated_at) VALUES(1,'data_market_catalog','2026-12-01','success','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	assertReady("workbench_collect_daily", true)
	if _, err := store.OLTP.Exec(ctx, `UPDATE data_job_run SET target_date='2026-11-30'`); err != nil {
		t.Fatal(err)
	}
	assertReady("workbench_collect_daily", false)
	if _, err := store.OLTP.Exec(ctx, `UPDATE data_job_run SET target_date='2026-12-08',status='partial'`); err != nil {
		t.Fatal(err)
	}
	assertReady("workbench_collect_daily", false)
	if _, err := store.OLTP.Exec(ctx, `UPDATE data_job_run SET status='success'`); err != nil {
		t.Fatal(err)
	}
	assertReady("workbench_collect_daily", true)
	// A datasource success in job_run must not satisfy the gate anymore.
	if _, err := store.OLTP.Exec(ctx, `DELETE FROM data_job_run`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(job_id,target_date,status,formal) VALUES(1,'2026-12-08','success',1)`); err != nil {
		t.Fatal(err)
	}
	assertReady("workbench_collect_daily", false)
}
