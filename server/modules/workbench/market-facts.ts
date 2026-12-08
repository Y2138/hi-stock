// 盘后盘面解读的事实包：近一周同口径日线（量额 + MA）、当日 30 分钟量价、
// 市场广度、当日结构回执、全量板块最新日线紧凑行。
// 口径只做可复现的对比与汇总，判断留给模型；缺数就标缺，不拿相近数据顶替。
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { MARKET_FACT_INDICES, OBSERVATION_INDICES } from "./market-indices.js";
import type {
  IndexDailyBar, IndexFact, IntradayPoint, IntradaySegment, MarketBreadth, MarketStructureSummary, SectorDigestRow,
} from "./market-expectation-service.js";
import { breadthAtCutoff, cutoffForTradingDate } from "./data-cutoff.js";
import { readLimitDay } from "./market-sentiment.js";

/** 近一周窗口：五个开市日，跨长休市仍按交易日历取。 */
export const HISTORY_WINDOW = 5;

/** 均线按收盘价等权，样本不足就是缺，不拿更短窗口冒充。 */
export function movingAverage(closes: Array<number | null>, window: number): number | null {
  if (closes.length < window) return null;
  const slice = closes.slice(-window);
  if (slice.some((value) => value === null || !Number.isFinite(value as number))) return null;
  const sum = slice.reduce<number>((total, value) => total + (value as number), 0);
  return Math.round((sum / window) * 10000) / 10000;
}

