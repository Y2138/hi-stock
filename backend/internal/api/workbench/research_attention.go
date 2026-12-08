package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

var objectCodePattern = regexp.MustCompile(`^[A-Z0-9._-]{1,32}$`)

type attentionCandidate struct {
	RunID    int64
	Envelope map[string]any
}

func (w *Workbench) attentionLatest(ctx context.Context) (map[string]attentionCandidate, error) {
	runs, err := w.loadRuns(ctx, "d.code = ?", "workbench_attention")
	if err != nil {
		return nil, err
	}
	out := map[string]attentionCandidate{}
	for _, run := range runs {
		if len(run.Artifacts) == 0 {
			continue
		}
		envelope := asMap(run.Artifacts[0])
		if envelope == nil || asString(envelope["schema"]) != attentionSchema {
			continue
		}
		key := asString(envelope["object_key"])
		if key == "" {
			continue
		}
		current, exists := out[key]
		if !exists || run.ID > current.RunID {
			out[key] = attentionCandidate{RunID: run.ID, Envelope: envelope}
		}
	}
	return out, nil
}

func (w *Workbench) attentionList(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit := 20
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconvAtoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			return nil, httpserver.BadRequest("limit 非法")
		}
		limit = parsed
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		parsed, err := strconvAtoi(raw)
		if err != nil || parsed < 0 {
			return nil, httpserver.BadRequest("offset 非法")
		}
		offset = parsed
	}
	keyword := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("q")))
	latest, err := w.attentionLatest(r.Context())
	if err != nil {
		return nil, err
	}
	keys := sortedMapKeys(latest)
	filtered := []attentionCandidate{}
	for _, key := range keys {
		candidate := latest[key]
		if keyword != "" && !strings.Contains(strings.ToUpper(asString(candidate.Envelope["code"])), keyword) &&
			!strings.Contains(strings.ToUpper(key), keyword) {
			continue
		}
		filtered = append(filtered, candidate)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return asString(filtered[i].Envelope["object_key"]) < asString(filtered[j].Envelope["object_key"])
	})
	total := len(filtered)
	start := minInt(offset, total)
	end := minInt(start+limit, total)
	items := []map[string]any{}
	for _, candidate := range filtered[start:end] {
		items = append(items, attentionSubject(candidate.Envelope, candidate.RunID))
	}
	return map[string]any{"items": items, "total": total, "limit": limit, "offset": offset}, nil
}

func attentionSubject(envelope map[string]any, runID int64) map[string]any {
	changedAt := isoOrEmpty(asString(envelope["changed_at"]))
	changedDate := asString(envelope["changed_date"])
	if changedDate == "" {
		changedDate = dateOfTimestamp(changedAt)
	}
	return map[string]any{
		"object_key":  asString(envelope["object_key"]),
		"object_type": asString(envelope["object_type"]),
		"code":        asString(envelope["code"]), "status": asString(envelope["status"]),
		"revision": asInt(envelope["revision"]), "note": envelope["note"],
		"source": envelope["source"], "changed_at": changedAt, "changed_date": changedDate,
		"run_id": strconvFormat(runID), "version_id": asString(envelope["version_id"]),
	}
}

func (w *Workbench) attentionDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	objectType := "stock"
	if r.PathValue("objectType") == "industry" {
		objectType = "industry"
	}
	code := normalizeCode(r.PathValue("code"))
	if !objectCodePattern.MatchString(code) {
		return nil, httpserver.BadRequest("code 非法")
	}
	latest, err := w.attentionLatest(r.Context())
	if err != nil {
		return nil, err
	}
	candidate, ok := latest[objectType+":"+code]
	if !ok {
		return nil, httpserver.NotFound("该对象不在关注档案")
	}
	return attentionSubject(candidate.Envelope, candidate.RunID), nil
}

func (w *Workbench) attentionHistoryRoute(_ http.ResponseWriter, r *http.Request) (any, error) {
	objectType := "stock"
	if r.PathValue("objectType") == "industry" {
		objectType = "industry"
	}
	code := normalizeCode(r.PathValue("code"))
	if !objectCodePattern.MatchString(code) {
		return nil, httpserver.BadRequest("code 非法")
	}
	return w.attentionHistory(r.Context(), objectType, code)
}

func (w *Workbench) attentionHistory(ctx context.Context, objectType, code string) ([]map[string]any, error) {
	key := objectType + ":" + code
	runs, err := w.loadRuns(ctx, "d.code = ?", "workbench_attention")
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for index := len(runs) - 1; index >= 0; index-- {
		run := runs[index]
		if len(run.Artifacts) == 0 {
			continue
		}
		envelope := asMap(run.Artifacts[0])
		if asString(envelope["schema"]) != attentionSchema || asString(envelope["object_key"]) != key {
			continue
		}
		out = append(out, map[string]any{
			"run_id": strconvFormat(run.ID), "version_id": asString(envelope["version_id"]),
			"revision": asInt(envelope["revision"]), "status": asString(envelope["status"]),
			"changed_at": isoOrEmpty(asString(envelope["changed_at"])),
		})
	}
	return out, nil
}

