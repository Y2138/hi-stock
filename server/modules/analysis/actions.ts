// 后置动作意图的消费：提交成功后由本次执行者投递，进程死了由调度器在启动/周期 tick 接续。
// 判活只看运行锁，不看 started_at 或投递时刻：还持有运行锁的投递仍算活跃，不许被判死。
// 领取是幂等的唯一入口（pending→delivering），两个消费者不会重复投递同一条意图。
import type pg from "pg";
import { tryLockAnalysisRun } from "./run-lock.js";
import { domainOfJobCode, resolveAnalysisHandler } from "./registry.js";
import type { AnalysisDomain, AnalysisTaskHandler, PipelineRunContext } from "./types.js";

export interface ClaimedAction {
  id: string;
  runId: string;
  kind: string;
  dedupKey: string;
  payload: Record<string, unknown>;
  attempts: number;
}

/** 原子领取本运行下一条待投递意图；没有就返回 null。 */
export async function claimNextAction(pool: pg.Pool, runId: string): Promise<ClaimedAction | null> {
  const { rows } = await pool.query<{
    id: string; action_kind: string; dedup_key: string; payload_json: Record<string, unknown>; attempts: string;
  }>(
    `UPDATE analysis_action_intent SET status = 'delivering', attempts = attempts + 1, claimed_at = now()
      WHERE id = (SELECT id FROM analysis_action_intent
                   WHERE run_id = $1::bigint AND status = 'pending'
                   ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
      RETURNING id::text, action_kind, dedup_key, payload_json, attempts::text AS attempts`,
    [runId],
  );
  const row = rows[0];
  if (!row) return null;
  return {
    id: row.id, runId, kind: row.action_kind, dedupKey: row.dedup_key,
    payload: row.payload_json, attempts: Number(row.attempts),
  };
}

/**
 * 投递本运行所有待投递意图。失败只记 failed，不抛给调用方，
 * 也不能反向改写已发布的结论与终态。
 */
export async function deliverRunActions(
  pool: pg.Pool,
  handler: AnalysisTaskHandler,
  ctx: PipelineRunContext,
  onError?: (intent: ClaimedAction, error: Error) => Promise<void> | void,
): Promise<{ delivered: number; failed: number; unknown: number }> {
  let delivered = 0;
  let failed = 0;
  let unknown = 0;
  // ponytail: 单次最多消费 200 条，防止异常数据把循环拖成死循环；超出留给下个 tick。
  for (let round = 0; round < 200; round += 1) {
    const intent = await claimNextAction(pool, ctx.runId);
    if (!intent) break;
    if (!handler.deliverAction) {
      // 域还没接投递：登记待核，交给后续单元，绝不假装已送达
      await pool.query(
        `UPDATE analysis_action_intent SET status = 'unknown', last_error = $2
          WHERE id = $1::bigint AND status = 'delivering'`,
        [intent.id, "该域尚未接入动作投递实现"],
      );
      unknown += 1;
      continue;
    }
    try {
      await handler.deliverAction(
        { id: Number(intent.id), runId: ctx.runId, kind: intent.kind, dedupKey: intent.dedupKey,
          payload: intent.payload, status: "delivering", attempts: intent.attempts },
        ctx,
      );
      await pool.query(
        `UPDATE analysis_action_intent SET status = 'delivered', delivered_at = now(), last_error = ''
          WHERE id = $1::bigint AND status = 'delivering'`, [intent.id]);
      delivered += 1;
    } catch (error) {
      await pool.query(
        `UPDATE analysis_action_intent SET status = 'failed', last_error = $2
          WHERE id = $1::bigint AND status = 'delivering'`,
        [intent.id, String((error as Error).message).slice(0, 500)],
      );
      failed += 1;
      if (onError) await onError(intent, error as Error);
    }
  }
  return { delivered, failed, unknown };
}

