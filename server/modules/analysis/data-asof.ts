// 行情时点门禁：as_of 必须来自本次可核数据（供应商/缓存时点），不能拿 ctx.now 冒充。
// 抓取时刻(fetched_at)与冻结时刻(captured_at)另行记录，与行情时点分开。
// 不与时钟比早晚：取数完成后按数据自带的时点往下走，只拦不是当天、时点未知、过期与偏差过大。
import { ApiError } from "../../http/router.js";

export interface DataStamp {
  /** 数据集名，用于缺项点名。 */
  dataset: string;
  /** 供应商或缓存给出的行情时点；未知就是 null。 */
  asOf: string | null;
  /** 本次抓取时刻（不参与行情时点判断，只留痕）。 */
  fetchedAt: string;
  /** 区间序列选出已完成区间的取数时点：判是否停更以它为准，缺省用 now。 */
  selectedAsOf?: string;
}

export interface AsOfResult {
  asOf: Date;
  /** 跨数据集允许的最大偏差（毫秒）。 */
  skewMs: number;
  stamps: DataStamp[];
}

/** 盘中允许的行情时点偏差：同一快照窗口内不同数据集不得超过这个跨度。 */
export const MAX_ASOF_SKEW_MS = 5 * 60_000;

/** 午休 11:30–13:00 不走 K 线。 */
const LUNCH_BREAK_MS = 90 * 60_000;

function beijingDate(date: Date): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(date);
}

/** 区间序列（30m、各类 K 线）按根计，不与即时报价同口径。 */
const isMinuteSeries = (dataset: string): boolean => /30m|_bar|bars/u.test(dataset);

/** 午休不交易：上午最后一根（11:30 收）之后、下午第一根收线之前没有新完成的区间，不算停更。 */
function lunchBreakBetween(at: number, now: number): number {
  const day = beijingDate(new Date(at));
  return at <= Date.parse(`${day}T11:30:00+08:00`) && now >= Date.parse(`${day}T13:00:00+08:00`)
    ? LUNCH_BREAK_MS : 0;
}

/**
 * 校验并选出本次运行的行情时点。
 * - 任一必需数据集时点未知 → 拒绝（MISSING_ASOF），不拿抓取时间兜底；
 * - 早于允许窗口 → 拒绝（ASOF_STALE）；不与当前时钟比早晚；
 * - 午休（业务时点 11:30）必须是可核的 11:30 时点，下午/昨收数据一律拒绝；
 * - 跨数据集偏差超过 MAX_ASOF_SKEW_MS → 拒绝（ASOF_SKEW）。
 */
