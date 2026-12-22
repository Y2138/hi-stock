package workbench

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

type expectationFilter struct {
	kind       string
	date       string
	forDate    string
	runID      int64
	limit      int
	formalOnly bool
}

type expectationCandidate struct {
	RunID    int64
	Run      *jobRun
	Envelope map[string]any
	Formal   bool
	Created  string
}

func (w *Workbench) expectationCandidates(ctx context.Context, filter expectationFilter) ([]expectationCandidate, error) {
	runs, err := w.loadRuns(ctx, "d.code IN (?, ?, ?)",
		"market_postclose_expectation", "market_preopen_adjust", "market_postclose_review")
	if err != nil {
		return nil, err
	}
	limit := filter.limit
	if limit <= 0 {
		limit = 20
	}
	limit = minInt(limit, 100)
	var candidates []expectationCandidate
	seen := map[string]bool{}
	for _, run := range runs {
		envelope := expectationEnvelope(run.Artifacts)
		if envelope == nil {
			continue
		}
		target := firstNonEmpty(asString(envelope["target_date"]), run.TargetDate)
		kind := asString(envelope["kind"])
		if kind == "" {
			kind = expectationKind(run.Code)
		}
		if filter.kind != "" && kind != filter.kind {
			continue
		}
		if filter.date != "" && target != filter.date {
			continue
		}
		if filter.forDate != "" && asString(envelope["for_date"]) != filter.forDate {
			continue
		}
		if filter.runID > 0 && run.ID != filter.runID {
			continue
		}
		formal := asBool(envelope["formal"])
		if filter.formalOnly && !formal {
			continue
		}
		created := isoOrEmpty(firstNonEmpty(asString(envelope["created_at"]), run.FinishedAt, run.CreatedAt))
		key := target + "|" + asString(envelope["for_date"]) + "|" + asString(envelope["business_key"])
		seen[key] = true
		candidates = append(candidates, expectationCandidate{
			RunID: run.ID, Run: run, Envelope: envelope, Formal: formal, Created: created,
		})
	}

	pipeline, err := w.pipelineExpectationCandidates(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, item := range pipeline {
		key := asString(item.Envelope["target_date"]) + "|" + asString(item.Envelope["for_date"]) + "|" + asString(item.Envelope["business_key"])
		if seen[key] {
			continue
		}
		candidates = append(candidates, item)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Created != candidates[j].Created {
			return candidates[i].Created > candidates[j].Created
		}
		return candidates[i].RunID > candidates[j].RunID
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates, nil
}

func (w *Workbench) pipelineExpectationCandidates(ctx context.Context, filter expectationFilter) ([]expectationCandidate, error) {
	if filter.kind != "" && filter.kind != "postclose" {
		return nil, nil
	}
	query := `SELECT r.id, COALESCE(r.target_date, ''), m.recap_json,
		m.commentary_json, m.indices_json, COALESCE(m.gaps_json, '[]'),
		COALESCE(i.status, ''), COALESCE(i.headline_json, '{}'),
		COALESCE(i.published_at, r.finished_at, r.created_at, '')
		FROM market_analysis_result m
		JOIN job_run r ON r.id = m.run_id
		LEFT JOIN analysis_run_index i ON i.run_id = r.id
		WHERE r.pipeline_protocol IS NOT NULL`
	var args []any
	if filter.date != "" {
		query += " AND r.target_date = ?"
		args = append(args, filter.date)
	}
	if filter.runID > 0 {
		query += " AND r.id = ?"
		args = append(args, filter.runID)
	}
	query += " ORDER BY COALESCE(i.published_at, r.finished_at, r.created_at) DESC, r.id DESC LIMIT ?"
	args = append(args, 500)
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []expectationCandidate
	for rows.Next() {
		var id sql.NullInt64
		var target, status, headlineRaw, published sql.NullString
		var recapRaw, commentaryRaw, indicesRaw, gapsRaw sql.NullString
		if err := rows.Scan(&id, &target, &recapRaw, &commentaryRaw, &indicesRaw, &gapsRaw,
			&status, &headlineRaw, &published); err != nil {
			return nil, err
		}
		recap := asMap(w.decodeJSONText(recapRaw.String))
		if !asBool(recap["formal"]) {
			continue
		}
		forDate := firstNonEmpty(asString(recap["for_date"]), target.String)
		if filter.forDate != "" && forDate != filter.forDate {
			continue
		}
		envelope := map[string]any{
			"schema": expectationSchema, "namespace": "workbench",
			"output_type": "market_expectation", "kind": "postclose",
			"artifact_class": "formal", "version_id": fmt.Sprintf("run:%d", id.Int64),
			"business_key": fmt.Sprintf("run:%d", id.Int64),
			"target_date":  target.String, "plan_date": target.String,
			"for_date": nilIfEmpty(forDate), "rules_version": "expectation-rules-v2",
			"generator": "model", "scenarios": []any{},
			"indices":    defaultEmptySlice(w.decodeJSONText(indicesRaw.String)),
			"commentary": w.decodeJSONText(commentaryRaw.String),
			"gaps":       w.decodeJSONText(gapsRaw.String),
			"headline":   w.decodeJSONText(headlineRaw.String),
			"formal":     true, "non_formal_reason": nil, "late": false,
			"created_at": isoOrEmpty(published.String),
		}
		out = append(out, expectationCandidate{
			RunID: id.Int64, Envelope: envelope, Formal: true, Created: isoOrEmpty(published.String),
		})
	}
	return out, rows.Err()
}

func (w *Workbench) expectationList(_ http.ResponseWriter, r *http.Request) (any, error) {
	query := r.URL.Query()
	kind := strings.TrimSpace(query.Get("kind"))
	if kind != "" && kind != "postclose" && kind != "preopen" && kind != "recap" {
		return nil, httpserver.BadRequest("kind 非法")
	}
	date := strings.TrimSpace(query.Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	forDate := strings.TrimSpace(query.Get("for_date"))
	if forDate != "" && !validDate(forDate) {
		return nil, httpserver.BadRequest("for_date 必须是 YYYY-MM-DD")
	}
	var runID int64
	if raw := strings.TrimSpace(query.Get("run")); raw != "" {
		parsed, err := parseID(raw)
		if err != nil {
			return nil, httpserver.BadRequest("run 必须是运行编号")
		}
		runID = parsed
	}
	limit := 20
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			limit = parsed
		}
	}
	limit = minInt(maxInt(limit, 1), 100)
	items, err := w.expectationCandidates(r.Context(), expectationFilter{
		kind: kind, date: date, forDate: forDate, runID: runID,
		limit: limit, formalOnly: query.Get("formal") == "true",
	})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		value := cloneMap(item.Envelope)
		value["run_id"] = strconvFormat(item.RunID)
		w.attachRecapDecisions(r.Context(), item.RunID, value)
		out = append(out, value)
	}
	return out, nil
}

