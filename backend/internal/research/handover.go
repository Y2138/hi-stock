package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"hi-stock/backend/internal/storage"
)

// Handover inventories only published market close forecasts. It has no
// authority to publish, retire a job, backfill prose or choose a best version.
type HandoverReport struct {
	AsOf          time.Time      `json:"as_of"`
	FormalRuns    int            `json:"formal_runs"`
	ShadowRuns    int            `json:"shadow_runs"`
	NonformalRuns int            `json:"nonformal_runs"`
	IntradayRuns  int            `json:"intraday_runs"`
	Expected      int            `json:"expected"`
	Mapped        int            `json:"mapped"`
	Pending       int            `json:"pending"`
	Missing       int            `json:"missing"`
	Conflicts     int            `json:"conflicts"`
	Excluded      int            `json:"excluded"`
	Unresolved    int            `json:"unresolved"`
	Reconciled    bool           `json:"reconciled"`
	Items         []HandoverItem `json:"items"`
}

type HandoverItem struct {
	RunID    int64  `json:"run_id"`
	Kind     string `json:"kind"`
	Code     string `json:"code"`
	ForDate  string `json:"for_date"`
	ClaimID  string `json:"claim_id,omitempty"`
	State    string `json:"state"`
	Reason   string `json:"reason"`
	Outcome  string `json:"outcome,omitempty"`
	Revision int    `json:"revision,omitempty"`
	claim    *MarketClaim
	result   *MarketOutcome
}

type handoverRecord struct {
	id, day, published, body, status, version, evaluator, observed, result string
	run                                                                    int64
	revision                                                               int
}

func (r *HandoverReport) add(x HandoverItem, state, reason string) {
	x.State, x.Reason = state, reason
	switch state {
	case "mapped":
		r.Mapped++
		if x.Outcome == "pending" {
			r.Pending++
		}
	case "missing":
		r.Missing++
	case "conflict":
		r.Conflicts++
	case "excluded":
		r.Excluded++
	case "unresolved":
		r.Unresolved++
	}
	r.Items = append(r.Items, x)
}

func (r *HandoverReport) compare(x HandoverItem, c MarketClaim, rec handoverRecord) {
	x.ClaimID = c.ID
	x.claim = &c
	if rec.id == "" {
		r.add(x, "missing", "claim_missing")
		return
	}
	var stored MarketClaim
	stamp, err := time.Parse(time.RFC3339Nano, rec.published)
	if err != nil || !stamp.Equal(c.PublishedAt) || rec.run != c.RunID || rec.day != c.ForDate || json.Unmarshal([]byte(rec.body), &stored) != nil || !reflect.DeepEqual(c, stored) {
		r.add(x, "conflict", "claim_mismatch")
		return
	}
	x.Outcome, x.Revision = rec.status, rec.revision
	if rec.revision == 0 {
		r.add(x, "missing", "outcome_missing")
		return
	}
	var outcome MarketOutcome
	observed, err := time.Parse(time.RFC3339Nano, rec.observed)
	if err != nil || observed.Before(c.FinishedAt) || rec.version == "" || rec.evaluator != "market.daily.v1" || json.Unmarshal([]byte(rec.result), &outcome) != nil || outcome.Status != rec.status || outcome.AvailableAt.After(observed) {
		r.add(x, "conflict", "outcome_mismatch")
		return
	}
	due := marketDay(c.ForDate).Add(15 * time.Hour)
	switch rec.status {
	case "pending":
		if rec.version != digest([]byte(rec.result)) || !reflect.DeepEqual(outcome, MarketOutcome{Status: "pending", Reason: "before_close"}) || !observed.Before(due) {
			r.add(x, "conflict", "invalid_pending")
			return
		}
		if !r.AsOf.Before(due) {
			r.add(x, "unresolved", "overdue")
			return
		}
	case "unknown":
		r.add(x, "unresolved", "unknown_facts")
		return
	case "mixed", "supported", "refuted":
		if outcome.FactVersion != rec.version || outcome.ActualPct == nil || outcome.Close == nil || outcome.DirectionHit == nil || outcome.IntervalHit == nil || outcome.AvailableAt.Before(due) {
			r.add(x, "conflict", "invalid_result")
			return
		}
		if !reproducesMarketOutcome(c, outcome) {
			r.add(x, "conflict", "score_mismatch")
			return
		}
	default:
		r.add(x, "conflict", "invalid_status")
		return
	}
	x.result = &outcome
	r.add(x, "mapped", "matched")
}

func reproducesMarketOutcome(c MarketClaim, o MarketOutcome) bool {
	if c.PrevClose <= 0 || o.Close == nil || *o.Close <= 0 {
		return false
	}
	expected := indexObservation{ok: true, n: 1, price: sql.NullFloat64{Float64: *o.Close, Valid: true}, fetched: sql.NullTime{Time: o.AvailableAt, Valid: true}}.evaluate(c)
	return reflect.DeepEqual(o, expected)
}

