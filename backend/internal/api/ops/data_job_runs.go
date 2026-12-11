package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

var idTextPattern = regexp.MustCompile(`^[1-9]\d{0,18}$`)

// dataJobRuns lists data_job_run rows with the same cursor contract as
// GET /api/job-runs (newest first, next_cursor = last returned id).
func (a *API) dataJobRuns(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, err := parseLimit(r, 50, 500)
	if err != nil {
		return nil, err
	}
	beforeID := strings.TrimSpace(r.URL.Query().Get("before_id"))
	if beforeID != "" && !idTextPattern.MatchString(beforeID) {
		return nil, badRequest("分页的运行编号无效")
	}
	where := []string{"1 = 1"}
	args := []any{}
	if beforeID != "" {
		where = append(where, "r.id < ?")
		args = append(args, beforeID)
	}
	if code := strings.TrimSpace(r.URL.Query().Get("code")); code != "" {
		where = append(where, "r.job_code = ?")
		args = append(args, code)
	}
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" {
		where = append(where, "r.status = ?")
		args = append(args, status)
	}
	rows, err := a.store.OLTP.Reader.QueryContext(context.Background(),
		`SELECT r.id, COALESCE(d.name, r.job_code), r.job_code, r.status, COALESCE(r.target_date, ''),
		        r.trigger_kind, r.attempt_count, r.scheduled_for, r.started_at, r.finished_at,
		        r.created_at, r.updated_at, r.triggered_by_agent_run_id, r.data_gaps
		   FROM data_job_run r LEFT JOIN job_definition d ON d.id = r.job_id
		  WHERE `+strings.Join(where, " AND ")+`
		  ORDER BY r.id DESC LIMIT ?`, append(args, limit+1)...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	for rows.Next() {
		var id int64
		var taskName, taskCode, status, targetDate, triggerKind string
		var scheduledFor, startedAt, finishedAt sql.NullString
		var createdAt, updatedAt string
		var attemptCount sql.NullInt64
		var triggeredBy sql.NullInt64
		var dataGaps sql.NullString
		if err := rows.Scan(&id, &taskName, &taskCode, &status, &targetDate, &triggerKind,
			&attemptCount, &scheduledFor, &startedAt, &finishedAt, &createdAt, &updatedAt,
			&triggeredBy, &dataGaps); err != nil {
			return nil, err
		}
		gaps, err := a.resolveJSON(dataGaps, []any{})
		if err != nil {
			return nil, err
		}
		items = append(items, map[string]any{
			"id": idString(id), "task_name": taskName, "task_code": taskCode, "status": status,
			"target_date": targetDate, "trigger_kind": triggerKind, "attempt_count": attemptCount.Int64,
			"scheduled_for": nullString(scheduledFor), "started_at": nullString(startedAt),
			"finished_at": nullString(finishedAt), "created_at": createdAt, "updated_at": updatedAt,
			"triggered_by_agent_run_id": nullIntString(triggeredBy), "data_gaps": gaps,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	nextCursor := any(nil)
	if len(items) > limit {
		items = items[:limit]
		nextCursor = items[len(items)-1]["id"]
	}
	return map[string]any{"items": items, "next_cursor": nextCursor}, nil
}

// dataJobRunDetail returns one data_job_run row with its task definition.
func (a *API) dataJobRunDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	var id, jobID int64
	var jobCode, status, createdAt, updatedAt, triggerKind string
	var targetDate, scheduledFor, startedAt, finishedAt, logText, artifactsText, dataGaps sql.NullString
	var attemptCount sql.NullInt64
	var triggeredBy sql.NullInt64
	err = a.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT id, job_id, job_code, COALESCE(target_date, ''), trigger_kind, status, attempt_count,
		        scheduled_for, log, artifacts, data_gaps, triggered_by_agent_run_id,
		        started_at, finished_at, created_at, updated_at
		   FROM data_job_run WHERE id = ?`, runID,
	).Scan(&id, &jobID, &jobCode, &targetDate, &triggerKind, &status, &attemptCount,
		&scheduledFor, &logText, &artifactsText, &dataGaps, &triggeredBy,
		&startedAt, &finishedAt, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("NOT_FOUND", fmt.Sprintf("数据拉取记录不存在：%d", runID))
	}
	if err != nil {
		return nil, err
	}
	logValue, err := a.resolveText(logText)
	if err != nil {
		return nil, err
	}
	if logString, ok := logValue.(string); ok && len([]rune(logString)) > 5000 {
		logValue = truncateRunes(logString, 5000)
	}
	artifacts, err := a.resolveJSON(artifactsText, []any{})
	if err != nil {
		return nil, err
	}
	gaps, err := a.resolveJSON(dataGaps, []any{})
	if err != nil {
		return nil, err
	}
	view := map[string]any{
		"id": idString(id), "job_id": idString(jobID), "job_code": jobCode,
		"task_code": jobCode, "task_name": scheduledTaskName(jobCode),
		"target_date": targetDate.String, "trigger_kind": triggerKind, "status": status,
		"attempt_count": attemptCount.Int64, "scheduled_for": nullString(scheduledFor),
		"log": logValue, "artifacts": artifacts, "data_gaps": gaps,
		"triggered_by_agent_run_id": nullIntString(triggeredBy),
		"started_at":                nullString(startedAt), "finished_at": nullString(finishedAt),
		"created_at": createdAt, "updated_at": updatedAt,
	}
	if definition, err := a.findJobByID(context.Background(), jobID); err == nil && definition != nil {
		view["job"] = jobBaseView(definition)
	}
	return view, nil
}

// listDataJobRuns returns the pull history of one datasource task.
func (a *API) listDataJobRuns(ctx context.Context, jobCode string, limit int, targetDate string) ([]map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, COALESCE(target_date, ''), trigger_kind, scheduled_for, status, attempt_count,
		        log, started_at, finished_at, created_at, triggered_by_agent_run_id
		   FROM data_job_run
		  WHERE job_code = ? AND (? = '' OR target_date = ?)
		  ORDER BY COALESCE(started_at, scheduled_for, created_at) DESC, id DESC LIMIT ?`,
		jobCode, targetDate, targetDate, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var targetDateValue, triggerKind, status, createdAt sql.NullString
		var scheduledFor, logText, startedAt, finishedAt sql.NullString
		var attemptCount sql.NullInt64
		var triggeredBy sql.NullInt64
		if err := rows.Scan(&id, &targetDateValue, &triggerKind, &scheduledFor, &status, &attemptCount,
			&logText, &startedAt, &finishedAt, &createdAt, &triggeredBy); err != nil {
			return nil, err
		}
		logValue, err := a.resolveText(logText)
		if err != nil {
			return nil, err
		}
		if logString, ok := logValue.(string); ok && len([]rune(logString)) > 500 {
			logValue = truncateRunes(logString, 500)
		}
		out = append(out, map[string]any{
			"id": idString(id), "target_date": targetDateValue.String, "trigger_kind": triggerKind.String,
			"scheduled_for": nullString(scheduledFor), "status": status.String,
			"attempt_count": attemptCount.Int64, "log": logValue,
			"started_at": nullString(startedAt), "finished_at": nullString(finishedAt),
			"created_at": createdAt.String, "triggered_by_agent_run_id": nullIntString(triggeredBy),
			"can_backfill": false,
		})
	}
	return out, rows.Err()
}
