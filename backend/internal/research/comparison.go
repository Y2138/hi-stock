package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"hi-stock/backend/internal/storage"
)

// Same cutoff does not imply identical input breadth. This is a paired
// diagnostic, never an independent model comparison or a release score.
type IntradayComparison struct {
	OriginalUsage *ComparisonUsage `json:"original_usage,omitempty"`
	ShadowUsage   *ComparisonUsage `json:"shadow_usage,omitempty"`
	RunID         int64            `json:"run_id"`
	Source        int64            `json:"source_run"`
	Day           string           `json:"day"`
	Status        string           `json:"status"`
	Historical    bool             `json:"historical"`
	First         bool             `json:"first_for_day"`
	Eligible      bool             `json:"eligible"`
	Cutoff        time.Time        `json:"cutoff"`
	Actual        *float64         `json:"actual_pct"`
	Original      *float64         `json:"original_pct"`
	Revised       *float64         `json:"revised_pct"`
	OriginalError *float64         `json:"original_error_pp"`
	RevisedError  *float64         `json:"revised_error_pp"`
	Improvement   *float64         `json:"improvement_pp"`
	FactVersion   string           `json:"fact_version,omitempty"`
}
type IntradayComparisonReport struct {
	AsOf     time.Time            `json:"as_of"`
	Attempts int                  `json:"attempts"`
	Days     int                  `json:"days"`
	Eligible int                  `json:"eligible"`
	Items    []IntradayComparison `json:"items"`
}

func evalIntradayComparison(x *IntradayComparison, sh Shadow, report IntradayReport, now time.Time) {
	x.Status = "source_mismatch"
	r := sh.Reassessment
	if r == nil || sh.Finding == nil || sh.Finding.Revision == nil || r.Source != x.Source || report.RunID != x.Source || r.Day != x.Day || report.Day != x.Day || !r.Anchor.Equal(report.AnchorAt) || !r.Cutoff.Equal(sh.Scope.At) || sh.Scope.RunID != x.RunID || sh.Scope.Grant != MarketGrant || sh.checkRevision(*sh.Finding) != nil {
		return
	}
	d := sh.Finding.Revision
	x.Cutoff = r.Cutoff
	x.Historical = x.Historical || r.Historical
	x.Revised = d.Point
	x.FactVersion = report.Version
	x.Status = "unknown"
	for _, index := range report.Indices {
		if index.Code != d.Code {
			continue
		}
		x.Original = index.PointPct
		if now.Before(marketDay(r.Day).Add(15 * time.Hour)) {
			x.Status = "pending"
			return
		}
		if index.ActualPct == nil || index.PointPct == nil {
			return
		}
		x.Actual = index.ActualPct
		x.OriginalError = new(math.Abs(*x.Original - *x.Actual))
		x.RevisedError = new(math.Abs(*x.Revised - *x.Actual))
		x.Improvement = new(*x.OriginalError - *x.RevisedError)
		x.Status = "compared"
		x.Eligible = x.First && !x.Historical
		return
	}
}

