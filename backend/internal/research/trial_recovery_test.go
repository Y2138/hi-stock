package research

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestTrialAuditAndWithdrawalRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	now := time.Now().In(barZone)
	created := now.Add(-time.Hour)
	day := created.In(barZone).AddDate(0, 0, -1).Format(time.DateOnly)
	c := MarketClaim{ID: "1", RunID: 1, Kind: "postclose", Code: "000001.SH", BaseDate: marketDay(day).AddDate(0, 0, -1).Format(time.DateOnly), ForDate: day, UpProbabilityPct: 60}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		if _, err := s.OLTP.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO job_run(id,formal,status) VALUES(1,1,'success')`)
	exec(`INSERT INTO research_claim VALUES(?,?,'market',?,?,?)`, c.ID, c.RunID, c.ForDate, now.Format(time.RFC3339Nano), string(raw))
	if err := recordOutcome(ctx, s, c.ID, "refuted", "v1", "original", MarketOutcome{Status: "refuted", ActualPct: new(-4.0)}, created); err != nil {
		t.Fatal(err)
	}
	if err := updateTrials(ctx, s, created); err != nil {
		t.Fatal(err)
	}
	audit := func(when time.Time) {
		t.Helper()
		if err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return auditTrials(ctx, tx, when) }); err != nil {
			t.Fatal(err)
		}
	}
	audit(now)
	audit(now.Add(time.Second))
	check := func(rev int, state, reason string) {
		t.Helper()
		trials, err := Trials(ctx, s.OLTP.Reader, now.Add(2*time.Second))
		if err != nil || len(trials) != 1 || trials[0].Method != shrinkMethod || len(trials[0].History) != rev ||
			trials[0].History[0].Validation.State != state || trials[0].History[0].Validation.Reason != reason ||
			trials[0].Validation.State != state || trials[0].Validation.Independent != trials[0].History[0].Validation.Independent {
			t.Fatal("trial validation", trials, err)
		}
		var pairs int
		if err := s.OLTP.Reader.QueryRow(`SELECT count(*) FROM research_pair`).Scan(&pairs); err != nil || pairs != 0 {
			t.Fatal("pairs", pairs, err)
		}
	}
	check(1, "shadow", "incomplete_windows")
	id := digest([]byte(trialScope(c) + "|" + shrinkMethod))
	if err := WithdrawTrial(ctx, s, id, 0); err != ErrTrialConflict {
		t.Fatal("expected 0 must fail", err)
	}
	if err := WithdrawTrial(ctx, s, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	audit(now.Add(2 * time.Second))
	check(2, "withdrawn", "user_withdrawn")
}
