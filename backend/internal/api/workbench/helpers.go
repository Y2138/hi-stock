package workbench

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/storage"
)

const (
	expectationSchema  = "workbench.market_expectation.v1"
	attentionSchema    = "workbench.attention.v1"
	researchSchema     = "workbench.research.v1"
	pipelineSchema     = "analysis_pipeline.v1"
	evidenceSchema     = "analysis_pipeline.tool_evidence.v1"
	poolReviewKind     = "pool_review"
	entryReviewKind    = "pool_entry_review"
	branchArtifactKind = "agent_branches"
	intradayAdoptLimit = 2
)

var (
	reviewDomains = map[string][]string{
		"market":         {"market_postclose_expectation", "market_preopen_adjust", "market_postclose_review"},
		"sector":         {"workbench_sector_analysis"},
		"pool_review":    {"workbench_pool_review"},
		"watch_research": {"workbench_watch_research", "workbench_watch_daily"},
	}
	domainJobCode = map[string]string{
		"market":         "market_postclose_expectation",
		"sector":         "workbench_sector_analysis",
		"pool_review":    "workbench_pool_review",
		"watch_research": "workbench_watch_daily",
	}
	domainResultTable = map[string]string{
		"market":         "market_analysis_result",
		"sector":         "sector_analysis_result",
		"pool_review":    "pool_review_result",
		"watch_research": "watch_research_result",
	}
)

type jobRun struct {
	ID               int64
	JobID            int64
	Code             string
	TargetDate       string
	TriggerKind      string
	Status           string
	AttemptCount     int
	CreatedAt        string
	StartedAt        string
	FinishedAt       string
	AnalysisAt       string
	SessionPhase     string
	ScopeKey         string
	PipelineProtocol string
	SideEffectPolicy string
	SnapshotID       *int64
	Formal           bool
	Artifacts        []any
	Gaps             []string
	Log              string
	ResultMD         string
	RunSnapshot      map[string]any
	EvidenceAnchorAt string
}

const jobRunSelect = `SELECT r.id, r.job_id, COALESCE(d.code, ''), COALESCE(r.target_date, ''),
       COALESCE(r.trigger_kind, ''), COALESCE(r.status, ''), COALESCE(r.attempt_count, 0),
       COALESCE(r.created_at, ''), COALESCE(r.started_at, ''), COALESCE(r.finished_at, ''),
       COALESCE(r.analysis_at, ''), COALESCE(r.session_phase, ''), COALESCE(r.scope_key, ''),
       COALESCE(r.pipeline_protocol, ''), COALESCE(r.side_effect_policy, ''),
       r.snapshot_id, CASE WHEN d.code='workbench_sector_analysis' THEN
         COALESCE((SELECT i.formal FROM analysis_run_index i WHERE i.run_id=r.id AND i.domain='sector'),0)
         ELSE COALESCE(r.formal, 0) END, COALESCE(r.artifacts, '[]'),
       COALESCE(r.data_gaps, '[]'), COALESCE(r.log, ''), COALESCE(r.result_md, ''),
       COALESCE(r.run_snapshot, ''), COALESCE(r.evidence_anchor_at, '')
  FROM (SELECT * FROM job_run WHERE COALESCE(scope_key,'') NOT IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow')) r LEFT JOIN job_definition d ON d.id = r.job_id`

func (w *Workbench) now() time.Time {
	return time.Now()
}

