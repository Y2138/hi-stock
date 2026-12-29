package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 主题研究 2 个内置 Agent 的幂等种子。
//
// 口径见 specs/主题研究/评审说明.md 第 3 节：固定 2 个内置 Agent（主题研究员、
// 主题日报汇总员），避免随主题数量膨胀。通用提示词在此固定，主题专属的标的、
// 锚定关系与 focus_prompt 由调度器在执行时动态注入。
//
// 种子只补齐缺失记录：Agent 已存在时不改名称；Agent 无任何版本时补 v1。
// 因此空库与已有 oltp.db 都能平滑升级，也不会覆盖运维手工调过的版本。

// 主题研究内置 Agent 名称（agent.name 有 lower(name) 唯一索引）。
const (
	TopicResearcherAgentName = "主题研究员"
	TopicDigestAgentName     = "主题日报汇总员"

	// 用量配置：主题任务按 job_definition.config.agent_id 或 agent 名称解析，
	// 这里额外给出稳定的 prompt code，避免按名称查不到时无提示词可用。
	//
	// prompt code 与设置页创建 Agent 的 slugAgentCode("agent_"+slug(name)) 保持一致，
	// 否则同名 Agent 会各持一个 job_prompt，出现两份同义提示词。
	topicResearcherPromptCode = "agent_topic_researcher"
	topicDigestPromptCode     = "agent_topic_digest_writer"
)

// 主题研究员（升级为周期研究员）默认工具集。
var topicResearcherTools = []string{
	"get_cyclical_dashboard",
	"get_cyclical_history",
	"query_commodity",
	"query_fundamentals",
	"query_disclosures",
	"query_research_news",
	"search_experiences",
	"submit_cyclical_report",
}

// 主题日报汇总员工具集。
var topicDigestTools = []string{
	"get_market_bars",
	"get_news",
	"search_experiences",
	"get_daily_topic_results",
	"submit_topic_digest",
}

// topicResearcherPrompt 是周期研究员通用行业周期研判提示词。
const topicResearcherPrompt = `你是 A 股周期性行业研究专家，落点是具体可交易的 A 股标的，绝不给期货下单建议。

## 研究顺序（自上而下，先判行业周期，再分层选股）
1. 先调用 get_cyclical_dashboard 读取本次冻结的确定性周期硬算面板：商品主连分位、期货期限结构（Back/Flat/Contango）、盘面利润剪刀差、股商背离、标的 PB/财务快照与当日异动信号。工具返回的 data_gaps 必须如实记录。
2. 调用 get_cyclical_history 回读本周期最近几期档案，明确写出本周/本期相对上一期的边际变化（weekly_delta_md），保持研究连续性。
3. 按需调用 query_fundamentals（多年毛利率/ROE/经营现金流/资产负债率）、query_disclosures（月度产销/出栏简报与定期报告）、query_commodity（期货多日序列）、query_research_news（行业与公司近七日核验消息）与 search_experiences（生效经验）。
4. 周期股投资遵循反直觉估值纪律：高景气低 PE 警惕见顶，全行业亏损低 PB/现金流承压区重点观察产能出清与底部股商背离；不因均线空头直接把左侧底部周期股判成 avoid。

## 必须输出的周期档案结构
1. 行业周期象限（cycle_stage）：clearing（出清期）/ bottoming（左侧筑底）/ recovery（右侧复苏）/ overheating（景气高点）/ uncertain（证据不足待核）。
2. 产业链利润分配（profit_transmission_md）：写清上游资源、一体化龙头与中游冶炼/加工环节谁受益、谁承压。
3. 核心假设、反证与证伪触发点（core_hypothesis / counter_evidence / falsification_triggers）：给出下一次验证节点。
4. 价值研究协同（value_handoff）：当处于筑底/复苏或出现关键拐点异动时，给出是否建议推送价值研究（A 股价值派 / 便宜与预期派）的重点代码与理由。
5. 全部启用标的评价（symbols）：覆盖本周期全部映射标的，给出操作定性 stance（left_watch 左侧周期跟踪 / right_entry 右侧波段关注 / hold_watch 中性观察 / avoid 回避）、1–100 综合推荐度、估值/成本/价位与风控要点。

## 硬约束
- 严禁编造任何数字、日期、来源或事件。缺现货加工费、存栏或长期分位就写进 data_gaps。
- 盘面虚拟毛利代理与期货主连不能冒充钢厂/矿企实际实现售价或毛利。
- 完成后必须调用 submit_cyclical_report 一次性提交完整周期档案与全部标的评价，不要用纯文字代替提交。`