export function resolveDataAsOf(input: {
  /** 本次业务时点（午休已钳制为 11:30）。 */
  analysisAt: Date;
  /** 目标交易日（北京自然日）：行情时点必须落在这一天。 */
  tradeDate?: string;
  /** 报价新鲜度上限（毫秒）：超过视为过期，不冒充当前。 */
  maxAgeMs?: number;
  /** 当前真实时刻，用于判断报价是否过期。 */
  now: Date;
  stamps: DataStamp[];
  requiredDatasets: string[];
}): AsOfResult {
  const byName = new Map(input.stamps.map((stamp) => [stamp.dataset, stamp]));
  for (const dataset of input.requiredDatasets) {
    const stamp = byName.get(dataset);
    if (!stamp || !stamp.asOf) {
      throw new ApiError(409, "MISSING_ASOF",
        `${dataset} 没有可核的行情时点，拒绝把抓取时间或未知时间当行情时点`);
    }
  }
  const parsed = input.stamps
    .map((stamp) => ({ stamp, at: stamp.asOf ? Date.parse(stamp.asOf) : NaN }))
    .filter((item) => Number.isFinite(item.at));
  if (parsed.length === 0) throw new ApiError(409, "MISSING_ASOF", "本次没有任何可核行情时点");
  // 日期与新鲜度：昨天 11:30 不能冒充今天，非法日期直接拒绝而不是被过滤掉
  if (input.tradeDate) {
    for (const item of parsed) {
      if (beijingDate(new Date(item.at)) !== input.tradeDate) {
        throw new ApiError(409, "ASOF_WRONG_DAY",
          `${item.stamp.dataset} 的行情时点是 ${beijingDate(new Date(item.at))}，不是目标交易日 ${input.tradeDate}`);
      }
    }
  }
  // 午休：业务时点 11:30，可复用至 13:00；只要求是本日可核的 11:30，不按新鲜度判过期
  const lunchTarget = `${beijingDate(input.analysisAt)}T11:30:00+08:00`;
  const lunch = Date.parse(lunchTarget);
  const isLunch = Math.abs(input.analysisAt.getTime() - lunch) < 60_000;
  const clock = (ms: number): string => new Intl.DateTimeFormat("en-GB", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(new Date(ms));
  if (isLunch) {
    for (const dataset of input.requiredDatasets) {
      const stamp = byName.get(dataset)!;
      const at = Date.parse(String(stamp.asOf));
      if (clock(at) !== "11:30") {
        throw new ApiError(409, "ASOF_LUNCH_MISMATCH",
          `${dataset} 的行情时点是 ${clock(at)}，午休只接受可核的 11:30 上午收盘快照`);
      }
    }
  }
  // 30m 是区间数据：只核本日与是否停更；不与即时报价强行同分钟
  const maxAge = input.maxAgeMs ?? 30 * 60_000;
  for (const item of parsed) {
    if (isLunch) continue;
    if (isMinuteSeries(item.stamp.dataset)) {
      // 新鲜度只看最新一根，并按选出这些已完成区间的取数时点判：
      // 取数之后才收线的区间不在这份序列里，不算停更
      const selected = Date.parse(item.stamp.selectedAsOf ?? "");
      const selectedMs = Number.isFinite(selected) ? selected : input.now.getTime();
      const idleMs = lunchBreakBetween(item.at, selectedMs);
      if (selectedMs - item.at > maxAge + idleMs) {
        throw new ApiError(409, "ASOF_STALE",
          `${item.stamp.dataset} 的 30m 区间停在 ${clock(item.at)}，之后已走完的区间缺失`);
      }
      continue;
    }
    if (input.now.getTime() - item.at > maxAge) {
      throw new ApiError(409, "ASOF_STALE",
        `${item.stamp.dataset} 的行情时点已过期 ${Math.round((input.now.getTime() - item.at) / 1000)} 秒`);
    }
  }
  const newest = parsed.reduce((max, item) => (item.at > max.at ? item : max));

  // 偏差只在同类即时数据之间比较，30m 区间不参与
  const quotesOnly = parsed.filter((item) => !isMinuteSeries(item.stamp.dataset));
  const skewSpan = quotesOnly.length > 1
    ? Math.max(...quotesOnly.map((item) => item.at)) - Math.min(...quotesOnly.map((item) => item.at))
    : 0;
  if (skewSpan > MAX_ASOF_SKEW_MS) {
    throw new ApiError(409, "ASOF_SKEW",
      `数据集行情时点相差 ${Math.round(skewSpan / 1000)} 秒，超过允许的 ${MAX_ASOF_SKEW_MS / 1000} 秒`);
  }
  const asOf = new Date(newest.at);
  return { asOf, skewMs: skewSpan, stamps: input.stamps };
}

/**
 * 逐条校验进入分析的每一批报价（不是只取最大值）。
 * 必需来源里只要有一条跨日/过期/无时点，就整体拒绝（零模型、不冻结）；
 * 可选来源里的坏条目剔除并记缺，绝不参与广度等推导。
 * 不与时钟比早晚。区间序列（30m 等）当日早先的 K 线本来就更早：只逐根核当日，
 * 是否停更由 resolveDataAsOf 只看最新一根。
 */
export function validateEveryStamp(input: {
  tradeDate: string;
  analysisAt: Date;
  now: Date;
  requiredDatasets: string[];
  /** 每条报价一条记录：dataset + 时点（未知为 null）。 */
  entries: Array<{ dataset: string; asOf: string | null }>;
  maxAgeMs?: number;
}): { dropped: Array<{ dataset: string; asOf: string | null; reason: string }> } {
  const lunchTarget = `${beijingDate(input.analysisAt)}T11:30:00+08:00`;
  const isLunch = Math.abs(input.analysisAt.getTime() - Date.parse(lunchTarget)) < 60_000;
  const maxAge = input.maxAgeMs ?? 30 * 60_000;
  const required = new Set(input.requiredDatasets);
  const dropped: Array<{ dataset: string; asOf: string | null; reason: string }> = [];
  for (const entry of input.entries) {
    const reason = ((): string | null => {
      if (!entry.asOf) return "未知时点";
      const at = Date.parse(entry.asOf);
      if (!Number.isFinite(at)) return "时点不可解析";
      if (beijingDate(new Date(at)) !== input.tradeDate) return `非目标交易日（${beijingDate(new Date(at))}）`;
      if (isMinuteSeries(entry.dataset)) return null;
      if (isLunch) {
        const clock = new Intl.DateTimeFormat("en-GB", {
          timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
        }).format(new Date(at));
        return clock === "11:30" ? null : `午休只接受可核的 11:30，收到 ${clock}`;
      }
      if (input.now.getTime() - at > maxAge) return "已过期";
      return null;
    })();
    if (reason === null) continue;
    if (required.has(entry.dataset)) {
      throw new ApiError(409, "ASOF_BATCH_INVALID",
        `${entry.dataset} 有不合格批次（${reason}），拒绝把旧批次或未知时点混入分析`);
    }
    dropped.push({ dataset: entry.dataset, asOf: entry.asOf, reason });
  }
  return { dropped };
}