// Project current approval separately; never mutate the archived candidates.
func (w *Workbench) attachRecapDecisions(ctx context.Context, id int64, report map[string]any) {
	if asString(report["kind"]) != "recap" {
		return
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT p.title,p.status,coalesce(a.status,'') FROM experience_proposal p LEFT JOIN agent_memory_artifact a ON a.id=p.applied_memory_id WHERE p.run_id=? AND p.source_type='recap' ORDER BY p.id`, id)
	if err != nil {
		return
	}
	defer rows.Close()
	decisions := map[string]string{}
	for rows.Next() {
		var title, status, current string
		if rows.Scan(&title, &status, &current) != nil {
			return
		}
		label := "状态待核实"
		switch status {
		case "approved":
			label = "已批准"
			if current == "active" {
				label = "已生效"
			} else if current != "" {
				label = "已批准 · 当前未生效"
			}
		case "rejected":
			label = "已驳回"
		case "pending":
			label = "待审批"
		}
		if _, duplicate := decisions[title]; duplicate {
			label = "同名提案 · 请查看经验管理"
		}
		decisions[title] = label
	}
	if rows.Err() == nil {
		report["proposal_states"] = decisions
	}
}

func (w *Workbench) expectationNextOpen(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	forDate, err := w.duckNextOpenDay(r.Context(), date)
	if err != nil {
		return nil, err
	}
	if forDate == "" {
		return map[string]any{
			"date": date, "for_date": nil, "versions": []any{},
			"pagination": map[string]any{"limit": 0, "returned": 0},
		}, nil
	}
	items, err := w.expectationCandidates(r.Context(), expectationFilter{
		kind: "postclose", date: date, forDate: forDate, limit: 20,
	})
	if err != nil {
		return nil, err
	}
	versions := make([]map[string]any, 0, len(items))
	for _, item := range items {
		value := cloneMap(item.Envelope)
		value["run_id"] = strconvFormat(item.RunID)
		versions = append(versions, value)
	}
	return map[string]any{
		"date": date, "for_date": forDate, "versions": versions,
		"pagination": map[string]any{"limit": 20, "returned": len(versions)},
	}, nil
}

func (w *Workbench) expectationPostclose(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	return w.generateExpectation(r, "postclose")
}

func (w *Workbench) expectationPreopen(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	return w.generateExpectation(r, "preopen")
}

func (w *Workbench) expectationRecap(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	return w.generateExpectation(r, "recap")
}

func (w *Workbench) generateExpectation(r *http.Request, kind string) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		Date string `json:"date"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	date := strings.TrimSpace(body.Date)
	if !validDate(date) {
		return 0, nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	if kind != "preopen" {
		if err := w.validateMarketTrigger(r.Context(), w.now(), date, false); err != nil {
			return 0, nil, err
		}
	}
	triggerKind := "expectation." + kind
	if result, called, err := w.callTrigger(r.Context(), triggerKind, map[string]any{"date": date, "kind": kind}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}

	ctx := r.Context()
	planDate := date
	forDate := date
	switch kind {
	case "postclose":
		if next, err := w.duckNextOpenDay(ctx, date); err != nil {
			return 0, nil, err
		} else if next != "" {
			forDate = next
		}
	case "preopen", "recap":
		if prev, err := w.duckPrevOpenDay(ctx, date); err != nil {
			return 0, nil, err
		} else if prev != "" {
			planDate = prev
		}
	}
	versionID := randomUUID()
	jobCode := "market_postclose_expectation"
	jobName := "盘后大盘预期"
	if kind == "preopen" {
		jobCode, jobName = "market_preopen_adjust", "盘前预期调整"
	}
	if kind == "recap" {
		jobCode, jobName = "market_postclose_review", "盘后复盘"
	}
	gaps := []string{"执行器未接入：运行已记录为排队，等待 Agent 执行循环"}
	envelope := map[string]any{
		"schema": expectationSchema, "namespace": "workbench", "output_type": "market_expectation",
		"kind": kind, "artifact_class": "nonformal",
		"version_id": versionID, "business_key": fmt.Sprintf("%s:%s:%s", kind, date, versionID),
		"target_date": date, "plan_date": planDate, "for_date": forDate,
		"rules_version": "expectation-rules-v2", "generator": "model",
		"scenarios": []any{}, "indices": []any{}, "facts": []any{}, "intraday": []any{},
		"messages": []any{}, "evidence": []any{}, "deviations": []any{},
		"recap_refs": []any{}, "memory_candidates": []any{}, "memory_applied": []any{},
		"formal": false, "non_formal_reason": "执行器未接入，运行尚未产出正式版本",
		"late": false, "gaps": gaps, "created_at": nowISO(w.now()),
	}
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: jobCode, JobName: jobName, JobType: "analysis",
		TargetDate: date, TriggerKind: "manual", Status: "queued",
		SessionPhase: kind, ScopeKey: "global",
		PipelineProtocol: pipelineSchema, SideEffectPolicy: "none",
		Artifacts: []any{envelope}, Gaps: gaps,
		AnalysisAt: nowISO(w.now()),
	})
	if err != nil {
		return 0, nil, err
	}
	envelope["run_id"] = strconvFormat(runID)
	envelope["reused"] = false
	envelope["status"] = "queued"
	return http.StatusCreated, envelope, nil
}

func cloneMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}
