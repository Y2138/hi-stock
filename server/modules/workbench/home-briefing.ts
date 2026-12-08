// D2 首页驾驶舱读面：最近一份可读报告 + 最新失败 + 四指数行情 + 消息偏向 + 今日关注板块 + 当日结果。
// 只读已发布/已有正文的运行结果；不读冻结快照、后台证据或原始日志，也不按日翻任务。
// 各区块（报告 / 行情 / 消息 / 今日关注板块 / 复盘 / 全池复核 / 自选研究）各自有可读状态：
// 一个区块读失败不抹掉其它区块。
// 时间口径：报告只给自身分析时点与绑定的行情锚点；行情给业务时点（收盘）并单列抓取时间；
// 消息偏向只取已发布快照的业务口径，没有当日可靠快照就标未知，不猜方向。
import type pg from "pg";
import { indexBoard } from "./readiness.js";
import { getLatestMarketNews, shanghaiDate } from "../market-news/repo.js";
import { ENVELOPE_SQL, EXPECTATION_SCHEMA } from "./market-expectation-envelope.js";
import { FIVE_INDICES } from "./market-indices.js";
import { homeDayFactsReader } from "./home-briefing-shared.js";
import { completedIndexMinutes, type HomeFrequency, type HomeLiveIndices } from "./home-live-indices.js";
import { readSectorToday, type HomeSectorToday } from "./home-sector-today.js";
import {
  readPoolReviewResult, readRecapResult, readWatchResearchResult,
  type HomePoolReviewResult, type HomeRecapResult, type HomeWatchResearchResult,
} from "./home-daily-results.js";

const HOME_CODES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"] as const;

export type HomeBlockState = "ok" | "empty" | "error";
export interface HomeBlockStatus { state: HomeBlockState; message: string | null }

export interface HomeIndexPoint { at: string; price: number }
export interface HomeIndexCoverage {
  bars: number; first_at: string; last_at: string;
  /** 交易时段内的缺段数量：缺段之间不连线。 */
  breaks: number;
}
export interface HomeIndex {
  code: string; name: string;
  price: number | null; change_pct: number | null;
  /** 行情所属交易日（日线口径）。 */
  bar_date: string | null;
  /** 行情业务时点：日线收盘 15:00（上海时区）。没有行情就是 null，不填当天。 */
  as_of: string | null;
  /** 真实抓取时间：与业务时点分开，不能拿来当行情时点。 */
  fetched_at: string | null;
  /** 价格来源与上面 as_of 成对。 */
  price_source: "close" | "intraday" | "quote" | "day" | null;
  points: HomeIndexPoint[];
  /** 按真实时点切段：缺段不连线，不画模拟曲线。 */
  segments: HomeIndexPoint[][];
  freq: HomeFrequency | null;
  coverage: HomeIndexCoverage | null;
  /** 独立缺项：无当日行情/无分时时说明原因。 */
  gap: string | null;
}
export interface HomeMaterialGap { code: string; label: string; impact: string | null }
export interface HomeReport {
  run_id: string; status: string; formal: boolean; trigger_kind: string;
  target_date: string; for_date: string | null; session_phase: string | null;
  /** 报告的分析时点（运行受理/冻结时点），不是行情时点。 */
  analysis_at: string;
  /** 行情截至：只回读运行已绑定的锚点；没有绑定就为 null，不拿分析时点顶替。 */
  market_as_of: string | null;
  headline: string | null;
  commentary: string | null;
  /** 盘面解读里的核心论点标题（最多 3 条），没有就不补。 */
  findings: string[];
  status_label: string;
  material_gaps: HomeMaterialGap[];
  /** pipeline=统一流水线产物；legacy=旧协议可读报告。 */
  source: "pipeline" | "legacy";
}
export interface HomeFailure {
  run_id: string; status: string; target_date: string | null; finished_at: string | null;
  code: string | null; label: string;
}
export interface HomeNewsBias {
  /** 有当日可核依据才给偏向；没有就 label="未知"。 */
  label: string; as_of: string | null; summary: string | null;
  target_date: string | null; stale: boolean;
  /** 当日不可用时，最近一次可核快照只按它自己的时点展示。 */
  previous: { label: string; target_date: string; captured_at: string; summary: string } | null;
}
export interface HomeQuickEntry { key: string; label: string; to: string; hint: string }
export interface HomeBriefing {
  generated_at: string;
  view_date: string;
  historical: boolean;
  blocks: {
    market: HomeBlockStatus; indices: HomeBlockStatus; news: HomeBlockStatus; sector_today: HomeBlockStatus;
    recap: HomeBlockStatus; pool_review: HomeBlockStatus; watch_research: HomeBlockStatus;
  };
  indices: HomeIndex[];
  main_index_code: string | null;
  refresh_indices: boolean;
  latest_market: HomeReport | null;
  latest_failure: HomeFailure | null;
  news_bias: HomeNewsBias;
  quick_entries: HomeQuickEntry[];
  /** 今日关注板块：读面失败时为 null，由 blocks.sector_today 说明。 */
  sector_today: HomeSectorToday | null;
  /** 当日结果：复盘 / 全池关注池复核 / 自选研究各一行；某块读面失败时为 null，由同名 block 说明。 */
  daily_results: {
    recap: HomeRecapResult | null;
    pool_review: HomePoolReviewResult | null;
    watch_research: HomeWatchResearchResult | null;
  };
}

