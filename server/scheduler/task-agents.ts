// 任务级 Agent 绑定：谁执行由任务页决定，业务页不再传 agent_ids。
// 绑定存在 job_definition.config.agents；运行开始时冻结到本次 job_run，改配置只影响之后的运行。
import type pg from "pg";
import { ApiError } from "../http/router.js";
import { inServiceTransaction } from "../db/transaction.js";
import { mainAgentStatus, resolveAgentVersion } from "../modules/agents/service.js";
import { assertWorkbenchWriteAllowed } from "../modules/workbench/write-guard.js";
import { sameTimestampVersion } from "../db/timestamp.js";
import { findScheduledTask } from "./task-catalog.js";
import type { Db } from "./types.js";

/**
 * 按来源/标的归属解析 Agent 的任务：通用绑定对它们不生效，API 直接拒绝，
 * 避免"能保存却不起作用"。它们各自的分配规则在关注池与自选研究页维护。
 */
export const OWNER_RESOLVED_TASKS: Record<string, { label: string; manage_path: string }> = {
  workbench_pool_review: { label: "系统关注池每日复核", manage_path: "/pool" },
  workbench_watch_daily: { label: "自选研究每日复核", manage_path: "/watch" },
};

export interface TaskAgentBinding {
  code: string;
  /** 目录里登记的分类决定绑定规则：大盘单 Agent，其余一或多。 */
  category: string;
  agent_ids: string[];
  agents: Array<{ id: string; name: string; status: string; version_no: number | null; model_key: string | null }>;
  /** 大盘任务展示的主 Agent 身份；未指定时为 null。 */
  main_agent_id: string | null;
  /** 按来源/标的归属解析的任务：页面只展示规则与管理入口，不提供绑定。 */
  owner_resolved: boolean;
  owner_rule: string | null;
  manage_path: string | null;
  /** 绑定身份缺少该任务阶段需要的提交能力时的提示；空数组表示都齐备。 */
  warnings: string[];
}

/** 需要结论提交能力的任务 → 对应工具；其他任务不检查。 */
const SUBMIT_TOOL_BY_TASK: Record<string, string | string[]> = {
  market_news_preopen: "submit_market_news",
  market_postclose_review: "submit_market_conclusion",
  // 盘后双段：先交盘面解读，再交逐指数预期，两把都要授权
  market_postclose_expectation: ["submit_market_commentary", "submit_market_conclusion"],
  market_preopen_adjust: "submit_market_conclusion",
  workbench_sector_analysis: "submit_sector_selection",
};

/** 逐个绑定身份核对提交能力：缺了就给出明确补授提示，不等到运行失败才发现。 */
async function submitWarnings(db: Db, code: string, ids: string[]): Promise<string[]> {
  const required = SUBMIT_TOOL_BY_TASK[code];
  const tools = Array.isArray(required) ? required : required ? [required] : [];
  if (tools.length === 0 || ids.length === 0) return [];
  const names = await db.query<{ id: string; name: string }>(
    "SELECT id::text, name FROM agent WHERE id = ANY($1::bigint[])", [ids]);
  const nameById = new Map(names.rows.map((row) => [row.id, row.name]));
  const out: string[] = [];
  for (const id of ids) {
    const version = await resolveAgentVersion(db as pg.Pool, id);
    for (const tool of tools) {
      if ((version.tools ?? []).includes(tool)) continue;
      const label = tool === "submit_market_conclusion" ? "提交大盘结论"
        : tool === "submit_market_commentary" ? "提交盘面解读"
          : tool === "submit_market_news" ? "提交盘前消息" : "提交板块结论";
      out.push(`${nameById.get(id) ?? id} 未授权「${label}」，`
        + "该分支运行后无法提交结论；请到 Agent 管理补授，或执行 scripts/grant-submit-tools.ts");
    }
  }
  return out;
}

async function agentSummaries(db: Db, ids: string[]) {
  if (ids.length === 0) return [];
  const rows = await db.query<{ id: string; name: string; status: string }>(
    "SELECT id::text, name, status FROM agent WHERE id = ANY($1::bigint[]) ORDER BY lower(name)",
    [ids],
  );
  const byId = new Map(rows.rows.map((row) => [row.id, row]));
  return ids.flatMap((id) => {
    const row = byId.get(id);
    return row ? [row] : [];
  }).map((row) => ({ ...row, version_no: null as number | null, model_key: null as string | null }));
}

/** 读取任务绑定：大盘任务额外带出系统主 Agent，便于任务页显示真实身份。 */
export async function readTaskAgents(db: Db, code: string): Promise<TaskAgentBinding> {
  const spec = findScheduledTask(code);
  if (!spec) throw new ApiError(404, "TASK_NOT_FOUND", `任务 ${code} 不在任务目录里`);
  const row = await db.query<{ config: Record<string, unknown> }>(
    "SELECT config FROM job_definition WHERE code = $1", [code]);
  const raw = row.rows[0]?.config ?? {};
  const ids = Array.isArray(raw.agents) ? (raw.agents as unknown[]).map(String).filter(Boolean) : [];
  const main = await mainAgentStatus(db as pg.Pool);
  const owner = OWNER_RESOLVED_TASKS[code] ?? null;
  return {
    code,
    category: spec.category,
    agent_ids: ids,
    agents: await agentSummaries(db, ids),
    main_agent_id: main.agent?.id ?? null,
    owner_resolved: Boolean(owner),
    owner_rule: owner ? "关注池按来源责任 Agent、自选按标的配置复核 Agent，任务级统一绑定不生效" : null,
    manage_path: owner?.manage_path ?? null,
    warnings: await submitWarnings(db, code, ids),
  };
}