func CompareIntraday(ctx context.Context, store *storage.Store, now time.Time) (IntradayComparisonReport, error) {
	result := IntradayComparisonReport{AsOf: now, Items: []IntradayComparison{}}
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT id,target_date,status,coalesce(finished_at,''),coalesce(run_snapshot,'') FROM job_run WHERE scope_key='market_shadow' AND session_phase='intraday' AND formal=0 AND side_effect_policy='none' AND trigger_kind='manual' ORDER BY id`)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var x IntradayComparison
		var stamp, raw string
		if err := rows.Scan(&x.RunID, &x.Day, &x.Status, &stamp, &raw); err != nil {
			return result, err
		}
		x.First = !seen[x.Day]
		seen[x.Day] = true
		end, err := time.Parse(time.RFC3339Nano, stamp)
		x.Historical = err != nil && x.Status == "success" || err == nil && !end.Before(marketDay(x.Day).Add(15*time.Hour))
		var snapshot struct {
			Source int64 `json:"source_run,string"`
		}
		if body, err := store.Blobs.Resolve(raw); err == nil && json.Unmarshal([]byte(body), &snapshot) == nil {
			x.Source = snapshot.Source
		}
		result.Items = append(result.Items, x)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	result.Attempts = len(result.Items)
	result.Days = len(seen)
	for i := range result.Items {
		x := &result.Items[i]
		if x.Source > 0 {
			x.OriginalUsage = &ComparisonUsage{}
			if err := comparisonUsage(ctx, store, x.Source, x.OriginalUsage); err != nil {
				return result, err
			}
		}
		x.ShadowUsage = &ComparisonUsage{}
		if err := comparisonUsage(ctx, store, x.RunID, x.ShadowUsage); err != nil {
			return result, err
		}
		if x.Status != "success" {
			continue
		}
		if err := checkComparison(ctx, store, x, now); err != nil {
			return result, err
		}
		if x.Eligible {
			result.Eligible++
		}
	}
	return result, nil
}

// Resource diagnostics are deliberately outside the observer's computation:
// late usage receipts cannot create an extra market observation revision.
type ComparisonUsage struct {
	Calls   int      `json:"calls"`
	Elapsed *int64   `json:"elapsed_ms"`
	Input   *int64   `json:"input_tokens"`
	Output  *int64   `json:"output_tokens"`
	Cost    *float64 `json:"cost"`
	CallMS  *int64   `json:"call_ms"`
}

func comparisonUsage(ctx context.Context, store *storage.Store, id int64, v *ComparisonUsage) error {
	return store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(m.id),
 CASE WHEN julianday(j.finished_at)>=julianday(j.started_at) THEN cast(round((julianday(j.finished_at)-julianday(j.started_at))*86400000) AS INTEGER) END,
 CASE WHEN count(m.input_tokens)=count(*) THEN sum(m.input_tokens) END,
 CASE WHEN count(m.output_tokens)=count(*) THEN sum(m.output_tokens) END,
 CASE WHEN count(m.cost_amount)=count(*) THEN sum(m.cost_amount) END,
 CASE WHEN count(m.total_ms)=count(*) THEN sum(m.total_ms) END
 FROM job_run j LEFT JOIN agent_run_metric m ON m.run_key>='job_run:'||j.id||':' AND m.run_key<'job_run:'||j.id||';' WHERE j.id=?`, id).Scan(&v.Calls, &v.Elapsed, &v.Input, &v.Output, &v.Cost, &v.CallMS)
}

func checkComparison(ctx context.Context, store *storage.Store, x *IntradayComparison, now time.Time) error {
	sh, err := LoadShadow(ctx, store, x.RunID)
	if err != nil || sh.Reassessment == nil {
		x.Status = "missing_manifest"
		return nil
	}
	pair, input, err := ReassessmentInputs(ctx, store, x.Source, now)
	if err != nil || !pair.Cutoff.Equal(sh.Scope.At) || pair.AgentVersion != sh.AgentVersion || pair.ModelID != sh.ModelID || pair.Prior != sh.Reassessment.Prior || !pair.PriorAnchor.Equal(sh.Reassessment.PriorAnchor) {
		x.Status = "source_mismatch"
		return nil
	}
	e, ok := sh.Evidence[sh.Reassessment.Handle]
	if !ok || e.Scope != sh.Scope || e.Analysis != nil {
		x.Status = "missing_input"
		return nil
	}
	rebuilt, err := json.Marshal(input)
	if err != nil || storage.BlobPrefix+digest(rebuilt) != e.Blob {
		x.Status = "input_mismatch"
		return nil
	}
	if _, err := load(store, e); err != nil {
		x.Status = "missing_input"
		return nil
	}
	report, err := IntradayReview(ctx, store, x.Source, now)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		x.Status = "unavailable"
		return nil
	}
	evalIntradayComparison(x, sh, report, now)
	return nil
}

