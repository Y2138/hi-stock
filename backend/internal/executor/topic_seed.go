package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

// 主题研究 6 条 job_definition 种子。
//
// 口径见 specs/主题研究/评审说明.md 第 1 节：
//   - 5 条主题任务在交易日 20:00 并行触发，依赖 daily_data_update 就绪门禁；
//   - 1 条汇总任务 21:00 兜底触发，也会被 Barrier 提前触发。
//
// 全部使用 INSERT OR IGNORE，空库与已有库都可重复执行，也不改写运维调整过的 cron。

// 主题研究任务代码。
const (
	TopicNonferrousJobCode  = "topic_nonferrous"
	TopicSteelJobCode       = "topic_steel"
	TopicPVJobCode          = "topic_pv"
	TopicLivestockJobCode   = "topic_livestock"
	TopicElectronicsJobCode = "topic_electronics"
	TopicDailyDigestJobCode = "topic_daily_digest"
)

// topicJobSeeds 是 6 条主题研究任务定义。
type topicJobSeed struct {
	Code    string
	Name    string
	Cron    string
	Trigger string
}

func topicJobSeeds() []topicJobSeed {
	return []topicJobSeed{
		{Code: TopicNonferrousJobCode, Name: "有色金属主题研究", Cron: "0 20 * * 1-5", Trigger: "cron"},
		{Code: TopicSteelJobCode, Name: "钢铁主题研究", Cron: "0 20 * * 1-5", Trigger: "cron"},
		{Code: TopicPVJobCode, Name: "光伏设备主题研究", Cron: "0 20 * * 1-5", Trigger: "cron"},
		{Code: TopicLivestockJobCode, Name: "养殖主题研究", Cron: "0 20 * * 1-5", Trigger: "cron"},
		{Code: TopicElectronicsJobCode, Name: "消费电子主题研究", Cron: "0 20 * * 1-5", Trigger: "cron"},
		{Code: TopicDailyDigestJobCode, Name: "主题研究每日汇总与邮件", Cron: "0 21 * * 1-5", Trigger: "cron"},
	}
}

// TopicJobCodes 返回 5 条主题研究任务（不含汇总任务）。
func TopicJobCodes() []string {
	return []string{TopicNonferrousJobCode, TopicSteelJobCode, TopicPVJobCode, TopicLivestockJobCode, TopicElectronicsJobCode}
}

// IsTopicResearchJob reports whether code is one of the 5 per-theme research jobs.
func IsTopicResearchJob(code string) bool {
	for _, c := range TopicJobCodes() {
		if c == code {
			return true
		}
	}
	return false
}

// EnsureTopicJobDefinitions 幂等写入 6 条主题研究任务定义。
//
// 已有定义一律保留（名称、cron、enabled 由运维决定），只补齐缺失行，
// 因此 20:00 / 21:00 的调度只有在任务被启用后才会真正领取。
func EnsureTopicJobDefinitions(ctx context.Context, store *storage.Store) error {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return fmt.Errorf("topic job seed requires sqlite")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		for _, seed := range topicJobSeeds() {
			config, err := json.Marshal(map[string]any{
				"trigger_mode":   seed.Trigger,
				"category":       "analysis",
				"topic_research": true,
			})
			if err != nil {
				return fmt.Errorf("marshal topic job config %s: %w", seed.Code, err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO job_definition
					(code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
				VALUES (?, ?, ?, 'analysis', ?, 1, ?, ?, 1, 'global')
			`, seed.Code, seed.Name, seed.Cron, string(config), now, now); err != nil {
				return fmt.Errorf("seed topic job %s: %w", seed.Code, err)
			}
		}
		return nil
	})
}
