// 完整标的目录、板块目录/成分和交易日历的数据库同步服务。
import type pg from "pg";
import { inServiceTransaction, type TransactionDb } from "../db/transaction.js";
import { fetchBoardCatalog, fetchBoardConstituents, BOARD_TYPES, type BoardConstituent, type BoardType } from "./hithink-boards.js";
import {
  fetchAllTickers,
  fetchTradingDays,
  searchRemoteTickers,
  TICKER_ASSET_TYPES,
  type TickerIdentity,
} from "./hithink-meta.js";
import type { HithinkDeps } from "./hithink.js";
import { fetchSzseCalendarMonth, type ExchangeCalendarDay } from "./akshare.js";
import { insertFetchRun } from "./service.js";

type Db = Pick<pg.Pool, "query">;

const shanghaiMonthFormatter = new Intl.DateTimeFormat("en-CA", {
  timeZone: "Asia/Shanghai",
  year: "numeric",
  month: "2-digit",
});

/** 当前上海月份（YYYY-MM），不依赖服务器本地时区。 */
function shanghaiYearMonth(now: Date): string {
  return shanghaiMonthFormatter.format(now);
}

function shiftMonth(month: string, delta: number): string {
  const [year, mon] = month.split("-").map(Number) as [number, number];
  const total = year * 12 + (mon - 1) + delta;
  const y = Math.floor(total / 12);
  const m = total - y * 12 + 1;
  return `${String(y).padStart(4, "0")}-${String(m).padStart(2, "0")}`;
}

export type InstrumentKind = "stock" | "etf" | "index" | "board" | "fund" | "futures";

function identityKind(identity: TickerIdentity, boardCodes: ReadonlySet<string>): InstrumentKind {
  if (identity.assetType === "a-share") return "stock";
  if (identity.assetType === "fund-etf") return "etf";
  if (["fund-lof", "fund-otc", "fund-reits"].includes(identity.assetType)) return "fund";
  return boardCodes.has(identity.code) ? "board" : "index";
}

function capabilities(kind: InstrumentKind): Record<string, boolean> {
  if (kind === "stock") return { snapshot: true, daily_bar: true, financial: true };
  if (kind === "etf" || kind === "index") return { snapshot: true, daily_bar: true };
  if (kind === "board") return { snapshot: true, daily_bar: true, board_constituents: true };
  if (kind === "futures") return { snapshot: false, daily_bar: true };
  return { snapshot: false, daily_bar: false };
}

export async function upsertTickerIdentities(
  db: Db,
  identities: TickerIdentity[],
  boardCodes: ReadonlySet<string> = new Set(),
): Promise<number> {
  if (identities.length === 0) return 0;
  const rows = identities.map((identity) => {
    const kind = identityKind(identity, boardCodes);
    return {
      code: identity.code,
      ticker: identity.ticker,
      name: identity.name,
      kind,
      exchange: identity.exchange,
      source_asset_type: identity.assetType,
      currency: identity.currency,
      capabilities: capabilities(kind),
      source_updated_at: identity.sourceUpdatedAt,
    };
  });
  await db.query(
    `WITH incoming AS (
       SELECT * FROM jsonb_to_recordset($1::jsonb) AS item(
         code text, ticker text, name text, kind text, exchange text,
         source_asset_type text, currency text, capabilities jsonb, source_updated_at timestamptz
       )
     )
     INSERT INTO market_instrument_alias (instrument_id, alias)
     SELECT existing.id, existing.name
       FROM incoming JOIN market_instrument existing ON existing.code = incoming.code
      WHERE existing.name <> incoming.name
     ON CONFLICT (instrument_id, alias) DO NOTHING`,
    [JSON.stringify(rows)],
  );
  await db.query(
    `WITH incoming AS (
       SELECT * FROM jsonb_to_recordset($1::jsonb) AS item(
         code text, ticker text, name text, kind text, exchange text,
         source_asset_type text, currency text, capabilities jsonb, source_updated_at timestamptz
       )
     )
     INSERT INTO market_instrument
       (code, ticker, name, kind, exchange, source_asset_type, currency,
        lifecycle_status, capabilities, source_updated_at, updated_at)
     SELECT code, ticker, name, kind, exchange, source_asset_type, currency,
            'active', capabilities, source_updated_at, now()
       FROM incoming
     ON CONFLICT (code) DO UPDATE SET
       ticker = EXCLUDED.ticker,
       name = EXCLUDED.name,
       kind = EXCLUDED.kind,
       exchange = EXCLUDED.exchange,
       source_asset_type = EXCLUDED.source_asset_type,
       currency = EXCLUDED.currency,
       lifecycle_status = 'active',
       capabilities = EXCLUDED.capabilities,
       source_updated_at = EXCLUDED.source_updated_at,
       updated_at = now()`,
    [JSON.stringify(rows)],
  );
  return rows.length;
}

