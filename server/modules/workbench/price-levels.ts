// 大盘预期的价位口径：所有点位都相对「适用日前收」（= 事实日收盘）计量，
// 历史结构位必须带日期与用途，不能顶替适用日开盘或前收附近的浅回踩。
// 这里只做口径一致性与幅度计算，不判断行情深浅对错。
import { ApiError } from "../../http/router.js";
import type { IndexFact, PriceLevel, PriceLevelInput, ScenarioLevels } from "./market-expectation-service.js";

/** 相对前收的涨跌幅（%），保留两位；基准缺失或非法时返回 null，不猜。 */
export function pctVsBaseline(price: unknown, baseline: unknown): number | null {
  // null/undefined 转 Number 会变成 0，必须在转换前挡掉，否则会算出 -100%
  if (price === null || price === undefined || price === "") return null;
  if (baseline === null || baseline === undefined || baseline === "") return null;
  const p = Number(price), b = Number(baseline);
  if (!Number.isFinite(p) || !Number.isFinite(b) || b <= 0) return null;
  return Math.round(((p - b) / b) * 10000) / 100;
}

/** 给模型的开盘参考阶梯：直接给出相对前收的常见价位，省掉它自己做除法。 */
export const REFERENCE_LADDER_PCTS = [-3, -2, -1.5, -1, -0.5, 0.5, 1, 1.5, 2, 3] as const;

export function referenceLadder(baseline: number | null): Record<string, number> | null {
  if (baseline === null || !Number.isFinite(baseline) || baseline <= 0) return null;
  const out: Record<string, number> = {};
  for (const pct of REFERENCE_LADDER_PCTS) {
    out[`${pct > 0 ? "+" : ""}${pct}%`] = Math.round(baseline * (1 + pct / 100) * 100) / 100;
  }
  out["0%"] = Math.round(baseline * 100) / 100;
  return out;
}

const HISTORY_SOURCES = new Set(["bar_open", "bar_low", "bar_high", "bar_close"]);

/** 价位归一：补上相对前收的幅度；价位非法直接丢弃（不拿 0 或前收顶替）。 */
export function normalizeLevel(input: PriceLevelInput | undefined, baseline: number | null): PriceLevel | undefined {
  if (!input || typeof input !== "object") return undefined;
  const num = (value: unknown): number | undefined => {
    const n = Number(value);
    return Number.isFinite(n) && n > 0 ? n : undefined;
  };
  const price = num(input.price), low = num(input.low), high = num(input.high);
  if (price === undefined && low === undefined && high === undefined) return undefined;
  const label = typeof input.label === "string" ? input.label.trim() : "";
  const source = typeof input.source === "string" ? input.source : undefined;
  const sourceDate = typeof input.source_date === "string" ? input.source_date : undefined;
  const note = typeof input.note === "string" && input.note.trim() ? input.note.trim() : undefined;
  return {
    label, ...(price === undefined ? {} : { price }), ...(low === undefined ? {} : { low }),
    ...(high === undefined ? {} : { high }),
    ...(source === undefined ? {} : { source }),
    ...(sourceDate === undefined ? {} : { source_date: sourceDate }),
    ...(note === undefined ? {} : { note }),
    ...(price === undefined ? {} : { pct: pctVsBaseline(price, baseline) ?? undefined }),
    ...(low === undefined ? {} : { pct_low: pctVsBaseline(low, baseline) ?? undefined }),
    ...(high === undefined ? {} : { pct_high: pctVsBaseline(high, baseline) ?? undefined }),
  };
}

export function normalizeLevels(input: ScenarioLevels | undefined, baseline: number | null): ScenarioLevels | undefined {
  if (!input || typeof input !== "object") return undefined;
  const levels: ScenarioLevels = {};
  for (const role of ["open", "pullback", "invalidation"] as const) {
    const level = normalizeLevel(input[role], baseline);
    if (level) levels[role] = level;
  }
  return Object.keys(levels).length > 0 ? levels : undefined;
}

/** 事实日（昨日）的结构位：历史结构位只能这样被引用，必须带日期。 */
export function historicalLevels(fact: IndexFact, barDate: string, baseline: number | null): Record<string, unknown> {
  const row = (label: string, price: number | null, source: string) => ({
    label, price, source, source_date: barDate, pct: pctVsBaseline(price, baseline),
  });
  return {
    bar_date: barDate,
    open: row(`${barDate} 开盘`, fact.open, "bar_open"),
    high: row(`${barDate} 最高`, fact.high, "bar_high"),
    low: row(`${barDate} 最低`, fact.low, "bar_low"),
    close: row(`${barDate} 收盘（= 适用日前收）`, fact.close, "bar_close"),
  };
}

