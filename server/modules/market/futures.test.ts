// 期货独立页读模型契约（离线，假池）：view=tab 的区间日线、主连映射、品种仓单与库存。
// 核对点：区间是日期而非固定根数、先滤区间再限量并明示截断；同品种主连与真实合约日线各自独立、
// 仓单同组且保留原来源合约；结算缺席不拿收盘替代、空串不变零；库存失败不抹掉其它块；
// 未知合约 404、非法参数 400；全程只读。样本为合成数据。

import { describe, expect, it } from "vitest";
import type pg from "pg";
import { parseFuturesRange, readFuturesTab } from "./futures-read.js";
import { futuresRoutes } from "./futures-routes.js";

const MAIN = "CUZL.SHF";
const REAL = "CU2601.SHF";
const MAIN_ID = "11";
const REAL_ID = "12";
/** 样本日线是 09-02、10-09、11-20、12-01、12-02：这个区间正好留下中间三根。 */
const RANGE = new URLSearchParams("start=2026-09-03&end=2026-12-01&limit=3");
const TRUNCATING = new URLSearchParams("start=2026-09-03&end=2026-12-01&limit=2");

/** 同步取一次函数抛出的 HTTP 状态码；没抛就是 null。 */
function statusOf(run: () => unknown): number | null {
  try { run(); return null; } catch (error) { return (error as { httpStatus?: number }).httpStatus ?? -1; }
}

type Row = Record<string, unknown>;

function contractRow(code: string, id: string, overrides: Row = {}): Row {
  const listed = !code.endsWith("ZL.SHF");
  return {
    instrument_id: id, code, name: listed ? "铜2601" : "沪铜主连", exchange: "SHFE", commodity_code: "CU",
    contract_kind: listed ? "listed" : "main_continuous", contract_month: listed ? "202601" : null,
    multiplier: "5", tick_size: "10", price_unit: "元（人民币）/吨", trade_unit: "吨/手", currency: null,
    last_trade_date: listed ? "2026-01-15" : null, listed_date: null, end_date: null,
    external_code: code, source: "hithink_futures", latest_bar_date: "2026-12-02", ...overrides,
  };
}

/** 同一品种：主连与真实合约各有一组日线，数值列按 pg 的 numeric 字符串给。 */
function barRows(instrumentId: string, prefix: number): Row[] {
  const days = ["2026-09-02", "2026-10-09", "2026-11-20", "2026-12-01", "2026-12-02"];
  return days.map((day, index) => ({
    bar_date: day, open: String(prefix + index), high: String(prefix + index + 5), low: String(prefix + index - 5),
    close: String(prefix + index + 1), volume: String(1000 + index), turnover: null, adjustment: "none",
    channel: "hithink_futures", fetched_at: new Date("2026-12-02T18:10:00+08:00"),
    settlement: instrumentId === REAL_ID ? "" : null, prev_settlement: null, open_interest: "",
  }));
}

interface Options {
  contracts?: Row[];
  bars?: Record<string, Row[]>;
  coverage?: Row[];
  rolls?: Row[];
  receipts?: Row[];
  series?: Row[];
  observations?: Row[];
  fail?: RegExp;
}

