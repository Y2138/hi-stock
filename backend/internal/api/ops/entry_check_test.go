package ops

import (
	"context"
	"testing"
	"time"

	"hi-stock/backend/internal/scheduler"
)

func TestEntryCheckRegistrationAndManualScope(t *testing.T) {
	const code = scheduler.EntryCheckJobCode
	const path = "/api/jobs/" + code + "/trigger"
	calls := 0
	h := newTestAPI(t, Hooks{TriggerJob: func(_ context.Context, job string, input map[string]any) (any, error) {
		calls++
		if job != code || input["formal"] != false || input["side_effect_policy"] != "none" || input["trigger_kind"] != "manual" {
			t.Fatal(job, input)
		}
		if calls == 1 && input["code"] != nil || calls == 2 && input["code"] != "000001.SZ" {
			t.Fatal(input)
		}
		if calls == 3 {
			return nil, scheduler.ErrEntryCheckUnavailable
		}
		if calls == 4 && input["review"] != true {
			t.Fatal(input)
		}
		return map[string]any{"run_id": 1}, nil
	}})
	status, raw := requestJSON(t, h.mux, "POST", "/api/tasks/register", nil)
	requireStatus(t, status, 201, raw)
	_, raw = requestJSON(t, h.mux, "GET", "/api/jobs?group=scheduled", nil)
	job := findByCode(t, asSlice(t, raw), code)
	if job["category"] != "entry" || job["enabled"] != true || job["trading_day_only"] != true || job["historical_run"] != false || job["cron"] != scheduler.EntryCheckCron {
		t.Fatal(job)
	}
	execSQL(t, h.store, `INSERT INTO market_trading_day(trade_date,is_open) VALUES ('2026-12-22',1),('2026-12-23',0),('2026-12-24',1)`)
	slots, err := (&API{store: h.store}).nextEntryChecks(t.Context(), time.Date(2026, 12, 22, 9, 59, 0, 0, shanghaiLocation()))
	if err != nil || len(slots) != 3 || slots[0].Format("15:04") != "10:30" || slots[1].Format("15:04") != "14:00" || slots[2].Format("02 15:04") != "24 10:30" {
		t.Fatal(slots, err)
	}
	for _, body := range []map[string]any{{"code": ""}, {"code": nil}, {"code": "000001"}, {"formal": true}, {"target_date": "2000-02-02"}, {"trigger_kind": "cron"}, {"rerun": true}} {
		status, raw = requestJSON(t, h.mux, "POST", path, body)
		requireStatus(t, status, 400, raw)
	}
	for _, body := range []map[string]any{{}, {"code": "000001.SZ"}} {
		status, raw = requestJSON(t, h.mux, "POST", path, body)
		requireStatus(t, status, 202, raw)
	}
	status, raw = requestJSON(t, h.mux, "POST", path, map[string]any{})
	requireStatus(t, status, 409, raw)
	status, raw = requestJSON(t, h.mux, "POST", path, map[string]any{"review": true})
	requireStatus(t, status, 202, raw)
	status, raw = requestJSON(t, h.mux, "POST", path, map[string]any{"review": true, "code": "000001.SZ"})
	requireStatus(t, status, 400, raw)
}
