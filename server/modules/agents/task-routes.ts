// 04 · Agent 任务配置/执行/只重试失败分支（settings 写守卫；执行走 collect 能力）。
import type pg from "pg";
import { apiErrors } from "../../http/router.js";
import {
  createAgentTask,
  getAgentTaskRun,
  listAgentTasks,
  retryFailedBranches,
  runAgentTask,
  type AgentTaskExecutor,
} from "./task-service.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  body: unknown;
  deps?: { executor?: AgentTaskExecutor };
}

export const agentTaskRoutes = {
  async list({ pool }: Ctx) {
    return { data: await listAgentTasks(pool) };
  },

  async create({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.name !== "string") throw apiErrors.badRequest("name 必须提供");
    if (!Array.isArray(value.agents) || value.agents.length === 0) throw apiErrors.badRequest("agents 至少一个");
    return {
      status: 201,
      data: await createAgentTask(pool, {
        name: value.name,
        agents: value.agents.map(String),
        cron: typeof value.cron === "string" ? value.cron : undefined,
        enabled: value.enabled !== false,
      }),
    };
  },

  async run({ pool, params, body }: Ctx) {
    const id = params.id ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.date !== "string") throw apiErrors.badRequest("date 必须提供");
    return {
      status: 201,
      data: await runAgentTask(pool, {
        task_id: id,
        date: value.date,
        force: value.force === true,
      }),
    };
  },

  async runDetail({ pool, params }: Ctx) {
    const runId = params.runId ?? "";
    if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
    return { data: await getAgentTaskRun(pool, runId) };
  },

  async retry({ pool, params }: Ctx) {
    const runId = params.runId ?? "";
    if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
    return { data: await retryFailedBranches(pool, { run_id: runId }) };
  },
};
