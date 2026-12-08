// 服务端确定性计算的盘面结构量：分时指标、市场总额与广度序列、波段结构位。
// 原则：指标一律服务端算完再下发，不让模型自己做算术；缺数显式留空，不拿相近数据顶替。
import type pg from "pg";
import { FIVE_INDICES } from "./market-indices.js";
import type { IndexDailyBar, IntradayPoint, IntradaySegment } from "./market-expectation-service.js";

export interface ResearchBar extends IndexDailyBar {
  freq: "day" | "30m" | "60m";
  time: string;
  adjustment: string | null;
  raw_close: number | null;
  volume_unit: string | null;
  channel: string | null;
  return_basis?: "raw" | "same_adjustment" | null;
}

/** 个股和所属板块的有界行情读取，日期与截止均由业务运行指定。 */
export async function readResearchBars(db: Pick<pg.Pool, "query">, input: {
  code: string; date: string; cutoff: string; freq: "day" | "30m" | "60m"; count: number;
}): Promise<ResearchBar[]> {
  const { rows } = await db.query<ResearchBar>(
    `SELECT * FROM (
       SELECT i.code, i.name, b.bar_date::text AS date,
              to_char(b.bar_time AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD HH24:MI') AS time,
              b.open::float8, b.high::float8, b.low::float8, b.close::float8,
              b.close_raw::float8 AS raw_close, b.prev_close::float8 AS prev_close,
              b.volume::float8, b.turnover::float8, b.volume_unit,
              b.adjustment, b.channel, b.fetched_at::text
         FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
        WHERE i.code=$1 AND b.freq=$2 AND b.bar_date <= $3::date
          AND b.fetched_at <= $4::timestamptz AND b.bar_time <= $4::timestamptz AND b.close > 0
        ORDER BY b.bar_date DESC, b.bar_time DESC LIMIT $5
     ) selected ORDER BY date, time`,
    [input.code, input.freq, input.date, input.cutoff, Math.min(Math.max(input.count, 1), input.freq === "day" ? 250 : 120)],
  );
  const openDates = input.freq === "day" && rows.length > 0 ? (await db.query<{ date: string; prev: string | null }>(
    `SELECT trade_date::text AS date, prev::text FROM (
       SELECT trade_date, lag(trade_date) OVER (ORDER BY trade_date) AS prev
       FROM market_trading_day WHERE is_open AND trade_date <= $2::date
     ) d WHERE trade_date >= $1::date`, [rows[0]!.date, input.date],
  )).rows : [];
  const previousDayByDate = new Map(openDates.map((row) => [row.date, row.prev]));
  let closes: number[] = [];
  return rows.map((row, index) => {
    const previous = index > 0 ? rows[index - 1] : undefined;
    const comparable = previous?.adjustment === row.adjustment && previous?.close != null
      && previous.close > 0 && (input.freq !== "day" || previous.date === previousDayByDate.get(row.date));
    if (!comparable) closes = [];
    closes.push(row.close ?? Number.NaN);
    // 日内相邻柱收益不能与日线前收混用。原始价与原始前收配对，缺原始价时只比较同复权序列。
    const rawBasis = input.freq === "day" && row.prev_close != null && row.prev_close > 0
      && (row.raw_close != null || row.adjustment === "none");
    const prevClose = rawBasis ? row.prev_close : comparable ? previous!.close : null;
    const close = rawBasis ? row.raw_close ?? row.close : row.close;
    const returnPct = close != null && prevClose != null && prevClose > 0 ? (close / prevClose - 1) * 100 : null;
    return {
      ...row, freq: input.freq, prev_close_raw: row.prev_close,
      prev_close: prevClose,
      prev_close_source: rawBasis ? "source" : comparable && input.freq === "day" ? "previous_open" : null,
      prev_close_date: input.freq === "day" && prevClose !== null ? previousDayByDate.get(row.date) ?? null : null,
      return_basis: rawBasis ? "raw" : comparable ? "same_adjustment" : null,
      return_pct: returnPct === null ? null : Math.round(returnPct * 100) / 100,
      ma5: sma(closes, 5), ma10: sma(closes, 10), ma20: sma(closes, 20), ma60: sma(closes, 60),
      ref: input.freq === "day" ? `market_bar:${row.code}:${row.date}` : `intraday_${input.freq}:${row.code}:${row.time.replace(" ", ":")}`,
    };
  });
}

