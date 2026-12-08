// 盘后终态自补：大盘/板块分析在取数阶段自己把当日缺的收盘数据补齐，
// 不再依赖"先跑旧采集任务"的隐式前置。只补当日缺项；当天已齐时是 0 次外采。
// 复用既有数据服务（日线/30 分钟/市场结构），不新造采集实现。
import type pg from "pg";
import { resolveDailyUpdateScope } from "../../scheduler/runner.js";
import { dailyMarketUpdate } from "../../datasource/service.js";
import { syncDailyMarketStructure } from "../../datasource/special-service.js";

export interface TerminalFillResult {
  filled: string[];
  gaps: string[];
}

/**
 * 采集器注入点：默认接真实数据服务；单测在这里换成可计数假实现，
 * 自补的编排（探水位→只补缺项→再校验）仍是生产代码。
 */
export interface TerminalCollectors {
  scope?: (db: pg.Pool, tradeDate: string) => Promise<Parameters<typeof dailyMarketUpdate>[1]>;
  daily?: (
    db: pg.Pool,
    scope: Parameters<typeof dailyMarketUpdate>[1],
    options: { jobRunId: string },
  ) => Promise<{ snapshotRows?: number; minute30Rows?: number; gaps?: unknown[] }>;
  structure?: (
    db: pg.Pool,
    tradeDate: string,
    options: { jobRunId: string },
  ) => Promise<{ datasets?: unknown[]; gaps?: unknown[] }>;
}

/** 当日终态水位：五必需指数的日线是否齐、市场结构是否已落。 */
export async function probeTerminalCoverage(
  db: Pick<pg.Pool, "query">,
  tradeDate: string,
): Promise<{ dailyBars: number; structureRows: number }> {
  // 真实市场库用 instrument_id + bar_date；指数代码要在目录表里对上
  const bars = await db.query<{ n: number }>(
    `SELECT count(DISTINCT i.code)::int AS n
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE b.bar_date = $1::date AND b.freq = 'day' AND i.code = ANY($2::text[])`,
    [tradeDate, ["000001.SH", "399001.SZ", "399006.SZ", "000688.SH", "000300.SH"]],
  );
  const structure = await db.query<{ n: number }>(
    "SELECT count(*)::int AS n FROM market_limit_event WHERE trade_date = $1::date",
    [tradeDate],
  ).catch(() => ({ rows: [{ n: 0 }] as Array<{ n: number }> }));
  return { dailyBars: Number(bars.rows[0]?.n ?? 0), structureRows: Number(structure.rows[0]?.n ?? 0) };
}

/**
 * 补当日缺的收盘数据。只补缺项：日线齐就不再拉日线，结构已落就不再抓结构。
 * 返回补齐项与仍然缺的项，由调用方决定是否记为必需缺项。
 */
export async function ensureDailyMarketSelf(
  pool: pg.Pool,
  input: { tradeDate: string; jobRunId: string },
  collectors: TerminalCollectors = {},
): Promise<TerminalFillResult> {
  const structureSync = collectors.structure
    ?? ((db: pg.Pool, date: string, options: { jobRunId: string }) => syncDailyMarketStructure(db, date, options));
  const scopeOf = collectors.scope
    ?? ((db: pg.Pool, date: string) => resolveDailyUpdateScope(db, date, "snapshot", { fullMarket: false }));
  const dailyUpdate = collectors.daily
    ?? ((db: pg.Pool, scope: Parameters<typeof dailyMarketUpdate>[1], options: { jobRunId: string }) =>
      dailyMarketUpdate(db, scope, options));
  const before = await probeTerminalCoverage(pool, input.tradeDate);
  const filled: string[] = [];
  const gaps: string[] = [];
  // 结构是涨跌停/龙虎榜的终态来源；日线是五指数的必需事实
  if (before.structureRows === 0) {
    const structure = await structureSync(pool, input.tradeDate, { jobRunId: input.jobRunId })
      .catch((error: Error) => ({ datasets: [] as unknown[], gaps: [`市场结构补齐失败：${error.message}`] }));
    if ((structure.datasets ?? []).length > 0) filled.push("market_structure");
    for (const gap of structure.gaps ?? []) gaps.push(String(gap));
  }
  if (before.dailyBars < 5) {
    const scope = await scopeOf(pool, input.tradeDate);
    const daily = await dailyUpdate(pool, scope, { jobRunId: input.jobRunId })
      .catch((error: Error) => ({ snapshotRows: 0, minute30Rows: 0, gaps: [`日线补齐失败：${error.message}`] }));
    if ((daily as { snapshotRows?: number }).snapshotRows) filled.push("daily_bar");
    if ((daily as { minute30Rows?: number }).minute30Rows) filled.push("minute_30m");
    for (const gap of (daily as { gaps?: unknown[] }).gaps ?? []) gaps.push(String(gap));
  }
  const after = await probeTerminalCoverage(pool, input.tradeDate);
  if (after.dailyBars < 5) gaps.push(`收盘日线仍缺 ${5 - after.dailyBars} 个必需指数`);
  return { filled, gaps };
}
