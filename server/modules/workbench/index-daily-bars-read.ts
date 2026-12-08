// 大盘核心指数历史日线的装配面：把既有 indexStructureBars 接到统一证据链。
//
// 这是 2.0 新协议的未启用构造函数：现有工作台装配面可传入 pool 与运行上下文后使用，
// 本文件不在任何生产路径上被调用，不改变旧执行入口、不启用新协议。
// 约束：
//   - 只允许 MARKET_FACT_INDICES（核心五 + 观察三），模型不能扩到任意标的；
//   - 回看窗口由服务端固定；
//   - 复用 indexStructureBars 的取数与 MA5/10/20/60，不在本层重算指标；
//   - 取数按可信 cutoff 过滤 fetched_at，证据的 availableAt 以该截止为上界。
import type pg from "pg";
import { MARKET_FACT_INDICES } from "./market-indices.js";
import { indexStructureBars } from "./market-structure-levels.js";
import { cutoffForTradingDate } from "./data-cutoff.js";
import {
  readIndexDailyBarsTool,
  type IndexDailyBarFact,
  type IndexDailyBarsData,
  type IndexDailyBarsDeps,
  type IndexDailyBarsToolOutcome,
} from "../analysis/market-read/read-tool.js";

/**
 * 服务端授权指数：核心五指数 + 观察三指数。
 * 只扩大“可读背景”，四个重点指数的结论回执与发布门槛不变。
 */
export const AUTHORIZED_INDEX_DAILY_BARS_CODES: readonly string[] = MARKET_FACT_INDICES.map((index) => index.code);

export interface IndexDailyBarsAssemblyOptions {
  pool: pg.Pool;
  runId: string;
  branchId: string;
  attempt: number;
  scopeKey: string;
  mode: "first" | "replay_only";
  /** 运行行情锚点，通常是该交易日收盘时点。 */
  anchorAt: string;
  /** 可信信息可得截止，由任务/运行上下文给出。 */
  cutoffAt: string;
  /** 日线所属交易日；必须是已开市日。 */
  tradeDate: string;
  /** 服务端固定回看窗口。 */
  lookback: number;
  recordEvidence?: IndexDailyBarsDeps["recordEvidence"];
  readEvidence?: IndexDailyBarsDeps["readEvidence"];
  /** 测试注入：替换默认的 indexStructureBars 适配器。 */
  readIndexBars?: IndexDailyBarsDeps["readIndexBars"];
}

function toFacts(groups: Awaited<ReturnType<typeof indexStructureBars>>, codes: string[]): IndexDailyBarFact[] {
  const allowed = new Set(codes);
  return groups.flat()
    .filter((bar) => allowed.has(bar.code))
    .map((bar) => ({
      code: bar.code,
      name: bar.name,
      date: bar.date,
      open: bar.open,
      high: bar.high,
      low: bar.low,
      close: bar.close,
      // 前收优先用源列；源列没有才回退交易日历上精确的上一开市日收盘，并标出来源与日期。
      prev_close: bar.prev_close ?? null,
      prev_close_source: bar.prev_close_source ?? (bar.prev_close_raw != null ? "source" : null),
      prev_close_date: bar.prev_close_date ?? null,
      return_pct: bar.return_pct ?? (
        bar.prev_close && bar.prev_close > 0 && bar.close !== null
          ? Math.round((bar.close / bar.prev_close - 1) * 10000) / 100
          : null
      ),
      volume: bar.volume,
      turnover: bar.turnover,
      ma5: bar.ma5,
      ma10: bar.ma10,
      ma20: bar.ma20,
      ma60: bar.ma60,
      ref: bar.ref,
      fetched_at: bar.fetched_at ?? null,
    }))
    .sort((a, b) => a.code.localeCompare(b.code) || a.date.localeCompare(b.date));
}

/** 默认适配器：直接复用既有指数日线服务；只按可信 cutoff 取数。 */
async function readAuthorizedIndexBars(
  pool: pg.Pool,
  tradeDate: string,
  options: { codes: string[]; lookback: number; cutoffAt: string },
): Promise<IndexDailyBarsData> {
  // 授权范围就是可读范围：底层要真的读这 8 个指数，不能只读核心五指数后把观察指数报成缺。
  const groups = await indexStructureBars(pool, tradeDate, options.lookback, options.cutoffAt, AUTHORIZED_INDEX_DAILY_BARS_CODES.map(
    (code) => MARKET_FACT_INDICES.find((index) => index.code === code)!,
  ));
  const rows = toFacts(groups, options.codes);
  const present = new Set(rows.map((row) => row.code));
  const gaps = options.codes.filter((code) => !present.has(code)).map((code) => `${code} 日线缺失`);
  // 前收/涨跌幅缺失单独报，避免模型自己拿更早记录补算。
  const target = rows.filter((row) => row.date === tradeDate);
  for (const row of target) {
    if (row.prev_close === null || row.prev_close === undefined) {
      gaps.push(`${row.code} 前收缺失：上一开市日无可信收盘，涨跌幅不可算`);
    }
  }
  // 事后补数：目标日行情在分析日盘后截止（日界）之后才入库的，必须显式标出来源时点，
  // 不能让补录口径冒充当日盘后已可得。
  const dayBound = cutoffForTradingDate(tradeDate);
  const backfilled = target
    .map((row) => ({ code: row.code, at: row.fetched_at ?? null }))
    .filter((item): item is { code: string; at: string } => item.at !== null && item.at >= dayBound);
  if (backfilled.length > 0) {
    const latest = backfilled.map((item) => item.at).sort().at(-1)!;
    gaps.push(`QUOTE_BACKFILLED：${tradeDate} 有 ${backfilled.length} 个指数行情于 ${latest} 补录入库，`
      + `晚于该日盘后截止 ${dayBound}，属事后补数，不能当作当日盘后当时可得`);
  }
  return {
    rows,
    gaps,
    source: "market_bar",
    // 版本不是抓取时刻：这里记录“由该可信截止前抓取的日线版本”这一可核条件。
    dataVersion: `market_bar:fetched_at<=${options.cutoffAt}`,
    asOf: `${tradeDate}T15:00:00+08:00`,
    availableAt: options.cutoffAt,
  };
}

/**
 * 创建未启用的大盘指数日线读工具。调用方传入运行上下文与数据库连接；
 * 不需要业务开关，也没有全局默认装配——只有显式构造才会生效。
 */
export function createIndexDailyBarsReadTool(
  options: IndexDailyBarsAssemblyOptions,
): (input: { codes: string[]; algoVersion?: string }) => Promise<IndexDailyBarsToolOutcome> {
  const readIndexBars = options.readIndexBars
    ?? ((input: { codes: string[]; lookback: number; cutoffAt: string }) =>
      readAuthorizedIndexBars(options.pool, options.tradeDate, input));

  return (input) => readIndexDailyBarsTool(
    {
      pool: options.pool,
      runId: options.runId,
      branchId: options.branchId,
      attempt: options.attempt,
      scopeKey: options.scopeKey,
      mode: options.mode,
      anchorAt: options.anchorAt,
      cutoffAt: options.cutoffAt,
      authorizedCodes: AUTHORIZED_INDEX_DAILY_BARS_CODES,
      lookback: options.lookback,
      readIndexBars,
      recordEvidence: options.recordEvidence,
      readEvidence: options.readEvidence,
    },
    input,
  );
}
