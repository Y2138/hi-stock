package research

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestCaseLinksRecordedByCutoff(t *testing.T) {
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
	at := time.Now().UTC().Truncate(time.Microsecond).Add(1 * time.Second)
	code := "000001.SH"
	oldAt := at.Add(-48 * time.Hour)
	sh := Shadow{Scope: Scope{RunID: 5, Attempt: 1, Branch: "market", Grant: MarketGrant, At: at}}
	exec(`INSERT INTO job_run(id,status,formal,scope_key,side_effect_policy,attempt_count) VALUES(5,'success',0,'market_shadow','none',1)`)
	exec(`INSERT INTO job_run(id,status,formal) VALUES(1,'success',1)`)
	claim := MarketClaim{ID: "index_close_v1:1:000001.SH:2025-01-09", RunID: 1, Kind: "postclose", Code: code, ForDate: "2025-01-09", CutoffAt: at.Add(-17 * time.Hour), FinishedAt: at.Add(-16 * time.Hour), UpProbabilityPct: 55}
	body, _ := json.Marshal(claim)
	exec(`INSERT INTO research_claim VALUES(?,1,'market',?,?,?)`, claim.ID, claim.ForDate, claim.FinishedAt.Format(time.RFC3339Nano), string(body))
	// Store a provenance timestamp that distinguishes fact availability from
	// later registration, including precision loss and a non-UTC offset.
	insert := func(status, version, available, recorded string) {
		t.Helper()
		actual := new(1.0)
		o := MarketOutcome{Status: status, FactVersion: version, AvailableAt: at.Add(-48 * time.Hour).Truncate(time.Microsecond), ActualPct: actual}
		if status == "pending" {
			o.AvailableAt = at.Add(time.Hour)
			o.ActualPct = nil
		}
		if available == "offset" {
			o.AvailableAt = o.AvailableAt.In(time.FixedZone("UTC+08", 8*60*60))
		}
		raw, _ := json.Marshal(o)
		if _, err := store.OLTP.Exec(ctx, `INSERT INTO research_outcome VALUES(?,(SELECT coalesce(max(revision),0)+1 FROM research_outcome WHERE claim_id=?),?,?,?,?,?)`, claim.ID, claim.ID, status, version, "test", recorded, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	insert("supported", "v1", "", at.Format(time.RFC3339Nano))
	sh.Recalled = map[string]CaseSet{code: {Cases: []Neighbor{
		{ID: claim.ID, Revision: 1, Status: "supported", Result: new(MarketOutcome{Status: "supported", FactVersion: "v1", AvailableAt: oldAt, ActualPct: new(1.0)})},
	}}}
	sh.ForDate = claim.ForDate
	sh.Finding = &Finding{CaseUses: []CaseUse{{ID: claim.ID, Decision: "defer", Reason: "keep the original decision", Impact: "no change"}}}
	save := func() {
		t.Helper()
		if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return sh.saveCaseLinks(ctx, tx) }); err != nil {
			t.Fatal(err)
		}
	}
	links := func() []CaseLink {
		t.Helper()
		links, err := CaseLinks(ctx, store.OLTP.Reader, claim.ID, 5)
		if err != nil || len(links) != 1 {
			t.Fatal(links, err)
		}
		return links
	}
	expect := func(x CaseLink, revision, latest int, state string) {
		t.Helper()
		if x.RunID != 5 || x.ClaimID != claim.ID || x.Revision != revision || x.Latest != latest || x.State != state || x.Decision != "defer" || x.Cutoff != sh.Scope.At.UTC().Format(time.RFC3339Nano) {
			t.Fatal(x)
		}
	}

	save()
	expect(links()[0], 1, 1, "current")
	// Same instant in another offset is still recorded before this cutoff.
	exec(`UPDATE research_outcome SET observed_at=? WHERE claim_id=? AND revision=1`, sh.Scope.At.In(time.FixedZone("UTC+08", 8*60*60)).Format(time.RFC3339Nano), claim.ID)
	expect(links()[0], 1, 1, "current")
	exec(`UPDATE research_outcome SET observed_at=? WHERE claim_id=? AND revision=1`, at.Format(time.RFC3339Nano), claim.ID)
	recorded := func(revision int, stamp string) {
		exec(`UPDATE research_outcome SET observed_at=? WHERE claim_id=? AND revision=?`, stamp, claim.ID, revision)
	}
	recorded(1, "not-a-time")
	expect(links()[0], 1, 1, "unavailable")
	recorded(1, at.Format(time.RFC3339Nano))
	expect(links()[0], 1, 1, "current")
	// Changing the first revision's source is not merely a later revision.
	exec(`UPDATE research_outcome SET fact_version='replaced' WHERE claim_id=? AND revision=1`, claim.ID)
	expect(links()[0], 1, 1, "unavailable")
	exec(`UPDATE research_outcome SET fact_version='v1' WHERE claim_id=? AND revision=1`, claim.ID)

	// A previously recorded revision may be revised later; keep its original choice.
	insert("unknown", "v2", "offset", at.Add(time.Second).Format(time.RFC3339Nano))
	expect(links()[0], 1, 2, "revised")
	exec(`DELETE FROM research_outcome WHERE claim_id=? AND revision=2`, claim.ID)
	expect(links()[0], 1, 1, "current")

	recorded(1, at.Add(time.Microsecond).Format(time.RFC3339Nano))
	expect(links()[0], 1, 1, "unavailable")
}
