// 共享采集的跨进程契约：两套独立连接池 + 真 PG 上验证
// 同一水位只外采一次、强刷可复用并发新结果、旧水位结果不被强刷复用、
// 锁超时有界退出且不无锁外采、不同范围不合并、午休边界不跨。
// ANALYSIS_E0_PG_TEST=1 ANALYSIS_E0_BASELINE_DUMP=<schema-only dump> npx vitest run server/modules/analysis/data-acquirer.pg.test.ts
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import path from "node:path";
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";

const dump = process.env.ANALYSIS_E0_BASELINE_DUMP?.trim() ?? "";
const docker = (...args: string[]) => execFileSync("docker", args, { encoding: "utf8" }).trim();
const TRADE_DATE = "2026-12-02";

function countingFetchers(options: { sleepMs?: number } = {}) {
  const calls: Record<string, number> = {};
  const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));
  const make = (key: string) => async (request: { asOf: Date }) => {
    calls[key] = (calls[key] ?? 0) + 1;
    if (options.sleepMs) await sleep(options.sleepMs);
    return {
      payload: [{ code: "000300.SH", as_of: request.asOf.toISOString() }],
      rowCount: 1, coverage: { rows: 1 }, sourceChannel: "mixed" as const, algoVersion: "test@v1",
    };
  };
  return {
    calls,
    fetchers: {
      core_indices_quote: make("core_indices_quote"),
      all_stocks_quote: make("all_stocks_quote"),
      all_boards_quote: make("all_boards_quote"),
    },
  };
}

