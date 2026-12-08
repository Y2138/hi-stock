// 大盘 Handler 的纯映射、时段闸门与盘中取数：只冻一份、段名稳定、未实现的盘中口径直接拒绝。
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { partsFromFacts } from "./market-handler.js";
import { registerAnalysisHandler, resetAnalysisHandlersForTest } from "./registry.js";
import { triggerAnalysisRun } from "./api-service.js";
import type { AnalysisTaskHandler } from "./types.js";

// 盘中取数替身：Handler 只经 DataAcquirer 取数，这里替掉外采，库只留缓存读写与租约的最小假池。
const intradaySource = vi.hoisted(() => ({
  quotes: [] as unknown[], bars: [] as unknown[], stocks: [] as unknown[], barFetches: 0,
  /** 个股快照取完后的回调：用来模拟分批限流拉取耗时时推进时钟。 */
  afterStockFetch: null as null | (() => void),
  /** 涨跌停池取数收到的依赖：凭据靠它从设置表读。 */
  limitPoolDeps: null as unknown,
}));
vi.mock("./market-datasets.js", () => ({
  createMarketDatasetFetchers: () => ({
    core_indices_quote: async () => ({
      payload: intradaySource.quotes, rowCount: intradaySource.quotes.length,
      coverage: {}, sourceChannel: "hithink",
    }),
    core_indices_30m: async () => {
      intradaySource.barFetches += 1;
      return { payload: intradaySource.bars, rowCount: intradaySource.bars.length, coverage: {}, sourceChannel: "hithink" };
    },
    all_stocks_quote: async () => {
      intradaySource.afterStockFetch?.();
      return { payload: intradaySource.stocks, rowCount: intradaySource.stocks.length, coverage: {}, sourceChannel: "hithink" };
    },
  }),
  fetchLimitPoolsIntraday: async (_tradeDate: string, deps: unknown) => {
    intradaySource.limitPoolDeps = deps ?? null;
    return { payload: [], rowCount: 0, coverage: { total: 0, fetched: 0 }, sourceChannel: "hithink" };
  },
}));

const facts = { facts: [{ code: "000001.SH", close: 3653.22 }], intraday: [{ code: "000001.SH", points: [] }],
  history: [[{ date: "2026-12-01" }]], breadth: { advancers: 1 }, structure: { limit_up: 1 },
  sectors: [{ code: "881155.TI" }], intraday_digest: [{ code: "000001.SH" }], market_turnover: 100,
  breadth_history: [{ date: "2026-12-01" }], structure_levels: [{ code: "000001.SH" }],
  observation_facts: [{ code: "000016.SH" }], sentiment: null };

describe("大盘 facts → 冻结分段", () => {
  it("段名稳定且齐全，重复映射同一份事实得到同一摘要输入", () => {
    const asOf = new Date("2026-12-02T07:45:00Z");
    const parts = partsFromFacts(facts, { messages: [] }, asOf);
    expect(parts.map((part) => part.partKey)).toEqual([
      "indices", "intraday", "history", "breadth", "structure", "sectors",
      "intraday_digest", "market_turnover", "breadth_history", "structure_levels",
      "observation_facts", "sentiment", "messages",
    ]);
    const again = partsFromFacts(facts, { messages: [] }, asOf);
    expect(JSON.stringify(again)).toBe(JSON.stringify(parts));
    expect(parts.every((part) => part.algoVersion === "market_handler@v1")).toBe(true);
  });

  it("空事实也产出完整段集合，不用缺省值冒充数据", () => {
    const parts = partsFromFacts({ facts: [], intraday: [], history: [], breadth: null,
      structure: null, sectors: [] }, [], new Date("2026-12-02T07:45:00Z"));
    expect(parts).toHaveLength(13);
    expect(parts.find((part) => part.partKey === "breadth")!.payload).toBeNull();
  });
});

describe("时段闸门", () => {
  it("未实现盘中的域被入口直接拒绝，不建运行", async () => {
    // 按域开关默认关闭，先显式开启这个域再验时段闸门
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    resetAnalysisHandlersForTest();
    const fake: AnalysisTaskHandler = {
      domain: "market",
      supportsPhase: (phase) => phase !== "intraday",
      async acquire() { throw new Error("不应执行"); },
      async process(input) { return input; },
      async assemble() { return { promptRefs: [], payload: {} }; },
      async execute() { return {}; },
      async commit() { return { outcome: "complete" }; },
    };
    registerAnalysisHandler("market", () => fake);
    const writes: string[] = [];
    const pool = { query: async (sql: string) => { writes.push(sql); return { rows: [] }; } } as never;
    await expect(triggerAnalysisRun(pool, "market", { mode: "intraday" }))
      .rejects.toMatchObject({ code: "PHASE_NOT_SUPPORTED" });
    expect(writes.some((sql) => sql.includes("INSERT INTO job_run"))).toBe(false);
    resetAnalysisHandlersForTest();
  });
  afterEach(() => { vi.unstubAllEnvs(); });
});

