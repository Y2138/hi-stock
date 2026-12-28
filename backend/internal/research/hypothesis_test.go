package research

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestAITrialIsProspectiveAndWithdrawnOnCorrection(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lock := time.Now().UTC()
	start := marketDay(lock.In(barZone).Format(time.DateOnly)).AddDate(0, 0, 1)
	code := "000001.SH"
	exec := func(q string, args ...any) {
		if _, err := store.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	set := CaseSet{Anchor: "3", Selection: "fixed"}
	for i := 1; i <= 4; i++ {
		id := fmt.Sprint(i)
		at := start.AddDate(0, 0, i-4).Add(16 * time.Hour)
		if i == 3 {
			at = lock.Add(-time.Hour)
		}
		c := MarketClaim{ID: id, RunID: int64(i), Kind: "postclose", Code: code, ModelID: 14, AgentVersionID: 29, CutoffAt: at, FinishedAt: at, ForDate: at.In(barZone).AddDate(0, 0, 1).Format(time.DateOnly), UpProbabilityPct: 55}
		raw, _ := json.Marshal(c)
		exec(`INSERT INTO job_run(id,status,formal) VALUES(?,'success',1)`, i)
		exec(`INSERT INTO research_claim VALUES(?,?,'market',?,?,?)`, id, i, c.ForDate, at.Format(time.RFC3339Nano), string(raw))
		o := MarketOutcome{Status: "pending", FactVersion: "v1"}
		if i < 3 {
			o.AvailableAt = at
			o.Status = "supported"
			o.ActualPct = new(1.0)
			if i == 1 {
				o.Status = "refuted"
				o.ActualPct = new(-1.0)
			}
			set.Cases = append(set.Cases, Neighbor{ID: id, Status: o.Status, Revision: 1, Result: &o})
		}
		if err := recordOutcome(ctx, store, id, o.Status, "v1", "test", o, at); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_run(id,status,scope_key,formal,side_effect_policy,attempt_count) VALUES(5,'running','market_shadow',0,'none',1)`)
	h := Hypothesis{Code: code, Rationale: "test", Boundary: "test", Refutation: "test", Field: "probability", Min: new(51.0), Max: new(60.0), Delta: new(-4.0)}
	sh := Shadow{Scope: Scope{RunID: 5, Branch: "market", Grant: MarketGrant, At: lock, Attempt: 1}, ForDate: lock.Add(-time.Hour).In(barZone).AddDate(0, 0, 1).Format(time.DateOnly), Recalled: map[string]CaseSet{code: set}, ModelID: 14, AgentVersion: 29, Finding: &Finding{Hypothesis: &h}}
	if _, err := sh.hypothesisSource(&h); err == nil {
		t.Fatal("legacy unconfirmed protocol accepted")
	}
	h.Protocol = TrialProtocol
	sh.Finding.CaseUses = []CaseUse{{ID: "1", Decision: "adopt", Reason: "a", Impact: "b"}, {ID: "2", Decision: "reject", Reason: "a", Impact: "b"}}
	if err := sh.Save(ctx, store); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE job_run SET status='success',session_phase='postclose' WHERE id=5`)
	links, err := CaseLinks(ctx, store.OLTP.Reader, "", 5)
	if err != nil || len(links) != 2 || links[0].State != "current" {
		t.Fatal(links, err)
	}
	exec(`DELETE FROM research_case_link WHERE run_id=5`)
	for range 2 {
		if err := restoreCaseLinks(ctx, store); err != nil {
			t.Fatal(err)
		}
	}
	at := start.Add(18 * time.Hour)
	for range 2 {
		if err := updateTrials(ctx, store, at); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var id string
	var p float64
	if err := store.OLTP.Reader.QueryRow(`SELECT count(*),max(claim_id),max(shadow_pct) FROM research_pair`).Scan(&n, &id, &p); err != nil || n != 1 || id != "4" || p != 51 {
		t.Fatal(err, n, id, p)
	}
	trials, err := Trials(ctx, store.OLTP.Reader, at)
	if err != nil || len(trials) != 1 || trials[0].Origin != 5 || trials[0].Validation.Pending != 1 {
		t.Fatal(trials, err)
	}
	for _, change := range []struct{ set, restore string }{
		{"shadow_pct=52", "shadow_pct=51"}, {"baseline_pct=54", "baseline_pct=55"}, {"claim_id='3'", "claim_id='4'"}, {"decided_at='bad'", "decided_at='" + at.UTC().Format(time.RFC3339Nano) + "'"},
	} {
		exec(`UPDATE research_pair SET ` + change.set)
		bad, err := Trials(ctx, store.OLTP.Reader, at)
		if err != nil || bad[0].Validation.State != "suspended" || bad[0].Validation.Independent != 0 {
			t.Fatal(change, bad, err)
		}
		exec(`UPDATE research_pair SET ` + change.restore)
	}
	restored, err := Trials(ctx, store.OLTP.Reader, at)
	if err != nil || restored[0].Validation.Pending != 1 {
		t.Fatal(restored, err)
	}
	if err := recordOutcome(ctx, store, "2", "unknown", "bad", "test", MarketOutcome{Status: "unknown"}, at); err != nil {
		t.Fatal(err)
	}
	links, err = CaseLinks(ctx, store.OLTP.Reader, "2", 0)
	if err != nil || len(links) != 1 || links[0].Latest != 2 || links[0].Revision != 1 || links[0].State != "revised" || links[0].Decision != "reject" {
		t.Fatal(links, err)
	}
	trials, err = Trials(ctx, store.OLTP.Reader, at)
	if err != nil || trials[0].Validation.State != "suspended" {
		t.Fatal(trials, err)
	}
	exec(`UPDATE research_trial SET plan_json=json_set(plan_json,'$.risk_tolerance',1)`)
	invalid, err := Trials(ctx, store.OLTP.Reader, at)
	if err != nil || invalid[0].Validation.Reason != "invalid_registration" {
		t.Fatal(invalid, err)
	}
	h.Delta = new(16.0)
	if _, err := sh.hypothesisSource(&h); err == nil {
		t.Fatal("invalid delta")
	}
}