/** 术语提示用的措辞，只用于给模型/界面做说明，不参与任何拒收判断。 */
export const DEEP_MARKERS = /深回撤|深跌|深调|大幅回撤|全部回吐|回吐全部|破位/u;

export interface LevelIssue { code: string; message: string }

/** 昨日涨幅（只在前日确实收涨时返回），用于算回吐比例，不做行情判断。 */
export function priorGain(fact: IndexFact): number | null {
  const close = fact.close, prev = fact.prev_close;
  if (close === null || prev === null || !Number.isFinite(close) || !Number.isFinite(prev) || prev <= 0) return null;
  return close > prev ? close - prev : null;
}

/** 相对昨日涨幅的回吐比例（%）：100 表示把涨幅全部吐回。 */
export function givebackPct(price: unknown, fact: IndexFact): number | null {
  const gain = priorGain(fact);
  if (gain === null) return null;
  if (price === null || price === undefined || price === "") return null;
  const value = Number(price);
  if (!Number.isFinite(value)) return null;
  return Math.round(((fact.close! - value) / gain) * 10000) / 100;
}

/**
 * 价位口径校验：只校验模型真的给了 levels 的情况，没给不算错。
 * 判定只用能精确算出来的关系：来源日期、开盘锚、方向符号、以及回吐昨日涨幅的比例；
 * 不设统一的涨跌幅度门禁，也不从正文里猜行情深浅。
 */
export function validateLevels(input: {
  levels?: ScenarioLevels;
  scenarioKey: "bull" | "base" | "bear";
  pathHint?: string;
  fact: IndexFact;
  barDate: string;
  baseline: number | null;
  /** 适用日：用于判断 source_date 是否被错标成适用日。 */
  forDate?: string | null;
}): LevelIssue[] {
  const issues: LevelIssue[] = [];
  const { levels, fact, barDate, baseline, forDate } = input;
  if (!levels || baseline === null) return issues;

  for (const role of ["open", "pullback", "invalidation"] as const) {
    const level = levels[role];
    if (!level) continue;
    const source = level.source ?? "";
    // 历史结构位必须说明属于哪一天，且不能是适用日本身（适用日还没发生）
    if (HISTORY_SOURCES.has(source)) {
      if (!level.source_date) {
        issues.push({
          code: "LEVEL_SOURCE_DATE_REQUIRED",
          message: `${role} 引用了事实日结构位（${source}），必须用 source_date 写明它属于哪一天`,
        });
      } else if (forDate && level.source_date === forDate) {
        issues.push({
          code: "LEVEL_SOURCE_DATE_FUTURE",
          message: `${role} 的 source_date=${level.source_date} 是适用日本身，那天还没有行情，不能当已知结构位`,
        });
      } else if (level.source_date !== barDate) {
        issues.push({
          code: "LEVEL_SOURCE_DATE_UNKNOWN",
          message: `${role} 的 source_date=${level.source_date} 与本次事实日 ${barDate} 不一致，`
            + `本次只冻结了 ${barDate} 的结构位：请把 source_date 改成 ${barDate}，`
            + "更早日期的结构只能写进 note/path_hint 当观察，不能当价位来源",
        });
      }
    }
    // 开盘假设只能相对前收：拿昨日开盘价当适用日开盘锚就是口径混用
    if (role === "open" && HISTORY_SOURCES.has(source)) {
      issues.push({
        code: "LEVEL_OPEN_BASIS_INVALID",
        message: `open 是适用日的开盘假设，只能相对前收 ${baseline} 说；${source} 是 ${barDate} 的历史结构位，不能当开盘锚`,
      });
    }
  }

  // 方向一致性：只校符号（高开就得高于前收），不卡幅度大小
  const open = levels.open;
  if (open?.price !== undefined && open.direction) {
    const pct = pctVsBaseline(open.price, baseline);
    const wrong = (open.direction === "高开" && pct !== null && pct <= 0)
      || (open.direction === "低开" && pct !== null && pct >= 0);
    if (wrong) {
      issues.push({
        code: "LEVEL_DIRECTION_MISMATCH",
        message: `open.direction=${open.direction}，但价位 ${open.price} 相对前收 ${baseline} 是 ${pct}%，方向和价位矛盾`,
      });
    }
  }

  // 声称引用昨日某个字段，就必须真的是那天的那个数：防止"借历史结构位的名义写自造价位"
  const frozenValues = [fact.open, fact.low, fact.high, fact.close]
    .filter((value): value is number => value !== null && Number.isFinite(value));
  for (const role of ["open", "pullback", "invalidation"] as const) {
    const level = levels[role];
    if (!level || !HISTORY_SOURCES.has(level.source ?? "")) continue;
    for (const value of [level.price, level.low, level.high]) {
      if (typeof value !== "number" || !Number.isFinite(value)) continue;
      if (!frozenValues.some((frozen) => Math.abs(frozen - value) <= 0.005)) {
        issues.push({
          code: "LEVEL_SOURCE_VALUE_MISMATCH",
          message: `${role} 声称引用 ${barDate} 的 ${level.source}，但价位 ${value} 与冻结事实（开 ${fact.open}、高 ${fact.high}、低 ${fact.low}、收 ${fact.close}）都对不上`,
        });
        break;
      }
    }
  }

  // 开盘区间方向：高开/低开只校区间落在前收哪一侧，平开要求区间确实跨过前收
  if (open?.direction) {
    const nums = [open.price, open.low, open.high]
      .filter((value): value is number => typeof value === "number" && Number.isFinite(value));
    if (nums.length > 0) {
      const lowest = Math.min(...nums), highest = Math.max(...nums);
      const aboveOnly = lowest > baseline, belowOnly = highest < baseline;
      // 平开只对"给了区间"的情况要求跨过前收；单个价位不卡幅度（平开本就是近似说法）
      const hasRange = typeof open.low === "number" && typeof open.high === "number";
      const wrong = (open.direction === "高开" && belowOnly)
        || (open.direction === "低开" && aboveOnly)
        || (open.direction === "平开" && hasRange && (aboveOnly || belowOnly));
      if (wrong) {
        issues.push({
          code: "LEVEL_DIRECTION_MISMATCH",
          message: `open.direction=${open.direction}，但给出的区间 ${lowest}–${highest} 相对前收 ${baseline} 在另一侧，方向和价位矛盾`,
        });
      }
    }
  }

  return issues;
}