/** 当前个股研究按需补缺的分时。历史回放不调用，补写仅限已有目录的标的和明确开市日。 */
export async function collectResearchIntraday(db: pg.Pool, input: { code: string; date: string; runId?: string }): Promise<string[]> {
  if (!/^\d{6}\.(SH|SZ)$/.test(input.code)) return [];
  const { readGuardEnv, assertWorkbenchWriteAllowed } = await import("./write-guard.js");
  const guard = readGuardEnv();
  if (guard.mode !== "takeover" || !guard.writeEnabled || !guard.takeoverConfirmed || !guard.capabilities.includes("collect")) return [];
  await assertWorkbenchWriteAllowed(db, "collect");
  const { rows } = await db.query<{ date: string }>(
    `WITH wanted AS (SELECT trade_date FROM market_trading_day
                      WHERE is_open AND trade_date <= $2::date ORDER BY trade_date DESC LIMIT 8)
     SELECT w.trade_date::text AS date FROM wanted w
       JOIN market_instrument i ON i.code=$1 AND i.kind IN ('stock','index','etf')
       LEFT JOIN market_bar b ON b.instrument_id=i.id AND b.bar_date=w.trade_date AND b.freq='30m'
           AND b.close > 0 AND to_char(b.bar_time AT TIME ZONE 'Asia/Shanghai','HH24:MI') IN
             ('10:00','10:30','11:00','11:30','13:30','14:00','14:30','15:00')
      GROUP BY w.trade_date HAVING count(DISTINCT b.bar_time) < 8`, [input.code, input.date],
  );
  if (rows.length === 0) return [];
  const { rows: attempts } = await db.query<{ exists: boolean }>(
    `SELECT EXISTS (SELECT 1 FROM market_fetch_run
       WHERE started_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Shanghai') AT TIME ZONE 'Asia/Shanghai'
         AND scope->'instruments' @> $1::jsonb AND scope->>'freq'='30m'
         AND scope->'range'->>'end' >= $2) AS exists`, [JSON.stringify([input.code]), input.date],
  );
  if (attempts[0]?.exists) return [];
  const { fetchMissingBars } = await import("../../datasource/service.js");
  const { withMarketMutationLock } = await import("../../datasource/mutation-lock.js");
  try {
    await withMarketMutationLock(db, "bar", () => fetchMissingBars(db, {
      code: input.code, freq: "30m", dates: rows.map((row) => row.date),
    }, { jobRunId: input.runId }));
    return [];
  } catch (error) {
    return [`${input.code} 分时补采失败：${(error as Error).message}`];
  }
}

/** 简单移动平均：样本不够就 null，不拿短窗冒充。 */
export function sma(values: number[], window: number): number | null {
  if (values.length < window) return null;
  const slice = values.slice(-window);
  if (slice.some((value) => !Number.isFinite(value))) return null;
  return Math.round((slice.reduce((total, value) => total + value, 0) / window) * 10000) / 10000;
}

/** EMA 序列（用于 MACD）：首值取首样本，与常见口径一致。 */
export function emaSeries(values: number[], window: number): number[] {
  if (values.length === 0) return [];
  const k = 2 / (window + 1);
  const out = [values[0]!];
  for (let i = 1; i < values.length; i += 1) {
    out.push(values[i]! * k + out[i - 1]! * (1 - k));
  }
  return out;
}

export interface MacdPoint { dif: number | null; dea: number | null; hist: number | null }

/** MACD(12,26,9)：样本不足 26 根时全为 null，不硬凑。 */
export function macdSeries(closes: number[]): MacdPoint[] {
  const ema12 = emaSeries(closes, 12);
  const ema26 = emaSeries(closes, 26);
  const difs = closes.map((_, i) => Math.round((ema12[i]! - ema26[i]!) * 10000) / 10000);
  const deas = emaSeries(difs, 9).map((value) => Math.round(value * 10000) / 10000);
  return closes.map((_, i) => ({
    dif: closes.length >= 26 ? difs[i]! : null,
    dea: closes.length >= 26 ? deas[i]! : null,
    hist: closes.length >= 26 ? Math.round((difs[i]! - deas[i]!) * 2 * 10000) / 10000 : null,
  }));
}

