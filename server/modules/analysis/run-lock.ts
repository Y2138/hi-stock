// 运行级独占：同一 job_run 同时只允许一个执行者。用 PG 会话级 advisory lock，
// 锁挂在专用连接上、不保持事务；进程断连时 PostgreSQL 自动释放，恢复者据此判断"失主"。
// 判活不靠 started_at 或模型耗时——活但慢的运行仍然持锁，不会被误收。
//
// 取锁有两种方式：
//   tryLockAnalysisRun        自己借一条连接，release() 连枪带锁一起还池（原有调用方）
//   tryLockAnalysisRunOnClient（及 P1 准入锁）在调用方已持有的连接上取锁，
//   unlock() 只释放锁，连接生命周期归调用方——避免“占着连接再向同池要第二条”。
//
// 归还纪律：一条连接只有唯一出口 BorrowedSession.dispose()。取锁结果未知、解锁未获明确成功、
// 回滚失败，都会把会话标记为不可信并销毁（release(true)），绝不把可能仍持锁或事务状态未知的会话还池。
import type pg from "pg";

/** 命名空间：与 data-acquirer 的取数锁、指标刷新锁区分开。 */
const RUN_LOCK_NAMESPACE = 0x616e_6c79;

/**
 * 单来源手动复核的准入锁：全系统同时只允许一条长期占用连接的手动复核。
 * 与运行锁同命名空间，键名不会和 analysis_run:<id> 冲突。
 */
const POOL_ENTRY_REVIEW_SLOT = "workbench_pool_entry_review:slot";

export interface RunLock {
  /** 取锁用的专用连接：释放前不要在上面开事务。 */
  client: pg.PoolClient;
  release(): Promise<void>;
}

/** 借来的锁：只负责解锁，连接由调用方管理。 */
export interface SessionLock {
  /** 解锁；返回 false 表示没有拿到明确成功，这条连接不应再还池。 */
  unlock(): Promise<boolean>;
}

/** 借来的连接：会话状态可能不可信，只有唯一出口能决定归还还是销毁。 */
export interface BorrowedSession {
  readonly client: pg.PoolClient;
  /** 标记会话状态不可信：之后不得再在这条连接上查询，归还时销毁。 */
  distrust(): void;
  isTrusted(): boolean;
  /** 唯一归还出口，只生效一次：不可信 → release(true)，可信 → release()。 */
  dispose(): void;
}

export function wrapBorrowedClient(client: pg.PoolClient): BorrowedSession {
  let untrusted = false;
  let done = false;
  return {
    client,
    distrust(): void { untrusted = true; },
    isTrusted(): boolean { return !untrusted; },
    dispose(): void {
      if (done) return;
      done = true;
      if (untrusted) client.release(true); else client.release();
    },
  };
}

/** 解锁：不是明确成功就标记会话不可信（归还时要销毁）。 */
export async function unlockSessionLock(
  lock: SessionLock | null, session: BorrowedSession,
): Promise<boolean> {
  if (!lock) return true;
  let ok = false;
  try {
    ok = await lock.unlock();
  } catch {
    ok = false;
  }
  if (!ok) session.distrust();
  return ok;
}

/** 回滚：回滚失败说明事务状态未知，标记会话不可信。 */
export async function rollbackSession(
  client: pg.PoolClient, session: BorrowedSession,
): Promise<boolean> {
  try {
    await client.query("ROLLBACK");
    return true;
  } catch {
    session.distrust();
    return false;
  }
}

async function tryLockKeyOnClient(client: pg.PoolClient, key: string): Promise<SessionLock | null> {
  // 查询本身抛错时，服务端是否已取得会话锁不得而知：调用方必须把会话标记为不可信。
  const { rows } = await client.query<{ ok: boolean }>(
    "SELECT pg_try_advisory_lock($1::int, hashtext($2)) AS ok", [RUN_LOCK_NAMESPACE, key],
  );
  if (rows[0]?.ok !== true) return null;
  let released = false;
  return {
    async unlock(): Promise<boolean> {
      if (released) return true;
      released = true;
      try {
        const done = await client.query<{ ok: boolean }>(
          "SELECT pg_advisory_unlock($1::int, hashtext($2)) AS ok", [RUN_LOCK_NAMESPACE, key],
        );
        return done.rows[0]?.ok === true;
      } catch {
        return false;
      }
    },
  };
}

/** 在调用方已持有的连接上取运行锁；取到返回句柄，已被别人持有返回 null。 */
export async function tryLockAnalysisRunOnClient(
  client: pg.PoolClient, runId: string,
): Promise<SessionLock | null> {
  return tryLockKeyOnClient(client, `analysis_run:${runId}`);
}

/** 在调用方已持有的连接上抢 P1 手动复核准入位；已有别的来源在复核时返回 null。 */
export async function tryLockPoolEntryReviewSlot(client: pg.PoolClient): Promise<SessionLock | null> {
  return tryLockKeyOnClient(client, POOL_ENTRY_REVIEW_SLOT);
}

/** 取到锁返回句柄；已被别的执行者持有返回 null（调用方放弃本次领取，不改任何状态）。 */
export async function tryLockAnalysisRun(pool: pg.Pool, runId: string): Promise<RunLock | null> {
  const session = wrapBorrowedClient(await pool.connect());
  let lock: SessionLock | null;
  try {
    lock = await tryLockAnalysisRunOnClient(session.client, runId);
  } catch (error) {
    // 取锁结果未知：销毁会话，保留原始错误。
    session.distrust();
    session.dispose();
    throw error;
  }
  if (!lock) {
    session.dispose();
    return null;
  }
  let released = false;
  return {
    client: session.client,
    async release(): Promise<void> {
      if (released) return;
      released = true;
      await unlockSessionLock(lock, session);
      session.dispose();
    },
  };
}
