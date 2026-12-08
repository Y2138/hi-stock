// datasource 服务：通道编排（扶摇 → 新浪/东财受控降级）、
// market_bar 幂等落库、MA5/10/20/60 补算、market_fetch_run 留痕、每日更新链路。
// 设计契约：docs/product/Stock_策略演进系统_产品方案_v2.0.md §5.1、§5.4
import type pg from "pg";
import { queueMissingDailyIndicators } from "../indicators/service.js";
import {
  HithinkChannel,
  HithinkEnvelopeError,
  HithinkHttpError,
  fetchRawStockDaily,
  fetchLatestFundamental,
  fetchFundamentalHistory,
  fetchSnapshot,
  fetchValuationSnapshots,
  snapshotDate,
  type HithinkDeps,
  type CorporateActionQuote,
  type SnapshotKind,
  type SnapshotQuote,
} from "./hithink.js";
import { SinaChannel, type AkshareDeps } from "./akshare.js";
import type { Bar, Channel, FetchRequest, FetchResult, MarketFreq } from "./types.js";

/** 可查询对象：连接池或事务内客户端（与一期 repo 约定一致） */
export type Db = Pick<pg.Pool, "query">;

export interface ServiceDeps {
  /** 通道列表（按优先级排序）；缺省 [hithink, sina]，测试可注入假通道 */
  channels?: Channel[];
  /** 快照供应商；缺省走扶摇，单测只在这一层替换，编排与落库仍是生产代码。 */
  snapshot?: typeof fetchSnapshot;
  hithinkDeps?: HithinkDeps;
  akshareDeps?: AkshareDeps;
  /** 调度作业关联；M3 Runner 传入后，所有 market_fetch_run 都归到同一 job_run。 */
  jobRunId?: string;
}

function hithinkDeps(db: Db, deps: Pick<ServiceDeps, "hithinkDeps">): HithinkDeps {
  return { ...deps.hithinkDeps, db: deps.hithinkDeps?.db ?? db };
}

function defaultChannels(db: Db, deps: ServiceDeps): Channel[] {
  return [new HithinkChannel(hithinkDeps(db, deps)), new SinaChannel(deps.akshareDeps ?? {})];
}

function scopeOf(req: FetchRequest): Record<string, unknown> {
  return { instruments: [req.code], freq: req.freq, range: { start: req.start, end: req.end } };
}

function barTimeOf(bar: Bar, freq: MarketFreq): string {
  // T6：day/futures_day 存 bar_date 当日 00:00:00Z；30m 存实际时刻
  if (freq === "30m") {
    if (!bar.time) throw new Error(`30m K线缺少时刻: ${bar.date}`);
    return bar.time;
  }
  return `${bar.date}T00:00:00Z`;
}

/** 标的档案不存在则登记（kind 由频率推断：期货连续 → futures，其余默认 stock） */
export async function ensureInstrument(
  db: Db,
  code: string,
  name?: string,
  freq: MarketFreq = "day",
): Promise<string> {
  const kind = freq === "futures_day" ? "futures" : "stock";
  const inserted = await db.query<{ id: string }>(
    `INSERT INTO market_instrument (code, name, kind) VALUES ($1, $2, $3)
     ON CONFLICT (code) DO NOTHING RETURNING id`,
    [code, name ?? code, kind],
  );
  if (inserted.rows[0]) return String(inserted.rows[0].id);
  const existing = await db.query<{ id: string }>("SELECT id FROM market_instrument WHERE code = $1", [
    code,
  ]);
  if (!existing.rows[0]) throw new Error(`instrument 登记异常：${code}`);
  return String(existing.rows[0].id);
}

/**
 * 幂等落库 market_bar：主键 (instrument_id, freq, bar_date, bar_time) 冲突时更新。
 * 单条多行 INSERT，原子完成；返回写入行数。
 * insertOnly：历史补缺专用，冲突行不改行情值/来源/fetched_at，只统计真正新增的行。
 */
