package research

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func nativeTestStore(t *testing.T) *storage.Store {
	t.Helper()
	s, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func nativeTestExec(t *testing.T, s *storage.Store, q string, args ...any) {
	t.Helper()
	if _, err := s.OLTP.Exec(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func nativeTestCurrent(t *testing.T, s *storage.Store, id int, stage string, agent, model int64, at time.Time) {
	t.Helper()
	nativeTestExec(t, s, `INSERT INTO task_submission(run_id,task_code,branch_id,agent_id,agent_version_id,model_id,stage,schema_version,version_no,content,received_at) VALUES(?,?,'current',1,?,?,?,'v1',1,'{}',?)`, id, fmt.Sprintf("native-feedback-test-%d", id), agent, model, stage, at.UTC().Format(time.RFC3339Nano))
}

func nativeTestWriting(t *testing.T, s *storage.Store, id int, day string, at time.Time, agent, model int64) {
	t.Helper()
	nativeTestExec(t, s, `INSERT INTO job_definition(id,code,name) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING`, id, fmt.Sprintf("native-feedback-test-%d", id), "fixture")
	nativeTestExec(t, s, `INSERT INTO job_run(id,job_id,target_date,status,formal,side_effect_policy,finished_at) VALUES(?,?,?,'partial',1,'full',?)`, id, id, day, at.UTC().Format(time.RFC3339Nano))
	nativeTestExec(t, s, `UPDATE job_run SET artifacts='[{"kind":"fixture","output":{"ok":1}}]' WHERE id=?`, id)
	nativeTestExec(t, s, `INSERT INTO task_submission(run_id,task_code,branch_id,agent_id,agent_version_id,model_id,stage,schema_version,version_no,content,received_at) VALUES(?,?, 'branch',1,?,?,'market_conclusion','v1',1,'{}',?)`, id, fmt.Sprintf("native-feedback-test-%d", id), agent, model, at.UTC().Format(time.RFC3339Nano))
	nativeTestExec(t, s, `INSERT INTO task_submission(run_id,task_code,branch_id,agent_id,agent_version_id,model_id,stage,schema_version,version_no,content,received_at) VALUES(?,?, 'branch',1,?,?,'market_commentary','v1',1,'{}',?)`, id, fmt.Sprintf("native-feedback-test-%d", id), agent, model, at.UTC().Format(time.RFC3339Nano))
	nativeTestExec(t, s, `UPDATE task_submission SET received_at=received_at WHERE run_id=?`, id)
}

func nativeTestMarket(t *testing.T, s *storage.Store, id int, price float64, mark time.Time, register bool) MarketClaim {
	t.Helper()
	day := mark.AddDate(0, 0, 1).In(barZone).Format(time.DateOnly)
	claim := MarketClaim{ID: fmt.Sprintf("native-%d", id), RunID: int64(id), Code: "000001.SH", Kind: "postclose", ModelID: 14, AgentVersionID: 29, PointPct: 1, UpProbabilityPct: 60, LowPct: -2, HighPct: 3, PrevClose: 100, BaseDate: mark.In(barZone).AddDate(0, 0, -1).Format(time.DateOnly), ForDate: day, SnapshotID: 99, CutoffAt: mark, LockedAt: mark, FinishedAt: mark, PublishedAt: mark}
	raw, _ := json.Marshal(claim)
	nativeTestWriting(t, s, id, day, mark, 29, 14)
	nativeTestExec(t, s, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'market',?,?,?)`, claim.ID, id, day, mark.UTC().Format(time.RFC3339Nano), string(raw))
	nativeTestExec(t, s, `UPDATE research_claim SET published_at=published_at`)
	if register {
		out := indexObservation{ok: true, n: 1, price: sql.NullFloat64{Float64: price, Valid: price > 0}, fetched: sql.NullTime{Time: mark.AddDate(0, 0, 1).Add(time.Hour), Valid: price > 0}}.evaluate(claim)
		if err := recordOutcome(t.Context(), s, claim.ID, out.Status, out.FactVersion, "market.daily.v1", out, mark.AddDate(0, 0, 1).Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	return claim
}

func TestNativeFeedbackVerifiedCasesAndBounds(t *testing.T) {
	ctx := t.Context()
	s := nativeTestStore(t)
	mark := time.Date(2026, 10, 8, 16, 0, 0, 0, barZone)
	claim := nativeTestMarket(t, s, 1, 95, mark, true)
	req := NativeFeedbackRequest{AsOf: mark.AddDate(0, 0, 2), Scope: "market", RunID: 2, Targets: []string{"000001.SH"}, Subjects: []string{"000001.SH"}, ModelID: 14, AgentVersion: 29}
	got, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || got.AsOf.IsZero() || got.NoMatch != "" || len(got.Reference) != 1 || len(got.Pending) != 0 {
		t.Fatalf("feedback out=%+v err=%v", got, err)
	}
	ref := got.Reference[0]
	if ref.Code != "000001.SH" || ref.RunID != 1 || ref.Status != "observed" && ref.Status != "supported" && ref.Status != "refuted" && ref.Status != "mixed" || ref.FactVersion == "" || !ref.SameModel {
		t.Fatalf("ref=%+v", ref)
	}
	again, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(again.Reference) != 1 || again.Reference[0].ClaimID != got.Reference[0].ClaimID || again.Reference[0].Outcome != got.Reference[0].Outcome || again.Reference[0].Status != got.Reference[0].Status || again.Reference[0].FactVersion != got.Reference[0].FactVersion {
		t.Fatal("not deterministic", again, got, err)
	}
	req.ModelID, req.AgentVersion = 0, 0
	old, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(old.Reference) != 1 || len(old.Pending) != 0 || old.Reference[0].SameModel || old.Reference[0].ClaimID != got.Reference[0].ClaimID || old.Reference[0].Outcome != got.Reference[0].Outcome {
		t.Fatalf("must keep refuted reference without current model grant: %+v %v", old, err)
	}
	req.AsOf = mark.Add(30 * time.Minute)
	early, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(early.Reference) != 0 || len(early.Pending) == 0 {
		t.Fatal("lookahead", early, err)
	}
	req.AsOf, req.Subjects = mark.AddDate(0, 0, 2), []string{"000300.SH"}
	req.Targets = req.Subjects
	other, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(other.Reference)+len(other.Pending) != 0 || other.NoMatch == "" {
		t.Fatal("scope expansion", other, err)
	}
	req.Subjects = []string{"600003.SH"}
	if _, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req); err == nil {
		t.Fatal("grant escaped")
	}
	req.Subjects, req.Targets, req.ModelID, req.AgentVersion = []string{"000001.SH"}, []string{"000001.SH"}, 14, 30
	otherModel, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(otherModel.Reference) != 1 || len(otherModel.Pending) != 0 || otherModel.Reference[0].ClaimID != ref.ClaimID || otherModel.Reference[0].Outcome != ref.Outcome || otherModel.Reference[0].SameModel {
		t.Fatalf("other model may read historical evidence only: %+v %v", otherModel, err)
	}
	req.RunID, req.ModelID, req.AgentVersion = 3, 15, 29
	otherPair, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(otherPair.Reference) != 1 || len(otherPair.Pending) != 0 || otherPair.Reference[0].ClaimID != ref.ClaimID || otherPair.Reference[0].Outcome != ref.Outcome || otherPair.Reference[0].SameModel {
		t.Fatalf("other model grant before first submission: %+v %v", otherPair, err)
	}
	req.ModelID, req.AgentVersion, req.RunID = 0, 0, 2
	if noModel, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req); err != nil || len(noModel.Reference) != 1 || noModel.Reference[0].ClaimID != ref.ClaimID || noModel.Reference[0].Outcome != ref.Outcome {
		t.Fatalf("model grant omitted before first submission: %+v %v", noModel, err)
	}
	req.ModelID, req.AgentVersion = 14, 30
	rows, err := s.OLTP.Reader.Query(`SELECT count(*) FROM task_submission WHERE run_id IN (2, 3)`)
	if err != nil {
		t.Fatal(err)
	}
	var currentSubmissions int
	if rows.Next() {
		if err := rows.Scan(&currentSubmissions); err != nil {
			rows.Close()
			t.Fatal(err)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || currentSubmissions != 0 {
		t.Fatalf("pre-submit reads must not require a current receipt: count=%d err=%v", currentSubmissions, err)
	}
	nativeTestCurrent(t, s, 2, "current", 29, 14, req.AsOf)
	req.Subjects, req.Targets, req.RunID = []string{"000001.SH"}, []string{"000001.SH"}, 1
	req.ModelID, req.AgentVersion = 14, 30
	req.AsOf = mark.AddDate(0, 0, 2)
	// The decision can exist only at its registration time; a later as-of
	// exposes the historical outcome only to a different run, never this run.
	before, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(before.Reference) != 0 || len(before.Pending) != 0 {
		t.Fatal("prior decision with a future agent version must not see its outcome", before, err)
	}
	future, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(future.Reference) != 0 || len(future.Pending) != 0 {
		t.Fatal("future model version", before, future, err)
	}
	req.RunID = 4
	compared, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(compared.Reference) != 1 || len(compared.Pending) != 0 || compared.Reference[0].ClaimID != ref.ClaimID || compared.Reference[0].Outcome != ref.Outcome || compared.Reference[0].SameModel {
		t.Fatalf("different run comparison with newer model version: %+v %v", compared, err)
	}
	req.ModelID, req.AgentVersion, req.RunID = 14, 29, 1
	same, err := NativeFeedbackFor(ctx, s.OLTP.Reader, req)
	if err != nil || len(same.Reference)+len(same.Pending) != 0 || same.NoMatch == "" {
		t.Fatal("must not replay the current run's decision", same, err)
	}
	for _, f := range []func(*MarketClaim){func(x *MarketClaim) { x.CutoffAt = x.CutoffAt.AddDate(0, 1, 0) }, func(x *MarketClaim) { x.PointPct = 3 }, func(x *MarketClaim) { x.ForDate = "2026-10-08" }} {
		x := claim
		f(&x)
		if reproducesMarketOutcome(x, MarketOutcome{Status: "refuted", FactVersion: "v", AvailableAt: x.FinishedAt}) {
			t.Fatal(x)
		}
	}
}

func TestNativeFeedbackEntryAndDisclosureBoundaries(t *testing.T) {
	ctx := t.Context()
	s := nativeTestStore(t)
	pub := time.Date(2026, 10, 2, 12, 0, 0, 0, barZone)
	dc := DisclosureClaim{Code: "600001.SH", ReportPeriod: "2026-09-30", ForDate: "2026-10-31", PublishedAt: pub}
	if err := dc.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(dc)
	nativeTestWriting(t, s, 9, dc.ForDate, pub, 2, 3)
	nativeTestExec(t, s, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'disclosure_shadow',?,?,?)`, "native-disclosure", 9, dc.ForDate, pub.UTC().Format(time.RFC3339Nano), string(raw))
	// Reuse EvaluateDisclosure and the real normal recording function, not a
	// provenance-bypassing replacement result. No financial statement is
	// inferred merely from a verified disclosure listing.
	pending, err := EvaluateDisclosure(ctx, s.OLTP.Reader, dc, pub.Add(time.Hour))
	if err != nil || pending.Status != "pending" {
		t.Fatal(pending, err)
	}
	if err := recordOutcome(ctx, s, "native-disclosure", pending.Status, pending.Version, DisclosureEvaluatorVersion, pending, pub.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	pubLater := pub.Add(3 * time.Hour)
	nativeTestCurrent(t, s, 10, "shortlist", 2, 3, pubLater)
	nativeTestCurrent(t, s, 10, "conclusions", 2, 3, pubLater)
	value := NativeFeedbackRequest{AsOf: pubLater, Scope: "value", Targets: []string{"600001.SH", "600002.SH"}, Subjects: []string{"600001.SH"}, RunID: 10, ModelID: 3, AgentVersion: 2}
	got, err := NativeFeedbackFor(ctx, s.OLTP.Reader, value)
	if err != nil || len(got.Pending) != 1 || len(got.Reference) != 0 || got.Pending[0].FactVersion != pending.Version || got.Pending[0].Status != "pending" || got.Pending[0].SameModel {
		t.Fatalf("value feedback must return the archived pending directory version only: %+v %v", got, err)
	}
	value.Scope = "topic"
	empty, err := NativeFeedbackFor(ctx, s.OLTP.Reader, value)
	if err != nil || len(empty.Pending)+len(empty.Reference) != 0 || len(empty.Blocked) == 0 {
		t.Fatalf("topic must not scope into value: %+v %v", empty, err)
	}
	value.Scope = "value"
	value.Subjects = []string{"600003.SH"}
	if _, err := NativeFeedbackFor(ctx, s.OLTP.Reader, value); err == nil {
		t.Fatal("value target outside authorization")
	}
	e := EntryClaim{ID: "native-entry", RunID: 9, EntryID: 3, SubmissionID: 4, ReceiptDigest: "test", Branch: "trend", Code: "600002.SH", Day: "2026-10-08", ForDate: "2026-10-09", Low: 10, High: 11, BaseClose: 10.5, PublishedAt: pub, FinishedAt: pub}
	raw, _ = json.Marshal(e)
	nativeTestExec(t, s, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'entry_range',?,?,?)`, e.ID, e.RunID, e.ForDate, pub.UTC().Format(time.RFC3339Nano), string(raw))
	out := EntryOutcome{Low: new(10.1), High: new(10.5), Open: new(10.4), Close: new(10.2), Status: "observed", Reason: "overlap", Version: "entry-test", Evaluator: EntryEvaluatorVersion, AvailableAt: pub.AddDate(0, 0, 1).Add(time.Hour)}
	if err := recordOutcome(ctx, s, e.ID, out.Status, out.Version, out.Evaluator, out, pub.AddDate(0, 0, 1).Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	watch := NativeFeedbackRequest{AsOf: pub.AddDate(0, 0, 2), Scope: "watch", Targets: []string{"600002.SH"}, Subjects: []string{"600002.SH"}, RunID: 11}
	got, err = NativeFeedbackFor(ctx, s.OLTP.Reader, watch)
	if err != nil || len(got.Reference) != 1 || got.Reference[0].Domain != "entry_range" || got.Reference[0].SameModel || !strings.Contains(got.Reference[0].Reason, "成交") {
		t.Fatal(got, err)
	}
	watch.Scope, watch.Subjects = "chip", []string{"600002.SH"}
	got, err = NativeFeedbackFor(ctx, s.OLTP.Reader, watch)
	if err != nil || len(got.Reference)+len(got.Pending) != 0 {
		t.Fatal("shouldn't cross the original role", got, err)
	}
}

func TestMarketBiasSummaryUsesComparableDates(t *testing.T) {
	at := time.Date(2026, 10, 9, 16, 0, 0, 0, barZone)
	makeCase := func(day string) NativeFeedbackCase {
		return NativeFeedbackCase{Domain: "market", Code: "000001.SH", SameModel: true, Status: "mixed", ForDate: day, Revision: 1, FactVersion: "v1", ObservedAt: &at, Original: `{"kind":"postclose","code":"000001.SH","for_date":"` + day + `"}`, Outcome: `{"fact_version":"v1","direction_hit":false,"interval_hit":true}`}
	}
	a, b := makeCase("2026-10-08"), makeCase("2026-10-09")
	b.Outcome = `{"fact_version":"v1","direction_hit":true,"interval_hit":false}`
	f := NativeFeedback{AsOf: at, Reference: []NativeFeedbackCase{a, a, b}, Pending: []NativeFeedbackCase{b}}
	if got := marketBiasSummary(f); !strings.Contains(got, "方向失误=1/2，区间失误=1/2") || !strings.Contains(got, "不代表总体胜率") {
		t.Fatal(got)
	}
	for _, mutate := range []func(*NativeFeedbackCase){func(c *NativeFeedbackCase) { c.SameModel = false }, func(c *NativeFeedbackCase) { c.FactVersion = "other" }, func(c *NativeFeedbackCase) { c.ObservedAt = nil }, func(c *NativeFeedbackCase) { c.Original = strings.Replace(c.Original, "postclose", "preopen", 1) }} {
		other := b
		mutate(&other)
		f.Reference[2] = other
		if got := marketBiasSummary(f); got != "" {
			t.Fatal(got)
		}
	}
}

func TestNativeFeedbackMarketRecheckHints(t *testing.T) {
	for _, tc := range []struct {
		name, domain, status, outcome, want string
		revision, pending                   int
	}{
		{"direction only", "market", "mixed", `{"direction_hit":true,"interval_hit":false}`, "方向命中但区间落空", 1, 0},
		{"interval only", "market", "mixed", `{"direction_hit":false,"interval_hit":true}`, "方向落空但区间命中", 2, 0},
		{"both miss", "market", "refuted", `{"direction_hit":false,"interval_hit":false}`, "方向与区间均落空", 1, 0},
		{"both hit", "market", "supported", `{"direction_hit":true,"interval_hit":true}`, "", 1, 0},
		{"missing direction", "market", "mixed", `{"interval_hit":false}`, "", 1, 0},
		{"null interval", "market", "mixed", `{"direction_hit":true,"interval_hit":null}`, "", 1, 0},
		{"unverified case", "market", "mixed", `{"direction_hit":true,"interval_hit":false}`, "", 0, 0},
		{"pending null", "market", "pending", `{"direction_hit":null,"interval_hit":null}`, "", 0, 1},
		{"pending flags", "market", "pending", `{"direction_hit":true,"interval_hit":false}`, "", 0, 1},
		{"unknown flags", "market", "unknown", `{"direction_hit":true,"interval_hit":false}`, "", 0, 1},
		{"entry outcome", "entry_range", "observed", `{"direction_hit":false,"interval_hit":true}`, "", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NativeFeedbackCase{ClaimID: "native-hint", Domain: tc.domain, Code: "000001.SH", ForDate: "2026-10-09", RunID: 1, Revision: tc.revision, Status: tc.status, Outcome: tc.outcome}
			if tc.domain == "market" && tc.status != "pending" && tc.status != "unknown" {
				c.ObservedAt = new(time.Date(2026, 10, 9, 16, 0, 0, 0, barZone))
			}
			f := NativeFeedback{AsOf: time.Date(2026, 10, 10, 12, 0, 0, 0, barZone).UTC(), Reference: []NativeFeedbackCase{}, Pending: []NativeFeedbackCase{}}
			if tc.pending > 0 {
				f.Pending = append(f.Pending, c)
			} else {
				f.Reference = append(f.Reference, c)
			}
			got := NativeFeedbackContext(f)
			if strings.Contains(got, "复核：") != (tc.want != "") || !strings.Contains(got, tc.want) {
				t.Fatalf("want=%q got=%q", tc.want, got)
			}
			if tc.name == "direction only" {
				// Rechecking is advisory; fields, scoring and evidence remain unchanged.
				before := feedbackFacts(c.Domain, c.Original, c.Outcome, c.ObservedAt)
				if !strings.Contains(got, before) || f.Reference[0].Outcome != tc.outcome {
					t.Fatal("hint must not rewrite facts or the result")
				}
			}
		})
	}
}
