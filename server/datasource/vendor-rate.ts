// 跨进程供应商配额：同一个库一把令牌，两个调度进程共用同一最小间隔。
// 进程内限流器管不到另一个进程，所以这里用事务级 advisory lock + 表内时间戳串行化放行。
import type pg from "pg";

type Db = Pick<pg.Pool, "connect">;
const DEFAULT_INTERVAL_MS = 3000;

const lastRelease = new Map<string, number>();

/** 进程内先按间隔放行，减少不必要的库往返。 */
async function waitInProcess(vendor: string, intervalMs: number): Promise<void> {
  const now = Date.now();
  const last = lastRelease.get(vendor) ?? 0;
  const wait = intervalMs - (now - last);
  if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait));
}

/**
 * 取一个跨进程槽位：拿不到锁就排队等，拿到后按库内 last_release_at 决定还要等多久。
 * 供应商返回 429 时由调用方照常退避，这里只保证"相邻请求间隔不小于 intervalMs"。
 */
export async function acquireVendorSlot(
  db: Db | Pick<pg.PoolClient, "query">,
  vendor = "hithink",
  intervalMs = Number(process.env.HITHINK_VENDOR_INTERVAL_MS ?? DEFAULT_INTERVAL_MS) || DEFAULT_INTERVAL_MS,
): Promise<void> {
  await waitInProcess(vendor, intervalMs);
  // 传进来的可能已经是借出的 client（补采写库路径），那就直接用它，不再 connect
  const connected = db as Pick<pg.PoolClient, "query"> & { connect?: unknown };
  if (typeof connected.connect !== "function") {
    await acquireOnClient(connected, vendor, intervalMs);
    lastRelease.set(vendor, Date.now());
    return;
  }
  const client = await (db as Db).connect();
  try {
    await acquireOnClient(client, vendor, intervalMs);
  } finally {
    client.release();
  }
  lastRelease.set(vendor, Date.now());
}

/** 在一个事务里取槽并提交；失败回滚，不留半把锁。 */
async function acquireOnClient(
  client: Pick<pg.PoolClient, "query">,
  vendor: string,
  intervalMs: number,
): Promise<void> {
  try {
    await client.query("BEGIN");
    // 事务级锁：同一 vendor 的请求在库层面串行，跨进程有效
    await client.query("SELECT pg_advisory_xact_lock(hashtext(current_database()), hashtext($1))", [
      `vendor-rate:${vendor}`,
    ]);
    // 间隔必须用库内 clock_timestamp 算：now() 是事务开始时间，排队等锁的请求会误判"已经等够"
    const row = await client.query<{ age_ms: string }>(
      "SELECT (extract(epoch from (clock_timestamp() - last_release_at)) * 1000)::bigint::text AS age_ms FROM vendor_rate_slot WHERE vendor = $1",
      [vendor],
    );
    const ageMs = Number(row.rows[0]?.age_ms ?? intervalMs);
    const wait = intervalMs - ageMs;
    if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait));
    // 必须用 clock_timestamp：事务里的 now() 是事务开始时间，等锁期间不会推进
    await client.query("UPDATE vendor_rate_slot SET last_release_at = clock_timestamp() WHERE vendor = $1", [vendor]);
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  }
}