export async function storeBars(
  db: Db,
  instrumentId: string,
  freq: MarketFreq,
  bars: Bar[],
  channel: string,
  options: { markIndicator?: boolean; insertOnly?: boolean } = {},
): Promise<number> {
  if (bars.length === 0) return 0;
  if (freq === "day") {
    const dates = [...new Set(bars.map((bar) => bar.date))];
    const calendar = await db.query<{ trade_date: string; is_open: boolean }>(
      `SELECT trade_date::text, is_open FROM market_trading_day WHERE trade_date = ANY($1::date[])`, [dates],
    );
    const byDate = new Map(calendar.rows.map((row) => [row.trade_date, row.is_open]));
    const invalidDates = dates.filter((date) => byDate.get(date) !== true);
    if (invalidDates.length) {
      const gaps = invalidDates.map((date) => ({ code: "*", freq, date, reason: byDate.has(date) ? "交易日历标记为非交易日" : "缺少交易日历记录" }));
      await insertFetchRun(db, { channel, scope: { freq, dates: invalidDates }, rowsWritten: 0, gaps });
      throw new Error(`日线写入被拒绝：${invalidDates.join(",")} 不具备有效交易日历`);
    }
    const duplicateDates: string[] = [];
    for (const date of dates) {
      const previous = (await db.query<{ date: string; open: number; high: number; low: number; close: number; volume: number | null }>(
        `SELECT bar.bar_date::text AS date,bar.open::float,bar.high::float,bar.low::float,bar.close::float,bar.volume::float
           FROM market_bar bar JOIN market_trading_day day ON day.trade_date=bar.bar_date AND day.is_open=true
          WHERE bar.instrument_id=$1 AND bar.freq='day' AND bar.bar_date < $2::date
          ORDER BY bar.bar_date DESC LIMIT 1`,
        [instrumentId, date],
      )).rows[0];
      const current = bars.find((bar) => bar.date === date);
      if (previous && current && previous.open === current.open && previous.high === current.high && previous.low === current.low && previous.close === current.close && (previous.volume ?? null) === (current.volume ?? null)) duplicateDates.push(date);
    }
    if (duplicateDates.length) {
      const gaps = duplicateDates.map((date) => ({ code: instrumentId, freq, date, reason: "suspected_duplicate：与前一已落库日线OHLCV完全一致" }));
      await insertFetchRun(db, { channel, scope: { instrument_id: instrumentId, freq, dates: duplicateDates }, rowsWritten: 0, gaps });
      throw new Error(`日线写入疑似重复数据：${duplicateDates.join(",")}`);
    }
  }
  const dates: string[] = [];
  const times: string[] = [];
  const opens: number[] = [];
  const highs: number[] = [];
  const lows: number[] = [];
  const closes: number[] = [];
  const volumes: (number | null)[] = [];
  const turnovers: (number | null)[] = [];
  const adjustments: (string | null)[] = [];
  const volumeUnits: (string | null)[] = [];
  for (const bar of bars) {
    dates.push(bar.date);
    times.push(barTimeOf(bar, freq));
    opens.push(bar.open);
    highs.push(bar.high);
    lows.push(bar.low);
    closes.push(bar.close);
    volumes.push(bar.volume ?? null);
    turnovers.push(bar.turnover ?? null);
    adjustments.push(bar.adjustment ?? null);
    // A 股股票/指数/ETF/板块日线与 30 分钟成交量按“股”落库；期货日线保留未知单位。
    volumeUnits.push(bar.volumeUnit ?? (freq === "futures_day" ? null : "股"));
  }
  // 历史补缺只插缺行：冲突即视为“已有合格行”，不更新值/来源/fetched_at。
  const conflictClause = options.insertOnly
    ? `ON CONFLICT (instrument_id, freq, bar_date, bar_time) DO NOTHING`
    : `ON CONFLICT (instrument_id, freq, bar_date, bar_time) DO UPDATE SET
         open = EXCLUDED.open, high = EXCLUDED.high, low = EXCLUDED.low, close = EXCLUDED.close,
         volume = EXCLUDED.volume,
         turnover = EXCLUDED.turnover,
         adjustment = COALESCE(EXCLUDED.adjustment, market_bar.adjustment),
         volume_unit = COALESCE(EXCLUDED.volume_unit, market_bar.volume_unit),
         channel = EXCLUDED.channel, fetched_at = now()`;
  const r = await db.query<{ rows_written: number }>(
    `WITH written AS (
       INSERT INTO market_bar
       (instrument_id, freq, bar_date, bar_time, open, high, low, close, volume, turnover, adjustment, volume_unit, channel)
       SELECT $1, $2, d, t, o, h, l, c, v, amount, adj, unit, $3
       FROM unnest(
         $4::date[], $5::timestamptz[], $6::numeric[], $7::numeric[],
         $8::numeric[], $9::numeric[], $10::numeric[], $11::numeric[], $12::text[], $13::text[]
       ) AS u(d, t, o, h, l, c, v, amount, adj, unit)
       ${conflictClause}
       RETURNING bar_date
     ), dirty AS (
       INSERT INTO market_indicator_dirty
         (instrument_id, freq, earliest_date, generation, reason, updated_at)
       SELECT $1, $2, min(bar_date), 1, '行情写入或历史修订', now() FROM written
       WHERE $14::boolean
       HAVING count(*) > 0
       ON CONFLICT (instrument_id, freq) DO UPDATE SET
         earliest_date = LEAST(market_indicator_dirty.earliest_date, EXCLUDED.earliest_date),
         generation = market_indicator_dirty.generation + 1,
         reason = EXCLUDED.reason,
         updated_at = now()
       RETURNING 1
     )
     SELECT count(*)::int AS rows_written FROM written`,
    [instrumentId, freq, channel, dates, times, opens, highs, lows, closes, volumes, turnovers, adjustments, volumeUnits,
     options.markIndicator !== false],
  );
  return r.rows[0]?.rows_written ?? bars.length;
}

const MA_WINDOWS = [5, 10, 20, 60] as const;

/**
 * 落库后补算 MA5/10/20/60（设计 §5.4 第 2 步）：按 bar_date/bar_time 升序对收盘价滚动均值，
 * 窗口不足留空（NULL）；仅更新值有变化的行。
 */
export async function recomputeMa(db: Db, instrumentId: string, freq: MarketFreq): Promise<number> {
  const r = await db.query<{
    bar_date: string;
    bar_time: string;
    close: string;
    ma5: string | null;
    ma10: string | null;
    ma20: string | null;
    ma60: string | null;
  }>(
    `SELECT to_char(bar_date, 'YYYY-MM-DD') AS bar_date, bar_time, close::float8 AS close,
            ma5::float8 AS ma5, ma10::float8 AS ma10, ma20::float8 AS ma20, ma60::float8 AS ma60
     FROM market_bar WHERE instrument_id = $1 AND freq = $2
     ORDER BY bar_date ASC, bar_time ASC`,
    [instrumentId, freq],
  );
  const closes = r.rows.map((row) => Number(row.close));
  let updated = 0;
  for (let i = 0; i < r.rows.length; i++) {
    const mas: (number | null)[] = MA_WINDOWS.map((w) => {
      if (i + 1 < w) return null;
      let sum = 0;
      for (let j = i + 1 - w; j <= i; j++) sum += closes[j]!;
      return sum / w;
    });
    const row = r.rows[i]!;
    const current = [row.ma5, row.ma10, row.ma20, row.ma60].map((v) =>
      v == null ? null : Number(v),
    );
    const changed = mas.some((v, k) =>
      v == null ? current[k] != null : current[k] == null || Math.abs(current[k]! - v) > 1e-9,
    );
    if (!changed) continue;
    await db.query(
      `UPDATE market_bar SET ma5 = $4, ma10 = $5, ma20 = $6, ma60 = $7
       WHERE instrument_id = $1 AND freq = $2 AND bar_date = $3 AND bar_time = $8`,
      [instrumentId, freq, row.bar_date, mas[0], mas[1], mas[2], mas[3], row.bar_time],
    );
    updated += 1;
  }
  return updated;
}

/** 每次获取写一条 market_fetch_run（设计 §5.1）；返回 run id */
export async function insertFetchRun(
  db: Db,
  input: {
    channel: string;
    scope: Record<string, unknown>;
    rowsWritten: number;
    degradedFrom?: string;
    gaps?: unknown[];
    jobRunId?: string;
  },
): Promise<string> {
  const r = await db.query<{ id: string }>(
    `INSERT INTO market_fetch_run (job_run_id, channel, scope, rows_written, degraded_from, gaps, finished_at)
     VALUES ($1, $2, $3, $4, $5, $6, now()) RETURNING id`,
    [
      input.jobRunId ?? null,
      input.channel,
      JSON.stringify(input.scope),
      input.rowsWritten,
      input.degradedFrom ?? null,
      JSON.stringify(input.gaps ?? []),
    ],
  );
  return String(r.rows[0]!.id);
}