/** 金叉/死叉时点：只在样本足够时判定。 */
export function macdCrosses(points: MacdPoint[], times: string[]): Array<{ at: string; type: "golden" | "dead" }> {
  const out: Array<{ at: string; type: "golden" | "dead" }> = [];
  for (let i = 1; i < points.length; i += 1) {
    const prev = points[i - 1]!, cur = points[i]!;
    if (prev.dif === null || cur.dif === null || prev.dea === null || cur.dea === null) continue;
    if (prev.dif <= prev.dea && cur.dif > cur.dea) out.push({ at: times[i]!, type: "golden" });
    if (prev.dif >= prev.dea && cur.dif < cur.dea) out.push({ at: times[i]!, type: "dead" });
  }
  return out;
}

export interface IntradayBarView extends IntradayPoint {
  /** 该段相对前一交易日的同一时段成交额环比（%）；无基准就是 null。 */
  turnover_vs_prev_day_pct: number | null;
}

export interface IntradayDigest {
  code: string;
  name: string;
  freq: string;
  bars: IntradayBarView[];
  /** 当日最高/最低出现在哪一段：只有收盘价看不出冲高回落或尾盘新低。 */
  day_high: { time: string; price: number } | null;
  day_low: { time: string; price: number } | null;
  /** 早盘/午后成交额与占比，用来分辨量能是集中在开盘还是尾盘。 */
  session_turnover: { morning: number | null; afternoon: number | null; morning_share_pct: number | null };
  indicators: {
    ma5: number | null; ma10: number | null; ma20: number | null; ma60: number | null;
    macd: MacdPoint | null;
    crosses_today: Array<{ at: string; type: "golden" | "dead" }>;
  };
  note: string;
}

/** 昨日同一时段的成交额，用来算同段环比。 */
async function priorDayTurnoverBySegment(
  db: pg.Pool, code: string, dateValue: string, freq: string, timezone: string, cutoff?: string,
): Promise<Map<string, number>> {
  const { rows } = await db.query<{ t: string; turnover: number | null }>(
    `SELECT to_char(b.bar_time AT TIME ZONE $3, 'HH24:MI') AS t, b.turnover::float8
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $1 AND b.freq = $2
        AND b.bar_date = (SELECT max(trade_date) FROM market_trading_day WHERE is_open AND trade_date < $4::date)
        ${cutoff ? "AND b.fetched_at <= $5::timestamptz" : ""}`,
    cutoff ? [code, freq, timezone, dateValue, cutoff] : [code, freq, timezone, dateValue],
  );
  return new Map(rows.filter((row) => row.turnover !== null).map((row) => [row.t.slice(0, 5), row.turnover!]));
}

/** 近 N 根分时收盘：算 30m 均线与 MACD。 */
async function recentIntradayCloses(
  db: pg.Pool, code: string, dateValue: string, freq: string, timezone: string, bars: number, cutoff?: string,
): Promise<{ closes: number[]; times: string[] }> {
  const { rows } = await db.query<{ t: string; close: number }>(
    `SELECT to_char(b.bar_time AT TIME ZONE $3, 'YYYY-MM-DD HH24:MI') AS t, b.close::float8
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $1 AND b.freq = $2 AND b.bar_date <= $4::date
      ${cutoff ? "AND b.fetched_at <= $5::timestamptz" : ""}
      ORDER BY b.bar_date DESC, b.bar_time DESC
      LIMIT ${cutoff ? "$6" : "$5"}`,
    cutoff ? [code, freq, timezone, dateValue, cutoff, bars] : [code, freq, timezone, dateValue, bars],
  );
  const ordered = [...rows].reverse();
  return { closes: ordered.map((row) => row.close), times: ordered.map((row) => row.t) };
}

