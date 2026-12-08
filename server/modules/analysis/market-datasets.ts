// 盘中真实取数：把扶摇快照/30m 接成 DataAcquirer 的数据集取数器。
// 只做取数与标准化，不写 market_bar(day)、不触发日线指标；限流由现有 hithinkGet 内的供应商配额负责。
// 板块快照与涨跌停池暂未接入：显式报缺，不用日线/昨收伪造盘中口径。
import type pg from "pg";
import { fetchSnapshot, type SnapshotQuote } from "../../datasource/hithink.js";
import type { HithinkDeps } from "../../datasource/hithink.js";
import { fetchSina30m } from "../../datasource/akshare.js";
import { fetchLimitPoolPage } from "../../datasource/hithink-special.js";
import { MARKET_FACT_INDICES } from "../workbench/market-indices.js";
import type { DatasetFetchResult, DatasetFetcher } from "./data-acquirer.js";

/** 事实门槛用的八只宽基：五核心 + 三观察，与大盘既有口径同一份清单。 */
export const CORE_INDEX_CODES = MARKET_FACT_INDICES.map((item) => item.code);

/**
 * 只读标的目录：指数按八只宽基名单取（不按后缀猜）；
 * 个股只取 kind='stock' 且在用状态，避免把指数/ETF/基金计进广度与成交总额。
 */
async function activeIndexCodes(db: pg.Pool): Promise<string[]> {
  const { rows } = await db.query<{ code: string }>(
    `SELECT i.code FROM market_instrument i
      WHERE i.code = ANY($1::text[]) AND i.kind = 'index' AND i.lifecycle_status = 'active'
      ORDER BY array_position($1::text[], i.code)`,
    [CORE_INDEX_CODES],
  );
  return rows.map((row) => row.code);
}

/** 板块目录：行业与概念等 .TI 指数，实时快照与指数同一端点。 */
async function activeBoardCodes(
  db: pg.Pool,
): Promise<Array<{ code: string; name: string; board_type: string | null }>> {
  const { rows } = await db.query<{ code: string; name: string; board_type: string | null }>(
    `SELECT i.code, i.name, b.board_type FROM market_instrument i
       LEFT JOIN market_board b ON b.instrument_id = i.id AND b.active
      WHERE i.kind = 'board' AND i.lifecycle_status = 'active' AND i.code LIKE '%.TI'
      ORDER BY i.code`,
  );
  return rows;
}

async function activeStockCodes(db: pg.Pool): Promise<string[]> {
  const { rows } = await db.query<{ code: string }>(
    `SELECT i.code FROM market_instrument i
      WHERE i.kind = 'stock' AND i.lifecycle_status = 'active'
        AND i.exchange IN ('SH', 'SZ', 'BJ')
      ORDER BY i.code`,
  );
  return rows.map((row) => row.code);
}

function quotePayload(quotes: SnapshotQuote[]): unknown {
  return quotes.map((quote) => ({
    code: quote.code,
    open: quote.open, high: quote.high, low: quote.low, close: quote.close,
    prev_close: quote.prevClose ?? null,
    // 相对前收涨跌幅由服务端算，handler 不再自己拿 close/prev 反推
    ret_1d: quote.prevClose && quote.prevClose > 0
      ? Math.round((quote.close / quote.prevClose - 1) * 10000) / 100 : null,
    volume: quote.volume ?? null, turnover: quote.turnover ?? null,
    // 供应商没给时点时不写 as_of：让门禁按“未知”拒绝，而不是拿抓取时间冒充行情时点
    as_of: quote.timestampKnown === false ? null : new Date(quote.timestampMs).toISOString(),
  }));
}

export interface MarketDatasetFetchers {
  core_indices_quote: DatasetFetcher;
  core_indices_30m: DatasetFetcher;
  all_stocks_quote: DatasetFetcher;
  all_boards_quote: DatasetFetcher;
}

/**
 * 真实取数器：指数快照、指数 30m、全市场个股快照。
 * 每个数据集独立成器，缺哪一个只影响哪一个，不互相降级。
 */