/** 批量文件补齐缺失成交额。原始 OHLC、成交量及交易日均匹配才允许补入。 */
export async function repairDumpTurnover(db: Db, input: {
  date: string;
  rows: Array<{ code: string; open: number; high: number; low: number; close: number; volume: number; amount: number }>;
  dryRun?: boolean;
}): Promise<{ matched: number; written: number }> {
  const rows = input.rows.filter((row) => /^\d{6}\.(SH|SZ|BJ)$/u.test(row.code)
    && [row.open, row.high, row.low, row.close, row.volume, row.amount].every(Number.isFinite)
    && row.open > 0 && row.close > 0 && row.high >= Math.max(row.open, row.close)
    && row.low > 0 && row.low <= Math.min(row.open, row.close) && row.volume > 0 && row.amount > 0);
  if (new Set(rows.map((row) => row.code)).size !== rows.length) throw new Error("批量文件同日标的重复");
  if (!rows.length) return { matched: 0, written: 0 };
  const sql = `WITH candidates AS (
    SELECT b.instrument_id, b.bar_date, b.bar_time, r.amount
      FROM jsonb_to_recordset($2::jsonb) r(code text, open numeric, high numeric, low numeric, close numeric, volume numeric, amount numeric)
      JOIN market_instrument i ON i.code = r.code AND i.kind = 'stock'
      JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = $1::date
      JOIN market_trading_day d ON d.trade_date = b.bar_date AND d.is_open
     WHERE b.channel = 'hithink_dump' AND b.volume_unit = '股'
       AND (b.turnover IS NULL OR b.turnover = 0) AND b.volume = r.volume
       AND b.open_raw = round(r.open, 4) AND b.high_raw = round(r.high, 4)
       AND b.low_raw = round(r.low, 4) AND b.close_raw = round(r.close, 4)
  )`;
  if (input.dryRun) {
    const result = await db.query<{ n: number }>(`${sql} SELECT count(*)::int AS n FROM candidates`, [input.date, JSON.stringify(rows)]);
    return { matched: result.rows[0]?.n ?? 0, written: 0 };
  }
  const result = await db.query(`${sql}
     UPDATE market_bar b SET turnover = c.amount, fetched_at = now()
       FROM candidates c WHERE b.instrument_id = c.instrument_id AND b.freq = 'day'
       AND b.bar_date = c.bar_date AND b.bar_time = c.bar_time
       AND (b.turnover IS NULL OR b.turnover = 0)`, [input.date, JSON.stringify(rows)]);
  const written = result.rowCount ?? 0;
  return { matched: written, written };
}

export interface FetchStoreOutcome {
  code: string;
  freq: MarketFreq;
  channel: string;
  degradedFrom?: string;
  /** 真正新增（insertOnly 时）/真正写入（正常增量）的行数。 */
  rowsWritten: number;
  fetchRunId: string;
  firstDate: string | null;
  lastDate: string | null;
  /** 供应商返回的总行数（含宽窗）。 */
  vendorRows: number;
  /** 裁剪到允许目标日期后、可入库的合格行数。 */
  qualifiedRows: number;
  /** insertOnly 下真正新增的行数；正常增量等于 rowsWritten。 */
  insertedRows: number;
  /** insertOnly 下因已存在而跳过的行数；正常增量为 0。 */
  skippedExisting: number;
}

/** 供应商常按宽窗口返回：入库前裁剪到明确的目标日期，避免补缺改到别的交易日。 */
export function trimBarsToDates(bars: Bar[], dates: string[]): Bar[] {
  const allowed = new Set(dates);
  return bars.filter((bar) => allowed.has(bar.date));
}

export async function storeCorporateActions(
  db: Db,
  code: string,
  actions: CorporateActionQuote[],
  status: "success" | "empty" = actions.length ? "success" : "empty",
): Promise<number> {
  const instrumentId = await ensureInstrument(db, code, undefined, "day");
  let written = 0;
  for (const action of actions) {
    const result = await db.query(
      `INSERT INTO market_corporate_action
        (instrument_id,ex_date,dividend_per_share,bonus_per_share,rights_ratio,rights_price,source,raw_summary,fetched_at)
       VALUES ($1,$2,$3,$4,$5,$6,'hithink',$7,now())
       ON CONFLICT (instrument_id,ex_date) DO UPDATE SET dividend_per_share=EXCLUDED.dividend_per_share,
         bonus_per_share=EXCLUDED.bonus_per_share,rights_ratio=EXCLUDED.rights_ratio,
         rights_price=EXCLUDED.rights_price,source=EXCLUDED.source,raw_summary=EXCLUDED.raw_summary,fetched_at=now()`,
      [instrumentId, action.exDate, action.dividendPerShare, action.bonusPerShare,
        action.rightsRatio, action.rightsPrice, JSON.stringify(action.rawSummary)],
    );
    written += result.rowCount ?? 0;
  }
  await db.query(
    `INSERT INTO market_corporate_action_sync_state (instrument_id,last_checked_at,latest_ex_date,status,last_error)
     VALUES ($1,now(),$2,$3,NULL) ON CONFLICT (instrument_id) DO UPDATE SET last_checked_at=now(),
       latest_ex_date=GREATEST(market_corporate_action_sync_state.latest_ex_date,EXCLUDED.latest_ex_date),
       status=EXCLUDED.status,last_error=NULL,updated_at=now()`,
    [instrumentId, actions.at(-1)?.exDate ?? null, status],
  );
  return written;
}

export interface FinancialFetchRequest {
  code: string;
}

export interface FinancialStoreOutcome {
  code: string;
  status: "success" | "partial";
  valuationRows: number;
  fundamentalRows: number;
  rowsWritten: number;
  fetchRunId: string;
  gaps: unknown[];
}