function fakeDb(options: Options = {}) {
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    queries.push({ sql, params });
    if (options.fail && options.fail.test(sql)) throw new Error("connect ECONNREFUSED 127.0.0.1:5432");
    if (sql.includes("FROM market_instrument i JOIN market_futures_contract c")) {
      return { rows: (options.contracts ?? []).filter((row) => row.code === params[0]), rowCount: 1 };
    }
    if (sql.includes("FROM futures_sync_coverage")) return { rows: options.coverage ?? [], rowCount: (options.coverage ?? []).length };
    if (sql.includes("FROM market_bar b LEFT JOIN market_futures_daily_detail")) {
      const [id, start, end, limit] = params as [string, string | null, string | null, number];
      const rows = (options.bars?.[id] ?? [])
        .filter((row) => (!start || row.bar_date >= start) && (!end || row.bar_date <= end))
        .sort((a, b) => String(b.bar_date).localeCompare(String(a.bar_date)))
        .slice(0, limit);
      return { rows, rowCount: rows.length };
    }
    if (sql.includes("SELECT count(*)::text AS n FROM market_bar")) {
      const [id, start, end] = params as [string, string | null, string | null];
      const n = (options.bars?.[id] ?? []).filter((row) => (!start || row.bar_date >= start) && (!end || row.bar_date <= end)).length;
      return { rows: [{ n: String(n) }], rowCount: 1 };
    }
    if (sql.includes("FROM market_futures_roll r")) {
      const [id, start, end, limit] = params as [string, string | null, string | null, number];
      const column = sql.includes("r.continuous_instrument_id = $1") ? "continuous_id" : "underlying_id";
      const rows = (options.rolls ?? [])
        .filter((row) => row[column] === id && (!start || row.trade_date >= start) && (!end || row.trade_date <= end))
        .sort((a, b) => String(b.trade_date).localeCompare(String(a.trade_date)) || String(a.method_code).localeCompare(String(b.method_code)))
        .slice(0, limit);
      return { rows, rowCount: rows.length };
    }
    if (sql.includes("FROM futures_receipt_observation")) {
      const [product, start, end, limit] = params as [string, string | null, string | null, number];
      const rows = (options.receipts ?? [])
        .filter((row) => row.product_code === product && (!start || row.report_date >= start) && (!end || row.report_date <= end))
        .sort((a, b) => String(b.report_date).localeCompare(String(a.report_date)))
        .slice(0, limit);
      return { rows, rowCount: rows.length };
    }
    if (sql.includes("WHERE active AND commodity_code = $1 AND metric_code = $2")) {
      return { rows: (options.series ?? []).filter((row) => row.commodity_code === params[0]), rowCount: 1 };
    }
    if (sql.includes("FROM market_factor_series")) {
      return { rows: (options.series ?? []).map(({ commodity_code: _drop, ...rest }) => rest), rowCount: (options.series ?? []).length };
    }
    if (sql.includes("WITH ranked AS")) {
      const [, start, end] = params as [string, string | null, string | null, string[]];
      const rows = (options.observations ?? [])
        .filter((row) => (!start || row.period_end >= start) && (!end || row.period_end <= end))
        .sort((a, b) => String(a.period_end).localeCompare(String(b.period_end)));
      return { rows, rowCount: rows.length };
    }
    throw new Error(`unexpected query: ${sql.slice(0, 100)}`);
  };
  return { db: { query } as unknown as pg.Pool, queries };
}

const CONTRACTS = [contractRow(MAIN, MAIN_ID), contractRow(REAL, REAL_ID, { source: "hithink_futures" })];
const BARS: Record<string, Row[]> = { [MAIN_ID]: barRows(MAIN_ID, 73000), [REAL_ID]: barRows(REAL_ID, 74000) };
const COVERAGE: Row[] = [
  { target_date: "2026-12-02", dataset: "daily", status: "ok", expected_count: 12, written_count: 12, latest_date: "2026-12-02", source: "hithink_futures", gaps: [] },
  { target_date: "2026-12-02", dataset: "settlement", status: "unsupported", expected_count: 12, written_count: 0, latest_date: null, source: "hithink_futures", gaps: ["日K接口不提供结算价；未用收盘替代"] },
];
const ROLLS: Row[] = [
  { trade_date: "2026-11-02", continuous_id: MAIN_ID, underlying_id: REAL_ID, continuous_code: MAIN, underlying_code: REAL, method_code: "a_method", roll_reason: null, adjustment_factor: "1", source: "hithink_futures", fetched_at: "2026-12-02 18:10:00+08" },
  { trade_date: "2026-10-12", continuous_id: MAIN_ID, underlying_id: "13", continuous_code: MAIN, underlying_code: "CU2512.SHF", method_code: "a_method", roll_reason: null, adjustment_factor: "1", source: "hithink_futures", fetched_at: null },
  { trade_date: "2026-10-12", continuous_id: MAIN_ID, underlying_id: "13", continuous_code: MAIN, underlying_code: "CU2512.SHF", method_code: "b_method", roll_reason: "另一方法", adjustment_factor: "2", source: "legacy", fetched_at: null },
  { trade_date: "2026-08-03", continuous_id: MAIN_ID, underlying_id: "13", continuous_code: MAIN, underlying_code: "CU2512.SHF", method_code: "a_method", roll_reason: null, adjustment_factor: "1", source: "hithink_futures", fetched_at: null },
];
const RECEIPTS: Row[] = [
  { product_code: "CU", report_date: "2026-12-02", external_code: "CU2601.SHF", amount: "1200", amount_change: "-50", equivalent_lots: null, source: "hithink_futures", unit: null, published_at: null, fetched_at: "2026-12-02 18:12:00+08" },
  { product_code: "CU", report_date: "2026-12-01", external_code: "CU2601.SHF", amount: "1250", amount_change: "", equivalent_lots: null, source: "hithink_futures", unit: null, published_at: null, fetched_at: "2026-12-01 18:12:00+08" },
];
const SERIES: Row[] = [{
  series_code: "shfe.cu.inventory.total", commodity_code: "CU", market: "SHFE", metric_code: "inventory",
  frequency: "weekly", unit: "吨", source: "shfe_official", revision_policy: "revisable",
}];
const OBSERVATIONS: Row[] = [
  { series_code: "shfe.cu.inventory.total", period_end: "2026-11-20", value: 68000, published_at: "2026-11-20T16:00:00", revision_no: 1, synthetic: false },
  { series_code: "shfe.cu.inventory.total", period_end: "2026-11-13", value: 71000, published_at: "2026-11-13T16:00:00", revision_no: 0, synthetic: false },
  { series_code: "shfe.cu.inventory.total", period_end: "2026-10-09", value: 76000, published_at: "2026-10-09T16:00:00", revision_no: 0, synthetic: true },
];

