package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"hi-stock/backend/internal/storage"
)

// Observer consumes the durable completion watermark, never a review cron.
// The buffered wake-up is only a hint: startup and each later arrival also
// cover a lost wake-up or a crash between DuckDB and SQLite commits.
type Observer struct {
	wake   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
}

func StartObserver(parent context.Context, store *storage.Store) *Observer {
	ctx, cancel := context.WithCancel(parent)
	o := &Observer{wake: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(o.done)
		// Only poll the single persisted counter for transactions without a
		// scheduler callback (e.g. disclosure cache), never schedule research.
		poll := time.NewTicker(30 * time.Second)
		defer poll.Stop()
		var lastTrialSet string
		for {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
				var dirty bool
				if store.OLTP.Reader.QueryRowContext(ctx, `SELECT requested>done OR issue IS NOT NULL FROM research_watermark WHERE singleton=1`).Scan(&dirty) == nil && dirty {
					o.Wake()
				}
			case <-o.wake:
				bounded, stop := context.WithTimeout(ctx, 90*time.Second)
				err := reconcile(bounded, store, time.Now().UTC(), &lastTrialSet)
				stop()
				if err != nil && ctx.Err() == nil {
					lastTrialSet = ""
					_, _ = store.OLTP.Exec(ctx, `UPDATE research_watermark SET issue='RECONCILE_FAILED' WHERE singleton=1`)
				}
			}
		}
	}()
	o.Wake()
	return o
}
func (o *Observer) Wake() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}
func (o *Observer) Stop() { o.cancel(); <-o.done }

// Re-read structured publications, not just a last run id: an older run may
// finish later. An immutable claim can never be replaced by a later narrative.
func Reconcile(ctx context.Context, store *storage.Store, asOf time.Time) error {
	// Explicit recovery never trusts the in-process trial cache.
	return reconcile(ctx, store, asOf, new(string))
}

