import {
  type DatasourceJobConfig,
  type DatasourcePipeline,
  type JobType,
  type ValidatedJobConfig,
} from "./types.js";
import { SCHEDULED_TASK_CODES } from "./task-catalog.js";

/**
 * 盘前硬截止任务（P0）：开盘前必须产出，队列里优先领取。
 * 只有这两支是"有盘前截止"的分析任务；盘后计划/手工按 P2 走。
 */
export const PREMARKET_DEADLINE_JOB_CODES: readonly string[] = [
  "market_news_preopen",
  "market_preopen_adjust",
];

/**
 * 工作台任务白名单：只有这里登记的任务才会被调度器选中。
 * 阶段 0 结论是「现有 job_* 约束不满足正式产物写入」，因此首期不启用任何调度任务，
 * 旧策略、选股、持仓、通知、回测和 Agent 任务即使仍在 job_definition 中启用也不会运行。
 * 阶段 1 登记新任务时在此显式追加同名 code（计划：market_catalog_sync / market_daily_update /
 * market_board_membership_sync / market_structure_sync / market_futures_daily_sync /
 * market_indicator_refresh），并在 job_definition 写入对应定义。
 */
export const WORKBENCH_JOB_CODES: ReadonlySet<string> = SCHEDULED_TASK_CODES;

/**
 * 运行期允许追加任务 code：WORKBENCH_JOB_CODES=market_daily_update,...，
 * 只用于已经登记并被验收过的新工作台任务；默认空集，旧任务即使 enabled 也不会被领取。
 */
export function workbenchJobCodes(): ReadonlySet<string> {
  const extra = (process.env.WORKBENCH_JOB_CODES ?? "")
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);
  if (extra.length === 0) return WORKBENCH_JOB_CODES;
  return new Set<string>([...WORKBENCH_JOB_CODES, ...extra]);
}

export function isWorkbenchJob(code: string): boolean {
  return workbenchJobCodes().has(code);
}

function objectOf(value: unknown, field = "config"): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error(`${field} 必须是 JSON 对象`);
  }
  return value as Record<string, unknown>;
}

function noUnknownKeys(value: Record<string, unknown>, allowed: readonly string[]): void {
  const unknown = Object.keys(value).filter((key) => !allowed.includes(key));
  if (unknown.length > 0) throw new Error(`config 包含未知字段：${unknown.join(", ")}`);
}

export const DATASOURCE_PIPELINES = new Set<DatasourcePipeline>([
  "futures_daily_sync",
  "daily_market_update",
  "market_catalog_sync",
  "board_membership_sync",
  "daily_market_structure",
  "full_market_indicator_refresh",
  "commodity_copper_sync",
  "commodity_copper_inventory_sync",
  "commodity_copper_macro_sync",
]);

export function assertJobType(value: unknown): JobType {
  if (value !== "datasource" && value !== "analysis" && value !== "agent_flow" && value !== "worker") {
    throw new Error("job_type 必须是 datasource/analysis/agent_flow/worker");
  }
  return value;
}

/** config 在 API 写入和 Runner 执行前各校验一次，不信任数据库中的历史 JSON。 */
export function validateJobConfig(jobType: JobType, input: unknown): ValidatedJobConfig {
  const config = objectOf(input);
  if (jobType === "datasource") {
    noUnknownKeys(config, ["pipeline", "export_volume"]);
    if (!DATASOURCE_PIPELINES.has(config.pipeline as DatasourcePipeline)) {
      throw new Error("datasource config.pipeline 不在允许列表中");
    }
    if (config.export_volume !== undefined && typeof config.export_volume !== "boolean") {
      throw new Error("datasource config.export_volume 必须是布尔值");
    }
    return {
      pipeline: config.pipeline as DatasourcePipeline,
      export_volume: config.export_volume ?? config.pipeline === "daily_market_update",
    } satisfies DatasourceJobConfig;
  }
  if (jobType === "analysis" || jobType === "worker") {
    // 工作台分析/运维任务允许空配置；后续 Agent 绑定、数据范围等字段
    // 按各自 PRD 定稿后加进白名单，不在这里顺手放宽。
    noUnknownKeys(config, ["retired", "agents"]);
    if (config.agents !== undefined) {
      if (!Array.isArray(config.agents) || config.agents.some((item) => typeof item !== "string")) {
        throw new Error("analysis config.agents 必须是 Agent id 字符串数组");
      }
    }
    return {} as ValidatedJobConfig;
  }
  // 旧 agent_flow 入口不在工作台运行范围：命中即显式拒绝，不做静默降级。
  throw new Error(`job_type ${jobType} 不在工作台运行范围（仅 datasource/analysis/worker）`);
}