describe("期货独立页 · 参数与身份", () => {
  it("区间是日期：默认 limit，非法日期、倒序与越界 limit 都是 400", () => {
    expect(parseFuturesRange(new URLSearchParams(""))).toEqual({ start: null, end: null, limit: 400 });
    expect(parseFuturesRange(RANGE)).toEqual({ start: "2026-09-03", end: "2026-12-01", limit: 3 });
    for (const bad of ["start=2026-02-30", "start=2026/01/01", "start=2026-13-01", "start=20261201"]) {
      expect(statusOf(() => parseFuturesRange(new URLSearchParams(bad))), bad).toBe(400);
    }
    expect(statusOf(() => parseFuturesRange(new URLSearchParams("start=2026-12-02&end=2026-12-01")))).toBe(400);
    for (const bad of ["limit=0", "limit=1001", "limit=1.5", "limit=abc"]) {
      expect(statusOf(() => parseFuturesRange(new URLSearchParams(bad))), bad).toBe(400);
    }
  });

  it("未知合约 404；代码按原样精确匹配，不改选别的合约", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS });
    await expect(readFuturesTab(db, "cuzl.shf", RANGE)).rejects.toMatchObject({ httpStatus: 404 });
    await expect(readFuturesTab(db, "CU9999.SHF", RANGE)).rejects.toMatchObject({ httpStatus: 404 });
    expect(queries.map((item) => item.params[0])).toEqual(["cuzl.shf", "CU9999.SHF"]);
  });
});

