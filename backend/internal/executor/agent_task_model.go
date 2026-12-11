package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
)

type agentTaskVersion struct {
	agent, id        string
	number           int
	modelID          int64
	prompt, workflow string
	tools            []string
	snapshot         json.RawMessage
}

func (a *AgentTasks) resolveAgentTaskVersion(ctx context.Context, tx *sql.Tx, id string, taskID int64) (agentTaskVersion, error) {
	var v agentTaskVersion
	agentID, err := strconv.ParseInt(id, 10, 64)
	if err != nil || agentID <= 0 {
		return v, httpserver.BadRequest("agent id 必须为正整数")
	}
	v.agent = strconv.FormatInt(agentID, 10)
	var status string
	var versionID sql.NullInt64
	var tools, providerKey, providerName, modelKey, modelName, protocol string
	var modelEnabled, hasKey bool
	var contextWindow, maxTokens int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(a.status,''),v.id,COALESCE(v.version_no,0),COALESCE(v.model_id,0),COALESCE(r.content,''),COALESCE(v.tools,''),
		COALESCE(m.enabled,0)<>0 AND COALESCE(p.enabled,0)<>0, trim(COALESCE(p.api_key,''))<>'',
		COALESCE(p.provider_key,''),COALESCE(p.name,''),COALESCE(m.model_key,''),COALESCE(m.name,''),COALESCE(p.api_protocol,''),
		COALESCE(m.context_window,0),COALESCE(m.max_tokens,0)
		FROM agent a LEFT JOIN agent_version v ON v.id=(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC LIMIT 1)
		LEFT JOIN job_prompt_revision r ON r.id=v.prompt_revision_id LEFT JOIN llm_model m ON m.id=v.model_id
		LEFT JOIN llm_provider p ON p.id=m.provider_id WHERE a.id=?`, agentID).Scan(&status, &versionID, &v.number, &v.modelID, &v.prompt, &tools, &modelEnabled, &hasKey,
		&providerKey, &providerName, &modelKey, &modelName, &protocol, &contextWindow, &maxTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return v, agentTaskError(http.StatusNotFound, "AGENT_NOT_FOUND", "Agent 不存在")
	}
	if err != nil {
		return v, err
	}
	if status != "enabled" {
		return v, agentTaskError(http.StatusConflict, "AGENT_DISABLED", "Agent 已停用，不能参与新运行")
	}
	if !versionID.Valid {
		return v, agentTaskError(http.StatusConflict, "AGENT_NO_VERSION", "Agent 没有可用版本")
	}
	v.id = strconv.FormatInt(versionID.Int64, 10)
	if err := a.decodeAgentTaskJSON(tools, &v.tools); err != nil {
		return v, err
	}
	v.prompt, err = a.store.Blobs.Resolve(v.prompt)
	if err != nil {
		return v, err
	}
	var reasons []string
	if v.modelID <= 0 || !modelEnabled || !hasKey || modelKey == "" {
		reasons = append(reasons, "未绑定可用模型或缺少 API Key")
	}
	if strings.TrimSpace(v.prompt) == "" {
		reasons = append(reasons, "未绑定提示词")
	}
	if len(v.tools) == 0 {
		reasons = append(reasons, "没有工具权限")
	}
	if len(reasons) > 0 {
		return v, agentTaskError(http.StatusConflict, "AGENT_NOT_RUNNABLE", "该 Agent 未完整配置："+strings.Join(reasons, "、"))
	}
	v.snapshot = agentTaskJSON(map[string]any{"provider_key": providerKey, "provider_name": providerName, "model_key": modelKey, "model_name": modelName, "api_protocol": protocol, "context_window": contextWindow, "max_tokens": maxTokens})

	// Per-agent workflow overrides a task default; the immutable agent prompt remains the system prompt.
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT r.content FROM agent_task_prompt a JOIN job_prompt_revision r ON r.prompt_id=a.prompt_id
		WHERE a.agent_id=? AND a.task_code=d.code ORDER BY r.revision_no DESC LIMIT 1),r.content,'')
		FROM job_definition d LEFT JOIN job_prompt p ON p.id=d.prompt_id LEFT JOIN job_prompt_revision r ON r.id=p.current_revision_id AND r.prompt_id=p.id WHERE d.id=?`, agentID, taskID).Scan(&v.workflow)
	if err != nil {
		return v, err
	}
	v.workflow, err = a.store.Blobs.Resolve(v.workflow)
	return v, err
}

func (a *AgentTasks) runAgentTaskBranch(ctx context.Context, run *agentTaskRun, branch agentTaskWork) (map[string]any, string) {
	v := branch.version
	if ctx.Err() != nil {
		return nil, "执行已取消"
	}
	cfg, err := llm.ResolveActiveModel(ctx, a.store, v.modelID)
	if err != nil || cfg.APIKey == "" {
		return nil, "模型配置不可用"
	}

	// No account access, external browsing, or domain submissions on this generic path.
	var tools []llm.RegisteredTool
	permission := map[string]string{
		"read_instrument_bars": "market", "read_market_bars": "market", "read_market_breadth": "market", "read_market_funds": "market",
		"read_sector_rows": "board", "read_sector_detail": "board",
		"read_financials": "financial", "read_valuation": "valuation",
	}
	for _, tool := range llm.DomainTools(a.store, llm.ToolScope{TradeDate: run.date, CutoffAt: run.cutoff}) {
		if grant := permission[tool.Spec.Name]; grant != "" && slices.Contains(v.tools, grant) {
			tools = append(tools, tool)
		}
	}
	var unavailable []string
	for _, grant := range v.tools {
		if grant != "market" && grant != "board" && grant != "financial" && grant != "valuation" {
			unavailable = append(unavailable, grant)
		}
	}
	user := fmt.Sprintf("执行任务「%s」（%s），目标日期 %s，数据截至 %s。只引用可验证的已返回证据，明确披露缺项，不得用常识补造当期事实。直接返回 Markdown 正文；不代替其他业务任务写入。", run.name, run.code, run.date, run.cutoff)
	if len(unavailable) > 0 {
		user += " 本执行器未接入这些工具权限：" + strings.Join(unavailable, "、") + "。"
	}
	if v.workflow != "" {
		user += "\n\n任务流程：\n" + v.workflow
	}
	branchID := branch.key
	if v.id != branch.key {
		branchID += ":" + v.id
	}
	result, err := llm.RunAgentLoopWithOptions(ctx, a.client, cfg, v.prompt, user, tools, llm.LoopOptions{
		BeforeModel: func(ctx context.Context) (func(), error) { return llm.ModelSlot(ctx, a.store, 2) },
		Invoke:      llm.EvidenceHook(a.store, llm.EvidenceScope{RunID: run.id, BranchID: branchID, ScopeKey: run.businessKey(), Attempt: run.attempt, AnchorAt: run.cutoff, CutoffAt: run.cutoff}, ""),
	})
	if err != nil {
		// Never persist raw transport, provider, or tool errors (URL, body, and credentials may be sensitive).
		var upstream *llm.HTTPError
		switch {
		case errors.As(err, &upstream):
			return nil, fmt.Sprintf("模型请求返回 HTTP %d", upstream.StatusCode)
		case errors.Is(err, context.Canceled):
			return nil, "执行已取消"
		case errors.Is(err, context.DeadlineExceeded):
			return nil, "执行超时"
		default:
			return nil, "模型或工具循环未完成"
		}
	}
	return map[string]any{"text": strings.ReplaceAll(result.FinalText, cfg.APIKey, "[REDACTED]"), "usage": result.Usage, "unavailable_tools": unavailable}, ""
}
