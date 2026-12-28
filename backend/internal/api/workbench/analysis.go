package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/scheduler"
)

func parseAnalysisDomain(raw string) (string, error) {
	domain := strings.TrimSpace(raw)
	if _, ok := reviewDomains[domain]; !ok {
		return "", httpserver.BadRequest("domain 必须是 market / sector / pool_review / watch_research")
	}
	return domain, nil
}

func analysisDomainFromRequest(r *http.Request) string {
	if value := r.PathValue("domain"); value != "" {
		return value
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 5 && parts[0] == "api" && parts[1] == "workbench" && parts[2] == "analysis" {
		return parts[3]
	}
	return ""
}

func (w *Workbench) analysisTrigger(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	domain, err := parseAnalysisDomain(analysisDomainFromRequest(r))
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Mode         string `json:"mode"`
		TargetDate   string `json:"target_date"`
		ScopeKey     string `json:"scope_key"`
		ForceRefresh bool   `json:"force_refresh"`
		Question     string `json:"question"`
		Source       int64  `json:"source_run"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	mode := strings.TrimSpace(body.Mode)
	if mode == "intraday_shadow" || scheduler.IsResearchShadow(mode) {
		key := mode
		if key == "intraday_shadow" {
			key = "market_shadow"
		}
		if !research.ShadowModes()[key] {
			return 0, nil, httpserver.BadRequest("当前方向已暂停新影子委托，可继续回看历史记录")
		}
	}
	if mode == "intraday_shadow" {
		if domain != "market" || body.Source <= 0 || body.Question != "" || body.TargetDate != "" || body.ScopeKey != "" || body.ForceRefresh {
			return 0, nil, httpserver.BadRequest("盘中重判仅接受原运行号")
		}
		pair, _, err := research.ReassessmentInputs(r.Context(), w.store, body.Source, w.now())
		if err != nil {
			return 0, nil, httpserver.BadRequest(research.ErrNoPair.Error())
		}
		result, called, err := w.callTrigger(r.Context(), "analysis.trigger", map[string]any{"domain": "market", "mode": "market_shadow", "session_phase": "intraday", "target_date": pair.Day, "scope_key": "market_shadow", "simulation": true, "source_run": strconvFormat(body.Source), "question": "依据前后两个冻结时点，独立判断上证综指收盘预期是否需要调整。"})
		if err != nil {
			return 0, nil, err
		}
		if !called {
			return 0, nil, httpserver.BadRequest("影子执行器未配置")
		}
		return http.StatusAccepted, result, nil
	}
	if scheduler.IsResearchShadow(mode) {
		question := strings.TrimSpace(body.Question)
		if body.Source < 0 {
			return 0, nil, httpserver.BadRequest("冻结来源编号无效")
		}
		if (mode != "market_shadow" && domain != "sector") || (mode == "market_shadow" && domain != "market") || body.ScopeKey != "" || body.ForceRefresh || body.TargetDate != "" || question == "" || len(question) > 1800 {
			return 0, nil, httpserver.BadRequest("影子委托须匹配研究域，仅接受当日问题，不指定范围、日期或刷新")
		}
		day := beijingDate(w.now())
		params := map[string]any{"domain": domain, "mode": mode, "session_phase": "postclose", "scope_key": mode, "question": question, "simulation": true}
		if body.Source > 0 {
			s, err := research.FrozenSource(r.Context(), w.store, body.Source, mode)
			if err != nil {
				return 0, nil, httpserver.BadRequest(research.ErrFrozenSource.Error())
			}
			params["frozen_parent"] = strconvFormat(body.Source)
			day = beijingDate(s.Scope.At)
		} else if err := w.validateMarketTrigger(r.Context(), w.now(), day, false); err != nil {
			return 0, nil, err
		}
		params["target_date"] = day
		result, called, err := w.callTrigger(r.Context(), "analysis.trigger", params)
		if err != nil {
			return 0, nil, err
		}
		if !called {
			return 0, nil, httpserver.BadRequest("影子执行器未配置")
		}
		return http.StatusAccepted, result, nil
	}
	if mode != "intraday" && mode != "postclose_rerun" {
		return 0, nil, httpserver.BadRequest("mode 必须是 intraday 或 postclose_rerun")
	}
	targetDate := strings.TrimSpace(body.TargetDate)
	if targetDate != "" && !validDate(targetDate) {
		return 0, nil, httpserver.BadRequest("target_date 必须是 YYYY-MM-DD")
	}
	now := w.now()
	if targetDate == "" {
		targetDate = beijingDate(now)
	}
	if domain == "market" {
		if err := w.validateMarketTrigger(r.Context(), now, targetDate, mode == "intraday"); err != nil {
			return 0, nil, err
		}
	}
	sessionPhase := "postclose"
	if mode == "intraday" {
		sessionPhase = "intraday"
	}
	scopeKey := strings.TrimSpace(body.ScopeKey)
	if scopeKey == "" {
		scopeKey = "global"
	}
	params := map[string]any{
		"domain": domain, "mode": mode, "target_date": targetDate,
		"scope_key": scopeKey, "force_refresh": body.ForceRefresh,
		"session_phase": sessionPhase,
	}
	if result, called, err := w.callTrigger(r.Context(), "analysis.trigger", params); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusAccepted, value, nil
		}
	}

	jobCode := domainJobCode[domain]
	analysisAt := nowISO(w.now())
	runID, _, err := w.insertRun(r.Context(), insertRunInput{
		JobCode: jobCode, JobName: jobNameForDomain(domain), JobType: "analysis",
		TargetDate: targetDate, TriggerKind: "manual", Status: "queued",
		AnalysisAt: analysisAt, SessionPhase: sessionPhase,
		ScopeKey: scopeKey, PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", Gaps: []string{},
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusAccepted, map[string]any{
		"run_id": strconvFormat(runID), "status": "queued",
		"analysis_at":   analysisAt,
		"session_phase": sessionPhase, "side_effect_policy": "none",
		"analysis_at_provisional": true,
	}, nil
}

func (w *Workbench) validateMarketTrigger(ctx context.Context, now time.Time, date string, intraday bool) error {
	local := now.In(beijingLocation())
	today := local.Format(time.DateOnly)
	minute := 60*local.Hour() + local.Minute()
	if intraday && (date != today || minute < 9*60+30 || minute >= 15*60) {
		return &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "OUTSIDE_INTRADAY_WINDOW", Message: "盘中实时分析仅支持当天 09:30 至 15:00 前，午休按 11:30 分析"}
	}
	if !intraday && (date > today || date == today && minute < 15*60) {
		return &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "DAY_NOT_CLOSED", Message: "目标交易日尚未收盘，当天请使用盘中实时分析"}
	}
	open, err := w.duckTradingDayOpen(ctx, date)
	if err != nil {
		return err
	}
	if open == nil || !*open {
		return &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "NON_TRADING_DAY", Message: "目标日没有已确认的开市日历"}
	}
	return nil
}

func (w *Workbench) analysisRetry(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	domain, err := parseAnalysisDomain(analysisDomainFromRequest(r))
	if err != nil {
		return 0, nil, err
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return 0, nil, httpserver.BadRequest("runId 必须是数字")
	}
	codes := reviewDomains[domain]
	if domain == "market" {
		codes = append(append([]string{}, codes...), "market_news_preopen")
	}
	run, err := w.loadRunByID(ctxFrom(r), runID, codes)
	if err != nil {
		return 0, nil, err
	}
	if run == nil {
		return 0, nil, httpserver.NotFound(fmt.Sprintf("运行 %d 不属于 %s", runID, domain))
	}
	// The scheduler can recognize current Go snapshots from cron claims made
	// before the protocol was recorded. Legacy migrated analyses remain read-only.
	if run.PipelineProtocol == "" && !(domain == "market" && run.TriggerKind == "cron" && w.trigger != nil && run.SnapshotID != nil) {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "LEGACY_RUN",
			Message: "旧协议运行不支持分支级重试", Extra: map[string]any{"run_id": strconvFormat(runID)},
		}
	}
	if (run.SnapshotID == nil) && run.PipelineProtocol != evidenceSchema {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "SNAPSHOT_MISSING",
			Message: "这次运行没有冻结快照，不能按分支重试",
		}
	}
	if run.Status != "partial" && run.Status != "failed" {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "RUN_NOT_RETRYABLE",
			Message: fmt.Sprintf("运行当前状态是 %s，只有部分成功或失败才能重试分支", run.Status),
			Extra:   map[string]any{"run_id": strconvFormat(runID), "status": run.Status},
		}
	}
	active, err := w.loadRuns(ctxFrom(r), `r.job_id = ? AND COALESCE(r.scope_key, '') = ? AND r.status IN ('queued','acquiring','running','committing') AND r.id <> ?`,
		run.JobID, run.ScopeKey, run.ID)
	if err != nil {
		return 0, nil, err
	}
	if len(active) > 0 {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "SCOPE_BUSY",
			Message: "同任务同范围已有在途运行，先等它结束再重试",
			Extra: map[string]any{
				"active_run_id": strconvFormat(active[0].ID), "status": active[0].Status,
				"run_id": strconvFormat(runID),
			},
		}
	}
	params := map[string]any{"domain": domain, "run_id": strconvFormat(runID), "scope_key": run.ScopeKey, "job_code": run.Code}
	if result, called, err := w.callTrigger(r.Context(), "analysis.retry", params); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusAccepted, value, nil
		}
	}
	if domain == "market" && run.PipelineProtocol != evidenceSchema {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "LEGACY_RUN", Message: "旧协议运行不支持证据回放"}
	}
	now := nowISO(w.now())
	res, err := w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE job_run SET
		status = 'queued', attempt_count = COALESCE(attempt_count, 0) + 1,
		retry_requested_attempt = COALESCE(attempt_count, 0) + 1,
		next_retry_at = NULL, started_at = NULL, finished_at = NULL, pipeline_resume_stage = NULL,
		evidence_replay_only = CASE WHEN pipeline_protocol = ? THEN 1 ELSE 0 END
		WHERE id = ? AND status = ? AND COALESCE(attempt_count, 0) = ?`,
		evidenceSchema, run.ID, run.Status, run.AttemptCount)
	if err != nil {
		return 0, nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "RETRY_IN_PROGRESS",
			Message: "这次运行已经有人在对账或重试，稍后再看",
			Extra:   map[string]any{"active_run_id": strconvFormat(runID)},
		}
	}
	return http.StatusAccepted, map[string]any{
		"run_id": strconvFormat(runID), "status": "queued",
		"retried": true, "attempt": run.AttemptCount + 1,
		"updated_at": now,
	}, nil
}