describe("期货独立页 · 日线区间", () => {
  it("按日期先滤区间再限量，升序返回并明示截断与区间内总数", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS, bars: BARS });
    const view = await readFuturesTab(db, MAIN, TRUNCATING);
    expect(view.bars).toMatchObject({
      state: "ok", order: "asc", returned: 2, truncated: true, total_in_range: 3, settlement: "missing",
    });
    expect(view.bars.items.map((item) => item.bar_date)).toEqual(["2026-11-20", "2026-12-01"]);
    expect(view.bars.items[0]).toMatchObject({
      open: 73002, high: 73007, low: 72997, close: 73003, volume: 1002, turnover: null, open_interest: null,
      settlement: null, prev_settlement: null, adjustment: "none", channel: "hithink_futures",
      fetched_at: "2026-12-02T10:10:00.000Z",
    });
    // 区间外（09-02、12-02）的两根不进结果；限量多取一行用于判断截断
    expect(view.bars.items.some((item) => item.bar_date === "2026-09-02" || item.bar_date === "2026-12-02")).toBe(false);
    const barsSql = queries.find((item) => item.sql.includes("FROM market_bar b LEFT JOIN market_futures_daily_detail"))!;
    expect(barsSql.params).toEqual([MAIN_ID, "2026-09-03", "2026-12-01", 3]);
    // 截断时才补一次区间总数，且与日线用同一组区间参数
    const countSql = queries.find((item) => item.sql.includes("SELECT count(*)::text AS n FROM market_bar"))!;
    expect(countSql.params).toEqual([MAIN_ID, "2026-09-03", "2026-12-01"]);
    // 不带区间时起止占位仍在，传 NULL：参数位置不随区间有无变化
    const open = fakeDb({ contracts: CONTRACTS, bars: BARS });
    const openView = await readFuturesTab(open.db, MAIN, new URLSearchParams("limit=3"));
    expect(open.queries.find((item) => item.sql.includes("FROM market_bar b LEFT JOIN market_futures_daily_detail"))!.params)
      .toEqual([MAIN_ID, null, null, 4]);
    expect(openView.bars).toMatchObject({ returned: 3, truncated: true, total_in_range: 5 });
    expect(openView.bars.items.map((item) => item.bar_date)).toEqual(["2026-11-20", "2026-12-01", "2026-12-02"]);
    expect(barsSql.sql).toContain("($2::date IS NULL OR b.bar_date >= $2::date) AND ($3::date IS NULL OR b.bar_date <= $3::date)");
    expect(barsSql.sql.indexOf("b.bar_date <=")).toBeLessThan(barsSql.sql.indexOf("LIMIT $4"));
    // 不用 A 股日历补期货缺口
    expect(queries.map((item) => item.sql).join("\n")).not.toContain("market_trading_day");
  });

  it("同品种主连与真实合约各自日线独立；仓单按品种取且保留原来源合约", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS, bars: BARS, receipts: RECEIPTS, rolls: ROLLS });
    const main = await readFuturesTab(db, MAIN, new URLSearchParams("limit=5"));
    const real = await readFuturesTab(db, REAL, new URLSearchParams("limit=5"));
    expect(main.bars.items.at(-1)?.close).toBe(73005);
    expect(real.bars.items.at(-1)?.close).toBe(74005);
    expect(main.contract).toMatchObject({
      code: MAIN, commodity_code: "CU", contract_kind: "main_continuous", contract_month: null,
      multiplier: 5, tick_size: 10, price_unit: "元（人民币）/吨", trade_unit: "吨/手", latest_bar_date: "2026-12-02",
    });
    // 两个合约的仓单是同一组品种数据，原来源合约照实保留；同日多来源不求和
    expect(main.product_receipts.items).toEqual(real.product_receipts.items);
    expect(main.product_receipts.items.map((item) => item.external_code)).toEqual(["CU2601.SHF", "CU2601.SHF"]);
    expect(main.product_receipts).toMatchObject({ product_code: "CU", state: "ok", latest_report_date: "2026-12-02" });
    // 空串不是 0：变化量缺失保持 null
    expect(main.product_receipts.items[1]?.amount_change).toBeNull();
    const receiptParams = queries.filter((item) => item.sql.includes("FROM futures_receipt_observation")).map((item) => item.params[0]);
    expect(receiptParams).toEqual(["CU", "CU"]);
  });

  it("结算与前结算独立成列：空串仍是缺值，不拿收盘替代", async () => {
    const { db } = fakeDb({ contracts: CONTRACTS, bars: BARS });
    const view = await readFuturesTab(db, REAL, new URLSearchParams("limit=2"));
    expect(view.bars.settlement).toBe("missing");
    for (const item of view.bars.items) {
      expect(item.settlement).toBeNull();
      expect(item.prev_settlement).toBeNull();
      expect(item.open_interest).toBeNull();
    }
    const withSettlement = fakeDb({
      contracts: CONTRACTS,
      bars: { [REAL_ID]: [{ ...barRows(REAL_ID, 74000)[2]!, settlement: "74010.5", prev_settlement: "74000" }] },
    });
    expect((await readFuturesTab(withSettlement.db, REAL, RANGE)).bars).toMatchObject({
      settlement: "available", returned: 1,
      items: [{ bar_date: "2026-11-20", settlement: 74010.5, prev_settlement: 74000, close: 74003 }],
    });
  });

  it("已知合约没有日线：可读的空区块，不是错误；覆盖水位照实给", async () => {
    const { db } = fakeDb({ contracts: CONTRACTS, coverage: COVERAGE });
    const view = await readFuturesTab(db, MAIN, RANGE);
    expect(view.bars).toMatchObject({ state: "empty", items: [], returned: 0, truncated: false, total_in_range: null });
    expect(view.coverage).toEqual({
      target_date: "2026-12-02",
      rows: [
        { dataset: "daily", status: "ok", expected_count: 12, written_count: 12, latest_date: "2026-12-02", source: "hithink_futures", gaps: [] },
        { dataset: "settlement", status: "unsupported", expected_count: 12, written_count: 0, latest_date: null, source: "hithink_futures", gaps: ["日K接口不提供结算价；未用收盘替代"] },
      ],
    });
    // 没有截断就不再多查一次区间总数
    const untruncated = fakeDb({ contracts: CONTRACTS, bars: BARS });
    const full = await readFuturesTab(untruncated.db, MAIN, new URLSearchParams("limit=50"));
    expect(full.bars).toMatchObject({ truncated: false, returned: 5, total_in_range: null });
    expect(untruncated.queries.some((item) => item.sql.includes("SELECT count(*)::text AS n FROM market_bar"))).toBe(false);
  });
});

