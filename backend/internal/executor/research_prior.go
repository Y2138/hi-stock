package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

// readFormalPrior selects once, before freezing. An indexed publication (including
// preopen, whose body still lives in artifacts) must never fall back to legacy rules.
func readFormalPrior(ctx context.Context, s *storage.Store, kind, date, forDate string, cutoff time.Time) (marketPrior, error) {
	if kind != "postclose" && kind != "preopen" {
		return marketPrior{}, nil
	}
	return readPublishedMarketPrior(ctx, s, kind, date, forDate, cutoff)
}

func readIntradayPrior(ctx context.Context, s *storage.Store, date string, cutoff time.Time) (marketPrior, error) {
	return readPublishedMarketPrior(ctx, s, "intraday", date, date, cutoff)
}

func readPublishedMarketPrior(ctx context.Context, s *storage.Store, kind, date, forDate string, cutoff time.Time) (marketPrior, error) {
	return scanMarketPriors(ctx, s, kind, date, forDate, cutoff, nil)
}

// readIntradayPriors returns the first and latest eligible publications, without duplicates.
func readIntradayPriors(ctx context.Context, s *storage.Store, date string, cutoff time.Time) ([]marketPrior, error) {
	var first marketPrior
	last, err := scanMarketPriors(ctx, s, "intraday", date, date, cutoff, &first)
	if err != nil || last.Ref == "" {
		return nil, err
	}
	if first.RunID == last.RunID {
		return []marketPrior{last}, nil
	}
	return []marketPrior{first, last}, nil
}