// Select the latest revision actually visible at asOf; lexical RFC3339 ordering
// is unsafe with mixed offsets and fractional precision. Historical inventories
// are based on the retained claim ledger, not an assertion of insertion time.
func handoverLedger(ctx context.Context, tx *sql.Tx, asOf time.Time) (map[string]handoverRecord, []string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.claim_id,c.run_id,c.for_date,c.published_at,c.body,coalesce(o.revision,0),coalesce(o.status,''),coalesce(o.fact_version,''),coalesce(o.evaluator,''),coalesce(o.observed_at,''),coalesce(o.body,'') FROM research_claim c LEFT JOIN research_outcome o ON c.claim_id=o.claim_id WHERE c.domain='market' ORDER BY c.run_id,c.claim_id,o.revision DESC`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ledger := map[string]handoverRecord{}
	var ids []string
	for rows.Next() {
		var e handoverRecord
		if err := rows.Scan(&e.id, &e.run, &e.day, &e.published, &e.body, &e.revision, &e.status, &e.version, &e.evaluator, &e.observed, &e.result); err != nil {
			return nil, nil, err
		}
		if stamp, err := time.Parse(time.RFC3339Nano, e.published); err == nil && stamp.After(asOf) {
			continue
		}
		prev, seen := ledger[e.id]
		if seen && prev.revision != 0 {
			continue
		}
		if !seen {
			ids = append(ids, e.id)
		}
		if stamp, err := time.Parse(time.RFC3339Nano, e.observed); err == nil && stamp.After(asOf) {
			e.revision = 0
			e.status = ""
		}
		ledger[e.id] = e
	}
	return ledger, ids, rows.Err()
}

// Re-project old immutable inputs independently of the destination; using the
// incremental import path here could hide a lost claim or an edited number.
func Handover(ctx context.Context, store *storage.Store, asOf time.Time) (HandoverReport, error) {
	r := HandoverReport{AsOf: asOf.UTC(), Items: []HandoverItem{}}
	if store == nil || asOf.IsZero() || asOf.After(time.Now()) {
		return r, errors.New("INVALID_HANDOVER_WINDOW")
	}
	originals := map[string]MarketClaim{}
	for cursor := int64(0); ; {
		batch, next, err := ReadMarketClaims(ctx, store, cursor, 100, asOf)
		if err != nil {
			return r, err
		}
		for _, c := range batch {
			originals[c.ID] = c
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	tx, err := store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	ledger, ids, err := handoverLedger(ctx, tx, asOf)
	if err != nil {
		return r, err
	}
	// The source list must include older publications without a snapshot or
	// forecast freeze, which the validated projection intentionally omits.
	rows, err := tx.QueryContext(ctx, `SELECT r.id,coalesce(r.scope_key,''),coalesce(i.sub_kind,r.session_phase,''),coalesce(i.for_date,''),coalesce(i.formal,0),coalesce(r.formal,0),coalesce(i.status,''),coalesce(i.published_at,''),coalesce(r.finished_at,''),coalesce(r.evidence_cutoff_at,''),coalesce(r.trigger_kind,'')
 FROM job_run r JOIN job_definition j ON j.id=r.job_id LEFT JOIN analysis_run_index i ON i.run_id=r.id AND i.domain='market'
 WHERE j.code IN ('market_postclose_expectation','market_preopen_adjust') AND r.status IN ('success','partial') ORDER BY r.id`)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var x HandoverItem
		var scope, status, published, finished, cut, trigger string
		var formal, intended bool
		if err := rows.Scan(&x.RunID, &scope, &x.Kind, &x.ForDate, &formal, &intended, &status, &published, &finished, &cut, &trigger); err != nil {
			return r, err
		}
		f, _ := time.Parse(time.RFC3339Nano, finished)
		p, _ := time.Parse(time.RFC3339Nano, published)
		if f.After(asOf) || p.After(asOf) {
			continue
		}
		switch {
		case scope == "market_shadow":
			r.ShadowRuns++
			continue
		case x.Kind == "intraday":
			r.IntradayRuns++
			continue
		case !formal && !(intended && trigger == "cron"):
			r.NonformalRuns++
			continue
		}
		r.FormalRuns++
		for _, code := range []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"} {
			x.Code = code
			id := fmt.Sprintf("index_close_v1:%d:%s:%s", x.RunID, code, x.ForDate)
			c, ok := originals[id]
			if !ok {
				reason := "unverifiable_freeze_or_forecast"
				if cut == "" {
					reason = "legacy_cutoff_missing"
				}
				if !formal || !intended || status != "complete" && status != "partial" || x.ForDate == "" || f.IsZero() || p.IsZero() {
					reason = "publication_inconsistent"
				}
				r.add(x, "excluded", reason)
				continue
			}
			r.Expected++
			r.compare(x, c, ledger[id])
			delete(ledger, id)
			delete(originals, id)
		}
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	for _, id := range ids {
		e, ok := ledger[id]
		if !ok {
			continue
		}
		var c MarketClaim
		_ = json.Unmarshal([]byte(e.body), &c)
		r.add(HandoverItem{RunID: e.run, Kind: c.Kind, Code: c.Code, ForDate: e.day, ClaimID: id, Outcome: e.status, Revision: e.revision}, "conflict", "unexpected_claim")
	}
	if len(originals) > 0 {
		return r, errors.New("HANDOVER_SOURCE_CHANGED")
	}
	r.Reconciled = r.Expected > 0 && r.Expected == r.Mapped && r.Missing+r.Conflicts+r.Excluded+r.Unresolved == 0
	return r, nil
}