/**
 * 保存任务绑定。
 * - 大盘（category=market）：必须正好一个 Agent，且必须是当前系统主 Agent；
 * - 其他分析任务：至少一个、最多 6 个已启用且已有版本的 Agent；
 * - 数据/运维任务不允许绑定 Agent。
 */
export async function setTaskAgents(
  db: pg.Pool,
  input: { code: string; agent_ids: unknown; base_updated_at: unknown },
): Promise<TaskAgentBinding> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const spec = findScheduledTask(input.code);
  if (!spec) throw new ApiError(404, "TASK_NOT_FOUND", `任务 ${input.code} 不在任务目录里`);
  if (spec.group !== "agent") {
    throw new ApiError(400, "AGENT_BINDING_NOT_APPLICABLE", `「${spec.name}」是数据/运维任务，不绑定 Agent`);
  }
  const ownerResolved = OWNER_RESOLVED_TASKS[input.code];
  if (ownerResolved) {
    throw new ApiError(
      400, "AGENT_BINDING_BY_OWNER",
      `「${ownerResolved.label}」按来源/标的归属解析执行 Agent，不接受任务级统一绑定；请到 ${ownerResolved.manage_path} 维护`,
    );
  }
  if (!Array.isArray(input.agent_ids)) throw new ApiError(400, "BAD_REQUEST", "agent_ids 必须是数组");
  const ids = [...new Set(input.agent_ids.map(String).filter(Boolean))];
  if (typeof input.base_updated_at !== "string") throw new ApiError(400, "BAD_REQUEST", "base_updated_at 必须是时间字符串");

  if (spec.category === "market") {
    if (ids.length !== 1) throw new ApiError(400, "MARKET_SINGLE_AGENT", "大盘任务只能绑定唯一的系统主 Agent");
    const main = await mainAgentStatus(db);
    if (!main.agent) throw new ApiError(409, "MAIN_AGENT_MISSING", "系统还没有指定主 Agent，先在 Agent 管理里设定");
    if (ids[0] !== main.agent.id) {
      throw new ApiError(400, "MARKET_AGENT_MUST_BE_MAIN", `大盘任务只能绑定系统主 Agent（当前是「${main.agent.name}」）`);
    }
  } else {
    if (ids.length === 0) throw new ApiError(400, "BAD_REQUEST", "至少选择一个 Agent");
    if (ids.length > 6) throw new ApiError(400, "BAD_REQUEST", "单个任务最多绑定 6 个 Agent");
    for (const id of ids) {
      const agent = await resolveAgentVersion(db, id).catch(() => null);
      if (!agent) throw new ApiError(400, "AGENT_UNAVAILABLE", `Agent ${id} 不可用（停用或没有版本）`);
    }
  }

  return inServiceTransaction(db, async (client) => {
    const current = await client.query<{ config: Record<string, unknown>; updated_at: string }>(
      "SELECT config, to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"') AS updated_at FROM job_definition WHERE code = $1",
      [input.code],
    );
    const row = current.rows[0];
    if (!row) throw new ApiError(404, "TASK_NOT_FOUND", `任务 ${input.code} 还没有登记定义`);
    const requestedBase = String(input.base_updated_at);
    const base = sameTimestampVersion(row.updated_at, requestedBase) ? row.updated_at : requestedBase;
    const nextConfig = { ...(row.config ?? {}), agents: ids };
    const updated = await client.query(
      `UPDATE job_definition SET config = $2::jsonb, updated_at = now()
        WHERE code = $1 AND ($3::timestamptz IS NULL OR updated_at = $3::timestamptz)`,
      [input.code, JSON.stringify(nextConfig), base],
    );
    if (updated.rowCount === 0) throw new ApiError(409, "CONFLICT", "任务定义已被其他会话更新，请刷新后重试");
    return readTaskAgents(client as unknown as Db, input.code);
  });
}

/**
 * 运行开始时冻结绑定：返回本次要执行的 Agent 版本清单。
 * 冻结结果写进本次 job_run，后续改配置不会改变已排队/已运行分支。
 */
export async function resolveRunAgents(
  db: Db,
  code: string,
): Promise<Array<{
  agent_id: string;
  version_id: string;
  version_no: number;
  model_id: string | null;
  tools: string[];
}>> {
  const binding = await readTaskAgents(db, code);
  const resolved = [];
  for (const id of binding.agent_ids) {
    const agent = await resolveAgentVersion(db as pg.Pool, id);
    resolved.push({
      agent_id: id,
      version_id: agent.agent_version_id,
      version_no: agent.version_no,
      model_id: agent.model_id ?? null,
      tools: agent.tools ?? [],
    });
  }
  return resolved;
}