/** 最新估值与最近共同报告期财务三表直连扶摇并幂等落库。 */
export async function fetchFinancialAndStore(
  db: Db,
  request: FinancialFetchRequest,
  deps: Pick<ServiceDeps, "hithinkDeps" | "jobRunId"> = {},
  modules: { valuation?: boolean; fundamental?: boolean } = {},
): Promise<FinancialStoreOutcome> {
  // 按需补采只补缺项：不传 modules 时保持原行为（估值 + 最新财报）
  const wantValuation = modules.valuation !== false;
  const wantFundamental = modules.fundamental !== false;
  const instrumentId = await ensureInstrument(db, request.code, undefined, "day");
  const gaps: unknown[] = [];
  let valuationRows = 0;
  let fundamentalRows = 0;
  if (wantValuation) try {
    const quote = (await fetchValuationSnapshots([request.code], hithinkDeps(db, deps)))[0];
    if (!quote) {
      gaps.push({ code: request.code, domain: "valuation", reason: "扶摇未返回该标的估值快照" });
    } else {
      const result = await db.query(
        `INSERT INTO valuation_snapshot
           (instrument_id, as_of_date, pe_ttm, pb, ps_ttm, source, raw_summary)
         VALUES ($1, $2, $3, $4, $5, 'hithink', $6)
         ON CONFLICT (instrument_id, as_of_date) DO UPDATE SET
           pe_ttm = EXCLUDED.pe_ttm, pb = EXCLUDED.pb, ps_ttm = EXCLUDED.ps_ttm,
           source = EXCLUDED.source, raw_summary = EXCLUDED.raw_summary`,
        [instrumentId, quote.asOfDate, quote.peTtm, quote.pb, quote.psTtm, JSON.stringify(quote.rawSummary)],
      );
      valuationRows = result.rowCount ?? 1;
    }
  } catch (error) {
    gaps.push({ code: request.code, domain: "valuation", reason: (error as Error).message });
  }
  if (wantFundamental) try {
    const quote = await fetchLatestFundamental(request.code, hithinkDeps(db, deps));
    const result = await db.query(
      `INSERT INTO fundamental_snapshot
         (instrument_id, as_of_date, report_period, revenue, net_profit, operating_cashflow,
          roe, gross_margin, debt_ratio, source, raw_summary)
       VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'hithink', $10)
       ON CONFLICT (instrument_id, as_of_date, report_period) DO UPDATE SET
         revenue = EXCLUDED.revenue, net_profit = EXCLUDED.net_profit,
         operating_cashflow = EXCLUDED.operating_cashflow, roe = EXCLUDED.roe,
         gross_margin = EXCLUDED.gross_margin, debt_ratio = EXCLUDED.debt_ratio,
         source = EXCLUDED.source, raw_summary = EXCLUDED.raw_summary`,
      [
        instrumentId, quote.asOfDate, quote.reportPeriod, quote.revenue, quote.netProfit,
        quote.operatingCashflow, quote.roe, quote.grossMargin, quote.debtRatio,
        JSON.stringify(quote.rawSummary),
      ],
    );
    fundamentalRows = result.rowCount ?? 1;
  } catch (error) {
    gaps.push({ code: request.code, domain: "fundamental", reason: (error as Error).message });
  }
  const rowsWritten = valuationRows + fundamentalRows;
  const fetchRunId = await insertFetchRun(db, {
    channel: "hithink",
    scope: { instruments: [request.code], op: "financial_snapshots", valuation: wantValuation, fundamental: wantFundamental },
    rowsWritten,
    gaps,
    jobRunId: deps.jobRunId,
  });
  if (rowsWritten === 0) {
    throw new Error(`财务与估值均未写入（market_fetch_run #${fetchRunId} 已留痕）`);
  }
  return {
    code: request.code,
    status: gaps.length ? "partial" : "success",
    valuationRows,
    fundamentalRows,
    rowsWritten,
    fetchRunId,
    gaps,
  };
}

/** 研究台账多期财务：只写带真实报告日的共同报告期（数据截至的报告日，不是首次披露日），估值仍走既有最新快照服务。 */
export async function fetchFundamentalHistoryAndStore(
  db: Db,
  request: FinancialFetchRequest,
  deps: Pick<ServiceDeps, "hithinkDeps" | "jobRunId"> = {},
) {
  if (!/^\d{6}\.(SH|SZ|BJ)$/.test(request.code)) throw new Error("基本面需要完整A股代码");
  const instrumentId = await ensureInstrument(db, request.code, undefined, "day");
  const gaps: unknown[] = [];
  let rowsWritten = 0;
  try {
    const history = await fetchFundamentalHistory(request.code, hithinkDeps(db, deps), 8);
    gaps.push(...history.gaps);
    if (history.quotes.length < 8) gaps.push({ reason: "可用共同报告期不足8期", available_periods: history.quotes.length });
    for (const quote of history.quotes) {
      const result = await db.query(
        `INSERT INTO fundamental_snapshot
           (instrument_id, as_of_date, report_period, revenue, net_profit, operating_cashflow,
            roe, gross_margin, debt_ratio, source, raw_summary)
         VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'hithink',$10)
         ON CONFLICT (instrument_id, as_of_date, report_period) DO UPDATE SET
           revenue=EXCLUDED.revenue, net_profit=EXCLUDED.net_profit,
           operating_cashflow=EXCLUDED.operating_cashflow, roe=EXCLUDED.roe,
           gross_margin=EXCLUDED.gross_margin, debt_ratio=EXCLUDED.debt_ratio,
           source=EXCLUDED.source, raw_summary=EXCLUDED.raw_summary`,
        [instrumentId, quote.asOfDate, quote.reportPeriod, quote.revenue, quote.netProfit,
          quote.operatingCashflow, quote.roe, quote.grossMargin, quote.debtRatio, JSON.stringify(quote.rawSummary)],
      );
      rowsWritten += result.rowCount ?? 0;
    }
  } catch (error) {
    // 上游正文可能回显凭据；持久化只保留安全类别与数值码。
    gaps.push({ reason: error instanceof HithinkEnvelopeError ? "upstream_failed"
      : error instanceof HithinkHttpError ? "http_failed" : "fetch_or_storage_failed",
      ...(error instanceof HithinkEnvelopeError ? { code: error.code } : {}),
      ...(error instanceof HithinkHttpError ? { http_status: error.status } : {}),
    });
  }
  const fetchRunId = await insertFetchRun(db, {
    channel: "hithink", scope: { instruments: [request.code], op: "fundamental_history", periods: 8 },
    rowsWritten, gaps, jobRunId: deps.jobRunId,
  });
  if (!rowsWritten) throw new Error(`历史财务未写入（market_fetch_run #${fetchRunId} 已留痕）`);
  return { code: request.code, status: gaps.length ? "partial" as const : "success" as const,
    rowsWritten, fundamentalRows: rowsWritten, fetchRunId, gaps };
}