export function createMarketDatasetFetchers(db: pg.Pool, deps: HithinkDeps = {}): MarketDatasetFetchers {
  // 只走真实供应商适配器（配额与限流在 hithinkGet 内统一生效）；不提供行情替身分支。
  // 这里只把连接带上，供配额与审计使用。
  const hithink = (): HithinkDeps => ({ ...deps, db: deps.db ?? (db as unknown as HithinkDeps["db"]) });
  return {
    async core_indices_quote(_request): Promise<DatasetFetchResult> {
      const codes = await activeIndexCodes(db);
      if (codes.length === 0) throw new Error("指数目录为空，无法取盘中快照");
      const quotes = await fetchSnapshot(codes, hithink(), "index");
      return {
        payload: quotePayload(quotes), rowCount: quotes.length,
        coverage: { indices: quotes.length, codes },
        sourceChannel: "hithink", algoVersion: "market_datasets@v1",
      };
    },

    async core_indices_30m(request): Promise<DatasetFetchResult> {
      const codes = await activeIndexCodes(db);
      if (codes.length === 0) throw new Error("指数目录为空，无法取 30m");
      const bars: unknown[] = [];
      // 新浪会把正在走的区间一并返回、并标成它的结束时刻：结束时刻晚于本次取数时点的是未完成 K 线
      const cutoff = request.asOf.getTime();
      for (const code of codes) {
        // 供应商既有的新浪 30m；只保留当日且已完成，午休按可核的 11:30 收口
        const rows = (await fetchSina30m({ code, freq: "30m", start: request.tradeDate, end: request.tradeDate }))
          .filter((bar) => bar.date === request.tradeDate)
          .filter((bar) => Date.parse(bar.time ?? "") <= cutoff);
        for (const bar of rows) {
          bars.push({
            // 已完成 30m 用其真实区间结束时刻（bar.time），不用日期冒充
            code, time: bar.time ?? bar.date, open: bar.open, high: bar.high, low: bar.low,
            close: bar.close, volume: bar.volume ?? null, turnover: bar.turnover ?? null,
          });
        }
      }
      return {
        payload: bars, rowCount: bars.length,
        coverage: { indices: codes.length, bars: bars.length, freq: "30m" },
        sourceChannel: "hithink", algoVersion: "market_datasets@v1",
      };
    },

    async all_boards_quote(_request): Promise<DatasetFetchResult> {
      const boards = await activeBoardCodes(db);
      if (boards.length === 0) throw new Error("板块目录为空，无法取盘中板块快照");
      const codes = boards.map((board) => board.code);
      const quotes: SnapshotQuote[] = [];
      // 与个股一致按供应商上限分批；限流由 hithinkGet 统一负责
      for (let index = 0; index < codes.length; index += 200) {
        quotes.push(...(await fetchSnapshot(codes.slice(index, index + 200), hithink(), "index")));
      }
      const names = new Map(boards.map((board) => [board.code, board.name]));
      const types = new Map(boards.map((board) => [board.code, board.board_type]));
      return {
        payload: quotes.map((quote) => ({
          code: quote.code, name: names.get(quote.code) ?? quote.code,
          board_type: types.get(quote.code) ?? null,
          open: quote.open, high: quote.high, low: quote.low, close: quote.close,
          prev_close: quote.prevClose ?? null,
          volume: quote.volume ?? null, turnover: quote.turnover ?? null,
          ret_1d: quote.prevClose && quote.prevClose > 0
            ? Math.round((quote.close / quote.prevClose - 1) * 10000) / 100 : null,
          // 供应商没给时点时不写 as_of：让门禁按“未知”拒绝，而不是拿抓取时间冒充行情时点
    as_of: quote.timestampKnown === false ? null : new Date(quote.timestampMs).toISOString(),
        })),
        rowCount: quotes.length,
        coverage: { requested: codes.length, received: quotes.length },
        sourceChannel: "hithink", algoVersion: "market_datasets@v1",
      };
    },

    async all_stocks_quote(_request): Promise<DatasetFetchResult> {
      const codes = await activeStockCodes(db);
      if (codes.length === 0) throw new Error("A 股目录为空，无法取全市场快照");
      const quotes = await fetchSnapshot(codes, hithink(), "stock");
      return {
        payload: quotePayload(quotes), rowCount: quotes.length,
        coverage: { requested: codes.length, received: quotes.length },
        sourceChannel: "hithink", algoVersion: "market_datasets@v1",
      };
    },
  };
}

/** 涨跌停池：复用只读分页读取，不调会写 market_limit_event 的同步入口。 */
export async function fetchLimitPoolsIntraday(
  tradeDate: string,
  deps: HithinkDeps = {},
): Promise<DatasetFetchResult> {
  const items: unknown[] = [];
  let total = 0;
  for (const dataset of ["up", "down", "break"] as const) {
    const first = await fetchLimitPoolPage(dataset, { tradeDate, page: 1, size: 200 }, deps);
    total += first.total;
    items.push(...first.items.map((item) => ({ dataset, ...item as Record<string, unknown> })));
    for (let page = 2; page <= first.pages; page += 1) {
      const next = await fetchLimitPoolPage(dataset, { tradeDate, page, size: 200 }, deps);
      items.push(...next.items.map((item) => ({ dataset, ...item as Record<string, unknown> })));
    }
  }
  return {
    payload: items, rowCount: items.length,
    coverage: { total, fetched: items.length }, sourceChannel: "hithink",
    algoVersion: "market_datasets@v1",
  };
}

/** 目前没有盘中数据集需要长期标为不可用；保留导出以便后续新增源时显式报缺。 */
export const UNSUPPORTED_INTRADAY_DATASETS: readonly string[] = [];