func reconcile(ctx context.Context, store *storage.Store, asOf time.Time, lastTrialSet *string) error {
	if *lastTrialSet == "" {
		if err := restoreCaseLinks(ctx, store); err != nil {
			return err
		}
	}
	var target int64
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT requested FROM research_watermark WHERE singleton=1`).Scan(&target); err != nil {
		return err
	}
	for cursor := int64(0); ; {
		claims, next, err := readMarketClaims(ctx, store, cursor, 50, asOf, true)
		if err != nil {
			return err
		}
		if len(claims) > 0 {
			err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
				for _, c := range claims {
					raw, err := json.Marshal(c)
					if err != nil {
						return err
					}
					if _, err = tx.ExecContext(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'market',?,?,?) ON CONFLICT(claim_id) DO NOTHING`, c.ID, c.RunID, c.ForDate, c.PublishedAt.UTC().Format(time.RFC3339Nano), string(raw)); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	for cursor := int64(0); ; {
		claims, next, err := ReadEntryClaims(ctx, store, cursor, 50, asOf)
		if err != nil {
			return err
		}
		if len(claims) > 0 {
			err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
				for _, c := range claims {
					raw, err := json.Marshal(c)
					if err != nil {
						return err
					}
					if _, err = tx.ExecContext(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'entry_range',?,?,?) ON CONFLICT(claim_id) DO NOTHING`, c.ID, c.RunID, c.ForDate, c.PublishedAt.UTC().Format(time.RFC3339Nano), string(raw)); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	if err := registerReassessments(ctx, store, asOf); err != nil {
		return err
	}
	// A source trial can be locked independently of the market publication.
	// Snapshot completed owners before processing: a trial finishing during
	// this pass must still trigger pairing on the next wake-up.
	var trialSet string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT json_group_array(json_array(t.lesson_id,t.locked_at,r.status) ORDER BY t.lesson_id)
 FROM research_trial t LEFT JOIN job_run r ON r.id=json_extract(t.source_json,'$.run_id')`).Scan(&trialSet); err != nil {
		return err
	}
	trialsDirty := trialSet != *lastTrialSet
	// Read pages without keeping an OLTP connection during OLAP computation.
	for cursor := ""; ; {
		rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT c.claim_id,c.domain,c.body,coalesce(o.status,''),coalesce(o.fact_version,''),coalesce(o.evaluator,'')
 FROM research_claim c JOIN job_run r ON r.id=c.run_id
 LEFT JOIN research_outcome o ON o.claim_id=c.claim_id AND o.revision=(SELECT max(revision) FROM research_outcome WHERE claim_id=c.claim_id)
 WHERE c.claim_id>? AND r.status IN ('success','partial') ORDER BY c.claim_id LIMIT 100`, cursor)
		if err != nil {
			return err
		}
		type item struct{ id, domain, body, status, version, evaluator string }
		var page []item
		var market []MarketClaim
		for rows.Next() {
			var x item
			if err := rows.Scan(&x.id, &x.domain, &x.body, &x.status, &x.version, &x.evaluator); err != nil {
				rows.Close()
				return err
			}
			if x.domain == "market" {
				var c MarketClaim
				if err := json.Unmarshal([]byte(x.body), &c); err != nil {
					rows.Close()
					return err
				}
				market = append(market, c)
			}
			page = append(page, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		results, err := observeMarketBatch(ctx, store.OLAP.DB, market, asOf)
		if err != nil {
			return err
		}
		for _, x := range page {
			cursor = x.id
			var version, status, evaluator string
			var outcome any
			switch x.domain {
			case "intraday_shadow":
				var c RevisionClaim
				if err := json.Unmarshal([]byte(x.body), &c); err != nil {
					return err
				}
				v, err := observeRevision(ctx, store, c, asOf)
				if err != nil {
					return err
				}
				raw, err := json.Marshal(v)
				if err != nil {
					return err
				}
				version, status, evaluator, outcome = digest(raw), v.Status, "intraday.pair.v1", v
			case "entry_range":
				var c EntryClaim
				if err := json.Unmarshal([]byte(x.body), &c); err != nil {
					return err
				}
				v, err := EvaluateEntry(ctx, store.OLAP.DB, c, asOf)
				if err != nil {
					return err
				}
				version, status, evaluator, outcome = v.Version, v.Status, EntryEvaluatorVersion, v
			case "disclosure_shadow":
				var c DisclosureClaim
				if err := json.Unmarshal([]byte(x.body), &c); err != nil {
					return err
				}
				v, err := EvaluateDisclosure(ctx, store.OLTP.Reader, c, asOf)
				if err != nil {
					return err
				}
				version, status, evaluator, outcome = v.Version, v.Status, DisclosureEvaluatorVersion, v
			case "trend_shadow":
				var c TrendClaim
				if err := json.Unmarshal([]byte(x.body), &c); err != nil {
					return err
				}
				v, err := EvaluateTrend(ctx, store.OLAP.DB, c, asOf)
				if err != nil {
					return err
				}
				version, status, evaluator, outcome = v.Version, v.Status, TrendEvaluatorVersion, v
			case "market":
				v := results[0]
				results = results[1:]
				version, status, evaluator, outcome = v.FactVersion, v.Status, "market.daily.v1", v
			default:
				continue
			}
			if version == "" && status == "pending" {
				raw, err := json.Marshal(outcome)
				if err != nil {
					return err
				}
				version = digest(raw)
			}
			if x.status == status && x.version == version && x.evaluator == evaluator {
				continue
			}
			if x.domain == "market" {
				trialsDirty = true
			}
			if err := recordOutcome(ctx, store, x.id, status, version, evaluator, outcome, asOf); err != nil {
				return err
			}
		}
	}
	if trialsDirty {
		if err := updateTrials(ctx, store, asOf); err != nil {
			return err
		}
	}
	err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := auditTrials(ctx, tx, asOf); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE research_watermark SET done=?,checked_at=?,issue=NULL WHERE singleton=1 AND done<=?`, target, asOf.UTC().Format(time.RFC3339Nano), target)
		return err
	})
	if err == nil {
		*lastTrialSet = trialSet
	}
	return err
}

// Only the head contributes to current counts. A -> B -> A is a real new
// revision, whereas replaying either event while it is current is a no-op.
func recordOutcome(ctx context.Context, store *storage.Store, id, status, version, evaluator string, outcome any, at time.Time) error {
	raw, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	if version == "" {
		if status != "pending" && status != "unknown" {
			return errors.New("MISSING_FACT_VERSION")
		}
		version = digest(raw)
	}
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var revision int
		var last, previous, priorStatus, stamp string
		err := tx.QueryRowContext(ctx, `SELECT revision,fact_version,evaluator,status,observed_at FROM research_outcome WHERE claim_id=? ORDER BY revision DESC LIMIT 1`, id).Scan(&revision, &last, &previous, &priorStatus, &stamp)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if revision > 0 {
			seen, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				return err
			}
			if !at.After(seen) || last == version && previous == evaluator && status == priorStatus {
				return nil
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO research_outcome(claim_id,revision,status,fact_version,evaluator,observed_at,body) VALUES(?,?,?,?,?,?,?)`, id, revision+1, status, version, evaluator, at.UTC().Format(time.RFC3339Nano), string(raw))
		return err
	})
}