func (w *Workbench) attentionChange(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body map[string]any
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	action := asString(body["action"])
	if action != "add" && action != "pause" && action != "resume" {
		return 0, nil, httpserver.BadRequest("action 必须是 add/pause/resume")
	}
	objectType := "stock"
	if asString(body["object_type"]) == "industry" {
		objectType = "industry"
	}
	code := normalizeCode(asString(body["code"]))
	if !objectCodePattern.MatchString(code) {
		return 0, nil, httpserver.BadRequest("code 非法")
	}
	note := strings.TrimSpace(asString(body["note"]))
	source := map[string]any{"kind": "manual"}
	if raw := asMap(body["source"]); raw != nil && asString(raw["kind"]) == "direction" {
		source = map[string]any{
			"kind": "direction", "run_id": asString(raw["run_id"]),
			"version_id": asString(raw["version_id"]),
		}
		if asString(source["run_id"]) == "" || asString(source["version_id"]) == "" {
			return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "EVIDENCE_REQUIRED", Message: "从方向加入时必须绑定方向的 run_id 与 version_id"}
		}
		runID, err := parseID(asString(source["run_id"]))
		if err != nil {
			return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "EVIDENCE_NOT_FOUND", Message: "绑定的方向版本不存在，拒绝写入关注档案"}
		}
		run, err := w.loadRunByID(r.Context(), runID, nil)
		if err != nil {
			return 0, nil, err
		}
		if run == nil {
			runs, loadErr := w.loadRunsQuery(r.Context(), jobRunSelect+" WHERE r.id = ? LIMIT 1", runID)
			if loadErr != nil {
				return 0, nil, loadErr
			}
			if len(runs) > 0 {
				run = runs[0]
			}
		}
		if run == nil || len(run.Artifacts) == 0 ||
			asString(asMap(run.Artifacts[0])["schema"]) != "workbench.direction.v1" ||
			asString(asMap(run.Artifacts[0])["version_id"]) != asString(source["version_id"]) {
			return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "EVIDENCE_NOT_FOUND", Message: "绑定的方向版本不存在，拒绝写入关注档案"}
		}
	}
	key := objectType + ":" + code
	latest, err := w.attentionLatest(r.Context())
	if err != nil {
		return 0, nil, err
	}
	current, exists := latest[key]
	if action == "add" {
		if exists {
			if asString(current.Envelope["status"]) == "active" {
				return http.StatusCreated, map[string]any{
					"run_id":     strconvFormat(current.RunID),
					"version_id": asString(current.Envelope["version_id"]),
					"revision":   asInt(current.Envelope["revision"]),
					"status":     "active", "changed_at": isoOrEmpty(asString(current.Envelope["changed_at"])),
					"idempotent": true,
				}, nil
			}
			return 0, nil, &httpserver.APIError{
				HTTPStatus: http.StatusConflict, Code: "ALREADY_PAUSED",
				Message: fmt.Sprintf("%s 已暂停（rev %d），请用恢复", key, asInt(current.Envelope["revision"])),
			}
		}
		return w.appendAttentionVersion(r.Context(), key, objectType, code, "active", 1, note, source, nil, true)
	}
	expected := asInt(body["expected_revision"])
	if expected < 1 {
		return 0, nil, httpserver.BadRequest("expected_revision 必须是正整数")
	}
	if !exists {
		return 0, nil, httpserver.NotFound(fmt.Sprintf("%s 不在关注档案", key))
	}
	currentRevision := asInt(current.Envelope["revision"])
	if expected != currentRevision {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT",
			Message: fmt.Sprintf("当前是 rev %d，与提交的 %d 不一致", currentRevision, expected),
		}
	}
	targetStatus := "active"
	if action == "pause" {
		targetStatus = "paused"
	}
	if asString(current.Envelope["status"]) == targetStatus {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusConflict, Code: "NO_CHANGE",
			Message: fmt.Sprintf("%s 已经是 %s", key, targetStatus),
		}
	}
	if note == "" {
		note = asString(current.Envelope["note"])
	}
	source = asMap(current.Envelope["source"])
	supersedes := map[string]any{
		"run_id":     strconvFormat(current.RunID),
		"version_id": asString(current.Envelope["version_id"]),
	}
	status, payload, err := w.appendAttentionVersion(r.Context(), key, objectType, code,
		targetStatus, currentRevision+1, note, source, supersedes, false)
	return status, payload, err
}

func (w *Workbench) appendAttentionVersion(
	ctx context.Context, key, objectType, code, status string, revision int64,
	note string, source map[string]any, supersedes map[string]any, created bool,
) (int, any, error) {
	now := w.now()
	envelope := map[string]any{
		"schema": attentionSchema, "namespace": "workbench", "output_type": "attention_subject",
		"object_key": key, "object_type": objectType, "code": code,
		"status": status, "revision": revision, "note": nilIfEmpty(note),
		"source": source, "changed_at": nowISO(now), "changed_date": beijingDate(now),
		"target_date_note": "target_date 为变更日，不是行情交易日",
		"version_id":       randomUUID(), "supersedes": supersedes,
	}
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_attention", JobName: "工作台attention", JobType: "analysis",
		TargetDate: beijingDate(now), TriggerKind: "manual", Status: "success",
		ScopeKey: "global", PipelineProtocol: "", SideEffectPolicy: "none",
		Artifacts: []any{envelope}, Gaps: []string{},
		Log: fmt.Sprintf("关注档案：%s rev %d", key, revision),
	})
	if err != nil {
		return 0, nil, err
	}
	payload := map[string]any{
		"run_id": strconvFormat(runID), "version_id": envelope["version_id"],
		"revision": revision, "status": status, "changed_at": envelope["changed_at"],
	}
	statusCode := http.StatusOK
	if created {
		statusCode = http.StatusCreated
	}
	return statusCode, payload, nil
}