describe.skipIf(!dump)("共享采集并发（真 PG · 两套连接池）", () => {
  let container = "";
  let poolA: pg.Pool;
  let poolB: pg.Pool;

  beforeAll(async () => {
    const password = randomUUID();
    container = docker("run", "--rm", "--pull=never", "-d", "--tmpfs", "/var/lib/postgresql/data",
      "-e", `POSTGRES_PASSWORD=${password}`, "-p", "127.0.0.1::5432",
      "-v", `${path.dirname(dump)}:/backup:ro`, "postgres:16-alpine");
    const port = Number(docker("port", container, "5432/tcp").split(":").pop());
    const conn = { host: "127.0.0.1", port, user: "postgres", password, database: "postgres" };
    poolA = new pg.Pool({ ...conn, max: 4 });
    poolB = new pg.Pool({ ...conn, max: 4 });
    await vi.waitFor(async () => { await poolA.query("SELECT 1"); }, { timeout: 30_000, interval: 200 });
    docker("exec", container, "pg_restore", "-U", "postgres", "-d", "postgres",
      "--schema-only", "--no-owner", "--no-privileges", `/backup/${path.basename(dump)}`);
    await poolA.query(readFileSync("server/migrations/0231_analysis_pipeline_core.sql", "utf8"));
    await poolA.query("DELETE FROM intraday_fetch_cache");
  }, 300_000);

  afterAll(async () => {
    await poolA?.end().catch(() => {});
    await poolB?.end().catch(() => {});
    if (container) execFileSync("docker", ["rm", "-f", container], { stdio: "ignore" });
  });

  const options = (extra: Record<string, unknown> = {}) => ({
    tradeDate: TRADE_DATE,
    asOf: new Date(`${TRADE_DATE}T10:05:00+08:00`),
    expiresAt: new Date(`${TRADE_DATE}T10:09:00+08:00`),
    phase: "intraday" as const,
    ...extra,
  });

  it("两个进程同一水位并发冷拉：只外采一次，后到者复用同一份缓存", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    const shared = countingFetchers({ sleepMs: 600 });
    const a = new DataAcquirer(poolA, { fetchers: shared.fetchers, pool: poolA, now: () => new Date(`${TRADE_DATE}T10:05:00+08:00`), leaseWaitMs: 8000 });
    const b = new DataAcquirer(poolB, { fetchers: shared.fetchers, pool: poolB, now: () => new Date(`${TRADE_DATE}T10:05:00+08:00`), leaseWaitMs: 8000 });
    const opts = options();
    const [ra, rb] = await Promise.all([
      a.acquire({ required: ["all_stocks_quote"] }, opts),
      b.acquire({ required: ["all_stocks_quote"] }, opts),
    ]);
    expect(shared.calls.all_stocks_quote).toBe(1);
    const partA = ra.parts[0]!, partB = rb.parts[0]!;
    expect(Date.parse(partA.asOf)).toBe(opts.asOf.getTime());
    expect(Date.parse(partB.asOf)).toBe(opts.asOf.getTime());
    expect([partA.dataSource, partB.dataSource].sort()).toEqual(["cache_reuse", "live_fetch"]);
    const rows = await poolA.query<{ n: number }>(
      "SELECT count(*)::int AS n FROM intraday_fetch_cache WHERE dataset_key = 'all_stocks_quote'");
    expect(rows.rows[0]!.n).toBe(1);
  }, 120_000);

  it("两个进程都勾强刷：仍只外采一次，等待者接受同水位的并发新结果", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const shared = countingFetchers({ sleepMs: 600 });
    const now = () => new Date(`${TRADE_DATE}T10:20:00+08:00`);
    const a = new DataAcquirer(poolA, { fetchers: shared.fetchers, pool: poolA, now, leaseWaitMs: 8000 });
    const b = new DataAcquirer(poolB, { fetchers: shared.fetchers, pool: poolB, now, leaseWaitMs: 8000 });
    const opts = options({
      asOf: new Date(`${TRADE_DATE}T10:20:00+08:00`), expiresAt: new Date(`${TRADE_DATE}T10:24:00+08:00`), forceRefresh: true,
    });
    const [ra, rb] = await Promise.all([
      a.acquire({ required: ["core_indices_quote"] }, opts),
      b.acquire({ required: ["core_indices_quote"] }, opts),
    ]);
    expect(shared.calls.core_indices_quote).toBe(1);
    expect([ra.parts[0]!.dataSource, rb.parts[0]!.dataSource].sort()).toEqual(["cache_reuse", "live_fetch"]);
    expect(Date.parse(rb.parts[0]!.asOf)).toBe(opts.asOf.getTime());
  }, 120_000);

  it("强刷不复用上一水位的旧行：等到上限就有界失败，且没有第二次外采", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    // 上一分钟留下的行
    await poolA.query(
      `INSERT INTO intraday_fetch_cache
         (trade_date, dataset_key, scope_hash, as_of, expires_at, source_channel, row_count, coverage_json, payload_json, payload_sha256)
       VALUES ($1::date, 'all_boards_quote', 'default', $2::timestamptz, $3::timestamptz, 'mixed', 1, '{}'::jsonb, '[]'::jsonb, repeat('a', 64))`,
      [TRADE_DATE, `${TRADE_DATE}T10:24:00+08:00`, `${TRADE_DATE}T10:28:00+08:00`],
    );
    const shared = countingFetchers({ sleepMs: 2500 });
    const now = () => new Date(`${TRADE_DATE}T10:25:00+08:00`);
    // 持锁者：同一水位、强刷，慢慢采
    const holder = new DataAcquirer(poolA, { fetchers: shared.fetchers, pool: poolA, now, leaseWaitMs: 10_000 });
    const waiter = new DataAcquirer(poolB, { fetchers: shared.fetchers, pool: poolB, now, leaseWaitMs: 400 });
    const opts = options({
      asOf: new Date(`${TRADE_DATE}T10:25:00+08:00`), expiresAt: new Date(`${TRADE_DATE}T10:29:00+08:00`), forceRefresh: true,
    });
    const holding = holder.acquire({ required: ["all_boards_quote"] }, opts);
    await new Promise((resolve) => setTimeout(resolve, 100));
    // 等待超时有界退出：作为必需缺项返回（零模型失败），不会无锁再采一次
    const waited = await waiter.acquire({ required: ["all_boards_quote"] }, opts);
    expect(waited.parts).toHaveLength(0);
    expect(waited.requiredGaps.join(" ")).toContain("ACQUIRE_LOCK_TIMEOUT");
    await holding;
    expect(shared.calls.all_boards_quote).toBe(1);
  }, 120_000);

  it("租约键按交易日+数据集+范围+互斥时段：跨分钟同段合并，跨时段分开", async () => {
    const { acquireLeaseKey } = await import("./data-acquirer.js");
    const key = (time: string) => acquireLeaseKey("all_stocks_quote", { tradeDate: TRADE_DATE, asOf: new Date(`${TRADE_DATE}T${time}+08:00`) });
    // 范围不同不合并
    expect(acquireLeaseKey("all_stocks_quote", { tradeDate: TRADE_DATE, asOf: new Date(`${TRADE_DATE}T11:30:00+08:00`), scopeHash: "default" }))
      .not.toBe(acquireLeaseKey("all_stocks_quote", { tradeDate: TRADE_DATE, asOf: new Date(`${TRADE_DATE}T11:30:00+08:00`), scopeHash: "other" }));
    // 同一连续交易时段：跨分钟的请求必须落到同一把锁（10:15:59 与 10:16:00 不再各采一次）
    expect(key("10:15:59")).toBe(key("10:16:00"));
    expect(key("10:15:05")).toBe(key("10:45:05"));
    // 跨业务边界不合并：11:29 仍属上午，11:30 起是午休可核截面
    expect(key("11:29:59")).not.toBe(key("11:30:00"));
    expect(key("11:30:00")).toBe(key("12:59:59"));
    expect(key("12:59:59")).not.toBe(key("13:00:00"));
    expect(key("14:59:59")).not.toBe(key("15:00:00"));
  }, 60_000);

  it("同分钟顺序强刷确实重新取数：不复用请求开始前已存在的那一行", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const shared = countingFetchers();
    const at = (time: string) => new Date(`${TRADE_DATE}T${time}+08:00`);
    const first = new DataAcquirer(poolA, {
      fetchers: shared.fetchers, pool: poolA, now: () => at("10:15:05"), leaseWaitMs: 8000,
    });
    const optionsFirst = options({
      asOf: at("10:15:05"), expiresAt: at("10:19:05"), forceRefresh: true,
    });
    const one = await first.acquire({ required: ["core_indices_quote"] }, optionsFirst);
    expect(one.parts[0]!.dataSource).toBe("live_fetch");
    const firstId = one.parts[0]!.sourceCacheId;
    expect(firstId).toBeGreaterThan(0);

    // 同一个交易时段（同一分钟内）等第一次采集写完后再次强刷：必须真的再取一次
    const second = new DataAcquirer(poolB, {
      fetchers: shared.fetchers, pool: poolB, now: () => at("10:15:45"), leaseWaitMs: 8000,
    });
    const two = await second.acquire({ required: ["core_indices_quote"] }, options({
      asOf: at("10:15:45"), expiresAt: at("10:19:45"), forceRefresh: true,
    }));
    expect(shared.calls.core_indices_quote).toBe(2);
    expect(two.parts[0]!.dataSource).toBe("live_fetch");
    expect(two.parts[0]!.sourceCacheId).toBeGreaterThan(firstId!);
    // 时点也随本次请求推进，不是把上次的 10:15:05 拿来充数
    expect(Date.parse(two.parts[0]!.asOf)).toBe(at("10:15:45").getTime());
    // 普通请求（非强刷）同段内仍按缓存复用，不额外外采
    const third = new DataAcquirer(poolA, {
      fetchers: shared.fetchers, pool: poolA, now: () => at("10:16:10"), leaseWaitMs: 8000,
    });
    const three = await third.acquire({ required: ["core_indices_quote"] }, options({
      asOf: at("10:16:10"), expiresAt: at("10:20:10"),
    }));
    expect(shared.calls.core_indices_quote).toBe(2);
    expect(three.parts[0]!.dataSource).toBe("cache_reuse");
    expect(three.parts[0]!.sourceCacheId).toBe(two.parts[0]!.sourceCacheId);
  }, 120_000);

  it("跨分钟重叠的普通请求：10:15:59 与 10:16:00 只外采一次", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const shared = countingFetchers({ sleepMs: 600 });
    const at = (time: string) => new Date(`${TRADE_DATE}T${time}+08:00`);
    const a = new DataAcquirer(poolA, { fetchers: shared.fetchers, pool: poolA, now: () => at("10:15:59"), leaseWaitMs: 8000 });
    const b = new DataAcquirer(poolB, { fetchers: shared.fetchers, pool: poolB, now: () => at("10:16:00"), leaseWaitMs: 8000 });
    const [ra, rb] = await Promise.all([
      a.acquire({ required: ["all_boards_quote"] }, options({ asOf: at("10:15:59"), expiresAt: at("10:19:59") })),
      b.acquire({ required: ["all_boards_quote"] }, options({ asOf: at("10:16:00"), expiresAt: at("10:20:00") })),
    ]);
    expect(shared.calls.all_boards_quote).toBe(1);
    expect([ra.parts[0]!.dataSource, rb.parts[0]!.dataSource].sort()).toEqual(["cache_reuse", "live_fetch"]);
    expect(rb.parts[0]!.sourceCacheId).toBe(ra.parts[0]!.sourceCacheId);
    const rows = await poolA.query<{ n: number }>(
      "SELECT count(*)::int AS n FROM intraday_fetch_cache WHERE dataset_key = 'all_boards_quote'");
    expect(rows.rows[0]!.n).toBe(1);
  }, 120_000);

  it("午休只认可核 11:30：11:25 的未过期缓存不能被命中，补采后可复用", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const at = (time: string) => new Date(`${TRADE_DATE}T${time}+08:00`);
    // 11:25 的上午批次：未过期（11:25 采集，有效期延到 13:00），但时点不是可核的 11:30
    await poolA.query(
      `INSERT INTO intraday_fetch_cache
         (trade_date, dataset_key, scope_hash, as_of, expires_at, source_channel, row_count, coverage_json, payload_json, payload_sha256)
       VALUES ($1::date, 'all_stocks_quote', 'default', $2::timestamptz, $3::timestamptz, 'hithink', 1, '{}'::jsonb, '[]'::jsonb, repeat('b', 64))`,
      [TRADE_DATE, `${TRADE_DATE}T11:25:00+08:00`, `${TRADE_DATE}T13:00:00+08:00`],
    );
    const shared = countingFetchers();
    const lunch = new DataAcquirer(poolA, {
      fetchers: shared.fetchers, pool: poolA, now: () => at("11:40:00"), leaseWaitMs: 8000,
    });
    const noon = await lunch.acquire({ required: ["all_stocks_quote"] }, options({
      asOf: at("11:30:00"), expiresAt: at("13:00:00"),
    }));
    expect(shared.calls.all_stocks_quote).toBe(1);
    expect(noon.parts[0]!.dataSource).toBe("live_fetch");
    expect(Date.parse(noon.parts[0]!.asOf)).toBe(at("11:30:00").getTime());
    // 同一午休时段内的后续请求（11:50）复用刚写入的 11:30 缓存，零外采
    const later = new DataAcquirer(poolB, {
      fetchers: shared.fetchers, pool: poolB, now: () => at("11:50:00"), leaseWaitMs: 8000,
    });
    const reused = await later.acquire({ required: ["all_stocks_quote"] }, options({
      asOf: at("11:30:00"), expiresAt: at("13:00:00"),
    }));
    expect(shared.calls.all_stocks_quote).toBe(1);
    expect(reused.parts[0]!.dataSource).toBe("cache_reuse");
    expect(Date.parse(reused.parts[0]!.asOf)).toBe(at("11:30:00").getTime());
  }, 120_000);

  it("下午请求不复用上午缓存（跨互斥时段）", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const shared = countingFetchers();
    const at = (time: string) => new Date(`${TRADE_DATE}T${time}+08:00`);
    const morning = new DataAcquirer(poolA, {
      fetchers: shared.fetchers, pool: poolA, now: () => at("10:45:00"), leaseWaitMs: 8000,
    });
    await morning.acquire({ required: ["core_indices_quote"] }, options({
      asOf: at("10:45:00"), expiresAt: at("11:30:00"),
    }));
    expect(shared.calls.core_indices_quote).toBe(1);
    // 人为把上午那行的有效期延到下午：时点仍是上午，下午请求不能命中
    await poolA.query("UPDATE intraday_fetch_cache SET expires_at = $1::timestamptz WHERE dataset_key = 'core_indices_quote'",
      [`${TRADE_DATE}T15:00:00+08:00`]);
    const afternoon = new DataAcquirer(poolB, {
      fetchers: shared.fetchers, pool: poolB, now: () => at("13:05:00"), leaseWaitMs: 8000,
    });
    const pm = await afternoon.acquire({ required: ["core_indices_quote"] }, options({
      asOf: at("13:05:00"), expiresAt: at("13:09:00"),
    }));
    expect(pm.parts[0]!.dataSource).toBe("live_fetch");
    expect(shared.calls.core_indices_quote).toBe(2);
    expect(Date.parse(pm.parts[0]!.asOf)).toBe(at("13:05:00").getTime());
  }, 120_000);

  it("M/S 共享同一数据集：两个域各自要它也只外采一次，其它数据集各采一次", async () => {
    const { DataAcquirer } = await import("./data-acquirer.js");
    await poolA.query("DELETE FROM intraday_fetch_cache");
    const shared = countingFetchers({ sleepMs: 400 });
    const now = () => new Date(`${TRADE_DATE}T10:40:00+08:00`);
    const market = new DataAcquirer(poolA, { fetchers: shared.fetchers, pool: poolA, now, leaseWaitMs: 8000 });
    const sector = new DataAcquirer(poolB, { fetchers: shared.fetchers, pool: poolB, now, leaseWaitMs: 8000 });
    const opts = options({ asOf: new Date(`${TRADE_DATE}T10:40:00+08:00`), expiresAt: new Date(`${TRADE_DATE}T10:44:00+08:00`) });
    const [marketRun, sectorRun] = await Promise.all([
      market.acquire({ required: ["core_indices_quote", "all_stocks_quote"] }, opts),
      sector.acquire({ required: ["all_boards_quote", "all_stocks_quote"] }, opts),
    ]);
    expect(shared.calls).toMatchObject({ core_indices_quote: 1, all_boards_quote: 1, all_stocks_quote: 1 });
    expect(marketRun.parts).toHaveLength(2);
    expect(sectorRun.parts).toHaveLength(2);
    const rows = await poolA.query<{ dataset_key: string; n: number }>(
      "SELECT dataset_key, count(*)::int AS n FROM intraday_fetch_cache GROUP BY 1 ORDER BY 1");
    expect(rows.rows).toEqual([
      { dataset_key: "all_boards_quote", n: 1 },
      { dataset_key: "all_stocks_quote", n: 1 },
      { dataset_key: "core_indices_quote", n: 1 },
    ]);
  }, 120_000);
});

