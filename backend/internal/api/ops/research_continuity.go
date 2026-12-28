package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

type continuity struct {
	Retained    int      `json:"retained"`
	Revised     int      `json:"revised_pending"`
	Settled     int      `json:"settled"`
	Lost        []string `json:"lost_or_changed"`
	Added       []string `json:"new_pending"`
	Reenabled   []string `json:"reenabled_jobs"`
	MissingJobs []string `json:"missing_jobs"`
	Changed     []string `json:"changed_sections"`
	Untracked   []string `json:"not_captured_by_baseline"`
	Regression  bool     `json:"watermark_regressed"`
}

// A pending ID disappearing from today's queue is not enough to conclude
// settlement. Require the original revision, same owner, and a newer outcome.
func checkpointContinuity(ctx context.Context, tx *sql.Tx, stored, current []byte) (continuity, error) {
	var a, b struct {
		Jobs []struct {
			ID      int64
			Code    string
			Enabled *int
		}
		Pending         [][]json.RawMessage
		Claims          map[string]string `json:"claim_digests"`
		Done, Requested int
	}
	d := continuity{Lost: []string{}, Added: []string{}, Reenabled: []string{}, MissingJobs: []string{}, Changed: []string{}}
	invalid := errors.New("INVALID_CHECKPOINT")
	if json.Unmarshal(stored, &a) != nil || json.Unmarshal(current, &b) != nil {
		return d, invalid
	}
	var before, after map[string]json.RawMessage
	if json.Unmarshal(stored, &before) != nil || json.Unmarshal(current, &after) != nil {
		return d, invalid
	}
	d.Untracked = []string{}
	for _, key := range []string{"jobs", "agents", "dependencies", "strategies", "memory_versions", "trials", "shadow_modes", "observer", "publisher", "task_policy", "agent_permissions", "model_routes", "trial_policy", "lesson_hints", "claim_digests"} {
		if before[key] == nil {
			d.Untracked = append(d.Untracked, key)
			continue
		}
		if key == "claim_digests" {
			continue
		}
		if string(before[key]) != string(after[key]) {
			d.Changed = append(d.Changed, key)
		}
	}
	d.Regression = b.Done < a.Done || b.Requested < a.Requested
	for _, old := range a.Jobs {
		found := false
		for _, j := range b.Jobs {
			if j.ID == old.ID && j.Code == old.Code {
				found = true
				if (old.Enabled == nil || *old.Enabled == 0) && j.Enabled != nil && *j.Enabled != 0 {
					d.Reenabled = append(d.Reenabled, j.Code)
				}
				break
			}
		}
		if !found {
			d.MissingJobs = append(d.MissingJobs, old.Code)
		}
	}
	seen := map[string]bool{}
	for _, row := range a.Pending {
		var id, domain, day, state, fact string
		var run, revision int64
		values := []any{&id, &run, &domain, &day, &revision, &state, &fact}
		if len(row) != len(values) {
			return d, invalid
		}
		for i, p := range values {
			if json.Unmarshal(row[i], p) != nil {
				return d, invalid
			}
		}
		if id == "" || seen[id] || revision < 1 || fact == "" {
			return d, invalid
		}
		seen[id] = true
		var head int64
		var status, body string
		err := tx.QueryRowContext(ctx, `SELECT latest.revision,latest.status,c.body FROM research_claim c JOIN job_run j ON j.id=c.run_id JOIN research_outcome old ON old.claim_id=c.claim_id AND old.revision=? AND old.status=? AND old.fact_version=? JOIN research_outcome latest ON latest.claim_id=c.claim_id WHERE c.claim_id=? AND c.run_id=? AND c.domain=? AND c.for_date=? AND j.status IN ('success','partial') ORDER BY latest.revision DESC LIMIT 1`, revision, state, fact, id, run, domain, day).Scan(&head, &status, &body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return d, err
		}
		switch {
		case head < revision || a.Claims != nil && a.Claims[id] != hashText(body):
			d.Lost = append(d.Lost, id)
		case head == revision:
			d.Retained++
		case status == "pending" || status == "unknown":
			d.Revised++
		case settledState(domain, status):
			d.Settled++
		default:
			d.Lost = append(d.Lost, id)
		}
	}
	for _, row := range b.Pending {
		var id string
		if len(row) != 7 || json.Unmarshal(row[0], &id) != nil {
			return d, invalid
		}
		if !seen[id] {
			d.Added = append(d.Added, id)
		}
	}
	return d, nil
}
func settledState(domain, state string) bool {
	switch domain {
	case "market":
		return slices.Contains([]string{"supported", "refuted", "mixed"}, state)
	case "trend_shadow":
		return slices.Contains([]string{"supported", "refuted", "not_triggered"}, state)
	case "intraday_shadow":
		return state == "compared"
	case "entry_range":
		return state == "observed" || state == "not_triggered"
	case "disclosure_shadow":
		return state == "supported"
	}
	return false
}