type analysisIndexRow struct {
	RunID       int64
	Status      string
	Formal      bool
	DataMode    string
	Headline    any
	PublishedAt string
	SnapshotID  *int64
}

func (w *Workbench) analysisTimelineRoute(_ http.ResponseWriter, r *http.Request) (any, error) {
	domain, err := parseAnalysisDomain(analysisDomainFromRequest(r))
	if err != nil {
		return nil, err
	}
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	if domain != "market" && date == "" {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	scopeKey := strings.TrimSpace(r.URL.Query().Get("scope_key"))
	return w.analysisTimeline(r.Context(), domain, date, scopeKey)
}

func (w *Workbench) analysisTimeline(ctx context.Context, domain, date, scopeKey string) (map[string]any, error) {
	codes := reviewDomains[domain]
	if domain == "market" {
		codes = []string{"market_postclose_expectation", "market_preopen_adjust"}
	}
	args := make([]any, 0, len(codes)+3)
	for _, code := range codes {
		args = append(args, code)
	}
	query := jobRunSelect + " WHERE d.code IN (" + placeholderList(len(codes)) + ")"
	if date != "" {
		query += " AND r.target_date = ?"
		args = append(args, date)
	}
	if scopeKey != "" {
		query += " AND COALESCE(r.scope_key, '') = ?"
		args = append(args, scopeKey)
	}
	query += " ORDER BY COALESCE(r.analysis_at, r.created_at), r.id"
	runs, err := w.loadRunsQuery(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	indexes, err := w.loadAnalysisIndexes(ctx, runs)
	if err != nil {
		return nil, err
	}
	type point struct {
		date        string
		publishedAt string
		status      string
		indexStatus string
		item        map[string]any
	}
	points := make([]point, 0, len(runs))
	var latestDate string
	for _, run := range runs {
		index := indexes[run.ID]
		target := run.TargetDate
		var marketEnvelope map[string]any
		if domain == "market" {
			marketEnvelope = expectationEnvelope(run.Artifacts)
		}
		published := index != nil && (index.Status == "complete" || index.Status == "partial")
		if domain == "market" && !published {
			if marketEnvelope != nil && visibleMarketEnvelope(marketEnvelope) {
				if run.Status == "success" || run.Status == "partial" {
					published = true
				}
			}
		}
		if published && target > latestDate {
			latestDate = target
		}
		if domain == "market" && !published && !isActiveStatus(run.Status) && run.Status != "success" && run.Status != "partial" {
			continue
		}
		dataMode := "snapshot"
		headline := map[string]any{}
		formal := run.Formal
		indexStatus := ""
		publishedAt := firstNonEmpty(run.FinishedAt, run.CreatedAt)
		if index != nil {
			if index.DataMode != "" {
				dataMode = index.DataMode
			}
			if index.Headline != nil {
				headline = asMap(index.Headline)
				if headline == nil {
					headline = map[string]any{}
				}
			}
			formal = index.Formal
			indexStatus = index.Status
			publishedAt = firstNonEmpty(index.PublishedAt, publishedAt)
		}
		if index == nil && marketEnvelope != nil {
			formal = asBool(marketEnvelope["formal"])
		}
		if run.PipelineProtocol == evidenceSchema {
			dataMode = "tool_evidence"
		}
		pointValue := map[string]any{
			"run_id": strconvFormat(run.ID), "analysis_at": isoOrEmpty(firstNonEmpty(run.AnalysisAt, run.CreatedAt)),
			"session_phase": nilIfEmpty(run.SessionPhase), "trigger_kind": run.TriggerKind,
			"status": run.Status, "formal": formal, "published": published,
			"index_status": nilIfEmpty(indexStatus), "headline": headline,
			"data_mode":     dataMode,
			"awaiting_data": dataMode != "tool_evidence" && run.SnapshotID == nil && isActiveStatus(run.Status),
			"time_source": func() string {
				if run.PipelineProtocol == "" {
					return "legacy_proxy"
				}
				if run.PipelineProtocol == evidenceSchema {
					return "tool_evidence"
				}
				return "pipeline"
			}(),
		}
		if domain == "market" {
			pointValue["job_code"] = run.Code
			pointValue["task_run_id"] = strconvFormat(run.ID)
		}
		points = append(points, point{
			date: target, publishedAt: publishedAt,
			status: run.Status, indexStatus: indexStatus, item: pointValue,
		})
	}
	if domain == "market" && date == "" {
		if latestDate == "" {
			latestDate = beijingDate(w.now())
		}
		date = latestDate
	}
	items := make([]map[string]any, 0, len(points))
	var defaultRunID any
	for _, value := range points {
		if value.date != date {
			continue
		}
		items = append(items, value.item)
		if asBool(value.item["published"]) {
			if domain == "market" || (value.status == "success" && value.indexStatus != "partial") {
				defaultRunID = value.item["run_id"]
			}
		}
	}
	return map[string]any{
		"date": date, "domain": domain, "items": items, "default_run_id": defaultRunID,
	}, nil
}

func (w *Workbench) loadAnalysisIndexes(ctx context.Context, runs []*jobRun) (map[int64]*analysisIndexRow, error) {
	out := map[int64]*analysisIndexRow{}
	if len(runs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(runs))
	for _, run := range runs {
		args = append(args, run.ID)
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT run_id, COALESCE(status, ''),
		COALESCE(formal, 0), COALESCE(data_mode, ''), COALESCE(headline_json, '{}'),
		COALESCE(published_at, ''), snapshot_id FROM analysis_run_index
		WHERE run_id IN (`+placeholderList(len(runs))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID, formal, snapshot sql.NullInt64
		var status, mode, headline, published sql.NullString
		if err := rows.Scan(&runID, &status, &formal, &mode, &headline, &published, &snapshot); err != nil {
			return nil, err
		}
		row := &analysisIndexRow{
			RunID: runID.Int64, Status: status.String, Formal: formal.Int64 == 1,
			DataMode: mode.String, PublishedAt: isoOrEmpty(published.String),
			Headline: w.decodeJSONText(headline.String),
		}
		if snapshot.Valid {
			value := snapshot.Int64
			row.SnapshotID = &value
		}
		out[row.RunID] = row
	}
	return out, rows.Err()
}

func (w *Workbench) analysisRun(_ http.ResponseWriter, r *http.Request) (any, error) {
	domain, err := parseAnalysisDomain(analysisDomainFromRequest(r))
	if err != nil {
		return nil, err
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, httpserver.BadRequest("runId 必须是数字")
	}
	return w.analysisRunDetail(r.Context(), domain, runID)
}

func (w *Workbench) analysisRunDetail(ctx context.Context, domain string, runID int64) (map[string]any, error) {
	run, err := w.loadRunByID(ctx, runID, reviewDomains[domain])
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, httpserver.NotFound(fmt.Sprintf("运行 %d 不属于 %s", runID, domain))
	}
	runView := map[string]any{
		"run_id": strconvFormat(run.ID), "status": run.Status, "target_date": run.TargetDate,
		"session_phase":      nilIfEmpty(run.SessionPhase),
		"analysis_at":        isoOrEmpty(firstNonEmpty(run.AnalysisAt, run.CreatedAt)),
		"started_at":         nilIfEmpty(isoOrEmpty(run.StartedAt)),
		"finished_at":        nilIfEmpty(isoOrEmpty(run.FinishedAt)),
		"side_effect_policy": run.SideEffectPolicy, "formal": run.Formal,
		"trigger_kind": run.TriggerKind, "scope_key": run.ScopeKey,
		"data_mode": "snapshot", "gaps": ensureNonNilStrings(run.Gaps),
		"log": run.Log, "pipeline_protocol": nilIfEmpty(run.PipelineProtocol),
	}
	if domain == "market" {
		if envelope := expectationEnvelope(run.Artifacts); envelope != nil && (run.Status == "success" || run.Status == "partial") {
			report := cloneMap(envelope)
			report["run_id"] = strconvFormat(run.ID)
			w.attachRecapDecisions(ctx, run.ID, report)
			runView["formal"] = asBool(envelope["formal"])
			runView["data_mode"] = "legacy"
			return map[string]any{
				"run":          runView,
				"report":       report,
				"market_as_of": nilIfEmpty(run.EvidenceAnchorAt),
			}, nil
		}
	}
	result, err := w.readDomainResult(ctx, domain, runID)
	if err != nil {
		return nil, err
	}
	if run.PipelineProtocol == evidenceSchema {
		runView["data_mode"] = "tool_evidence"
		if domain == "market" {
			if result == nil && run.Status == "partial" && (run.Code == "market_preopen_adjust" || run.Code == "market_postclose_expectation") {
				indices, err := w.marketReceiptPreview(ctx, run)
				if err != nil {
					return nil, err
				}
				runView["formal"] = false
				return map[string]any{"run": runView, "unpublished": true, "conclusion": map[string]any{
					"indices": indices, "index_values": []any{}, "gaps": ensureNonNilStrings(run.Gaps), "as_of": nil, "for_date": nil,
				}}, nil
			}
			recap := asMap(result["recap_json"])
			gaps := append([]string{}, run.Gaps...)
			if _, ok := recap["gaps"]; ok {
				gaps = stringSlice(recap["gaps"])
			} else {
				gaps = stringSlice(result["gaps_json"])
			}
			errorCode := any(nil)
			if run.Status == "failed" && len(gaps) > 0 {
				errorCode = strings.SplitN(gaps[0], "：", 2)[0]
			}
			return map[string]any{
				"run":          runView,
				"market_as_of": recap["as_of"],
				"error_code":   errorCode,
				"conclusion": map[string]any{
					"commentary": result["commentary_json"], "indices": defaultEmptySlice(result["indices_json"]),
					"as_of": recap["as_of"], "for_date": recap["for_date"],
					"index_values": defaultEmptySlice(recap["index_values"]), "gaps": gaps,
				},
				"gaps": gaps,
			}, nil
		}
		branches, candidates := w.readAnalysisSectorBranches(ctx, run, true)
		var review any
		if domain == "sector" && asMap(run.RunSnapshot["sector_runtime"])["reviewer"] != nil {
			review = map[string]any{"status": "pending", "items": []any{}, "shortfall": ""}
			if run.Status == "success" || run.Status == "partial" {
				if saved := findArtifact(run.Artifacts, branchArtifactKind)["review"]; saved != nil {
					review = saved
				}
			}
		}
		sectorGaps := append([]string{}, run.Gaps...)
		if isActiveStatus(run.Status) {
			sectorGaps = uniqueStrings(append(sectorGaps, stringSlice(asMap(run.RunSnapshot["sector_runtime"])["gaps"])...))
		}
		return map[string]any{
			"run":          runView,
			"branches":     branches,
			"review":       review,
			"candidates":   candidates,
			"market_as_of": nilIfEmpty(run.EvidenceAnchorAt),
			"for_date":     nilIfEmpty(runSnapshotForDate(run.RunSnapshot)),
			"adopt":        nil,
			"error_code":   nil,
			"gaps":         ensureNonNilStrings(sectorGaps),
		}, nil
	}

	var snapshot any
	var facts any = []any{}
	if run.SnapshotID != nil {
		summary, err := w.readSnapshotSummary(ctx, *run.SnapshotID)
		if err != nil {
			return nil, err
		}
		snapshot = summary
		if summary != nil {
			if part, err := w.readSnapshotPart(ctx, *run.SnapshotID, "indices"); err == nil && part != nil {
				facts = part["payload"]
			}
		}
	}
	out := map[string]any{
		"run": runView, "snapshot": snapshot, "result": result, "facts": facts,
	}
	if domain == "sector" {
		branches, candidates := w.readAnalysisSectorBranches(ctx, run, false)
		out["branches"] = branches
		out["candidates"] = candidates
		out["adopt"] = adoptEligibility(run, run.SnapshotID != nil)
	} else {
		out["branches"] = []any{}
		out["candidates"] = []any{}
		out["adopt"] = nil
	}
	return out, nil
}

// Only project accepted receipts belonging to this run's frozen analyst. A
// preview is never added to the published timeline or formal prior selectors.
func (w *Workbench) marketReceiptPreview(ctx context.Context, run *jobRun) ([]map[string]any, error) {
	out := []map[string]any{}
	agents := asSlice(run.RunSnapshot["agents"])
	if len(agents) != 1 {
		return out, nil
	}
	a := asMap(agents[0])
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT content FROM task_submission WHERE run_id=? AND task_code=? AND stage='market_conclusion' AND schema_version='submission.v1' AND branch_id=? AND agent_id=? AND agent_version_id=? AND model_id=? ORDER BY id`, run.ID, run.Code, asString(a["branch_id"]), asInt(a["agent_id"]), asInt(a["agent_version_id"]), asInt(a["model_id"]))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byCode := map[string]map[string]any{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		item := asMap(w.decodeLooseJSON(raw))
		if len(asSlice(item["scenarios"])) == 3 {
			byCode[asString(item["index_code"])] = item
		}
	}
	for _, code := range []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"} {
		if item := byCode[code]; item != nil {
			out = append(out, item)
		}
	}
	return out, rows.Err()
}

func (w *Workbench) readDomainResult(ctx context.Context, domain string, runID int64) (map[string]any, error) {
	table := domainResultTable[domain]
	if table == "" {
		return nil, nil
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, "SELECT * FROM "+table+" WHERE run_id = ?", runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		return nil, rows.Err()
	}
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for index := range values {
		ptrs[index] = &values[index]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for index, column := range columns {
		value := values[index]
		switch item := value.(type) {
		case nil:
			out[column] = nil
		case []byte:
			out[column] = w.decodeLooseJSON(string(item))
		case string:
			out[column] = w.decodeLooseJSON(item)
		case time.Time:
			out[column] = nowISO(item)
		default:
			out[column] = item
		}
	}
	return out, rows.Err()
}

func (w *Workbench) decodeLooseJSON(raw string) any {
	text := raw
	if strings.HasPrefix(text, "zstd:") {
		resolved, err := w.resolveText(text)
		if err != nil {
			return nil
		}
		text = resolved
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var value any
		if json.Unmarshal([]byte(trimmed), &value) == nil {
			return value
		}
	}
	return raw
}

func (w *Workbench) analysisSnapshot(_ http.ResponseWriter, r *http.Request) (any, error) {
	snapshotID, err := parseID(r.PathValue("snapshotId"))
	if err != nil {
		return nil, httpserver.BadRequest("snapshotId 必须是数字")
	}
	partKey := strings.TrimSpace(r.URL.Query().Get("part"))
	if partKey != "" {
		part, err := w.readSnapshotPart(r.Context(), snapshotID, partKey)
		if err != nil {
			return nil, err
		}
		if part == nil {
			return nil, httpserver.NotFound(fmt.Sprintf("快照 %d 没有分段 %s", snapshotID, partKey))
		}
		return part, nil
	}
	summary, err := w.readSnapshotSummary(r.Context(), snapshotID)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, httpserver.NotFound(fmt.Sprintf("快照 %d 不存在", snapshotID))
	}
	return summary, nil
}

func (w *Workbench) readSnapshotSummary(ctx context.Context, snapshotID int64) (map[string]any, error) {
	var id, runID, complete sql.NullInt64
	var domain, tradeDate, forDate, phase, asOf, captured, coverageRaw, gapsRaw, digest sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, run_id, COALESCE(domain, ''),
		COALESCE(trade_date, ''), COALESCE(for_date, ''), COALESCE(session_phase, ''),
		COALESCE(as_of, ''), COALESCE(captured_at, ''), COALESCE(complete, 0),
		COALESCE(coverage_json, '{}'), COALESCE(gaps_json, '[]'), COALESCE(digest_sha256, '')
		FROM analysis_snapshot WHERE id = ?`, snapshotID,
	).Scan(&id, &runID, &domain, &tradeDate, &forDate, &phase, &asOf, &captured,
		&complete, &coverageRaw, &gapsRaw, &digest)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	partsRows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT part_key, data_source,
		COALESCE(as_of, ''), COALESCE(fetched_at, ''), COALESCE(row_count, 0), COALESCE(payload_sha256, '')
		FROM analysis_snapshot_part WHERE snapshot_id = ? ORDER BY part_key`, snapshotID)
	if err != nil {
		return nil, err
	}
	defer partsRows.Close()
	parts := []map[string]any{}
	for partsRows.Next() {
		var key, source, partAsOf, fetched, sha sql.NullString
		var count sql.NullInt64
		if err := partsRows.Scan(&key, &source, &partAsOf, &fetched, &count, &sha); err != nil {
			return nil, err
		}
		parts = append(parts, map[string]any{
			"part_key": key.String, "data_source": source.String,
			"as_of": isoOrEmpty(partAsOf.String), "fetched_at": nilIfEmpty(isoOrEmpty(fetched.String)),
			"row_count": count.Int64, "payload_sha256": sha.String,
		})
	}
	return map[string]any{
		"snapshot_id": id.Int64, "run_id": strconvFormat(runID.Int64),
		"domain": domain.String, "trade_date": tradeDate.String,
		"for_date": forDate.String, "session_phase": phase.String,
		"as_of": isoOrEmpty(asOf.String), "captured_at": nilIfEmpty(isoOrEmpty(captured.String)),
		"complete": complete.Int64 == 1, "digest": digest.String,
		"coverage": w.decodeJSONText(coverageRaw.String),
		"gaps":     defaultEmptySlice(w.decodeJSONText(gapsRaw.String)),
		"parts":    parts,
	}, partsRows.Err()
}

func (w *Workbench) readSnapshotPart(ctx context.Context, snapshotID int64, partKey string) (map[string]any, error) {
	var id sql.NullInt64
	var key, source, asOf, payloadRaw, sha, algo, fetched sql.NullString
	var rowCount sql.NullInt64
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, part_key, data_source,
		COALESCE(as_of, ''), COALESCE(payload_json, ''), COALESCE(payload_sha256, ''),
		COALESCE(algo_version, ''), COALESCE(fetched_at, ''), COALESCE(row_count, 0)
		FROM analysis_snapshot_part WHERE snapshot_id = ? AND part_key = ?`, snapshotID, partKey,
	).Scan(&id, &key, &source, &asOf, &payloadRaw, &sha, &algo, &fetched, &rowCount)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	payloadText, err := w.resolveText(payloadRaw.String)
	if err != nil {
		return nil, err
	}
	var payload any
	if strings.TrimSpace(payloadText) != "" {
		if err := json.Unmarshal([]byte(payloadText), &payload); err != nil {
			payload = payloadText
		}
	}
	return map[string]any{
		"snapshot_id": snapshotID, "part_key": key.String,
		"data_source": source.String, "payload": payload,
	}, nil
}

func (w *Workbench) analysisAdoptQuota(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, httpserver.BadRequest("runId 必须是数字")
	}
	return w.adoptQuota(r.Context(), runID)
}

func (w *Workbench) adoptQuota(ctx context.Context, runID int64) (map[string]any, error) {
	codes, err := w.adoptedCodes(ctx, runID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"used": len(codes), "remaining": maxInt(intradayAdoptLimit-len(codes), 0),
		"limit": intradayAdoptLimit, "codes": codes,
	}, nil
}

func (w *Workbench) adoptedCodes(ctx context.Context, runID int64) ([]string, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT DISTINCT instrument_code
		FROM workbench_pool_entry
		WHERE adopted_from_run_id = ? AND entry_origin = 'intraday_confirmed'
		ORDER BY instrument_code`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	codes := []string{}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		codes = append(codes, code)
	}
	return codes, rows.Err()
}