type researchCandidate struct {
	RunID    int64
	Envelope map[string]any
}

func (w *Workbench) researchLatest(ctx context.Context) ([]researchCandidate, error) {
	runs, err := w.loadRuns(ctx, "d.code = ?", "workbench_research")
	if err != nil {
		return nil, err
	}
	latest := map[string]researchCandidate{}
	for _, run := range runs {
		if len(run.Artifacts) == 0 {
			continue
		}
		envelope := asMap(run.Artifacts[0])
		if envelope == nil || asString(envelope["schema"]) != researchSchema {
			continue
		}
		key := asString(envelope["object_key"])
		current, ok := latest[key]
		if !ok || run.ID > current.RunID {
			latest[key] = researchCandidate{RunID: run.ID, Envelope: envelope}
		}
	}
	out := make([]researchCandidate, 0, len(latest))
	for _, candidate := range latest {
		out = append(out, candidate)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return asString(out[i].Envelope["changed_at"]) > asString(out[j].Envelope["changed_at"])
	})
	return out, nil
}

func (w *Workbench) researchList(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit := 20
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			limit = minInt(maxInt(parsed, 1), 100)
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			offset = maxInt(parsed, 0)
		}
	}
	researchType := strings.TrimSpace(r.URL.Query().Get("type"))
	if researchType == "" {
		researchType = "all"
	}
	if researchType != "all" && researchType != "cyclical" && researchType != "growth" && researchType != "unclassified" {
		return nil, httpserver.BadRequest("type 非法")
	}
	candidates, err := w.researchLatest(r.Context())
	if err != nil {
		return nil, err
	}
	filtered := []researchCandidate{}
	for _, candidate := range candidates {
		if researchType != "all" && asString(candidate.Envelope["research_type"]) != researchType {
			continue
		}
		filtered = append(filtered, candidate)
	}
	start := minInt(offset, len(filtered))
	end := minInt(start+limit, len(filtered))
	attention, err := w.attentionLatest(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, end-start)
	for _, candidate := range filtered[start:end] {
		envelope := candidate.Envelope
		evidence := asSlice(envelope["evidence"])
		verified := 0
		for _, item := range evidence {
			if asBool(asMap(item)["verified"]) {
				verified++
			}
		}
		verification := asMap(envelope["verification"])
		transmission := asMap(envelope["transmission"])
		attentionStatus := any(nil)
		if value, ok := attention[asString(envelope["object_key"])]; ok {
			attentionStatus = asString(value.Envelope["status"])
		}
		out = append(out, map[string]any{
			"object_key":  asString(envelope["object_key"]),
			"object_type": asString(envelope["object_type"]),
			"code":        asString(envelope["code"]), "target_date": asString(envelope["target_date"]),
			"research_type":  asString(envelope["research_type"]),
			"type_rationale": asString(envelope["type_rationale"]),
			"status":         asString(envelope["status"]), "gaps": defaultEmptySlice(envelope["gaps"]),
			"evidence_count": len(evidence), "verified_count": verified,
			"version_no":          asInt(envelope["version_no"]),
			"changed_at":          isoOrEmpty(asString(envelope["changed_at"])),
			"changed_date":        asString(envelope["changed_date"]),
			"attention_status":    attentionStatus,
			"verification_basis":  firstNonEmpty(asString(verification["basis"]), "unclassified"),
			"verification_pinned": verification["pinned_date"],
			"verification_status": firstNonEmpty(asString(verification["status"]), "pending"),
			"transmission_status": firstNonEmpty(asString(transmission["status"]), "pending"),
			"run_id":              strconvFormat(candidate.RunID), "version_id": asString(envelope["version_id"]),
		})
	}
	return out, nil
}

func (w *Workbench) researchVersion(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, httpserver.BadRequest("runId 必须是数字")
	}
	versionID := r.PathValue("versionId")
	if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(versionID) {
		return nil, httpserver.BadRequest("versionId 非法")
	}
	envelope, err := w.readResearchVersion(r.Context(), runID, versionID)
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func (w *Workbench) readResearchVersion(ctx context.Context, runID int64, versionID string) (map[string]any, error) {
	run, err := w.loadRunByID(ctx, runID, []string{"workbench_research"})
	if err != nil {
		return nil, err
	}
	if run == nil || len(run.Artifacts) == 0 {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RESEARCH_VERSION_NOT_FOUND", Message: "研究版本不存在"}
	}
	envelope := asMap(run.Artifacts[0])
	if asString(envelope["schema"]) != researchSchema || asString(envelope["version_id"]) != versionID {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RESEARCH_VERSION_NOT_FOUND", Message: "研究版本不存在"}
	}
	return envelope, nil
}

func (w *Workbench) researchHistoryRoute(_ http.ResponseWriter, r *http.Request) (any, error) {
	objectType := "stock"
	if r.PathValue("objectType") == "industry" {
		objectType = "industry"
	}
	code := normalizeCode(r.PathValue("code"))
	if !objectCodePattern.MatchString(code) {
		return nil, httpserver.BadRequest("code 非法")
	}
	return w.researchHistory(r.Context(), objectType, code)
}

