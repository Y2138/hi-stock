// 真实 Handler 级坏时点回归：用隔离库合成缓存行喂 DataAcquirer（命中缓存即不外采），
// 验证必需来源混入坏批次 → 零模型零快照；板块可选个股坏行被剔除并记缺。
// ANALYSIS_ISO_DATABASE_URL=postgres://…/hi_stock_iso npx vitest run server/modules/analysis/handler-asof.pg.test.ts
// 只允许显式指定的隔离测试库；绝不操作 stock。默认跳过，不参与常规 npm test。
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { createMarketAnalysisHandler } from "./market-handler.js";
import { createSectorAnalysisHandler } from "./sector-handler.js";

const ISOLATED_DB_ALLOWLIST = ["hi_stock_iso", "hi_stock_iso2", "hi_stock_probe"];
const tradeDate = "2026-12-02";
const now = new Date("2026-12-02T10:05:00+08:00");
const analysisAt = new Date("2026-12-02T10:00:00+08:00");
const goodExpiry = "2026-12-02T10:09:00+08:00";

describe.skipIf(!process.env.ANALYSIS_ISO_DATABASE_URL)("真实 Handler 坏时点：零模型零快照", () => {
  let pool: pg.Pool;
  let verifiedPool: pg.Pool | undefined;

  async function putCache(dataset: string, payload: unknown) {
    await pool.query(
      `INSERT INTO intraday_fetch_cache (trade_date, dataset_key, scope_hash, as_of, expires_at, source_channel,
         row_count, coverage_json, payload_json, payload_sha256)
       VALUES ($1::date,$2,'default',$3::timestamptz,$4::timestamptz,'hithink',$5,'{}'::jsonb,$6::jsonb,repeat('f',64))`,
      [tradeDate, dataset, analysisAt.toISOString(), goodExpiry, Array.isArray(payload) ? payload.length : 1, JSON.stringify(payload)],
    );
  }

  const ctx = {
    runId: "999999", domain: "market", tradeDate, forDate: tradeDate, sessionPhase: "intraday",
    analysisAt, scopeKey: "iso", sideEffectPolicy: "none", protocol: "analysis_pipeline.v1",
    formal: false, forceRefresh: false, cacheExpiresAt: new Date(goodExpiry), now: () => now,
  } as never;

  beforeAll(async () => {
    pool = new pg.Pool({ connectionString: process.env.ANALYSIS_ISO_DATABASE_URL });
    const { rows } = await pool.query<{ db: string }>("SELECT current_database() AS db");
    if (!ISOLATED_DB_ALLOWLIST.includes(rows[0]!.db)) {
      throw new Error(`拒绝执行：当前库 ${rows[0]!.db} 不在隔离白名单内（绝不操作 stock）`);
    }
    verifiedPool = pool;
    await pool.query("DELETE FROM intraday_fetch_cache WHERE trade_date=$1::date", [tradeDate]);
  });

  afterAll(async () => {
    try {
      await verifiedPool?.query("DELETE FROM intraday_fetch_cache WHERE trade_date=$1::date", [tradeDate]);
    } finally {
      await pool?.end();
    }
  });

  it("大盘必需来源混入跨日报价 → 必需缺项，不产出任何分段", async () => {
    // 一条新报价 + 一条跨日坏报价（同一批次）
    await putCache("core_indices_quote", [
      { code: "000001.SH", close: 3600, prev_close: 3590, as_of: "2026-12-02T10:03:00+08:00" },
      { code: "000300.SH", close: 3650, prev_close: 3640, as_of: "2026-12-01T10:03:00+08:00" },
    ]);
    await putCache("core_indices_30m", [{ code: "000001.SH", time: "2026-12-02T10:00:00+08:00" }]);

    const acquired = await createMarketAnalysisHandler(pool).acquire(ctx);
    expect((acquired.requiredGaps ?? []).length).toBeGreaterThan(0);
    expect(acquired.parts).toHaveLength(0);
  });

  it("板块可选个股坏行被剔除并记缺，必需齐全时仍产出分段", async () => {
    await putCache("all_boards_quote", [
      { code: "881155.TI", name: "银行", board_type: "industry", close: 100, prev_close: 99, turnover: 1, ret_1d: 1.01, as_of: "2026-12-02T10:03:00+08:00" },
    ]);
    // 可选来源：一条合法 + 一条跨日坏行
    await putCache("all_stocks_quote", [
      { code: "600000.SH", close: 11, prev_close: 10, ret_1d: 10, as_of: "2026-12-02T10:03:00+08:00" },
      { code: "000001.SZ", close: 9, prev_close: 10, ret_1d: -10, as_of: "2026-11-28T10:00:00+08:00" },
    ]);
    // 板块只带干净的沪深300报价（上一用例故意留了跨日坏行）
    await pool.query("DELETE FROM intraday_fetch_cache WHERE dataset_key='core_indices_quote' AND trade_date=$1::date", [tradeDate]);
    await putCache("core_indices_quote", [
      { code: "000300.SH", close: 3650, prev_close: 3640, as_of: "2026-12-02T10:03:00+08:00" },
    ]);

    const sectorCtx = { ...(ctx as object), runId: "999998", domain: "sector" } as never;
    const acquired = await createSectorAnalysisHandler(pool).acquire(sectorCtx);
    expect((acquired.gaps ?? []).some((gap) => /剔除/.test(gap))).toBe(true);
    expect(acquired.parts.length).toBeGreaterThan(0);
  });
});