/** 最近 N 个开市日（含当日），按交易日历倒推，不用自然日。 */
export async function recentOpenDays(db: pg.Pool, dateValue: string, count: number): Promise<string[]> {
  const { rows } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day
      WHERE is_open AND trade_date <= $1::date
      ORDER BY trade_date DESC LIMIT $2`,
    [dateValue, count],
  );
  return rows.map((row) => row.d).reverse();
}

/** 每指数近一周日线 + MA5/10/20/60；更早窗口只为算均线，不下发。 */
export async function indexHistory(db: pg.Pool, dateValue: string, cutoff?: string): Promise<IndexDailyBar[][]> {
  const days = await recentOpenDays(db, dateValue, HISTORY_WINDOW);
  if (days.length === 0) return [];
  // MA60 需要当日在内 60 根；多取几天余量，避免前四天的人为缺数
  const maDays = await recentOpenDays(db, dateValue, 64);
  const result: IndexDailyBar[][] = [];
  for (const index of MARKET_FACT_INDICES) {
    const { rows } = await db.query<{
      bar_date: string; open: number; high: number; low: number; close: number;
      prev_close: number | null; volume: number | null; turnover: number | null;
    }>(
      `SELECT b.bar_date::text, b.open::float8, b.high::float8, b.low::float8, b.close::float8,
              b.prev_close::float8 AS prev_close, b.volume::float8, b.turnover::float8
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = ANY($2::date[])
          ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}
        ORDER BY b.bar_date`,
      cutoff ? [index.code, maDays, cutoff] : [index.code, maDays],
    );
    if (rows.length === 0) continue;
    const closes = rows.map((row) => row.close);
    const bars: IndexDailyBar[] = rows
      .filter((row) => days.includes(row.bar_date))
      .map((row) => {
        const position = rows.findIndex((item) => item.bar_date === row.bar_date);
        const priorCloses = closes.slice(0, position + 1);
        const previousDay = maDays[maDays.indexOf(row.bar_date) - 1];
        const prevClose = row.prev_close ?? rows.find((item) => item.bar_date === previousDay)?.close ?? null;
        return {
          code: index.code, name: index.name,
          date: row.bar_date,
          open: row.open, high: row.high, low: row.low, close: row.close,
          prev_close: prevClose,
          return_pct: prevClose && prevClose > 0 ? Math.round((row.close / prevClose - 1) * 10000) / 100 : null,
          volume: row.volume, turnover: row.turnover,
          ma5: movingAverage(priorCloses, 5),
          ma10: movingAverage(priorCloses, 10),
          ma20: movingAverage(priorCloses, 20),
          ma60: movingAverage(priorCloses, 60),
          ref: `market_bar:${index.code}:${row.bar_date}`,
        };
      });
    result.push(bars.sort((a, b) => a.date.localeCompare(b.date)));
  }
  return result;
}

/**
 * 当日分时：优先 30 分钟，缺 30m 才退到 60m 并标明周期。
 * 每段给开高低收、成交量与成交额、时段与引用；缺段就少一段，不补 0。
 */
export async function intradayWithVolume(db: pg.Pool, dateValue: string, timezone: string, cutoff?: string): Promise<IntradaySegment[]> {
  const segments: IntradaySegment[] = [];
  // 观察指数与核心指数同一口径采集与下发；正式预期回执仍只四个重点指数
  for (const index of MARKET_FACT_INDICES) {
    const { rows } = await db.query<{
      freq: string; bar_time: string; open: number; high: number; low: number; close: number;
      volume: number | null; turnover: number | null;
    }>(
      `SELECT b.freq, to_char(b.bar_time AT TIME ZONE $3, 'YYYY-MM-DD HH24:MI') AS bar_time,
              b.open::float8, b.high::float8, b.low::float8, b.close::float8,
              b.volume::float8, b.turnover::float8
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.bar_date = $2::date AND b.freq IN ('30m', '60m')
          ${cutoff ? "AND b.fetched_at <= $4::timestamptz" : ""}
        ORDER BY b.freq, b.bar_time`,
      cutoff ? [index.code, dateValue, timezone, cutoff] : [index.code, dateValue, timezone],
    );
    if (rows.length === 0) continue;
    const has30 = rows.some((row) => row.freq === "30m");
    const freq = has30 ? "30m" : "60m";
    const points: IntradayPoint[] = rows.filter((row) => row.freq === freq).map((row) => ({
      time: row.bar_time, open: row.open, high: row.high, low: row.low, close: row.close,
      volume: row.volume, turnover: row.turnover,
      ref: `market_bar:${index.code}:${row.bar_time.slice(0, 10)}`,
    }));
    segments.push({ code: index.code, name: index.name, freq, points });
  }
  return segments;
}

/**
 * 市场广度：只统计当日有日线的 A 股，母集写清楚，缺数单独计数。
 * 前收按同一标的上一根日线现算（个股的 prev_close 列不一定回填），
 * 没找到上一根就没有涨跌幅，计入缺数，不当平盘。
 */
export async function marketBreadth(db: pg.Pool, dateValue: string, cutoff?: string): Promise<MarketBreadth> {
  // 前收用交易日历的精确上一开市日，不用"窗口里能看到的上一根"代替
  const { rows: prevRows } = await db.query<{ d: string | null }>(
    `SELECT max(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date`,
    [dateValue],
  );
  const prevDay = prevRows[0]?.d ?? null;
  if (!prevDay) {
    return {
      date: dateValue, advancers: 0, decliners: 0, flat: 0, comparable: 0, missing: 0,
      median_return_pct: null, up_over_3pct: 0, down_over_3pct: 0,
      note: "缺少上一开市日，无法计算涨跌家数（缺项）",
    };
  }
  const { rows } = await db.query<{
    ret: number | null; today_fetched: string | null; prev_fetched: string | null; prev_close: number | null;
  }>(
    `SELECT CASE WHEN today.close_raw > 0 AND today.prev_close > 0
                 THEN (today.close_raw / today.prev_close - 1) * 100
                 WHEN today.close > 0 AND prev.close > 0 AND today.adjustment = prev.adjustment
                  ${cutoff ? "AND prev.fetched_at IS NOT NULL AND prev.fetched_at <= $3::timestamptz" : ""}
                 THEN (today.close / prev.close - 1) * 100 END::float8 AS ret,
            today.fetched_at::text AS today_fetched,
            prev.fetched_at::text AS prev_fetched,
            prev.close::float8 AS prev_close
       FROM market_bar today
       JOIN market_instrument i ON i.id = today.instrument_id AND i.kind = 'stock'
       LEFT JOIN market_bar prev ON prev.instrument_id = today.instrument_id
        AND prev.freq = 'day' AND prev.bar_date = $2::date
      WHERE today.freq = 'day' AND today.bar_date = $1::date
        ${cutoff ? "AND today.fetched_at <= $3::timestamptz" : ""}`,
    cutoff ? [dateValue, prevDay, cutoff] : [dateValue, prevDay],
  );
  const values = rows.map((row) => row.ret).filter((value): value is number => value !== null && Number.isFinite(value));
  const todayTotal = rows.length;
  // 前收不足分两种：该日根本没有前收行 / 有但截止后才可得。两者都算缺数，不当平盘。
  const prevLate = rows.filter((row) => row.ret === null && row.prev_fetched !== null
    && cutoff !== undefined && new Date(row.prev_fetched) > new Date(cutoff)).length;
  const prevMissing = rows.filter((row) => row.ret === null && row.prev_fetched === null).length;
  // 前收在但价格无效（0/负）也算前收不足；与“缺行”“晚到”分开。
  const prevInvalid = rows.filter((row) => row.ret === null && row.prev_fetched !== null
    && !(cutoff !== undefined && new Date(row.prev_fetched) > new Date(cutoff))).length;
  const missing = todayTotal - values.length;
  const advancers = values.filter((value) => value > 0).length;
  const decliners = values.filter((value) => value < 0).length;
  const flat = values.filter((value) => value === 0).length;
  const sorted = [...values].sort((a, b) => a - b);
  const median = sorted.length === 0 ? null
    : sorted.length % 2 === 1 ? sorted[(sorted.length - 1) / 2]!
      : (sorted[sorted.length / 2 - 1]! + sorted[sorted.length / 2]!) / 2;
  // 覆盖比例只在有可信母集时给；母集与可比按同一口径（在册 A 股、不含北交所）。
  let universe: number | null = null;
  let universeComparable: number | null = null;
  let coverageRatio: number | null = null;
  try {
    const coverage = await breadthAtCutoff(db, dateValue, prevDay, cutoff ?? new Date().toISOString());
    if (coverage.universe > 0) {
      universe = coverage.universe;
      universeComparable = coverage.comparable;
      coverageRatio = Math.round(coverage.ratio * 10000) / 10000;
    }
  } catch {
    // 母集读不到就不给比例，不猜
  }
  const fetched = rows.flatMap((row) => [row.today_fetched, row.ret !== null ? row.prev_fetched : null])
    .filter((value): value is string => typeof value === "string" && value.length > 0)
    .sort();
  return {
    date: dateValue,
    advancers, decliners, flat,
    comparable: values.length,
    missing,
    median_return_pct: median === null ? null : Math.round(median * 100) / 100,
    up_over_3pct: values.filter((value) => value >= 3).length,
    down_over_3pct: values.filter((value) => value <= -3).length,
    today_total: todayTotal,
    prev_missing: prevMissing,
    prev_late: prevLate,
    prev_invalid: prevInvalid,
    universe,
    universe_comparable: universeComparable,
    coverage_ratio: coverageRatio,
    source_available_at: fetched.length > 0
      ? { earliest: fetched[0]!, latest: fetched[fetched.length - 1]! }
      : null,
    note: `覆盖样本：当日有日线的 A 股 ${todayTotal} 只，可比 ${values.length} 只；前收不足 ${missing} 只`
      + `（缺 ${prevMissing} 只、截止后才可得 ${prevLate} 只、前收无效 ${prevInvalid} 只），`
      + "未计入涨跌家数、不当平盘；不含指数与板块",
  };
}

/**
 * 历史分析的消息截止：只能取目标分析日真实可信的盘后截止，不能用次日补跑的入队时间。
 * 优先沿用运行冻结的截止（同一分析日内）；跨到次日时退回交易日 24:00 的既有口径；
 * 冻结截止早于分析日则视为不可确定，工具直接报缺、不取数。
 */
export function resolveHistoricalMessageCutoff(input: {
  targetDate: string; runCutoffAt: string | null;
}): { cutoffAt: string; source: "run_frozen" | "day_bound" } | null {
  const dayStart = new Date(`${input.targetDate}T00:00:00+08:00`).getTime();
  const dayEnd = new Date(cutoffForTradingDate(input.targetDate)).getTime();
  const run = input.runCutoffAt ? new Date(input.runCutoffAt).getTime() : Number.NaN;
  if (!Number.isFinite(run)) return null;
  // 严格早于日界才算“分析日内冻结”；正好等于次日 00:00 已经属于次日，按保守回放边界处理。
  if (run >= dayStart && run < dayEnd) return { cutoffAt: new Date(run).toISOString(), source: "run_frozen" };
  // 日界是保守回放上界：次日 00:00 属于次日，不作为分析日截止（取 1ms 前）。
  if (run >= dayEnd) return { cutoffAt: new Date(dayEnd - 1).toISOString(), source: "day_bound" };
  return null;
}

export interface PostcloseMessageEvidence {
  analysis_date: string;
  cutoff_at: string;
  cutoff_source: "run_frozen" | "day_bound";
  window_hours: number;
  /** 只含截止前已发布且截止前已入库的已核消息。 */
  messages: PostcloseMessage[];
  /** 截止时已入库、但缺来源或发布时间的样本数。 */
  unverified_at_cutoff: number;
  /** 截止后才入库的记录数：不计入正文，也不计入未核。 */
  arrived_late: number;
  status: "verified" | "unverified_only" | "none";
  gaps: string[];
}

/**
 * 按历史截止取已核消息：发布与入库时间分别校验，只复用既有 postcloseMessages 的正文筛选。
 * 截止后才入库的记录（含“发布早、抓取晚”）一律排除，既不进正文，也不算未核。
 */
export async function postcloseMessagesAt(
  db: pg.Pool,
  dateValue: string,
  cutoffAt: string,
): Promise<Omit<PostcloseMessageEvidence, "cutoff_source">> {
  const messages = await selectVerifiedMessages(db, cutoffAt);
  // 未核：截止时已入库、但缺发布时间或来源；已入库但发布时间晚于截止的不算“当时未核”。
  // 晚到：只统计窗口内确实已发布、满足来源/影响规则、但截止后才入库的记录，仅作后台诊断。
  const { rows } = await db.query<{ unverified: string; late: string }>(
    `SELECT
       count(*) FILTER (
         WHERE fetched_at <= $1::timestamptz
           AND fetched_at >= $1::timestamptz - interval '36 hours'
           AND (published_at IS NULL OR published_at <= $1::timestamptz)
           AND (published_at IS NULL
                OR btrim(source_name) = '' OR btrim(source_url) = '')
       )::text AS unverified,
       count(*) FILTER (
         WHERE fetched_at > $1::timestamptz
           AND published_at IS NOT NULL
           AND published_at <= $1::timestamptz
           AND published_at >= $1::timestamptz - interval '36 hours'
           AND btrim(source_name) <> '' AND btrim(source_url) <> ''
           AND COALESCE(impact_level, 'medium') IN ('high', 'medium')
       )::text AS late
       FROM market_news_item`,
    [cutoffAt],
  );
  const unverified = Number(rows[0]?.unverified ?? 0);
  const late = Number(rows[0]?.late ?? 0);
  const gaps: string[] = [];
  if (messages.length === 0) {
    gaps.push(unverified > 0
      ? `NEWS_UNVERIFIED_ONLY：截止前有 ${unverified} 条未核样本，未注入正文`
      : `NO_QUALIFIED_DATA：检索窗口内没有已核消息`);
  }
  // 晚到条数只作后台诊断，不写进 gaps：事后新增新闻不改变同一时点的可见结果。
  return {
    analysis_date: dateValue,
    cutoff_at: cutoffAt,
    window_hours: 36,
    messages,
    unverified_at_cutoff: unverified,
    arrived_late: late,
    status: messages.length > 0 ? "verified" : unverified > 0 ? "unverified_only" : "none",
    gaps,
  };
}

/** 板块摘要的代表行：只带有限代表与覆盖，不展开全量板块表。 */
export interface SectorDigestRepresentative {
  code: string;
  name: string;
  ret_1d: number;
  rel_1d: number | null;
  advance_ratio: number | null;
  /** 板块自身当日成交额；没有就 null，不用成分相加代替。 */
  turnover: number | null;
  volume: number | null;
  coverage: string;
  quote_missing: false;
  ref: string;
}

export interface SectorDigestBucket {
  total: number;
  quoted: number;
  /** 当日没有板块日K（拿不到当日报价）。 */
  quote_missing: number;
  /** 有当日报价，但缺上一开市日可比收盘，当日涨跌不可评估。 */
  prev_missing: number;
  coverage_partial: number;
  coverage_unevaluable: number;
  representatives: SectorDigestRepresentative[];
  truncated: boolean;
}

export interface SectorDigestCoverage {
  trade_date: string;
  representative_limit: number;
  industry: SectorDigestBucket;
  concept: SectorDigestBucket;
  gaps: string[];
}

/**
 * 行业/概念分开的板块摘要：复用 sectorDigest（同一套 buildSectorSummary），
 * 只回有限代表，区分“当日无板块日K”和“成分覆盖不全”，成分重叠不做加总。
 */
export async function sectorDigestCoverage(
  db: pg.Pool,
  dateValue: string,
  cutoff: string | undefined,
  options: { limit?: number } = {},
): Promise<SectorDigestCoverage> {
  const limit = Math.min(Math.max(Math.trunc(options.limit ?? 8), 1), 20);
  const rows = await sectorDigest(db, dateValue, cutoff);
  return summarizeSectorDigest(rows, dateValue, limit);
}

/** 纯汇总：行业/概念分开、有限代表、区分无板块日K与覆盖不全；供工具与单测共用。 */
export function summarizeSectorDigest(
  rows: SectorDigestRow[],
  dateValue: string,
  limit: number,
): SectorDigestCoverage {
  const gaps: string[] = [];
  const bucket = (type: "industry" | "concept"): SectorDigestBucket => {
    const list = rows.filter((row) => row.type === type);
    const statusOf = (coverage: string): "evaluable" | "partial" | "unevaluable" =>
      coverage.startsWith("partial") ? "partial" : coverage.startsWith("unevaluable") ? "unevaluable" : "evaluable";
    const quoteMissing = list.filter((row) => row.close === null || row.close === undefined).length;
    // 当日有报价但涨跌算不出来：多为缺上一开市日板块收盘，与“当日无K”是两回事。
    const prevMissing = list.filter((row) =>
      row.close !== null && row.close !== undefined
      && !(typeof row.ret_1d === "number" && Number.isFinite(row.ret_1d))).length;
    const partial = list.filter((row) => statusOf(row.coverage) === "partial").length;
    const unevaluable = list.filter((row) => statusOf(row.coverage) === "unevaluable").length;
    // 代表必须有可信的当日板块报价（close 非空）且涨跌有限；只有派生涨跌、没有报价的仍计缺，
    // 不占名额，也不发可能被误当强弱的 ref。
    const representatives = list
      .filter((row) => row.close !== null && row.close !== undefined)
      .filter((row) => typeof row.ret_1d === "number" && Number.isFinite(row.ret_1d))
      .sort((a, b) => Math.abs(b.ret_1d as number) - Math.abs(a.ret_1d as number))
      .slice(0, limit)
      .map((row) => ({
        code: row.code, name: row.name,
        ret_1d: row.ret_1d as number, rel_1d: row.rel_1d, advance_ratio: row.advance_ratio,
        turnover: row.turnover ?? null,
        volume: row.volume ?? null,
        coverage: row.coverage,
        quote_missing: false as const,
        ref: row.ref ?? `sector:${row.code}:${dateValue}`,
      }));
    if (list.length === 0) gaps.push(`SECTOR_EMPTY：${type === "industry" ? "行业" : "概念"}板块当日无摘要`);
    if (quoteMissing > 0) {
      gaps.push(`SECTOR_QUOTE_MISSING：${type === "industry" ? "行业" : "概念"} ${quoteMissing} 个板块当日无板块日K`);
    }
    if (prevMissing > 0) {
      gaps.push(`SECTOR_PREV_CLOSE_MISSING：${type === "industry" ? "行业" : "概念"} `
        + `${prevMissing} 个板块缺上一开市日可比收盘，当日涨跌不可评估（不拿更早收盘补算）`);
    }
    if (partial + unevaluable > 0) {
      gaps.push(`SECTOR_COVERAGE_INCOMPLETE：${type === "industry" ? "行业" : "概念"} `
        + `${partial + unevaluable} 个板块成分覆盖不全（partial ${partial}、unevaluable ${unevaluable}）`);
    }
    // 有当日报价却一个代表都给不出时必须显式报缺，不能让下游只看到空数组。
    if (representatives.length === 0 && list.length - quoteMissing > 0) {
      gaps.push(`SECTOR_REPRESENTATIVES_EMPTY：${type === "industry" ? "行业" : "概念"} `
        + `有 ${list.length - quoteMissing} 个板块当日有报价，但没有可核的当日涨跌`
        + (prevMissing > 0 ? "（缺上一开市日可比收盘）" : "") + "，本次不凑代表");
    }
    return {
      total: list.length,
      quoted: list.length - quoteMissing,
      quote_missing: quoteMissing,
      prev_missing: prevMissing,
      coverage_partial: partial,
      coverage_unevaluable: unevaluable,
      representatives,
      truncated: list.length > representatives.length,
    };
  };
  const industry = bucket("industry");
  const concept = bucket("concept");
  if (rows.length === 0) gaps.push(`NO_QUALIFIED_DATA：${dateValue} 无板块摘要`);
  return {
    trade_date: dateValue,
    representative_limit: limit,
    industry,
    concept,
    gaps,
  };
}

/** 当日结构：读采集回执，未采到写 missing，不写 0。 */
export async function marketStructure(db: pg.Pool, dateValue: string, cutoff?: string): Promise<MarketStructureSummary> {
  const day = await readLimitDay(db, dateValue, cutoff);
  const counts: Record<string, number | null> = {
    limit_up: day.limit_up, limit_down: day.limit_down, limit_break: day.limit_break,
    limit_ladder: day.ladder ? Object.values(day.ladder).reduce((sum, n) => sum + n, 0) : null,
  };
  return {
    date: dateValue,
    datasets: Object.entries(day.coverage).map(([dataset, status]) => ({ dataset, status, rows: counts[dataset] ?? null })),
    limit_up: day.limit_up,
    limit_down: day.limit_down,
    limit_break: day.limit_break,
    ladder: day.ladder,
    note: day.missing.length === 0
      ? "结构名单经成功回执与实际记录核对，连板梯队按交易日提取"
      : `缺少可核数据：${day.missing.join("、")}，计数按空值处理`,
  };
}

/**
 * 全量板块最新日线紧凑行：复用板块任务的同一份摘要算法（同一套板块日线与基准），
 * 一行一个板块；有当日 K 的补开高低收与量额，缺 K 的如实标 coverage，不编数字。
 */
export async function sectorDigest(db: pg.Pool, dateValue: string, cutoff?: string): Promise<SectorDigestRow[]> {
  const { buildSectorSummary } = await import("./sector-summary.js");
  const summary = await buildSectorSummary(db, dateValue, cutoff ? { cutoff } : {});
  if (summary.rows.length === 0) return [];
  // 板块自身当日日线（开高低收、量额）一次批量取，按同一截止时点
  const { rows: bars } = await db.query<{
    code: string; open: number; high: number; low: number; close: number;
    volume: number | null; turnover: number | null;
  }>(
    `SELECT i.code, b.open::float8, b.high::float8, b.low::float8, b.close::float8,
            b.volume::float8, b.turnover::float8
       FROM market_bar b
       JOIN market_instrument i ON i.id = b.instrument_id
       JOIN market_board mb ON mb.instrument_id = b.instrument_id
      WHERE b.freq = 'day' AND b.bar_date = $1::date
        ${cutoff ? "AND b.fetched_at <= $2::timestamptz" : ""}`,
    cutoff ? [dateValue, cutoff] : [dateValue],
  );
  const byCode = new Map(bars.map((row) => [row.code, row]));
  return summary.rows.map((row) => {
    const bar = byCode.get(row.board_code);
    return {
      code: row.board_code,
      name: row.board_name,
      type: row.board_type === "concept" ? "concept" as const : "industry" as const,
      ret_1d: row.ret_1d,
      ret_5d: row.ret_5d, ret_20d: row.ret_20d,
      rel_1d: row.rel_1d,
      rel_5d: row.rel_5d, rel_20d: row.rel_20d,
      advance_ratio: row.advance_ratio,
      comparable: row.comparable, members: row.members,
      turnover_ratio: row.turnover_ratio, turnover_coverage: row.turnover_coverage,
      coverage: bar ? row.coverage : `${row.coverage}（当日无板块日K）`,
      open: bar?.open ?? null,
      high: bar?.high ?? null,
      low: bar?.low ?? null,
      close: bar?.close ?? null,
      volume: bar?.volume ?? null,
      turnover: bar?.turnover ?? null,
      ref: `sector:${row.board_code}:${dateValue}`,
    };
  });
}

/**
 * 盘后消息：取分析日与冻结截止之间 24–36 小时内、已核（有出处、有发布时间）的中高影响消息。
 * 盘后看的是"已发生且可核"的催化，不是未来结果；未核样本不注入，避免当成结论。
 */
export interface PostcloseMessage {
  ref: string;
  title: string;
  source: string;
  published_at: string;
  impact_level: string;
  url?: string;
  fetched_at?: string;
  summary?: string;
  facts?: string;
  direction?: string;
  scope?: string;
  expired?: boolean;
}

/**
 * 已核消息正文的共享 SQL：参数只有一个截止（$1），旧 v1 的目标选择与 36h 窗口语义不变。
 * 之前只引用 $2 却传两个参数，真实 pg 会因 $1 未定型而拒绝；这里收敛成连续参数。
 */
const MESSAGE_BODY_SQL = `SELECT id::text, title, source_name, source_url, published_at::text, fetched_at::text,
              impact_level, summary, facts, direction, scope,
              (expires_at IS NOT NULL AND expires_at <= $1::timestamptz) AS expired
       FROM market_news_item
      WHERE btrim(source_name) <> '' AND btrim(source_url) <> ''
        AND source_level IN ('primary', 'professional')
        AND published_at IS NOT NULL
        AND published_at <= $1::timestamptz
        AND fetched_at <= $1::timestamptz
        AND COALESCE(impact_level, 'medium') IN ('high', 'medium')
        AND published_at >= $1::timestamptz - interval '36 hours'
      ORDER BY published_at DESC, id DESC LIMIT 20`;

/** 只取截止前已发布、截止前已入库的已核消息正文；不附带任何计数查询。 */
async function selectVerifiedMessages(
  db: Pick<pg.Pool, "query">, cutoffAt: string,
): Promise<PostcloseMessage[]> {
  const { rows } = await db.query<{
    id: string; title: string; source_name: string; published_at: string; impact_level: string;
    source_url: string; fetched_at: string; summary: string; facts: string; direction: string; scope: string; expired: boolean;
  }>(MESSAGE_BODY_SQL, [cutoffAt]);
  return rows.map((row) => ({
    ref: `news:${row.id}`, title: row.title, source: row.source_name,
    published_at: row.published_at, impact_level: row.impact_level,
    url: row.source_url, fetched_at: row.fetched_at, summary: row.summary, facts: row.facts,
    direction: row.direction, scope: row.scope, expired: row.expired,
  }));
}

export async function postcloseMessages(
  db: pg.Pool, dateValue: string, cutoffAt: string,
): Promise<{ messages: PostcloseMessage[]; unverified: number; status: "verified" | "none" | "unverified_only"; degraded?: boolean }> {
  const cutoff = resolveHistoricalMessageCutoff({ targetDate: dateValue, runCutoffAt: cutoffAt });
  if (!cutoff) return { messages: [], unverified: 0, status: "none", degraded: true };
  const result = await postcloseMessagesAt(db, dateValue, cutoff.cutoffAt);
  return { messages: result.messages, unverified: result.unverified_at_cutoff, status: result.status };
}

/** 读已冻结的消息快照；没有就是 null。 */
export async function readFrozenMessages(
  db: pg.Pool, runId: string | undefined,
): Promise<Awaited<ReturnType<typeof postcloseMessages>> | null> {
  if (!runId) return null;
  const { rows } = await db.query<{ artifacts: unknown }>(
    `SELECT artifacts FROM job_run WHERE id = $1::bigint`, [runId]);
  const artifacts = rows[0]?.artifacts;
  if (!Array.isArray(artifacts)) return null;
  const pack = artifacts.find((item) => (item as { kind?: string }).kind === "market_messages") as
    | Awaited<ReturnType<typeof postcloseMessages>>
    | undefined;
  return pack ?? null;
}

/**
 * 冻结消息：首次执行时写入本次运行，重试沿用。
 * 读取失败返回 degraded，与「确实没有消息」区分，不静默当成空样本。
 */
export async function freezeMessages(
  db: pg.Pool, runId: string | undefined, dateValue: string, cutoffAt: string,
): Promise<Awaited<ReturnType<typeof postcloseMessages>>> {
  let snapshot: Awaited<ReturnType<typeof postcloseMessages>>;
  try {
    snapshot = await postcloseMessages(db, dateValue, cutoffAt);
  } catch {
    // 读取失败不是「没有消息」：标 degraded，让提示词写清覆盖不足
    return { messages: [], unverified: 0, status: "none", degraded: true };
  }
  if (!runId) return snapshot;
  await inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<{ artifacts: unknown }>(
      `SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE`, [runId]);
    const artifacts = Array.isArray(rows[0]?.artifacts) ? rows[0]!.artifacts as unknown[] : [];
    if (artifacts.some((item) => (item as { kind?: string }).kind === "market_messages")) return;
    await client.query(
      `UPDATE job_run SET artifacts = COALESCE(artifacts, '[]'::jsonb) || $2::jsonb WHERE id = $1::bigint`,
      [runId, JSON.stringify([{ kind: "market_messages", cutoff_at: cutoffAt, ...snapshot }])],
    );
  });
  return snapshot;
}

/** 观察指数当日事实：只作风格参照，不参与正式预期回执和五指数门槛。 */
export async function observationFacts(db: pg.Pool, dateValue: string, cutoff?: string): Promise<IndexFact[]> {
  const out: IndexFact[] = [];
  for (const index of OBSERVATION_INDICES) {
    const { rows } = await db.query<{
      open: number; high: number; low: number; close: number; prev_close: number | null;
    }>(
      `SELECT b.open::float8, b.high::float8, b.low::float8, b.close::float8, b.prev_close::float8 AS prev_close
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date
          ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}`,
      cutoff ? [index.code, dateValue, cutoff] : [index.code, dateValue],
    );
    const bar = rows[0];
    if (!bar) continue;
    // 指数日线的 prev_close 列不保证回填，缺就按上一开市日现算
    let prevClose = bar.prev_close;
    if (prevClose === null) {
      const { rows: prior } = await db.query<{ close: number }>(
        `SELECT b.close::float8 FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
          WHERE i.code = $1 AND b.freq = 'day'
            AND b.bar_date = (SELECT max(trade_date) FROM market_trading_day WHERE is_open AND trade_date < $2::date)
            ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}`,
        cutoff ? [index.code, dateValue, cutoff] : [index.code, dateValue],
      );
      prevClose = prior[0]?.close ?? null;
    }
    out.push({
      code: index.code, name: index.name, open: bar.open, high: bar.high, low: bar.low, close: bar.close,
      prev_close: prevClose,
      return_pct: prevClose && prevClose > 0
        ? Math.round((bar.close / prevClose - 1) * 10000) / 100 : null,
      ref: `market_bar:${index.code}:${dateValue}`,
    });
  }
  return out;
}

/**
 * 情绪类板块当日表现：库里这些板块是 board_type='special'（昨日涨停表现、昨日连板等），
 * 不进行业/概念摘要，必须单独取；分类仍按名称规则，不按代码前缀猜。
 */
export async function sentimentBoards(db: pg.Pool, dateValue: string, cutoff?: string): Promise<SectorDigestRow[]> {
  const { rows } = await db.query<{
    code: string; name: string; board_type: string;
    close: number; prev_close: number | null; turnover: number | null;
  }>(
    `SELECT i.code, i.name, mb.board_type, b.close::float8, b.prev_close::float8 AS prev_close, b.turnover::float8
       FROM market_board mb
       JOIN market_instrument i ON i.id = mb.instrument_id
       JOIN market_bar b ON b.instrument_id = mb.instrument_id AND b.freq = 'day' AND b.bar_date = $1::date
      WHERE mb.board_type = 'special'
        ${cutoff ? "AND b.fetched_at <= $2::timestamptz" : ""}
      ORDER BY b.turnover DESC NULLS LAST, i.code`,
    cutoff ? [dateValue, cutoff] : [dateValue],
  );
  // 前收：先看列，缺就按上一开市日现算；两个都没有才 null
  const prevDay = (await db.query<{ d: string | null }>(
    `SELECT max(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date`,
    [dateValue],
  )).rows[0]?.d ?? null;
  const prevByCode = new Map<string, number>();
  if (prevDay) {
    const { rows: prior } = await db.query<{ code: string; close: number }>(
      `SELECT i.code, b.close::float8 FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.freq = 'day' AND b.bar_date = $1::date
          ${cutoff ? "AND b.fetched_at <= $2::timestamptz" : ""}`,
      cutoff ? [prevDay, cutoff] : [prevDay],
    );
    for (const row of prior) prevByCode.set(row.code, row.close);
  }
  return rows.map((row) => {
    const base = row.prev_close ?? prevByCode.get(row.code) ?? null;
    const ret = base && base > 0 ? Math.round((row.close / base - 1) * 10000) / 100 : null;
    return {
      code: row.code, name: row.name, type: "concept" as const,
      ret_1d: ret, rel_1d: null, advance_ratio: null,
      coverage: ret === null ? "缺前收" : "evaluable",
      close: row.close, turnover: row.turnover,
      ref: `sector:${row.code}:${dateValue}`,
    };
  });
}

/**
 * 分时覆盖：先判定整组的时标语义，再规范成 [开始, 结束) 区间；不逐行猜。
 *
 * 时标合同（只读源码确认，不连库）：30m 唯一生产者是 `fetchSina30m`（新浪 scale=30），
 * `day` 字段是区间结束时刻（10:00…15:00）；`cstToIso` 原样落库，`bar_time` 即该标签。
 * 因此一组完整结束标会带 15:00、一组完整开始标会带 09:30。用这两个唯一标记判定整组语义：
 *   - 只出现开始独占标（09:30/13:00）→ 开始制；只出现结束独占标（11:30/15:00）→ 结束制；
 *   - 两者同时出现、或一个都不出现 → 无法判定，整组不合格（明确缺口，不写合格证据）；
 *   - 判定后仍出现“另一语义才对得上的行” → 同组混标，整组不合格；
 *   - 两种语义都不对齐的行（如 12:00）只是无效行，剔除并计数，不改变整组语义。
 * 规范化后引用统一用区间开始时刻，所以开始标与结束标的同一天数据得到相同 ref。
 */
export interface IntradayCoverageIndex {
  code: string;
  name: string;
  freq: "30m" | "60m" | null;
  /** 整组判定的时标语义；未使用该频率或无法判定时为 null。 */
  label_semantics: "start" | "end" | null;
  expected_bars: number;
  covered_bars: number;
  missing_volume: number;
  missing_turnover: number;
  invalid_labels: number;
  status: "covered" | "partial" | "missing" | "ambiguous";
}

export interface IntradayCoverageResult {
  trade_date: string;
  segments: Array<IntradaySegment & { ref: string }>;
  indices: IntradayCoverageIndex[];
  coverage: {
    covered_indices: number;
    total_indices: number;
    /** 分频覆盖，不把 30m/60m 混算成一个比例；缺数据的指数只计入 total_indices。 */
    by_freq: Record<"30m" | "60m", { indices: number; covered_bars: number; expected_bars: number }>;
  };
  /** 实际抓取时刻（数据版本可得时间）；没有就 null，不拿截止冒充。 */
  source_times: { earliest: string | null; latest: string | null };
  session_rule: string;
  gaps: string[];
}

type IntradayFreq = "30m" | "60m";

const SESSION_WINDOWS: Array<[number, number]> = [[9 * 60 + 30, 11 * 60 + 30], [13 * 60, 15 * 60]];

function stepOf(freq: IntradayFreq): number {
  return freq === "30m" ? 30 : 60;
}

/** 交易时段内的规范起点（开始制标签）；结束制标签 = 起点 + 周期。 */
function sessionStarts(freq: IntradayFreq): number[] {
  const step = stepOf(freq);
  const starts: number[] = [];
  for (const [from, to] of SESSION_WINDOWS) {
    for (let t = from; t < to; t += step) starts.push(t);
  }
  return starts;
}

function isAlignedInterval(start: number, end: number): boolean {
  return SESSION_WINDOWS.some(([from, to]) => start >= from && end <= to);
}

/** 行情锚点（带时区）→ 目标时区的分钟数；跨主机时区也成立。 */
function anchoredMinuteOfDay(iso: string, timezone: string): number {
  const formatted = new Intl.DateTimeFormat("en-GB", {
    timeZone: timezone, hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(new Date(iso));
  const [hour, minute] = formatted.split(":").map(Number);
  return (hour ?? 0) * 60 + (minute ?? 0);
}

/** 库内已按目标时区格式化好的 "YYYY-MM-DD HH:MM"：直接取时分，不再二次换时区。 */
function labelMinuteOfDay(text: string): number | null {
  const match = /(?:^|\s)(\d{2}):(\d{2})$/.exec(text.trim());
  if (!match) return null;
  const hour = Number(match[1]);
  const minute = Number(match[2]);
  if (!Number.isInteger(hour) || !Number.isInteger(minute)) return null;
  return hour * 60 + minute;
}

interface GroupAnalysis {
  semantics: "start" | "end" | null;
  status: "covered" | "partial" | "missing" | "ambiguous";
  expected: number;
  byStart: Map<number, { bar: Record<string, unknown>; start: number; end: number }>;
  invalid: number;
  reason: string | null;
}

function analyzeGroup(rows: Array<Record<string, unknown>>, freq: IntradayFreq, anchorMin: number): GroupAnalysis {
  const step = stepOf(freq);
  const starts = sessionStarts(freq);
  const startSet = new Set(starts);
  const endSet = new Set(starts.map((start) => start + step));
  const labels = rows
    .map((row) => labelMinuteOfDay(String(row.bar_time ?? "")))
    .filter((value): value is number => value !== null);
  const hasStartMarker = labels.some((label) => startSet.has(label) && !endSet.has(label));
  const hasEndMarker = labels.some((label) => endSet.has(label) && !startSet.has(label));
  const semantics = hasStartMarker && !hasEndMarker ? "start"
    : hasEndMarker && !hasStartMarker ? "end" : null;
  const expected = starts.filter((start) => start + step <= anchorMin).length;
  if (rows.length === 0) {
    return { semantics: null, status: "missing", expected, byStart: new Map(), invalid: 0, reason: null };
  }
  if (!semantics) {
    return {
      semantics: null, status: "ambiguous", expected, byStart: new Map(), invalid: 0,
      reason: hasStartMarker || hasEndMarker
        ? "同组同时出现开始标与结束标，时标语义无法统一"
        : "整组只有中间时段标签，无法判定开始/结束语义",
    };
  }
  const byStart = new Map<number, { bar: Record<string, unknown>; start: number; end: number }>();
  let invalid = 0;
  let mixed = false;
  for (const row of rows) {
    const label = labelMinuteOfDay(String(row.bar_time ?? ""));
    if (label === null) { invalid += 1; continue; }
    const start = semantics === "end" ? label - step : label;
    const end = start + step;
    if (!isAlignedInterval(start, end)) {
      // 判定后仍出现只有另一语义才对得上的行 → 同组混标
      const looksLikeOther = semantics === "end" ? startSet.has(label) : endSet.has(label);
      if (looksLikeOther) mixed = true; else invalid += 1;
      continue;
    }
    if (end > anchorMin) continue; // 截至锚点尚未结束的段不纳入
    if (!byStart.has(start)) byStart.set(start, { bar: row, start, end });
  }
  if (mixed) {
    return {
      semantics, status: "ambiguous", expected, byStart: new Map(), invalid,
      reason: "同组混用开始标与结束标",
    };
  }
  const status = byStart.size === 0 ? "missing" : byStart.size >= expected ? "covered" : "partial";
  return { semantics, status, expected, byStart, invalid, reason: null };
}

function hhmm(minute: number): string {
  return `${String(Math.floor(minute / 60)).padStart(2, "0")}:${String(minute % 60).padStart(2, "0")}`;
}

/**
 * 分时覆盖读面：只认目标日交易时段内、截至锚点已结束、截止前已可得的分时段。
 * 30m 组不合格（含时标无法判定）时不遮住合格的 60m 回退；两者都不合格就是明确缺口。
 * 逐指数给出应到/实到段数与语义；汇总按频率分开，不造 30m/60m 混算比例。
 */
export async function intradayMarketCoverage(
  db: pg.Pool,
  dateValue: string,
  timezone: string,
  options: { anchorAt: string; cutoff: string; codes?: readonly string[] },
): Promise<IntradayCoverageResult> {
  const codes = options.codes ?? MARKET_FACT_INDICES.map((index) => index.code);
  const anchorMin = anchoredMinuteOfDay(options.anchorAt, timezone);
  const { rows } = await db.query<{
    code: string; name: string; freq: string; bar_time: string;
    open: number; high: number; low: number; close: number;
    volume: number | null; turnover: number | null; fetched_at: string | null;
  }>(
    `SELECT i.code, i.name, b.freq,
            to_char(b.bar_time AT TIME ZONE $3, 'YYYY-MM-DD HH24:MI') AS bar_time,
            b.open::float8, b.high::float8, b.low::float8, b.close::float8,
            b.volume::float8, b.turnover::float8, b.fetched_at::text AS fetched_at
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = ANY($1::text[]) AND b.bar_date = $2::date AND b.freq IN ('30m', '60m')
        AND b.fetched_at <= $4::timestamptz
      ORDER BY i.code, b.bar_time`,
    [[...codes], dateValue, timezone, options.cutoff],
  );

  const groups = new Map<string, Array<Record<string, unknown>>>();
  for (const row of rows as unknown as Array<Record<string, unknown>>) {
    const key = `${String(row.code)}|${String(row.freq)}`;
    const list = groups.get(key) ?? [];
    list.push(row);
    groups.set(key, list);
  }

  const segments: Array<IntradaySegment & { ref: string }> = [];
  const indices: IntradayCoverageIndex[] = [];
  const gaps: string[] = [];
  const fetched: string[] = [];
  const byFreq: Record<IntradayFreq, { indices: number; covered_bars: number; expected_bars: number }> = {
    "30m": { indices: 0, covered_bars: 0, expected_bars: 0 },
    "60m": { indices: 0, covered_bars: 0, expected_bars: 0 },
  };

  for (const index of MARKET_FACT_INDICES.filter((item) => codes.includes(item.code))) {
    const a30 = analyzeGroup(groups.get(`${index.code}|30m`) ?? [], "30m", anchorMin);
    const a60 = analyzeGroup(groups.get(`${index.code}|60m`) ?? [], "60m", anchorMin);
    const has30Rows = (groups.get(`${index.code}|30m`) ?? []).length > 0;
    const has60Rows = (groups.get(`${index.code}|60m`) ?? []).length > 0;

    // 30m 不合格时明确记缺口，并允许合格 60m 回退，不被 30m 的坏行遮住。
    if (has30Rows && a30.status !== "covered" && a30.status !== "partial") {
      gaps.push(a30.status === "ambiguous"
        ? `LABEL_SEMANTICS_AMBIGUOUS：${index.code} 30m ${a30.reason ?? "时标无法判定"}，未作为证据`
        : `NO_QUALIFIED_DATA：${index.code} 30m 无合格分时段（无效标签 ${a30.invalid} 行）`);
    }
    const chosen: IntradayFreq | null =
      (a30.status === "covered" || a30.status === "partial") && a30.byStart.size > 0 ? "30m"
        : (a60.status === "covered" || a60.status === "partial") && a60.byStart.size > 0 ? "60m"
          : null;
    const analysis = chosen === "30m" ? a30 : chosen === "60m" ? a60 : a30;
    const freq = chosen;

    if (!freq) {
      const status = a30.status === "ambiguous" || a60.status === "ambiguous" ? "ambiguous"
        : (has30Rows || has60Rows) ? "missing" : "missing";
      indices.push({
        code: index.code, name: index.name, freq: null, label_semantics: null,
        expected_bars: 0, covered_bars: 0, missing_volume: 0, missing_turnover: 0,
        invalid_labels: a30.invalid + a60.invalid, status,
      });
      if (!has30Rows && !has60Rows) {
        gaps.push(`NO_QUALIFIED_DATA：${index.code} ${dateValue} 无 30m/60m 分时`);
      } else if (a60.status === "ambiguous") {
        gaps.push(`LABEL_SEMANTICS_AMBIGUOUS：${index.code} 60m ${a60.reason ?? "时标无法判定"}，未作为证据`);
      }
      continue;
    }

    const ordered = [...analysis.byStart.values()].sort((a, b) => a.start - b.start);
    const points: IntradayPoint[] = ordered.map((item) => {
      const bar = item.bar as {
        open: number; high: number; low: number; close: number;
        volume: number | null; turnover: number | null;
      };
      return {
        time: `${dateValue} ${hhmm(item.start)}`,
        open: bar.open, high: bar.high, low: bar.low, close: bar.close,
        volume: bar.volume, turnover: bar.turnover,
        ref: `intraday_${freq}:${index.code}:${dateValue}:${hhmm(item.start)}`,
      };
    });
    for (const item of ordered) {
      const at = (item.bar as { fetched_at?: string | null }).fetched_at;
      if (at) fetched.push(at);
    }
    const missingVolume = points.filter((point) => point.volume === null || point.volume === undefined).length;
    const missingTurnover = points.filter((point) => point.turnover === null || point.turnover === undefined).length;
    const covered = points.length;
    const expected = analysis.expected;
    const status = covered === 0 ? "missing" : covered >= expected ? "covered" : "partial";
    indices.push({
      code: index.code, name: index.name, freq, label_semantics: analysis.semantics,
      expected_bars: expected, covered_bars: covered,
      missing_volume: missingVolume, missing_turnover: missingTurnover,
      invalid_labels: analysis.invalid, status,
    });
    if (covered > 0) {
      segments.push({
        code: index.code, name: index.name, freq, points,
        ref: `intraday_${freq}:${index.code}:${dateValue}`,
      });
    }
    byFreq[freq].indices += 1;
    byFreq[freq].covered_bars += covered;
    byFreq[freq].expected_bars += expected;
    if (status === "partial") {
      gaps.push(`COVERAGE_PARTIAL：${index.code} ${freq} 仅 ${covered}/${expected} 段`
        + `（时标语义 ${analysis.semantics === "end" ? "结束标" : "开始标"}，截至锚点应有 ${expected} 段）`);
    }
    if (missingVolume > 0) gaps.push(`VOLUME_MISSING：${index.code} ${missingVolume} 段缺成交量`);
    if (missingTurnover > 0) gaps.push(`TURNOVER_MISSING：${index.code} ${missingTurnover} 段缺成交额`);
    if (analysis.invalid > 0) {
      gaps.push(`INVALID_SEGMENTS：${index.code} ${analysis.invalid} 段标签不在交易时段网格内，已剔除`);
    }
  }

  fetched.sort();
  return {
    trade_date: dateValue,
    segments,
    indices,
    coverage: {
      covered_indices: segments.length,
      total_indices: indices.length,
      by_freq: byFreq,
    },
    source_times: fetched.length > 0
      ? { earliest: fetched[0]!, latest: fetched[fetched.length - 1]! }
      : { earliest: null, latest: null },
    session_rule: `仅接受 ${timezone} 交易时段内（09:30-11:30、13:00-15:00）的分段；`
      + "按整组判定的时标语义规范成区间，区间结束不得晚于行情锚点；30m/60m 分开统计",
    gaps,
  };
}