func (w *Workbench) researchHistory(ctx context.Context, objectType, code string) ([]map[string]any, error) {
	key := objectType + ":" + code
	runs, err := w.loadRuns(ctx, "d.code = ?", "workbench_research")
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for index := len(runs) - 1; index >= 0; index-- {
		run := runs[index]
		if len(run.Artifacts) == 0 {
			continue
		}
		envelope := asMap(run.Artifacts[0])
		if asString(envelope["schema"]) != researchSchema || asString(envelope["object_key"]) != key {
			continue
		}
		attention := asMap(envelope["attention"])
		out = append(out, map[string]any{
			"run_id": strconvFormat(run.ID), "version_id": asString(envelope["version_id"]),
			"version_no":         asInt(envelope["version_no"]),
			"research_type":      asString(envelope["research_type"]),
			"status":             asString(envelope["status"]),
			"changed_at":         isoOrEmpty(asString(envelope["changed_at"])),
			"attention_revision": asInt(attention["revision"]),
		})
	}
	return out, nil
}

func (w *Workbench) researchSave(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body map[string]any
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	objectType := "stock"
	if asString(body["object_type"]) == "industry" {
		objectType = "industry"
	}
	code := normalizeCode(asString(body["code"]))
	if !objectCodePattern.MatchString(code) {
		return 0, nil, httpserver.BadRequest("code 非法")
	}
	researchType := asString(body["research_type"])
	if researchType != "cyclical" && researchType != "growth" && researchType != "unclassified" {
		return 0, nil, httpserver.BadRequest("research_type 必须是 cyclical/growth/unclassified")
	}
	typeRationale := strings.TrimSpace(asString(body["type_rationale"]))
	if typeRationale == "" {
		return 0, nil, httpserver.BadRequest("type_rationale 必须提供")
	}
	targetDate := asString(body["target_date"])
	if !validDate(targetDate) {
		return 0, nil, httpserver.BadRequest("target_date 必须是 YYYY-MM-DD")
	}
	attentionInput := asMap(body["attention"])
	if attentionInput == nil || asString(attentionInput["run_id"]) == "" || asString(attentionInput["version_id"]) == "" {
		return 0, nil, httpserver.BadRequest("attention 必须绑定 run_id 与 version_id")
	}
	attentionRunID, err := parseID(asString(attentionInput["run_id"]))
	if err != nil {
		return 0, nil, httpserver.BadRequest("attention 必须绑定 run_id 与 version_id")
	}
	attentionRun, err := w.loadRunByID(r.Context(), attentionRunID, []string{"workbench_attention"})
	if err != nil {
		return 0, nil, err
	}
	if attentionRun == nil || len(attentionRun.Artifacts) == 0 {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "ATTENTION_BINDING_REQUIRED", Message: "研究产物必须绑定该对象的有效关注版本"}
	}
	attentionEnvelope := asMap(attentionRun.Artifacts[0])
	objectKey := objectType + ":" + code
	if asString(attentionEnvelope["schema"]) != attentionSchema ||
		asString(attentionEnvelope["version_id"]) != asString(attentionInput["version_id"]) ||
		asString(attentionEnvelope["object_key"]) != objectKey {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "ATTENTION_BINDING_REQUIRED", Message: "研究产物必须绑定该对象的有效关注版本"}
	}
	attentionRevision := asInt(attentionEnvelope["revision"])
	evidenceInput := asSlice(body["evidence"])
	if len(evidenceInput) == 0 {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "EVIDENCE_REQUIRED", Message: "研究产物至少需要一条证据引用"}
	}
	now := w.now()
	evidence := make([]map[string]any, 0, len(evidenceInput))
	gaps := []string{}
	verifiedCount := 0
	for _, raw := range evidenceInput {
		item := asMap(raw)
		normalized := map[string]any{
			"kind": asString(item["kind"]), "ref": asString(item["ref"]),
			"label": asString(item["label"]),
		}
		result := w.verifyResearchEvidence(r.Context(), normalized, now)
		evidence = append(evidence, result)
		if asBool(result["verified"]) {
			verifiedCount++
		} else {
			gaps = append(gaps, fmt.Sprintf("%s 待验证：%s", asString(result["label"]), asString(result["reason"])))
		}
	}
	verificationInput := asMap(body["verification"])
	basis := firstNonEmpty(asString(verificationInput["basis"]), "unclassified")
	pinnedDate := ""
	if basis == "next_open_day" {
		pinnedDate, err = w.duckNextOpenDay(r.Context(), targetDate)
		if err != nil {
			return 0, nil, err
		}
		if pinnedDate == "" {
			return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "NO_NEXT_OPEN", Message: fmt.Sprintf("找不到 %s 的下一开市日", targetDate)}
		}
		ruleSpec := asMap(verificationInput["rule_spec"])
		if asString(ruleSpec["kind"]) == "contract_spread" && asString(ruleSpec["pinned_date"]) != "" &&
			asString(ruleSpec["pinned_date"]) != pinnedDate {
			return 0, nil, &httpserver.APIError{
				HTTPStatus: http.StatusBadRequest, Code: "PINNED_DATE_MISMATCH",
				Message: fmt.Sprintf("请求的 fixed 日期 %s 与日历推算的 %s 不一致；固定日由服务端生成",
					asString(ruleSpec["pinned_date"]), pinnedDate),
			}
		}
	}
	window := asString(verificationInput["window"])
	if window == "" {
		window = "未声明验证窗口"
	}
	if pinnedDate != "" {
		window = fmt.Sprintf("%s（T=%s 的下一开市日，固定窗口）", pinnedDate, targetDate)
	}
	triggerRules := stringSlice(verificationInput["trigger_rules"])
	if len(triggerRules) == 0 {
		triggerRules = stringSlice(body["trigger"])
	}
	invalidationRules := stringSlice(verificationInput["invalidation_rules"])
	if len(invalidationRules) == 0 {
		invalidationRules = stringSlice(body["invalidation"])
	}
	var ruleSpec any
	if raw := asMap(verificationInput["rule_spec"]); raw != nil {
		ruleSpec = raw
		if asString(raw["kind"]) == "contract_spread" && pinnedDate != "" {
			raw["pinned_date"] = pinnedDate
			ruleSpec = raw
		}
		if asString(raw["kind"]) == "periodic_report" {
			raw["fields"] = []string{"revenue", "net_profit", "operating_cashflow"}
			ruleSpec = raw
		}
	}
	status := "pending_evidence"
	if verifiedCount >= 2 && len(gaps) == 0 {
		status = "verified"
	}
	var versionNo int64 = 1
	var supersedes any
	latest, err := w.researchLatest(r.Context())
	if err != nil {
		return 0, nil, err
	}
	for _, candidate := range latest {
		if asString(candidate.Envelope["object_key"]) == objectKey {
			versionNo = asInt(candidate.Envelope["version_no"]) + 1
			supersedes = map[string]any{
				"run_id":     strconvFormat(candidate.RunID),
				"version_id": asString(candidate.Envelope["version_id"]),
			}
			break
		}
	}
	thesisInput := asMap(body["thesis"])
	thesis := map[string]any{
		"summary":    asString(thesisInput["summary"]),
		"cycle_path": stringSlice(thesisInput["cycle_path"]),
		"demand":     asString(thesisInput["demand"]),
		"financial":  asString(thesisInput["financial"]),
		"valuation":  asString(thesisInput["valuation"]),
	}
	transmissionInput := asMap(body["transmission"])
	transmission := map[string]any{"status": "pending", "note": "未声明传导状态"}
	if transmissionInput != nil {
		transmissionStatus := "pending"
		if asString(transmissionInput["status"]) == "verified" {
			transmissionStatus = "verified"
		}
		transmission = map[string]any{"status": transmissionStatus, "note": asString(transmissionInput["note"])}
	}
	envelope := map[string]any{
		"schema": researchSchema, "namespace": "workbench", "output_type": "research_note",
		"object_key": objectKey, "object_type": objectType, "code": code,
		"target_date": targetDate, "research_type": researchType,
		"type_rationale": typeRationale, "status": status, "gaps": gaps,
		"thesis": thesis, "evidence": evidence,
		"verification": map[string]any{
			"basis": basis, "pinned_date": nilIfEmpty(pinnedDate), "window": window,
			"trigger_rules": triggerRules, "invalidation_rules": invalidationRules,
			"status": "pending", "note": firstNonEmpty(asString(verificationInput["note"]), "等待验证窗口内的事实"),
			"rule_spec": ruleSpec,
		},
		"transmission": transmission,
		"trigger":      stringSlice(body["trigger"]), "invalidation": stringSlice(body["invalidation"]),
		"risks": stringSlice(body["risks"]),
		"attention": map[string]any{
			"run_id":     asString(attentionInput["run_id"]),
			"version_id": asString(attentionInput["version_id"]),
			"revision":   attentionRevision,
		},
		"version_id": randomUUID(), "version_no": versionNo,
		"changed_at": nowISO(now), "changed_date": beijingDate(now),
		"target_date_note": "target_date 为变更日，不是行情交易日",
		"supersedes":       supersedes,
	}
	runID, _, err := w.insertRun(r.Context(), insertRunInput{
		JobCode: "workbench_research", JobName: "工作台research", JobType: "analysis",
		TargetDate: beijingDate(now), TriggerKind: "manual", Status: "success",
		ScopeKey: "global", PipelineProtocol: "", SideEffectPolicy: "none",
		Artifacts: []any{envelope}, Gaps: gaps,
		Log: fmt.Sprintf("研究产物：%s v%d", objectKey, versionNo),
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"run_id": strconvFormat(runID), "version_id": envelope["version_id"],
		"version_no": versionNo, "research_type": researchType, "status": status,
		"changed_at": envelope["changed_at"], "attention_revision": attentionRevision,
	}, nil
}

