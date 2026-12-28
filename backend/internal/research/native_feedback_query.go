package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Reuse the original acceptance rules instead of a second, weaker outcome
// parser. Direct research_claim/outcome reads are bounded by domain, subject
// grant and as-of before checking any stored result.
func nativeCases(ctx context.Context, tx *sql.Tx, req NativeFeedbackRequest, out *NativeFeedback) error {
	domains := []string(nil)
	switch req.Scope {
	case "market":
		domains = []string{"market"}
	case "sector", "trend", "chip", "relay":
		domains = []string{"entry_range"}
	case "value", "watch":
		domains = []string{"disclosure_shadow", "entry_range"}
	case "entry":
		domains = []string{"entry_range"}
	}
	for _, domain := range domains {
		codes := req.Subjects
		if domain == "entry_range" && req.Scope != "watch" && req.Scope != "value" && len(req.Targets) > 0 {
			codes = req.Targets // authorized branch population, never a watch pick
		}
		// For entry research the original authorized branch population is the
		// right scope. Consumer scopes only use subjects already in their plan.
		if len(codes) == 0 {
			continue
		}
		// Body is a JSON object produced by the domain. The LIMIT is after
		// the domain/grant selection, never an unfiltered all-history tail.
		// SQLite coerces JSON-extracted numeric-looking codes. The reserve byte
		// keeps the SQL prefilter exact for stock codes; Go still checks the
		// strict original JSON text below.
		query := `SELECT c.claim_id,c.run_id,c.for_date,c.published_at,c.body FROM research_claim c WHERE c.domain=? AND c.run_id<>? AND c.published_at<=? AND length(c.body)<=16384 AND json_valid(c.body) AND json_type(c.body,'$.code')='text' AND json_extract(c.body,'$.code') IN (`
		args := []any{domain, req.RunID, req.AsOf.UTC().Format(time.RFC3339Nano)}
		for i, code := range codes {
			if i > 0 {
				query += ","
			}
			query += "?"
			args = append(args, code)
		}
		query += `) ORDER BY c.published_at DESC,c.claim_id DESC LIMIT 16`
		if err := nativeReadDomain(ctx, tx, domain, query, args, req, out); err != nil {
			return err
		}
	}
	return nil
}

