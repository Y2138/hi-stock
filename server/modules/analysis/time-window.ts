// 分析时点与触发时窗：盘中手动实时分析只在交易日 09:30–15:00 放行，
// 午休业务时点钳制为当日 11:30 并把缓存延到 13:00；盘后补跑与历史回放单独判定。
// 只按实际可冻结的行情时点认定，不按点击时刻标记行情。
import { ApiError } from "../../http/router.js";
import type { Db } from "../../scheduler/types.js";
import { shanghaiDate } from "../../scheduler/time.js";
import type { SessionPhase } from "./types.js";

const clockFormatter = new Intl.DateTimeFormat("en-GB", {
  timeZone: "Asia/Shanghai",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  hourCycle: "h23",
});

export const INTRADAY_OPEN_MINUTE = 9 * 60 + 30;
export const LUNCH_START_MINUTE = 11 * 60 + 30;
export const LUNCH_END_MINUTE = 13 * 60;
export const MARKET_CLOSE_MINUTE = 15 * 60;
/** 盘中短缓存有效期默认 4 分钟（PRD 允许 3–5 分钟）。 */
export const DEFAULT_INTRADAY_TTL_MINUTES = 4;

function shanghaiSecondOfDay(now: Date): number {
  const parts = Object.fromEntries(
    clockFormatter.formatToParts(now).map((part) => [part.type, part.value]),
  );
  return Number(parts.hour) * 3600 + Number(parts.minute) * 60 + Number(parts.second);
}

/** 上海本地某日某分钟对应的绝对时刻（固定 +08:00，无夏令时）。 */
export function shanghaiMoment(date: string, minute: number): Date {
  const hh = String(Math.floor(minute / 60)).padStart(2, "0");
  const mm = String(minute % 60).padStart(2, "0");
  return new Date(`${date}T${hh}:${mm}:00+08:00`);
}

export interface IntradayWindow {
  phase: "intraday";
  analysisAt: Date;
  cacheExpiresAt: Date;
  /** 午休触发：业务时点已钳制到 11:30，缓存延到 13:00。 */
  lunchClamped: boolean;
}

export type IntradayWindowResult =
  | ({ ok: true } & IntradayWindow)
  | { ok: false; code: "NON_TRADING_DAY" | "OUTSIDE_INTRADAY_WINDOW"; message: string };

/** 目标日是否开市：库内有显式日历以日历为准，缺行一律拒绝（不按工作日推测）。 */
export async function isOpenTradeDate(db: Db, date: string): Promise<boolean> {
  const { rows } = await db.query<{ is_open: boolean }>(
    "SELECT is_open FROM market_trading_day WHERE trade_date = $1::date",
    [date],
  );
  return rows[0]?.is_open === true;
}

/**
 * 盘中实时分析的时窗判定。
 * 09:30–11:29:59 与 13:00–14:59:59 用实际冻结时刻；11:30–12:59:59 钳制 11:30。
 */
export async function resolveIntradayWindow(
  db: Db,
  now: Date,
  options: { ttlMinutes?: number } = {},
): Promise<IntradayWindowResult> {
  const today = shanghaiDate(now);
  if (!(await isOpenTradeDate(db, today))) {
    return { ok: false, code: "NON_TRADING_DAY", message: `今天（${today}）不是交易日，不能发起盘中实时分析` };
  }
  const second = shanghaiSecondOfDay(now);
  const ttlMinutes = Math.min(5, Math.max(3, options.ttlMinutes ?? DEFAULT_INTRADAY_TTL_MINUTES));
  if (second < INTRADAY_OPEN_MINUTE * 60) {
    return { ok: false, code: "OUTSIDE_INTRADAY_WINDOW", message: "09:30 前不能发起盘中实时分析，请使用盘前任务" };
  }
  if (second >= MARKET_CLOSE_MINUTE * 60) {
    return {
      ok: false, code: "OUTSIDE_INTRADAY_WINDOW",
      message: "15:00 后盘中实时分析已关闭，请改用盘后补跑",
    };
  }
  if (second >= LUNCH_START_MINUTE * 60 && second < LUNCH_END_MINUTE * 60) {
    return {
      ok: true, phase: "intraday",
      analysisAt: shanghaiMoment(today, LUNCH_START_MINUTE),
      cacheExpiresAt: shanghaiMoment(today, LUNCH_END_MINUTE),
      lunchClamped: true,
    };
  }
  const close = shanghaiMoment(today, MARKET_CLOSE_MINUTE);
  const natural = new Date(now.getTime() + ttlMinutes * 60_000);
  // 上午末段抓的数据不得借 4 分钟有效期跨过 11:30 冒充午休快照；下午不越过 15:00。
  const lunchStart = shanghaiMoment(today, LUNCH_START_MINUTE);
  const ceiling = second < LUNCH_START_MINUTE * 60 ? lunchStart : close;
  return {
    ok: true, phase: "intraday",
    analysisAt: now,
    cacheExpiresAt: natural > ceiling ? ceiling : natural,
    lunchClamped: false,
  };
}

export type TriggerMode = "intraday" | "postclose_rerun";

export interface TriggerDecision {
  sessionPhase: SessionPhase;
  analysisAt: Date;
  cacheExpiresAt: Date | null;
  formal: false;
  sideEffectPolicy: "none";
}

export type TriggerDecisionResult =
  | { ok: true } & TriggerDecision
  | { ok: false; code: "NON_TRADING_DAY" | "OUTSIDE_INTRADAY_WINDOW" | "TARGET_DATE_NOT_TRADING"; message: string };

/**
 * 统一触发入口的时窗判定：
 * - intraday：交易日 09:30–15:00，零副作用，非正式；
 * - postclose_rerun：当日 15:00 后或历史交易日，零副作用、非正式（默认不自动入池/通知）。
 */
export async function resolveTrigger(
  db: Db,
  input: { mode: TriggerMode; now: Date; targetDate?: string; ttlMinutes?: number },
): Promise<TriggerDecisionResult> {
  const today = shanghaiDate(input.now);
  if (input.mode === "intraday") {
    const window = await resolveIntradayWindow(db, input.now, { ttlMinutes: input.ttlMinutes });
    if (!window.ok) return window;
    return {
      ok: true, sessionPhase: "intraday", analysisAt: window.analysisAt,
      cacheExpiresAt: window.cacheExpiresAt, formal: false, sideEffectPolicy: "none",
    };
  }
  const targetDate = input.targetDate ?? today;
  if (!(await isOpenTradeDate(db, targetDate))) {
    return { ok: false, code: "TARGET_DATE_NOT_TRADING", message: `${targetDate} 不是交易日，不能补跑盘后分析` };
  }
  if (targetDate > today) {
    return { ok: false, code: "TARGET_DATE_NOT_TRADING", message: `${targetDate} 尚未到，不能补跑` };
  }
  if (targetDate === today && shanghaiSecondOfDay(input.now) < MARKET_CLOSE_MINUTE * 60) {
    return {
      ok: false, code: "OUTSIDE_INTRADAY_WINDOW",
      message: "当日 15:00 前不能发起盘后补跑，请使用盘中实时分析",
    };
  }
  return {
    ok: true, sessionPhase: "postclose", analysisAt: input.now,
    cacheExpiresAt: null, formal: false, sideEffectPolicy: "none",
  };
}

/** 触发被拒时统一的 400 返回；code 与 PRD 一致，便于前端区分提示。 */
export function triggerRejection(code: string, message: string): ApiError {
  return new ApiError(400, code, message);
}