func (w *Workbench) verifyResearchEvidence(ctx context.Context, item map[string]any, now time.Time) map[string]any {
	output := map[string]any{
		"kind": asString(item["kind"]), "ref": asString(item["ref"]),
		"label": asString(item["label"]), "verified": false,
		"verified_at": nil, "value": nil, "reason": nil,
	}
	fail := func(reason string) map[string]any {
		output["reason"] = reason
		return output
	}
	ref := asString(item["ref"])
	parts := strings.Split(ref, ":")
	kind := asString(item["kind"])
	switch kind {
	case "price", "commodity":
		if len(parts) != 3 || !validDate(parts[2]) || parts[0] != "market_bar" {
			return fail("引用格式应为 market_bar:CODE:YYYY-MM-DD")
		}
		var closeValue sql.NullFloat64
		var adjustment sql.NullString
		err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT b.close, COALESCE(b.adjustment, '')
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code = ? AND b.freq = CASE WHEN i.kind = 'futures' THEN 'futures_day' ELSE 'day' END
			  AND b.bar_date = CAST(? AS DATE)`, parts[1], parts[2]).Scan(&closeValue, &adjustment)
		if err != nil || !closeValue.Valid || closeValue.Float64 <= 0 {
			return fail(fmt.Sprintf("%s %s 没有有效日线", parts[1], parts[2]))
		}
		output["verified"] = true
		output["verified_at"] = nowISO(now)
		output["value"] = fmt.Sprintf("%v（%s）", closeValue.Float64, firstNonEmpty(adjustment.String, "价基未知"))
		return output
	case "financial":
		if len(parts) != 2 || parts[0] != "fundamental_snapshot" {
			return fail("引用格式应为 fundamental_snapshot:ID")
		}
		var count int
		if err := w.store.OLAP.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM fundamental_snapshot WHERE id = CAST(? AS BIGINT)", parts[1]).Scan(&count); err != nil || count == 0 {
			return fail("本地没有该财报快照")
		}
		output["verified"], output["verified_at"], output["value"] = true, nowISO(now), "快照 "+parts[1]
		return output
	case "valuation":
		if len(parts) != 3 || parts[0] != "valuation_snapshot" {
			return fail("引用格式应为 valuation_snapshot:CODE:DATE")
		}
		var count int
		err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*)
			FROM valuation_snapshot v JOIN market_instrument i ON i.id = v.instrument_id
			WHERE i.code = ? AND v.as_of_date = CAST(? AS DATE)`, parts[1], parts[2]).Scan(&count)
		if err != nil || count == 0 {
			return fail("本地没有该估值快照")
		}
		output["verified"], output["verified_at"], output["value"] = true, nowISO(now),
			fmt.Sprintf("估值 %s %s", parts[1], parts[2])
		return output
	case "factor":
		if len(parts) != 3 || parts[0] != "factor" {
			return fail("引用格式应为 factor:SERIES:DATE")
		}
		var value sql.NullFloat64
		err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT value FROM market_factor_observation
			WHERE CAST(series_id AS VARCHAR) = ? AND period_end = CAST(? AS DATE)
			ORDER BY revision_no DESC, id DESC LIMIT 1`, parts[1], parts[2]).Scan(&value)
		if err != nil || !value.Valid {
			return fail(fmt.Sprintf("本地没有因子 %s 在 %s 的观察值", parts[1], parts[2]))
		}
		output["verified"], output["verified_at"], output["value"] = true, nowISO(now), strconvFormatFloat(value.Float64)
		return output
	case "direction":
		if len(parts) != 3 || parts[0] != "direction" {
			return fail("引用格式应为 direction:RUN:VERSION")
		}
		if _, err := parseID(parts[1]); err != nil {
			return fail("方向版本不存在")
		}
		runs, err := w.loadRunsQuery(ctx, jobRunSelect+" WHERE r.id = ? LIMIT 1", parts[1])
		if err != nil || len(runs) == 0 || len(runs[0].Artifacts) == 0 {
			return fail("方向版本不存在")
		}
		artifact := asMap(runs[0].Artifacts[0])
		if asString(artifact["schema"]) != "workbench.direction.v1" ||
			asString(artifact["version_id"]) != parts[2] {
			return fail("方向版本不存在")
		}
		output["verified"], output["verified_at"] = true, nowISO(now)
		output["value"] = "方向版本 " + truncateRunes(parts[2], 8)
		return output
	default:
		return fail("不支持或未声明的证据类型")
	}
}

func strconvFormatFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func (w *Workbench) researchVerify(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, httpserver.BadRequest("runId 必须是数字")
	}
	versionID := r.PathValue("versionId")
	if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(versionID) {
		return nil, httpserver.BadRequest("versionId 非法")
	}
	envelope, err := w.readResearchVersion(r.Context(), runID, versionID)
	if err != nil {
		return nil, err
	}
	return w.verifyResearchVersion(r.Context(), envelope, runID, versionID)
}

func (w *Workbench) verifyResearchVersion(
	ctx context.Context, envelope map[string]any, runID int64, versionID string,
) (map[string]any, error) {
	verification := asMap(envelope["verification"])
	transmission := asMap(envelope["transmission"])
	if transmission == nil {
		transmission = map[string]any{"status": "pending", "note": "未声明传导状态"}
	}
	base := map[string]any{
		"basis":        firstNonEmpty(asString(verification["basis"]), "unclassified"),
		"pinned_date":  verification["pinned_date"],
		"transmission": transmission,
		"version":      map[string]any{"run_id": strconvFormat(runID), "version_id": versionID},
	}
	ruleSpec := asMap(verification["rule_spec"])
	if ruleSpec == nil {
		base["status"], base["checks"], base["gaps"] = "unverifiable", []any{},
			[]string{"该版本没有结构化判据，历史自然语言条件不可机器求值；请用带 rule_spec 的新版本重放"}
		return base, nil
	}
	if asString(ruleSpec["kind"]) == "contract_spread" {
		expected, err := w.duckNextOpenDay(ctx, asString(envelope["target_date"]))
		if err != nil {
			return nil, err
		}
		pinned := asString(ruleSpec["pinned_date"])
		if expected != pinned {
			base["status"], base["checks"], base["gaps"] = "unverifiable", []any{},
				[]string{fmt.Sprintf("该版本固定日 %s 与目标日日历推算 %s 不一致，旧历史不可验证",
					pinned, firstNonEmpty(expected, "无"))}
			return base, nil
		}
		anchorCode := asString(ruleSpec["anchor_contract"])
		nearCode := asString(ruleSpec["near_contract"])
		facts := map[string]*float64{}
		rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT i.code, b.close
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code IN (?, ?) AND b.freq = 'futures_day' AND b.bar_date = CAST(? AS DATE)`,
			anchorCode, nearCode, pinned)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var code string
			var closeValue sql.NullFloat64
			if err := rows.Scan(&code, &closeValue); err != nil {
				rows.Close()
				return nil, err
			}
			if closeValue.Valid {
				value := closeValue.Float64
				facts[code] = &value
			}
		}
		rows.Close()
		status, checks, gaps := evaluateContractSpread(ruleSpec, facts[anchorCode], facts[nearCode])
		base["pinned_date"] = pinned
		base["status"], base["checks"], base["gaps"] = status, checks, gaps
		return base, nil
	}
	code := asString(envelope["code"])
	anchorPeriod := asString(ruleSpec["anchor_report_period"])
	anchor, err := w.fundamentalRow(ctx, code, anchorPeriod, false)
	if err != nil {
		return nil, err
	}
	next, err := w.fundamentalRow(ctx, code, anchorPeriod, true)
	if err != nil {
		return nil, err
	}
	if next == nil {
		base["status"], base["checks"], base["gaps"] = "pending", []any{},
			[]string{fmt.Sprintf("锚定报告 %s 之后没有新的可核报告", anchorPeriod)}
		return base, nil
	}
	reasons := reportBasisReasons(anchor, next)
	if len(reasons) > 0 {
		base["status"], base["checks"], base["gaps"] = "pending", []any{}, reasons
		return base, nil
	}
	previousPeriod := previousYearPeriod(asString(next["report_period"]))
	previous, err := w.fundamentalRow(ctx, code, previousPeriod, false)
	if err != nil {
		return nil, err
	}
	status, checks, gaps := evaluatePeriodicReport(next, previous)
	base["status"], base["checks"], base["gaps"] = status, checks, gaps
	return base, nil
}