func (w *Workbench) loadRunsQuery(ctx context.Context, query string, args ...any) ([]*jobRun, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*jobRun
	for rows.Next() {
		run, err := w.scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (w *Workbench) loadRuns(ctx context.Context, where string, args ...any) ([]*jobRun, error) {
	query := jobRunSelect
	if strings.TrimSpace(where) != "" {
		query += " WHERE " + where
	}
	query += " ORDER BY r.id DESC"
	return w.loadRunsQuery(ctx, query, args...)
}

func (w *Workbench) scanRun(scan interface{ Scan(dest ...any) error }) (*jobRun, error) {
	var (
		id, jobID, attempt, snapshotID, formal sql.NullInt64
		code, targetDate, triggerKind, status  sql.NullString
		createdAt, startedAt, finishedAt       sql.NullString
		analysisAt, sessionPhase, scopeKey     sql.NullString
		protocol, sideEffect                   sql.NullString
		artifacts, gaps, logText, resultMD     sql.NullString
		runSnapshot, evidenceAnchor            sql.NullString
	)
	if err := scan.Scan(
		&id, &jobID, &code, &targetDate, &triggerKind, &status, &attempt,
		&createdAt, &startedAt, &finishedAt, &analysisAt, &sessionPhase, &scopeKey,
		&protocol, &sideEffect, &snapshotID, &formal, &artifacts, &gaps, &logText,
		&resultMD, &runSnapshot, &evidenceAnchor,
	); err != nil {
		return nil, err
	}
	run := &jobRun{
		ID: id.Int64, JobID: jobID.Int64, Code: code.String,
		TargetDate: targetDate.String, TriggerKind: triggerKind.String,
		Status: status.String, AttemptCount: int(attempt.Int64),
		CreatedAt: createdAt.String, StartedAt: startedAt.String,
		FinishedAt: finishedAt.String, AnalysisAt: analysisAt.String,
		SessionPhase: sessionPhase.String, ScopeKey: scopeKey.String,
		PipelineProtocol: protocol.String, SideEffectPolicy: sideEffect.String,
		Formal: formal.Int64 == 1,
		Log:    logText.String, ResultMD: resultMD.String,
		EvidenceAnchorAt: evidenceAnchor.String,
	}
	if snapshotID.Valid {
		v := snapshotID.Int64
		run.SnapshotID = &v
	}
	if err := w.hydrateRun(run, artifacts.String, gaps.String, runSnapshot.String); err != nil {
		return nil, err
	}
	return run, nil
}

func (w *Workbench) hydrateRun(run *jobRun, rawArtifacts, rawGaps, rawSnapshot string) error {
	artifacts, err := w.resolveText(rawArtifacts)
	if err != nil {
		return err
	}
	if strings.TrimSpace(artifacts) != "" {
		if err := json.Unmarshal([]byte(artifacts), &run.Artifacts); err != nil {
			return fmt.Errorf("decode job_run %d artifacts: %w", run.ID, err)
		}
	}
	gapText, err := w.resolveText(rawGaps)
	if err != nil {
		return err
	}
	if strings.TrimSpace(gapText) != "" {
		var values []any
		if err := json.Unmarshal([]byte(gapText), &values); err != nil {
			return fmt.Errorf("decode job_run %d data_gaps: %w", run.ID, err)
		}
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				run.Gaps = append(run.Gaps, text)
			}
		}
	}
	snapshotText, err := w.resolveText(rawSnapshot)
	if err != nil {
		return err
	}
	if strings.TrimSpace(snapshotText) != "" {
		_ = json.Unmarshal([]byte(snapshotText), &run.RunSnapshot)
	}
	run.Log, err = w.resolveText(run.Log)
	if err != nil {
		return err
	}
	run.ResultMD, err = w.resolveText(run.ResultMD)
	return err
}

func (w *Workbench) resolveText(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	return w.store.Blobs.Resolve(value)
}

func (w *Workbench) offloadText(value string) (string, error) {
	if value == "" {
		return value, nil
	}
	stored, _, err := w.store.Blobs.MaybeOffload(value, storage.DefaultOffloadThreshold)
	return stored, err
}

