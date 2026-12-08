import { ApiError, apiErrors } from "../http/router.js";
import { summarizeFactsPackForRead } from "../modules/workbench/market-facts-pack.js";
import {
  findJobByCode,
  findJobRunById,
  findJobOutputById,
  listLegacyJobDefinitions,
  listScheduledTasks,
  listAllJobRuns,
  listJobRuns,
  listJobOutputs,
  listRunOutputs,
  queueManualJob,
  updateJobDefinition,
} from "./repo.js";
import { drainRequested, wakeScheduler } from "./service.js";
import { effectiveTaskPromptRevision, taskWorkflow } from "../modules/agents/task-prompt-service.js";
import { listAgents } from "../modules/agents/service.js";
import { taskDataInstruction } from "../modules/workbench/task-prompt.js";
import { STAGE_TOOLS } from "./run-snapshot.js";
import {
  ensureScheduledTasks, findScheduledTask, RETIRED_TASK_SCOPES, retireLegacyTasks, type RetiredTaskScope,
} from "./task-catalog.js";
import { cronOccurrences, isCalendarDate, SCHEDULER_TIMEZONE } from "./time.js";
import { OWNER_RESOLVED_TASKS, readTaskAgents, setTaskAgents } from "./task-agents.js";
import type { Db } from "./types.js";

