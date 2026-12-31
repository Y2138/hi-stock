package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

// 周期研究任务定义与旧主题定时任务退役。
//
// 口径见 specs/周期研究升级/评审说明.md 第 2 节：
//   - 退役原 6 条日频主题定时任务与每日汇总邮件（enabled=0, cron=''），保留历史运行只读；
//   - 每个交易日 17:35 采集产业数据，供以下任务冻结读取：
//     1) data_cyclical_metrics（交易日 18:10，零 Token 周期硬算与异动检测）；
//     2) workbench_cyclical_weekly（每周五 19:30，周期深度研究与周期档案更新）。

const (
	// 周期研究新任务代码。
	IndustryJobCode        = "data_industry"
	IndustrySearchJobCode  = "workbench_industry_search"
	CyclicalMetricsJobCode = "data_cyclical_metrics"
	CyclicalWeeklyJobCode  = "workbench_cyclical_weekly"

	// 已退役的旧 6 条日频主题任务代码（保留常量供历史兼容回读与退役迁移）。
	TopicNonferrousJobCode  = "topic_nonferrous"
	TopicSteelJobCode       = "topic_steel"
	TopicPVJobCode          = "topic_pv"
	TopicLivestockJobCode   = "topic_livestock"
	TopicElectronicsJobCode = "topic_electronics"
	TopicDailyDigestJobCode = "topic_daily_digest"
)

// RetiredTopicJobCodes 返回已退役的 6 条旧日频主题任务。
func RetiredTopicJobCodes() []string {
	return []string{
		TopicNonferrousJobCode,
		TopicSteelJobCode,
		TopicPVJobCode,
		TopicLivestockJobCode,
		TopicElectronicsJobCode,
		TopicDailyDigestJobCode,
	}
}

// TopicJobCodes 兼容保留，返回周期周度研究任务代码。
func TopicJobCodes() []string {
	return []string{CyclicalWeeklyJobCode}
}

// IsTopicResearchJob reports whether code is the active cyclical research job.
func IsTopicResearchJob(code string) bool {
	return code == CyclicalWeeklyJobCode
}

type cyclicalJobSeed struct {
	Code    string
	Name    string
	Cron    string
	JobType string
	Config  map[string]any
}

func cyclicalJobSeeds() []cyclicalJobSeed {
	return []cyclicalJobSeed{
		{
			Code:    IndustryJobCode,
			Name:    "周期产业数据采集",
			Cron:    "35 17 * * 1-5",
			JobType: "datasource",
			Config:  map[string]any{"trigger_mode": "cron", "category": "data"},
		},
		{
			Code:    IndustrySearchJobCode,
			Name:    "产业缺口智能补采",
			Cron:    "40 17 * * 1-5",
			JobType: "analysis",
			Config:  map[string]any{"trigger_mode": "cron", "category": "analysis"},
		},
		{
			Code:    CyclicalMetricsJobCode,
			Name:    "周期硬算面板与异动检测",
			Cron:    "10 18 * * 1-5",
			JobType: "datasource",
			Config: map[string]any{
				"trigger_mode":          "cron",
				"category":              "data",
				"cyclical_metrics":      true,
				"event_trigger_enabled": false, // 默认只记录异动信号不自动消耗模型 Token，可按需开启
				"cooldown_trading_days": 5,
			},
		},
		{
			Code:    CyclicalWeeklyJobCode,
			Name:    "周期行业周度深度研究",
			Cron:    "30 19 * * 5",
			JobType: "analysis",
			Config: map[string]any{
				"trigger_mode":      "cron",
				"category":          "analysis",
				"cyclical_research": true,
			},
		},
	}
}

// EnsureTopicJobDefinitions 幂等退役旧日频主题任务，并补齐周期研究任务定义。
func EnsureTopicJobDefinitions(ctx context.Context, store *storage.Store) error {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return fmt.Errorf("topic job seed requires sqlite")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		// 1. 幂等退役原 6 条日频主题与汇总邮件定时任务。
		if _, err := tx.ExecContext(ctx, `
			UPDATE job_definition
			   SET enabled = 0, cron = '', updated_at = ?
			 WHERE code IN ('topic_nonferrous','topic_steel','topic_pv','topic_livestock','topic_electronics','topic_daily_digest')
			   AND (enabled <> 0 OR cron <> '')
		`, now); err != nil {
			return fmt.Errorf("retire legacy topic jobs: %w", err)
		}

		// 2. 已存在时保留运维修改过的 cron 与 enabled。
		for _, seed := range cyclicalJobSeeds() {
			cfg, err := json.Marshal(seed.Config)
			if err != nil {
				return fmt.Errorf("marshal cyclical job config %s: %w", seed.Code, err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO job_definition
					(code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
				VALUES (?, ?, ?, ?, ?, 1, ?, ?, 1, 'global')
			`, seed.Code, seed.Name, seed.Cron, seed.JobType, string(cfg), now, now); err != nil {
				return fmt.Errorf("seed cyclical job %s: %w", seed.Code, err)
			}
		}
		return nil
	})
}