func (w *Workbench) marshalOffload(value any) (string, error) {
	if value == nil {
		return "", nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return w.offloadText(string(raw))
}

func (w *Workbench) offloadOptionalText(value string) (any, error) {
	if value == "" {
		return nil, nil
	}
	stored, err := w.offloadText(value)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

type insertRunInput struct {
	JobCode          string
	JobName          string
	JobType          string
	TargetDate       string
	TriggerKind      string
	Status           string
	AttemptCount     int
	Artifacts        any
	Gaps             []string
	Log              string
	ResultMD         string
	RunSnapshot      any
	AnalysisAt       string
	SessionPhase     string
	ScopeKey         string
	PipelineProtocol string
	SideEffectPolicy string
	SnapshotID       *int64
	Formal           bool
	CreatedAt        string
}

func (w *Workbench) insertRun(ctx context.Context, input insertRunInput) (int64, string, error) {
	if input.Status == "" {
		input.Status = "queued"
	}
	if input.TriggerKind == "" {
		input.TriggerKind = "manual"
	}
	if input.JobType == "" {
		input.JobType = "analysis"
	}
	jobID, err := w.ensureJobDefinition(ctx, input.JobCode, input.JobName, input.JobType)
	if err != nil {
		return 0, "", err
	}
	now := input.CreatedAt
	if now == "" {
		now = nowISO(w.now())
	}
	artifacts, err := w.marshalOffload(input.Artifacts)
	if err != nil {
		return 0, "", err
	}
	if artifacts == "" {
		artifacts = "[]"
	}
	gaps, err := w.marshalOffload(input.Gaps)
	if err != nil {
		return 0, "", err
	}
	if gaps == "" {
		gaps = "[]"
	}
	snapshot, err := w.marshalOffload(input.RunSnapshot)
	if err != nil {
		return 0, "", err
	}
	logText, err := w.offloadText(input.Log)
	if err != nil {
		return 0, "", err
	}
	resultMD, err := w.offloadText(input.ResultMD)
	if err != nil {
		return 0, "", err
	}
	var startedAt, finishedAt any
	if input.Status != "queued" && input.Status != "planned" {
		startedAt = now
	}
	if isTerminalStatus(input.Status) {
		finishedAt = now
	}
	var snapshotID any
	if input.SnapshotID != nil {
		snapshotID = *input.SnapshotID
	}
	analysisAt := input.AnalysisAt
	if analysisAt == "" {
		analysisAt = now
	}
	res, err := w.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO job_run
		(job_id, target_date, trigger_kind, status, attempt_count, log, artifacts, data_gaps,
		 result_md, run_snapshot, analysis_at, session_phase, scope_key, snapshot_id,
		 side_effect_policy, pipeline_protocol, formal, started_at, finished_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		jobID, input.TargetDate, input.TriggerKind, input.Status, input.AttemptCount,
		logText, artifacts, gaps, resultMD, nullString(snapshot), analysisAt,
		nullString(input.SessionPhase), nullString(input.ScopeKey), snapshotID,
		nullString(input.SideEffectPolicy), nullString(input.PipelineProtocol),
		boolInt(input.Formal), startedAt, finishedAt, now,
	)
	if err != nil {
		return 0, "", err
	}
	id, err := res.LastInsertId()
	return id, now, err
}

func (w *Workbench) updateRunArtifacts(ctx context.Context, runID int64, artifacts any) error {
	stored, err := w.marshalOffload(artifacts)
	if err != nil {
		return err
	}
	_, err = w.store.OLTP.Writer.ExecContext(ctx, "UPDATE job_run SET artifacts = ? WHERE id = ?", stored, runID)
	return err
}

func (w *Workbench) ensureJobDefinition(ctx context.Context, code, name, jobType string) (int64, error) {
	if code == "" {
		return 0, errors.New("job code is required")
	}
	if name == "" {
		name = code
	}
	if jobType == "" {
		jobType = "analysis"
	}
	var id int64
	err := w.store.OLTP.Reader.QueryRowContext(ctx, "SELECT id FROM job_definition WHERE code = ?", code).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	now := nowISO(w.now())
	_, err = w.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO job_definition
		(id, code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only)
		SELECT COALESCE(MAX(id), 0) + 1, ?, ?, '0 18 * * *', ?, '{}', 0, ?, ?, 1
		  FROM job_definition
		 WHERE NOT EXISTS (SELECT 1 FROM job_definition WHERE code = ?)`,
		code, name, jobType, now, now, code,
	)
	if err != nil {
		return 0, err
	}
	if err := w.store.OLTP.Reader.QueryRowContext(ctx, "SELECT id FROM job_definition WHERE code = ?", code).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

func (w *Workbench) requireWrite() error {
	if os.Getenv("WORKBENCH_READONLY") == "1" || strings.EqualFold(strings.TrimSpace(os.Getenv("WORKBENCH_MODE")), "readonly") {
		return &httpserver.APIError{
			HTTPStatus: 403,
			Code:       "WRITE_READONLY",
			Message:    "工作台处于只读模式：只提供读接口，不写任何业务表",
		}
	}
	return nil
}

func (w *Workbench) callTrigger(ctx context.Context, kind string, params map[string]any) (any, bool, error) {
	if w.trigger == nil {
		return nil, false, nil
	}
	result, err := w.trigger(ctx, kind, params)
	if err != nil {
		return nil, true, err
	}
	return result, true, nil
}

func triggerMap(result any) map[string]any {
	if result == nil {
		return nil
	}
	if value, ok := result.(map[string]any); ok {
		return value
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return map[string]any{"result": result}
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return map[string]any{"result": result}
	}
	return value
}

func beijingLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func nowISO(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000000Z")
}

func beijingDate(at time.Time) string {
	return at.In(beijingLocation()).Format("2006-01-02")
}

func validDate(value string) bool {
	if len(value) != 10 {
		return false
	}
	parsed, err := time.Parse("2006-01-02", value)
	return err == nil && parsed.Format("2006-01-02") == value
}

func isoOrEmpty(value string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999-07",
		"2006-01-02 15:04:05-07", "2006-01-02 15:04:05.999999", "2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return nowISO(parsed)
		}
	}
	return text
}

func dateOfTimestamp(value string) string {
	text := isoOrEmpty(value)
	if len(text) >= 10 {
		if _, err := time.Parse("2006-01-02", text[:10]); err == nil {
			return text[:10]
		}
	}
	return ""
}

func isTerminalStatus(status string) bool {
	switch status {
	case "success", "partial", "failed", "cancelled", "missed":
		return true
	default:
		return false
	}
}

func isActiveStatus(status string) bool {
	switch status {
	case "queued", "acquiring", "running", "committing":
		return true
	default:
		return false
	}
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func asMap(value any) map[string]any {
	if value == nil {
		return nil
	}
	if mapValue, ok := value.(map[string]any); ok {
		return mapValue
	}
	return nil
}

func asSlice(value any) []any {
	if value == nil {
		return nil
	}
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func asString(value any) string {
	switch item := value.(type) {
	case string:
		return item
	case json.Number:
		return item.String()
	case float64:
		return strconv.FormatFloat(item, 'f', -1, 64)
	case int:
		return strconv.Itoa(item)
	case int64:
		return strconv.FormatInt(item, 10)
	default:
		return ""
	}
}

func asFloat(value any) *float64 {
	switch item := value.(type) {
	case float64:
		return &item
	case float32:
		v := float64(item)
		return &v
	case int:
		v := float64(item)
		return &v
	case int64:
		v := float64(item)
		return &v
	case json.Number:
		if parsed, err := item.Float64(); err == nil {
			return &parsed
		}
	}
	return nil
}

func asInt(value any) int64 {
	switch item := value.(type) {
	case float64:
		return int64(item)
	case int:
		return int64(item)
	case int64:
		return item
	case json.Number:
		v, _ := item.Int64()
		return v
	case string:
		v, _ := strconv.ParseInt(item, 10, 64)
		return v
	default:
		return 0
	}
}

func asBool(value any) bool {
	switch item := value.(type) {
	case bool:
		return item
	case float64:
		return item != 0
	case int:
		return item != 0
	case int64:
		return item != 0
	case string:
		return item == "true" || item == "1"
	default:
		return false
	}
}

func stringSlice(value any) []string {
	out := []string{}
	for _, item := range asSlice(value) {
		if text := asString(item); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func sortedMapKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func randomUUID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func placeholderList(count int) string {
	if count <= 0 {
		return ""
	}
	parts := make([]string, count)
	for index := range parts {
		parts[index] = "?"
	}
	return strings.Join(parts, ",")
}

func anyArgs(values []string) []any {
	out := make([]any, len(values))
	for index, value := range values {
		out[index] = value
	}
	return out
}

func parseID(value string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("not a positive integer")
	}
	return id, nil
}

func strconvAtoi(value string) (int, error) {
	return strconv.Atoi(strings.TrimSpace(value))
}

func getenv(key string) string {
	return os.Getenv(key)
}

func processID() int {
	return os.Getpid()
}

func expectationEnvelope(artifacts []any) map[string]any {
	if len(artifacts) == 0 {
		return nil
	}
	first := asMap(artifacts[0])
	if first == nil {
		return nil
	}
	if asString(first["schema"]) == expectationSchema {
		return first
	}
	return asMap(first["expectation"])
}

func findArtifact(artifacts []any, kind string) map[string]any {
	for _, item := range artifacts {
		value := asMap(item)
		if value != nil && asString(value["kind"]) == kind {
			return value
		}
	}
	return nil
}

func expectationKind(code string) string {
	switch code {
	case "market_preopen_adjust":
		return "preopen"
	case "market_postclose_review":
		return "recap"
	default:
		return "postclose"
	}
}
