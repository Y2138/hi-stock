// 工作台任务注册表：任务 code、类型与 job_definition 注册的唯一来源。
// 从退役的正式预案服务中抽出，保留被大盘预期、关注、研究与记忆清理共用的部分。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { POOL_REVIEW_TASK_CODE, SECTOR_TASK_CODE, WATCH_TASK_CODE } from "./task-codes.js";

export const PLAN_NAMESPACE = "workbench";

/** 新任务类型独立命名，旧调度白名单不包含它们。 */
export const WORKBENCH_TASK_CODES = {
  // 关注档案：对象版本链落在 job_run.artifacts，独立 code。
  attention: "workbench_attention",
  // 研究产物：独立 code 与 schema。
  research: "workbench_research",
  // 采集/指标/价值候选是 datasource。
  collect: "workbench_collect_daily",
  indicators: "workbench_indicators_refresh",
  // 价值候选数据：只同步成分、行情、财报、估值与公司行动。
  valueCandidate: "data_value_candidate",
  // 私有备份：worker 类型，按备份开关与 backup 权限执行。
  opsBackup: "ops_private_backup",
  // 03 记忆清理建议：只生成建议、不自动归档；默认不启用，需显式开启调度才跑。
  memoryCleanup: "workbench_memory_cleanup",
  // 06 板块分析：多 Agent 独立分支，人工触发为主。
  sectorAnalysis: SECTOR_TASK_CODE,
  // 07 关注池每日复核：只结算复核归属，默认不启用。
  poolReview: POOL_REVIEW_TASK_CODE,
  // 08 自选研究：业务运行（手动与定时共用）。
  watchResearch: WATCH_TASK_CODE,
  // 08 自选研究每日复核：调度器领取的入口，与业务运行分开，避免误领。
  watchDaily: "workbench_watch_daily",
} as const;

/** 单次任务 code 的任务类型：不能被统一按 analysis 注册。 */
export const WORKBENCH_TASK_TYPES: Record<string, "analysis" | "datasource" | "worker"> = {
  [WORKBENCH_TASK_CODES.collect]: "datasource",
  [WORKBENCH_TASK_CODES.indicators]: "datasource",
  [WORKBENCH_TASK_CODES.valueCandidate]: "datasource",
  [WORKBENCH_TASK_CODES.opsBackup]: "worker",
};

/**
 * 注册工作台任务定义：只由写入口在守卫通过后调用，读命令不会写 job_definition。
 * 事务内按 code 核对既有行的 job_type，避免同名任务被别的类型占用后被静默复用。
 */
export async function ensureWorkbenchTasks(
  db: pg.Pool,
): Promise<Record<string, string>> {
  await assertWorkbenchWriteAllowed(db, "plan");
  return inServiceTransaction(db, async (client) => {
    const ids: Record<string, string> = {};
    for (const [name, code] of Object.entries(WORKBENCH_TASK_CODES)) {
      const jobType = WORKBENCH_TASK_TYPES[code] ?? "analysis";
      await client.query(
        `INSERT INTO job_definition (code, name, cron, job_type, config, enabled, trading_day_only)
         VALUES ($1, $2, '0 18 * * *', $3, '{}'::jsonb, false, true)
         ON CONFLICT (code) DO NOTHING`,
        [code, `工作台${name}`, jobType],
      );
      const existing = await client.query<{ id: string; job_type: string }>(
        "SELECT id::text, job_type FROM job_definition WHERE code = $1",
        [code],
      );
      const row = existing.rows[0];
      if (!row) {
        throw new ApiError(409, "TASK_NOT_REGISTERED", `工作台任务 ${code} 注册失败`);
      }
      const expectedType = WORKBENCH_TASK_TYPES[code] ?? "analysis";
      if (row.job_type !== expectedType) {
        throw new ApiError(
          409,
          "TASK_CODE_CONFLICT",
          `任务 code ${code} 应为 ${expectedType}，当前被 ${row.job_type} 类型占用，拒绝复用`,
        );
      }
      ids[code] = row.id;
    }
    return ids;
  });
}
