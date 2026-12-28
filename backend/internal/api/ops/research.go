package ops

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"slices"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/research"
)

func (a *API) researchCatalog(_ http.ResponseWriter, r *http.Request) (any, error) {
	now := time.Now().UTC()
	at := now
	if raw := r.URL.Query().Get("at"); raw != "" {
		var err error
		at, err = time.Parse(time.RFC3339, raw)
		if err != nil || at.After(now) {
			return nil, badRequest("at 必须是非未来 RFC3339 时间")
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	coverage, err := research.CatalogCoverage(ctx, a.store.OLAP.DB, at, at)
	if err != nil {
		return nil, err
	}
	return map[string]any{"catalog": research.Catalog(), "as_of": at, "cutoff": at, "coverage": coverage}, nil
}

// Only project the selected report, never SQL, blob references or the run snapshot.
func (a *API) researchDesk(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	var id int64
	var err error
	if raw := r.URL.Query().Get("run_id"); raw != "" {
		id, err = parsePositiveID(raw, "run_id")
		if err != nil {
			return nil, err
		}
	}
	type record struct {
		ID     int64  `json:"id"`
		Mode   string `json:"mode"`
		Day    string `json:"day"`
		Status string `json:"status"`
		At     string `json:"at"`
	}
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, `WITH history AS (SELECT id,scope_key,target_date,status,analysis_at FROM job_run WHERE formal=0 AND side_effect_policy='none' AND scope_key IN ('market_shadow','trend_shadow','chip_shadow','relay_shadow')) SELECT * FROM history WHERE id=?1 OR id IN (SELECT id FROM history ORDER BY id DESC LIMIT 50) ORDER BY id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []record{}
	var selected record
	for rows.Next() {
		var x record
		if err := rows.Scan(&x.ID, &x.Mode, &x.Day, &x.Status, &x.At); err != nil {
			return nil, err
		}
		list = append(list, x)
		if x.ID == id || id == 0 && selected.ID == 0 {
			selected = x
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != 0 && selected.ID == 0 {
		return nil, notFound("SHADOW_NOT_FOUND", "未找到该影子运行")
	}
	out := map[string]any{"runs": list, "enabled": runtime.GOOS == "darwin" && os.Getenv("HISTOCK_DISABLE_ISOLATED") != "1", "shadow_modes": research.ShadowModes()}
	if selected.ID == 0 {
		return out, nil
	}
	out["selected"] = selected
	if selected.Status == "failed" {
		if sh, err := research.LoadShadow(ctx, a.store, selected.ID); err == nil && slices.Contains(sh.Issues, "MODEL_ADMISSION_REQUIRED") {
			out["issue"] = "研究模型未通过当前版本准入或调用期间配置发生变化，已停止后续调用。请核对模型能力诊断。"
		}
	}
	if selected.Status == "success" || selected.Status == "partial" {
		sh, err := research.LoadShadow(ctx, a.store, selected.ID)
		if err != nil {
			out["issue"] = "原研究材料不可用，无法展示结论"
			return out, nil
		}
		var day string
		steps := 0
		for _, e := range sh.Evidence {
			if e.Analysis != nil {
				steps++
			}
			if e.Projection != nil && e.Rows > 0 {
				for _, d := range e.Projection.Coverage.OpenDays {
					if d > day {
						day = d
					}
				}
			}
		}
		if sh.Reassessment != nil {
			day = sh.Reassessment.Day
		}
		out["report"] = map[string]any{"coverage": reportCoverage(sh), "question": sh.Question, "finding": sh.Finding, "for_date": sh.ForDate, "window_end": day, "steps": steps, "reassessment": sh.Reassessment, "origin": sh.Origin, "can_follow": sh.Origin == nil && sh.Reassessment == nil && len(sh.Recalled) == 0 && sh.Finding != nil && day != ""}
	}
	return out, nil
}

// Derive the material boundary from the sealed input, not the model's prose.
// Do not expose symbols in bulk or sum overlapping cohorts.
func reportCoverage(sh research.Shadow) []map[string]any {
	var keys []string
	for k, e := range sh.Evidence {
		if e.Scope == sh.Scope && e.Request != nil && e.Projection != nil && e.Analysis == nil {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := []map[string]any{}
	for _, k := range keys {
		e := sh.Evidence[k]
		c := e.Projection.Coverage
		x := map[string]any{"kind": e.Request.Kind, "dataset": e.Request.Dataset, "instruments": c.Instruments, "rows": e.Rows, "missing_rows": c.MissingRows, "missing_prev_close": c.MissingPrevClose}
		if n := len(c.OpenDays); n > 0 {
			x["first"] = c.OpenDays[0]
			x["last"] = c.OpenDays[n-1]
		}
		if m := e.Cohort; m != nil {
			x["board"] = m.Board
			x["effective"] = m.Effective
			x["expected"] = m.Expected
		}
		out = append(out, x)
	}
	return out
}

func (a *API) shadowReport(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	sh, err := research.LoadShadow(r.Context(), a.store, id)
	if err != nil {
		return nil, notFound("SHADOW_UNAVAILABLE", "影子研究不存在或清单不可用")
	}
	if h := r.PathValue("handle"); h != "" {
		if err := research.Replay(r.Context(), a.store, sh.Scope, sh.Evidence, h); err != nil {
			return nil, conflict("REPLAY_FAILED", err.Error())
		}
		return map[string]any{"verified": true, "handle": h, "run_id": id}, nil
	}
	if r.Method == http.MethodPost {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		steps, err := research.VerifyCitations(ctx, a.store, sh)
		if err != nil {
			return nil, conflict("VERIFY_FAILED", err.Error())
		}
		return map[string]any{"run_id": id, "cells": len(sh.Finding.Citations), "recomputed": steps, "scope": "conclusion_numeric_cells", "production_authorized": false}, nil
	}
	return sh, nil
}

func (a *API) researchSuite(http.ResponseWriter, *http.Request) (any, error) {
	return research.EvaluationSuite(), nil
}
func (a *API) researchScore(_ http.ResponseWriter, r *http.Request) (any, error) {
	var input research.EvalRequest
	if err := httpserver.ReadJSON(r, &input); err != nil {
		return nil, err
	}
	result, err := research.ScoreEvaluations(input)
	if err != nil {
		return nil, badRequest(err.Error())
	}
	return result, nil
}

// Freeze the sample by run id. Keep failures and missing counters; a successful
// job is not evidence of a qualified report. Never join receipts to call rows.
func (a *API) researchBaseline(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, err := parseLimit(r, 30, 100)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	var through any
	if raw := q.Get("through"); raw != "" {
		id, err := parsePositiveID(raw, "through")
		if err != nil {
			return nil, err
		}
		through = id
	}
	ctx := r.Context()
	tx, err := a.store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var pending, active int
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM experience_proposal WHERE status='pending'), (SELECT count(*) FROM job_run WHERE status IN ('prechecking','acquiring','running'))`).Scan(&pending, &active)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH sample AS MATERIALIZED (
 SELECT r.id,j.code,r.status,r.attempt_count,r.target_date,r.session_phase,r.started_at,r.finished_at,r.formal,r.evidence_cutoff_at,r.evidence_data_version,r.prompt_revision_id,r.pipeline_protocol,r.snapshot_id,
 CASE WHEN r.scope_key IN ('market_shadow','trend_shadow','chip_shadow','relay_shadow') THEN r.scope_key
 WHEN r.formal=1 THEN 'formal' ELSE 'nonformal' END AS arm
 FROM job_run r JOIN job_definition j ON j.id=r.job_id
 WHERE j.job_type='analysis' AND (?1='' OR j.code=?1) AND (?2 IS NULL OR r.id<=?2)
 ORDER BY r.id DESC LIMIT ?3),
 usage AS (SELECT r.id,m.model_id,count(*) calls,count(m.input_tokens) inputs,count(m.output_tokens) outputs,
 sum(m.input_tokens) input_tokens,sum(m.output_tokens) output_tokens,sum(m.total_ms) call_ms,
 count(m.total_ms) timed,sum(m.status='failed') failed,
 CASE WHEN count(m.cost_amount)=count(*) THEN sum(m.cost_amount) END cost
 FROM sample r JOIN agent_run_metric m ON m.run_key >= 'job_run:'||r.id||':' AND m.run_key < 'job_run:'||r.id||';'
 GROUP BY r.id,m.model_id)
 SELECT json_object('run_id',r.id,'code',r.code,'arm',r.arm,'status',r.status,'attempt_count',r.attempt_count,'target_date',r.target_date,'phase',r.session_phase,'formal',r.formal,
 'elapsed_ms',CASE WHEN julianday(r.finished_at)>=julianday(r.started_at) THEN cast(round((julianday(r.finished_at)-julianday(r.started_at))*86400000) AS integer) END,
 'cutoff',r.evidence_cutoff_at,'data_version',r.evidence_data_version,'protocol',r.pipeline_protocol,'prompt_revision',r.prompt_revision_id,
 'snapshot_id',s.id,'snapshot_digest',s.digest_sha256,'snapshot_complete',s.complete,'snapshot_as_of',s.as_of,
 'receipts',json((SELECT json_group_array(json_object('stage',stage,'branch',branch_id,'schema',schema_version,'version',version_no,'agent_version',agent_version_id,'model_id',model_id,'digest',digest) ORDER BY id) FROM task_submission WHERE run_id=r.id)),
 'metrics',json((SELECT json_group_array(json_object('model_id',model_id,'calls',calls,'failed',failed,'input_tokens',input_tokens,'output_tokens',output_tokens,'call_ms',call_ms,'cost',cost,'missing_input',calls-inputs,'missing_output',calls-outputs,'missing_duration',calls-timed) ORDER BY model_id) FROM usage WHERE id=r.id)))
 FROM sample r LEFT JOIN analysis_snapshot s ON s.run_id=r.id ORDER BY r.id DESC`, q.Get("code"), through, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := []json.RawMessage{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		runs = append(runs, json.RawMessage(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"runs": runs, "by_task": summarizeBaseline(runs, false), "by_arm": summarizeBaseline(runs, true), "current_pending_proposals": pending, "current_in_flight": active, "source": "agent_run_metric", "quality_assessed": false}, nil
}

type baselineTask struct {
	Runs          int    `json:"runs"`
	Success       int    `json:"success"`
	Failed        int    `json:"failed"`
	Partial       int    `json:"partial"`
	CompleteUsage int    `json:"complete_token_runs"`
	Priced        int    `json:"fully_priced_runs"`
	Unmetered     int    `json:"without_metrics"`
	Timed         int    `json:"timed"`
	P95           *int64 `json:"elapsed_p95_ms"`
	durations     []int64
}

func summarizeBaseline(runs []json.RawMessage, split bool) map[string]*baselineTask {
	out := map[string]*baselineTask{}
	for _, raw := range runs {
		var run struct {
			Code, Status, Phase, Arm string
			Elapsed                  *int64 `json:"elapsed_ms"`
			Metrics                  []struct {
				MissingInput  int      `json:"missing_input"`
				MissingOutput int      `json:"missing_output"`
				Cost          *float64 `json:"cost"`
			}
		}
		if json.Unmarshal(raw, &run) != nil {
			continue
		}
		if split {
			run.Code += "/" + run.Phase + "/" + run.Arm
		}
		if out[run.Code] == nil {
			out[run.Code] = &baselineTask{}
		}
		t := out[run.Code]
		t.Runs++
		switch run.Status {
		case "success":
			t.Success++
		case "failed":
			t.Failed++
		case "partial":
			t.Partial++
		}
		if len(run.Metrics) == 0 {
			t.Unmetered++
		} else {
			complete, priced := true, true
			for _, m := range run.Metrics {
				complete = complete && m.MissingInput == 0 && m.MissingOutput == 0
				priced = priced && m.Cost != nil
			}
			if complete {
				t.CompleteUsage++
			}
			if priced {
				t.Priced++
			}
		}
		if run.Elapsed != nil {
			t.durations = append(t.durations, *run.Elapsed)
			t.Timed++
		}
	}
	for _, t := range out {
		if t.Timed > 0 {
			slices.Sort(t.durations)
			t.P95 = &t.durations[(95*t.Timed-1)/100]
		}
	}
	return out
}