/**
 * 按优先级编排通道完成一次获取并落库（设计 §5.1）：
 * 高优先级通道失败时尝试下一支持通道，降级写 market_fetch_run.degraded_from，不静默切换；
 * 全部通道失败时同样写 market_fetch_run（gaps 记录原因）后抛错。
 */
export async function fetchAndStore(
  db: Db,
  req: FetchRequest,
  deps: ServiceDeps & { instrumentName?: string } = {},
  options: {
    markIndicator?: boolean;
    /** 历史补缺：只插缺行，不更新已有行。 */
    insertOnly?: boolean;
    /** 允许入库的目标日期；供应商返回宽窗口时先裁剪。 */
    allowedDates?: string[];
    /** 审计口径标记，例如 missing_only。 */
    op?: string;
  } = {},
): Promise<FetchStoreOutcome> {
  const candidates = (deps.channels ?? defaultChannels(db, deps)).filter((c) => c.supports(req));
  if (candidates.length === 0) {
    throw new Error(`没有通道支持该请求: ${req.code} ${req.freq}`);
  }
  const instrumentId = await ensureInstrument(db, req.code, deps.instrumentName, req.freq);
  let result: FetchResult | null = null;
  const failures: string[] = [];
  let degradedFrom: string | undefined;
  for (const ch of candidates) {
    try {
      result = { bars: await ch.fetch(req), channel: ch.name };
      if (failures.length > 0) degradedFrom = candidates[0]!.name;
      break;
    } catch (err) {
      failures.push(`${ch.name}: ${(err as Error).message}`);
    }
  }
  if (!result) {
    const runId = await insertFetchRun(db, {
      channel: candidates[0]!.name,
      scope: scopeOf(req),
      rowsWritten: 0,
      degradedFrom: candidates[0]!.name,
      gaps: [{ code: req.code, freq: req.freq, error: failures.join("；") }],
      jobRunId: deps.jobRunId,
    });
    throw new Error(`全部通道失败（market_fetch_run #${runId} 已留痕）：${failures.join("；")}`);
  }
  result.degradedFrom = degradedFrom;
  const vendorRows = result.bars.length;
  // 供应商可能忽略窗口返回整段历史：只保留明确请求的目标日期，其余不进入写库与计数。
  const bars = options.allowedDates ? trimBarsToDates(result.bars, options.allowedDates) : result.bars;
  const qualifiedRows = bars.length;
  const auditExtra = options.insertOnly
    ? {
      ...(options.op ? { op: options.op } : {}),
      allowed_dates: options.allowedDates ?? null,
      vendor_rows: vendorRows,
      qualified_rows: qualifiedRows,
    }
    : {};
  if (bars.length === 0) {
    const fetchRunId = await insertFetchRun(db, {
      channel: result.channel,
      scope: { ...scopeOf(req), ...auditExtra, inserted_rows: 0, skipped_existing: 0 },
      rowsWritten: 0,
      degradedFrom,
      gaps: [{ code: req.code, freq: req.freq, reason: "供应商返回的行都不在允许的目标日期内" }],
      jobRunId: deps.jobRunId,
    });
    return {
      code: req.code, freq: req.freq, channel: result.channel, degradedFrom,
      rowsWritten: 0, fetchRunId, firstDate: null, lastDate: null,
      vendorRows, qualifiedRows, insertedRows: 0, skippedExisting: 0,
    };
  }
  const rowsWritten = await storeBars(db, instrumentId, req.freq, bars, result.channel, {
    markIndicator: options.markIndicator,
    insertOnly: options.insertOnly,
  });
  const skippedExisting = options.insertOnly ? Math.max(qualifiedRows - rowsWritten, 0) : 0;
  // 补缺不重算历史指标：避免顺带改写既有行的派生列；指标由原刷新链路单独处理。
  if (!options.insertOnly && req.freq !== "30m" && options.markIndicator !== false) {
    await recomputeMa(db, instrumentId, req.freq);
  }
  const fetchRunId = await insertFetchRun(db, {
    channel: result.channel,
    scope: {
      ...scopeOf(req),
      ...auditExtra,
      vendor_rows: vendorRows,
      qualified_rows: qualifiedRows,
      inserted_rows: rowsWritten,
      skipped_existing: skippedExisting,
    },
    rowsWritten,
    degradedFrom,
    gaps: [],
    jobRunId: deps.jobRunId,
  });
  return {
    code: req.code,
    freq: req.freq,
    channel: result.channel,
    degradedFrom,
    rowsWritten,
    fetchRunId,
    firstDate: bars[0]!.date,
    lastDate: bars[bars.length - 1]!.date,
    vendorRows,
    qualifiedRows,
    insertedRows: rowsWritten,
    skippedExisting,
  };
}

/**
 * 历史补缺：只对给定目标日期与频率补缺行。
 * 复用同一采集通道与写入服务，写入端 insert-only；已有合格行（含并发先写）不改值/来源/fetched_at。
 */
export async function fetchMissingBars(
  db: Db,
  input: { code: string; freq: MarketFreq; dates: string[] },
  deps: ServiceDeps & { instrumentName?: string } = {},
): Promise<FetchStoreOutcome> {
  const dates = [...new Set(input.dates.filter((date) => /^\d{4}-\d{2}-\d{2}$/u.test(date)))].sort();
  if (dates.length === 0) throw new Error("历史补缺需要至少一个 YYYY-MM-DD 目标日期");
  return fetchAndStore(
    db,
    { code: input.code, freq: input.freq, start: dates[0]!, end: dates[dates.length - 1]! },
    deps,
    { insertOnly: true, allowedDates: dates, op: "missing_only", markIndicator: false },
  );
}

