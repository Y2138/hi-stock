package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestIncrementalObservation(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	day := marketDay("2026-12-23")
	prior := day.Add(-6 * time.Hour)
	c := MarketClaim{ID: "forecast", RunID: 8, Kind: "postclose", Code: "000001.SH", BaseDate: "2026-12-22", ForDate: "2026-12-23", PrevClose: 100, CutoffAt: prior, PublishedAt: prior, LockedAt: prior, FinishedAt: prior, PointPct: 1, LowPct: -1, HighPct: 2, UpProbabilityPct: 60}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_run(id,status,formal) VALUES(8,'success',1),(15,'running',0)`)
	exec(`INSERT INTO research_claim VALUES('forecast',8,'market','2026-12-23',?,?)`, prior.Format(time.RFC3339Nano), string(raw))
	var trialSet string
	check := func(at time.Time, revision int, want string) {
		t.Helper()
		if err := reconcile(ctx, s, at, &trialSet); err != nil {
			t.Fatal(err)
		}
		var got int
		var status string
		if err := s.OLTP.Reader.QueryRow(`SELECT revision,status FROM research_outcome WHERE claim_id='forecast' ORDER BY revision DESC LIMIT 1`).Scan(&got, &status); err != nil || got != revision || status != want {
			t.Fatal(err, got, status)
		}
	}
	check(day.Add(time.Hour), 1, "pending")
	// A plan created after the last observation must be paired before the open
	// even though no market claim has changed. Simulate a distinct source.
	source := c
	source.ID = "source"
	source.Code = "000300.SH"
	raw, err = json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO research_claim VALUES('source',8,'market','2026-12-23',?,?)`, prior.Format(time.RFC3339Nano), string(raw))
	pending := MarketOutcome{Status: "pending", Reason: "before_close"}
	if err := recordOutcome(ctx, s, "source", "pending", "", "market.daily.v1", pending, prior); err != nil {
		t.Fatal(err)
	}
	var version string
	if err := s.OLTP.Reader.QueryRow(`SELECT fact_version FROM research_outcome WHERE claim_id='source'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		return createTrial(ctx, tx, trialScope(c), shrinkMethod, trialSource{ID: "source", Version: version}, prior.AddDate(0, 0, -1))
	}); err != nil {
		t.Fatal(err)
	}
	check(day.Add(2*time.Hour), 1, "pending")
	var pairs int
	if err := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM research_pair WHERE claim_id='forecast'`).Scan(&pairs); err != nil || pairs != 1 {
		t.Fatal(err, pairs)
	}
	exec(`UPDATE job_run SET status='success',finished_at='2026-12-23T02:00:00Z' WHERE id=15`)
	check(day.Add(10*time.Hour), 1, "pending")
	check(day.Add(16*time.Hour), 2, "unknown")
	duck := func(q string) {
		t.Helper()
		if _, err := s.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	duck(`INSERT INTO market_instrument(id,code,kind,created_at) VALUES(1,'000001.SH','index','2026-01-01T00:00:00Z');INSERT INTO market_trading_day(trade_date,is_open,fetched_at) VALUES ('2026-12-22',true,'2026-12-01T00:00:00Z'),('2026-12-23',true,'2026-12-01T00:00:00Z');INSERT INTO market_bar(instrument_id,bar_date,bar_time,freq,channel,adjustment,close,fetched_at) VALUES(1,'2026-12-23','2026-12-23T00:00:00Z','day','hithink','none',101,'2026-12-23T07:01:00Z')`)
	check(day.Add(17*time.Hour), 3, "supported")
	duck(`UPDATE market_bar SET close=96`)
	check(day.Add(18*time.Hour), 4, "refuted")
	check(day.Add(19*time.Hour), 4, "refuted")
}

func TestObservationRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	day := now.In(barZone).Format(time.DateOnly)
	next := now.In(barZone).AddDate(0, 0, 1).Format(time.DateOnly)
	// Simulate an after-close admission independently of the test runner's clock.
	if now.In(barZone).Hour() < 15 {
		day = now.In(barZone).AddDate(0, 0, -1).Format(time.DateOnly)
		next = now.In(barZone).Format(time.DateOnly)
	}
	at := marketDay(day).Add(16 * time.Hour).UTC()
	scope := Scope{RunID: 601, Attempt: 1, At: at, Branch: "trend", Grant: TrendGrant}
	_, err = store.OLTP.Exec(ctx, `INSERT INTO job_run(id,attempt_count,status,scope_key,formal,side_effect_policy) VALUES(601,1,'running','trend_shadow',0,'none')`)
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{scope: scope, store: store, entries: map[string]Evidence{}}
	for _, r := range []struct{ kind, code, adjust string }{{"stock", "600001.SH", "forward"}, {"index", "000001.SH", "none"}} {
		_, err := s.save(ctx, Evidence{Request: &BarRequest{Kind: r.kind, Adjustment: r.adjust, Dataset: "daily_bars"}}, Table{Columns: []string{"code", "kind", "bar_date"}, Rows: [][]any{{r.code, r.kind, day}}}, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.save(ctx, Evidence{Analysis: &Analysis{}}, Table{Columns: []string{"code", "n"}, Rows: [][]any{{"600001.SH", 1}}}, now)
	if err != nil {
		t.Fatal(err)
	}
	sh := Shadow{Scope: scope, Evidence: s.Manifest(), ForDate: next}
	f := Finding{Conclusion: "a", Population: "b", Counterexample: "c", Invalidation: "d", Gaps: "e", Handles: []string{p.Handle}, Forecast: &Forecast{Handle: p.Handle, Code: "600002.SH", Benchmark: "000001.SH", Direction: "outperform"}}
	if s.Submit(&sh, f) == nil {
		t.Fatal("unseen stock accepted")
	}
	f.Forecast.Code = "600001.SH"
	f.Conclusion = "样本 {{1}}"
	f.Citations = []Citation{{Handle: p.Handle, Row: new(0), Column: "n", Value: new(json.Number("1"))}}
	if err := s.Submit(&sh, f); err != nil {
		t.Fatal(err)
	}
	if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return sh.registerForecast(ctx, tx, at.Add(time.Minute)) }); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_run SET status='success',finished_at='test' WHERE id=601`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := range 2 {
		if err := Reconcile(ctx, store, at.Add(time.Duration(3+i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var requested, done, count int
	var status string
	if err := store.OLTP.Reader.QueryRow(`SELECT requested,done,(SELECT count(*) FROM research_outcome),(SELECT status FROM research_outcome LIMIT 1) FROM research_watermark`).Scan(&requested, &done, &count, &status); err != nil || requested != 1 || done != 1 || count != 1 || status != "pending" {
		t.Fatal(err, requested, done, count, status)
	}
	for i, v := range []string{"a", "b", "b", "a"} {
		if err := recordOutcome(ctx, store, "trend:601", "supported", v, "v1", v, at.Add(time.Duration(i+5)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.OLTP.Reader.QueryRow(`SELECT count(*) FROM research_outcome`).Scan(&count); err != nil || count != 4 {
		t.Fatal(err, count)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if Reconcile(cancelled, store, now) == nil {
		t.Fatal("cancel ignored")
	}
}