interface Ctx {
  pool: Db & Parameters<typeof wakeScheduler>[0];
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

function bodyObject(body: unknown): Record<string, unknown> {
  if (!body || typeof body !== "object" || Array.isArray(body)) {
    throw apiErrors.badRequest("请求体必须是 JSON 对象");
  }
  return body as Record<string, unknown>;
}

function assertOnly(body: Record<string, unknown>, allowed: readonly string[]): void {
  const unknown = Object.keys(body).filter((key) => !allowed.includes(key));
  if (unknown.length > 0) throw apiErrors.badRequest(`包含未知字段：${unknown.join(", ")}`);
}

function parseLimit(query: URLSearchParams): number {
  const raw = query.get("limit");
  const limit = raw ? Number(raw) : 50;
  if (!Number.isInteger(limit) || limit <= 0 || limit > 500) {
    throw apiErrors.badRequest(`limit 非法：${raw}`);
  }
  return limit;
}


/** 取未来若干次触发的「北京时间时刻」，用于校验业务窗口。 */
export function upcomingTimes(cron: string, count: number, from = new Date()): string[] {
  const through = new Date(from.getTime() + 40 * 86_400_000);
  return cronOccurrences(cron, from, through, 400)
    .slice(0, count)
    .map((item) => item.toLocaleTimeString("en-GB", { timeZone: SCHEDULER_TIMEZONE, hour12: false }).slice(0, 5));
}

/**
 * 业务窗口校验：盘前任务有硬截止（如 09:30），未来触发时刻越过截止就拒绝，
 * 不写一个“到点也只会被记错过窗口”的排程。多次混合时把越界的时刻全部列出来。
 */
function assertBusinessWindow(code: string, cron: string | undefined, tradingDayOnly: boolean | undefined): void {
  const spec = findScheduledTask(code);
  if (!spec) return;
  if (spec.trading_day_only && tradingDayOnly === false) {
    throw apiErrors.badRequest(
      `「${spec.name}」按业务日历固定开市日执行，不能改为休市日也跑；需要调整的是执行时点，不是业务日历`,
    );
  }
  if (!spec.deadline || !cron) return;
  const times = upcomingTimes(cron, 30);
  const late = [...new Set(times.filter((time) => time >= spec.deadline!))];
  if (late.length > 0) {
    throw apiErrors.badRequest(
      `执行时点越过「${spec.name}」的硬截止 ${spec.deadline}：${late.join("、")} 触发只会被记成错过窗口；请改到 ${spec.deadline} 之前`,
    );
  }
}

export const jobRoutes = {
  /** 任务清单：只含目录登记的日常调度任务；旧系统定义走 /api/jobs/legacy。 */
  async list({ pool }: Ctx) {
    return { data: await listScheduledTasks(pool as never) };
  },

  /** 旧系统历史任务（只读归档，新调度不领取）。 */
  async legacy({ pool }: Ctx) {
    return { data: await listLegacyJobDefinitions(pool as never) };
  },

  /**
   * 清理旧任务定义：默认只处理确认退役一类（retired）。
   * 被新任务接管的 replaced 一类要显式传 scope=replaced，且生产执行前必须已有可校验备份。
   */
  async retire({ pool, body }: Ctx) {
    const value = bodyObject(body ?? {});
    assertOnly(value, ["scope"]);
    const scope = (value.scope ?? "retired") as RetiredTaskScope;
    if (!(scope in RETIRED_TASK_SCOPES)) {
      throw apiErrors.badRequest(`scope 只能是 ${Object.keys(RETIRED_TASK_SCOPES).join(" / ")}`);
    }
    return { data: await retireLegacyTasks(pool as never, scope) };
  },

  /** 幂等登记目录任务定义：只补缺失行，不改已有 cron 与启停。 */
  async register({ pool }: Ctx) {
    return { status: 201, data: await ensureScheduledTasks(pool as never) };
  },

  /** 页面治理入口：只允许启用或暂停，不允许借此修改任务定义。 */
  async control({ pool, params, body }: Ctx) {
    const value = bodyObject(body);
    assertOnly(value, ["enabled", "base_updated_at"]);
    if (typeof value.enabled !== "boolean") throw apiErrors.badRequest("enabled 必须是布尔值");
    if (typeof value.base_updated_at !== "string") throw apiErrors.badRequest("base_updated_at 必须是时间字符串");
    return { data: await updateJobDefinition(pool, params.code!, value) };
  },

  async trigger({ pool, params, body }: Ctx) {
    const value = bodyObject(body);
    assertOnly(value, ["target_date", "simulation", "rerun", "source_run_id"]);
    if (value.target_date !== undefined && typeof value.target_date !== "string") {
      throw apiErrors.badRequest("target_date 必须是 YYYY-MM-DD");
    }
    if (value.simulation !== undefined && typeof value.simulation !== "boolean") {
      throw apiErrors.badRequest("simulation 必须是布尔值");
    }
    if (value.rerun !== undefined && typeof value.rerun !== "boolean") {
      throw apiErrors.badRequest("rerun 必须是布尔值");
    }
    if (value.source_run_id !== undefined && typeof value.source_run_id !== "string") {
      throw apiErrors.badRequest("原运行编号必须是字符串");
    }
    if (drainRequested(findScheduledTask(params.code!)?.job_type === "analysis" ? "agent" : "data")) {
      throw new ApiError(409, "DRAINING", "调度正在排空，请稍后提交运行");
    }
    const run = await queueManualJob(pool, params.code!, value.target_date as string | undefined, new Date(), {
      ...(value.simulation === true ? { simulation: true } : {}),
      ...(value.rerun === true ? { rerun: true } : {}),
      ...(typeof value.source_run_id === "string" ? { sourceRunId: value.source_run_id } : {}),
    });
    wakeScheduler(pool);
    return { status: 202, data: run };
  },

  /**
   * 配置排程：只允许改执行时点、是否仅开市日、启停三项，必须带 base_updated_at 做并发控制。
   * Agent 绑定与范围在各自 PRD 定稿后单独开口，不在这里顺手放宽。
   */
  async schedule({ pool, params, body }: Ctx) {
    const value = bodyObject(body);
    assertOnly(value, ["cron", "trading_day_only", "enabled", "base_updated_at"]);
    if (typeof value.base_updated_at !== "string") throw apiErrors.badRequest("base_updated_at 必须是时间字符串");
    if (value.cron !== undefined && typeof value.cron !== "string") throw apiErrors.badRequest("cron 必须是字符串");
    if (value.enabled !== undefined && typeof value.enabled !== "boolean") throw apiErrors.badRequest("enabled 必须是布尔值");
    if (value.trading_day_only !== undefined && typeof value.trading_day_only !== "boolean") {
      throw apiErrors.badRequest("trading_day_only 必须是布尔值");
    }
    if (value.cron === undefined && value.enabled === undefined && value.trading_day_only === undefined) {
      throw apiErrors.badRequest("至少提供 cron、enabled 或 trading_day_only 之一");
    }
    await assertBusinessWindow(params.code!, value.cron as string | undefined, value.trading_day_only as boolean | undefined);
    const updated = await updateJobDefinition(pool as never, params.code!, value);
    return { data: updated };
  },

  /** 读取任务绑定的 Agent（大盘带出系统主 Agent 身份）。 */
  async agents({ pool, params }: Ctx) {
    return { data: await readTaskAgents(pool as never, params.code!) };
  },

  /** 保存任务绑定：大盘只能绑主 Agent，其他分析任务 1..6 个已启用 Agent。 */
  async setAgents({ pool, params, body }: Ctx) {
    const value = bodyObject(body);
    assertOnly(value, ["agent_ids", "base_updated_at"]);
    return { data: await setTaskAgents(pool as never, {
      code: params.code!, agent_ids: value.agent_ids, base_updated_at: value.base_updated_at,
    }) };
  },

  async runs({ pool, params, query }: Ctx) {
    const targetDate = query.get("date") ?? undefined;
    if (targetDate !== undefined && !isCalendarDate(targetDate)) throw apiErrors.badRequest("目标日无效");
    const job = await findJobByCode(pool, params.code!);
    if (!job) throw apiErrors.notFound(`未知作业 code：${params.code}`);
    return { data: await listJobRuns(pool, job.id, parseLimit(query), targetDate) };
  },

  async allRuns({ pool, query }: Ctx) {
    const beforeId = query.get("before_id");
    if (beforeId !== null && (!/^[1-9]\d{0,18}$/u.test(beforeId) || BigInt(beforeId) > 9223372036854775807n)) {
      throw apiErrors.badRequest("分页的运行编号无效");
    }
    return { data: await listAllJobRuns(pool, parseLimit(query), beforeId) };
  },

  async prompt({ pool, params, query }: Ctx) {
    const job = await findJobByCode(pool, params.code!);
    if (!job) throw apiErrors.notFound("任务定义不存在");
    const prompt = job.prompt_id ? await taskWorkflow(pool, job.code) : null;
    const base = prompt ? { revision_id: prompt.revision_id, revision_no: prompt.revision_no, content: prompt.content } : null;
    if (query.get("detail") !== "1") return { data: base };
    const spec = findScheduledTask(job.code);
    const instruction = taskDataInstruction(job.code);
    const owner = OWNER_RESOLVED_TASKS[job.code];
    const boundIds = Array.isArray(job.config?.agents) ? job.config.agents.map(String) : [];
    // 按正常执行入口的身份规则确定候选。按来源或标的归属的任务显示可供选择的身份，具体归属以实际运行记录为准。
    const eligible = spec?.group === "agent" ? (await listAgents(pool)).filter((agent) => {
      if (spec.category === "market") return boundIds.includes(agent.id) || agent.is_main;
      return owner ? agent.status === "enabled" : boundIds.includes(agent.id);
    }) : [];
    const agents = await Promise.all(eligible.map(async (agent) => {
      const override = await effectiveTaskPromptRevision(pool, { agentId: agent.id, taskCode: job.code });
      const effective = override ?? prompt;
      const stage = job.code === "market_news_preopen" ? "news" : spec?.category === "market" ? "market" : "sector";
      const tools = (agent.current?.tools ?? []).filter((tool) => owner
        ? !tool.startsWith("submit_")
        : STAGE_TOOLS[stage].includes(tool) && (job.code !== "market_postclose_review" || !tool.startsWith("submit_")));
      return { id: agent.id, name: agent.name, status: agent.status, version_no: agent.current?.version_no ?? null,
        role_prompt: agent.current?.prompt_content ?? null,
        workflow: effective ? { source: override ? "agent" : "inherit", revision_id: effective.revision_id,
          revision_no: effective.revision_no, content: effective.content } : null,
        tools,
      };
    }));
    return { data: { base, instruction, agents, owner_rule: owner ? `${owner.label}按业务归属执行，以下为当前可用身份` : null } };
  },

  async outputs({ pool, params, query }: Ctx) {
    const job = await findJobByCode(pool, params.code!);
    if (!job) throw apiErrors.notFound(`未知作业 code：${params.code}`);
    return { data: await listJobOutputs(pool, job.id, parseLimit(query)) };
  },

  async runDetail({ pool, params }: Ctx) {
    const run = await findJobRunById(pool, params.id!);
    if (!run) throw apiErrors.notFound(`作业运行不存在：${params.id}`);
    // 事实包只在运行内回查，详情接口只给摘要，不把整包重复透出
    return {
      data: {
        ...run, artifacts: summarizeFactsPackForRead(run.artifacts),
        outputs: await listRunOutputs(pool, run.id),
      },
    };
  },

  /**
   * 运行详情时间线：过程事件分页 + Token/工具计量汇总。
   * 失败运行也有事件，排障不必再靠猜；计量缺数字时返回 null，不返回 0。
   */
  async runTimeline({ pool, params, query }: Ctx) {
    const run = await findJobRunById(pool, params.id!);
    if (!run) throw apiErrors.notFound(`作业运行不存在：${params.id}`);
    const { parseTimelineQuery, readRunTimeline, readRunTimelineOptions, readRunMetrics } =
      await import("../modules/workbench/agent-timeline.js");
    const parsed = parseTimelineQuery(query);
    const timeline = await readRunTimeline(pool, {
      runId: run.id,
      cursor: parsed.cursor,
      limit: parsed.limit,
      branchId: parsed.branchId,
      attempt: parsed.attempt,
    });
    return {
      data: {
        run_id: run.id,
        job_code: run.job?.code ?? null,
        status: run.status,
        attempt_count: run.attempt_count,
        target_date: run.target_date,
        dispatch_scope: (run as { dispatch_scope?: string | null }).dispatch_scope ?? null,
        dispatch_no: (run as { dispatch_no?: number | string | null }).dispatch_no ?? null,
        events: timeline.events,
        next_cursor: timeline.next_cursor,
        options: await readRunTimelineOptions(pool, { runId: run.id }),
        metrics: await readRunMetrics(pool, { runId: run.id }),
      },
    };
  },

  async outputDetail({ pool, params }: Ctx) {
    const output = await findJobOutputById(pool, params.id!);
    if (!output) throw apiErrors.notFound(`任务结果不存在：${params.id}`);
    return { data: output };
  },
};