describe.skipIf(!dump)("供应商限流与跨进程预约（适配器真实路径 · 不外出）", () => {
  let container = "";
  let slotPool: pg.Pool;
  let slotConn: pg.PoolConfig;

  beforeAll(async () => {
    const password = randomUUID();
    container = docker("run", "--rm", "--pull=never", "-d", "--tmpfs", "/var/lib/postgresql/data",
      "-e", `POSTGRES_PASSWORD=${password}`, "-p", "127.0.0.1::5432",
      "-v", `${path.dirname(dump)}:/backup:ro`, "postgres:16-alpine");
    const port = Number(docker("port", container, "5432/tcp").split(":").pop());
    slotConn = { host: "127.0.0.1", port, user: "postgres", password, database: "postgres" };
    slotPool = new pg.Pool({ ...slotConn, max: 4 });
    await vi.waitFor(async () => { await slotPool.query("SELECT 1"); }, { timeout: 30_000, interval: 200 });
    docker("exec", container, "pg_restore", "-U", "postgres", "-d", "postgres",
      "--schema-only", "--no-owner", "--no-privileges", `/backup/${path.basename(dump)}`);
  }, 300_000);

  afterAll(async () => {
    await slotPool?.end().catch(() => {});
    if (container) execFileSync("docker", ["rm", "-f", container], { stdio: "ignore" });
  });

  it("两个不同数据集经真实适配器仍是全局 3 秒间隔（测试时钟 · 最外层 transport 替身）", async () => {
    const { HithinkRequestScheduler } = await import("../../datasource/request-scheduler.js");
    const { fetchSnapshot } = await import("../../datasource/hithink.js");
    // 测试时钟：初始偏移远大于间隔，第一次放行不假装等过 3 秒
    let clock = 1_000_000;
    const waits: number[] = [];
    const scheduler = new HithinkRequestScheduler(
      3000,
      async (ms: number) => { waits.push(ms); clock += ms; },
      () => clock,
    );
    const transport: Array<{ at: number; path: string }> = [];
    vi.stubGlobal("fetch", async (input: unknown) => {
      transport.push({ at: clock, path: new URL(String(input)).pathname });
      return {
        ok: true, status: 200,
        json: async () => ({
          code: 0,
          data: {
            timestamp: Date.now(),
            item: [{ thscode: "000300.SH", open_price: 1, high_price: 2, low_price: 0.5, last_price: 1.5, prev_price: 1.4 }],
          },
        }),
      };
    });
    try {
      // 指数快照（core_indices_quote 用的端点）与个股快照（all_stocks_quote 用的端点）
      await Promise.all([
        fetchSnapshot(["000300.SH"], { scheduler, apiKey: "isolated-test-key", priority: "interactive" }, "index"),
        fetchSnapshot(["600000.SH"], { scheduler, apiKey: "isolated-test-key", priority: "interactive" }, "stock"),
      ]);
    } finally {
      vi.unstubAllGlobals();
    }
    expect(transport).toHaveLength(2);
    // 真的是两个不同数据集端点，不是同一个键
    expect(transport[0]!.path).not.toBe(transport[1]!.path);
    // 全局串行：相邻两次出站的测试时钟间隔精确等于 3000ms（测试时钟确定性，无抖动）
    expect(transport[1]!.at - transport[0]!.at).toBe(3000);
    expect(waits).toEqual([3000]);
  }, 60_000);

  it("跨进程预约：两个连接池抢同一供应商槽位，库内时间戳串行推进", async () => {
    const { acquireVendorSlot } = await import("../../datasource/vendor-rate.js");
    const intervalMs = 400;
    // 槽位刚放行过（age≈0）：第一个请求要等一个间隔，第二个还要再等一个，只有库内串行才会这样。
    // schema-only 恢复不含种子行，这里按 0227 的口径补一条，不动生产数据。
    await slotPool.query(
      `INSERT INTO vendor_rate_slot (vendor, last_release_at) VALUES ('hithink', clock_timestamp())
       ON CONFLICT (vendor) DO UPDATE SET last_release_at = clock_timestamp()`);
    const otherPool = new pg.Pool({ ...slotConn, max: 2 });
    const startedAt = Date.now();
    try {
      await Promise.all([
        acquireVendorSlot(slotPool, "hithink", intervalMs),
        acquireVendorSlot(otherPool, "hithink", intervalMs),
      ]);
    } finally {
      await otherPool.end().catch(() => {});
    }
    const elapsed = Date.now() - startedAt;
    expect(elapsed).toBeGreaterThanOrEqual(intervalMs * 2 - 150);
    const after = await slotPool.query<{ age_ms: number }>(
      `SELECT (extract(epoch from (clock_timestamp() - last_release_at)) * 1000)::int AS age_ms
         FROM vendor_rate_slot WHERE vendor = 'hithink'`);
    // 预约落库到本次放行，不是只靠进程内计时
    expect(after.rows[0]!.age_ms).toBeGreaterThanOrEqual(0);
    expect(after.rows[0]!.age_ms).toBeLessThan(intervalMs * 3);
  }, 120_000);
});
