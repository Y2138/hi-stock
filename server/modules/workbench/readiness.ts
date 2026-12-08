// 工作台只读数据准入：目标交易日、核心指数、沪深普通 A 股广度与成交覆盖。
// 阶段 0/1 只读：不补数、不推断停牌、不把缺日线当平盘或停牌。
import type pg from "pg";

export type ReadinessStatus = "ready" | "partial" | "blocked" | "closed";

/** P1 首期必需核心指数：上证、沪深300、中证1000。 */
export const REQUIRED_INDEX_CODES = ["000001.SH", "000300.SH", "000852.SH"] as const;
/** 辅助指数：缺失不阻塞，只影响相关展示。 */
export const AUX_INDEX_CODES = ["000016.SH", "000688.SH", "000905.SH", "399001.SZ", "399006.SZ"] as const;
/** 首期联调覆盖阈值；正式发布前需以最终口径重跑验证。 */
export const COVERAGE_THRESHOLD = 0.95;

export interface IndexCoverage {
  code: string;
  name: string | null;
  required: boolean;
  has_bar: boolean;
  close: number | null;
  turnover: number | null;
}

export interface DateCoverage {
  target_date: string;
  prev_open_date: string | null;
  is_open: boolean;
  universe: number;
  valid_bars: number;
  comparable: number;
  turnover_valid: number;
  valid_ratio: number;
  comparable_ratio: number;
  turnover_ratio: number;
  turnover_sum: number | null;
}

export interface ReadinessReport {
  status: ReadinessStatus;
  /** 阻塞归因：目标日缺数 / 前一开市日缺数 / 核心指数缺数。 */
  blocked_at: "target_date" | "prev_open_date" | "indices" | null;
  /** 休市时覆盖率不适用，界面不展示 0%。 */
  coverage_applicable: boolean;
  checked_at: string;
  target_date: string | null;
  prev_open_date: string | null;
  coverage: DateCoverage | null;
  indices: IndexCoverage[];
  threshold: number;
  gaps: string[];
  notes: string[];
}

function ratio(part: number, total: number): number {
  return total > 0 ? Math.round((part / total) * 10000) / 10000 : 0;
}

export async function hasStoredDailyBars(db: Pick<pg.Pool, "query">, date: string): Promise<boolean> {
  const { rows } = await db.query<{ ready: boolean }>(
    `SELECT EXISTS (SELECT 1 FROM market_bar WHERE freq = 'day' AND bar_date = $1::date AND close > 0) AS ready`,
    [date],
  );
  return rows[0]?.ready === true;
}

/** 目标日：显式传入优先；否则取今天（Asia/Shanghai）及之前最近的已确认开市日。 */
export async function resolveTargetDate(
  db: Pick<pg.Pool, "query">,
  requested?: string,
  now = new Date(),
): Promise<string | null> {
  if (requested) return requested;
  const today = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(now);
  const { rows } = await db.query<{ trade_date: string | null }>(
    "SELECT max(trade_date)::text AS trade_date FROM market_trading_day WHERE is_open AND trade_date <= $1::date",
    [today],
  );
  return rows[0]?.trade_date ?? null;
}

