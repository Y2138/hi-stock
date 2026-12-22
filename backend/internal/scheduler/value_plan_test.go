package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestValuePlanAt(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	blob := func(raw string) string {
		t.Helper()
		ref, _, err := s.Blobs.Put([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	const cheap, quality, value = "价值一-便宜与预期派", "价值二-企业质量派", "A股-价值派"
	exec(`INSERT INTO job_definition(id,code,config) VALUES(1,'workbench_sector_analysis',?),(2,'workbench_value_research','{}')`, blob(`{"agents":[83,"81",82,84]}`))
	exec(`INSERT INTO agent(id,status) VALUES(81,'enabled'),(82,'enabled'),(83,'enabled'),(84,'enabled')`)
	exec(`INSERT INTO agent_preset(agent_id,preset_key,kind) VALUES(81,?,'subagent'),(82,?,'subagent'),(83,?,'subagent'),(84,'其他','subagent')`, cheap, quality, value)
	exec(`INSERT INTO agent_version(agent_id,version_no) SELECT id,1 FROM agent WHERE id BETWEEN 81 AND 84`)
	exec(`INSERT INTO market_trading_day(trade_date,is_open) VALUES
		('2026-12-04',1),('2026-12-05',0),('2026-12-06',0),('2026-12-07',1),('2026-12-08',1),('2026-12-09',1),('2026-12-10',1),('2026-12-11',1),
		('2026-12-12',0),('2026-12-13',0),('2026-12-14',1),('2026-12-16',1)`)
	check := func(day, h, m int, state, next string, keys ...string) ValuePlan {
		t.Helper()
		p, err := ValuePlanAt(ctx, s, time.Date(2026, 12, day, h-8, m, 0, 0, time.UTC))
		if err != nil || p.State != state || p.Time != "11:40" || p.CanRun != (state == "due") || p.NextDay != next || !slices.Equal(p.Presets, keys) || p.Presets == nil || p.NextPresets == nil {
			t.Fatalf("day %d: %+v err=%v", day, p, err)
		}
		return p
	}
	check(6, 23, 0, "closed", "2026-12-07")
	check(7, 11, 39, "upcoming", "2026-12-08", value)
	check(8, 11, 40, "due", "2026-12-09", cheap)
	check(9, 14, 30, "due", "2026-12-11", value)
	check(10, 12, 0, "idle", "2026-12-11")
	check(11, 12, 0, "due", "2026-12-14", cheap, quality, value)
	check(14, 14, 0, "due", "", value)
	check(15, 14, 0, "unknown", "")
	check(16, 14, 0, "unknown", "")
	exec(`UPDATE market_trading_day SET is_open=0 WHERE trade_date BETWEEN '2026-12-07' AND '2026-12-08'`)
	if p := check(7, 12, 0, "closed", "2026-12-09"); !slices.Equal(p.NextPresets, []string{cheap, value}) {
		t.Fatal(p)
	}
	check(9, 12, 0, "due", "2026-12-11", cheap, value)
	exec(`UPDATE market_trading_day SET is_open=0 WHERE trade_date='2026-12-11'`)
	check(14, 12, 0, "due", "", cheap, quality, value)
	exec(`UPDATE market_trading_day SET is_open=0 WHERE trade_date IN ('2026-12-09','2026-12-10')`)
	check(14, 12, 0, "due", "", value)
	exec(`UPDATE market_trading_day SET is_open=1 WHERE trade_date='2026-12-11'`)
	exec(`UPDATE agent SET status='disabled' WHERE id=82`)
	exec(`UPDATE job_definition SET config='{"agents":[81,82,84]}' WHERE id=1`)
	check(11, 15, 0, "due", "", cheap)
	exec(`UPDATE agent SET status='enabled' WHERE id=82`)
	planned := blob(`{"value_planned":true}`)
	partial := blob(`[{"kind":"value_branch","preset":"价值一-便宜与预期派","status":"completed"},{"kind":"value_branch","preset":"价值二-企业质量派","status":"failed"}]`)
	qualityDone := `[{"kind":"value_branch","preset":"价值二-企业质量派","status":"completed"}]`
	exec(`INSERT INTO job_run(job_id,target_date,formal,status,run_snapshot,artifacts) VALUES
		(2,'2026-12-11',0,'success','{}',?),(2,'2026-12-11',0,'running',?,?),(2,'2026-12-11',0,'partial',?,?)`, qualityDone, planned, qualityDone, planned, partial)
	check(11, 15, 0, "due", "", quality)
	exec(`UPDATE job_run SET status='success' WHERE status='running'`)
	check(11, 15, 0, "done", "")
}

func TestValueIndependentCron(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const cheap = "价值一-便宜与预期派"
	const config = `{"value_independent":true,"agents":["81","82"],"value_split":{"effective_day":"2026-12-08"}}`
	exec(`INSERT INTO job_definition(id,code,enabled,cron,config) VALUES (1,'workbench_sector_analysis',0,NULL,'{"agents":[83]}'), (2,?,1,?,'{}')`, ValueResearchJobCode, ValueResearchCron)
	exec(`INSERT INTO agent(id,status) VALUES(81,'enabled'),(82,'enabled'),(83,'enabled')`)
	exec(`INSERT INTO agent_preset(agent_id,preset_key,kind) VALUES(81,?,'subagent'),(82,'价值二-企业质量派','subagent'),(83,'A股-价值派','subagent')`, cheap)
	exec(`INSERT INTO agent_version(agent_id,version_no) SELECT id,1 FROM agent WHERE id BETWEEN 81 AND 83`)
	exec(`INSERT INTO market_trading_day(trade_date,is_open) VALUES ('2026-12-07',1),('2026-12-08',1),('2026-12-09',1),('2026-12-10',1),('2026-12-11',0)`)
	s := New(store)
	defer s.Stop()
	now := time.Date(2026, 12, 8, 3, 40, 37, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetOnComplete(func(context.Context, string, int64, string, string, string, map[string]any) {
		t.Error("value notification")
	})
	s.Register(ValueResearchJobCode, func(ctx context.Context, id int64, input map[string]any) (string, error) {
		formal := input["formal"] == true
		p, err := ValuePlanForRun(ctx, store, now, formal)
		if err != nil || !p.CanRun || !slices.Equal(p.Presets, []string{cheap}) {
			t.Error(p, err)
		}
		exec(`UPDATE job_run SET artifacts='[{"kind":"value_branch","preset":"价值一-便宜与预期派","status":"completed"}]' WHERE id=?`, id)
		return "", nil
	})
	cron := func() error {
		_, err := s.Trigger(ctx, ValueResearchJobCode, map[string]any{"trigger_kind": "cron", "scheduled_for": now.Truncate(time.Minute).Format(time.RFC3339)})
		return err
	}
	reject := func() {
		t.Helper()
		if err := cron(); !errors.Is(err, ErrValuePlanUnavailable) {
			t.Fatal(now, err)
		}
	}
	reject()
	exec(`UPDATE job_definition SET config=? WHERE id=2`, config)
	exec(`UPDATE job_definition SET config='invalid sector config' WHERE id=1`)
	p, err := ValuePlanAt(ctx, store, now)
	if err != nil || !p.Enabled || !p.Independent || len(p.Members) != 3 || p.Members[0] != (ValuePlanMember{"81", cheap, true, "周二、周五"}) || p.Members[2].Enabled {
		t.Fatal(p, err)
	}
	for _, day := range []int{9, 10, 11, 14} {
		now = time.Date(2026, 12, day, 3, 40, 0, 0, time.UTC)
		reject()
	}
	now = time.Date(2026, 12, 8, 3, 41, 0, 0, time.UTC)
	reject()
	now = now.Add(-time.Minute)
	exec(`UPDATE job_definition SET config=json_set(config,'$.value_split.effective_day','2026-12-09') WHERE id=2`)
	reject()
	if p, err := ValuePlanAt(ctx, store, now); err != nil || p.State != "idle" || p.EffectiveDay != "2026-12-09" || len(p.Presets) != 0 || p.CanRun {
		t.Fatal(p, err)
	}
	exec(`UPDATE job_definition SET config=?,enabled=0 WHERE id=2`, config)
	reject()
	exec(`UPDATE job_definition SET enabled=1 WHERE id=2`)
	if _, err := s.Trigger(ctx, ValueResearchJobCode, map[string]any{"planned": true}); err != nil {
		t.Fatal(err)
	}
	if p, err := ValuePlanAt(ctx, store, now); err != nil || p.State != "due" || p.CanRun || !slices.Equal(p.Presets, []string{cheap}) {
		t.Fatal(p, err)
	}
	// An active manual job must not absorb the scheduler's official occurrence.
	release := make(chan struct{})
	defer close(release)
	s.WrapHandler(func(h JobHandler) JobHandler {
		return func(ctx context.Context, id int64, input map[string]any) (string, error) {
			if input["formal"] == false {
				<-release
				return "", nil
			}
			return h(ctx, id, input)
		}
	})
	if _, err := s.Trigger(ctx, ValueResearchJobCode, map[string]any{"async": true}); err != nil {
		t.Fatal(err)
	}
	if err := cron(); err != nil {
		t.Fatal(err)
	}
	reject()
	var raw string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT run_snapshot FROM job_run WHERE formal=1 AND trigger_kind='cron' AND session_phase='intraday' AND side_effect_policy='none' AND scheduled_for='2026-12-08T03:40:00Z'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(raw), &snap); err != nil || snap["formal"] != true || snap["value_planned"] != true || snap["trigger_kind"] != "cron" || snap["scheduled_for"] != "2026-12-08T03:40:00Z" || !slices.Equal(snap["value_presets"].([]any), []any{cheap}) {
		t.Fatal(raw, err)
	}
	exec(`UPDATE job_run SET artifacts=NULL WHERE formal=1`)
	if err := cron(); !errors.Is(err, errCronAlreadyClaimed) {
		t.Fatal(err)
	}
	var n int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM job_run`).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}