describe("期货独立页 · 映射、库存与互不遮挡", () => {
  it("主连按记录列出每天对应的真实合约，只报告观察到的变化，不推断任期", async () => {
    const { db } = fakeDb({ contracts: CONTRACTS, rolls: ROLLS });
    const view = await readFuturesTab(db, MAIN, new URLSearchParams("start=2026-09-01&limit=10"));
    expect(view.mapping).toMatchObject({
      state: "ok", direction: "continuous", returned: 3, truncated: false,
      distinct_underlyings: 2, first_date: "2026-10-12", last_date: "2026-11-02",
      changes: [{ trade_date: "2026-11-02", from_code: "CU2512.SHF", to_code: REAL }],
    });
    // 同一天多套方法：每天只按方法码序取第一条用于观察
    expect(view.mapping.items.find((item) => item.trade_date === "2026-10-12")?.method_code).toBe("a_method");
    expect(view.mapping.items[0]).toMatchObject({
      continuous_code: MAIN, underlying_code: REAL, method_code: "a_method", adjustment_factor: 1,
      source: "hithink_futures", fetched_at: "2026-12-02T10:10:00.000Z",
    });
  });

  it("真实合约反查引用它的连续合约", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS, rolls: ROLLS });
    const view = await readFuturesTab(db, REAL, new URLSearchParams("limit=10"));
    expect(view.mapping).toMatchObject({ state: "ok", direction: "underlying", returned: 1 });
    expect(view.mapping.items[0]).toMatchObject({ trade_date: "2026-11-02", continuous_code: MAIN, underlying_code: REAL });
    const rollSql = queries.find((item) => item.sql.includes("FROM market_futures_roll r"))!;
    expect(rollSql.sql).toContain("r.underlying_instrument_id = $1::bigint");
    expect(rollSql.params[0]).toBe(REAL_ID);
  });

  it("库存按品种找已接入的序列，按点时口径返回并标出断档；不在代码里硬编码品种", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS, series: SERIES, observations: OBSERVATIONS });
    const view = await readFuturesTab(db, REAL, new URLSearchParams("limit=10"));
    expect(view.product_inventory.state).toBe("ok");
    expect(view.product_inventory.series).toMatchObject({
      series_code: "shfe.cu.inventory.total", unit: "吨", frequency: "weekly", source: "shfe_official", revision_policy: "revisable",
      latest_period: "2026-11-20", latest_value: 68000, returned: 3, truncated: false,
      breaks: [{ from: "2026-10-09", to: "2026-11-13" }],
    });
    // 报告期升序返回，与宏观因子的点时读法一致
    expect(view.product_inventory.series?.observations.map((item) => item.period_end))
      .toEqual(["2026-10-09", "2026-11-13", "2026-11-20"]);
    const lookup = queries.find((item) => item.sql.includes("WHERE active AND commodity_code = $1 AND metric_code = $2"))!;
    expect(lookup.params).toEqual(["CU", "inventory"]);
    // 没有截断就不多查总数；区间参数原样传给点时口径
    const ranked = queries.find((item) => item.sql.includes("WITH ranked AS"))!;
    expect(ranked.params.slice(1, 3)).toEqual([null, null]);
  });

  it("库存序列截断时保留最新的一段并明示；没有序列或没有记录都是空，不是错误", async () => {
    const { db } = fakeDb({ contracts: CONTRACTS, series: SERIES, observations: OBSERVATIONS });
    const view = await readFuturesTab(db, REAL, new URLSearchParams("limit=2"));
    expect(view.product_inventory.series).toMatchObject({
      returned: 2, truncated: true, latest_period: "2026-11-20",
      observations: [{ period_end: "2026-11-13" }, { period_end: "2026-11-20" }],
    });
    const none = await readFuturesTab(fakeDb({ contracts: CONTRACTS }).db, REAL, RANGE);
    expect(none.product_inventory).toEqual({ state: "empty", message: "该品种没有已接入的总库存序列。", series: null });
    const outOfRange = await readFuturesTab(
      fakeDb({ contracts: CONTRACTS, series: SERIES, observations: OBSERVATIONS }).db, REAL,
      new URLSearchParams("start=2027-01-01&end=2027-02-01"),
    );
    expect(outOfRange.product_inventory.state).toBe("empty");
  });

  it("库存读取失败只影响库存区：K 线、映射、仓单与水位照常", async () => {
    const { db } = fakeDb({ contracts: CONTRACTS, bars: BARS, rolls: ROLLS, receipts: RECEIPTS, coverage: COVERAGE, fail: /market_factor_series/ });
    const view = await readFuturesTab(db, MAIN, RANGE);
    expect(view.product_inventory).toEqual({ state: "error", message: "库存读取失败，可稍后重试", series: null });
    expect(view.bars.state).toBe("ok");
    expect(view.mapping.state).toBe("ok");
    expect(view.product_receipts.state).toBe("ok");
    expect(view.coverage?.target_date).toBe("2026-12-02");
    expect(JSON.stringify(view)).not.toContain("ECONNREFUSED");
  });

  it("仓单读取失败只影响仓单区；日线失败不抹掉映射与库存", async () => {
    const receipts = await readFuturesTab(
      fakeDb({ contracts: CONTRACTS, bars: BARS, rolls: ROLLS, series: SERIES, observations: OBSERVATIONS, fail: /futures_receipt_observation/ }).db,
      MAIN, RANGE,
    );
    expect(receipts.product_receipts).toMatchObject({ state: "error", message: "仓单读取失败，可稍后重试", items: [] });
    expect(receipts.product_inventory.state).toBe("ok");
    const bars = await readFuturesTab(
      fakeDb({ contracts: CONTRACTS, rolls: ROLLS, series: SERIES, observations: OBSERVATIONS, fail: /FROM market_bar b LEFT JOIN/ }).db,
      MAIN, RANGE,
    );
    expect(bars.bars).toMatchObject({ state: "error", message: "日线读取失败，可稍后重试", items: [] });
    expect(bars.mapping.state).toBe("ok");
    expect(bars.product_inventory.state).toBe("ok");
  });

  it("全程只读：没有写 SQL，也不碰合约目录以外的采集状态", async () => {
    const { db, queries } = fakeDb({ contracts: CONTRACTS, bars: BARS, rolls: ROLLS, receipts: RECEIPTS, coverage: COVERAGE, series: SERIES, observations: OBSERVATIONS });
    await readFuturesTab(db, MAIN, RANGE);
    const all = queries.map((item) => item.sql).join("\n");
    expect(all).not.toMatch(/\b(INSERT|UPDATE|DELETE|TRUNCATE)\b/u);
    for (const sql of queries.map((item) => item.sql)) {
      expect(/^\s*(SELECT|WITH)\b/u.test(sql), sql.slice(0, 60)).toBe(true);
    }
  });
});