func nativeReadDomain(ctx context.Context, tx *sql.Tx, domain, query string, args []any, req NativeFeedbackRequest, out *NativeFeedback) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		if len(out.Reference)+len(out.Pending) >= 2*maxNativeFeedbackCases {
			return nil
		}
		var id, day, stamp string
		var encoded any
		var run int64
		if err := rows.Scan(&id, &run, &day, &stamp, &encoded); err != nil {
			return err
		}
		body, ok := encoded.(string)
		if !ok {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if len(body) > 16384 {
			continue
		}
		c, valid := nativeOriginal(req, domain, id, run, day, stamp, body)
		if !valid || len(req.Targets) > 0 && !slices.Contains(req.Targets, c.Code) || !slices.Contains(req.Subjects, c.Code) || run == req.RunID {
			continue
		}
		// At most two LIMITs worth per domain and at most six each in output.
		if len(out.Reference)+len(out.Pending) >= 2*maxNativeFeedbackCases {
			return nil
		}
		if err := nativeOutcomeWindow(ctx, tx, &c, req.AsOf); err != nil {
			return err
		}
		if c.Domain == "market" && c.RunID > 0 {
			// The original market forecast receipt must be complete even when
			// the caller's model version differs; SameModel only denotes identity.
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT stage) FROM task_submission WHERE run_id=? AND stage IN ('market_conclusion','market_commentary')`, c.RunID).Scan(&count); err != nil {
				return err
			}
			if count != 2 {
				continue
			}
		}
		if c.Revision > 0 && (c.Status == "supported" || c.Status == "mixed" || c.Status == "refuted" || c.Domain == "entry_range" && c.Status == "observed") {
			out.Reference = append(out.Reference, c)
		} else {
			out.Pending = append(out.Pending, c)
		}
	}
	return rows.Err()
}

func nativeOriginal(req NativeFeedbackRequest, domain, id string, run int64, day, stamp, body string) (NativeFeedbackCase, bool) {
	c := NativeFeedbackCase{ClaimID: id, RunID: run, Domain: domain, ForDate: day, Status: "unverified"}
	original, ok := nativeTime(stamp)
	if !ok || run <= 0 || original.After(req.AsOf.UTC()) || stamp != original.UTC().Format(time.RFC3339Nano) && (domain != "market" || stamp != original.Format(time.RFC3339Nano)) {
		return c, false
	}
	// Original stored claim text is retained for a bounded independent
	// reproof, never taken as a fresh market metric or an instruction.
	c.Original = body
	switch domain {
	case "market":
		var x MarketClaim
		if json.Unmarshal([]byte(body), &x) != nil || x.ID != id || x.RunID != run || x.Kind != "postclose" || x.ForDate != day || !slices.Contains([]string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}, x.Code) || !x.beforeWindow() || !x.validNumbers() || !x.FinishedAt.Equal(original) || !x.FinishedAt.Equal(x.PublishedAt) || x.ModelID <= 0 || x.AgentVersionID <= 0 {
			return c, false
		}
		c.Code, c.ForDate = x.Code, x.ForDate
		c.SameModel = req.ModelID > 0 && req.AgentVersion > 0 && x.ModelID == req.ModelID && x.AgentVersionID == req.AgentVersion
	case "entry_range":
		var x EntryClaim
		if json.Unmarshal([]byte(body), &x) != nil || x.ID != id || x.RunID != run || x.ForDate != day || !disclosureStock.MatchString(x.Code) || x.Low <= 0 || x.High < x.Low || x.BaseClose <= 0 || x.EntryID <= 0 || x.SubmissionID <= 0 || x.ReceiptDigest == "" || x.PublishedAt.IsZero() || !x.FinishedAt.Equal(x.PublishedAt) || x.PublishedAt.After(original) || !slices.Contains([]string{"trend", "chip", "relay"}, x.Branch) || req.Scope != "sector" && req.Scope != "entry" && req.Scope != "watch" && req.Scope != x.Branch {
			return c, false
		}
		c.Code, c.ForDate = x.Code, x.ForDate
		// Entry receipts carry no model/agent attribution: never infer it from a caller grant.
		c.SameModel = false
	case "disclosure_shadow":
		var x DisclosureClaim
		if json.Unmarshal([]byte(body), &x) != nil || x.Validate() != nil || x.ForDate != day || !x.PublishedAt.Equal(original) || (req.Scope != "watch" && req.Scope != "value") {
			return c, false
		}
		c.Code, c.ForDate = x.Code, x.ForDate
		c.SameModel = false
	default:
		return c, false
	}
	c.ObservedAt = &original
	c.Evaluator = "original_ledger"
	c.Outcome = ""
	c.Revision = 0
	c.Status = "unverified"
	c.FactVersion = ""
	c.Reason = ""
	return c, true
}

var _ = fmt.Sprintf
var _ = strings.TrimSpace

func nativeOutcomeWindow(ctx context.Context, tx *sql.Tx, c *NativeFeedbackCase, asOf time.Time) error {
	c.Evaluator = ""
	rows, err := tx.QueryContext(ctx, `SELECT revision,status,fact_version,evaluator,observed_at,body FROM research_outcome WHERE claim_id=? ORDER BY revision DESC LIMIT 32`, c.ClaimID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var revision int
		var status, version, evaluator, stamp, body string
		var encoded any
		if err := rows.Scan(&revision, &status, &version, &evaluator, &stamp, &encoded); err != nil {
			return err
		}
		// An unmodified `body` column declared TEXT can be tagged as JSON by
		// driver scanners when compared as SQL text; it remains the string
		// checked by JSON unmarshal below, never a typed DB blob.
		body, okBody := encoded.(string)
		if !okBody {
			if b, ok := encoded.([]byte); ok {
				body = string(b)
			} else {
				continue
			}
		}
		original := c.ObservedAt.UTC()
		at, ok := nativeTime(stamp)
		// The result must have been registered in this journal before the
		// current decision, not just have a backdated available_at field.
		if revision <= 0 || !ok || at.Before(original) || at.After(asOf.UTC()) || len(body) > 16384 {
			continue
		}
		switch c.Domain {
		case "market":
			var claim MarketClaim
			var actual MarketOutcome
			if json.Unmarshal([]byte(c.Original), &claim) != nil || json.Unmarshal([]byte(body), &actual) != nil || evaluator != "market.daily.v1" || actual.Status != status || actual.FactVersion != version || actual.FactVersion == "" || actual.AvailableAt.IsZero() || actual.AvailableAt.After(at) || at.Before(actual.AvailableAt) {
				continue
			}
			if actual.Status == "pending" && (actual.Close != nil || actual.ActualPct != nil || version != digest([]byte(body)) || actual.Reason != "before_close") || actual.Status == "unknown" && (actual.Close != nil || actual.ActualPct != nil || actual.DirectionHit != nil || actual.IntervalHit != nil || !slices.Contains([]string{"calendar_unverified", "missing_close", "conflicting_close", "invalid_close", "invalid_return"}, actual.Reason)) {
				continue
			}
			if (actual.Status == "supported" || actual.Status == "mixed" || actual.Status == "refuted") && (actual.Close == nil || *actual.Close <= 0 || actual.ActualPct == nil || actual.DirectionHit == nil || actual.IntervalHit == nil || !reproducesMarketOutcome(claim, actual)) {
				continue
			}
			if !slices.Contains([]string{"pending", "unknown", "supported", "mixed", "refuted"}, status) {
				continue
			}
		case "entry_range":
			var actual EntryOutcome
			if evaluator != EntryEvaluatorVersion || json.Unmarshal([]byte(body), &actual) != nil || actual.Status != status || actual.Version != version || actual.Version == "" || actual.AvailableAt.IsZero() || actual.AvailableAt.After(at) {
				continue
			}
			if !slices.Contains([]string{"unknown", "not_triggered", "observed"}, status) || status == "observed" && (actual.Open == nil || actual.Low == nil || actual.High == nil || actual.Close == nil || *actual.Low > *actual.High) {
				continue
			}
		case "disclosure_shadow":
			var actual DisclosureOutcome
			var claim DisclosureClaim
			// Version is the persisted disclosure input digest, not digest(outcome).
			if evaluator != DisclosureEvaluatorVersion || json.Unmarshal([]byte(body), &actual) != nil || actual.Evaluator != evaluator || actual.Status != status || actual.Version != version || version == "" || actual.Reason == "" || json.Unmarshal([]byte(c.Original), &claim) != nil || claim.Validate() != nil || !slices.Contains([]string{"unknown", "pending", "supported"}, status) {
				continue
			}
			valid := true
			hasReport := false
			for _, e := range actual.Events {
				if e.AvailableAt.IsZero() || e.AvailableAt.After(at) || e.TextIndexed && (e.TextIndexedAt == nil || e.TextIndexedAt.IsZero() || e.TextIndexedAt.After(at)) {
					valid = false
					break
				}
				day, err := time.ParseInLocation(time.DateOnly, e.Day, barZone)
				if err != nil || !VisibleAt(day, e.AvailableAt, at, at, true) {
					valid = false
					break
				}
				if e.ID > 0 && disclosureID.MatchString(e.NoticeID) && e.Kind == "report" && e.Day > claim.PublishedAt.In(barZone).Format(time.DateOnly) && e.Day <= claim.ForDate {
					hasReport = true
				}
			}
			if !valid || status == "supported" && !hasReport {
				continue
			}
		}
		c.Revision, c.Status, c.FactVersion, c.Evaluator, c.ObservedAt = revision, status, version, evaluator, &at
		c.Outcome = body
		c.Reason = ""
		break
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if c.Revision == 0 {
		c.Reason = "尚无截至该时点已登记的核验，不能归因为失败"
	} else if c.Domain == "disclosure_shadow" {
		c.Reason = "仅核披露目录及可得时点，不证实经营或价格因果"
	} else if c.Domain == "entry_range" {
		c.Reason = "仅核日线是否进入原报价区间，不证明触发条件、成交或当日可卖"
	}
	return nil
}

// Use the original role's validated numerical reminder, never model prose.
// A withdrawal or a later revision is not undone by looking at an old price.
func nativeMarketValidated(ctx context.Context, tx *sql.Tx, req NativeFeedbackRequest) ([]LessonHint, error) {
	var hint *LessonHint
	var rows *sql.Rows
	for _, code := range req.Subjects {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT c.body FROM research_claim c JOIN research_outcome o ON o.claim_id=c.claim_id AND o.revision=1 JOIN task_submission s ON s.run_id=c.run_id AND s.agent_version_id=? AND s.model_id=? AND s.task_code='market_postclose_expectation' AND s.stage='market_conclusion' WHERE c.run_id=? AND c.domain='market' AND c.published_at<=? AND json_extract(c.body,'$.code')=? AND json_extract(c.body,'$.kind')='postclose' ORDER BY c.claim_id LIMIT 1`, req.AgentVersion, req.ModelID, req.RunID, req.AsOf.UTC().Format(time.RFC3339Nano), code).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var claim MarketClaim
		if json.Unmarshal([]byte(raw), &claim) != nil || claim.Code != code || claim.Kind != "postclose" || claim.RunID != req.RunID || claim.FinishedAt.After(req.AsOf) || claim.ModelID != req.ModelID || claim.AgentVersionID != req.AgentVersion {
			continue
		}
		// Compare all paired revisions at our cutoff rather than treating the
		// final history row (or a later correction) as known at this time.
		// Existing TrialsInSnapshot recomputation and lessonHint remain the
		// single gate; this layer only scopes clocks and grants.
		trials, err := TrialsInSnapshot(ctx, tx, req.AsOf)
		if err != nil {
			return nil, err
		}
		for _, t := range trials {
			if t.Scope != trialScope(claim) || t.Method != conditionalMethod || t.Rule == nil || t.Rule.Protocol != TrialProtocol || t.Rule.Code != code || len(t.History) == 0 || t.Validation.State != "validated" || t.Plan.End.After(req.AsOf) || t.Origin <= 0 || t.History[0].ChangedAt.After(req.AsOf) {
				continue
			}
			// TrialsInSnapshot only checks current sources. Revise its view
			// against the historical fixed pipeline: a source/outcome registered
			// later must not substitute for the original training data.
			rows, err = tx.QueryContext(ctx, `SELECT p.fact_version,o.fact_version,o.observed_at FROM research_pair p LEFT JOIN research_outcome o ON o.claim_id=p.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=p.claim_id AND observed_at<=?) WHERE p.lesson_id=?`, req.AsOf.UTC().Format(time.RFC3339Nano), t.Plan.LessonID)
			if err != nil {
				return nil, err
			}
			n := 0
			for rows.Next() {
				var left, right, stamp sql.NullString
				if err := rows.Scan(&left, &right, &stamp); err != nil {
					rows.Close()
					return nil, err
				}
				at, ok := nativeTime(stamp.String)
				if !left.Valid || !right.Valid || left.String != right.String || !ok || at.After(req.AsOf) || at.After(t.History[0].ChangedAt) {
					n = -1
				} else {
					n++
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
			if n <= 0 || n != t.Validation.Independent {
				continue
			}
			var journal string
			if err := tx.QueryRowContext(ctx, `SELECT min(observed_at) FROM research_pair p JOIN research_outcome o ON o.claim_id=p.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=p.claim_id AND observed_at<=?) WHERE p.lesson_id=?`, req.AsOf.UTC().Format(time.RFC3339Nano), t.Plan.LessonID).Scan(&journal); err != nil {
				return nil, err
			}
			available, ok := nativeTime(journal)
			if !ok || available.After(t.History[0].ChangedAt) {
				continue
			}
			h := lessonHint(t, claim, req.AsOf)
			if h != nil && (hint == nil || h.LessonID < hint.LessonID) {
				hint = h
			}
		}
	}
	if hint == nil {
		return nil, nil
	}
	return []LessonHint{*hint}, nil
}
