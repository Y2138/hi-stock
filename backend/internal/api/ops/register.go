package ops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/storage"
)

// Hooks connects the HTTP layer to the real scheduler and Agent runtime.
type Hooks struct {
	TriggerJob     func(ctx context.Context, code string, input map[string]any) (any, error)
	HasHandler     func(code string) bool
	CheckDeps      func(ctx context.Context, code, targetDate string) (ready bool, deps []string, gaps []string)
	RunAgentTask   func(ctx context.Context, taskID int64, date string, force bool) (any, error)
	RetryAgentTask func(ctx context.Context, runID int64) (any, error)
	SnapshotDir    string
}

type API struct {
	store *storage.Store
	hooks Hooks

	volumeMu sync.Mutex
	evalMu   sync.Mutex
}

type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Register mounts every operational API route on mux.
func Register(mux *http.ServeMux, store *storage.Store, hooks Hooks) *API {
	api := &API{store: store, hooks: hooks}

	mux.HandleFunc("GET /api/agents/options", httpserver.Wrap(api.agentOptions))
	mux.HandleFunc("GET /api/agents/main", httpserver.Wrap(api.agentMain))
	mux.HandleFunc("POST /api/agents/main/preset", httpserver.WrapStatus(api.agentEnsureMain))
	mux.HandleFunc("GET /api/agents/presets", httpserver.Wrap(api.agentPresets))
	mux.HandleFunc("POST /api/agents/presets/subagents", httpserver.WrapStatus(api.agentEnsurePresets))
	mux.HandleFunc("POST /api/agents/{id}/main", httpserver.Wrap(api.agentDesignateMain))
	mux.HandleFunc("GET /api/agents/tools", httpserver.Wrap(api.agentTools))
	mux.HandleFunc("GET /api/agents", httpserver.Wrap(api.agentList))
	mux.HandleFunc("POST /api/agents", httpserver.WrapStatus(api.agentCreate))
	mux.HandleFunc("GET /api/agents/{id}", httpserver.Wrap(api.agentDetail))
	mux.HandleFunc("POST /api/agents/{id}/versions", httpserver.Wrap(api.agentAddVersion))
	mux.HandleFunc("GET /api/agents/{id}/task-prompts/{taskCode}", httpserver.Wrap(api.agentTaskPromptGet))
	mux.HandleFunc("PATCH /api/agents/{id}/task-prompts/{taskCode}", httpserver.Wrap(api.agentTaskPromptPatch))
	mux.HandleFunc("POST /api/agents/{id}/status", httpserver.Wrap(api.agentStatus))

	mux.HandleFunc("GET /api/agent-tasks", httpserver.Wrap(api.agentTaskList))
	mux.HandleFunc("POST /api/agent-tasks", httpserver.WrapStatus(api.agentTaskCreate))
	mux.HandleFunc("POST /api/agent-tasks/{id}/run", httpserver.WrapStatus(api.agentTaskRun))
	mux.HandleFunc("GET /api/agent-tasks/runs/{runId}", httpserver.Wrap(api.agentTaskRunDetail))
	mux.HandleFunc("POST /api/agent-tasks/runs/{runId}/retry-failed", httpserver.Wrap(api.agentTaskRetry))

	mux.HandleFunc("GET /api/memory", httpserver.Wrap(api.memoryList))
	mux.HandleFunc("GET /api/memory/applicable", httpserver.Wrap(api.memoryApplicable))
	mux.HandleFunc("GET /api/memory/policy", httpserver.Wrap(api.memoryPolicyGet))
	mux.HandleFunc("POST /api/memory/policy", httpserver.Wrap(api.memoryPolicySave))
	mux.HandleFunc("GET /api/memory/archive-candidates", httpserver.Wrap(api.memoryArchiveCandidates))
	mux.HandleFunc("GET /api/memory/{id}", httpserver.Wrap(api.memoryDetail))
	mux.HandleFunc("POST /api/memory/archive", httpserver.Wrap(api.memoryArchive))

	// 经验管理：与旧 /api/memory/* 并行挂载，旧路由保持完全可用。
	// 口径见 specs/经验管理与Agent进化闭环/评审说明.md §4。
	mux.HandleFunc("GET /api/ops/experiences", httpserver.Wrap(api.experiencesList))
	mux.HandleFunc("GET /api/ops/research/catalog", httpserver.Wrap(api.researchCatalog))
	mux.HandleFunc("GET /api/ops/research/industry/{board}", httpserver.Wrap(api.industrySnapshot))
	mux.HandleFunc("GET /api/ops/research/concept/{concept}", httpserver.Wrap(api.industrySnapshot))
	mux.HandleFunc("GET /api/ops/research/baseline", httpserver.Wrap(api.researchBaseline))
	mux.HandleFunc("GET /api/ops/research/readiness", httpserver.Wrap(api.researchReadiness))
	mux.HandleFunc("GET /api/ops/research/handover", httpserver.Wrap(api.researchHandover))
	mux.HandleFunc("GET /api/ops/research/checkpoint", httpserver.Wrap(api.researchCheckpoint))
	mux.HandleFunc("POST /api/ops/research/checkpoint", httpserver.Wrap(api.researchCheckpoint))
	mux.HandleFunc("GET /api/ops/research/quality", httpserver.Wrap(api.researchQuality))
	mux.HandleFunc("POST /api/ops/research/audit", httpserver.Wrap(api.researchAudit))
	mux.HandleFunc("GET /api/ops/research/comparisons", httpserver.Wrap(api.researchComparisons))
	mux.HandleFunc("GET /api/ops/research/blind/{id}", httpserver.Wrap(api.blindPanel))
	mux.HandleFunc("GET /api/ops/research/shadow/{id}", httpserver.Wrap(api.shadowReport))
	mux.HandleFunc("GET /api/ops/research/desk", httpserver.Wrap(api.researchDesk))
	mux.HandleFunc("GET /api/ops/research/outcomes", httpserver.Wrap(api.researchOutcomes))
	mux.HandleFunc("GET /api/ops/research/cases/{claim}", httpserver.Wrap(api.researchCases))
	mux.HandleFunc("GET /api/ops/research/case-links", httpserver.Wrap(api.caseLinks))
	mux.HandleFunc("GET /api/ops/research/trials", httpserver.Wrap(api.researchTrials))
	mux.HandleFunc("POST /api/ops/research/trials/{id}/withdraw", httpserver.Wrap(api.withdrawTrial))
	mux.HandleFunc("GET /api/ops/research/disclosure", httpserver.Wrap(api.disclosureReview))
	mux.HandleFunc("POST /api/ops/research/shadow/{id}/replay/{handle}", httpserver.Wrap(api.shadowReport))
	mux.HandleFunc("POST /api/ops/research/shadow/{id}/verify", httpserver.Wrap(api.shadowReport))
	mux.HandleFunc("GET /api/ops/research/suite", httpserver.Wrap(api.researchSuite))
	mux.HandleFunc("POST /api/ops/research/score", httpserver.Wrap(api.researchScore))
	mux.HandleFunc("POST /api/ops/research/evaluations", httpserver.Wrap(api.runEvaluation))
	mux.HandleFunc("GET /api/ops/research/evaluations/{id}", httpserver.Wrap(api.readEvaluation))
	mux.HandleFunc("POST /api/ops/experiences/distill", httpserver.WrapStatus(api.experienceDistill))
	mux.HandleFunc("GET /api/ops/experiences/proposals", httpserver.Wrap(api.experienceProposalsList))
	mux.HandleFunc("POST /api/ops/experiences/proposals/{id}/approve", httpserver.Wrap(api.experienceApprove))
	mux.HandleFunc("POST /api/ops/experiences/proposals/{id}/reject", httpserver.Wrap(api.experienceReject))
	// 旧 /api/ops/memory/* 前缀（前端经验管理页读取单条详情与状态变更）。
	mux.HandleFunc("GET /api/ops/memory/{id}", httpserver.Wrap(api.memoryDetail))

	mux.HandleFunc("GET /api/jobs", httpserver.Wrap(api.jobsList))
	mux.HandleFunc("GET /api/jobs/legacy", httpserver.Wrap(api.jobsLegacy))
	mux.HandleFunc("POST /api/tasks/register", httpserver.WrapStatus(api.tasksRegister))
	mux.HandleFunc("POST /api/tasks/retire", httpserver.Wrap(api.tasksRetire))
	mux.HandleFunc("PATCH /api/jobs/{code}/control", httpserver.Wrap(api.jobControl))
	mux.HandleFunc("PATCH /api/jobs/{code}/schedule", httpserver.Wrap(api.jobSchedule))
	mux.HandleFunc("GET /api/jobs/{code}/agents", httpserver.Wrap(api.jobAgentsGet))
	mux.HandleFunc("PATCH /api/jobs/{code}/agents", httpserver.Wrap(api.jobAgentsSet))
	mux.HandleFunc("POST /api/jobs/workbench_value_research/split", httpserver.Wrap(api.valueSplit))
	mux.HandleFunc("POST /api/jobs/{code}/trigger", httpserver.WrapStatus(api.jobTrigger))
	mux.HandleFunc("GET /api/jobs/{code}/prompt", httpserver.Wrap(api.jobPrompt))
	mux.HandleFunc("GET /api/jobs/{code}/runs", httpserver.Wrap(api.jobRuns))
	mux.HandleFunc("GET /api/jobs/{code}/outputs", httpserver.Wrap(api.jobOutputs))
	mux.HandleFunc("GET /api/job-runs", httpserver.Wrap(api.allJobRuns))
	mux.HandleFunc("GET /api/data-job-runs", httpserver.Wrap(api.dataJobRuns))
	mux.HandleFunc("GET /api/data-job-runs/{id}", httpserver.Wrap(api.dataJobRunDetail))
	mux.HandleFunc("GET /api/job-runs/{id}", httpserver.Wrap(api.jobRunDetail))
	mux.HandleFunc("GET /api/job-runs/{id}/timeline", httpserver.Wrap(api.jobRunTimeline))
	mux.HandleFunc("GET /api/job-outputs/{id}", httpserver.Wrap(api.jobOutputDetail))

	mux.HandleFunc("GET /api/volume/snapshots", httpserver.Wrap(api.volumeSnapshots))
	mux.HandleFunc("POST /api/volume/export", httpserver.WrapStatus(api.volumeExport))
	mux.HandleFunc("POST /api/volume/restore", httpserver.Wrap(api.volumeRestore))

	// 本机 Agent 只读数据探索接口（DuckDB + SQLite，屏蔽敏感配置表）。
	mux.HandleFunc("GET /api/agent/schema", httpserver.Wrap(api.agentDataSchema))
	mux.HandleFunc("POST /api/agent/query", httpserver.Wrap(api.agentDataQuery))
	return api
}

func nowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

func idString(id int64) string {
	return strconv.FormatInt(id, 10)
}

func parsePositiveID(raw, label string) (int64, error) {
	text := strings.TrimSpace(raw)
	if text == "" || !regexp.MustCompile(`^\d+$`).MatchString(text) {
		return 0, apiErr(http.StatusBadRequest, "BAD_REQUEST", label+" 必须是数字")
	}
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id <= 0 {
		return 0, apiErr(http.StatusBadRequest, "BAD_REQUEST", label+" 必须是正整数")
	}
	return id, nil
}

func apiErr(status int, code, message string, extra ...map[string]any) *httpserver.APIError {
	err := &httpserver.APIError{HTTPStatus: status, Code: code, Message: message}
	if len(extra) > 0 {
		err.Extra = extra[0]
	}
	return err
}

func notFound(code, message string) error {
	return apiErr(http.StatusNotFound, code, message)
}

func conflict(code, message string, extra ...map[string]any) error {
	return apiErr(http.StatusConflict, code, message, extra...)
}

func badRequest(message string) error {
	return apiErr(http.StatusBadRequest, "BAD_REQUEST", message)
}

func errorMessage(err error) string {
	var apiErr *httpserver.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Message
	}
	return err.Error()
}

func readBodyMap(r *http.Request) (map[string]any, error) {
	var raw any
	if err := httpserver.ReadJSON(r, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return map[string]any{}, nil
	}
	body, ok := raw.(map[string]any)
	if !ok {
		return nil, badRequest("请求体必须是 JSON 对象")
	}
	return body, nil
}