describe("盘中派生口径", () => {
  it("广度只按拿到报价的个股算，中位数与超3%家数可复算", async () => {
    const { deriveBreadth } = await import("./market-handler.js");
    const breadth = deriveBreadth([
      { close: 11, prev_close: 10 }, { close: 9, prev_close: 10 },
      { close: 10, prev_close: 10 }, { close: 12, prev_close: 10 },
      { close: 10, prev_close: null },
    ], "2026-12-02")!;
    expect(breadth.advancers).toBe(2);
    expect(breadth.decliners).toBe(1);
    expect(breadth.flat).toBe(1);
    expect(breadth.comparable).toBe(4);
    expect(breadth.missing).toBe(1);
    // 收益率 +10%、−10%、0、+20%：中位数取中间两值均值 = 5%
    expect(breadth.up_over_3pct).toBe(2);
    expect(breadth.down_over_3pct).toBe(1);
    expect(breadth.median_return_pct).toBe(5);
  });

  it("没有可比报价时返回 null，不用 0 冒充", async () => {
    const { deriveBreadth } = await import("./market-handler.js");
    expect(deriveBreadth([{ close: 10, prev_close: null }], "2026-12-02")).toBeNull();
  });

  it("30m 按指数分组、按时间排序，引用可回查", async () => {
    const { segmentsFrom30m } = await import("./market-handler.js");
    const segments = segmentsFrom30m([
      { code: "000001.SH", time: "2026-12-02 10:30", open: 1, high: 2, low: 1, close: 2, volume: 1, turnover: 2 },
      { code: "000001.SH", time: "2026-12-02 10:00", open: 1, high: 2, low: 1, close: 1.5, volume: 1, turnover: 2 },
    ]);
    expect(segments).toHaveLength(1);
    expect(segments[0]!.points.map((point) => point.time)).toEqual(["2026-12-02 10:00", "2026-12-02 10:30"]);
    expect(segments[0]!.points[0]!.ref).toContain("intraday:000001.SH:");
  });

  it("午休缓存延到 13:00，其他时段 4 分钟且不越 15:00", async () => {
    const { intradayCacheExpiry } = await import("./market-handler.js");
    expect(intradayCacheExpiry(new Date("2026-12-02T11:45:00+08:00")).toISOString())
      .toBe("2026-12-02T05:00:00.000Z");
    expect(intradayCacheExpiry(new Date("2026-12-02T10:00:00+08:00")).toISOString())
      .toBe("2026-12-02T02:04:00.000Z");
    expect(intradayCacheExpiry(new Date("2026-12-02T14:58:00+08:00")).toISOString())
      .toBe("2026-12-02T07:00:00.000Z");
  });
});

/** DataAcquirer 会用到的最小库替身：缓存未命中、抢到租约、落一行缓存。 */
function intradayPool() {
  return {
    query: async (sql: string) => {
      if (sql.includes("FROM intraday_fetch_cache")) {
        return { rows: sql.includes("max(id)") ? [{ id: null }] : [] };
      }
      if (sql.includes("INSERT INTO intraday_fetch_cache")) return { rows: [{ id: "1" }] };
      throw new Error(`未预期的查询：${sql.slice(0, 40)}`);
    },
    connect: async () => ({
      query: async (sql: string) => ({ rows: sql.includes("pg_try_advisory_lock") ? [{ ok: true }] : [] }),
      release: () => {},
    }),
  } as never;
}

const INTRADAY_DAY = "2026-12-08";
const indexQuote = (code: string, at: string) => ({
  code, open: 3600, high: 3640, low: 3590, close: 3630, prev_close: 3590, volume: 1, turnover: 1,
  as_of: `${INTRADAY_DAY}T${at}+08:00`,
});
const bar30m = (code: string, at: string) => ({
  code, time: `${INTRADAY_DAY}T${at}+08:00`, open: 1, high: 2, low: 0.5, close: 1.5, volume: 1, turnover: 2,
});
const stockQuote = (code: string, at: string) => ({
  code, close: 10, prev_close: 9.5, turnover: 100, as_of: `${INTRADAY_DAY}T${at}+08:00`,
});

/** 时钟可以固定，也可以在取数过程中推进（模拟分批限流拉取耗时）。 */
async function acquireIntraday(clock: string | (() => Date)) {
  const { createMarketAnalysisHandler } = await import("./market-handler.js");
  const now = typeof clock === "string" ? () => new Date(`${INTRADAY_DAY}T${clock}+08:00`) : clock;
  return createMarketAnalysisHandler(intradayPool()).acquire({
    runId: "900001", domain: "market", tradeDate: INTRADAY_DAY, forDate: INTRADAY_DAY, sessionPhase: "intraday",
    analysisAt: now(), scopeKey: "global", sideEffectPolicy: "none", protocol: "analysis_pipeline.v1",
    formal: false, forceRefresh: false, cacheExpiresAt: null, now,
  } as never);
}