/** 单指数分时摘要：OHLC + 量额 + 高低时段 + 早午盘额 + 30m 指标。 */
export async function buildIntradayDigest(
  db: pg.Pool,
  segment: IntradaySegment,
  input: { date: string; timezone: string; cutoff?: string },
): Promise<IntradayDigest> {
  const prior = await priorDayTurnoverBySegment(db, segment.code, input.date, segment.freq, input.timezone, input.cutoff)
    .catch(() => new Map<string, number>());
  const bars: IntradayBarView[] = segment.points.map((point) => {
    const prev = prior.get(point.time.slice(11, 16));
    const turnover = typeof point.turnover === "number" ? point.turnover : null;
    return {
      ...point,
      turnover_vs_prev_day_pct: prev && prev > 0 && turnover !== null
        ? Math.round(((turnover - prev) / prev) * 10000) / 100 : null,
    };
  });
  const highs = bars.filter((bar) => typeof bar.high === "number");
  const lows = bars.filter((bar) => typeof bar.low === "number");
  const dayHigh = highs.length > 0
    ? highs.reduce((best, bar) => (bar.high! > best.high! ? bar : best)) : null;
  const dayLow = lows.length > 0
    ? lows.reduce((best, bar) => (bar.low! < best.low! ? bar : best)) : null;
  // 新浪分时采用结束时标，11:30 是上午最后一个区间。
  const morning = bars.filter((bar) => bar.time.slice(11, 16) <= "11:30" && bar.time.slice(11, 16) >= "09:30");
  const afternoon = bars.filter((bar) => bar.time.slice(11, 16) >= "13:00");
  const sum = (list: IntradayBarView[]) => {
    const values = list.map((bar) => bar.turnover).filter((v): v is number => typeof v === "number" && Number.isFinite(v) && v >= 0);
    const expected = segment.freq === "60m" ? 2 : 4;
    return list.length === expected && values.length === expected ? Math.round(values.reduce((t, v) => t + v, 0)) : null;
  };
  const morningSum = sum(morning), afternoonSum = sum(afternoon);
  const totalSum = (morningSum ?? 0) + (afternoonSum ?? 0);

  const { closes, times } = await recentIntradayCloses(db, segment.code, input.date, segment.freq, input.timezone, 70, input.cutoff)
    .catch(() => ({ closes: [], times: [] }));
  const points = macdSeries(closes);
  const todayTimes = times.slice(-bars.length);
  const todayPoints = points.slice(-bars.length);
  return {
    code: segment.code,
    name: segment.name,
    freq: segment.freq,
    bars,
    day_high: dayHigh ? { time: dayHigh.time, price: dayHigh.high! } : null,
    day_low: dayLow ? { time: dayLow.time, price: dayLow.low! } : null,
    session_turnover: {
      morning: morningSum, afternoon: afternoonSum,
      morning_share_pct: totalSum > 0 && morningSum !== null && afternoonSum !== null ? Math.round((morningSum / totalSum) * 10000) / 100 : null,
    },
    indicators: {
      ma5: sma(closes, 5), ma10: sma(closes, 10), ma20: sma(closes, 20), ma60: sma(closes, 60),
      macd: todayPoints.at(-1) ?? null,
      crosses_today: macdCrosses(todayPoints, todayTimes),
    },
    note: closes.length < 60
      ? `近 ${closes.length} 根分时不足以算 MA60/MACD 全量，已按可得样本给出，缺的为 null`
      : "30m 指标按近 70 根滚动计算，最后一个点对应当日收盘",
  };
}

/** 全市场不重复口径总成交额：只加股票，不把指数/板块/基金加进来。 */
export async function marketTurnover(db: pg.Pool, dateValue: string, cutoff?: string): Promise<number | null> {
  const { rows } = await db.query<{ total: number | null; known: number; bars: number; universe: number }>(
    `SELECT SUM(b.turnover) FILTER (WHERE b.turnover > 0)::float8 AS total,
            count(*) FILTER (WHERE b.turnover > 0)::int AS known, count(*)::int AS bars,
            (SELECT count(*)::int FROM market_instrument WHERE kind = 'stock' AND lifecycle_status = 'active') AS universe
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE b.freq = 'day' AND b.bar_date = $1::date AND i.kind = 'stock'
        ${cutoff ? "AND b.fetched_at <= $2::timestamptz" : ""}`,
    cutoff ? [dateValue, cutoff] : [dateValue],
  );
  const row = rows[0];
  return row ? coveredTurnover(row.total, row.known, Math.max(row.bars, row.universe)) : null;
}

/** 低覆盖样本只展示已核合计与覆盖，不参与全市场/板块成交额环比。 */
export function coveredTurnover(sum: number | null, known: number, expected: number): number | null {
  return expected > 0 && known / expected >= 0.95 && sum !== null && Number.isFinite(sum) && sum > 0
    ? Math.round(sum) : null;
}