const UNKNOWN_NEWS: HomeNewsBias = {
  label: "未知", as_of: null, summary: null, target_date: null, stale: true, previous: null,
};

/** 已发布快照的业务偏向口径（positive/negative/mixed_positive…），与市场消息页同一套含义。 */
const NEWS_LABELS: Record<string, string> = {
  positive: "偏多", negative: "偏空", neutral: "中性", mixed: "多空并存",
  mixed_positive: "偏多分化", mixed_negative: "偏空分化", unknown: "未知",
};

function gapItem(text: string): HomeMaterialGap {
  const raw = String(text ?? "").trim();
  const at = raw.indexOf("：");
  if (at <= 0) return { code: raw.slice(0, 40) || "GAP", label: raw, impact: null };
  return { code: raw.slice(0, at), label: raw.slice(at + 1).trim() || raw, impact: null };
}

function statusLabel(status: string): string {
  return ({ success: "成功", partial: "部分成功", failed: "失败", running: "执行中",
    queued: "排队中", acquiring: "取数中", committing: "提交中", cancelled: "已取消" } as Record<string, string>)[status] ?? status;
}

/** 只接受能解析的时刻；解析不了就返回 null，不把字符串硬塞给页面。 */
function isoOrNull(value: unknown): string | null {
  // pg 对 timestamptz 返回 Date；直接接受，避免退化成依赖本地化的字符串。
  if (value instanceof Date) return Number.isFinite(value.getTime()) ? value.toISOString() : null;
  if (typeof value !== "string" || !value.trim()) return null;
  // PG 的 ::text 会给出 +08 这种短时区；补成 +08:00 再解析，失败就返回 null。
  const normalized = value.trim().replace(/([+-]\d{2})$/u, "$1:00");
  const at = new Date(normalized);
  return Number.isFinite(at.getTime()) ? at.toISOString() : null;
}

function textOrNull(value: unknown): string | null {
  return typeof value === "string" && value.trim() ? value.trim() : null;
}

function commentaryOf(value: unknown): string | null {
  if (!value || typeof value !== "object") return null;
  return textOrNull((value as { summary?: unknown }).summary);
}

/** 占位/空文本不算可读摘要；长度不到 2 个字也不当作正文。 */
function usableText(value: unknown): string | null {
  const text = textOrNull(value);
  if (!text) return null;
  const compact = text.replace(/\s+/gu, "");
  if (compact.length < 2) return null;
  if (["{}", "[]", "null", "undefined", "-", "—", "无", "略", "..."].includes(compact)) return null;
  return text;
}

const INDEX_NAMES = new Map<string, string>(FIVE_INDICES.map((item) => [item.code, item.name]));

