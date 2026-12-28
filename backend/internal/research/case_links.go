package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hi-stock/backend/internal/storage"
	"time"
)

// Index only the decision and exact source version from the immutable
// manifest. No model prose, prompt, portfolio or current outcome is copied.
func (s Shadow) saveCaseLinks(ctx context.Context, tx *sql.Tx) error {
	if s.Finding == nil || len(s.Finding.CaseUses) == 0 {
		return nil
	}
	if err := s.checkUses(*s.Finding); err != nil {
		return err
	}
	for _, use := range s.Finding.CaseUses {
		var match Neighbor
		for _, set := range s.Recalled {
			for _, n := range set.Cases {
				if n.ID == use.ID {
					if match.ID != "" {
						return errors.New("AMBIGUOUS_CASE_LINK")
					}
					match = n
				}
			}
		}
		if match.Result == nil || match.Revision <= 0 || match.Result.FactVersion == "" || match.Result.AvailableAt.After(s.Scope.At) {
			return errors.New("INVALID_CASE_LINK")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO research_case_link(run_id,claim_id,revision,fact_version,decision,cutoff) VALUES(?,?,?,?,?,?) ON CONFLICT(run_id,claim_id) DO NOTHING`, s.Scope.RunID, use.ID, match.Revision, match.Result.FactVersion, use.Decision, s.Scope.At.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

// Older manifests predate the index. Rebuild on recovery only; the primary
// key makes repeated starts and overlap with newly saved reports harmless.
func restoreCaseLinks(ctx context.Context, store *storage.Store) error {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT s.run_id FROM research_shadow s JOIN job_run j ON j.id=s.run_id WHERE j.scope_key='market_shadow' AND j.session_phase='postclose' AND j.formal=0 AND j.side_effect_policy='none' AND j.status='success' ORDER BY s.run_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		sh, err := LoadShadow(ctx, store, id)
		if err != nil || sh.Finding == nil || len(sh.Finding.CaseUses) == 0 {
			continue
		}
		if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error { return sh.saveCaseLinks(ctx, tx) }); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type CaseLink struct {
	RunID    int64  `json:"run_id"`
	ClaimID  string `json:"claim_id"`
	Revision int    `json:"revision"`
	Latest   int    `json:"latest_revision"`
	Decision string `json:"decision"`
	Cutoff   string `json:"cutoff"`
	State    string `json:"state"`
}

func CaseLinks(ctx context.Context, db *sql.DB, claim string, run int64) ([]CaseLink, error) {
	rows, err := db.QueryContext(ctx, `SELECT l.run_id,l.claim_id,l.revision,coalesce(o.revision,0),l.decision,l.cutoff,
 coalesce(old.observed_at,''),coalesce(old.body,''),l.fact_version,
 CASE WHEN c.domain IS NOT 'market' OR r.formal IS NOT 1 OR coalesce(r.status,'') NOT IN ('success','partial') OR old.fact_version IS NOT l.fact_version OR old.status NOT IN ('supported','mixed','refuted') OR o.revision IS NULL THEN 'unavailable'
 WHEN o.revision<>l.revision THEN 'revised' ELSE 'current' END
 FROM research_case_link l JOIN job_run j ON j.id=l.run_id AND j.scope_key='market_shadow' AND j.formal=0 AND j.side_effect_policy='none' AND j.status='success'
 LEFT JOIN research_claim c ON c.claim_id=l.claim_id LEFT JOIN job_run r ON r.id=c.run_id
 LEFT JOIN research_outcome old ON old.claim_id=l.claim_id AND old.revision=l.revision
 LEFT JOIN research_outcome o ON o.claim_id=l.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=l.claim_id)
 WHERE (?1='' OR l.claim_id=?1) AND (?2=0 OR l.run_id=?2) ORDER BY l.run_id DESC,l.claim_id`, claim, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CaseLink{}
	for rows.Next() {
		var x CaseLink
		var observedAt, body, version string
		if err := rows.Scan(&x.RunID, &x.ClaimID, &x.Revision, &x.Latest, &x.Decision, &x.Cutoff, &observedAt, &body, &version, &x.State); err != nil {
			return nil, err
		}
		recorded, e1 := time.Parse(time.RFC3339Nano, observedAt)
		cut, e2 := time.Parse(time.RFC3339Nano, x.Cutoff)
		var original MarketOutcome
		if e1 != nil || e2 != nil || recorded.IsZero() || recorded.After(cut) || json.Unmarshal([]byte(body), &original) != nil || original.FactVersion != version || original.ActualPct == nil || original.AvailableAt.IsZero() || original.AvailableAt.After(recorded) {
			x.State = "unavailable"
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
