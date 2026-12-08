// M·盘后自补的真实接线：停掉旧前置采集后，分析自己在取数阶段补齐当日终态。
// 只替身"上游采集器"（会真写库），探水位、只补缺项、补后复校、缺口判定都是生产代码。
// ANALYSIS_E0_PG_TEST=1 npx vitest run server/modules/analysis/market-terminal.pg.test.ts
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";

const { ensureDailyMarketSelf, probeTerminalCoverage } = await import("./market-terminal.js");

const docker = (...args: string[]) => execFileSync("docker", args, { encoding: "utf8" }).trim();
const REQUIRED = ["000001.SH", "399001.SZ", "399006.SZ", "000688.SH", "000300.SH"];

describe.skipIf(process.env.ANALYSIS_E0_PG_TEST !== "1")("M 盘后自补（真实 PG + 可计数采集替身）", () => {
  let container = "";
  let pool: pg.Pool;
  const TRADE_DATE = "2026-12-02";

  beforeAll(async () => {
    const password = randomUUID();
    container = docker("run", "--rm", "--pull=never", "-d", "--tmpfs", "/var/lib/postgresql/data",
      "-e", `POSTGRES_PASSWORD=${password}`, "-p", "127.0.0.1::5432", "postgres:16-alpine");
    const port = Number(docker("port", container, "5432/tcp").split(":").pop());
    pool = new pg.Pool({ host: "127.0.0.1", port, user: "postgres", password, database: "postgres", max: 4 });
    await vi.waitFor(async () => { await pool.query("SELECT 1"); }, { timeout: 30_000, interval: 200 });
    // 与真实库一致的列：行情按 instrument_id + bar_date，结构按 trade_date + instrument_id
    await pool.query(`
      CREATE TABLE market_instrument (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        code text NOT NULL UNIQUE, name text);
      CREATE TABLE market_bar (
        instrument_id bigint NOT NULL, freq text NOT NULL, bar_date date NOT NULL,
        close numeric, PRIMARY KEY (instrument_id, bar_date, freq));
      CREATE TABLE market_limit_event (
        id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, trade_date date NOT NULL,
        instrument_id bigint NOT NULL);
    `);
  }, 180_000);

  afterAll(async () => {
    await pool?.end().catch(() => {});
    if (container) execFileSync("docker", ["rm", "-f", container], { stdio: "ignore" });
  });

  /** 采集替身：会真写库，并记录被调用次数（= 外采次数）。 */
  function countingCollectors(options: { dailyRows?: number; structureRows?: number; fail?: boolean } = {}) {
    const calls = { scope: 0, daily: 0, structure: 0 };
    const collectors = {
      scope: async () => {
        calls.scope += 1;
        return { date: TRADE_DATE, codes: REQUIRED } as never;
      },
      daily: async (_db: pg.Pool, _scope: unknown, _options: { jobRunId: string }) => {
        calls.daily += 1;
        if (options.fail) throw new Error("上游超时");
        const rows = options.dailyRows ?? 5;
        for (const code of REQUIRED.slice(0, rows)) {
          const inst = await pool.query<{ id: string }>(
            `INSERT INTO market_instrument (code) VALUES ($1)
             ON CONFLICT (code) DO UPDATE SET name = market_instrument.name RETURNING id::text`, [code]);
          await pool.query(
            `INSERT INTO market_bar (instrument_id, bar_date, freq, close) VALUES ($1::bigint, $2::date, 'day', 1)
             ON CONFLICT DO NOTHING`, [inst.rows[0]!.id, TRADE_DATE]);
        }
        return { snapshotRows: rows, minute30Rows: 0, gaps: [] };
      },
      structure: async () => {
        calls.structure += 1;
        if (options.fail) throw new Error("上游超时");
        const rows = options.structureRows ?? 1;
        for (let i = 0; i < rows; i += 1) {
          await pool.query("INSERT INTO market_limit_event (trade_date, instrument_id) VALUES ($1::date, $2)",
            [TRADE_DATE, i + 1]);
        }
        return { datasets: [{ name: "limit_up" }], gaps: [] };
      },
    };
    return { collectors, calls };
  }

  it("停掉旧采集：只补缺项并持久化，同水位第二次零外采", async () => {
    await pool.query("DELETE FROM market_bar");
    await pool.query("DELETE FROM market_limit_event");
    expect(await probeTerminalCoverage(pool, TRADE_DATE)).toEqual({ dailyBars: 0, structureRows: 0 });

    const first = countingCollectors();
    const result = await ensureDailyMarketSelf(pool, { tradeDate: TRADE_DATE, jobRunId: "9001" }, first.collectors);
    expect(first.calls).toMatchObject({ daily: 1, structure: 1 });
    expect(result.filled.sort()).toEqual(["daily_bar", "market_structure"]);
    expect(await probeTerminalCoverage(pool, TRADE_DATE)).toEqual({ dailyBars: 5, structureRows: 1 });

    // 第二次：水位已齐，不再外采
    const second = countingCollectors();
    const again = await ensureDailyMarketSelf(pool, { tradeDate: TRADE_DATE, jobRunId: "9002" }, second.collectors);
    expect(second.calls).toEqual({ scope: 0, daily: 0, structure: 0 });
    expect(again.filled).toEqual([]);
    expect(again.gaps).toEqual([]);
  });

  it("只缺结构时不再重拉日线", async () => {
    await pool.query("DELETE FROM market_limit_event");
    const partial = countingCollectors();
    await ensureDailyMarketSelf(pool, { tradeDate: TRADE_DATE, jobRunId: "9003" }, partial.collectors);
    expect(partial.calls.daily).toBe(0);
    expect(partial.calls.structure).toBe(1);
  });

  it("上游补不齐时如实列缺口，不拿旧数据冒充齐套", async () => {
    await pool.query("DELETE FROM market_bar");
    await pool.query("DELETE FROM market_limit_event");
    const failing = countingCollectors({ fail: true });
    const result = await ensureDailyMarketSelf(pool, { tradeDate: TRADE_DATE, jobRunId: "9004" }, failing.collectors);
    expect(result.filled).toEqual([]);
    expect(result.gaps.join("；")).toContain("市场结构补齐失败");
    expect(result.gaps.join("；")).toContain("日线补齐失败");
    expect(result.gaps.join("；")).toContain("收盘日线仍缺 5 个必需指数");
    expect(await probeTerminalCoverage(pool, TRADE_DATE)).toEqual({ dailyBars: 0, structureRows: 0 });
  });

  it("日线只补到 3 个指数时明确记缺 2 个", async () => {
    await pool.query("DELETE FROM market_bar");
    await pool.query("DELETE FROM market_limit_event");
    const short = countingCollectors({ dailyRows: 3 });
    const result = await ensureDailyMarketSelf(pool, { tradeDate: TRADE_DATE, jobRunId: "9005" }, short.collectors);
    expect(result.filled).toContain("daily_bar");
    expect(result.gaps.join("；")).toContain("收盘日线仍缺 2 个必需指数");
  });
});