/** 补写已有股票日线的未复权成交价；不改前复权价、成交量或已有原始价。 */
export async function fillRawStockDaily(db: Db, code: string, date: string, deps: ServiceDeps = {}): Promise<number> {
  const existing = await db.query<{ id: string; missing: boolean; invalid: boolean }>(
    `SELECT bar.instrument_id::text AS id,
            (bar.open_raw IS NULL OR bar.high_raw IS NULL OR bar.low_raw IS NULL OR bar.close_raw IS NULL) AS missing,
            (bar.open_raw<=0 OR bar.high_raw<=0 OR bar.low_raw<=0 OR bar.close_raw<=0) AS invalid
       FROM market_instrument instrument JOIN market_bar bar ON bar.instrument_id=instrument.id
      WHERE instrument.code=$1 AND instrument.kind='stock' AND bar.freq='day' AND bar.bar_date=$2::date
      ORDER BY bar.bar_time DESC LIMIT 1`, [code, date],
  );
  const row = existing.rows[0];
  if (!row) throw new Error(`${code} 在 ${date} 无已落库股票日线，拒绝单独补写原始价`);
  if (row.invalid) throw new Error(`${code} 在 ${date} 已有未复权价非正，拒绝静默覆盖`);
  if (!row.missing) return 0;
  const raw = await fetchRawStockDaily(code, date, hithinkDeps(db, deps));
  const written = await db.query(
    `UPDATE market_bar SET open_raw=COALESCE(open_raw,$3), high_raw=COALESCE(high_raw,$4),
            low_raw=COALESCE(low_raw,$5), close_raw=COALESCE(close_raw,$6)
      WHERE instrument_id=$1 AND freq='day' AND bar_date=$2::date
        AND (open_raw IS NULL OR high_raw IS NULL OR low_raw IS NULL OR close_raw IS NULL)`,
    [row.id, date, raw.open, raw.high, raw.low, raw.close],
  );
  return written.rowCount ?? 0;
}

export interface DailyUpdateScope {
  /** 需要写入日线的全部代码（可含全市场宽域标的，只做快照追加） */
  codes: string[];
  /**
   * 允许缺口修复与逐标的 K 线重拉的代码；缺省等于 codes。
   * 全市场模式下用它把宽域标的排除在重拉之外，避免除权/停牌触发全市场逐标的请求。
   */
  refetchCodes?: string[];
  /**
   * 日更后需要重算指标与均线的代码（信号相关范围：持仓、标的池、核心指数、行业板块、结构候选）。
   * 缺省等于 codes；全市场模式下用它把宽域标的排除在每日指标计算之外，控制计算成本。
   * 宽域标的的指标由每周全市场重算任务分批补齐。
   */
  indicatorCodes?: string[];
  /** 期货主力连续品种（如 CU0），当年起窗口覆盖拉取 */
  futures?: string[];
  /** 需要 30 分钟线的代码（关键位分析范围） */
  minute30?: string[];
  /** 目标交易日 YYYY-MM-DD */
  date: string;
  /** 当日收盘使用快照；历史目标日只使用历史 K 线。 */
  dayMode?: "snapshot" | "historical";
}

export interface DailyUpdateSummary {
  date: string;
  snapshotRows: number;
  refetched: string[];
  /** 因宽域模式跳过逐标的 K 线重拉的标的数（仅计数，不记为任务缺口） */
  refetchSkipped?: number;
  futuresRows: number;
  minute30Rows: number;
  gaps: unknown[];
  fetchRunIds: string[];
}

function addDays(date: string, days: number): string {
  const [y, m, d] = date.split("-").map(Number);
  const t = Date.UTC(y!, m! - 1, d!) + days * 86400_000;
  return new Date(t).toISOString().slice(0, 10);
}

function dayDiff(later: string, earlier: string): number {
  return Math.round((Date.parse(`${later}T00:00:00Z`) - Date.parse(`${earlier}T00:00:00Z`)) / 86400_000);
}

async function missingValidDailyCodes(db: Db, codes: string[], targetDate: string): Promise<string[]> {
  if (codes.length === 0) return [];
  const result = await db.query<{ code: string }>(
    `SELECT requested.code
       FROM unnest($1::text[]) WITH ORDINALITY AS requested(code, sort)
      WHERE NOT EXISTS (
        SELECT 1
          FROM market_instrument i
          JOIN market_bar b ON b.instrument_id = i.id
         WHERE i.code = requested.code
           AND b.freq = 'day'
           AND b.bar_date = $2
           AND b.open > 0
           AND b.high > 0
           AND b.low > 0
           AND b.close > 0
      )
      ORDER BY requested.sort`,
    [codes, targetDate],
  );
  return result.rows.map((row) => row.code);
}

async function backfillDailyCodes(
  db: Db,
  codes: string[],
  targetDate: string,
  deps: ServiceDeps,
): Promise<{ rows: number; refetched: string[]; fetchRunIds: string[]; gaps: unknown[] }> {
  const missing = await missingValidDailyCodes(db, codes, targetDate);
  let rows = 0;
  const refetched: string[] = [];
  const fetchRunIds: string[] = [];
  const gaps: unknown[] = [];
  const failed = new Set<string>();
  for (const code of missing) {
    try {
      const outcome = await fetchMissingBars(db, { code, freq: "day", dates: [targetDate] }, deps);
      rows += outcome.rowsWritten;
      refetched.push(code);
      fetchRunIds.push(outcome.fetchRunId);
    } catch (error) {
      failed.add(code);
      gaps.push({ code, freq: "day", reason: (error as Error).message });
    }
  }
  for (const code of await missingValidDailyCodes(db, missing, targetDate)) {
    if (!failed.has(code)) gaps.push({ code, freq: "day", reason: `历史日线未返回目标日 ${targetDate} 的有效数据` });
  }
  return { rows, refetched, fetchRunIds, gaps };
}

const CLOSE_30M = ["10:00", "10:30", "11:00", "11:30", "13:30", "14:00", "14:30", "15:00"];

async function incompleteHalfHourCodes(db: Db, codes: string[], date: string): Promise<string[]> {
  if (codes.length === 0) return [];
  const { rows } = await db.query<{ code: string }>(
    `SELECT wanted.code FROM unnest($1::text[]) AS wanted(code)
      LEFT JOIN market_instrument i ON i.code = wanted.code
      LEFT JOIN market_bar b ON b.instrument_id = i.id AND b.freq = '30m' AND b.bar_date = $2::date
       AND b.close > 0 AND to_char(b.bar_time AT TIME ZONE 'Asia/Shanghai', 'HH24:MI') = ANY($3::text[])
      GROUP BY wanted.code HAVING count(DISTINCT to_char(b.bar_time AT TIME ZONE 'Asia/Shanghai', 'HH24:MI')) < $4`,
    [codes, date, CLOSE_30M, CLOSE_30M.length],
  );
  return rows.map((row) => row.code);
}

