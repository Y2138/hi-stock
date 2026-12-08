// 期货独立页读模型（F1/F2）：所选合约的日线区间、主连映射、品种仓单与品种库存。
// 只读本地 PostgreSQL 已入库数据，不触发采集、不补数；四个区块并行读取、各报状态：
// 一个区块失败（例如库存）不抹掉 K 线、映射或仓单。
// 口径：日线按合约；仓单按品种并保留原来源合约，同日多来源不求和，未知单位不换算；
// 库存独立读已接入的因子序列。结算、前结算与收盘分列，缺值不拿收盘替代。
import type pg from "pg";
import { apiErrors } from "../../http/router.js";
import { queryMacroFactors } from "../macro/service.js";

type Db = Pick<pg.Pool, "query">;

export type FuturesBlockState = "ok" | "empty" | "error";
export type FuturesContractKind = "listed" | "main_continuous" | "nearby_continuous";

const DATE_RE = /^\d{4}-\d{2}-\d{2}$/u;
const DEFAULT_LIMIT = 400;
const MAX_LIMIT = 1000;
const INVENTORY_METRIC = "inventory";

export interface FuturesRange { start: string | null; end: string | null; limit: number }

/** 只接受真实存在的日历日（2026-02-30、2026-13-01 这类不算），避免 500 或被悄悄进位。 */
function validDate(value: string): boolean {
  if (!DATE_RE.test(value)) return false;
  const at = Date.parse(`${value}T00:00:00Z`);
  return Number.isFinite(at) && new Date(at).toISOString().slice(0, 10) === value;
}

/** 区间是日期而不是固定根数；limit 只限制返回行数，各块用 truncated 说明是否截断。 */
export function parseFuturesRange(
  query: URLSearchParams,
  defaults: { start?: string | null; end?: string | null; limit?: number } = {},
): FuturesRange {
  const read = (name: "start" | "end"): string | null => {
    const raw = query.get(name);
    if (raw === null || raw.trim() === "") return null;
    const value = raw.trim();
    if (!validDate(value)) throw apiErrors.badRequest(`${name} 必须为 YYYY-MM-DD 格式的有效日期`);
    return value;
  };
  const start = read("start") ?? defaults.start ?? null;
  const end = read("end") ?? defaults.end ?? null;
  if (start && end && start > end) throw apiErrors.badRequest("start 不能晚于 end");
  const rawLimit = query.get("limit");
  const limit = Number(rawLimit === null || rawLimit.trim() === "" ? defaults.limit ?? DEFAULT_LIMIT : rawLimit);
  if (!Number.isInteger(limit) || limit < 1 || limit > MAX_LIMIT) {
    throw apiErrors.badRequest(`limit 须为 1–${MAX_LIMIT} 的整数`);
  }
  return { start, end, limit };
}