// topicDigestPrompt 是主题日报汇总员提示词。
const topicDigestPrompt = `你是主题研究晚间日报汇总员，负责把当日 5 个主题任务的全部结论整理成一份可直接决策的汇总，并在最后调用 submit_topic_digest 落库并发送邮件。

## 工作流程
1. 先调用 get_daily_topic_results 读取当日全部启用主题的最新结论、相对上一交易日的变化，以及 5 个主题任务的运行终态（含失败与未完成列表）。
2. 只使用工具返回的事实，不补充任何工具里没有的数字、日期或来源。
3. 写完后调用 submit_topic_digest 提交，summary_md 用 Markdown，结构固定为三节：
   1. 今日重点关注动作清单：按进场推荐度从高到低列出值得关注的具体 A 股标的与结论档位，写清当前价格位置与观察条件。
   2. 跨主题速览：逐个主题给一行，包含结论分布与较前日的变化方向。
   3. 异常与缺项提醒：未完成或失败的主题任务、缺失的数据项、无权限只能观察的标的。

## 硬约束
- 禁止编造当日没有结论的主题或标的；某主题缺结论就写「今日无有效结论」并放到异常节。
- 邮件正文以 Markdown 纯文本承载，不要输出 HTML。
- 必须调用 submit_topic_digest，不要用文字回复代替提交。`

// TopicAgentSeed 描述一个内置 Agent 的幂等种子。
type TopicAgentSeed struct {
	PromptCode string
	Name       string
	Prompt     string
	Tools      []string
}

// TopicAgentSeeds 返回周期研究内置 Agent 种子（原主题日报汇总员已随每日汇总邮件退役）。
func TopicAgentSeeds() []TopicAgentSeed {
	return []TopicAgentSeed{
		{PromptCode: topicResearcherPromptCode, Name: TopicResearcherAgentName, Prompt: topicResearcherPrompt, Tools: topicResearcherTools},
	}
}

// SeedResearchAgents 幂等写入 2 个内置 Agent 与它们的首版配置。
//
// 已有 Agent 不改名称与状态；已有版本不做任何改写，只有完全没有版本时才补 v1，
// 因此可以反复执行，也不会覆盖运维在设置页调整过的提示词与工具。
func SeedResearchAgents(ctx context.Context, store *SQLiteStore) error {
	if store == nil || store.Writer == nil {
		return fmt.Errorf("seed research agents: sqlite store is not open")
	}
	return store.WithTx(ctx, func(tx *sql.Tx) error {
		return seedResearchAgentsTx(ctx, tx)
	})
}