export async function dateCoverage(
  db: Pick<pg.Pool, "query">,
  targetDate: string,
): Promise<DateCoverage> {
  const { rows } = await db.query<{
    is_open: boolean | null;
    prev_open_date: string | null;
    universe: string;
    valid_bars: string;
    comparable: string;
    turnover_valid: string;
    turnover_sum: string | null;
  }>(
    `WITH target AS (
       SELECT $1::date AS d,
              (SELECT max(trade_date) FROM market_trading_day WHERE is_open AND trade_date < $1::date) AS pd,
              (SELECT is_open FROM market_trading_day WHERE trade_date = $1::date) AS is_open
     ), universe AS (
       SELECT i.id FROM market_instrument i
        WHERE i.kind = 'stock'
          AND i.code NOT LIKE '%.BJ'
          AND i.lifecycle_status = 'active'
     ), bars AS (
       SELECT u.id, b.close, b.turnover, b.volume_unit
         FROM universe u CROSS JOIN target t
         LEFT JOIN market_bar b
                ON b.instrument_id = u.id AND b.freq = 'day' AND b.bar_date = t.d
     ), prev AS (
       SELECT u.id, b.close AS pclose
         FROM universe u CROSS JOIN target t
         LEFT JOIN market_bar b
                ON b.instrument_id = u.id AND b.freq = 'day' AND b.bar_date = t.pd
     )
     SELECT t.is_open,
            t.pd::text AS prev_open_date,
            (SELECT count(*) FROM universe)::text AS universe,
            (SELECT count(*) FROM bars WHERE close > 0)::text AS valid_bars,
            (SELECT count(*) FROM bars JOIN prev USING (id) WHERE bars.close > 0 AND prev.pclose > 0)::text AS comparable,
            (SELECT count(*) FROM bars WHERE turnover IS NOT NULL AND volume_unit = '股')::text AS turnover_valid,
            (SELECT sum(turnover)::text FROM bars WHERE turnover IS NOT NULL AND volume_unit = '股') AS turnover_sum
       FROM target t`,
    [targetDate],
  );
  const row = rows[0];
  const universe = Number(row?.universe ?? 0);
  const validBars = Number(row?.valid_bars ?? 0);
  const comparable = Number(row?.comparable ?? 0);
  const turnoverValid = Number(row?.turnover_valid ?? 0);
  return {
    target_date: targetDate,
    prev_open_date: row?.prev_open_date ?? null,
    is_open: row?.is_open === true,
    universe,
    valid_bars: validBars,
    comparable,
    turnover_valid: turnoverValid,
    valid_ratio: ratio(validBars, universe),
    comparable_ratio: ratio(comparable, universe),
    turnover_ratio: ratio(turnoverValid, universe),
    turnover_sum: row?.turnover_sum === null || row?.turnover_sum === undefined ? null : Number(row.turnover_sum),
  };
}

export async function indexCoverage(
  db: Pick<pg.Pool, "query">,
  targetDate: string,
): Promise<IndexCoverage[]> {
  const codes = [...REQUIRED_INDEX_CODES, ...AUX_INDEX_CODES];
  const { rows } = await db.query<{ code: string; name: string | null; close: number | null; turnover: number | null }>(
    `SELECT i.code, i.name, b.close, b.turnover
       FROM market_instrument i
       LEFT JOIN market_bar b
              ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = $2::date
      WHERE i.code = ANY($1::text[])`,
    [codes, targetDate],
  );
  const byCode = new Map(rows.map((row) => [row.code, row]));
  return codes.map((code) => {
    const row = byCode.get(code);
    return {
      code,
      name: row?.name ?? null,
      required: (REQUIRED_INDEX_CODES as readonly string[]).includes(code),
      has_bar: row?.close !== null && row?.close !== undefined && Number(row.close) > 0,
      close: row?.close === null || row?.close === undefined ? null : Number(row.close),
      turnover: row?.turnover === null || row?.turnover === undefined ? null : Number(row.turnover),
    };
  });
}