async function groupSnapshotCodes(db: Db, codes: string[]): Promise<Array<{ kind: SnapshotKind; codes: string[] }>> {
  if (codes.length === 0) return [];
  const result = await db.query<{ code: string; kind: SnapshotKind }>(
    `SELECT code, CASE WHEN kind = 'board' THEN 'index' ELSE kind END AS kind
       FROM market_instrument
      WHERE code = ANY($1::text[]) AND kind IN ('stock', 'index', 'board', 'etf')`,
    [codes],
  );
  const kindByCode = new Map(result.rows.map((row) => [row.code, row.kind]));
  const grouped: Record<SnapshotKind, string[]> = { stock: [], index: [], etf: [] };
  for (const code of codes) grouped[kindByCode.get(code) ?? "stock"].push(code);
  return (Object.entries(grouped) as Array<[SnapshotKind, string[]]>)
    .filter(([, groupCodes]) => groupCodes.length > 0)
    .map(([kind, groupCodes]) => ({ kind, codes: groupCodes }));
}

type DailySnapshotGap = { code: string; freq: "day"; reason: string };

/** 批量优先；整批失败时顺序二分，直到只跳过确实失败的单个标的。 */
async function fetchSnapshotWithIsolation(
  db: Db,
  codes: string[],
  kind: Exclude<SnapshotKind, "etf">,
  deps: ServiceDeps,
): Promise<{ quotes: SnapshotQuote[]; gaps: DailySnapshotGap[] }> {
  const quotes: SnapshotQuote[] = [];
  const gaps: DailySnapshotGap[] = [];
  const snapshotOf = deps.snapshot ?? fetchSnapshot;
  const fetchBatch = async (batch: string[]): Promise<void> => {
    try {
      quotes.push(...(await snapshotOf(batch, hithinkDeps(db, deps), kind)));
    } catch (err) {
      if (/429|4001|request limit exceeded|throttl/i.test((err as Error).message)) {
        gaps.push({ code: "*", freq: "day", reason: `${kind} 批量快照触发供应商限流` });
        return;
      }
      if (batch.length === 1) {
        gaps.push({ code: batch[0]!, freq: "day", reason: `${kind} 快照不可用: ${(err as Error).message}` });
        return;
      }
      const midpoint = Math.floor(batch.length / 2);
      await fetchBatch(batch.slice(0, midpoint));
      await fetchBatch(batch.slice(midpoint));
    }
  };
  await fetchBatch(codes);
  return { quotes, gaps };
}

/**
 * 每日更新链路（设计 §5.4）：
 * 1. 股票/指数/板块/ETF 按类型请求快照并追加最新交易日；缺口 >1 日或除权跳空对该标的 kline 重拉；
 * 2. 落库后补算 MA；3. 期货主力连续；4. 关键位所需 30 分钟线。
 * 数据卷导出（链路末尾）属 volume 模块，不在此函数内。
 */