// Retrospective attempts remain visible in the comparison list but never
// generate a new claim. Only the first attempt of the day may be paired.
type RevisionClaim struct {
	RunID       int64     `json:"run_id"`
	Source      int64     `json:"source_run"`
	Code        string    `json:"code"`
	Day         string    `json:"for_date"`
	PublishedAt time.Time `json:"published_at"`
	Cutoff      time.Time `json:"cutoff"`
	Original    float64   `json:"original_pct"`
	Revised     float64   `json:"revised_pct"`
}

func registerReassessments(ctx context.Context, store *storage.Store, now time.Time) error {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH firsts AS (SELECT min(id) id FROM job_run WHERE scope_key='market_shadow' AND session_phase='intraday' AND formal=0 AND side_effect_policy='none' AND trigger_kind='manual' GROUP BY target_date)
 SELECT j.id,j.target_date,j.finished_at FROM firsts f JOIN job_run j ON j.id=f.id WHERE j.status='success' AND j.attempt_count=1 AND NOT EXISTS(SELECT 1 FROM research_claim c WHERE c.run_id=j.id AND c.domain='intraday_shadow')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var todo []RevisionClaim
	for rows.Next() {
		var c RevisionClaim
		var stamp string
		if err := rows.Scan(&c.RunID, &c.Day, &stamp); err != nil {
			return err
		}
		c.PublishedAt, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil || c.PublishedAt.After(now) || !c.PublishedAt.Before(marketDay(c.Day).Add(15*time.Hour)) {
			continue
		}
		todo = append(todo, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range todo {
		sh, err := LoadShadow(ctx, store, c.RunID)
		if err != nil || sh.Reassessment == nil || sh.Reassessment.Historical || sh.Finding == nil || sh.Finding.Revision == nil {
			continue
		}
		c.Source = sh.Reassessment.Source
		c.Code = sh.Finding.Revision.Code
		c.Cutoff = sh.Scope.At
		x := IntradayComparison{RunID: c.RunID, Source: c.Source, Day: c.Day, First: true}
		if err := checkComparison(ctx, store, &x, now); err != nil {
			return err
		}
		if x.Historical || x.Original == nil || x.Revised == nil || c.PublishedAt.Before(c.Cutoff) {
			continue
		}
		c.Original, c.Revised = *x.Original, *x.Revised
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err := store.OLTP.Exec(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'intraday_shadow',?,?,?) ON CONFLICT(claim_id) DO NOTHING`, fmt.Sprintf("intraday:%d:%s", c.RunID, c.Code), c.RunID, c.Day, c.PublishedAt.UTC().Format(time.RFC3339Nano), string(raw)); err != nil {
			return err
		}
	}
	return nil
}
func observeRevision(ctx context.Context, store *storage.Store, c RevisionClaim, now time.Time) (IntradayComparison, error) {
	x := IntradayComparison{RunID: c.RunID, Source: c.Source, Day: c.Day, First: true}
	if c.Code != "000001.SH" || c.PublishedAt.After(now) || !c.PublishedAt.Before(marketDay(c.Day).Add(15*time.Hour)) {
		return x, errors.New("INVALID_REVISION_CLAIM")
	}
	if now.Before(marketDay(c.Day).Add(15 * time.Hour)) {
		x.Status = "pending"
		return x, nil
	}
	if err := checkComparison(ctx, store, &x, now); err != nil {
		return x, err
	}
	if x.Original == nil || x.Revised == nil || !x.Cutoff.Equal(c.Cutoff) || *x.Original != c.Original || *x.Revised != c.Revised || !x.Eligible {
		return IntradayComparison{RunID: c.RunID, Source: c.Source, Day: c.Day, Status: "unknown"}, nil
	}
	return x, nil
}