async function upsertBoardCatalog(
  db: Db,
  boards: Array<{ code: string; name: string; boardType: BoardType; sourceUpdatedAt: string }>,
): Promise<void> {
  if (!boards.length) return;
  const identities: TickerIdentity[] = boards.map((board) => ({
    code: board.code,
    ticker: board.code.split(".")[0]!,
    name: board.name,
    exchange: null,
    assetType: "a-share-index",
    currency: "CNY",
    sourceUpdatedAt: board.sourceUpdatedAt,
  }));
  const boardCodes = new Set(boards.map((board) => board.code));
  await upsertTickerIdentities(db, identities, boardCodes);
  await db.query(
    `WITH incoming AS (
       SELECT * FROM jsonb_to_recordset($1::jsonb) AS item(
         code text, board_type text, source_updated_at timestamptz
       )
     )
     INSERT INTO market_board (instrument_id, board_type, source_updated_at, active, updated_at)
     SELECT instrument.id, incoming.board_type, incoming.source_updated_at, true, now()
       FROM incoming JOIN market_instrument instrument ON instrument.code = incoming.code
     ON CONFLICT (instrument_id) DO UPDATE SET
       board_type = EXCLUDED.board_type,
       source_updated_at = EXCLUDED.source_updated_at,
       active = true,
       updated_at = now()`,
    [JSON.stringify(boards.map((board) => ({
      code: board.code,
      board_type: board.boardType,
      source_updated_at: board.sourceUpdatedAt,
    })))],
  );
}

export interface CatalogStageTiming {
  /** 阶段耗时（毫秒，单调递增的墙钟差）。 */
  ms: number;
  /** 该阶段内实际发出的扶摇请求数（交易所日历为其它供应商，不计入）。 */
  hithinkCalls: number;
  /** 该阶段内触发的退避重试次数。 */
  backoffs: number;
}
export interface CatalogSyncSummary {
  tickerCount: number;
  boardCount: number;
  tradingDayCount: number;
  /** 交易所月度日历成功覆盖的月份数。 */
  calendarMonthCount: number;
  /** 交易所日历缺数（当年/已过月份未取到）；次年未发布不算缺口。 */
  calendarGaps: Array<{ code: string; reason: string }>;
  fetchRunIds: string[];
  /** 按阶段的可核耗时与调用计数：供应商请求与数据库事务分开记。 */
  timing: {
    boards: CatalogStageTiming;
    tickers: CatalogStageTiming;
    tradingDays: CatalogStageTiming;
    calendar: CatalogStageTiming;
    write: CatalogStageTiming;
  };
  /** 整个目录同步的扶摇调用与退避总数（= 各阶段之和，便于对账）。 */
  hithinkCalls: number;
  backoffs: number;
}

/** 同步窗口：上月至下季（共 5 个月），保证当天与近期节假日在调度门禁可见。 */
function calendarMonthWindow(now: Date): string[] {
  const current = shanghaiYearMonth(now);
  return [-1, 0, 1, 2, 3].map((delta) => shiftMonth(current, delta));
}

async function fetchExchangeCalendar(
  months: readonly string[],
  deps: { exchangeCalendar?: (month: string) => Promise<ExchangeCalendarDay[] | null>; now?: () => Date },
): Promise<{ fetched: Array<{ month: string; days: ExchangeCalendarDay[] }>; gaps: Array<{ code: string; reason: string }> }> {
  const currentYear = shanghaiYearMonth(deps.now?.() ?? new Date()).slice(0, 4);
  const fetched: Array<{ month: string; days: ExchangeCalendarDay[] }> = [];
  const gaps: Array<{ code: string; reason: string }> = [];
  for (const month of months) {
    try {
      const days = deps.exchangeCalendar
        ? await deps.exchangeCalendar(month)
        : await fetchSzseCalendarMonth(month);
      if (days) {
        fetched.push({ month, days });
      } else if (month.slice(0, 4) <= currentYear) {
        gaps.push({ code: `szse_calendar.${month}`, reason: "当年或已过月份的交易所日历未返回数据" });
      }
      // 次年日历未发布属预期降级：门禁对未覆盖日期按工作日推测。
    } catch (error) {
      gaps.push({ code: `szse_calendar.${month}`, reason: (error as Error).message });
    }
  }
  return { fetched, gaps };
}

