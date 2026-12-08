// 市场写锁按写入域拆分：同域必须互斥（冲突写入不能交叉），跨域必须能并行（不能全库一把锁）。
// 供应商限流由 request-scheduler 的进程级单例负责，本用例只锁表组边界。
import { describe, expect, it } from "vitest";
import {
  MARKET_WRITE_DOMAINS,
  MarketDatabaseBusyError,
  acquireMarketMutationLock,
  marketWriteLockName,
  normalizeWriteDomains,
  withMarketMutationLock,
  type MarketWriteDomain,
} from "./mutation-lock.js";
import { DATASOURCE_PIPELINES } from "../scheduler/config.js";
import { PIPELINE_WRITE_DOMAINS, datasourceWriteDomains } from "../scheduler/write-domains.js";

/** 记录型假客户端：按预先给定的抢锁结果依次返回，暴露每次锁名。 */
function fakeClient(acquired: boolean[]) {
  const lockNames: string[] = [];
  const statements: string[] = [];
  let index = 0;
  return {
    lockNames,
    statements,
    query: async (sql: string, params?: unknown[]) => {
      statements.push(sql.trim().split(/\s+/)[0]!.toUpperCase());
      if (sql.includes("pg_try_advisory_xact_lock")) {
        lockNames.push(String(params?.[0] ?? ""));
        return { rows: [{ acquired: acquired[index++] ?? false }] };
      }
      return { rows: [] };
    },
  };
}

function fakePool(acquired: boolean[]) {
  const client = fakeClient(acquired);
  const released = { count: 0 };
  const pool = {
    connect: async () => ({
      query: client.query,
      release: () => { released.count += 1; },
    }),
  };
  return { pool, client, released };
}

const asClient = (fake: ReturnType<typeof fakeClient>) => fake as unknown as Parameters<typeof acquireMarketMutationLock>[0];
const asPool = (fake: ReturnType<typeof fakePool>) => fake.pool as unknown as Parameters<typeof withMarketMutationLock>[0];

describe("市场写锁分域", () => {
  it("每条已登记管道都声明了写入域，且域都是已知值", () => {
    expect(DATASOURCE_PIPELINES.size).toBeGreaterThan(0);
    for (const pipeline of DATASOURCE_PIPELINES) {
      const domains = datasourceWriteDomains(pipeline);
      expect(domains.length, `${pipeline} 必须至少声明一个写入域`).toBeGreaterThan(0);
      for (const domain of domains) expect(MARKET_WRITE_DOMAINS).toContain(domain);
    }
    // 每个已登记管道都在映射表里，映射表里也不该有已下线的管道
    expect(Object.keys(PIPELINE_WRITE_DOMAINS).sort()).toEqual([...DATASOURCE_PIPELINES].sort());
  });

  it("跨域并行：bar 与 futures 抢到的是两把不同的锁，都能拿到", async () => {
    const bar = fakeClient([true]);
    const futures = fakeClient([true]);
    await acquireMarketMutationLock(asClient(bar), ["bar"]);
    await acquireMarketMutationLock(asClient(futures), ["futures"]);
    expect(bar.lockNames).toEqual([marketWriteLockName("bar")]);
    expect(futures.lockNames).toEqual([marketWriteLockName("futures")]);
    expect(bar.lockNames[0]).not.toBe(futures.lockNames[0]);
  });

  it("同域互斥：第二条作业拿不到同一把域锁，报错要指出冲突域", async () => {
    const first = fakeClient([true]);
    const second = fakeClient([false]);
    await acquireMarketMutationLock(asClient(first), ["catalog"]);
    await expect(acquireMarketMutationLock(asClient(second), ["catalog"]))
      .rejects.toBeInstanceOf(MarketDatabaseBusyError);
    expect(first.lockNames).toEqual(second.lockNames);
    await acquireMarketMutationLock(asClient(first), ["catalog"]).catch(() => {});
    try {
      await acquireMarketMutationLock(asClient(fakeClient([false])), ["special"]);
      throw new Error("应当抛出占用错误");
    } catch (error) {
      expect(error).toBeInstanceOf(MarketDatabaseBusyError);
      expect((error as MarketDatabaseBusyError).domain).toBe("special");
    }
  });

  it("多域作业按固定顺序抢锁，声明顺序不影响锁名序列", () => {
    expect(normalizeWriteDomains(["special", "bar"])).toEqual(["bar", "special"]);
    expect(normalizeWriteDomains(["bar", "bar", "futures"])).toEqual(["bar", "futures"]);
    expect(normalizeWriteDomains([])).toEqual([]);
    expect(() => normalizeWriteDomains(["market"] as unknown as MarketWriteDomain[]))
      .toThrow(/未知的市场写入域/);
  });

  it("占用时整体回滚并释放连接，不留半把锁也不提交", async () => {
    const fake = fakePool([true, false]);
    await expect(withMarketMutationLock(asPool(fake), ["bar", "futures"], async () => "done"))
      .rejects.toBeInstanceOf(MarketDatabaseBusyError);
    expect(fake.client.statements).toEqual(["BEGIN", "SELECT", "SELECT", "ROLLBACK"]);
    expect(fake.released.count).toBe(1);
  });

  it("拿到全部域锁才执行回调并提交", async () => {
    const fake = fakePool([true, true]);
    const result = await withMarketMutationLock(asPool(fake), ["bar"], async () => "ok");
    expect(result).toBe("ok");
    expect(fake.client.statements).toEqual(["BEGIN", "SELECT", "COMMIT"]);
    expect(fake.released.count).toBe(1);
  });

  it("日更不写期货（期货日线由独立任务负责），因此只占 bar 域", () => {
    expect(datasourceWriteDomains("daily_market_update")).toEqual(["bar"]);
    expect(datasourceWriteDomains("futures_daily_sync")).toEqual(["futures"]);
    // 目录与板块成分改同一批 market_board* 表，必须同域
    expect(datasourceWriteDomains("market_catalog_sync")).toEqual(datasourceWriteDomains("board_membership_sync"));
    // 铜库存周报/铜宏观因子写 market_factor_series 与 company_commodity_*，归 series
    expect(datasourceWriteDomains("commodity_copper_inventory_sync")).toEqual(["series"]);
    expect(datasourceWriteDomains("commodity_copper_macro_sync")).toEqual(["series"]);
  });
});
