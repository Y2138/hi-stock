package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync"
	"time"
)

// 主题研究 Barrier 汇合检测。
//
// 口径见 specs/主题研究/评审说明.md 第 1 节：
//   - 任一 topic_* 任务（不含汇总）进入终态后，检查当日全部启用的主题任务是否都已有终态 job_run；
//   - 全部到达且当日 research_daily_digest 尚未落库（或未进入终态）时，自动触发一次 topic_daily_digest；
//   - 21:00 定时兜底触发时若当日已发送，直接幂等跳过并记成功日志。

// 主题研究任务代码（与 executor 包的常量保持一致，避免 scheduler 反向依赖 executor）。
const (
	TopicDailyDigestJobCode = "topic_daily_digest"
)

// topicResearchJobCodes 是参与 Barrier 的 5 条主题任务。
var topicResearchJobCodes = []string{
	"topic_nonferrous", "topic_steel", "topic_pv", "topic_livestock", "topic_electronics",
}

// topicTerminalStatuses 是 Barrier 认为「已到达」的终态。
var topicTerminalStatuses = []string{StatusSuccess, StatusPartial, StatusFailed}

// topicBarrierMu 串行化同一天的汇合判断，避免 5 个任务同时结束互相竞争触发。
var topicBarrierMu sync.Mutex

// consumedDigestTriggers 记录已由 Barrier 提前触发的 日期+run 组合，
// 防止同一个终态 run 被重复检测时二次入队。
var consumedDigestTriggers sync.Map

// IsTopicResearchJob reports whether code is one of the 5 per-theme research jobs.
func IsTopicResearchJob(code string) bool {
	for _, c := range topicResearchJobCodes {
		if c == code {
			return true
		}
	}
	return false
}

// TopicResearchJobCodes 返回参与 Barrier 的主题任务代码。
func TopicResearchJobCodes() []string {
	return append([]string{}, topicResearchJobCodes...)
}

// TopicBarrierResult 描述一次汇合检测的结论。
type TopicBarrierResult struct {
	// Triggered 表示这次调用真正入队了汇总任务。
	Triggered bool `json:"triggered"`
	// Reused 表示汇总任务已在执行或已有终态。
	Reused bool `json:"reused"`
	// DigestRunID 是汇总任务的 run id（可能为 0，表示没有触发）。
	DigestRunID int64 `json:"digest_run_id"`
	// Pending 是尚未到达终态的主题任务代码。
	Pending []string `json:"pending"`
	// Reason 是未触发时的稳定原因码。
	Reason string `json:"reason"`
}

// TopicBarrier 在某个主题任务进入终态后调用，判断是否可以提前汇合。
//
// 只有 trigger 为真（也就是真正入队了汇总任务）时才会调用 s.Trigger，
// 其余情况只返回判断结果，不产生任何副作用。
func (s *Scheduler) TopicBarrier(ctx context.Context, day string) (TopicBarrierResult, error) {
	result := TopicBarrierResult{Pending: []string{}}
	if s == nil || s.store == nil || s.store.OLTP == nil || day == "" {
		result.Reason = "NO_STORE"
		return result, nil
	}
	topicBarrierMu.Lock()
	defer topicBarrierMu.Unlock()

	pending, err := s.pendingTopicJobs(ctx, day)
	if err != nil {
		return result, err
	}
	result.Pending = pending
	if len(pending) > 0 {
		result.Reason = "THEMES_NOT_TERMINAL"
		return result, nil
	}
	digestRunID, state, err := s.topicDigestState(ctx, day)
	if err != nil {
		return result, err
	}
	result.DigestRunID = digestRunID
	if state == "terminal" {
		result.Reason = "DIGEST_ALREADY_TERMINAL"
		result.Reused = true
		return result, nil
	}
	if state == "running" {
		result.Reason = "DIGEST_RUNNING"
		result.Reused = true
		return result, nil
	}
	// Store the in-flight digest run so a later theme finishing cannot enqueue a
	// second digest for the same day before the first one reports terminal.
	if _, loaded := consumedDigestTriggers.LoadOrStore(day, struct{}{}); loaded {
		result.Reason = "DIGEST_TRIGGER_ALREADY_ENQUEUED"
		return result, nil
	}
	// The digest is enqueued asynchronously: the finishing theme run must not
	// wait for another LLM run to complete before it can report terminal.
	triggerResult, triggerErr := s.Trigger(ctx, TopicDailyDigestJobCode, map[string]any{
		"target_date":        day,
		"trigger_kind":       "barrier",
		"triggered_by":       "topic_barrier",
		"async":              true,
		"formal":             true,
		"side_effect_policy": "full",
	})
	if triggerResult != nil {
		if id, ok := triggerResult["run_id"].(int64); ok {
			result.DigestRunID = id
		}
	}
	if triggerErr != nil {
		consumedDigestTriggers.Delete(day)
		return result, triggerErr
	}
	result.Triggered = true
	result.Reason = "TRIGGERED"
	return result, nil
}

