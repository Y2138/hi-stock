// 正式计划放行：定时计划先落 planned，同任务同范围没有活动运行时才提升为 queued。
// 计划行本身保留原发生键（job_id + scheduled_for），错过一次 tick 或进程重启都不会丢，
// 下一个 tick／恢复扫描会再试；被手工运行占用期间只等待，不并行、不替代正式版。
import type pg from "pg";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";
import type { Db } from "../../scheduler/types.js";

export const PLANNED_STATUS = "planned";
const ACTIVE_STATUSES = ["queued", "acquiring", "running", "committing"];

/** 同一 (任务, 范围) 的受理与放行共用这把事务级锁：检查与写入之间不被另一条路径插队。 */
export async function lockAnalysisScope(
  db: TransactionDb,
  jobId: string,
  scopeKey: string,
): Promise<void> {
  await db.query(
    "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
    [`analysis_scope:${jobId}:${scopeKey}`],
  );
}

/** 同任务同范围是否已有活动运行（不含这条计划自己）。 */
export async function hasActiveRunAtScope(
  db: Db,
  input: { jobId: string; scopeKey: string; excludeRunId?: string },
): Promise<boolean> {
  const { rows } = await db.query<{ id: string }>(
    `SELECT id::text FROM job_run
      WHERE job_id = $1::bigint AND scope_key = $2 AND status = ANY($3::text[])
        AND ($4::text IS NULL OR id <> $4::bigint)
      LIMIT 1`,
    [input.jobId, input.scopeKey, ACTIVE_STATUSES, input.excludeRunId ?? null],
  );
  return rows.length > 0;
}

/**
 * 尝试把某条计划提升为可领取运行。
 * 返回 true 表示本次已放行；false 表示还在等（有活动运行）或已被别人处理。
 * 与手工受理并发时靠范围锁串行，极端情况下的唯一键冲突按"下次再试"处理，不丢计划。
 */
export async function promotePlannedRun(pool: pg.Pool, runId: string): Promise<boolean> {
  try {
    return await inServiceTransaction(pool, async (client) => {
      const plan = await client.query<{ job_id: string; scope_key: string; status: string }>(
        "SELECT job_id::text, scope_key, status FROM job_run WHERE id = $1::bigint", [runId]);
      const row = plan.rows[0];
      if (!row || row.status !== PLANNED_STATUS) return false;
      await lockAnalysisScope(client, row.job_id, row.scope_key);
      if (await hasActiveRunAtScope(client, { jobId: row.job_id, scopeKey: row.scope_key, excludeRunId: runId })) {
        return false;
      }
      const { rowCount } = await client.query(
        `UPDATE job_run SET status = 'queued', next_retry_at = NULL
          WHERE id = $1::bigint AND status = $2`,
        [runId, PLANNED_STATUS],
      );
      return (rowCount ?? 0) > 0;
    });
  } catch (error) {
    // 23505：与刚受理的手工运行撞在唯一键上，计划保持 planned，下次再放行
    if ((error as { code?: string }).code === "23505") return false;
    throw error;
  }
}

/** 扫描本实例该放行的计划：按计划时刻先后，每条独立判断，其他范围不受影响。 */
export async function promotePlannedRuns(
  pool: pg.Pool,
  options: { inScope?: (jobType: string) => boolean } = {},
): Promise<number> {
  const { rows } = await pool.query<{ id: string; job_type: string }>(
    `SELECT r.id::text, d.job_type
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.status = $1
      ORDER BY r.scheduled_for NULLS LAST, r.id`,
    [PLANNED_STATUS],
  );
  let promoted = 0;
  for (const row of rows) {
    if (options.inScope && !options.inScope(row.job_type)) continue;
    if (await promotePlannedRun(pool, row.id)) promoted += 1;
  }
  return promoted;
}