func evaluateContractSpread(
	spec map[string]any, anchorClose, nearClose *float64,
) (string, []map[string]any, []string) {
	pinned := asString(spec["pinned_date"])
	gaps := []string{}
	if anchorClose == nil {
		gaps = append(gaps, fmt.Sprintf("%s 锚定合约日线缺失", pinned))
	}
	if nearClose == nil {
		gaps = append(gaps, fmt.Sprintf("%s 近月合约日线缺失", pinned))
	}
	var premium *float64
	if anchorClose != nil && nearClose != nil {
		value := *nearClose - *anchorClose
		premium = &value
	}
	anchorTrigger := mustFloatValue(asFloat(spec["anchor_trigger_above"]))
	premiumTrigger := mustFloatValue(asFloat(spec["premium_trigger_above"]))
	anchorInvalid := mustFloatValue(asFloat(spec["anchor_invalid_below"]))
	premiumInvalid := mustFloatValue(asFloat(spec["premium_invalid_below"]))
	checks := []map[string]any{
		{
			"key": "anchor_close", "label": "锚定合约收盘",
			"expected": fmt.Sprintf("> %v", anchorTrigger),
			"actual":   optionalFloat(anchorClose),
			"pass": func() any {
				if anchorClose == nil {
					return nil
				}
				return *anchorClose > anchorTrigger
			}(),
		},
		{
			"key": "premium", "label": "近月升水",
			"expected": fmt.Sprintf("> %v", premiumTrigger),
			"actual":   optionalFloat(premium),
			"pass": func() any {
				if premium == nil {
					return nil
				}
				return *premium > premiumTrigger
			}(),
		},
	}
	if len(gaps) > 0 {
		return "pending", checks, gaps
	}
	if *anchorClose > anchorTrigger && *premium > premiumTrigger {
		return "triggered", checks, gaps
	}
	if *anchorClose < anchorInvalid && *premium < premiumInvalid {
		return "invalidated", checks, gaps
	}
	return "not_triggered", checks, gaps
}