func assertOnlyFields(body map[string]any, allowed ...string) error {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	var unknown []string
	for key := range body {
		if _, ok := set[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		return badRequest("包含未知字段：" + strings.Join(unknown, ", "))
	}
	return nil
}

func nullString(value sql.NullString) any {
	if value.Valid {
		return value.String
	}
	return nil
}

func nullIntString(value sql.NullInt64) any {
	if value.Valid {
		return idString(value.Int64)
	}
	return nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func marshalJSON(value any) string {
	if value == nil {
		return "null"
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "null"
	}
	return string(raw)
}

func parseJSONValue(raw string, fallback any) any {
	if strings.TrimSpace(raw) == "" || raw == "null" {
		return fallback
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return raw
	}
	return value
}

func (a *API) resolveText(value sql.NullString) (any, error) {
	if !value.Valid {
		return nil, nil
	}
	resolved, err := a.store.Blobs.Resolve(value.String)
	if err != nil {
		return nil, fmt.Errorf("resolve offloaded text: %w", err)
	}
	return resolved, nil
}

func (a *API) resolveRequiredText(value string) (string, error) {
	resolved, err := a.store.Blobs.Resolve(value)
	if err != nil {
		return "", fmt.Errorf("resolve offloaded text: %w", err)
	}
	return resolved, nil
}

func (a *API) resolveJSON(value sql.NullString, fallback any) (any, error) {
	if !value.Valid {
		return fallback, nil
	}
	resolved, err := a.store.Blobs.Resolve(value.String)
	if err != nil {
		return nil, fmt.Errorf("resolve offloaded json: %w", err)
	}
	return parseJSONValue(resolved, fallback), nil
}

func parseTime(value string) (time.Time, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z07",
		"2006-01-02 15:04:05.999999999Z07",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp %q", value)
}

func sameTimestamp(left, right string) bool {
	if strings.TrimSpace(left) == strings.TrimSpace(right) {
		return true
	}
	a, errA := parseTime(left)
	b, errB := parseTime(right)
	if errA == nil && errB == nil {
		if fractionalPrecision(right) <= 3 {
			return a.UnixMilli() == b.UnixMilli()
		}
		return a.Equal(b)
	}
	return false
}

func fractionalPrecision(value string) int {
	text := strings.TrimSpace(value)
	dot := strings.IndexByte(text, '.')
	if dot < 0 {
		return 0
	}
	precision := 0
	for _, r := range text[dot+1:] {
		if r < '0' || r > '9' {
			break
		}
		precision++
	}
	return precision
}

func validateTimestampString(value, field string) error {
	if _, err := parseTime(value); err != nil {
		return badRequest(field + " 必须是有效时间字符串")
	}
	return nil
}

func parseLimit(r *http.Request, fallback, max int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 || value > max {
		return 0, badRequest("limit 非法：" + raw)
	}
	return value, nil
}

func validDate(value string) bool {
	if len(value) != 10 {
		return false
	}
	parsed, err := time.Parse("2006-01-02", value)
	return err == nil && parsed.Format("2006-01-02") == value
}

func hashText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func defaultSnapshotDir(store *storage.Store, override string) string {
	if strings.TrimSpace(override) != "" {
		cleaned := filepath.Clean(override)
		if filepath.IsAbs(cleaned) {
			return cleaned
		}
		return filepath.Join(store.DataDir, cleaned)
	}
	return filepath.Join(store.DataDir, "snapshots")
}

func ensureDir(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", path, err)
	}
	return nil
}