export async function dailyMarketUpdate(
  db: Db,
  scope: DailyUpdateScope,
  deps: ServiceDeps = {},
): Promise<DailyUpdateSummary> {
  const summary: DailyUpdateSummary = {
    date: scope.date,
    snapshotRows: 0,
    refetched: [],
    futuresRows: 0,
    minute30Rows: 0,
    gaps: [],
    fetchRunIds: [],
  };
  const maDirty = new Map<string, string>();
  const refetchAllowed = new Set(scope.refetchCodes ?? scope.codes);
  // 信号相关范围即时触发指标；宽域标的在日更收尾差集对账时统一补入 worker 队列。
  const indicatorAllowed = new Set(scope.indicatorCodes ?? scope.codes);
  const previousOpen = scope.dayMode === "historical" ? null : await db.query<{ date: string | null }>(
    `SELECT max(trade_date)::text AS date
       FROM market_trading_day
      WHERE is_open AND trade_date < $1
        AND EXISTS (
          SELECT 1 FROM market_trading_day target
           WHERE target.trade_date = $1 AND target.is_open
        )`,
    [scope.date],
  );
  const previousOpenDate = previousOpen?.rows[0]?.date ?? null;

  // 第 1 步：股票、指数/板块、ETF 按类型批量快照；坏标的显式记缺口并跳过。
  for (const group of await groupSnapshotCodes(db, scope.codes)) {
    let groupRows = 0;
    const groupGaps: unknown[] = [];
    if (scope.dayMode === "historical") {
      const historical = await backfillDailyCodes(db, group.codes, scope.date, deps);
      summary.snapshotRows += historical.rows;
      summary.refetched.push(...historical.refetched);
      summary.fetchRunIds.push(...historical.fetchRunIds);
      summary.gaps.push(...historical.gaps);
      continue;
    }
    const failedCodes = new Set<string>();
    // ETF 端点只接受单只请求；股票/指数先批量，失败后才二分隔离坏标的。
    let quotes: SnapshotQuote[];
    if (group.kind === "etf") {
      quotes = [];
      for (const code of group.codes) {
        try {
          quotes.push(...(await (deps.snapshot ?? fetchSnapshot)([code], hithinkDeps(db, deps), "etf")));
        } catch (err) {
          failedCodes.add(code);
          groupGaps.push({ code, freq: "day", reason: `ETF 快照不可用: ${(err as Error).message}` });
        }
      }
    } else {
      const isolated = await fetchSnapshotWithIsolation(db, group.codes, group.kind, deps);
      quotes = isolated.quotes;
      groupGaps.push(...isolated.gaps);
      for (const gap of isolated.gaps) failedCodes.add(gap.code);
    }
    const quoteByCode = new Map(quotes.map((quote) => [quote.code, quote]));
    for (const code of group.codes) {
      if (failedCodes.has(code)) continue;
      const quote = quoteByCode.get(code);
      if (!quote) {
        groupGaps.push({ code, freq: "day", reason: "批量快照未返回该标的" });
        continue;
      }
      const barDate = snapshotDate(quote);
      if (barDate !== scope.date) {
        groupGaps.push({ code, freq: "day", reason: `快照交易日 ${barDate} 与目标日 ${scope.date} 不一致` });
        continue;
      }
      if ([quote.open, quote.high, quote.low, quote.close].some((value) => !Number.isFinite(value) || value <= 0)) {
        groupGaps.push({ code, freq: "day", reason: "快照存在非正或非有限 OHLC" });
        continue;
      }
      try {
        const instrumentId = await ensureInstrument(db, quote.code, undefined, "day");
        // 缺口/除权跳空检测：上一条日线不是前一开市日，或快照前收与库内前收偏差 >11%。
        const prev = await db.query<{ bar_date: string; close: string }>(
          `SELECT to_char(bar_date, 'YYYY-MM-DD') AS bar_date, close::float8 AS close
           FROM market_bar WHERE instrument_id = $1 AND freq = 'day' AND bar_date < $2
           ORDER BY bar_date DESC LIMIT 1`,
          [instrumentId, barDate],
        );
        const prevRow = prev.rows[0];
        const needRefetch =
          prevRow == null ||
          (previousOpenDate !== null && prevRow.bar_date !== previousOpenDate) ||
          (quote.prevClose != null && Math.abs(quote.prevClose - Number(prevRow.close)) / Number(prevRow.close) > 0.11) ||
          dayDiff(barDate, prevRow.bar_date) > 3;
        // 宽域标的（全市场扩展）只做快照追加；缺口只计数不重拉，也不记为任务缺口，
        // 避免每天因个别标的除权就触发全市场逐标的 K 线请求并把任务长期标成 partial。
        const skipRefetch = needRefetch && !refetchAllowed.has(code);
        if (skipRefetch) summary.refetchSkipped = (summary.refetchSkipped ?? 0) + 1;
        const computeIndicators = indicatorAllowed.has(code);
        if (needRefetch && !skipRefetch) {
          const start = prevRow ? addDays(prevRow.bar_date, 1) : addDays(barDate, -65);
          const outcome = await fetchAndStore(db, { code: quote.code, freq: "day", start, end: barDate }, deps, {
            markIndicator: computeIndicators,
          });
          summary.refetched.push(quote.code);
          summary.fetchRunIds.push(outcome.fetchRunId);
          groupRows += outcome.rowsWritten;
          if (computeIndicators) maDirty.set(instrumentId, code);
          continue;
        }
        groupRows += await storeBars(
          db,
          instrumentId,
          "day",
          [{
            date: barDate,
            open: quote.open,
            high: quote.high,
            low: quote.low,
            close: quote.close,
            volume: quote.volume,
            turnover: quote.turnover,
            adjustment: group.kind === "stock" ? "forward" : "none",
          }],
          "hithink",
          { markIndicator: computeIndicators },
        );
        if (computeIndicators) maDirty.set(instrumentId, code);
      } catch (err) {
        groupGaps.push({ code, freq: "day", reason: `日线处理失败: ${(err as Error).message}` });
      }
    }
    summary.fetchRunIds.push(
      await insertFetchRun(db, {
        channel: "hithink",
        scope: { instruments: group.codes, kind: group.kind, freq: "day", date: scope.date, op: "snapshot" },
        rowsWritten: groupRows,
        gaps: groupGaps,
        jobRunId: deps.jobRunId,
      }),
    );
    summary.gaps.push(...groupGaps);
    summary.snapshotRows += groupRows;
  }

  // 第 2 步：补算 MA（fetchAndStore 内部已对重拉标的算过，这里补快照追加路径）
  for (const [instrumentId, code] of maDirty) {
    try {
      await recomputeMa(db, instrumentId, "day");
    } catch (err) {
      summary.gaps.push({ code, freq: "day", reason: `均线重算失败: ${(err as Error).message}` });
    }
  }

  // 第 3 步：期货主力连续（当年起窗口覆盖拉取）
  for (const code of scope.futures ?? []) {
    try {
      const outcome = await fetchAndStore(
        db,
        { code, freq: "futures_day", start: `${scope.date.slice(0, 4)}-01-01`, end: scope.date },
        deps,
      );
      summary.futuresRows += outcome.rowsWritten;
      summary.fetchRunIds.push(outcome.fetchRunId);
    } catch (err) {
      summary.gaps.push({ code, freq: "futures_day", reason: (err as Error).message });
    }
  }

  // 日更保留近 15 日窗口。历史补跑只请求和补写目标日缺段。
  const historical = scope.dayMode === "historical";
  const minuteCodes = historical
    ? await incompleteHalfHourCodes(db, scope.minute30 ?? [], scope.date)
    : scope.minute30 ?? [];
  const failedMinutes = new Set<string>();
  for (const code of minuteCodes) {
    try {
      const outcome = historical ? await fetchMissingBars(db, { code, freq: "30m", dates: [scope.date] }, deps) : await fetchAndStore(
        db,
        { code, freq: "30m", start: addDays(scope.date, -15), end: scope.date },
        deps,
      );
      summary.minute30Rows += outcome.rowsWritten;
      summary.fetchRunIds.push(outcome.fetchRunId);
    } catch (err) {
      failedMinutes.add(code);
      summary.gaps.push({ code, freq: "30m", reason: (err as Error).message });
    }
  }
  if (historical) {
    for (const code of await incompleteHalfHourCodes(db, minuteCodes, scope.date)) {
      if (!failedMinutes.has(code)) summary.gaps.push({ code, freq: "30m", reason: `${scope.date} 的分时仍有缺段` });
    }
  }

  // 在所有日线写入结束后对账，避免宽域 markIndicator=false 标的等到周维护才补算。
  try {
    const queued = await queueMissingDailyIndicators(db, scope.date);
    summary.fetchRunIds.push(await insertFetchRun(db, {
      channel: "indicator_reconciliation",
      scope: { freq: "day", date: scope.date, op: "missing_indicator_requeue", queued_count: queued },
      rowsWritten: 0,
      gaps: [],
      jobRunId: deps.jobRunId,
    }));
  } catch (error) {
    summary.gaps.push({ code: "*", freq: "day", reason: `指标收尾对账失败: ${(error as Error).message}` });
  }
  return summary;
}