interface PendingRunRow {
  run_id: string;
  job_code: string;
  target_date: string;
  session_phase: string;
  analysis_at: string;
  attempt_count: number;
  scope_key: string;
  side_effect_policy: "none" | "full";
  pipeline_protocol: string | null;
  formal: boolean;
}

/** 用运行行拼一份最小上下文：投递只需要运行身份与参数，不再重新组装分析。 */
function contextOfRun(row: PendingRunRow, now: () => Date): { ctx: PipelineRunContext; domain: AnalysisDomain } | null {
  const domain = domainOfJobCode(row.job_code);
  if (!domain) return null;
  return {
    domain,
    ctx: {
      runId: row.run_id, domain, tradeDate: row.target_date, forDate: row.target_date,
      sessionPhase: (row.session_phase as PipelineRunContext["sessionPhase"]) ?? "postclose",
      analysisAt: new Date(row.analysis_at), attempt: Number(row.attempt_count),
      scopeKey: row.scope_key, sideEffectPolicy: row.side_effect_policy,
      protocol: row.pipeline_protocol ?? null, formal: row.formal === true,
      forceRefresh: false, cacheExpiresAt: null, now,
    },
  };
}

/**
 * 独立可恢复的消费路径：调度器启动与每轮 tick 调用。
 * 只处理已经发布完成、还留着 pending（或死在 delivering）的运行，
 * 不重跑模型、不重新发布；仍活跃的投递（运行锁被持有）一律跳过。
 */
export async function drainPendingActions(
  pool: pg.Pool,
  options: {
    inScope?: (jobType: string) => boolean;
    tryLock?: (runId: string) => Promise<{ release(): Promise<void> } | null>;
    now?: () => Date;
  } = {},
): Promise<{ runs: number; delivered: number; failed: number; unknown: number; skippedLive: number }> {
  const tryLock = options.tryLock ?? ((runId: string) => tryLockAnalysisRun(pool, runId));
  const now = options.now ?? (() => new Date());
  const { rows } = await pool.query<(PendingRunRow & { job_type: string })>(
    `SELECT r.id::text AS run_id, d.code AS job_code, d.job_type,
            r.target_date::text, r.session_phase, r.analysis_at::text,
            r.attempt_count, r.scope_key, r.side_effect_policy, r.pipeline_protocol, r.formal
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.status IN ('success', 'partial')
        AND EXISTS (SELECT 1 FROM analysis_action_intent a
                     WHERE a.run_id = r.id AND a.status IN ('pending', 'delivering'))
      ORDER BY r.id`,
  );
  let runs = 0;
  let delivered = 0;
  let failed = 0;
  let unknown = 0;
  let skippedLive = 0;
  for (const row of rows) {
    if (options.inScope && !options.inScope(row.job_type)) continue;
    const prepared = contextOfRun(row, now);
    if (!prepared) continue;
    const handler = resolveAnalysisHandler(pool, prepared.domain, row.pipeline_protocol ?? undefined);
    if (!handler) continue;
    const lock = await tryLock(row.run_id);
    if (!lock) {
      skippedLive += 1;
      continue;
    }
    try {
      // 我们拿到了运行锁：这条运行原先的投递者已经不在，停在 delivering 的只能标待核
      const reclaimed = await pool.query<{ n: number }>(
        `WITH stale AS (
           UPDATE analysis_action_intent SET status = 'unknown',
                  last_error = '投递中断，送达未知，需人工核对'
            WHERE run_id = $1::bigint AND status = 'delivering'
            RETURNING id)
         SELECT count(*)::int AS n FROM stale`, [row.run_id]);
      unknown += reclaimed.rows[0]?.n ?? 0;
      const result = await deliverRunActions(pool, handler, prepared.ctx);
      delivered += result.delivered;
      failed += result.failed;
      unknown += result.unknown;
      runs += 1;
    } finally {
      await lock.release();
    }
  }
  return { runs, delivered, failed, unknown, skippedLive };
}
