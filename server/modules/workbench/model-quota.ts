// 模型调用总配额：跨进程共享的一组数据库槽位，包住「单次模型请求」这一真实边界。
// 任务执行槽只管任务获准执行，不能证明模型不被同批分支占满，所以额度另设。
// 故障释放靠租约到期：进程崩溃遗留的持有行会在 expires_at 之后被下一个请求抢占。
import type pg from "pg";
import { ApiError } from "../../http/router.js";

/** 租约上限：必须大于单次模型调用时限（默认 120s），崩溃后最多这么久自动释放。 */
export const MODEL_SLOT_LEASE_MS = 10 * 60_000;
/** 默认排队上限：超过就作为分支局部失败返回，不无限占住任务。 */
export const MODEL_QUOTA_WAIT_MS = 15_000;
const POLL_MS = 200;

export interface ModelQuotaLease {
  /** 拿到的槽位号；null 表示本次库未配置配额（表空），按无配额放行。 */
  slot: number | null;
  release: () => Promise<void>;
}

type QuotaDb = Pick<pg.Pool, "query">;

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

export interface AcquireModelSlotOptions {
  /** 持有者标识：写进库便于排查是谁占着槽。 */
  holder: string;
  waitMs?: number;
  leaseMs?: number;
}

/**
 * 抢一个模型调用槽：单条 UPDATE 原子认领空闲/过期槽，不持事务（认领后立刻提交）。
 * 跨进程有效，因为状态在库里；同一进程内的并发也一样受它约束。
 */
export async function acquireModelSlot(db: QuotaDb, options: AcquireModelSlotOptions): Promise<ModelQuotaLease> {
  const leaseMs = options.leaseMs ?? MODEL_SLOT_LEASE_MS;
  const waitMs = options.waitMs ?? MODEL_QUOTA_WAIT_MS;
  // 没有查询能力的上下文（纯内存单测的模型循环）不占配额；运行实例一律走库内槽位
  if (typeof (db as { query?: unknown }).query !== "function") return { slot: null, release: async () => {} };
  // 行数为 0 = 未配置配额（旧库），不静默阻塞
  const configured = await db.query<{ n: number }>("SELECT count(*)::int AS n FROM model_call_slot");
  if (Number(configured.rows[0]?.n ?? 0) === 0) {
    return { slot: null, release: async () => {} };
  }
  const deadline = Date.now() + Math.max(0, waitMs);
  for (;;) {
    const { rows } = await db.query<{ id: number }>(
      `WITH candidate AS (
         SELECT id FROM model_call_slot
          WHERE holder IS NULL OR expires_at < now()
          ORDER BY id
          FOR UPDATE SKIP LOCKED
          LIMIT 1
       )
       UPDATE model_call_slot slot
          SET holder = $1, acquired_at = now(),
              expires_at = now() + ($2::bigint * interval '1 millisecond')
         FROM candidate
        WHERE slot.id = candidate.id
       RETURNING slot.id`,
      [options.holder, leaseMs],
    );
    const slot = rows[0]?.id;
    if (slot !== undefined) {
      return {
        slot: Number(slot),
        release: async () => {
          // 释放失败不影响任务：租约到期后槽位自然回收
          await db.query(
            `UPDATE model_call_slot SET holder = NULL, acquired_at = NULL, expires_at = NULL
              WHERE id = $1 AND holder = $2`, [slot, options.holder],
          ).catch(() => {});
        },
      };
    }
    if (Date.now() >= deadline) {
      throw new ApiError(503, "MODEL_QUOTA_TIMEOUT",
        `等待模型调用配额超过 ${Math.round(Math.max(0, waitMs) / 1000)} 秒，本次请求未发出`);
    }
    await sleep(Math.min(POLL_MS, Math.max(0, deadline - Date.now())));
  }
}

/** 诊断/测试用：当前槽位占用快照（不参与业务判断）。 */
export async function modelSlotSnapshot(db: QuotaDb): Promise<Array<{ id: number; holder: string | null }>> {
  const { rows } = await db.query<{ id: number; holder: string | null }>(
    "SELECT id, holder FROM model_call_slot ORDER BY id");
  return rows;
}