func evaluatePeriodicReport(next, previous map[string]any) (string, []map[string]any, []string) {
	values := []*float64{
		asFloat(next["revenue"]), asFloat(next["net_profit"]), asFloat(next["operating_cashflow"]),
		asFloat(previous["revenue"]), asFloat(previous["net_profit"]), asFloat(previous["operating_cashflow"]),
	}
	gaps := []string{}
	names := []string{"新报告缺营收", "新报告缺净利润", "新报告缺经营现金流",
		"去年同期缺营收", "去年同期缺净利润", "去年同期缺经营现金流"}
	for index, value := range values {
		if value == nil {
			gaps = append(gaps, names[index])
		}
	}
	if len(gaps) > 0 {
		return "pending", []map[string]any{}, gaps
	}
	revenueYoy := (*values[0] - *values[3]) / absFloat(*values[3])
	profitYoy := (*values[1] - *values[4]) / absFloat(*values[4])
	cashImproved := *values[2] > *values[5]
	cashPositive := *values[2] > 0
	checks := []map[string]any{
		{"key": "revenue_yoy", "label": "累计营收同比", "expected": "> 0",
			"actual": fmt.Sprintf("%.2f%%", revenueYoy*100), "pass": revenueYoy > 0},
		{"key": "profit_yoy", "label": "累计净利同比", "expected": "> 0",
			"actual": fmt.Sprintf("%.2f%%", profitYoy*100), "pass": profitYoy > 0},
		{"key": "cash_improved", "label": "经营现金流同比", "expected": "改善",
			"actual": func() string {
				if cashImproved {
					return "改善"
				}
				return "未改善"
			}(), "pass": cashImproved},
		{"key": "cash_positive", "label": "经营现金流为正", "expected": "> 0",
			"actual": strconvFormatFloat(*values[2]), "pass": cashPositive},
	}
	if revenueYoy > 0 && profitYoy > 0 && cashImproved && cashPositive {
		return "triggered", checks, gaps
	}
	if revenueYoy > 0 && profitYoy < 0 && !cashPositive {
		return "invalidated", checks, gaps
	}
	return "not_triggered", checks, gaps
}

