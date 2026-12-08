// 02 · Agent 管理与版本回读（settings 能力写入；写入需正式接管与能力位）。
import type pg from "pg";
import { ApiError, apiErrors } from "../../http/router.js";
import { getAgentTaskPrompt, setAgentTaskPrompt } from "./task-prompt-service.js";
import {
  AGENT_TOOL_CATALOG,
  mainAgentStatus,
  createAgent,
  getAgent,
  listAgents,
  listEnabledModels,
  listPromptTemplates,
  setAgentStatus,
  updateAgent,
  type AgentVersionInput,
} from "./service.js";
import { ensureMainAgentPreset } from "./preset.js";
import { ensureSubagentPresets, listSubagentPresets } from "./subagent-presets.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

function parseVersionInput(body: Record<string, unknown>): AgentVersionInput {
  const tools = Array.isArray(body.tools) ? body.tools.map(String) : [];
  const prompt = body.prompt_revision_id;
  const model = body.model_id;
  if (prompt !== undefined && prompt !== null && typeof prompt !== "string") {
    throw apiErrors.badRequest("prompt_revision_id 必须是字符串或 null");
  }
  if (model !== undefined && model !== null && typeof model !== "string") {
    throw apiErrors.badRequest("model_id 必须是字符串或 null");
  }
  return {
    tools,
    prompt_revision_id: prompt === undefined ? null : (prompt as string | null),
    prompt_content: typeof body.prompt_content === "string" ? body.prompt_content : null,
    model_id: model === undefined ? null : (model as string | null),
    change_summary: typeof body.change_summary === "string" ? body.change_summary : null,
  };
}

export const agentTaskPromptRoutes = {
  /** 子 Agent 在某任务上的流程版本：继承任务级或本 Agent 覆盖，带历史版本正文。 */
  async get({ pool, params, query }: Ctx) {
    const id = params.id ?? "";
    const taskCode = params.taskCode ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    void query;
    return { data: await getAgentTaskPrompt(pool, { agentId: id, taskCode }) };
  },

  /** 保存：custom 追加新版本，reset_inherit 删除覆盖；并发用 expected_revision_id 做 CAS。 */
  async patch({ pool, params, body }: Ctx) {
    const id = params.id ?? "";
    const taskCode = params.taskCode ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    const value = (body ?? {}) as Record<string, unknown>;
    const mode = value.mode;
    if (mode !== "custom" && mode !== "reset_inherit") {
      throw apiErrors.badRequest("mode 只能是 custom 或 reset_inherit");
    }
    if (typeof value.expected_revision_id !== "string") {
      throw apiErrors.badRequest("expected_revision_id 必须提供当前有效版本 id");
    }
    if (mode === "custom" && typeof value.content !== "string") {
      throw apiErrors.badRequest("content 必须提供");
    }
    return {
      data: await setAgentTaskPrompt(pool, {
        agentId: id, taskCode, mode,
        expected_revision_id: value.expected_revision_id,
        ...(typeof value.content === "string" ? { content: value.content } : {}),
        ...(typeof value.change_summary === "string" ? { change_summary: value.change_summary } : {}),
      }),
    };
  },
};

export const agentRoutes = {
  async tools() {
    return { data: AGENT_TOOL_CATALOG };
  },

  /** 页面选项：已启用模型（厂商+模型名）、六份可复制提示词模板、工具目录。 */
  async options({ pool }: Ctx) {
    return {
      data: {
        models: await listEnabledModels(pool),
        templates: listPromptTemplates(),
        tools: AGENT_TOOL_CATALOG,
      },
    };
  },

  async list({ pool }: Ctx) {
    return { data: await listAgents(pool) };
  },

  /** 主 Agent 状态：未指定或不可用时返回原因。 */
  /** 初始化系统主 Agent：幂等，已有主 Agent 时不覆盖。 */
  async ensureMain({ pool }: Ctx) {
    return { status: 201, data: await ensureMainAgentPreset(pool) };
  },

  /** 六份参考身份的名录（不写库）：名录页据此展示预置身份与立场。 */
  async presets(): Promise<{ data: unknown }> {
    return {
      data: listSubagentPresets().map(({ key, name, stance, sha256 }) => ({ key, name, stance, sha256 })),
    };
  },

  /** 幂等初始化六个预置子 Agent：同名跳过，不覆盖用户修订。 */
  async ensurePresets({ pool }: Ctx) {
    return { status: 201, data: await ensureSubagentPresets(pool) };
  },

  async main({ pool }: Ctx) {
    return { data: await mainAgentStatus(pool) };
  },

  /**
   * 兼容入口保留但拒绝改派：系统主 Agent 是唯一预置身份，
   * 主身份只能通过 /api/agents/main/preset 初始化，不允许从子 Agent 指定或取消。
   */
  async designateMain(): Promise<never> {
    throw new ApiError(
      409,
      "AGENT_MAIN_FIXED",
      "系统主 Agent 是固定预置身份：请在「系统主 Agent」里配置，不要从子 Agent 指定或取消",
    );
  },

  async detail({ pool, params }: Ctx) {
    const id = params.id ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    return { data: await getAgent(pool, id) };
  },

  async create({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.name !== "string") throw apiErrors.badRequest("name 必须提供");
    return { status: 201, data: await createAgent(pool, { name: value.name, version: parseVersionInput(value) }) };
  },

  async addVersion({ pool, params, body }: Ctx) {
    const id = params.id ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    const value = (body ?? {}) as Record<string, unknown>;
    const expected = Number(value.expected_version_no);
    if (!Number.isInteger(expected) || expected < 1) throw apiErrors.badRequest("expected_version_no 必须是正整数");
    return { data: await updateAgent(pool, { agent_id: id, expected_version_no: expected, version: parseVersionInput(value) }) };
  },

  async changeStatus({ pool, params, body }: Ctx) {
    const id = params.id ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    const value = (body ?? {}) as Record<string, unknown>;
    if (value.status !== "enabled" && value.status !== "disabled") {
      throw apiErrors.badRequest("status 必须是 enabled/disabled");
    }
    return { data: await setAgentStatus(pool, { agent_id: id, status: value.status }) };
  },
};
