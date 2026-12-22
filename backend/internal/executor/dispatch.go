package executor

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
)

const EvidenceProtocol = scheduler.EvidenceProtocol

type WorkbenchWatch interface {
	Trigger(context.Context, *scheduler.Scheduler, map[string]any) (any, error)
	Retry(context.Context, *scheduler.Scheduler, map[string]any) (any, error)
	Due(context.Context, *scheduler.Scheduler, map[string]any) (any, error)
}

// WorkbenchTrigger translates only known Workbench commands; it never queues
// a placeholder or lets a request specify an arbitrary executable job code.
func WorkbenchTrigger(s *scheduler.Scheduler, watch WorkbenchWatch) func(context.Context, string, map[string]any) (any, error) {
	return func(ctx context.Context, action string, params map[string]any) (any, error) {
		if watch != nil {
			switch action {
			case "watch.run":
				return watch.Trigger(ctx, s, params)
			case "watch.retry":
				return watch.Retry(ctx, s, params)
			case "watch.due":
				return watch.Due(ctx, s, params)
			}
		}
		input := make(map[string]any, len(params)+5)
		for k, v := range params {
			input[k] = v
		}
		if _, ok := input["target_date"]; !ok {
			input["target_date"] = input["date"]
		}
		input["async"] = true
		input["pipeline_protocol"] = EvidenceProtocol
		domain, _ := params["domain"].(string)
		domains := map[string]string{"market": "market_postclose_expectation", "sector": "workbench_sector_analysis", "pool_review": "workbench_pool_review", "watch_research": "workbench_watch_research"}
		var code string
		switch action {
		case "manual.research", "manual.retry":
			code = manualJob
			input["formal"], input["side_effect_policy"] = false, "none"
		case "analysis.trigger", "analysis.retry":
			code = domains[domain]
			if action == "analysis.retry" {
				// The Workbench validated this code against the requested domain
				// when it loaded the original run.
				if original, _ := params["job_code"].(string); original != "" {
					code = original
				}
			}
			input["formal"], input["side_effect_policy"] = false, "none"
		case "sectors.formal_rerun":
			code = sectorTask
			source, _ := params["source_run_id"].(string)
			id, err := strconv.ParseInt(source, 10, 64)
			scheduled, _ := params["scheduled_for"].(string)
			if err != nil || id <= 0 || scheduled == "" {
				return nil, httpserver.BadRequest("正式补跑缺少原定时运行")
			}
			input = map[string]any{
				"trigger_kind": "cron", "async": true, "target_date": params["target_date"],
				"source_run_id": source, "scheduled_for": scheduled,
			}
		case "sectors.analyze":
			code = "workbench_sector_analysis"
			input["scope_key"], input["session_phase"], input["formal"], input["side_effect_policy"] = "global", "postclose", false, "none"
		case "sectors.resume_pool":
			// The existing Workbench domain service validates and applies adoption.
			return nil, nil
		case "expectation.postclose":
			code = "market_postclose_expectation"
			input["session_phase"] = "postclose"
		case "expectation.preopen":
			code = "market_preopen_adjust"
			input["session_phase"] = "preopen"
		case "expectation.recap":
			code = "market_postclose_review"
			input["session_phase"] = "postclose"
		case "pool.review", "pool.entry_review", "pool.retry":
			code = "workbench_pool_review"
			if action == "pool.review" {
				input["side_effect_policy"] = "full"
			}
			if action == "pool.entry_review" {
				entry, _ := params["entry_id"].(string)
				input["scope_key"], input["formal"], input["side_effect_policy"] = "entry:"+entry, false, "none"
			}
		case "topics.run":
			// 手动触发单主题研究：目标任务由工作台按主题配置校验后给出。
			requested, _ := params["job_code"].(string)
			if !IsTopicResearchJob(requested) {
				return nil, httpserver.BadRequest("主题研究任务代码无效")
			}
			code = requested
			// 手动触发保持与定时任务同一条正式路径：结论落 research_daily_verdict，
			// scope_key 按任务代码区分，避免与定时运行互相串单。
			input["scope_key"] = requested
		case "watch.run", "watch.retry":
			code = "workbench_watch_research"
		case "watch.due":
			code = "workbench_watch_daily"
		default:
			return nil, httpserver.BadRequest("未知工作台执行命令")
		}
		if !s.HasHandler(code) {
			return nil, &httpserver.APIError{HTTPStatus: 409, Code: "EXECUTOR_NOT_CONFIGURED", Message: "该任务没有接入执行器"}
		}
		var result map[string]any
		var err error
		if action == "analysis.retry" || action == "pool.retry" || action == "watch.retry" || action == "manual.retry" {
			raw, _ := params["run_id"].(string)
			id, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || id <= 0 {
				return nil, httpserver.BadRequest("运行编号无效")
			}
			result, err = s.Retry(ctx, code, id)
			if errors.Is(err, scheduler.ErrRunNotRetryable) || errors.Is(err, sql.ErrNoRows) {
				return nil, &httpserver.APIError{HTTPStatus: 409, Code: "RUN_NOT_RETRYABLE", Message: "原运行状态或协议不支持证据回放"}
			}
		} else {
			result, err = s.Trigger(ctx, code, input)
		}
		if err != nil {
			return nil, err
		}
		if id, ok := result["run_id"].(int64); ok {
			result["run_id"] = strconv.FormatInt(id, 10)
		}
		if date, ok := input["target_date"].(string); ok && date != "" {
			result["date"] = date
		}
		if scope, ok := input["scope_key"].(string); ok {
			result["scope_key"] = scope
		}
		if action == "pool.entry_review" {
			result["entry_id"] = params["entry_id"]
			result["state"], result["in_flight"], result["decision"] = "in_flight", true, nil
		}
		return result, nil
	}
}