/** 没有盘面解读时，用确有正文的指数判断投影一句短摘要；不把原始结构下发。 */
function projectIndexSummary(indices: unknown): string | null {
  if (!Array.isArray(indices)) return null;
  for (const item of indices) {
    if (!item || typeof item !== "object") continue;
    const entry = item as { index_code?: unknown; code?: unknown; trend_summary?: unknown };
    const trend = usableText(entry.trend_summary);
    if (!trend) continue;
    const code = typeof entry.index_code === "string" ? entry.index_code
      : typeof entry.code === "string" ? entry.code : "";
    const name = INDEX_NAMES.get(code) ?? (code || "指数");
    const head = trend.split("。")[0]!.trim();
    return `${name}：${head.length > 90 ? `${head.slice(0, 90)}…` : head}`;
  }
  return null;
}

/** 报告最终展示的正文：盘面解读优先，其次可读的指数判断，都没有就不算可读报告。 */
function visibleSummary(commentary: unknown, indices: unknown): string | null {
  return usableText(commentaryOf(commentary)) ?? projectIndexSummary(indices);
}

function findingsOf(value: unknown): string[] {
  const list = (value as { findings?: unknown } | null)?.findings;
  if (!Array.isArray(list)) return [];
  return list
    .map((item) => textOrNull((item as { title?: unknown } | null)?.title))
    .filter((item): item is string => !!item)
    .slice(0, 3);
}

function headlineOf(value: unknown): string | null {
  if (!value || typeof value !== "object") return null;
  return textOrNull((value as { title?: unknown }).title);
}

function gapList(...values: unknown[]): HomeMaterialGap[] {
  const seen = new Set<string>();
  const out: HomeMaterialGap[] = [];
  for (const value of values) {
    if (!Array.isArray(value)) continue;
    for (const item of value) {
      if (typeof item !== "string" || !item.trim()) continue;
      if (seen.has(item)) continue;
      seen.add(item);
      out.push(gapItem(item));
    }
  }
  return out;
}

const QUICK_ENTRIES: HomeQuickEntry[] = [
  { key: "expectation", label: "大盘结论", to: "/expectation", hint: "按批次读结论与缺项 →" },
  { key: "sectors", label: "板块分析", to: "/sectors", hint: "各派别结论与候选 →" },
  { key: "pool", label: "关注池", to: "/pool", hint: "进入关注池 →" },
  { key: "news", label: "市场消息", to: "/news", hint: "打开完整市场消息流 →" },
];

/** A 股交易时段：09:30–11:30、13:00–15:00；其它时点不是合格分时。 */
function inSession(clock: string): boolean {
  const minute = minuteOf(clock);
  if (minute === null) return false;
  return (minute >= 9 * 60 + 30 && minute <= 11 * 60 + 30)
    || (minute >= 13 * 60 && minute <= 15 * 60);
}

/** HH:MM → 当日分钟数；坏值返回 null，不参与断段判断。 */
function minuteOf(clock: string): number | null {
  const hit = /^(\d{1,2}):(\d{2})$/u.exec(clock.trim());
  if (!hit) return null;
  const hour = Number(hit[1]), minute = Number(hit[2]);
  return hour * 60 + minute;
}

/**
 * 按真实时点切段：相邻两根超过一个周期就断开（午间休市不算缺段）。
 * 缺段之间不连线，避免把断档画成连续行情。
 */
function splitSegments(points: HomeIndexPoint[], stepMinutes: number): HomeIndexPoint[][] {
  const segments: HomeIndexPoint[][] = [];
  let current: HomeIndexPoint[] = [];
  for (const point of points) {
    const current_ = minuteOf(point.at);
    const prev = current.at(-1);
    const prev_ = prev ? minuteOf(prev.at) : null;
    if (prev && prev_ !== null && current_ !== null) {
      const lunch = prev_ <= 690 && current_ >= 780 ? 90 : 0;
      if (current_ - prev_ - lunch > stepMinutes + 1) {
        segments.push(current);
        current = [];
      }
    }
    current.push(point);
  }
  if (current.length) segments.push(current);
  return segments;
}

async function safeBlock<T>(run: () => Promise<T>, message: string): Promise<{ value: T | null; status: HomeBlockStatus }> {
  try {
    return { value: await run(), status: { state: "ok", message: null } };
  } catch {
    // 区块级失败只报固定文案：SQL 细节、DSN、参数不进页面。
    return { value: null, status: { state: "error", message } };
  }
}

type HomeReadOptions = { now?: Date; date?: string; live?: (day: string, now: Date, codes: readonly string[]) => Promise<HomeLiveIndices> };