/** 把校验结果并成一句可直接回给模型的错误，便于它按码纠正。 */
export function firstLevelIssue(issues: LevelIssue[]): LevelIssue | null {
  return issues[0] ?? null;
}

/** 提交时校验点位口径所需的最小事实：只读，不落库。 */
export interface MarketLevelScope {
  facts: IndexFact[];
  index_series?: import("./market-expectation-service.js").IndexDailyBar[][];
  allowWeb?: boolean;
  /** 本次冻结的板块明细：首轮只下发代表，模型可按代码下钻。 */
  sectors?: Array<{
    code: string; name: string; type: string;
    close?: number | null; turnover?: number | null;
    ret_1d?: number | null; rel_1d?: number | null; advance_ratio?: number | null;
    coverage?: string; ref?: string;
  }>;
  /** 事实日（昨日）：levels 引用结构位时必须对得上。 */
  bar_date: string | null;
  /** 适用日：用来拦「把还没发生的日子当已知结构位」。 */
  for_date: string | null;
  /** 本次冻结截止：只读下钻必须按它取数，历史回放不能读到之后才有的数据。 */
  cutoff_at?: string | null;
}

/**
 * 提交前校验：只挑得出问题的第一条回给模型，让它按码改。
 * 没带 levels 的提交照旧通过——不给价位是允许的，编价位才拦。
 */
export function assertMarketLevels(scope: MarketLevelScope, args: unknown): void {
  const input = args as {
    index_code?: unknown;
    scenarios?: Array<{
      key?: unknown; path_hint?: unknown;
      levels?: ScenarioLevels;
    }>;
  };
  const code = String(input.index_code ?? "");
  const fact = scope.facts.find((item) => item.code === code);
  // 事实缺失不在这里判（提交服务会按缺指数报），没有基准就没法算幅度，直接放行
  if (!fact || fact.close === null) return;
  const baseline = fact.close;
  const barDate = scope.bar_date ?? "";
  for (const scenario of input.scenarios ?? []) {
    const key = scenario?.key;
    if (key !== "base" && key !== "bull" && key !== "bear") continue;
    const issues = validateLevels({
      levels: scenario.levels,
      scenarioKey: key,
      pathHint: typeof scenario.path_hint === "string" ? scenario.path_hint : "",
      fact,
      barDate,
      baseline,
      forDate: scope.for_date,
    });
    const issue = firstLevelIssue(issues);
    if (issue) throw new ApiError(400, issue.code, `${code} ${key}：${issue.message}`);
  }
}