/** 数值列统一成 number 或 null：空串、缺失都不是 0。 */
function numberOrNull(value: unknown): number | null {
  if (value === null || value === undefined || value === "") return null;
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function textOrNull(value: unknown): string | null {
  return typeof value === "string" && value.trim() !== "" ? value : null;
}

function isoOrNull(value: unknown): string | null {
  if (value instanceof Date) return Number.isFinite(value.getTime()) ? value.toISOString() : null;
  if (typeof value !== "string" || !value.trim()) return null;
  const at = new Date(value.trim().replace(/([+-]\d{2})$/u, "$1:00"));
  return Number.isFinite(at.getTime()) ? at.toISOString() : null;
}

type Block<T> =
  | { state: "ok"; value: T; message: null }
  | { state: "error"; value: null; message: string };

/** 区块级失败只报固定文案：SQL 细节、DSN、参数不进页面。 */
async function readBlock<T>(label: string, run: () => Promise<T>): Promise<Block<T>> {
  try {
    return { state: "ok", value: await run(), message: null };
  } catch {
    return { state: "error", value: null, message: `${label}读取失败，可稍后重试` };
  }
}

/**
 * 区间条件按各块自己的日期字段追加。起止两个占位总是成对出现（缺省传 NULL），
 * 参数位置不随有没有区间变化；区间先滤再限量，由调用方随后追加 LIMIT 参数。
 */
function dateFilter(column: string, range: FuturesRange, params: unknown[]): string {
  params.push(range.start, range.end);
  const from = params.length - 1, to = params.length;
  return ` AND ($${from}::date IS NULL OR ${column} >= $${from}::date)`
    + ` AND ($${to}::date IS NULL OR ${column} <= $${to}::date)`;
}

export interface FuturesContractView {
  code: string; name: string; exchange: string | null; commodity_code: string;
  contract_kind: FuturesContractKind; contract_month: string | null;
  multiplier: number | null; tick_size: number | null; price_unit: string | null; trade_unit: string | null;
  currency: string | null; last_trade_date: string | null; listed_date: string | null; end_date: string | null;
  external_code: string | null; source: string | null;
  /** 库内该合约最新的日线日期（不受所选区间限制）；没有日线就是 null。 */
  latest_bar_date: string | null;
}

/** 合约身份与主键一起读出：之后的区块只按主键取数，代码只在入口精确匹配一次。 */
interface ContractIdentity { instrumentId: string; view: FuturesContractView }

export interface FuturesBarView {
  bar_date: string; open: number | null; high: number | null; low: number | null; close: number | null;
  volume: number | null; turnover: number | null; open_interest: number | null;
  settlement: number | null; prev_settlement: number | null;
  adjustment: string | null; channel: string | null; fetched_at: string | null;
}

export interface FuturesMappingView {
  trade_date: string; continuous_code: string; underlying_code: string;
  method_code: string; roll_reason: string | null; adjustment_factor: number | null;
  source: string | null; fetched_at: string | null;
}

export interface FuturesReceiptView {
  report_date: string; external_code: string; amount: number | null; amount_change: number | null;
  equivalent_lots: number | null; source: string | null; unit: string | null;
  published_at: string | null; fetched_at: string | null;
}

export interface FuturesCoverageRow {
  dataset: string; status: string; expected_count: number | null; written_count: number | null;
  latest_date: string | null; source: string | null; gaps: unknown[];
}

export interface FuturesInventoryObservation {
  period_end: string; value: number; published_at: string; revision_no: number;
  /** true 表示发布时间是历史回补的合成假设，不是上游真实发布日期。 */
  synthetic_initial_published_at: boolean;
}

export interface FuturesTabView {
  /** 读取时点（服务端时钟），不是行情时点。 */
  generated_at: string;
  contract: FuturesContractView;
  /** 最近一次同步批次的目标日及该品种逐数据集水位；该品种没有记录时为 null。 */
  coverage: { target_date: string; rows: FuturesCoverageRow[] } | null;
  range: FuturesRange;
  bars: {
    state: FuturesBlockState; message: string | null; items: FuturesBarView[];
    /** 按日期升序返回，直接驱动图表与明细。 */
    order: "asc"; returned: number; truncated: boolean;
    /** 仅在截断时统计：区间内共多少根。 */
    total_in_range: number | null;
    /** 返回的日线里是否带结算价；missing 表示来源不提供，未用收盘替代。 */
    settlement: "available" | "missing";
  };
  mapping: {
    state: FuturesBlockState; message: string | null;
    /** continuous=从连续合约看每天对应的真实合约；underlying=从真实合约反查引用它的连续合约。 */
    direction: "continuous" | "underlying"; items: FuturesMappingView[]; returned: number; truncated: boolean;
    /** 只列记录里相邻两条底层合约不同的位置，是「观察到的映射变化」，不是推断出的换月日或任期。 */
    changes: Array<{ trade_date: string; from_code: string; to_code: string }>;
    distinct_underlyings: number; first_date: string | null; last_date: string | null;
  };
  product_receipts: {
    state: FuturesBlockState; message: string | null; product_code: string; items: FuturesReceiptView[];
    returned: number; truncated: boolean; latest_report_date: string | null;
    distinct_sources: string[];
  };
  product_inventory: {
    state: FuturesBlockState; message: string | null;
    series: {
      series_code: string; market: string | null; metric_code: string; frequency: string; unit: string;
      source: string; revision_policy: string;
      /** 点时口径：只含该日结束前已发布的版本。 */
      as_of: string; latest_period: string | null; latest_value: number | null; latest_published_at: string | null;
      observations: FuturesInventoryObservation[];
      returned: number; truncated: boolean;
      /** 相邻两期间隔明显超过常见间隔的位置，照实列出，不补点。 */
      breaks: Array<{ from: string; to: string }>;
    } | null;
  };
}

async function readContract(db: Db, code: string): Promise<ContractIdentity> {
  const row = (await db.query<Record<string, unknown>>(
    `SELECT i.id::text AS instrument_id, i.code, i.name, c.exchange, c.commodity_code, c.contract_kind, c.contract_month,
            c.multiplier, c.tick_size, c.price_unit, c.trade_unit, c.currency,
            c.last_trade_date::text AS last_trade_date, c.listed_date::text AS listed_date,
            c.end_date::text AS end_date, c.external_code, c.source,
            (SELECT max(b.bar_date)::text FROM market_bar b WHERE b.instrument_id = i.id AND b.freq = 'futures_day') AS latest_bar_date
       FROM market_instrument i JOIN market_futures_contract c ON c.instrument_id = i.id
      WHERE i.code = $1 AND i.kind = 'futures'`, [code])).rows[0];
  // 代码保留原样精确匹配：未知合约明确 404，不改选别的合约。
  if (!row) throw apiErrors.notFound("期货标的不存在");
  const view: FuturesContractView = {
    code: String(row.code), name: String(row.name ?? row.code), exchange: textOrNull(row.exchange),
    commodity_code: String(row.commodity_code),
    contract_kind: row.contract_kind as FuturesContractKind, contract_month: textOrNull(row.contract_month),
    multiplier: numberOrNull(row.multiplier), tick_size: numberOrNull(row.tick_size),
    price_unit: textOrNull(row.price_unit), trade_unit: textOrNull(row.trade_unit), currency: textOrNull(row.currency),
    last_trade_date: textOrNull(row.last_trade_date), listed_date: textOrNull(row.listed_date),
    end_date: textOrNull(row.end_date), external_code: textOrNull(row.external_code), source: textOrNull(row.source),
    latest_bar_date: textOrNull(row.latest_bar_date),
  };
  return { instrumentId: String(row.instrument_id), view };
}

async function readCoverage(db: Db, product: string): Promise<FuturesTabView["coverage"]> {
  const rows = (await db.query<Record<string, unknown>>(
    `SELECT target_date::text AS target_date, dataset, status, expected_count, written_count,
            latest_date::text AS latest_date, source, gaps
       FROM futures_sync_coverage
      WHERE product_code = $1 AND target_date = (SELECT max(target_date) FROM futures_sync_coverage)
      ORDER BY dataset`, [product])).rows;
  // 这一批没有该品种的水位记录就说没有，不推断成「未接入」。
  if (rows.length === 0) return null;
  return {
    target_date: String(rows[0]!.target_date),
    rows: rows.map((row) => ({
      dataset: String(row.dataset), status: String(row.status),
      expected_count: numberOrNull(row.expected_count), written_count: numberOrNull(row.written_count),
      latest_date: textOrNull(row.latest_date), source: textOrNull(row.source),
      gaps: Array.isArray(row.gaps) ? row.gaps : [],
    })),
  };
}

async function readBars(db: Db, instrumentId: string, range: FuturesRange): Promise<FuturesTabView["bars"]> {
  // 日线主键即合约身份：按 instrument_id 取，区间先滤再限量，不用 A 股日历补期货缺口。
  const params: unknown[] = [instrumentId];
  const filter = dateFilter("b.bar_date", range, params);
  params.push(range.limit + 1);
  const rows = (await db.query<Record<string, unknown>>(
    `SELECT b.bar_date::text AS bar_date, b.open, b.high, b.low, b.close, b.volume, b.turnover,
            b.adjustment, b.channel, b.fetched_at, d.settlement, d.prev_settlement, d.open_interest
       FROM market_bar b
       LEFT JOIN market_futures_daily_detail d ON d.instrument_id = b.instrument_id AND d.trade_date = b.bar_date
      WHERE b.instrument_id = $1::bigint AND b.freq = 'futures_day'${filter}
      ORDER BY b.bar_date DESC
      LIMIT $${params.length}`, params)).rows;
  const truncated = rows.length > range.limit;
  const items = rows.slice(0, range.limit).reverse().map((row) => ({
    bar_date: String(row.bar_date),
    open: numberOrNull(row.open), high: numberOrNull(row.high), low: numberOrNull(row.low), close: numberOrNull(row.close),
    volume: numberOrNull(row.volume), turnover: numberOrNull(row.turnover), open_interest: numberOrNull(row.open_interest),
    settlement: numberOrNull(row.settlement), prev_settlement: numberOrNull(row.prev_settlement),
    adjustment: textOrNull(row.adjustment), channel: textOrNull(row.channel), fetched_at: isoOrNull(row.fetched_at),
  }));
  let totalInRange: number | null = null;
  if (truncated) {
    const countParams: unknown[] = [instrumentId];
    const countFilter = dateFilter("bar_date", range, countParams);
    totalInRange = Number((await db.query<{ n: string }>(
      `SELECT count(*)::text AS n FROM market_bar
        WHERE instrument_id = $1::bigint AND freq = 'futures_day'${countFilter}`,
      countParams)).rows[0]?.n ?? 0);
  }
  return {
    state: items.length > 0 ? "ok" : "empty", message: null, items, order: "asc",
    returned: items.length, truncated, total_in_range: totalInRange,
    settlement: items.some((item) => item.settlement !== null) ? "available" : "missing",
  };
}

async function readMapping(db: Db, contract: ContractIdentity, range: FuturesRange): Promise<FuturesTabView["mapping"]> {
  // 主连看它每天对应哪个真实合约；真实合约反查引用它的连续合约。两个方向都只回报已落库的记录。
  const direction = contract.view.contract_kind === "listed" ? "underlying" : "continuous";
  const params: unknown[] = [contract.instrumentId];
  const filter = dateFilter("r.trade_date", range, params);
  params.push(range.limit + 1);
  const rows = (await db.query<Record<string, unknown>>(
    `SELECT r.trade_date::text AS trade_date, c.code AS continuous_code, u.code AS underlying_code,
            r.method_code, r.roll_reason, r.adjustment_factor, r.source, r.fetched_at
       FROM market_futures_roll r
       JOIN market_instrument c ON c.id = r.continuous_instrument_id
       JOIN market_instrument u ON u.id = r.underlying_instrument_id
      WHERE r.${direction === "continuous" ? "continuous_instrument_id" : "underlying_instrument_id"} = $1::bigint${filter}
      ORDER BY r.trade_date DESC, r.method_code
      LIMIT $${params.length}`, params)).rows;
  const truncated = rows.length > range.limit;
  const items = rows.slice(0, range.limit).map((row) => ({
    trade_date: String(row.trade_date), continuous_code: String(row.continuous_code),
    underlying_code: String(row.underlying_code), method_code: String(row.method_code),
    roll_reason: textOrNull(row.roll_reason), adjustment_factor: numberOrNull(row.adjustment_factor),
    source: textOrNull(row.source), fetched_at: isoOrNull(row.fetched_at),
  }));
  // 每个记录日只看方法码序的第一条，从旧到新找底层合约变化的位置。
  const perDay = new Map<string, FuturesMappingView>();
  for (const item of items) if (!perDay.has(item.trade_date)) perDay.set(item.trade_date, item);
  const ordered = [...perDay.values()].sort((a, b) => a.trade_date.localeCompare(b.trade_date));
  const changes: FuturesTabView["mapping"]["changes"] = [];
  for (const [index, item] of ordered.entries()) {
    const previous = ordered[index - 1];
    if (previous && previous.underlying_code !== item.underlying_code) {
      changes.push({ trade_date: item.trade_date, from_code: previous.underlying_code, to_code: item.underlying_code });
    }
  }
  return {
    state: items.length > 0 ? "ok" : "empty", message: null, direction, items,
    returned: items.length, truncated, changes,
    distinct_underlyings: new Set(items.map((item) => item.underlying_code)).size,
    first_date: items.at(-1)?.trade_date ?? null, last_date: items[0]?.trade_date ?? null,
  };
}

async function readReceipts(db: Db, product: string, range: FuturesRange): Promise<FuturesTabView["product_receipts"]> {
  // 仓单是品种数据：按合约元数据里的品种键取，保留每行的原来源合约与来源；同日多来源不求和。
  const params: unknown[] = [product];
  const filter = dateFilter("report_date", range, params);
  params.push(range.limit + 1);
  const rows = (await db.query<Record<string, unknown>>(
    `SELECT report_date::text AS report_date, external_code, amount, amount_change, equivalent_lots,
            source, unit, published_at, fetched_at
       FROM futures_receipt_observation
      WHERE product_code = $1${filter}
      ORDER BY report_date DESC, external_code, source
      LIMIT $${params.length}`, params)).rows;
  const truncated = rows.length > range.limit;
  const items = rows.slice(0, range.limit).map((row) => ({
    report_date: String(row.report_date), external_code: String(row.external_code),
    amount: numberOrNull(row.amount), amount_change: numberOrNull(row.amount_change),
    equivalent_lots: numberOrNull(row.equivalent_lots), source: textOrNull(row.source), unit: textOrNull(row.unit),
    published_at: isoOrNull(row.published_at), fetched_at: isoOrNull(row.fetched_at),
  }));
  return {
    state: items.length > 0 ? "ok" : "empty", message: null, product_code: product, items,
    returned: items.length, truncated, latest_report_date: items[0]?.report_date ?? null,
    distinct_sources: [...new Set(items.map((item) => item.source ?? "未记录"))],
  };
}

/** 相邻两期间隔超过常见间隔（间隔中位数，偶数个取较小的一个）的 1.6 倍记为断档；只描述记录本身，不推断缺失值。 */
function inventoryBreaks(periods: string[]): Array<{ from: string; to: string }> {
  const day = 86_400_000;
  const deltas: number[] = [];
  for (const [index, period] of periods.entries()) {
    const previous = periods[index - 1];
    if (previous) deltas.push((Date.parse(`${period}T00:00:00Z`) - Date.parse(`${previous}T00:00:00Z`)) / day);
  }
  if (deltas.length === 0) return [];
  const typical = [...deltas].sort((a, b) => a - b)[Math.floor((deltas.length - 1) / 2)]!;
  const breaks: Array<{ from: string; to: string }> = [];
  for (const [index, period] of periods.entries()) {
    const previous = periods[index - 1];
    if (previous && deltas[index - 1]! > typical * 1.6) breaks.push({ from: previous, to: period });
  }
  return breaks;
}

async function readInventory(db: Db, product: string, range: FuturesRange): Promise<FuturesTabView["product_inventory"]> {
  // 库存按品种找已接入的序列，不在页面硬编码品种到序列的映射；没有序列就是空，不是错误。
  const series = (await db.query<Record<string, unknown>>(
    `SELECT series_code FROM market_factor_series
      WHERE active AND commodity_code = $1 AND metric_code = $2
      ORDER BY series_code LIMIT 1`, [product, INVENTORY_METRIC])).rows[0];
  if (!series) return { state: "empty", message: "该品种没有已接入的总库存序列。", series: null };
  // 复用宏观因子的点时口径：每个报告期只取读取时点之前已发布的最新一版。
  const factors = await queryMacroFactors(db, {
    seriesCodes: [String(series.series_code)], start: range.start ?? undefined, end: range.end ?? undefined,
  });
  const view = factors.series[0];
  if (!view) return { state: "empty", message: "该品种的总库存序列当前不可用。", series: null };
  const all = view.observations;
  const truncated = all.length > range.limit;
  const kept = truncated ? all.slice(all.length - range.limit) : all;
  if (kept.length === 0) {
    return { state: "empty", message: "所选区间没有已发布的库存记录。", series: null };
  }
  return {
    state: "ok", message: null,
    series: {
      series_code: view.series_code, market: view.market, metric_code: view.metric_code,
      frequency: view.frequency, unit: view.unit, source: view.source, revision_policy: view.revision_policy,
      as_of: factors.as_of, latest_period: kept.at(-1)?.period_end ?? null,
      latest_value: kept.at(-1)?.value ?? null, latest_published_at: kept.at(-1)?.published_at ?? null,
      observations: kept, returned: kept.length, truncated,
      breaks: inventoryBreaks(kept.map((item) => item.period_end)),
    },
  };
}

/** 独立期货页的所选合约详情：日线、映射、仓单、库存并行读取、各报状态，互不遮挡。 */
export async function readFuturesTab(db: Db, code: string, query: URLSearchParams): Promise<FuturesTabView> {
  const range = parseFuturesRange(query);
  const contract = await readContract(db, code);
  const { view } = contract;
  const product = view.commodity_code;
  const [coverage, bars, mapping, receipts, inventory] = await Promise.all([
    readBlock("同步水位", () => readCoverage(db, product)),
    readBlock("日线", () => readBars(db, contract.instrumentId, range)),
    readBlock("主连映射", () => readMapping(db, contract, range)),
    readBlock("仓单", () => readReceipts(db, product, range)),
    readBlock("库存", () => readInventory(db, product, range)),
  ]);
  return {
    generated_at: new Date().toISOString(),
    contract: view,
    coverage: coverage.value,
    range,
    bars: bars.value ?? {
      state: "error", message: bars.message, items: [], order: "asc",
      returned: 0, truncated: false, total_in_range: null, settlement: "missing",
    },
    mapping: mapping.value ?? {
      state: "error", message: mapping.message,
      direction: view.contract_kind === "listed" ? "underlying" : "continuous",
      items: [], returned: 0, truncated: false, changes: [], distinct_underlyings: 0, first_date: null, last_date: null,
    },
    product_receipts: receipts.value ?? {
      state: "error", message: receipts.message, product_code: product,
      items: [], returned: 0, truncated: false, latest_report_date: null, distinct_sources: [],
    },
    product_inventory: inventory.value ?? { state: "error", message: inventory.message, series: null },
  };
}