export interface BreadthDayPoint {
  date: string;
  comparable: number;
  advancers: number;
  decliners: number;
  flat: number;
  median_return_pct: number | null;
  up_over_3pct: number;
  down_over_3pct: number;
  turnover: number | null;
  turnover_observed?: number | null;
  turnover_coverage?: { known: number; expected: number };
  turnover_vs_prev_pct: number | null;
}

/** 近五开市日广度序列：每日都用该日的上一开市日算，可复算。 */
export async function breadthHistory(db: pg.Pool, dateValue: string, count: number, cutoff?: string): Promise<BreadthDayPoint[]> {
  const { rows: days } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day
      WHERE is_open AND trade_date <= $1::date ORDER BY trade_date DESC LIMIT $2`,
    [dateValue, count + 1],
  );
  const ordered = days.map((row) => row.d).reverse();
  const out: BreadthDayPoint[] = [];
  const universe = (await db.query<{ n: number }>(
    "SELECT count(*)::int AS n FROM market_instrument WHERE kind = 'stock' AND lifecycle_status = 'active'",
  )).rows[0]?.n ?? 0;
  for (let i = 1; i < ordered.length; i += 1) {
    const date = ordered[i]!, prev = ordered[i - 1]!;
    const { rows } = await db.query<{ ret: number | null; turnover: number | null }>(
      `SELECT CASE WHEN t.close_raw > 0 AND t.prev_close > 0 THEN (t.close_raw / t.prev_close - 1) * 100
                   WHEN t.close > 0 AND p.close > 0 AND t.adjustment = p.adjustment
                    ${cutoff ? "AND p.fetched_at <= $3::timestamptz" : ""}
                   THEN (t.close / p.close - 1) * 100 END::float8 AS ret,
              t.turnover::float8 AS turnover
         FROM market_bar t
         JOIN market_instrument i ON i.id = t.instrument_id AND i.kind = 'stock'
         LEFT JOIN market_bar p ON p.instrument_id = t.instrument_id AND p.freq = 'day' AND p.bar_date = $2::date
        WHERE t.freq = 'day' AND t.bar_date = $1::date
          ${cutoff ? "AND t.fetched_at <= $3::timestamptz" : ""}`,
      cutoff ? [date, prev, cutoff] : [date, prev],
    );
    const values = rows.map((row) => row.ret).filter((v): v is number => v !== null && Number.isFinite(v));
    const sorted = [...values].sort((a, b) => a - b);
    const median = sorted.length === 0 ? null
      : sorted.length % 2 === 1 ? sorted[(sorted.length - 1) / 2]!
        : (sorted[sorted.length / 2 - 1]! + sorted[sorted.length / 2]!) / 2;
    const amounts = rows.map((row) => row.turnover).filter((v): v is number => typeof v === "number" && Number.isFinite(v) && v > 0);
    const turnover = amounts.reduce((total, value) => total + value, 0);
    const expected = Math.max(rows.length, universe);
    out.push({
      date, comparable: values.length,
      advancers: values.filter((v) => v > 0).length,
      decliners: values.filter((v) => v < 0).length,
      flat: values.filter((v) => v === 0).length,
      median_return_pct: median === null ? null : Math.round(median * 100) / 100,
      up_over_3pct: values.filter((v) => v >= 3).length,
      down_over_3pct: values.filter((v) => v <= -3).length,
      turnover: coveredTurnover(turnover, amounts.length, expected),
      turnover_observed: turnover > 0 ? Math.round(turnover) : null,
      turnover_coverage: { known: amounts.length, expected },
      turnover_vs_prev_pct: null,
    });
  }
  // 环比：同口径逐日相除
  return out.map((point, i) => {
    const prev = out[i - 1];
    return {
      ...point,
      turnover_vs_prev_pct: prev?.turnover && point.turnover
        ? Math.round(((point.turnover - prev.turnover) / prev.turnover) * 10000) / 100 : null,
    };
  });
}

export interface StructureLevels {
  code: string;
  name: string;
  /** 波段强压力/支撑：前高、前低，带日期。 */
  prior_high: { price: number; date: string; lookback: number } | null;
  prior_low: { price: number; date: string; lookback: number } | null;
  /**
   * 连续放量区：至少两个相邻开市日成交额同时高于对照窗口均值，
   * 给出起止日期、聚合口径与引用；没有合格区间就是 null，不拿单日高成交冒充。
   */
  volume_cluster: {
    price: number;
    from: string;
    to: string;
    days: number;
    avg_turnover: number;
    baseline_turnover: number;
    ratio: number;
    refs: string[];
    basis: string;
  } | null;
  /** 单日高成交保留为可选观察（不是中枢，也不能当硬门禁）。 */
  volume_center_observation: { price: number; date: string; turnover: number } | null;
  /** 盘中观察位：前日高低与分时均线，只作观察，不当波段目标。 */
  intraday_watch: { prev_high: number | null; prev_low: number | null; ma20_30m: number | null };
  /** 趋势位置参考线。 */
  ma: { ma20: number | null; ma60: number | null };
  window: { days: number; from: string | null; to: string | null };
  note: string;
}

/** 从近 60–120 个开市日提取明确结构锚点；没有就是 null，不用 -1% 凑数。 */
export function extractStructureLevels(
  code: string, name: string, bars: IndexDailyBar[], ma20_30m: number | null,
): StructureLevels {
  const usable = bars.filter((bar) => bar.high !== null && bar.low !== null && bar.close !== null);
  const window = { days: usable.length, from: usable[0]?.date ?? null, to: usable.at(-1)?.date ?? null };
  if (usable.length === 0) {
    return {
      code, name, prior_high: null, prior_low: null, volume_cluster: null, volume_center_observation: null,
      intraday_watch: { prev_high: null, prev_low: null, ma20_30m },
      ma: { ma20: null, ma60: null }, window,
      note: "没有可用日线，结构位留空（缺项）",
    };
  }
  const last = usable.at(-1)!;
  const prior = usable.slice(0, -1);
  const highRow = prior.reduce<IndexDailyBar | null>((best, bar) =>
    !best || bar.high! > best.high! ? bar : best, null);
  const lowRow = prior.reduce<IndexDailyBar | null>((best, bar) =>
    !best || bar.low! < best.low! ? bar : best, null);
  // 连续放量区：相邻 ≥2 个开市日成交额都高于对照窗口均值，价格取这些天的 HLC 均值
  const cluster = continuousVolumeCluster(usable);
  // 单日高成交只作可选观察，不叫中枢也不当硬门禁
  const volumeRow = usable.filter((bar) => typeof bar.turnover === "number")
    .reduce<IndexDailyBar | null>((best, bar) =>
      !best || (bar.turnover ?? 0) > (best.turnover ?? 0) ? bar : best, null);
  return {
    code, name,
    prior_high: highRow ? { price: highRow.high!, date: highRow.date, lookback: usable.length } : null,
    prior_low: lowRow ? { price: lowRow.low!, date: lowRow.date, lookback: usable.length } : null,
    volume_cluster: cluster,
    volume_center_observation: volumeRow
      ? { price: Math.round(((volumeRow.high! + volumeRow.low! + volumeRow.close!) / 3) * 100) / 100,
        date: volumeRow.date, turnover: volumeRow.turnover ?? 0 }
      : null,
    intraday_watch: { prev_high: last.high, prev_low: last.low, ma20_30m },
    ma: { ma20: last.ma20, ma60: last.ma60 },
    window,
    note: "前高/前低取窗口内（不含当日）最高最低；连续放量区按「对照窗口均值 ×1.2 以上且至少两个相邻开市日」聚合，"
      + "价格取这些天的最高/最低/收盘均值；无合格区间时标缺，单日高成交只作可选观察",
  };
}

/**
 * 连续放量区：在给定期数内，找成交额连续 ≥2 个开市日高于对照均值的区间。
 * 只取最长（长度相同取更近）的一段；口径写明，便于用同一批日线复算。
 */
export function continuousVolumeCluster(bars: IndexDailyBar[]): StructureLevels["volume_cluster"] {
  const usable = bars.filter((bar) => typeof bar.turnover === "number" && (bar.turnover ?? 0) > 0);
  if (usable.length < 3) return null;
  const mean = usable.reduce((total, bar) => total + bar.turnover!, 0) / usable.length;
  if (!(mean > 0)) return null;
  const threshold = mean * 1.2;
  let best: { start: number; end: number; avg: number } | null = null;
  let i = 0;
  while (i < usable.length) {
    if (usable[i]!.turnover! < threshold) { i += 1; continue; }
    let j = i;
    while (j + 1 < usable.length && usable[j + 1]!.turnover! >= threshold) j += 1;
    const days = j - i + 1;
    const avg = usable.slice(i, j + 1).reduce((total, bar) => total + bar.turnover!, 0) / days;
    // 至少要两个相邻开市日；单日高成交不算区间
    if (days >= 2 && (!best || days >= (best.end - best.start + 1))) best = { start: i, end: j, avg };
    i = j + 1;
  }
  if (!best) return null;
  const slice = usable.slice(best.start, best.end + 1);
  const price = slice.reduce((total, bar) => total + (bar.high! + bar.low! + bar.close!) / 3, 0) / slice.length;
  return {
    price: Math.round(price * 100) / 100,
    from: slice[0]!.date,
    to: slice.at(-1)!.date,
    days: slice.length,
    avg_turnover: Math.round(best.avg),
    baseline_turnover: Math.round(mean),
    ratio: Math.round((best.avg / mean) * 100) / 100,
    refs: slice.map((bar) => bar.ref),
    basis: `对照窗口 ${usable.length} 个开市日均额 ×1.2；价格口径=各日(最高+最低+收盘)/3 再平均`,
  };
}

/** 近 N 个开市日的指数日线（供结构位与趋势），带显式代码。 */
export async function indexStructureBars(
  db: pg.Pool, dateValue: string, lookback: number, cutoff?: string,
  indices: readonly { code: string; name: string }[] = FIVE_INDICES,
): Promise<IndexDailyBar[][]> {
  const { rows: days } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day WHERE is_open AND trade_date <= $1::date
      ORDER BY trade_date DESC LIMIT $2`, [dateValue, lookback]);
  const ordered = days.map((row) => row.d).reverse();
  if (ordered.length === 0) return [];
  // 前收只能取交易日历上精确的上一开市日：多拿一根更早的日线当它的前收，
  // 那根若缺失就留空，不用再往前的记录顶替。
  const { rows: priorRows } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date
      ORDER BY trade_date DESC LIMIT 1`, [ordered[0]!]);
  const priorDay = priorRows[0]?.d ?? null;
  const queried = priorDay ? [priorDay, ...ordered] : [...ordered];
  const out: IndexDailyBar[][] = [];
  for (const index of indices) {
    const { rows } = await db.query<{
      bar_date: string; open: number; high: number; low: number; close: number;
      prev_close: number | null; volume: number | null; turnover: number | null; fetched_at: string | null;
    }>(
      `SELECT b.bar_date::text, b.open::float8, b.high::float8, b.low::float8, b.close::float8,
              b.prev_close::float8 AS prev_close, b.volume::float8, b.turnover::float8,
              b.fetched_at::text AS fetched_at
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = ANY($2::date[])
          ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}
        ORDER BY b.bar_date`,
      cutoff ? [index.code, queried, cutoff] : [index.code, queried],
    );
    if (rows.length === 0) continue;
    const closeByDate = new Map(rows.map((row) => [row.bar_date, row.close]));
    const visible = rows.filter((row) => ordered.includes(row.bar_date));
    if (visible.length === 0) continue;
    const closes = visible.map((row) => row.close);
    // 前收按交易日历的相邻开市日取，不按“上一根有数据的行”：中间开市日缺 K 时必须留空。
    const seqIndex = new Map(queried.map((day, position) => [day, position]));
    out.push(visible.map((row, position) => {
      const position0 = seqIndex.get(row.bar_date);
      const prevDate = typeof position0 === "number" && position0 > 0 ? queried[position0 - 1]! : null;
      const priorClose = prevDate ? closeByDate.get(prevDate) : undefined;
      const source = row.prev_close;
      const prevClose = source ?? (typeof priorClose === "number" ? priorClose : null);
      const prevSource: "source" | "previous_open" | null = source !== null && source !== undefined
        ? "source" : (typeof priorClose === "number" ? "previous_open" : null);
      return {
        code: index.code, name: index.name, date: row.bar_date,
        open: row.open, high: row.high, low: row.low, close: row.close,
        prev_close: prevClose,
        prev_close_raw: row.prev_close,
        prev_close_source: prevSource,
        fetched_at: row.fetched_at ?? null,
        prev_close_date: prevClose === null ? null : (prevDate ?? null),
        return_pct: prevClose && prevClose > 0
          ? Math.round((row.close / prevClose - 1) * 10000) / 100 : null,
        volume: row.volume, turnover: row.turnover,
        ma5: sma(closes.slice(0, position + 1), 5),
        ma10: sma(closes.slice(0, position + 1), 10),
        ma20: sma(closes.slice(0, position + 1), 20),
        ma60: sma(closes.slice(0, position + 1), 60),
        ref: `market_bar:${index.code}:${row.bar_date}`,
      };
    }));
  }
  return out;
}

/** 板块摘要降噪：行业与高成交概念各取领涨/领跌代表，其余只给缩略排名。 */
export interface SectorHighlights {
  /** 情绪类板块单列：与行业/概念分开，避免混进行业统计。 */
  sentiment: Array<Record<string, unknown>>;
  industry_leaders: Array<Record<string, unknown>>;
  industry_laggards: Array<Record<string, unknown>>;
  concept_leaders: Array<Record<string, unknown>>;
  concept_laggards: Array<Record<string, unknown>>;
  /** 全量缩略排名：代码:当日涨跌，按成交额从大到小，便于模型知道还有哪些没展开。 */
  ranking: string[];
  counts: { industry: number; concept: number };
  note: string;
}

const compactRow = (row: import("./market-expectation-service.js").SectorDigestRow) => ({
  code: row.code, name: row.name,
  close: row.close, turnover: row.turnover,
  ret_1d: row.ret_1d, rel_1d: row.rel_1d, advance_ratio: row.advance_ratio,
  ret_5d: row.ret_5d, rel_5d: row.rel_5d, comparable: row.comparable, members: row.members,
  turnover_ratio: row.turnover_ratio, turnover_coverage: row.turnover_coverage,
  ref: row.ref,
});

/** 情绪类板块：按名称规则判定，绝不按代码前缀猜（883xxx 既有情绪也有些概念）。 */
const SENTIMENT_NAME = /昨日涨停|昨日连板|昨日触板|涨停|连板|炸板|情绪|封板/u;
export function isSentimentBoard(row: { code: string; name: string; type: string }): boolean {
  return SENTIMENT_NAME.test(row.name);
}

export function sectorHighlights(
  sectors: import("./market-expectation-service.js").SectorDigestRow[],
  limit = 10,
): SectorHighlights {
  const sentimentRows = sectors.filter((row) => isSentimentBoard(row));
  const rest = sectors.filter((row) => !isSentimentBoard(row));
  const valued = rest.filter((row) => row.ret_1d !== null);
  const byReturn = [...valued].sort((a, b) => (b.ret_1d ?? 0) - (a.ret_1d ?? 0));
  const byTurnover = [...sectors].sort((a, b) => (b.turnover ?? 0) - (a.turnover ?? 0));
  // 高成交概念：成交额前 1/3 里再分涨跌，避免小板块噪声
  const conceptByTurnover = byTurnover.filter((row) => row.type === "concept" && !isSentimentBoard(row));
  const highTurnoverConcepts = conceptByTurnover.slice(0, Math.max(limit, Math.ceil(conceptByTurnover.length / 3)));
  const industries = rest.filter((row) => row.type === "industry");
  return {
    sentiment: sentimentRows.map(compactRow),
    industry_leaders: byReturn.filter((row) => row.type === "industry").slice(0, limit).map(compactRow),
    industry_laggards: byReturn.filter((row) => row.type === "industry").slice(-limit).reverse().map(compactRow),
    concept_leaders: [...highTurnoverConcepts].sort((a, b) => (b.ret_1d ?? 0) - (a.ret_1d ?? 0)).slice(0, limit).map(compactRow),
    concept_laggards: [...highTurnoverConcepts].sort((a, b) => (a.ret_1d ?? 0) - (b.ret_1d ?? 0)).slice(0, limit).map(compactRow),
    // 缩略排名只给代码与涨跌，正文与 K 线在冻结事实包里可回查
    ranking: byTurnover.slice(0, 60).map((row) => `${row.code}:${row.ret_1d ?? "缺"}`),
    counts: { industry: industries.length, concept: sectors.length - industries.length },
    note: `全量 ${sectors.length} 个板块（行业 ${industries.length}、概念 ${sectors.length - industries.length}）已冻结在本次事实包里；`
      + `另有情绪类板块 ${sentimentRows.length} 个已单列，不混进行业统计；`
      + "上面只给领涨领跌与高成交代表，缩略排名按成交额前 60，需要哪个再按代码回查",
  };
}