// 期货只读路由契约（离线，假池）：默认 detail 保留旧响应并附合约元数据（公共行情抽屉在用）；
// view=tab 才走独立页分区投影；非法 view 与非法区间在查库前就以 400 拒绝。

function detailStatus(promise: Promise<unknown>): Promise<number | null> {
  return promise.then(() => null, (error: { httpStatus?: number }) => error.httpStatus ?? -1);
}

function fakePool() {
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    queries.push({ sql, params });
    if (sql.includes("FROM market_instrument WHERE code")) {
      return { rows: [{ id: "2924398", code: "CUZL.SHF", name: "沪铜主连" }], rowCount: 1 };
    }
    // 独立页投影按代码一次读出合约身份与主键
    if (sql.includes("JOIN market_futures_contract c")) {
      return { rows: [{ instrument_id: "2924398", code: "CUZL.SHF", name: "沪铜主连", exchange: "SHFE", commodity_code: "CU", contract_kind: "main_continuous", contract_month: null, multiplier: "5", tick_size: "10", price_unit: "元（人民币）/吨", trade_unit: "吨/手", currency: null, last_trade_date: null, listed_date: null, end_date: null, external_code: "CUZL.SHF", source: "hithink_futures", latest_bar_date: "2026-12-02" }], rowCount: 1 };
    }
    if (sql.includes("FROM market_futures_contract WHERE instrument_id")) {
      return { rows: [{ commodity_code: "CU", contract_kind: "main_continuous", contract_month: null, exchange: "SHFE", price_unit: "元（人民币）/吨", trade_unit: "吨/手", multiplier: "5", tick_size: "10", last_trade_date: null, source: "hithink_futures" }], rowCount: 1 };
    }
    if (sql.includes("FROM market_bar b LEFT JOIN market_futures_daily_detail")) return { rows: [{ bar_date: "2026-12-02", close: "93470" }], rowCount: 1 };
    if (sql.includes("FROM market_futures_roll r")) return { rows: [{ trade_date: "2026-12-02", underlying_code: "CU2701.SHF" }], rowCount: 1 };
    if (sql.includes("FROM futures_receipt_observation WHERE external_code")) return { rows: [], rowCount: 0 };
    return { rows: [], rowCount: 0 };
  };
  return { pool: { query } as unknown as pg.Pool, queries };
}

