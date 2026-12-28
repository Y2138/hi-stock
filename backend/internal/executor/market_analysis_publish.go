package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

func publishMarketResult(ctx context.Context, s *storage.Store, r marketRun, f marketFacts, result marketResult) (string, error) {
	gaps := append([]string{}, f.Gaps...)
	indices := []marketConclusion{}
	for _, code := range marketCore {
		if x, ok := result.Indices[code]; ok {
			indices = append(indices, x)
		}
	}
	title, summary := "盘前预期调整", ""
	if result.Commentary != nil {
		title = "大盘盘面解读"
		summary = result.Commentary.Summary
		gaps = append(gaps, result.Commentary.Gaps...)
	}
	if result.Recap != nil {
		title = "盘后复盘"
		summary = result.Recap.Rationale
		gaps = append(gaps, result.Recap.Gaps...)
	}
	late := false
	decision := "maintain"
	now := time.Now().UTC()
	if r.kind == "preopen" {
		day, _ := time.ParseInLocation(time.DateOnly, r.date, marketTZ)
		late = !now.Before(day.Add(9*time.Hour + 30*time.Minute))
		var changes []string
		for _, c := range indices {
			label := "维持"
			if c.Decision == "adjust" {
				decision, label = "adjust", "调整"
			}
			name := c.IndexCode
			for _, bar := range f.Indices {
				if bar.Code == c.IndexCode && bar.Name != "" {
					name = bar.Name
				}
			}
			opening := strings.TrimSuffix(c.Opening, "。")
			if opening == "" {
				opening, _, _ = strings.Cut(c.TrendSummary, "。")
			}
			changes = append(changes, name+label+"，"+opening)
		}
		summary = strings.Join(changes, "。") + "。"
	}
	formal := r.formal && r.policy == "full" && r.kind != "intraday" && !r.replay && r.attempt == 1 && !late && f.Complete
	if (r.kind == "preopen" || r.kind == "recap") && (len(f.Previous) == 0 || f.Previous[0].Kind != "postclose") {
		formal = false
	}
	var reason any
	if !formal {
		switch {
		case late:
			reason = "盘前窗口已结束"
		case r.replay || r.attempt > 1:
			reason = "原冻结快照回放"
		case !f.Complete:
			reason = "必要行情字段缺失"
		case !r.formal || r.policy != "full" || r.kind == "intraday":
			reason = "非正式运行"
		default:
			reason = "缺上一正式盘后预期"
		}
	}
	created := now.Format(time.RFC3339Nano)
	asOf := f.AsOf.UTC().Format(time.RFC3339Nano)
	analysisAt := r.at.Format(time.RFC3339Nano)
	if r.kind == "intraday" {
		analysisAt = asOf
	}
	status := "complete"
	if len(gaps) > 0 && (r.kind != "intraday" || !f.Complete) {
		status = "partial"
	}
	var candidates []marketMemoryCandidate
	if r.kind == "recap" && result.Recap != nil {
		// Re-validate at publish so a replayed or edited receipt cannot smuggle
		// an unusable proposal into the human review queue.
		candidates, _ = validateMemoryCandidates(result.Recap.MemoryCandidates)
	}
	candidateJSON := marketJSONString(candidates)
	headline := map[string]any{"title": title, "summary": summary, "formal": formal, "non_formal_reason": reason, "for_date": f.ForDate, "as_of": asOf}
	recap := map[string]any{"recap_refs": recapRefs(f), "memory_applied": memoryApplied(f), "formal": formal, "non_formal_reason": reason, "for_date": f.ForDate, "as_of": asOf, "gaps": gaps, "index_values": f.Indices}
	err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := currentMarketClaim(ctx, tx, r); err != nil {
			return err
		}
		var priorHeadline, priorGaps string
		err := tx.QueryRowContext(ctx, `SELECT headline_json,COALESCE((SELECT data_gaps FROM job_run WHERE id=i.run_id),'[]') FROM analysis_run_index i WHERE i.run_id=?`, r.id).Scan(&priorHeadline, &priorGaps)
		if err == nil {
			var previous struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			}
			if err := json.Unmarshal([]byte(priorHeadline), &previous); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(priorGaps), &gaps); err != nil {
				return err
			}
			title, summary = previous.Title, previous.Summary
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// First formal output for this date and stage remains authoritative across reruns.
		if formal {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM analysis_run_index WHERE domain='market' AND sub_kind=? AND target_date=? AND formal=1 AND run_id<>?)`, r.kind, r.date, r.id).Scan(&exists); err != nil {
				return err
			}
			if exists {
				formal = false
				reason = "同日已有正式产物"
				headline["formal"], headline["non_formal_reason"] = formal, reason
				recap["formal"], recap["non_formal_reason"] = formal, reason
			}
		}
		if r.kind != "recap" && len(indices) > 0 {
			var parent any
			for _, p := range f.Previous {
				if p.Kind == "postclose" && p.RunID > 0 && r.kind != "postclose" {
					parent = p.RunID
					break
				}
			}
			cutoff := f.Cutoff
			if cutoff.IsZero() {
				cutoff = r.cutoff
			}
			recap["forecast_freeze"] = map[string]any{
				"rule": "index_close_v1", "run_id": r.id, "snapshot_id": r.snapshotID,
				"model_id": r.modelID, "agent_version_id": r.agentVersion, "kind": r.kind,
				"cutoff_at": cutoff, "locked_at": time.Now().UTC(), "for_date": f.ForDate,
				"parent_run_id": parent, "formal": formal, "replay": r.replay || r.attempt > 1,
			}
		}
		protocol := "analysis_pipeline.v1"
		if r.kind == "postclose" || r.kind == "intraday" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO market_analysis_result (run_id,kind,commentary_json,indices_json,recap_json,gaps_json) VALUES (?,?,?,?,?,?) ON CONFLICT(run_id) DO NOTHING`, r.id, r.kind, marketJSONString(result.Commentary), marketJSONString(indices), marketJSONString(recap), marketJSONString(gaps)); err != nil {
				return err
			}
		} else {
			// Current expectation and home recap readers consume the legacy envelope for these two kinds.
			version := "run:" + strconv.FormatInt(r.id, 10)
			class := "nonformal"
			key := "expectation:" + r.kind + ":" + r.date + ":" + version
			if formal {
				class = "formal"
				key = "expectation:" + r.kind + ":" + r.date + ":formal"
			}
			evidence := []string{}
			for _, p := range f.Previous {
				evidence = append(evidence, p.Ref)
			}
			for _, m := range f.Messages {
				evidence = append(evidence, m.Ref)
			}
			envelope := map[string]any{"schema": marketExpectationSchema, "namespace": "workbench", "output_type": "market_expectation", "kind": r.kind, "artifact_class": class, "version_id": version, "business_key": key, "target_date": r.date, "plan_date": f.TradeDate, "for_date": f.ForDate, "rules_version": "expectation-rules-v2", "generator": "model", "indices": indices, "scenarios": []any{}, "facts": f.Indices, "snapshot": map[string]any{"as_of": asOf, "complete": f.Complete}, "intraday": f.Intraday, "gaps": gaps, "evidence": evidence, "messages": f.Messages, "deviations": []string{}, "recap_refs": recapRefs(f), "memory_candidates": []any{}, "memory_applied": memoryApplied(f), "formal": formal, "non_formal_reason": reason, "late": late, "headline": headline, "created_at": created}
			if r.kind == "preopen" {
				envelope["forecast_freeze"] = recap["forecast_freeze"]
				envelope["decision"], envelope["adjust_reason"] = decision, summary
				envelope["overseas_indices"], envelope["preopen_delta"] = f.Overseas, f.Delta
				envelope["market_funds"] = f.Funds
				if f.Delta != nil {
					evidence = append(evidence, f.Delta.Overseas...)
					envelope["evidence"] = append(evidence, f.Delta.Funds...)
				}
			}
			if result.Recap != nil {
				envelope["deviations"], envelope["rationale"] = result.Recap.Deviations, result.Recap.Rationale
				if len(result.Recap.Recomputed) > 0 {
					envelope["recomputed"] = result.Recap.Recomputed
				}
				envelope["memory_candidates"] = candidates
				if len(result.Recap.MemoryReview) > 0 {
					envelope["memory_review"] = result.Recap.MemoryReview
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE job_run SET artifacts=? WHERE id=?`, marketJSONString([]any{envelope}), r.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_run_index (run_id,domain,sub_kind,target_date,for_date,analysis_at,session_phase,trigger_kind,scope_key,scope_label,snapshot_id,formal,status,headline_json,published_at,data_mode) VALUES (?,'market',?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id) DO NOTHING`, r.id, r.kind, r.date, f.ForDate, analysisAt, r.phase, r.trigger, r.scope, r.scope, r.snapshotID, formal, status, marketJSONString(headline), created, "snapshot"); err != nil {
			return err
		}
		if r.kind == "recap" {
			if err := writeRecapMemoryCandidates(ctx, tx, r, candidates, candidateJSON, created); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE job_run SET pipeline_protocol=COALESCE(pipeline_protocol,?), analysis_at=COALESCE(analysis_at,?),session_phase=?,formal=?,data_gaps=? WHERE id=?`, protocol, r.at.Format(time.RFC3339Nano), r.phase, formal, marketJSONString(gaps), r.id)
		return err
	})
	if err != nil {
		return "", err
	}
	md := fmt.Sprintf("# %s\n\n%s", title, summary)
	return md, nil
}

func recapRefs(f marketFacts) []string {
	refs := []string{}
	for _, recap := range f.Recaps {
		refs = append(refs, recap.Ref)
	}
	return refs
}

func memoryApplied(f marketFacts) []map[string]any {
	out := []map[string]any{}
	for _, m := range f.Memory {
		out = append(out, map[string]any{"id": m.ID, "version": m.Version, "title": m.Title, "sha8": m.SHA})
	}
	return out
}

// recapMemoryCandidateSource marks proposals that the postclose recap raised.
const recapMemoryCandidateSource = "recap"

// writeRecapMemoryCandidates stages the recap's experience proposals in the
// same transaction that publishes the recap. Candidates never touch
// agent_memory_artifact: they wait in experience_proposal for a human decision,
// and a rerun of the same run cannot duplicate them.
func writeRecapMemoryCandidates(ctx context.Context, tx *sql.Tx, r marketRun, candidates []marketMemoryCandidate, candidateJSON, created string) error {
	var staged int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM experience_proposal WHERE run_id=? AND source_type=?`, r.id, recapMemoryCandidateSource).Scan(&staged); err != nil {
		return err
	}
	if staged > 0 {
		return nil
	}
	evidence, _ := json.Marshal(map[string]any{
		"run_id": r.id, "target_date": r.date, "replay": r.replay, "attempt": r.attempt,
		"candidates": json.RawMessage(candidateJSON),
	})
	for _, c := range candidates {
		var target any
		if c.TargetMemoryID > 0 {
			target = c.TargetMemoryID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO experience_proposal
			   (run_id, source_type, source_label, target_date, action, target_memory_id, domain,
			    title, summary, content, invalidation, tags_json, rationale, evidence_json,
			    verdict, status, decision_note, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, ?, 'pending', '', ?)`,
			r.id, recapMemoryCandidateSource, "盘后复盘", r.date, c.Action, target, c.Domain,
			marketTextLimit(c.Title, 200), marketTextLimit(c.Summary, 1000), c.Content, c.Invalidation,
			c.Rationale, string(evidence), c.Verdict, created,
		); err != nil {
			return err
		}
	}
	return nil
}

// marketTextLimit truncates by rune count; the approval path applies the same
// ceiling, so the queue never shows text the reviewer cannot adopt as-is.
func marketTextLimit(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}