export async function readHomeIndexBoard(db: Pick<pg.Pool, "query">, options: HomeReadOptions = {},
  dayFacts = homeDayFactsReader(db, options.date ?? shanghaiDate(options.now ?? new Date())),
) {
  const now = options.now ?? new Date();
  const currentDay = shanghaiDate(now);
  const day = options.date ?? currentDay;
  const historical = day < currentDay;
  const sessionEnd = historical ? new Date(`${day}T15:00:00+08:00`) : now;
  const minute = minuteOf(new Intl.DateTimeFormat("en-GB", { timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).format(now))!;
  const openToday = !historical && options.live !== undefined && (await dayFacts())?.is_open === true;
  const currentSession = openToday && minute >= 570;
  const refresh = openToday && minute < 900;

  const indicesBlock = await safeBlock(async () => {
    // 最新行情日不能只看日线：今日真实分时可能比日线先到，漏了就会拿昨天的收盘当今天。
    const barDate = historical || currentSession ? day : (await db.query<{ d: string | null }>(
      `SELECT max(d)::text AS d FROM (
         SELECT b.bar_date AS d
           FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
          WHERE i.code = ANY($1::text[]) AND b.freq = 'day' AND b.close > 0
         UNION ALL
         SELECT b.bar_date
           FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
          WHERE i.code = ANY($1::text[]) AND b.freq IN ('30m', '60m') AND b.close > 0
       ) s
       WHERE s.d <= $2::date`,
      [[...HOME_CODES], day])).rows[0]?.d ?? null;
    if (!barDate) {
      return { indices: HOME_CODES.map((code) => emptyIndex(code, code, "暂无可用收盘行情")), main: null };
    }
    const board = await indexBoard(db as pg.Pool, barDate);
    const fetched = (await db.query<{ code: string; at: string | null }>(
      `SELECT i.code, max(b.fetched_at)::text AS at
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = ANY($1::text[]) AND b.freq = 'day' AND b.bar_date = $2::date
        GROUP BY i.code`, [[...HOME_CODES], barDate])).rows;
    const fetchedByCode = new Map(fetched.map((row) => [row.code, isoOrNull(row.at)]));
    // 分时优先 30 分钟，缺 30m 才退 60m；每根都带自己的真实时点。
    const rows = (await db.query<{ code: string; freq: "30m" | "60m"; at: string; ts: string; price: number; fetched_at: string | null }>(
      `SELECT i.code, b.freq,
              to_char(b.bar_time AT TIME ZONE 'Asia/Shanghai', 'HH24:MI') AS at,
              b.bar_time AS ts, b.close::float8 AS price, b.fetched_at::text
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = ANY($1::text[]) AND b.freq IN ('30m', '60m')
          AND b.bar_date = $2::date AND b.close > 0
          AND b.bar_time <= $3::timestamptz
        ORDER BY i.code, b.bar_time`, [[...HOME_CODES], barDate, sessionEnd])).rows;
    const byCode = new Map<string, Map<HomeFrequency, Map<string, { price: number; fetched: string | null }>>>();
    const add = (code: string, freq: HomeFrequency, time: unknown, price: number, fetched: string | null) => {
      const ts = isoOrNull(time);
      if (!ts || Date.parse(ts) > sessionEnd.getTime() || shanghaiDate(new Date(ts)) !== barDate
        || !Number.isFinite(price) || price <= 0) return;
      const at = indexClock(ts);
      if (!inSession(at)) return;
      const periods = byCode.get(code) ?? new Map();
      const series = periods.get(freq) ?? new Map();
      series.set(ts, { price, fetched });
      periods.set(freq, series);
      byCode.set(code, periods);
    };
    for (const row of rows) {
      add(row.code, row.freq, row.ts, Number(row.price), isoOrNull(row.fetched_at));
    }
    const live = currentSession ? await options.live?.(day, now, HOME_CODES).catch(() => null) : null;
    for (const row of live?.bars ?? []) add(row.code, row.freq, row.time, row.price, isoOrNull(live?.fetched_at));
    const isPastDay = barDate < currentDay;
    const indices = HOME_CODES.map((code) => {
      const row = board.indices.find((item) => item.code === code);
      const periods = byCode.get(code);
      const fine = periods?.get("5m");
      const expected = completedIndexMinutes(minute, 5);
      const freq = fine?.size && (fine.size >= expected.length || !periods?.get("30m")?.size) ? "5m"
        : periods?.get("30m")?.size ? "30m" : periods?.get("60m")?.size ? "60m" : null;
      const series = freq ? [...periods!.get(freq)!].sort(([a], [b]) => a.localeCompare(b)) : [];
      const lastBar = series.at(-1);
      const bars = series.map(([ts, bar]) => ({ at: indexClock(ts), price: bar.price }));
      const quote = (minute >= 570 && minute < 900 ? live?.quotes : undefined)?.find((item) => item.code === code
        && Date.parse(item.time) > Date.parse(lastBar?.[0] ?? `${barDate}T09:29:59+08:00`)
        && Date.parse(item.time) >= sessionEnd.getTime() - 120_000);
      const points = quote ? [...bars, { at: indexClock(quote.time), price: quote.price }] : bars;
      const segments = splitSegments(points, freq ? Number.parseInt(freq, 10) : 5);
      const dailyFetched = fetchedByCode.get(code) ?? null;
      const closeAt = `${barDate}T15:00:00+08:00`;
      const hasDaily = row?.close != null;
      const closeBasis = hasDaily && (isPastDay || (currentSession && minute >= 900 && dailyFetched !== null
        && Date.parse(dailyFetched) >= Date.parse(closeAt)));
      const closeBar = currentSession && minute >= 900 && lastBar && Date.parse(lastBar[0]) === Date.parse(closeAt);
      const prevClose = quote?.prev_close && quote.prev_close > 0 ? quote.prev_close : row?.prev_close ?? null;
      const dayBasis = !closeBasis && !lastBar && !quote && hasDaily && !currentSession;
      const price = closeBasis || dayBasis ? row!.close! : quote?.price ?? lastBar?.[1].price ?? null;
      const changePct = closeBasis || dayBasis ? row?.change_pct ?? null
        : prevClose && prevClose > 0 && price !== null ? Number(((price / prevClose - 1) * 100).toFixed(2)) : null;
      const priceSource = closeBasis || closeBar ? "close" : quote ? "quote" : lastBar ? "intraday" : dayBasis ? "day" : null;
      const asOf = closeBasis ? closeAt : quote?.time ?? lastBar?.[0] ?? null;
      const fetchedAt = closeBasis || dayBasis ? dailyFetched : quote ? isoOrNull(live?.fetched_at) : lastBar?.[1].fetched ?? null;
      const gap = price === null
        ? `无 ${barDate} 行情`
        : !bars.length ? (quote ? "尚无可用的已收线区间" : "无当日分时，按日线展示")
          : segments.length > 1 ? `分时中间缺 ${segments.length - 1} 段，缺段不连线`
            : priceSource === "intraday" && currentSession ? "最新报价暂不可用，显示最近已收线的价格" : null;
      return {
        code,
        name: row?.name ?? INDEX_NAMES.get(code) ?? code,
        price,
        change_pct: changePct,
        bar_date: barDate,
        as_of: asOf,
        fetched_at: fetchedAt,
        price_source: priceSource,
        points,
        segments,
        freq,
        coverage: bars.length ? {
          bars: bars.length, first_at: bars[0]!.at, last_at: bars.at(-1)!.at,
          breaks: Math.max(segments.length - 1, 0),
        } : null,
        gap,
      } satisfies HomeIndex;
    });
    // 主图默认上证；它没有分时但有别的指数有，就退到第一个有分时的，避免整块空白
    const main = indices.find((item) => item.code === "000001.SH" && item.points.length > 0)?.code
      ?? indices.find((item) => item.points.length > 0)?.code
      ?? (historical ? indices.find((item) => item.price !== null)?.code : null)
      ?? null;
    return { indices, main };
  }, "行情区读取失败，可稍后重试");

  const indices = indicesBlock.value?.indices ?? HOME_CODES.map((code) => emptyIndex(code, code, "行情区暂不可用"));
  return {
    indices, main_index_code: indicesBlock.value?.main ?? null, refresh_indices: refresh,
    status: indicesBlock.status.state === "ok" && indices.every((item) => item.price === null)
      ? { state: "empty" as const, message: null } : indicesBlock.status,
  };
}

const indexFormatter = new Intl.DateTimeFormat("en-GB", { timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
const indexClock = (time: string) => indexFormatter.format(new Date(time));

/** 首页报告和行情各自取数，行情刷新复用同一个读面。 */
export async function readHomeBriefing(db: Pick<pg.Pool, "query">, options: HomeReadOptions = {}): Promise<HomeBriefing> {
  const now = options.now ?? new Date();
  const generatedAt = now.toISOString();
  const currentDay = shanghaiDate(now);
  const day = options.date ?? currentDay;
  const historical = day < currentDay;
  const dayFacts = homeDayFactsReader(db, day);
  const indicesPromise = readHomeIndexBoard(db, { ...options, now }, dayFacts);

  // ---------- 报告区：按发布时间倒序取候选，选第一条真正有用户可见摘要的 ----------
  const marketBlock = await safeBlock(async () => {
    // 旧产物有两种形态（artifacts[0] 本身是产物，或挂在任务回执的 expectation 里），
    // 直接复用大盘预期域已有的公共表达式，不复制一套旧选择规则。
    const candidates = (await db.query<{
      run_id: string; status: string; formal: boolean | null; trigger_kind: string; target_date: string;
      for_date: string | null; session_phase: string | null; analysis_at: Date | string;
      market_as_of: string | null; headline: unknown; commentary: unknown; indices: unknown;
      data_gaps: unknown; gaps_json: unknown; source: "pipeline" | "legacy";
    }>(
      `WITH legacy AS (
         SELECT r.id, r.status, r.trigger_kind, r.target_date, r.session_phase, r.analysis_at,
                r.data_gaps, r.finished_at, r.created_at,
                (${ENVELOPE_SQL}) AS envelope
           FROM job_run r
          WHERE r.target_date <= $2::date AND (NOT $3::boolean OR r.target_date = $2::date)
       ), readable AS (
         SELECT i.run_id AS run_id, r.status, i.formal, i.trigger_kind,
                to_char(i.target_date, 'YYYY-MM-DD') AS target_date,
                to_char(i.for_date, 'YYYY-MM-DD') AS for_date,
                i.session_phase, i.analysis_at,
                COALESCE(r.evidence_anchor_at::text, NULLIF(m.recap_json->>'as_of', '')) AS market_as_of,
                i.headline_json AS headline, m.commentary_json AS commentary, m.indices_json AS indices,
                r.data_gaps, m.gaps_json AS gaps_json, 'pipeline'::text AS source,
                COALESCE(i.published_at, r.finished_at, r.created_at) AS published_at
           FROM analysis_run_index i
           JOIN market_analysis_result m ON m.run_id = i.run_id
           JOIN job_run r ON r.id = i.run_id
          WHERE i.domain = 'market'
            AND i.target_date <= $2::date AND (NOT $3::boolean OR i.target_date = $2::date)
            AND i.status IN ('complete', 'partial')
            AND r.status IN ('success', 'partial')
            AND m.kind IN ('postclose', 'intraday')
            AND (
              COALESCE(btrim(m.commentary_json->>'summary'), '') <> ''
              OR (jsonb_typeof(m.indices_json) = 'array' AND EXISTS (
                SELECT 1 FROM jsonb_array_elements(m.indices_json) AS e
                 WHERE COALESCE(btrim(e->>'trend_summary'), '') <> ''
              ))
            )
         UNION ALL
         SELECT l.id, l.status, (l.envelope->>'formal')::boolean, l.trigger_kind,
                to_char(COALESCE(l.target_date, (l.envelope->>'target_date')::date), 'YYYY-MM-DD'),
                to_char(NULLIF(l.envelope->>'for_date', '')::date, 'YYYY-MM-DD'),
                COALESCE(l.session_phase, 'postclose'), l.analysis_at,
                NULL, NULL, l.envelope->'commentary', l.envelope->'indices',
                l.data_gaps, NULL, 'legacy'::text,
                COALESCE(l.finished_at, l.created_at)
           FROM legacy l
          WHERE l.envelope->>'schema' = $1
            AND l.envelope->>'kind' IN ('postclose', 'intraday')
            AND l.status IN ('success', 'partial')
            AND (
              COALESCE(btrim(l.envelope->'commentary'->>'summary'), '') <> ''
              OR (jsonb_typeof(l.envelope->'indices') = 'array' AND EXISTS (
                SELECT 1 FROM jsonb_array_elements(l.envelope->'indices') AS e
                 WHERE COALESCE(btrim(e->>'trend_summary'), '') <> ''
              ))
            )
            AND NOT EXISTS (SELECT 1 FROM analysis_run_index x WHERE x.run_id = l.id)
       )
       SELECT * FROM readable
        ORDER BY published_at DESC NULLS LAST, run_id DESC
        LIMIT 5`,
      [EXPECTATION_SCHEMA, day, historical])).rows;
    // 空 JSON / 占位文本不挡次新可读报告：候选里挑第一条有可见摘要的。
    const chosen = candidates
      .map((row) => ({ row, summary: visibleSummary(row.commentary, row.indices) }))
      .find((item) => item.summary !== null) ?? null;
    const latestMarket: HomeReport | null = chosen ? {
      run_id: String(chosen.row.run_id),
      status: chosen.row.status,
      formal: chosen.row.formal === true,
      trigger_kind: chosen.row.trigger_kind,
      target_date: chosen.row.target_date,
      for_date: chosen.row.for_date ?? null,
      session_phase: chosen.row.session_phase ?? null,
      analysis_at: isoOrNull(chosen.row.analysis_at) ?? String(chosen.row.analysis_at ?? ""),
      market_as_of: isoOrNull(chosen.row.market_as_of),
      headline: headlineOf(chosen.row.headline),
      commentary: chosen.summary,
      findings: findingsOf(chosen.row.commentary),
      status_label: statusLabel(chosen.row.status),
      material_gaps: gapList(chosen.row.data_gaps, chosen.row.gaps_json),
      source: chosen.row.source,
    } : null;

    // 最新失败：只认该任务最近一次运行本身失败；更早已被后续运行覆盖的失败不再报。
    const lastRun = (await db.query<{
      id: string; status: string; target_date: string | null; finished_at: string | null; data_gaps: unknown;
    }>(
      `SELECT r.id::text AS id, r.status, r.target_date::text AS target_date,
              r.finished_at::text AS finished_at, r.data_gaps
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE d.code = 'market_postclose_expectation'
          AND r.target_date <= $1::date AND (NOT $2::boolean OR r.target_date = $1::date)
          AND coalesce(r.run_snapshot->>'shadow_product', 'false') <> 'true'
        ORDER BY r.id DESC LIMIT 1`, [day, historical])).rows[0] ?? null;
    const latestFailure: HomeFailure | null = lastRun && lastRun.status === "failed" ? {
      run_id: lastRun.id,
      status: lastRun.status,
      target_date: lastRun.target_date,
      finished_at: isoOrNull(lastRun.finished_at),
      code: (() => {
        const first = (Array.isArray(lastRun.data_gaps) ? lastRun.data_gaps : [])
          .find((gap): gap is string => typeof gap === "string" && gap.trim().length > 0);
        return first ? gapItem(first).code : null;
      })(),
      label: historical ? "所选日最近一次盘后预期失败" : "最近一次运行失败（不影响上方历史报告）",
    } : null;
    return { latestMarket, latestFailure };
  }, "报告区读取失败，可稍后重试");

  const latestMarket = marketBlock.value?.latestMarket ?? null;
  const latestFailure = marketBlock.value?.latestFailure ?? null;

  // ---------- 消息区：已发布快照的业务偏向；当日不可核就标未知 ----------
  const newsBlock = await safeBlock(async () => {
    // 不传日期：取最近一次已发布快照，再自己判断是不是当日的；当日不可核就只作历史快照列出。
    const snapshot = await getLatestMarketNews(db, historical ? day : undefined);
    if (!snapshot) return { state: "empty" as const, bias: UNKNOWN_NEWS };
    const capturedAt = isoOrNull(snapshot.captured_at);
    const label = NEWS_LABELS[snapshot.market_bias] ?? "未知";
    // 未来采集时间不是“当天新鲜”：时钟/来源异常时宁可标未知，也不当成当前偏向。
    const capturedMs = capturedAt ? Date.parse(capturedAt) : Number.NaN;
    const visible = snapshot.target_date === day
      && Number.isFinite(capturedMs) && capturedMs <= now.getTime()
      && (historical || now.getTime() - capturedMs <= 4 * 3600_000);
    if (visible) {
      return {
        state: "ok" as const,
        bias: {
          label, as_of: capturedAt, summary: textOrNull(snapshot.summary),
          target_date: snapshot.target_date, stale: historical, previous: null,
        },
      };
    }
    if (historical) return { state: "empty" as const, bias: UNKNOWN_NEWS };
    // 非当日或过期快照：当前偏向标未知，历史快照只按它自己的时点单独列出。
    return {
      state: "empty" as const,
      bias: {
        ...UNKNOWN_NEWS,
        previous: {
          label, target_date: snapshot.target_date,
          captured_at: capturedAt ?? snapshot.captured_at,
          summary: textOrNull(snapshot.summary) ?? "",
        },
      },
    };
  }, "消息区读取失败，可稍后重试");
  const newsBias = newsBlock.value?.bias ?? UNKNOWN_NEWS;

  // ---------- 今日关注板块：上一开市日盘后产出、适用今天的最新可读结论 ----------
  const sectorBlock = await safeBlock(
    async () => readSectorToday(db, { today: day, day: await dayFacts() }),
    historical ? "所选日关注板块读取失败，可稍后重试" : "今日关注板块读取失败，可稍后重试");
  const sectorToday = sectorBlock.value ?? null;

  // ---------- 当日结果：复盘 / 全池复核 / 自选研究。三块互不依赖，并行读取，各自报错 ----------
  const [recapBlock, poolBlock, watchBlock] = await Promise.all([
    safeBlock(async () => readRecapResult(db, { today: day, day: await dayFacts() }), "复盘读取失败，可稍后重试"),
    safeBlock(async () => readPoolReviewResult(db, { today: day, day: await dayFacts() }), "关注池复核读取失败，可稍后重试"),
    safeBlock(async () => readWatchResearchResult(db, { today: day, day: await dayFacts() }), "自选研究读取失败，可稍后重试"),
  ]);

  const { status: indicesStatus, ...indexBoardView } = await indicesPromise;
  const blocks = {
    market: marketBlock.status.state === "ok" && !latestMarket
      ? { state: "empty" as const, message: null }
      : marketBlock.status,
    indices: indicesStatus,
    news: newsBlock.status.state === "ok" && !newsBias.as_of
      ? { state: "empty" as const, message: null }
      : newsBlock.status,
    // 板块块：有可读分支才算 ok；休市、未确认、在途、失败、未发布都没有可读结论，按空态给页面。
    sector_today: sectorBlock.status.state === "ok" && sectorToday?.branches_done == null
      ? { state: "empty" as const, message: null }
      : sectorBlock.status,
    // 当日结果三块：读到真实产物才算 ok；没有产物、在途、失败都按空态给页面，业务状态在各自字段里。
    recap: recapBlock.status.state === "ok" && recapBlock.value?.status !== "published"
      ? { state: "empty" as const, message: null } : recapBlock.status,
    pool_review: poolBlock.status.state === "ok" && poolBlock.value?.counts == null
      ? { state: "empty" as const, message: null } : poolBlock.status,
    watch_research: watchBlock.status.state === "ok" && watchBlock.value?.reports == null
      ? { state: "empty" as const, message: null } : watchBlock.status,
  };

  return {
    generated_at: generatedAt,
    view_date: day,
    historical,
    blocks,
    ...indexBoardView,
    latest_market: latestMarket,
    latest_failure: latestFailure,
    news_bias: newsBias,
    quick_entries: QUICK_ENTRIES,
    sector_today: sectorToday,
    daily_results: { recap: recapBlock.value, pool_review: poolBlock.value, watch_research: watchBlock.value },
  };
}

function emptyIndex(code: string, name: string, gap: string): HomeIndex {
  return {
    code, name, price: null, change_pct: null, bar_date: null, as_of: null,
    fetched_at: null, price_source: null, points: [], segments: [], freq: null,
    coverage: null, gap,
  };
}
