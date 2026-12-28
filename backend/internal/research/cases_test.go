package research

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCaseSelectionAndShadowTrial(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := marketDay("2025-01-01")
	record := func(i int, kind string, prob float64, status string) {
		day := base.AddDate(0, 0, i)
		id := fmt.Sprint(i)
		c := MarketClaim{ID: id, RunID: int64(i), Kind: kind, Code: "000001.SH", ModelID: 1, AgentVersionID: 1, ForDate: day.Format(time.DateOnly), CutoffAt: day.Add(8 * time.Hour), FinishedAt: day.Add(9 * time.Hour), UpProbabilityPct: prob}
		data, _ := json.Marshal(c)
		if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,formal,status) VALUES(?,1,'success')`, i); err != nil {
			t.Fatal(err)
		}
		if _, err := s.OLTP.Exec(ctx, `INSERT INTO research_claim VALUES(?,?,'market',?,?,?)`, id, i, c.ForDate, c.FinishedAt.Format(time.RFC3339Nano), string(data)); err != nil {
			t.Fatal(err)
		}
		v := MarketOutcome{Status: status}
		if status != "pending" {
			v.ActualPct = new(-1.0)
			v.AvailableAt = day.Add(16 * time.Hour)
		}
		if err := recordOutcome(ctx, s, id, status, "original", "v1", v, day.Add(17*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	record(1, "preopen", 60, "refuted")
	record(2, "postclose", 59, "refuted")
	record(3, "preopen", 40, "supported")
	if err := updateTrials(ctx, s, base.AddDate(0, 0, 4)); err != nil {
		t.Fatal(err)
	}
	record(5, "preopen", 59, "pending")
	if err := recordOutcome(ctx, s, "3", "unknown", "late", "v1", MarketOutcome{Status: "unknown"}, base.AddDate(0, 0, 5).Add(8*time.Hour+time.Second)); err != nil {
		t.Fatal(err)
	}
	original, err := OriginalCases(ctx, s.OLTP.Reader, "5")
	if err != nil || len(original.Cases) != 2 || original.Cases[1].Status != "supported" {
		t.Fatal(original, err)
	}
	at := base.AddDate(0, 0, 5).Add(9*time.Hour + time.Minute)
	a, err := FindCases(ctx, s.OLTP.Reader, "5", at)
	if err != nil || a.Selection != original.Selection || a.Cases[1].Status != "unknown" {
		t.Fatal(a, err)
	}
	if err != nil || len(a.Cases) != 2 || a.Cases[0].ID != "1" || a.Cases[0].Status != "refuted" {
		t.Fatal(a, err)
	}
	for range 2 {
		if err := updateTrials(ctx, s, at); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var shadow float64
	if err := s.OLTP.Reader.QueryRow(`SELECT count(*),max(shadow_pct) FROM research_pair`).Scan(&n, &shadow); err != nil || n != 1 || shadow != 54.5 {
		t.Fatal(n, shadow, err)
	}
	audit := func(stamp time.Time) {
		t.Helper()
		if err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return auditTrials(ctx, tx, stamp) }); err != nil {
			t.Fatal(err)
		}
	}
	audit(at)
	audit(at.Add(time.Minute))
	if err := recordOutcome(ctx, s, "1", "unknown", "changed", "v1", MarketOutcome{Status: "unknown"}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	b, err := FindCases(ctx, s.OLTP.Reader, "5", at.Add(2*time.Hour))
	if err != nil || a.Selection != b.Selection || b.Cases[0].Status != "unknown" {
		t.Fatal(b, err)
	}
	old, err := FindCases(ctx, s.OLTP.Reader, "5", at)
	if err != nil || old.Cases[0].Status != "refuted" {
		t.Fatal(old, err)
	}
	trials, err := Trials(ctx, s.OLTP.Reader, at.Add(2*time.Hour))
	if err != nil || len(trials) != 2 {
		t.Fatal(trials, err)
	}
	for _, v := range trials {
		if v.Source == "1" && v.Validation.State != "suspended" || v.Source == "2" && v.Validation.State != "shadow" {
			t.Fatal(v)
		}
	}
	audit(at.Add(2 * time.Hour))
	if err := recordOutcome(ctx, s, "1", "refuted", "original", "v1", MarketOutcome{Status: "refuted"}, at.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	audit(at.Add(4 * time.Hour))
	trials, err = Trials(ctx, s.OLTP.Reader, at.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range trials {
		if v.Source == "1" {
			if len(v.History) != 2 || v.Validation.State != "suspended" {
				t.Fatal(v)
			}
			continue
		}
		if len(v.History) != 1 || WithdrawTrial(ctx, s, v.Plan.LessonID, 3) != ErrTrialConflict {
			t.Fatal(v)
		}
		audit(time.Now().UTC())
		var head int
		if err := s.OLTP.Reader.QueryRow(`SELECT max(revision) FROM research_trial_event WHERE lesson_id=?`, v.Plan.LessonID).Scan(&head); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := WithdrawTrial(ctx, s, v.Plan.LessonID, head); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM research_trial_event WHERE lesson_id=? AND state='withdrawn'`, v.Plan.LessonID).Scan(&n); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
	record(6, "postclose", 43, "pending")
	scope := Scope{RunID: 10, Attempt: 1, Branch: "market", Grant: MarketGrant, At: base.AddDate(0, 0, 6).Add(10 * time.Hour)}
	session, err := NewSession(s, scope)
	if err != nil {
		t.Fatal(err)
	}
	sh := Shadow{Scope: scope, ForDate: base.AddDate(0, 0, 6).Format(time.DateOnly)}
	set, err := session.Recall(ctx, &sh, "000001.SH")
	if err != nil || len(set.Cases) != 1 || set.Cases[0].ID != "2" {
		t.Fatal(set, err)
	}
	if sh.checkUses(Finding{}) == nil {
		t.Fatal("omitted counterexample")
	}
	u := CaseUse{ID: "2", Decision: "reject", Reason: "different conditions", Impact: "no change"}
	if err := sh.checkUses(Finding{CaseUses: []CaseUse{u}}); err != nil {
		t.Fatal(err)
	}
	if sh.checkUses(Finding{CaseUses: []CaseUse{u, u}}) == nil {
		t.Fatal("duplicate")
	}
	u.ID = "1"
	if sh.checkUses(Finding{CaseUses: []CaseUse{u}}) == nil {
		t.Fatal("wrong phase")
	}
	if _, err := session.Query(ctx, BarRequest{Dataset: "daily_bars", Kind: "stock", Adjustment: "forward", Channel: "hithink", Days: 1}); err == nil {
		t.Fatal("cross domain")
	}
	sh.Scope.Branch = "foreign"
	if _, err := session.Recall(ctx, &sh, "000001.SH"); err == nil {
		t.Fatal("cross branch")
	}
}
