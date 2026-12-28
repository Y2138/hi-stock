package research

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestMarketClaimProjection(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, v ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, v...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_definition(id,code) VALUES(321,'market_postclose_expectation'),(322,'market_preopen_adjust')`)
	base := "2026-12-22"
	day := "2026-12-23"
	ref := "market_bar:000001.SH:" + base
	cutoff := marketDay(base).Add(17 * time.Hour)
	now := marketDay(day).Add(18 * time.Hour)
	claim := map[string]any{"index_code": "000001.SH", "close_forecast": map[string]any{"point_pct": -0.2, "low_pct": -1, "high_pct": 0.6, "up_probability_pct": 40}, "facts_refs": []string{ref}, "evidence_refs": []string{"source:1"}}
	facts := []any{map[string]any{"code": "000001.SH", "date": base, "freq": "day", "ref": ref, "close": 100, "available_at": cutoff}}
	for i := 1; i <= 9; i++ {
		kind, target, job := "postclose", base, 321
		if i == 2 {
			kind, target, job = "preopen", day, 322
		}
		published := cutoff.Add(time.Minute)
		if i == 2 {
			published = marketDay(day).Add(9 * time.Hour)
		}
		if i == 3 {
			published = marketDay(day).Add(9*time.Hour + 30*time.Minute)
		}
		freeze := map[string]any{"kind": kind, "run_id": i, "snapshot_id": i, "for_date": day, "formal": true, "rule": "index_close_v1", "model_id": 1, "agent_version_id": 2, "cutoff_at": cutoff, "locked_at": published, "replay": i == 4}
		if i == 8 {
			delete(freeze, "cutoff_at")
		}
		indices := []any{claim, map[string]any{"index_code": "399006.SZ", "trend_summary": "涨幅预计2%"}}
		if i == 5 {
			indices = append(indices, claim)
		}
		if i == 6 {
			indices = []any{map[string]any{"index_code": "000001.SH", "facts_refs": []string{ref}, "close_forecast": map[string]any{"point_pct": 0, "low_pct": -1, "high_pct": 2}}}
		}
		if i == 9 {
			indices = []any{map[string]any{"index_code": "000001.SH", "trend_summary": "预计涨幅0.3%，上限2%，下限-2%"}}
		}
		env := map[string]any{"formal": true, "artifact_class": "formal", "for_date": day, "forecast_freeze": freeze, "kind": kind, "indices": indices, "facts": facts, "index_values": facts}
		artifact, _ := json.Marshal([]any{env})
		blob, _, err := s.Blobs.Put(artifact)
		if err != nil {
			t.Fatal(err)
		}
		stamp := published.Format(time.RFC3339Nano)
		exec(`INSERT INTO job_run(id,job_id,formal,trigger_kind,attempt_count,status,side_effect_policy,target_date,finished_at,evidence_cutoff_at,snapshot_id,artifacts) VALUES(?,?,1,'cron',1,'success','full',?,?,?,?,?)`, i, job, target, stamp, cutoff.Format(time.RFC3339Nano), i, blob)
		exec(`INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,trigger_kind,snapshot_id,formal,status,published_at) VALUES(?,'market',?,?,?,'cron',?,?,'partial',?)`, i, kind, target, day, i, i != 7, stamp)
		exec(`INSERT INTO analysis_snapshot(id,run_id,domain,trade_date,for_date,complete,digest_sha256) VALUES(?,?,'market',?,?,1,?)`, i, i, base, day, strings.Repeat("a", 64))
		if kind == "postclose" {
			meta, _ := json.Marshal(env)
			list, _ := json.Marshal(indices)
			exec(`INSERT INTO market_analysis_result(run_id,kind,recap_json,indices_json) VALUES(?,'postclose',?,?)`, i, string(meta), string(list))
		}
	}
	parsed, cursor, err := ReadMarketClaims(ctx, s, 0, 1, now)
	if err != nil || cursor != 1 || len(parsed) != 1 || parsed[0].BaseRef != ref || parsed[0].PrevClose != 100 || parsed[0].Kind != "postclose" || parsed[0].EvidenceRefs[0] != "source:1" {
		t.Fatal(err, cursor, parsed)
	}
	next, cursor, err := ReadMarketClaims(ctx, s, cursor, 100, now)
	if err != nil || cursor != 9 || len(next) != 1 || next[0].Kind != "preopen" || next[0].ID == parsed[0].ID {
		t.Fatal(err, cursor, next)
	}
	early, _, err := ReadMarketClaims(ctx, s, 0, 100, cutoff)
	if err != nil || len(early) != 0 {
		t.Fatal(err, early)
	}
	// A fully registered run is skipped before resolving artifacts. A lower
	// run number becoming eligible later must still be found independently.
	exec(`INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES ('a',2,'market',?1,'','{}'),('b',2,'market',?1,'','{}'),('c',2,'market',?1,'','{}'),('d',2,'market',?1,'','{}')`, day)
	left, _, err := readMarketClaims(ctx, s, 0, 100, now, true)
	if err != nil || len(left) != 1 || left[0].RunID != 1 {
		t.Fatal(err, left)
	}
	all, _, err := ReadMarketClaims(ctx, s, 0, 100, now)
	if err != nil || len(all) != 2 {
		t.Fatal(err, all)
	}
}

func TestMarketClaimRevision(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.OLAP.DB
	exec := func(q string, v ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, v...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'000001.SH','index','2026-01-01T00:00:00Z');INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-22',true,'2026-12-01T00:00:00Z'),('2026-12-23',true,'2026-12-01T00:00:00Z')`)
	due := marketDay("2026-12-23").Add(15 * time.Hour)
	prior := due.Add(-22 * time.Hour)
	c := MarketClaim{Code: "000001.SH", BaseDate: "2026-12-22", ForDate: "2026-12-23", PrevClose: 100, CutoffAt: prior, PublishedAt: prior, LockedAt: prior, FinishedAt: prior, PointPct: 1, LowPct: -1, HighPct: 2, UpProbabilityPct: 60}
	add := func(delta time.Duration, close float64) {
		exec(`INSERT INTO market_bar(instrument_id,bar_date,bar_time,freq,channel,adjustment,close,prev_close,fetched_at) VALUES(1,'2026-12-23','2026-12-23T00:00:00Z','day','hithink','none',?,500,?)`, close, due.Add(delta))
	}
	check := func(d time.Duration, status string) MarketOutcome {
		t.Helper()
		o, err := ObserveMarketClaim(ctx, db, c, due.Add(d))
		if err != nil || o.Status != status {
			t.Fatal(err, o)
		}
		return o
	}
	add(-time.Minute, 110)
	add(time.Minute, 102)
	add(2*time.Minute, 99)
	add(3*time.Minute, 97)
	add(90*time.Second, 102)
	check(-time.Second, "pending")
	missing := check(0, "unknown")
	if missing.ActualPct != nil || missing.FactVersion == "" {
		t.Fatal(missing)
	}
	first := check(time.Minute, "supported")
	if again := check(90*time.Second, "supported"); again.FactVersion != first.FactVersion {
		t.Fatal("unchanged close recounted")
	}
	if *first.ActualPct != 2 || *first.ErrorPct != 1 || math.Abs(*first.Brier-.16) > 1e-9 {
		t.Fatal(first)
	}
	second := check(2*time.Minute, "mixed")
	contrast := c
	contrast.PointPct = -1
	other := c
	other.Code = "000300.SH"
	future := c
	future.ForDate = "2026-12-24"
	group, err := observeMarketBatch(ctx, db, []MarketClaim{c, future, contrast, other}, due.Add(2*time.Minute))
	if err != nil || len(group) != 4 || group[0].FactVersion != second.FactVersion || group[1].Status != "pending" || group[2].Status != "supported" || group[3].Reason != "missing_close" {
		t.Fatal(err, group)
	}
	third := check(3*time.Minute, "refuted")
	if first.FactVersion == second.FactVersion || third.FactVersion == second.FactVersion || *third.DirectionHit || *third.IntervalHit || math.Abs(*third.Brier-.36) > 1e-9 {
		t.Fatal(first, second, third)
	}
	add(3*time.Minute, 97)
	if v := check(time.Hour, "refuted"); v.FactVersion != third.FactVersion {
		t.Fatal(v)
	}
	add(3*time.Minute, 96)
	if v := check(time.Hour, "unknown"); v.Reason != "conflicting_close" {
		t.Fatal(v)
	}
	add(4*time.Minute, 0)
	if v := check(time.Hour, "unknown"); v.Reason != "invalid_close" {
		t.Fatal(v)
	}
	exec(`UPDATE market_trading_day SET is_open=false WHERE trade_date='2026-12-23'`)
	if v := check(time.Hour, "unknown"); v.Reason != "calendar_unverified" {
		t.Fatal(v)
	}
	c.FinishedAt = due.Add(-5*time.Hour - 30*time.Minute)
	if _, err := ObserveMarketClaim(ctx, db, c, due); err == nil {
		t.Fatal("accepted late publication")
	}
	exec(`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-18',true,'2026-12-01T00:00:00Z'),('2026-12-21',true,'2026-12-01T00:00:00Z');UPDATE market_bar SET bar_time='2026-12-21T00:00:00Z',bar_date='2026-12-21'`)
	c.BaseDate = "2026-12-18"
	c.ForDate = "2026-12-21"
	prior = marketDay(c.BaseDate).Add(19 * time.Hour)
	c.CutoffAt, c.PublishedAt, c.LockedAt, c.FinishedAt = prior, prior, prior, prior
	check(time.Minute, "supported")
	exec(`DELETE FROM market_trading_day WHERE trade_date='2026-12-21'`)
	c.ForDate = "2026-12-22"
	if v := check(time.Minute, "unknown"); v.Reason != "calendar_unverified" {
		t.Fatal(v)
	}
}