func (w *Workbench) analysisAdopt(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return 0, nil, httpserver.BadRequest("runId 必须是数字")
	}
	var body struct {
		Action         string `json:"action"`
		InstrumentCode string `json:"instrument_code"`
		BoardCode      string `json:"board_code"`
		BranchID       string `json:"branch_id"`
		SubmissionID   string `json:"submission_id"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	if body.Action != "add_to_pool" {
		return 0, nil, httpserver.BadRequest("action 目前只支持 add_to_pool")
	}
	code := normalizeCode(body.InstrumentCode)
	boardCode := strings.TrimSpace(body.BoardCode)
	branchID := strings.TrimSpace(body.BranchID)
	submissionID := strings.TrimSpace(body.SubmissionID)
	if !looksLikeStockCode(code) {
		return 0, nil, httpserver.BadRequest("instrument_code 必须是 6 位代码加 .SH/.SZ/.BJ")
	}
	if boardCode == "" {
		return 0, nil, httpserver.BadRequest("board_code 必须提供")
	}
	if branchID == "" {
		return 0, nil, httpserver.BadRequest("branch_id 必须提供（采纳归属到冻结分支）")
	}
	if _, err := parseID(submissionID); err != nil {
		return 0, nil, httpserver.BadRequest("submission_id 必须提供（候选回执行 id）")
	}
	ctx := r.Context()
	runs, err := w.loadRunsQuery(ctx, jobRunSelect+" WHERE r.id = ? LIMIT 1", runID)
	if err != nil {
		return 0, nil, err
	}
	if len(runs) == 0 {
		return 0, nil, httpserver.NotFound(fmt.Sprintf("运行 %d 不存在", runID))
	}
	run := runs[0]
	if run.Code != "workbench_sector_analysis" {
		return 0, nil, httpserver.BadRequest(fmt.Sprintf("运行 %d 不是板块分析运行", runID))
	}
	if run.PipelineProtocol != pipelineSchema {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_LEGACY_RUN", Message: "旧协议运行没有冻结分支与回执，不能手动采纳"}
	}
	if run.SessionPhase != "intraday" {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_INTRADAY_ONLY", Message: "手动采纳只用于盘中板块运行；盘后按自动入池额度执行"}
	}
	if run.SideEffectPolicy != "none" {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_POLICY_MISMATCH", Message: "本次运行不是零自动副作用口径，拒绝手动采纳"}
	}
	if run.Status != "success" && run.Status != "partial" {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_RUN_NOT_PUBLISHED", Message: fmt.Sprintf("运行状态 %s，尚未发布结论", run.Status)}
	}
	today := beijingDate(w.now())
	if run.TargetDate != today {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_RUN_EXPIRED", Message: fmt.Sprintf("盘中运行 %d 的目标日 %s 不是今天（%s）", run.ID, run.TargetDate, today)}
	}
	if run.SnapshotID == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_SNAPSHOT_MISSING", Message: "本次运行没有冻结快照，无法核对候选来源"}
	}
	agents := asSlice(run.RunSnapshot["agents"])
	var branch map[string]any
	for _, item := range agents {
		agent := asMap(item)
		if asString(agent["branch_id"]) == branchID {
			branch = agent
			break
		}
	}
	if branch == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_BRANCH_NOT_FROZEN", Message: fmt.Sprintf("分支 %s 不在本次运行的冻结身份里", branchID)}
	}
	var contentRaw string
	err = w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(content, '') FROM task_submission
		WHERE id = ? AND run_id = ? AND branch_id = ? AND stage = 'sector_candidates'`,
		submissionID, runID, branchID).Scan(&contentRaw)
	if err == sql.ErrNoRows {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPT_RECEIPT_MISMATCH", Message: "候选回执不属于该运行该分支，拒绝采纳"}
	}
	if err != nil {
		return 0, nil, err
	}
	contentText, err := w.resolveText(contentRaw)
	if err != nil {
		return 0, nil, err
	}
	var content map[string]any
	_ = json.Unmarshal([]byte(contentText), &content)
	var final map[string]any
	for _, item := range asSlice(content["candidates"]) {
		candidate := asMap(item)
		if normalizeCode(asString(candidate["code"])) == code && asString(candidate["board_code"]) == boardCode {
			final = candidate
			break
		}
	}
	if final == nil {
		return 0, nil, httpserver.BadRequest(fmt.Sprintf("%s（%s）不在该回执里", code, boardCode))
	}
	existingRows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, instrument_code, agent_id,
		agent_version_id, source_ref, COALESCE(adopted_from_run_id, 0), entry_origin,
		COALESCE(adopted_branch_id, ''), COALESCE(adopted_submission_id, 0)
		FROM workbench_pool_entry
		WHERE adopted_from_run_id = ? AND entry_origin = 'intraday_confirmed' AND instrument_code = ?
		ORDER BY id LIMIT 1`, runID, code)
	if err != nil {
		return 0, nil, err
	}
	existing := map[string]any{}
	if existingRows.Next() {
		var id, agentID, versionID, adoptedRun, adoptedSubmission sql.NullInt64
		var instrument, sourceRef, origin, adoptedBranch sql.NullString
		if err := existingRows.Scan(&id, &instrument, &agentID, &versionID, &sourceRef,
			&adoptedRun, &origin, &adoptedBranch, &adoptedSubmission); err != nil {
			existingRows.Close()
			return 0, nil, err
		}
		existing = map[string]any{
			"id": id.Int64, "instrument_code": instrument.String,
			"agent_id": strconvFormat(agentID.Int64), "agent_version_id": strconvFormat(versionID.Int64),
			"source_ref": sourceRef.String, "adopted_branch_id": nilIfEmpty(adoptedBranch.String),
			"adopted_submission_id": func() any {
				if adoptedSubmission.Valid {
					return strconvFormat(adoptedSubmission.Int64)
				}
				return nil
			}(),
		}
	}
	existingRows.Close()
	codes, err := w.adoptedCodes(ctx, runID)
	if err != nil {
		return 0, nil, err
	}
	if len(existing) > 0 {
		known := existing["adopted_branch_id"] != nil && existing["adopted_submission_id"] != nil
		originalBoard := boardCodeOfSourceRef(asString(existing["source_ref"]))
		return http.StatusOK, map[string]any{
			"created": false, "instrument_code": existing["instrument_code"],
			"board_code": originalBoard,
			"entry_id":   existing["id"], "entry_origin": "intraday_confirmed",
			"source_run_id": strconvFormat(runID), "branch_id": existing["adopted_branch_id"],
			"agent_id": existing["agent_id"], "agent_version_id": existing["agent_version_id"],
			"submission_id": existing["adopted_submission_id"], "provenance_known": known,
			"used": len(codes), "remaining": maxInt(intradayAdoptLimit-len(codes), 0),
			"limit": intradayAdoptLimit,
			"reason": func() string {
				if known {
					return "本次运行已采纳过该标的，返回原采纳归属"
				}
				return "本次运行已采纳过该标的；首次采纳的分支与回执未落库（旧记录），来源未知"
			}(),
		}, nil
	}
	if len(codes) >= intradayAdoptLimit {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "RUN_ADOPT_QUOTA_EXHAUSTED",
			Message: fmt.Sprintf("本次运行已手动采纳 %d 只，达到每次 %d 只上限", len(codes), intradayAdoptLimit),
			Extra:   map[string]any{"used": len(codes), "limit": intradayAdoptLimit},
		}
	}
	agentID := asString(branch["agent_id"])
	versionID := asString(branch["agent_version_id"])
	evidence := evidenceFromCandidate(final, fmt.Sprintf("采纳来源：run %d｜分支 %s｜回执 %s", runID, branchID, submissionID))
	invalidation := asString(asMap(final["entry"])["invalidation"])
	result, err := w.addPoolEntry(ctx, addPoolEntryInput{
		InstrumentCode: code, AgentID: agentID, AgentVersionID: versionID,
		SourceRunID: strconvFormat(runID), BoardCode: boardCode,
		EntryDate: run.TargetDate, Evidence: evidence, Invalidation: invalidation,
		Origin: "intraday_confirmed", AdoptedFromRunID: strconvFormat(runID),
		AdoptedBranchID: branchID, AdoptedSubmissionID: submissionID,
		EnforceDailyLimit: false, RequireInArtifact: false,
	})
	if err != nil {
		return 0, nil, err
	}
	nextUsed := len(codes)
	if !result.Idempotent {
		nextUsed++
	}
	return http.StatusCreated, map[string]any{
		"created": !result.Idempotent, "instrument_code": code,
		"board_code": boardCode, "entry_id": nilIfEmpty(result.ID),
		"entry_origin": "intraday_confirmed", "source_run_id": strconvFormat(runID),
		"branch_id": branchID, "agent_id": agentID, "agent_version_id": versionID,
		"submission_id": submissionID, "provenance_known": true,
		"used": nextUsed, "remaining": maxInt(intradayAdoptLimit-nextUsed, 0),
		"limit": intradayAdoptLimit,
		"reason": func() any {
			if result.Idempotent {
				return "本次运行已采纳过该标的"
			}
			return nil
		}(),
	}, nil
}

func (w *Workbench) readAnalysisSectorBranches(
	ctx context.Context, run *jobRun, evidenceOnly bool,
) ([]map[string]any, []map[string]any) {
	agents := asSlice(run.RunSnapshot["agents"])
	agentNames := map[string]string{}
	var agentIDs []string
	for _, item := range agents {
		if id := asString(asMap(item)["agent_id"]); id != "" {
			agentIDs = append(agentIDs, id)
		}
	}
	agentIDs = uniqueStrings(agentIDs)
	if len(agentIDs) > 0 {
		args := anyArgs(agentIDs)
		if nameRows, err := w.store.OLTP.Reader.QueryContext(ctx,
			"SELECT id, COALESCE(name, '') FROM agent WHERE id IN ("+placeholderList(len(agentIDs))+")", args...); err == nil {
			for nameRows.Next() {
				var id sql.NullInt64
				var name sql.NullString
				if nameRows.Scan(&id, &name) == nil {
					agentNames[strconvFormat(id.Int64)] = name.String
				}
			}
			nameRows.Close()
		}
	}
	preview := evidenceOnly && isActiveStatus(run.Status)
	published := true
	if evidenceOnly && !preview {
		published = false
		var count int
		if err := w.store.OLTP.Reader.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM analysis_run_index WHERE run_id = ?", run.ID).Scan(&count); err == nil {
			published = count > 0
		}
	}
	var branches []map[string]any
	var allCandidates []map[string]any
	for _, item := range agents {
		agent := asMap(item)
		branchID := asString(agent["branch_id"])
		versionID := asString(agent["agent_version_id"])
		submissions, err := w.readTaskSubmissions(ctx, run.ID, agent, preview)
		if err != nil {
			continue
		}
		// A branch receipt is durable before the final report exists. Never expose a draft
		// or rely on artifact slots left over from an earlier attempt during a retry.
		if preview && (len(submissions) == 0 || submissions[len(submissions)-1]["stage"] != "sector_complete") {
			continue
		}
		var boards []map[string]any
		var candidates []map[string]any
		var submissionID, versionNo, emptyReason any
		var opinions []any
		for _, submission := range submissions {
			content := asMap(submission["content"])
			if rows := asSlice(content["opinions"]); len(rows) > 0 {
				opinions = rows
			}
			if submission["stage"] == "sector_complete" {
				emptyReason = content["empty_reason"]
			}
			if asString(submission["stage"]) == "sector_candidates" {
				// Tool-evidence receipts contain the cumulative selection, not a delta.
				if evidenceOnly {
					candidates = nil
				}
				submissionID = strconvFormat(asInt(submission["id"]))
				versionNo = asInt(submission["version_no"])
			}
			for _, boardValue := range asSlice(content["boards"]) {
				board := asMap(boardValue)
				boards = append(boards, map[string]any{
					"board_code": asString(board["board_code"]), "name": nil,
					"reason":        asString(board["reason"]),
					"evidence_refs": defaultEmptySlice(board["evidence_refs"]),
				})
			}
			for _, candidateValue := range asSlice(content["candidates"]) {
				candidate := asMap(candidateValue)
				entry := asMap(candidate["entry"])
				candidates = append(candidates, map[string]any{
					"instrument_code":    asString(candidate["code"]),
					"board_code":         nilIfEmpty(asString(candidate["board_code"])),
					"name":               nil,
					"reason":             nilIfEmpty(asString(candidate["reason"])),
					"recomputed":         defaultEmptySlice(candidate["recomputed"]),
					"case_impact":        candidate["case_impact"],
					"counter_evidence":   sectorCounterLabels(candidate["counter_evidence"]),
					"evidence_refs":      defaultEmptySlice(candidate["evidence_refs"]),
					"indicators":         defaultEmptySlice(candidate["indicators"]),
					"entry":              entry,
					"invalidation":       nilIfEmpty(asString(entry["invalidation"])),
					"submission_id":      submissionID,
					"receipt_version_no": versionNo,
				})
			}
		}
		status := "unknown"
		completed := false
		if preview {
			status, completed = "success", true
		} else if artifact := findArtifact(run.Artifacts, branchArtifactKind); artifact != nil {
			if slot := asMap(asMap(artifact["slots"])[versionID]); slot != nil {
				status = asString(slot["status"])
				completed = status == "success"
			}
		}
		if evidenceOnly {
			if !published {
				status = "unpublished"
			}
			if !completed {
				boards, candidates, emptyReason = nil, nil, nil
			}
		}
		for _, board := range boards {
			board["name"] = w.instrumentName(ctx, asString(board["board_code"]))
		}
		for _, candidate := range candidates {
			candidate["name"] = w.instrumentName(ctx, asString(candidate["instrument_code"]))
			candidate["branch_id"] = branchID
			allCandidates = append(allCandidates, candidate)
		}
		if !completed || !published {
			opinions = nil
		}
		branches = append(branches, map[string]any{
			"branch_id": branchID, "agent_id": asString(agent["agent_id"]),
			"agent_name": nilIfEmpty(agentNames[asString(agent["agent_id"])]), "version_no": asInt(agent["version_no"]),
			"status": status, "error": nil, "completed": completed,
			"empty_reason": emptyReason, "read_only": evidenceOnly,
			"opinions": defaultEmptySlice(opinions),
			"boards":   defaultEmptySlice(boards), "candidates": defaultEmptySlice(candidates),
		})
	}
	if branches == nil {
		branches = []map[string]any{}
	}
	if allCandidates == nil {
		allCandidates = []map[string]any{}
	}
	return branches, allCandidates
}

func (w *Workbench) readTaskSubmissions(ctx context.Context, runID int64, agent map[string]any, preview bool) ([]map[string]any, error) {
	query := `SELECT id, COALESCE(stage, ''),
		COALESCE(version_no, 0), COALESCE(content, '') FROM task_submission
		WHERE run_id = ? AND branch_id = ?`
	args := []any{runID, asString(agent["branch_id"])}
	if preview {
		// Match the frozen identity and receipt order used by executor.readSectorState.
		query += ` AND task_code='workbench_sector_analysis' AND schema_version='v1'
			AND agent_id=? AND agent_version_id=? AND model_id=?
			AND stage IN ('sector_boards','sector_candidates','sector_complete') ORDER BY id`
		args = append(args, asInt(agent["agent_id"]), asInt(agent["agent_version_id"]), asInt(agent["model_id"]))
	} else {
		query += ` ORDER BY version_no, id`
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, version sql.NullInt64
		var stage, contentRaw sql.NullString
		if err := rows.Scan(&id, &stage, &version, &contentRaw); err != nil {
			return nil, err
		}
		text, err := w.resolveText(contentRaw.String)
		if err != nil {
			return nil, err
		}
		var content any
		if err := json.Unmarshal([]byte(text), &content); preview && err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id.Int64, "stage": stage.String, "version_no": version.Int64,
			"content": content,
		})
	}
	return out, rows.Err()
}

func (w *Workbench) instrumentName(ctx context.Context, code string) any {
	if code == "" {
		return nil
	}
	instruments, err := w.duckInstrumentsByCodes(ctx, []string{code})
	if err == nil && instruments[code].Name != "" {
		return instruments[code].Name
	}
	return nil
}

func adoptEligibility(run *jobRun, hasSnapshot bool) map[string]any {
	fail := func(reason string) map[string]any {
		return map[string]any{"eligible": false, "reason": reason}
	}
	if run.PipelineProtocol != pipelineSchema {
		return fail("旧协议运行没有冻结分支与候选回执，只能查阅")
	}
	if !hasSnapshot {
		return fail("本次运行没有冻结快照，无法核对候选")
	}
	if run.SessionPhase != "intraday" {
		return fail("仅盘中运行的候选可手动采纳")
	}
	if run.SideEffectPolicy != "none" {
		return fail("本次运行不是零自动副作用口径")
	}
	if run.Status != "success" && run.Status != "partial" {
		return fail(fmt.Sprintf("运行状态 %s，尚未发布结论", run.Status))
	}
	if run.TargetDate != beijingDate(time.Now()) {
		return fail(fmt.Sprintf("运行属于 %s，不是今天，不能采纳", run.TargetDate))
	}
	return map[string]any{"eligible": true, "reason": nil}
}

func (w *Workbench) loadRunByID(ctx context.Context, id int64, codes []string) (*jobRun, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	args := []any{id}
	for _, code := range codes {
		args = append(args, code)
	}
	runs, err := w.loadRunsQuery(ctx, jobRunSelect+" WHERE r.id = ? AND d.code IN ("+
		placeholderList(len(codes))+") LIMIT 1", args...)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, nil
	}
	return runs[0], nil
}

func createdAtOrNow(value string, now time.Time) string {
	if strings.TrimSpace(value) == "" {
		return nowISO(now)
	}
	return isoOrEmpty(value)
}

func ctxFrom(r *http.Request) context.Context {
	if r == nil {
		return context.Background()
	}
	return r.Context()
}

func strconvFormat(value int64) string {
	return strconv.FormatInt(value, 10)
}

func looksLikeStockCode(code string) bool {
	if len(code) != 9 {
		return false
	}
	for index, char := range code[:6] {
		_ = index
		if char < '0' || char > '9' {
			return false
		}
	}
	return strings.HasSuffix(code, ".SH") || strings.HasSuffix(code, ".SZ") || strings.HasSuffix(code, ".BJ")
}

func boardCodeOfSourceRef(sourceRef string) any {
	parts := strings.Split(sourceRef, ":")
	if len(parts) >= 5 && parts[0] == "sector" {
		return parts[4]
	}
	return nil
}

func evidenceFromCandidate(candidate map[string]any, provenance string) string {
	var parts []string
	if provenance != "" {
		parts = append(parts, provenance)
	}
	if reason := strings.TrimSpace(asString(candidate["reason"])); reason != "" {
		parts = append(parts, reason)
	}
	var indicators []string
	for _, item := range asSlice(candidate["indicators"]) {
		indicator := asMap(item)
		text := strings.TrimSpace(asString(indicator["name"]) + " " + asString(indicator["value"]))
		if unit := asString(indicator["unit"]); unit != "" {
			text += " " + unit
		}
		if text != "" {
			indicators = append(indicators, text)
		}
	}
	if len(indicators) > 0 {
		parts = append(parts, strings.Join(indicators, "；"))
	}
	if entry := asMap(candidate["entry"]); entry != nil {
		parts = append(parts, fmt.Sprintf("介入条件 %s｜失效 %s",
			firstNonEmpty(asString(entry["condition"]), "—"),
			firstNonEmpty(asString(entry["invalidation"]), "—")))
	}
	return strings.Join(parts, "；")
}

// Keep the existing string-list response for historical and current reports.
func sectorCounterLabels(value any) []string {
	labels := []string{}
	for _, item := range asSlice(value) {
		if legacy, ok := item.(string); ok {
			if strings.TrimSpace(legacy) != "" {
				labels = append(labels, legacy)
			}
			continue
		}
		row := asMap(item)
		text, _ := row["text"].(string)
		ref, _ := row["evidence_ref"].(string)
		kind, _, _ := strings.Cut(ref, ":")
		source := map[string]string{"quote": "盘中行情", "market_bar": "日线行情", "fundamental_snapshot": "财报", "valuation_snapshot": "估值", "disclosure": "公告", "research_news": "消息"}[kind]
		if source != "" && strings.TrimSpace(text) != "" {
			labels = append(labels, source+" · "+text)
		}
	}
	return labels
}

func defaultEmptySlice(value any) any {
	if value == nil {
		return []any{}
	}
	return value
}

func jobNameForDomain(domain string) string {
	switch domain {
	case "market":
		return "盘后大盘预期"
	case "sector":
		return "板块分析与筛选"
	case "pool_review":
		return "系统关注池每日复核"
	case "watch_research":
		return "自选研究每日复核"
	default:
		return domain
	}
}
