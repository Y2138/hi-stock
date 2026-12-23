package executor

import (
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestIntradayReview(t *testing.T) {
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
	const day = "2026-12-14"
	end := time.Date(2026, 12, 14, 15, 0, 0, 0, marketTZ)
	exec(`INSERT INTO job_definition(id,code,name) VALUES (1,'market_postclose_expectation','盘中')`)
	for i, before := range []time.Duration{time.Hour, 0, 4*time.Hour - time.Nanosecond, 2 * time.Hour} {
		stamp := end.Add(-before).UTC().Format(time.RFC3339Nano)
		exec(`INSERT INTO job_run(id,job_id,target_date,status,finished_at) VALUES (?,1,?,'success',?)`, i+1, day, stamp)
		exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,session_phase,formal,status,published_at,analysis_at) VALUES (?,'market','intraday',?,?,'intraday',0,'complete',?,?)`, i+1, day, day, stamp, stamp)
		var indices []any
		for j, code := range marketCore {
			c := map[string]any{"index_code": code, "scenarios": []any{testMarketScenario("bull", 25), testMarketScenario("base", 50), testMarketScenario("bear", 25)}}
			if i == 0 {
				c["close_forecast"] = map[string]any{"low_pct": -1, "high_pct": 1}
			}
			indices = append(indices, c)
			exec(`INSERT INTO task_submission(run_id,task_code,branch_id,agent_version_id,stage,schema_version,version_no,content,received_at) VALUES (?,'market_postclose_expectation','main',1,'market_conclusion',?,?,?,?)`, i+1, marketSubmissionSchema, j+1, marketJSONString(c), stamp)
		}
		exec(`INSERT INTO task_submission(run_id,task_code,branch_id,agent_version_id,stage,schema_version,version_no,content,received_at) VALUES (?,'market_postclose_expectation','main',1,'market_commentary',?,1,'{"summary":"盘面"}',?)`, i+1, marketSubmissionSchema, stamp)
		exec(`INSERT INTO market_analysis_result(run_id,kind,indices_json) VALUES (?,'intraday',?)`, i+1, marketJSONString(indices))
	}
	code := marketCore[0]
	ret, low := 1.0000000000000009, 60.0
	f := marketFacts{TradeDate: day, AsOf: end, Cutoff: end, Indices: []marketBar{{Code: code, Date: day, At: end, Return: &ret, Low: &low}}}
	for mins, v := range map[int]float64{210: 70, 90: 90, 60: 95, 30: 98, -30: 50} {
		f.Intraday = append(f.Intraday, marketBar{Code: code, Date: day, Freq: "30m", At: end.Add(-time.Duration(mins) * time.Minute).UTC(), Low: &v, Close: 100})
	}
	rows := intradayReview(ctx, s, f)
	if len(rows) != 2*len(marketCore) {
		t.Fatalf("got %d rows", len(rows))
	}
	a, z := rows[0], rows[len(marketCore)]
	if a.RunID != 3 || a.Expected != 4 || a.Covered != 3 || a.Low == nil || *a.Low != 90 || a.LowPct != nil || a.Forecast != nil || a.Position != "" {
		t.Fatalf("first: %+v", a)
	}
	if z.RunID != 1 || z.Main.Key != "base" || z.Position != "区间内" || z.Covered != 1 || z.Expected != 2 || z.LowPct == nil || *z.LowPct < -2.01 || *z.LowPct > -1.99 {
		t.Fatalf("last: %+v", z)
	}
	f.Cutoff = end.Add(-time.Nanosecond)
	if intradayReview(ctx, s, f) != nil {
		t.Fatal("pre-close evidence exposed")
	}
}