// pendingTopicJobs 返回当日仍未到达终态的主题任务代码。
//
// 只统计 job_definition 里存在且 enabled 的主题任务，这样停用某个主题后
// Barrier 不会永远等一个不会跑的任务。
func (s *Scheduler) pendingTopicJobs(ctx context.Context, day string) ([]string, error) {
	pending := []string{}
	for _, code := range topicResearchJobCodes {
		var enabled int
		var jobID int64
		err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, COALESCE(enabled, 0) FROM job_definition WHERE code = ?`, code).Scan(&jobID, &enabled)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if enabled == 0 {
			continue
		}
		var terminal int
		if err := s.store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM job_run
			 WHERE job_id = ? AND target_date = ?
			   AND status IN ('success', 'partial', 'failed')
		`, jobID, day).Scan(&terminal); err != nil {
			return nil, err
		}
		if terminal == 0 {
			pending = append(pending, code)
		}
	}
	return pending, nil
}

// topicDigestState 返回当日汇总任务的状态：missing / running / terminal 与 run id。
func (s *Scheduler) topicDigestState(ctx context.Context, day string) (int64, string, error) {
	var digestMailStatus sql.NullString
	var digestExists int
	if err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT 1, COALESCE(mail_status, 'pending') FROM research_daily_digest WHERE trade_date = ?`, day).Scan(&digestExists, &digestMailStatus); err == nil {
		if digestMailStatus.String == "sent" {
			return 0, "terminal", nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	var runID int64
	var status string
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT r.id, COALESCE(r.status, '')
		  FROM job_run r JOIN job_definition d ON d.id = r.job_id
		 WHERE d.code = ? AND r.target_date = ?
		 ORDER BY r.id DESC LIMIT 1
	`, TopicDailyDigestJobCode, day).Scan(&runID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		if digestExists == 1 {
			// A digest row exists without any run: treat it as not started so the
			// barrier can still produce the run that owns the record.
			return 0, "missing", nil
		}
		return 0, "missing", nil
	}
	if err != nil {
		return 0, "", err
	}
	for _, terminal := range topicTerminalStatuses {
		if status == terminal {
			return runID, "terminal", nil
		}
	}
	return runID, "running", nil
}

// OnTopicRunComplete 是 SetOnComplete 的主题任务分支：
// 主题任务进入终态后做一次 Barrier 检测，汇总任务则记录幂等跳过或失败原因。
func (s *Scheduler) OnTopicRunComplete(ctx context.Context, code string, runID int64, day, status string) {
	if s == nil || s.store == nil || s.store.OLTP == nil {
		return
	}
	switch {
	case IsTopicResearchJob(code):
		terminal := false
		for _, t := range topicTerminalStatuses {
			if status == t {
				terminal = true
			}
		}
		if !terminal {
			return
		}
		barrierCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		result, err := s.TopicBarrier(barrierCtx, day)
		if err != nil {
			log.Printf("topic barrier check for %s (%s) failed: %v", day, code, err)
			return
		}
		if result.Triggered {
			log.Printf("topic barrier: %s triggered %s run #%d", day, TopicDailyDigestJobCode, result.DigestRunID)
		}
		EmitTimelineEvent(barrierCtx, s.store, runID, "", "barrier", 1, 998, "lifecycle", code, "checked", 0, map[string]any{
			"pending": result.Pending, "reason": result.Reason, "triggered": result.Triggered,
		})
	case code == TopicDailyDigestJobCode:
		if status == StatusSuccess || status == StatusPartial {
			return
		}
		reason := "汇总任务未成功"
		RecordTopicDigestFailure(ctx, s.store, runID, day, reason)
	}
}

// SkipTopicDigestIfSent 在 21:00 兜底触发前检查当日是否已经发过邮件。
//
// 已发送时直接返回 true，调用方记成功日志并跳过模型调用，保证幂等。
func (s *Scheduler) SkipTopicDigestIfSent(ctx context.Context, day string) (bool, error) {
	if s == nil || s.store == nil || s.store.OLTP == nil {
		return false, nil
	}
	return TopicDigestSkipped(ctx, s.store, day)
}