export async function buildReadiness(
  db: Pick<pg.Pool, "query">,
  requested?: string,
  now = new Date(),
): Promise<ReadinessReport> {
  const checkedAt = now.toISOString();
  const targetDate = await resolveTargetDate(db, requested, now);
  if (!targetDate) {
    return {
      status: "closed", blocked_at: null, coverage_applicable: false,
      checked_at: checkedAt, target_date: null, prev_open_date: null,
      coverage: null, indices: [], threshold: COVERAGE_THRESHOLD,
      gaps: ["本地交易日历中没有已确认的开市日"], notes: [],
    };
  }
  const coverage = await dateCoverage(db, targetDate);
  const indices = await indexCoverage(db, targetDate);
  const gaps: string[] = [];
  const notes: string[] = [];

  if (!coverage.is_open) {
    gaps.push(`目标日 ${targetDate} 不是本地日历确认的开市日`);
    return {
      status: "closed", blocked_at: null, coverage_applicable: false,
      checked_at: checkedAt, target_date: targetDate,
      prev_open_date: coverage.prev_open_date, coverage, indices, threshold: COVERAGE_THRESHOLD,
      gaps, notes,
    };
  }
  if (!coverage.prev_open_date) gaps.push("缺少上一个确认开市日，无法计算可比涨跌与广度");

  for (const index of indices) {
    if (index.required && !index.has_bar) gaps.push(`必需指数 ${index.code} 缺少目标日日线`);
    if (!index.required && !index.has_bar) notes.push(`辅助指数 ${index.code} 缺少目标日日线，按缺项展示`);
  }
  if (coverage.valid_ratio < COVERAGE_THRESHOLD) {
    gaps.push(`有效日线覆盖 ${(coverage.valid_ratio * 100).toFixed(2)}% 低于阈值 ${(COVERAGE_THRESHOLD * 100).toFixed(0)}%`);
  }
  if (coverage.comparable_ratio < COVERAGE_THRESHOLD) {
    gaps.push(`可比涨跌覆盖 ${(coverage.comparable_ratio * 100).toFixed(2)}% 低于阈值 ${(COVERAGE_THRESHOLD * 100).toFixed(0)}%`);
  }
  if (coverage.turnover_ratio < COVERAGE_THRESHOLD) {
    gaps.push(`有效成交额覆盖 ${(coverage.turnover_ratio * 100).toFixed(2)}% 低于阈值 ${(COVERAGE_THRESHOLD * 100).toFixed(0)}%`);
  }
  notes.push(`分母为当前标的中沪/深普通 A 股（kind=stock，排除 .BJ），共 ${coverage.universe} 只；未核目标日历史成分`);
  notes.push("本地库没有停牌证据表：缺日线只记为缺项，不推断为停牌或平盘");
  notes.push("广度与涨跌使用目标日收盘对比上一个确认开市日收盘；market_bar.prev_close 当前为空，不使用该列");

  const requiredMissing = indices.some((index) => index.required && !index.has_bar);
  let status: ReadinessStatus;
  let blockedAt: ReadinessReport["blocked_at"] = null;
  if (requiredMissing) {
    status = "blocked";
    blockedAt = "indices";
  } else if (coverage.valid_ratio < COVERAGE_THRESHOLD) {
    status = "blocked";
    blockedAt = "target_date";
  } else if (coverage.comparable_ratio < COVERAGE_THRESHOLD) {
    status = "blocked";
    blockedAt = "prev_open_date";
  } else if (gaps.length > 0 || coverage.turnover_ratio < COVERAGE_THRESHOLD) {
    status = "partial";
  } else {
    status = "ready";
  }
  return {
    status, blocked_at: blockedAt, coverage_applicable: true,
    checked_at: checkedAt, target_date: targetDate,
    prev_open_date: coverage.prev_open_date, coverage, indices,
    threshold: COVERAGE_THRESHOLD, gaps, notes,
  };
}

/** 首页指数条：目标日收盘 vs 上一开市日收盘，涨跌用 A 股口径（红涨绿跌）。 */
export interface IndexBoardRow {
  code: string;
  name: string;
  required: boolean;
  close: number | null;
  prev_close: number | null;
  change: number | null;
  change_pct: number | null;
  /** 数据缺失时明确标缺，不填 0。 */
  status: "ok" | "missing";
}

export async function indexBoard(
  db: Pick<pg.Pool, "query">,
  requested?: string,
  now = new Date(),
): Promise<{ target_date: string | null; prev_open_date: string | null; indices: IndexBoardRow[] }> {
  const targetDate = await resolveTargetDate(db, requested, now);
  if (!targetDate) return { target_date: null, prev_open_date: null, indices: [] };
  const prev = (await db.query<{ d: string | null }>(
    `SELECT max(trade_date)::text AS d FROM market_trading_day
      WHERE is_open AND trade_date < $1::date`,
    [targetDate],
  )).rows[0]?.d ?? null;
  const codes = [...REQUIRED_INDEX_CODES, ...AUX_INDEX_CODES];
  const rows = await db.query<{ code: string; name: string | null; close: number | null; prev_close: number | null }>(
    `SELECT i.code, i.name,
            b.close::float8 AS close,
            prev.close::float8 AS prev_close
       FROM market_instrument i
       LEFT JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = $2::date
       LEFT JOIN market_bar prev ON prev.instrument_id = i.id AND prev.freq = 'day' AND prev.bar_date = $3::date
      WHERE i.code = ANY($1::text[])`,
    [codes, targetDate, prev],
  );
  const byCode = new Map(rows.rows.map((row) => [row.code, row]));
  return {
    target_date: targetDate,
    prev_open_date: prev,
    indices: codes.map((code) => {
      const row = byCode.get(code);
      const close = row?.close === null || row?.close === undefined ? null : Number(row.close);
      const prevClose = row?.prev_close === null || row?.prev_close === undefined ? null : Number(row.prev_close);
      const usable = close !== null && prevClose !== null && close > 0 && prevClose > 0;
      return {
        code,
        name: row?.name ?? code,
        required: (REQUIRED_INDEX_CODES as readonly string[]).includes(code),
        close,
        prev_close: prevClose,
        change: usable ? Number((close! - prevClose!).toFixed(2)) : null,
        change_pct: usable ? Number((((close! - prevClose!) / prevClose!) * 100).toFixed(2)) : null,
        status: usable ? "ok" : "missing",
      };
    }),
  };
}
