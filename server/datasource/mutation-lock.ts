// 市场数据写入域协调器：按实际被改写的表组分域互斥，而不是全库单锁。
// 同域排队（防止两条作业交叉改写同一批表），跨域可真正并行；
// 供应商请求限流由 request-scheduler 的进程级单例负责，与写锁互不影响。
import type pg from "pg";

/**
 * 市场写入域。一个域=一组会被同一类作业改写的表：
 * - bar：market_bar（日线/30分钟）、market_indicator_dirty、market_fetch_run
 * - futures：market_futures_contract / market_futures_daily_detail / market_futures_roll / futures_*
 * - series：market_factor_series / market_factor_observation / company_commodity_*
 * - catalog：market_instrument / market_instrument_alias / market_trading_day / market_board / market_board_membership
 * - special：market_limit_event / market_limit_ladder_snapshot / market_dragon_tiger_entry / market_special_sync_run
 */
export const MARKET_WRITE_DOMAINS = ["bar", "futures", "series", "catalog", "special"] as const;
export type MarketWriteDomain = (typeof MARKET_WRITE_DOMAINS)[number];

const LOCK_PREFIX = "stock.market.write.v1";

/** 域锁名必须稳定：改了名字等于换锁，旧进程会和新进程同时写入。 */
export function marketWriteLockName(domain: MarketWriteDomain): string {
  return `${LOCK_PREFIX}.${domain}`;
}

export class MarketDatabaseBusyError extends Error {
  readonly code = "MARKET_DATABASE_BUSY";
  /** 冲突的写入域，用于在任务日志里指出到底被谁挡住。 */
  readonly domain: MarketWriteDomain;

  constructor(domain: MarketWriteDomain) {
    super(`写入域 ${domain} 正被另一市场数据作业占用，本次作业未执行；请等待其完成后重试`);
    this.name = "MarketDatabaseBusyError";
    this.domain = domain;
  }
}

function assertDomain(value: string): asserts value is MarketWriteDomain {
  if (!(MARKET_WRITE_DOMAINS as readonly string[]).includes(value)) {
    throw new Error(`未知的市场写入域: ${value}`);
  }
}

/**
 * 去重并按固定顺序加锁：两条作业用不同顺序声明同一批域时，
 * 仍然按同一顺序抢锁，避免非阻塞抢锁出现假并发。
 */
export function normalizeWriteDomains(
  domains: MarketWriteDomain | readonly MarketWriteDomain[],
): MarketWriteDomain[] {
  const requested = new Set<string>(Array.isArray(domains) ? domains : [domains as string]);
  for (const domain of requested) assertDomain(domain);
  return MARKET_WRITE_DOMAINS.filter((domain) => requested.has(domain));
}

/** 调用方必须已开启事务；锁随事务提交或回滚自动释放。任一域拿不到即整体失败，不留半把锁。 */
export async function acquireMarketMutationLock(
  client: pg.PoolClient,
  domains: MarketWriteDomain | readonly MarketWriteDomain[],
): Promise<void> {
  for (const domain of normalizeWriteDomains(domains)) {
    const result = await client.query<{ acquired: boolean }>(
      `SELECT pg_try_advisory_xact_lock(
                hashtext(current_database()),
                hashtext($1)
              ) AS acquired`,
      [marketWriteLockName(domain)],
    );
    if (result.rows[0]?.acquired !== true) throw new MarketDatabaseBusyError(domain);
  }
}

/**
 * 仅用短事务持有事务级 advisory lock；callback 内服务可继续使用自己的短事务，
 * 锁只负责阻止同一写入域的另一条受控市场流水线并发启动。
 */
export async function withMarketMutationLock<T>(
  pool: pg.Pool,
  domains: MarketWriteDomain | readonly MarketWriteDomain[],
  /** 回调拿到的就是持锁连接：需要与域锁同事务的只读许可校验可复用它，不再另借连接。 */
  callback: (client: pg.PoolClient) => Promise<T>,
): Promise<T> {
  const client = await pool.connect();
  try {
    await client.query("BEGIN");
    await acquireMarketMutationLock(client, domains);
    const result = await callback(client);
    await client.query("COMMIT");
    return result;
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
}