describe("期货路由 · 默认响应与独立页投影", () => {
  it("默认 detail 保留旧字段与旧 receipts 语义，只追加合约元数据", async () => {
    const { pool, queries } = fakePool();
    const res = (await futuresRoutes.detail({ pool, params: { code: "CUZL.SHF" }, query: new URLSearchParams("limit=120") })) as { data: Record<string, unknown> };
    expect(Object.keys(res.data).sort()).toEqual(["bars", "contract", "instrument", "mapping", "receipts"]);
    expect(res.data.instrument).toEqual({ id: "2924398", code: "CUZL.SHF", name: "沪铜主连" });
    expect(res.data.contract).toMatchObject({ commodity_code: "CU", price_unit: "元（人民币）/吨" });
    // 旧 receipts 仍按代码等值查询，不改成品种口径
    expect(queries.some((item) => item.sql.includes("FROM futures_receipt_observation WHERE external_code=$1"))).toBe(true);
    // 旧路径不接受 view 之外的区间参数，也不读同步水位
    expect(queries.some((item) => item.sql.includes("futures_sync_coverage"))).toBe(false);
  });

  it("view=tab 走分区投影：合约、日线与各区块状态", async () => {
    const { pool, queries } = fakePool();
    const res = (await futuresRoutes.detail({
      pool, params: { code: "CUZL.SHF" }, query: new URLSearchParams("view=tab&start=2026-09-01&end=2026-12-04&limit=50"),
    })) as { data: Record<string, unknown> };
    expect(res.data.contract).toMatchObject({ code: "CUZL.SHF", commodity_code: "CU", contract_kind: "main_continuous", multiplier: 5 });
    expect(res.data.bars).toMatchObject({ state: "ok", order: "asc", returned: 1 });
    expect(res.data.mapping).toMatchObject({ direction: "continuous" });
    expect(res.data.product_receipts).toMatchObject({ product_code: "CU" });
    // 参数校验通过后才查合约，再并行读各区块
    expect(queries[0]!.sql).toContain("JOIN market_futures_contract c");
    const barsSql = queries.find((item) => item.sql.includes("FROM market_bar b LEFT JOIN market_futures_daily_detail"))!;
    expect(barsSql.params).toEqual(["2924398", "2026-09-01", "2026-12-04", 51]);
  });

  it("非法 view 或非法区间在查库前就拒绝：400；未知合约 404", async () => {
    const bad = fakePool();
    expect(await detailStatus(futuresRoutes.detail({ pool: bad.pool, params: { code: "CUZL.SHF" }, query: new URLSearchParams("view=table") }))).toBe(400);
    expect(await detailStatus(futuresRoutes.detail({ pool: bad.pool, params: { code: "CUZL.SHF" }, query: new URLSearchParams("view=tab&start=2026-13-01") }))).toBe(400);
    expect(await detailStatus(futuresRoutes.detail({ pool: bad.pool, params: { code: "CUZL.SHF" }, query: new URLSearchParams("view=tab&limit=1001") }))).toBe(400);
    expect(bad.queries).toHaveLength(0);
    expect(await detailStatus(futuresRoutes.detail({
      pool: { query: async () => ({ rows: [], rowCount: 0 }) } as unknown as pg.Pool,
      params: { code: "CU9999.SHF" }, query: new URLSearchParams("view=tab"),
    }))).toBe(404);
  });
});