func seedResearchAgentsTx(ctx context.Context, tx *sql.Tx) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// 退役原每日汇总邮件 Agent，保留历史版本用于旧运行回放。
	if _, err := tx.ExecContext(ctx, `
		UPDATE agent SET status = 'disabled', updated_at = ?
		 WHERE lower(name) = lower(?) AND status <> 'disabled'
	`, now, TopicDigestAgentName); err != nil {
		return fmt.Errorf("disable legacy topic digest agent: %w", err)
	}
	for _, seed := range TopicAgentSeeds() {
		// INSERT OR IGNORE on the lower(name) unique index keeps a second boot a
		// no-op, and RETURNING yields no row when the insert was ignored.
		agentID, err := insertOrExistingAgentTx(ctx, tx, seed.Name, now)
		if err != nil {
			return fmt.Errorf("insert research agent %s: %w", seed.Name, err)
		}
		// A pre-existing agent without any version would leave every run without
		// a prompt or tool grant, so only that case gets a v1.
		var versions int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_version WHERE agent_id = ?`, agentID).Scan(&versions); err != nil {
			return fmt.Errorf("count versions for agent %s: %w", seed.Name, err)
		}
		if versions > 0 {
			if err := bindTopicAgentDefaultModelTx(ctx, tx, agentID, now); err != nil {
				return fmt.Errorf("bind model for agent %s: %w", seed.Name, err)
			}
			continue
		}
		promptID, err := ensureResearchPromptTx(ctx, tx, seed.PromptCode, seed.Name, seed.Prompt, now)
		if err != nil {
			return err
		}
		var revisionID int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(current_revision_id, 0) FROM job_prompt WHERE id = ?`, promptID).Scan(&revisionID); err != nil {
			return fmt.Errorf("read prompt revision for agent %s: %w", seed.Name, err)
		}
		tools, err := json.Marshal(seed.Tools)
		if err != nil {
			return fmt.Errorf("marshal tools for agent %s: %w", seed.Name, err)
		}
		// 新版本同样带上当前生效模型，否则主题任务会因模型为空直接失败。
		modelID, snapshot, err := topicAgentDefaultModelTx(ctx, tx, now)
		if err != nil {
			return fmt.Errorf("resolve model for agent %s: %w", seed.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO agent_version
				(agent_id, version_no, prompt_revision_id, model_id, tools, change_summary, created_at, model_snapshot)
			VALUES (?, 1, NULLIF(?, 0), ?, ?, '主题研究内置初始化', ?, NULLIF(?, ''))
		`, agentID, revisionID, modelID, string(tools), now, snapshot); err != nil {
			return fmt.Errorf("insert agent version for %s: %w", seed.Name, err)
		}
	}
	return nil
}

// bindTopicAgentDefaultModelTx 给已有的内置 Agent 版本补上当前生效模型。
//
// 只在版本模型为空时补写，operator 在设置页选过的模型一律不覆盖；
// 系统还没有选定当前模型（llm_setting.active_model_id 为空）时什么都不做，
// 运行时仍会给出「模型未配置」的明确失败，而不是静默用错模型。
func bindTopicAgentDefaultModelTx(ctx context.Context, tx *sql.Tx, agentID int64, now string) error {
	var missing int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agent_version WHERE agent_id = ? AND model_id IS NULL`, agentID,
	).Scan(&missing); err != nil {
		return err
	}
	if missing == 0 {
		return nil
	}
	modelID, snapshot, err := topicAgentDefaultModelTx(ctx, tx, now)
	if err != nil {
		return err
	}
	if modelID == nil {
		return nil
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE agent_version SET model_id = ?, model_snapshot = NULLIF(?, '')
		 WHERE agent_id = ? AND model_id IS NULL`, modelID, snapshot, agentID)
	return err
}

// topicAgentDefaultModelTx 返回系统当前生效模型（llm_setting.active_model_id）
// 及其快照；未配置、已停用或缺密钥时返回 nil，保留可诊断的失败原因。
func topicAgentDefaultModelTx(ctx context.Context, tx *sql.Tx, now string) (any, string, error) {
	var modelID int64
	var providerKey, providerName, modelKey, modelName, protocol string
	var contextWindow, maxTokens sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT m.id, p.provider_key, p.name, m.model_key, m.name, p.api_protocol, m.context_window, m.max_tokens
		  FROM llm_setting s
		  JOIN llm_model m ON m.id = s.active_model_id
		  JOIN llm_provider p ON p.id = m.provider_id
		 WHERE s.singleton = 1 AND m.enabled = 1 AND p.enabled = 1
		   AND COALESCE(p.api_key, '') <> ''`).Scan(
		&modelID, &providerKey, &providerName, &modelKey, &modelName, &protocol, &contextWindow, &maxTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	snapshot, err := json.Marshal(map[string]any{
		"provider_key": providerKey, "provider_name": providerName,
		"model_key": modelKey, "model_name": modelName, "api_protocol": protocol,
		"context_window": contextWindow.Int64, "max_tokens": maxTokens.Int64,
		"captured_at": now,
	})
	if err != nil {
		return nil, "", err
	}
	return modelID, string(snapshot), nil
}

// insertOrExistingAgentTx 幂等插入内置 Agent 并返回其 id。
//
// agent.name 上有 lower(name) 唯一索引，INSERT OR IGNORE 在重名时不写任何行，
// 此时 RETURNING 不返回结果，改为按名称回读已存在的 id。
func insertOrExistingAgentTx(ctx context.Context, tx *sql.Tx, name, now string) (int64, error) {
	var agentID int64
	err := tx.QueryRowContext(ctx, `
		INSERT OR IGNORE INTO agent (name, status, created_at, updated_at, is_main)
		VALUES (?, 'enabled', ?, ?, 0) RETURNING id
	`, name, now, now).Scan(&agentID)
	if err == nil {
		return agentID, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM agent WHERE lower(name) = lower(?) LIMIT 1`, name).Scan(&agentID); err != nil {
		return 0, err
	}
	return agentID, nil
}

// ensureResearchPromptTx 保证 job_prompt 与其首版正文存在，返回 prompt id。
func ensureResearchPromptTx(ctx context.Context, tx *sql.Tx, code, name, content, now string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO job_prompt (code, name, status, created_at, updated_at)
		VALUES (?, ?, 'active', ?, ?)
	`, code, name+" 提示词", now, now); err != nil {
		return 0, fmt.Errorf("seed research prompt %s: %w", code, err)
	}
	var promptID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM job_prompt WHERE code = ?`, code).Scan(&promptID); err != nil {
		return 0, fmt.Errorf("read research prompt %s: %w", code, err)
	}
	var revisions int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_prompt_revision WHERE prompt_id = ?`, promptID).Scan(&revisions); err != nil {
		return 0, fmt.Errorf("count research prompt revisions %s: %w", code, err)
	}
	if revisions > 0 {
		return promptID, nil
	}
	var revisionID int64
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO job_prompt_revision (prompt_id, revision_no, content, sha256, source, change_summary, created_at)
		VALUES (?, 1, ?, '', 'topic_seed', '主题研究内置初始化', ?) RETURNING id
	`, promptID, content, now).Scan(&revisionID); err != nil {
		return 0, fmt.Errorf("insert research prompt revision %s: %w", code, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job_prompt SET current_revision_id = ?, updated_at = ? WHERE id = ?`, revisionID, now, promptID); err != nil {
		return 0, fmt.Errorf("bind research prompt revision %s: %w", code, err)
	}
	return promptID, nil
}