describe("盘中取数：已完成的 30m 加取数时点快照", () => {
  beforeEach(() => {
    intradaySource.quotes = [];
    intradaySource.bars = [];
    intradaySource.stocks = [];
    intradaySource.barFetches = 0;
    intradaySource.afterStockFetch = null;
    intradaySource.limitPoolDeps = null;
  });

  it("10:50 取到当日多根已完成的 30m：通过时点门禁，按指数分时段", async () => {
    intradaySource.quotes = [indexQuote("000001.SH", "10:50:00"), indexQuote("000300.SH", "10:50:00")];
    intradaySource.bars = [
      bar30m("000001.SH", "10:00:00"), bar30m("000001.SH", "10:30:00"),
      bar30m("000300.SH", "10:00:00"), bar30m("000300.SH", "10:30:00"),
    ];
    const acquired = await acquireIntraday("10:50:14");
    expect(acquired.requiredGaps).toEqual([]);
    expect(acquired.gaps.filter((gap) => /30m/u.test(gap))).toEqual([]);
    const intraday = acquired.parts.find((part) => part.partKey === "intraday")!;
    expect((intraday.payload as Array<{ points: unknown[] }>).map((segment) => segment.points.length)).toEqual([2, 2]);
    expect(intraday.asOf.toISOString()).toBe("2026-12-08T02:30:00.000Z");
    expect(acquired.asOf.toISOString()).toBe("2026-12-08T02:50:00.000Z");
    // 涨跌停池要带着连接取数，否则读不到设置表里的凭据，会被误记成 Key 未配置
    expect(intradaySource.limitPoolDeps).toHaveProperty("db");
  });

  it("09:45 当天还没有已完成的 30m：只按取数时点快照继续，30m 记缺项不拒绝", async () => {
    intradaySource.quotes = [indexQuote("000001.SH", "09:45:00"), indexQuote("000300.SH", "09:45:00")];
    const { first30mEndAt } = await import("./market-handler.js");
    expect(first30mEndAt(INTRADAY_DAY).toISOString()).toBe("2026-12-08T02:00:00.000Z");
    const acquired = await acquireIntraday("09:45:00");
    // 第一根收线前没有已完成区间可取：不外采 30m，也不拿它拦运行
    expect(intradaySource.barFetches).toBe(0);
    expect(acquired.requiredGaps).toEqual([]);
    expect(acquired.gaps).toContain("当日尚无已完成的 30m 区间：本次只按取数时点快照分析");
    expect((acquired.parts.find((part) => part.partKey === "indices")!.payload as unknown[]).length).toBe(2);
    expect(acquired.parts.find((part) => part.partKey === "intraday")!.payload).toEqual([]);
  });

  it("10:35 当天 30m 取不到：仍是必需项，拒绝继续", async () => {
    intradaySource.quotes = [indexQuote("000001.SH", "10:35:00"), indexQuote("000300.SH", "10:35:00")];
    await expect(acquireIntraday("10:35:00")).rejects.toMatchObject({ code: "MISSING_ASOF" });
  });

  it("全市场快照拉了 80 多秒：后取到的批次按校验时刻判，不算未来数据", async () => {
    // 13:03:14 开始取数，指数快照与上午四根 30m 很快到手；个股快照 13:04:39 才取完，末批时点是 13:04:36
    let clock = new Date(`${INTRADAY_DAY}T13:03:14+08:00`);
    intradaySource.quotes = [indexQuote("000001.SH", "13:03:16"), indexQuote("000300.SH", "13:03:16")];
    intradaySource.bars = ["10:00:00", "10:30:00", "11:00:00", "11:30:00"]
      .flatMap((at) => [bar30m("000001.SH", at), bar30m("000300.SH", at)]);
    intradaySource.stocks = [stockQuote("600000.SH", "13:04:36"), stockQuote("000001.SZ", "13:03:15")];
    intradaySource.afterStockFetch = () => { clock = new Date(`${INTRADAY_DAY}T13:04:39+08:00`); };
    const acquired = await acquireIntraday(() => clock);
    expect(acquired.gaps.filter((gap) => /剔除|快照缺失/u.test(gap))).toEqual([]);
    expect(acquired.asOf.toISOString()).toBe("2026-12-08T05:04:36.000Z");
    expect(acquired.parts.find((part) => part.partKey === "breadth")!.rowCount).toBe(2);
  });

  it("30m 取完之后全市场快照还在拉：序列是否停更按 30m 取数时点判，不按校验时刻", async () => {
    // 13:29:50 取数，30m 停在上午最后一根 11:30；个股快照 13:31:10 才取完，那时 13:30 已收线
    let clock = new Date(`${INTRADAY_DAY}T13:29:50+08:00`);
    intradaySource.quotes = [indexQuote("000001.SH", "13:29:52"), indexQuote("000300.SH", "13:29:52")];
    intradaySource.bars = ["10:00:00", "10:30:00", "11:00:00", "11:30:00"]
      .flatMap((at) => [bar30m("000001.SH", at), bar30m("000300.SH", at)]);
    intradaySource.stocks = [stockQuote("600000.SH", "13:31:08")];
    intradaySource.afterStockFetch = () => { clock = new Date(`${INTRADAY_DAY}T13:31:10+08:00`); };
    const acquired = await acquireIntraday(() => clock);
    expect(acquired.asOf.toISOString()).toBe("2026-12-08T05:31:08.000Z");
  });
});