export async function syncMarketCatalog(
  db: TransactionDb,
  deps: HithinkDeps & { jobRunId?: string; exchangeCalendar?: (month: string) => Promise<ExchangeCalendarDay[] | null>; now?: () => Date } = {},
): Promise<CatalogSyncSummary> {
  // 阶段耗时与调用计数只用于本运行的审计：不记录请求正文、凭据或响应内容。
  const metrics = { calls: 0, backoffs: 0 };
  deps = { ...deps, db: deps.db ?? db, metrics };
  const stages = {} as CatalogSyncSummary["timing"];
  const stage = async <T>(name: keyof CatalogSyncSummary["timing"], run: () => Promise<T>): Promise<T> => {
    const startedAt = Date.now();
    const callBase = metrics.calls;
    const backoffBase = metrics.backoffs;
    try {
      return await run();
    } finally {
      stages[name] = {
        ms: Date.now() - startedAt,
        hithinkCalls: metrics.calls - callBase,
        backoffs: metrics.backoffs - backoffBase,
      };
    }
  };
  const boards = [] as Awaited<ReturnType<typeof fetchBoardCatalog>>;
  await stage("boards", async () => {
    for (const boardType of BOARD_TYPES) boards.push(...await fetchBoardCatalog(boardType, deps));
    return boards;
  });
  const boardCodes = new Set(boards.map((board) => board.code));
  const tickers = await stage("tickers", () => fetchAllTickers({ assetTypes: [...TICKER_ASSET_TYPES] }, deps));
  const tradingDays = await stage("tradingDays", () => fetchTradingDays(deps));
  const calendar = await stage("calendar", () => fetchExchangeCalendar(calendarMonthWindow(deps.now?.() ?? new Date()), deps));
  return inServiceTransaction(db, async (client) => {
    const writeStartedAt = Date.now();
    await upsertBoardCatalog(client, boards);
    await upsertTickerIdentities(client, tickers, boardCodes);
    const activeCodes = [...new Set([...tickers.map((ticker) => ticker.code), ...boardCodes])];
    await client.query(
      `UPDATE market_instrument SET lifecycle_status = 'inactive', updated_at = now()
        WHERE source_asset_type IN ('a-share','a-share-index','fund-etf','fund-lof','fund-otc','fund-reits')
          AND NOT (code = ANY($1::text[]))`,
      [activeCodes],
    );
    await client.query(
      `WITH incoming AS (
         SELECT * FROM jsonb_to_recordset($1::jsonb) AS item(trade_date date, source text)
       )
       INSERT INTO market_trading_day (trade_date, is_open, source, fetched_at)
       SELECT trade_date, true, source, now() FROM incoming
       ON CONFLICT (trade_date) DO UPDATE SET is_open = true, source = EXCLUDED.source, fetched_at = now()`,
      [JSON.stringify(tradingDays.map((day) => ({ trade_date: day.date, source: "hithink" })))],
    );
    // 交易所月度日历含休市日，覆盖调度门禁所需的开休标志；先写开市行再整月覆盖。
    const calendarRows = calendar.fetched.flatMap(({ month, days }) =>
      days.map((day) => ({ trade_date: day.date, is_open: day.isOpen, source: `szse:${month}` })));
    if (calendarRows.length) {
      await client.query(
        `WITH incoming AS (
           SELECT * FROM jsonb_to_recordset($1::jsonb) AS item(trade_date date, is_open boolean, source text)
         )
         INSERT INTO market_trading_day (trade_date, is_open, source, fetched_at)
         SELECT trade_date, is_open, source, now() FROM incoming
         ON CONFLICT (trade_date) DO UPDATE SET is_open = EXCLUDED.is_open, source = EXCLUDED.source, fetched_at = now()`,
        [JSON.stringify(calendarRows)],
      );
    }
    const fetchRunId = await insertFetchRun(client, {
      jobRunId: deps.jobRunId,
      channel: "hithink",
      scope: { pipeline: "market_catalog_sync", boards: boards.length, tickers: tickers.length },
      rowsWritten: boards.length + tickers.length + tradingDays.length,
    });
    let calendarFetchRunId: string | null = null;
    if (calendar.fetched.length) {
      calendarFetchRunId = await insertFetchRun(client, {
        jobRunId: deps.jobRunId,
        channel: "szse",
        scope: { pipeline: "market_catalog_sync", months: calendar.fetched.map((item) => item.month) },
        rowsWritten: calendarRows.length,
        gaps: calendar.gaps,
      });
    }
    const committed = {
      tickerCount: tickers.length,
      boardCount: boards.length,
      tradingDayCount: tradingDays.length,
      calendarMonthCount: calendar.fetched.length,
      calendarGaps: calendar.gaps,
      fetchRunIds: calendarFetchRunId ? [fetchRunId, calendarFetchRunId] : [fetchRunId],
    };
    // 写事务耗时在事务体内先记下，提交后随返回值一起出去（提交/回滚本身不计入请求耗时）。
    stages.write = { ms: Date.now() - writeStartedAt, hithinkCalls: 0, backoffs: 0 };
    return {
      ...committed,
      timing: stages,
      hithinkCalls: metrics.calls,
      backoffs: metrics.backoffs,
    };
  });
}

