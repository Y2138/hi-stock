package research

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

// All data is synthetic and confined to the test store. Exercise the real
// pairing and retrieval paths rather than inserting an approved validation.
func TestProspectiveHintFlow(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Setenv("HISTOCK_DISABLE_OBSERVE", "0")
	t.Setenv("HISTOCK_DISABLE_LESSON_HINTS", "0")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	start := marketDay("2025-01-02")
	lock := start.Add(-time.Hour)
	end := start.AddDate(0, 0, 70)
	code := "000001.SH"
	put := func(id int, at time.Time) MarketClaim {
		t.Helper()
		claim := MarketClaim{ID: fmt.Sprint(id), RunID: int64(id), Code: code, Kind: "postclose", ModelID: 14, AgentVersionID: 29, UpProbabilityPct: 45, PrevClose: 100, LowPct: -2, HighPct: 2, PointPct: -0.2, CutoffAt: at, FinishedAt: at.Add(time.Minute), PublishedAt: at.Add(time.Minute), ForDate: at.In(barZone).AddDate(0, 0, 1).Format(time.DateOnly)}
		body, _ := json.Marshal(claim)
		exec(`INSERT INTO job_run(id,status,formal) VALUES(?,'success',1)`, id)
		exec(`INSERT INTO research_claim VALUES(?,?,'market',?,?,?)`, claim.ID, id, claim.ForDate, claim.PublishedAt.Format(time.RFC3339Nano), string(body))
		return claim
	}
	settle := func(c MarketClaim, price float64, at time.Time) MarketOutcome {
		t.Helper()
		o := indexObservation{ok: true, n: 1, price: sql.NullFloat64{Float64: price, Valid: true}, fetched: sql.NullTime{Time: at, Valid: true}}.evaluate(c)
		if err := recordOutcome(ctx, s, c.ID, o.Status, o.FactVersion, "market.daily.v1", o, at); err != nil {
			t.Fatal(err)
		}
		return o
	}
	a := put(1, start.AddDate(0, 0, -4))
	b := put(2, start.AddDate(0, 0, -3))
	x := settle(a, 103, start.AddDate(0, 0, -2))
	y := settle(b, 99, start.AddDate(0, 0, -1))
	anchor := put(3, lock.Add(-2*time.Hour))
	exec(`INSERT INTO job_run(id,status,scope_key,formal,side_effect_policy,attempt_count) VALUES(5,'running','market_shadow',0,'none',1)`)
	rule := &Hypothesis{Code: code, Field: "probability", Min: new(40.0), Max: new(50.0), Delta: new(10.0), Rationale: "sample", Boundary: "test", Refutation: "counter", Protocol: TrialProtocol}
	z := Shadow{Scope: Scope{RunID: 5, Grant: MarketGrant, At: lock, Attempt: 1, Branch: "test"}, ModelID: 14, AgentVersion: 29, ForDate: anchor.ForDate, Finding: &Finding{Hypothesis: rule}, Recalled: map[string]CaseSet{code: {Anchor: anchor.ID, Selection: "locked", Cases: []Neighbor{{ID: a.ID, Status: x.Status, Revision: 1, Result: &x}, {ID: b.ID, Status: y.Status, Revision: 1, Result: &y}}}}}
	if err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return z.registerTrial(ctx, tx, lock) }); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO research_shadow VALUES(5,'fixture','t'); UPDATE job_run SET status='success' WHERE id=5`)
	for i := range 20 {
		day := start.AddDate(0, 0, i%10+35*(i/10))
		c := put(i+10, day.Add(16*time.Hour))
		at := day.Add(17 * time.Hour)
		if err := recordOutcome(ctx, s, c.ID, "pending", "pending", "market.daily.v1", MarketOutcome{Status: "pending"}, at); err != nil {
			t.Fatal(err)
		}
		if err := updateTrials(ctx, s, at); err != nil {
			t.Fatal(err)
		}
		settle(c, 101, day.Add(40*time.Hour))
	}
	audit := func(at time.Time) {
		t.Helper()
		if err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return auditTrials(ctx, tx, at) }); err != nil {
			t.Fatal(err)
		}
	}
	audit(end.Add(-time.Hour))
	audit(end)
	exec(`UPDATE research_watermark SET done=requested,checked_at=CURRENT_TIMESTAMP`)
	next := put(40, end.Add(16*time.Hour))
	sh := Shadow{Scope: Scope{RunID: 41, Attempt: 1, Branch: "test", Grant: MarketGrant, At: end.Add(17 * time.Hour)}, ModelID: 14, AgentVersion: 29, ForDate: next.ForDate, AllowHints: true}
	session, err := NewSession(s, sh.Scope)
	if err != nil {
		t.Fatal(err)
	}
	get := func() *LessonHint {
		t.Helper()
		set, err := session.Recall(ctx, &sh, code)
		if err != nil {
			t.Fatal(err)
		}
		return set.Lesson
	}
	if h := get(); h == nil || h.Independent != 20 || h.Delta != 10 || h.Revision != 2 {
		trials, _ := Trials(ctx, s.OLTP.Reader, end)
		t.Fatal(h, trials)
	}
	exec(`UPDATE research_watermark SET requested=requested+1`)
	if get() != nil {
		t.Fatal("backlog admitted")
	}
	exec(`UPDATE research_watermark SET done=requested`)
	if get() == nil {
		t.Fatal("validated reference not recovered after backlog")
	}
	settle(a, 101, end.Add(time.Hour))
	audit(end.Add(2 * time.Hour))
	if get() != nil {
		t.Fatal("corrected source still admitted")
	}
	if sh.Recalled[code].Lesson == nil {
		t.Fatal("original trace lost")
	}
	sh.Recalled = nil
	if get() != nil {
		t.Fatal("new recall used corrected source")
	}
}
