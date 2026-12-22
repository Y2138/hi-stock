package workbench

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestMarketForecastScoring(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	if _, err := h.store.OLAP.DB.Exec(`INSERT INTO market_instrument(id,code,kind) VALUES (70091,'000001.SH','index');
 INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,prev_close,adjustment,fetched_at,channel) VALUES
 (70091,'day','2025-01-03','2025-01-03 00:00:00+00',90,100,'none','2025-01-03 06:59:59+00','early'),
 (70091,'day','2025-01-03','2025-01-03 00:00:00+00',102,100,'none','2025-01-03 07:10:00+00','actual'),
 (70091,'day','2025-01-03','2025-01-03 00:00:00+00',105,100,'none','2025-01-03 08:00:00+00','later')`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO job_definition(id,code) VALUES (901,'market_postclose_expectation'),(902,'market_preopen_adjust')`); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []string{"partial", "late", "replay", "nonformal", "no_frozen_forecast", "partial"} {
		id := 9000 + i
		locked := "2025-01-03T09:10:00+08:00"
		if i == 1 {
			locked = "2025-01-03T09:30:00+08:00"
		}
		freeze := map[string]any{"rule": "index_close_v1", "kind": "postclose", "run_id": id, "cutoff_at": "2025-01-02T16:00:00+08:00", "locked_at": locked, "for_date": "2025-01-03", "formal": i != 3, "replay": i == 2}
		if i == 4 {
			freeze = nil
		}
		p := map[string]any{"low_pct": -1, "point_pct": 0.5, "high_pct": 1, "up_probability_pct": 75}
		indices := []any{map[string]any{"index_code": "000001.SH", "close_forecast": p}, map[string]any{"index_code": "000300.SH", "close_forecast": p}, map[string]any{"index_code": "399006.SZ", "close_forecast": map[string]any{"point_pct": 0}}}
		job := 901
		arts := "[]"
		if i == 5 {
			job = 902
			freeze["kind"] = "preopen"
			raw, _ := json.Marshal([]any{map[string]any{"kind": "preopen", "forecast_freeze": freeze, "indices": indices}})
			arts = string(raw)
		}
		if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO job_run(id,job_id,status,attempt_count,trigger_kind,formal,artifacts) VALUES(?,?,'success',1,'cron',1,?)`, id, job, arts); err != nil {
			t.Fatal(err)
		}
		if job == 901 {
			r, _ := json.Marshal(map[string]any{"forecast_freeze": freeze})
			ix, _ := json.Marshal(indices)
			if _, err := h.store.OLTP.Exec(ctx, `INSERT INTO market_analysis_result(run_id,kind,recap_json,indices_json) VALUES(?,'postclose',?,?)`, id, string(r), string(ix)); err != nil {
				t.Fatal(err)
			}
		}
		out := h.get(t, fmt.Sprintf("/api/workbench/analysis/market/runs/%d/forecast", id))
		if mapValue(t, out, "status") != expected && mapValue(t, out, "exclusion") != expected {
			t.Fatal(out)
		}
		if expected == "partial" {
			counts := asMap(mapValue(t, out, "counts"))
			for _, k := range []string{"scored", "missing_actual", "invalid_forecast", "missing_forecast"} {
				if asInt(counts[k]) != 1 {
					t.Fatal(out)
				}
			}
			score := asMap(asMap(asSlice(mapValue(t, out, "indices"))[0])["score"])
			if asInt(score["interval_score_80"]) != 12 || *asFloat(score["brier"]) != 0.0625 || *asFloat(score["absolute_error_pp"]) != 1.5 {
				t.Fatal(score)
			}
		}
	}
}