func (w *Workbench) fundamentalRow(ctx context.Context, code, period string, after bool) (map[string]any, error) {
	query := `SELECT CAST(f.report_period AS VARCHAR), COALESCE(f.source, ''),
		COALESCE(f.raw_summary, ''), f.revenue, f.net_profit, f.operating_cashflow,
		CAST(f.as_of_date AS VARCHAR)
		FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
		WHERE i.code = ? AND CAST(f.report_period AS VARCHAR) `
	op := "="
	order := "DESC"
	if after {
		op = ">"
		order = "ASC"
	}
	query += op + " ? ORDER BY f.report_period " + order + ", f.as_of_date " + order + " LIMIT 1"
	var (
		reportPeriod, source, rawSummary, asOf sql.NullString
		revenue, profit, cash                  sql.NullFloat64
	)
	err := w.store.OLAP.DB.QueryRowContext(ctx, query, code, period).Scan(
		&reportPeriod, &source, &rawSummary, &revenue, &profit, &cash, &asOf)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	raw := rawSummary.String
	if strings.HasPrefix(raw, "zstd:") {
		if resolved, resolveErr := w.resolveText(raw); resolveErr == nil {
			raw = resolved
		}
	}
	return map[string]any{
		"report_period": reportPeriod.String, "source": source.String,
		"raw_summary": raw, "as_of_date": asOf.String,
		"revenue": nullableFloat(revenue), "net_profit": nullableFloat(profit),
		"operating_cashflow": nullableFloat(cash),
	}, nil
}

func reportBasisReasons(anchor, next map[string]any) []string {
	reasons := []string{}
	anchorMeta := reportMeta(anchor)
	nextMeta := reportMeta(next)
	if nextMeta["source"] == "" || anchorMeta["source"] == "" || nextMeta["source"] != anchorMeta["source"] {
		reasons = append(reasons, "新报告来源与锚定报告不一致")
	}
	if nextMeta["period"] == "" || nextMeta["period"] != anchorMeta["period"] {
		reasons = append(reasons, "新报告类型与锚定报告不一致")
	}
	if nextMeta["disclosure"] == "" {
		reasons = append(reasons, "新报告缺少披露口径/可得时点")
	}
	if anchorMeta["scope"] != "" && nextMeta["scope"] != "" {
		if anchorMeta["scope"] != nextMeta["scope"] {
			reasons = append(reasons, fmt.Sprintf("新报告口径（%s）与锚定报告（%s）不一致",
				scopeLabel(nextMeta["scope"]), scopeLabel(anchorMeta["scope"])))
		}
	} else {
		missing := []string{}
		if anchorMeta["scope"] == "" {
			missing = append(missing, "锚定报告")
		}
		if nextMeta["scope"] == "" {
			missing = append(missing, "新报告")
		}
		reasons = append(reasons, fmt.Sprintf(
			"本库未记录报表口径：%s的 raw_summary 无 statement_scope，上游扶摇三张财务报表只提供合并口径、不返回口径标识，无法核证同口径",
			strings.Join(missing, "与")))
	}
	return reasons
}

func reportMeta(row map[string]any) map[string]string {
	out := map[string]string{"source": asString(row["source"])}
	raw := asString(row["raw_summary"])
	var summary map[string]any
	if json.Unmarshal([]byte(raw), &summary) == nil {
		out["period"] = asString(summary["period"])
		out["fiscal_period"] = asString(summary["fiscal_period"])
		out["disclosure"] = asString(summary["disclosure_date_basis"])
		out["scope"] = asString(summary["statement_scope"])
	}
	return out
}

func scopeLabel(value string) string {
	if value == "consolidated" {
		return "合并"
	}
	if value == "parent" {
		return "母公司"
	}
	return value
}

func previousYearPeriod(period string) string {
	if len(period) < 5 {
		return period
	}
	year, err := strconv.Atoi(period[:4])
	if err != nil {
		return period
	}
	return fmt.Sprintf("%04d%s", year-1, period[4:])
}

func mustFloatValue(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func optionalFloat(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableFloat(value sql.NullFloat64) any {
	if !value.Valid {
		return nil
	}
	return value.Float64
}

func absFloat(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}