func scanMarketPriors(ctx context.Context, s *storage.Store, kind, date, forDate string, cutoff time.Time, first *marketPrior) (marketPrior, error) {
	var best marketPrior
	day, err := time.ParseInLocation(time.DateOnly, date, marketTZ)
	if err != nil || forDate == "" {
		return best, nil
	}
	code := "market_postclose_expectation"
	start, end := day.Add(15*time.Hour), day.AddDate(0, 0, 1)
	switch kind {
	case "postclose":
		if forDate <= date {
			return best, nil
		}
	case "preopen":
		if forDate != date {
			return best, nil
		}
		code = "market_preopen_adjust"
		start, end = day, day.Add(9*time.Hour+30*time.Minute)
	case "intraday":
		start, end = day.Add(9*time.Hour+30*time.Minute), day.Add(15*time.Hour)
	default:
		return best, nil
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT r.id,COALESCE(r.artifacts,''),i.run_id IS NOT NULL,
		COALESCE(i.published_at,''),COALESCE(m.indices_json,''),COALESCE(r.finished_at,''),COALESCE(i.analysis_at,r.analysis_at,''),
		(SELECT json_group_array(json_object('branch',t.branch_id,'agent',t.agent_version_id,
			'stage',t.stage,'body',t.content,'at',t.received_at)) FROM task_submission t
		 WHERE t.run_id=r.id AND t.task_code=d.code AND t.schema_version=? AND t.stage IN ('market_conclusion','market_commentary'))
		FROM job_run r JOIN job_definition d ON d.id=r.job_id
		LEFT JOIN analysis_run_index i ON i.run_id=r.id LEFT JOIN market_analysis_result m ON m.run_id=r.id
		WHERE d.code=? AND r.target_date=? AND r.status IN ('success','partial') AND COALESCE(r.evidence_replay_only,0)=0
		AND (?4='intraday' OR COALESCE(r.formal,1)=1) AND COALESCE(r.session_phase,?4)=?4
		AND ((?4<>'intraday' AND i.run_id IS NULL AND m.run_id IS NULL AND r.pipeline_protocol IS NULL AND julianday(r.created_at)<=julianday(?6))
		 OR (i.domain='market' AND i.sub_kind=?4 AND i.target_date=r.target_date AND i.for_date=?5 AND i.session_phase=?4
		 AND i.formal=(?4<>'intraday') AND i.status IN ('complete','partial') AND (m.kind=?4 OR (?4='preopen' AND m.run_id IS NULL))))
		ORDER BY r.id DESC`, marketSubmissionSchema, code, date, kind, forDate, cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return best, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var indexed bool
		var raw, published, indices, finished, analysis, receipts string
		if err := rows.Scan(&id, &raw, &indexed, &published, &indices, &finished, &analysis, &receipts); err != nil {
			return marketPrior{}, err
		}
		version := fmt.Sprintf("run:%d", id)
		if !indexed || kind == "preopen" {
			a, err := readMarketArtifact(s, raw, kind, cutoff)
			if err != nil {
				return marketPrior{}, err
			}
			if a.ForDate != forDate || (a.TargetDate != "" && a.TargetDate != date) || a.Generator != "model" || (a.Class != "" && a.Class != "formal") {
				continue
			}
			if indexed && a.Created != published {
				continue
			}
			if !indexed {
				published = a.Created
			}
			version, indices = a.Version, string(a.Indices)
		}
		// SQLite julianday rounds sub-millisecond differences, including across cutoff.
		at, err := time.Parse(time.RFC3339Nano, published)
		earlier := first != nil && (first.Ref == "" || at.Before(first.PublishedAt))
		if err != nil || at.Before(start) || !at.Before(end) || at.After(cutoff) || (!earlier && !at.After(best.PublishedAt)) {
			continue
		}
		anchor, _ := time.Parse(time.RFC3339Nano, analysis)
		if kind == "intraday" && (anchor.Before(start) || anchor.After(at)) {
			continue
		}
		if (kind == "preopen" || kind == "intraday") && finished != "" {
			done, err := time.Parse(time.RFC3339Nano, finished)
			if err != nil || !done.Before(end) || done.After(cutoff) {
				continue
			}
		}
		if !formalPriorBody(indices, receipts, kind, indexed, at) {
			continue
		}
		prior := marketPrior{RunID: id, PublishedAt: at, AnalysisAt: anchor, Kind: kind, Ref: fmt.Sprintf("%s:run:%d", kind, id), Version: version, Indices: json.RawMessage(indices)}
		if earlier {
			*first = prior
		}
		if at.After(best.PublishedAt) {
			best = prior
		}
	}
	return best, rows.Err()
}

func formalPriorBody(indices, receipts, kind string, indexed bool, at time.Time) bool {
	var conclusions []marketConclusion
	if json.Unmarshal([]byte(indices), &conclusions) != nil || len(conclusions) != len(marketCore) {
		return false
	}
	want := map[string]string{}
	for _, c := range conclusions {
		if !slices.Contains(marketCore, c.IndexCode) || len(c.Scenarios) != 3 {
			return false
		}
		sum := 0.0
		for _, scenario := range c.Scenarios {
			if scenario.Probability == nil || *scenario.Probability < 0 || *scenario.Probability > 100 {
				return false
			}
			sum += *scenario.Probability
		}
		if math.Abs(sum-100) > 1e-6 {
			return false
		}
		want[c.IndexCode] = marketJSONString(c)
	}
	if len(want) != len(marketCore) {
		return false
	}
	// Legacy model envelopes predate task_submission. Indexed versions must
	// have the same four accepted conclusions from one Agent before publication.
	if !indexed {
		return true
	}
	var rows []struct {
		Branch, Stage, Body, At string
		Agent                   int64
	}
	if json.Unmarshal([]byte(receipts), &rows) != nil || len(rows) == 0 {
		return false
	}
	commentary := kind == "preopen"
	for _, r := range rows {
		received, err := time.Parse(time.RFC3339Nano, r.At)
		if err != nil || received.After(at) || r.Branch == "" || r.Agent <= 0 || r.Branch != rows[0].Branch || r.Agent != rows[0].Agent {
			return false
		}
		if r.Stage == "market_commentary" {
			var c marketCommentary
			commentary = json.Unmarshal([]byte(r.Body), &c) == nil && c.Summary != ""
			continue
		}
		var c marketConclusion
		if json.Unmarshal([]byte(r.Body), &c) != nil || want[c.IndexCode] != marketJSONString(c) {
			return false
		}
		delete(want, c.IndexCode)
	}
	return commentary && len(want) == 0
}
