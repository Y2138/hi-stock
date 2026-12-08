import type pg from "pg";
import { fetchSinaMinuteBars } from "../../datasource/akshare.js";
import { fetchSnapshot } from "../../datasource/hithink.js";
import { shanghaiDate, shanghaiMinuteOfDay } from "../../scheduler/time.js";
import { DataAcquirer, type DatasetFetchResult } from "../analysis/data-acquirer.js";
import { identifyInstance, describeWriteAccess, readGuardEnv } from "./write-guard.js";

export type HomeFrequency = "5m" | "30m" | "60m";
export interface HomeMinuteBar { code: string; freq: HomeFrequency; time: string; price: number }
export interface HomeLiveQuote { code: string; time: string; price: number; prev_close: number | null }
export interface HomeLiveIndices { bars: HomeMinuteBar[]; quotes: HomeLiveQuote[]; fetched_at: string | null }

const DATASET = "home_four_indices";
const acquirers = new WeakMap<pg.Pool, DataAcquirer>();
const EMPTY: HomeLiveIndices = { bars: [], quotes: [], fetched_at: null };

/** 已走完的区间结束分钟，午休没有区间。 */
export function completedIndexMinutes(through: number, step: number): number[] {
  return [[570, 690], [780, 900]].flatMap(([start, end]) => {
    const count = Math.max(0, Math.floor((Math.min(end!, through) - start!) / step));
    return Array.from({ length: count }, (_, index) => start! + (index + 1) * step);
  });
}

function isTradingMinute(minute: number) {
  return (minute >= 570 && minute < 690) || (minute >= 780 && minute < 900);
}

async function fetchIndices(pool: pg.Pool, codes: readonly string[], date: string, now: Date): Promise<DatasetFetchResult> {
  const minute = shanghaiMinuteOfDay(now);
  const cutoff = now.getTime();
  const bars = Promise.all(codes.map(async (code) => {
    const load = async (step: 5 | 30) => {
      const expected = completedIndexMinutes(minute, step);
      if (!expected.length) return [];
      const allowed = new Set(expected);
      const rows = await fetchSinaMinuteBars({ code, start: date, end: date }, step,
        { timeoutMs: 2500, sleep: async () => {} }).catch(() => []);
      return rows.flatMap((row): HomeMinuteBar[] => {
        const ts = Date.parse(row.time ?? "");
        return row.date === date && ts <= cutoff && row.close > 0 && allowed.has(shanghaiMinuteOfDay(new Date(ts)))
          ? [{ code, freq: `${step}m`, time: row.time!, price: row.close }] : [];
      });
    };
    const fine = await load(5);
    const expected = completedIndexMinutes(minute, 5);
    if (new Set(fine.map((row) => row.time)).size === expected.length) return fine;
    return [...fine, ...await load(30)];
  }));
  const quotes = isTradingMinute(minute) ? fetchSnapshot([...codes], {
    db: pool, timeoutMs: 2500, signal: AbortSignal.timeout(5000),
  }, "index").then((rows) => rows.flatMap((row): HomeLiveQuote[] => {
    const time = new Date(row.timestampMs);
    const received = Date.now();
    if (!codes.includes(row.code) || row.timestampKnown === false || !Number.isFinite(time.getTime())
      || shanghaiDate(time) !== date || time.getTime() > received || received - time.getTime() > 120_000
      || !isTradingMinute(shanghaiMinuteOfDay(time)) || !Number.isFinite(row.close) || row.close <= 0) return [];
    return [{ code: row.code, time: time.toISOString(), price: row.close, prev_close: row.prevClose ?? null }];
  })).catch(() => []) : Promise.resolve([]);
  const [sets, quoteRows] = await Promise.all([bars, quotes]);
  const rows = sets.flat();
  return { payload: { bars: rows, quotes: quoteRows }, rowCount: rows.length + quoteRows.length, sourceChannel: "mixed" };
}

/** 页面读面只使用独立的行情短缓存，已有日线和分析证据保持原值。 */
export async function readHomeLiveIndices(pool: pg.Pool, codes: readonly string[], date: string, now: Date): Promise<HomeLiveIndices> {
  const env = readGuardEnv();
  const identity = await identifyInstance(pool);
  const access = describeWriteAccess(env, identity.database, identity);
  if (!access.can_write || !access.capabilities.includes("collect")) return EMPTY;
  let acquirer = acquirers.get(pool);
  if (!acquirer) {
    acquirer = new DataAcquirer(pool, {
      fetchers: { [DATASET]: (request) => fetchIndices(pool, codes, request.tradeDate, request.asOf) },
    });
    acquirers.set(pool, acquirer);
  }
  const minute = shanghaiMinuteOfDay(now);
  const result = await acquirer.acquire({ optional: [DATASET] }, {
    tradeDate: date, phase: "intraday", asOf: now,
    expiresAt: new Date(now.getTime() + (isTradingMinute(minute) ? 45_000 : 120_000)),
  });
  const part = result.parts[0];
  if (!part) return EMPTY;
  const payload = part.payload as Pick<HomeLiveIndices, "bars" | "quotes">;
  return { ...payload, fetched_at: part.fetchedAt instanceof Date ? part.fetchedAt.toISOString() : part.fetchedAt ?? null };
}