export async function resolveRemoteTicker(
  query: string,
  deps: HithinkDeps = {},
): Promise<TickerIdentity[]> {
  return searchRemoteTickers({ q: query, limit: 20 }, deps);
}

export interface BoardMembershipSyncResult {
  boardCode: string;
  memberCount: number;
  opened: number;
  closed: number;
  fetchRunId: string;
}

export async function syncBoardMembership(
  db: TransactionDb,
  boardCode: string,
  effectiveDate: string,
  deps: HithinkDeps & { jobRunId?: string; members?: BoardConstituent[] } = {},
): Promise<BoardMembershipSyncResult> {
  deps = { ...deps, db: deps.db ?? db };
  const members = deps.members ?? await fetchBoardConstituents(boardCode, deps);
  return inServiceTransaction(db, async (client) => {
    const board = await client.query<{ id: string }>(
      `SELECT instrument.id::text
       FROM market_instrument instrument JOIN market_board board ON board.instrument_id = instrument.id
        WHERE instrument.code = $1 AND board.active = true
          AND board.source = 'hithink' AND board.board_type IN ('industry','special') FOR UPDATE`,
      [boardCode],
    );
    if (!board.rows[0]) throw new Error(`未知或未激活板块：${boardCode}`);
    await upsertTickerIdentities(
      client,
      members.map((member) => ({
        code: member.code,
        ticker: member.ticker,
        name: member.name,
        exchange: member.code.endsWith(".SH") ? "SH" : member.code.endsWith(".SZ") ? "SZ" : "BJ",
        assetType: "a-share",
        currency: "CNY",
        sourceUpdatedAt: member.sourceUpdatedAt,
      })),
    );
    const fetchRunId = await insertFetchRun(client, {
      jobRunId: deps.jobRunId,
      channel: "hithink",
      scope: { pipeline: "board_membership_sync", board_code: boardCode, effective_date: effectiveDate },
      rowsWritten: members.length,
    });
    const memberCodes = members.map((member) => member.code);
    const removedSameDay = await client.query(
      `DELETE FROM market_board_membership membership
        USING market_instrument member
        WHERE membership.board_instrument_id = $1
          AND membership.member_instrument_id = member.id
          AND membership.effective_to IS NULL
          AND membership.effective_from = $2
          AND NOT (member.code = ANY($3::text[]))`,
      [board.rows[0].id, effectiveDate, memberCodes],
    );
    const closed = await client.query(
      `UPDATE market_board_membership membership
          SET effective_to = $2, closed_fetch_run_id = $4
         FROM market_instrument member
        WHERE membership.board_instrument_id = $1
          AND membership.member_instrument_id = member.id
          AND membership.effective_to IS NULL
          AND membership.effective_from < $2
          AND NOT (member.code = ANY($3::text[]))`,
      [board.rows[0].id, effectiveDate, memberCodes, fetchRunId],
    );
    const opened = await client.query(
      `INSERT INTO market_board_membership
         (board_instrument_id, member_instrument_id, effective_from, opened_fetch_run_id)
       SELECT $1, member.id, $2, $4
         FROM market_instrument member
        WHERE member.code = ANY($3::text[])
          AND NOT EXISTS (
            SELECT 1 FROM market_board_membership current
             WHERE current.board_instrument_id = $1
               AND current.member_instrument_id = member.id
               AND current.effective_to IS NULL
          )`,
      [board.rows[0].id, effectiveDate, memberCodes, fetchRunId],
    );
    return {
      boardCode,
      memberCount: members.length,
      opened: opened.rowCount ?? 0,
      closed: (closed.rowCount ?? 0) + (removedSameDay.rowCount ?? 0),
      fetchRunId,
    };
  });
}

export async function syncAllBoardMemberships(
  db: TransactionDb,
  effectiveDate: string,
  deps: HithinkDeps & { jobRunId?: string } = {},
): Promise<{ completed: BoardMembershipSyncResult[]; gaps: Array<{ code: string; reason: string }> }> {
  deps = { ...deps, db: deps.db ?? db };
  const boards = await db.query<{ code: string }>(
    `SELECT instrument.code FROM market_board board
      JOIN market_instrument instrument ON instrument.id = board.instrument_id
     WHERE board.active = true AND board.source = 'hithink' AND board.board_type = 'industry'
     ORDER BY instrument.code`,
  );
  const completed: BoardMembershipSyncResult[] = [];
  const gaps: Array<{ code: string; reason: string }> = [];
  for (const board of boards.rows) {
    try {
      completed.push(await syncBoardMembership(db, board.code, effectiveDate, deps));
    } catch (error) {
      gaps.push({ code: board.code, reason: (error as Error).message });
    }
  }
  return { completed, gaps };
}
