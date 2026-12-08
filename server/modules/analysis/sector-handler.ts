// 板块域 Handler：统一流水线里只做「取数 → 冻结 → 按冻结分支执行 → 落结果」。
// 盘中/当日重跑都固定 side_effect_policy='none'：只产候选，不自动入池、不改池状态。
// 盘后定时自动入池与每日额度仍由原任务链路负责，本 Handler 不重复实现。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import type { TransactionDb } from "../../db/transaction.js";
import { loadFrozenBranch, readRunSnapshot } from "../../scheduler/frozen-identity.js";
import {
  buildSectorCoverage, mapWithLimit, resolveSectorExecutor, sectorBranchParallelism, type SectorExecutor, type SectorRunInput,
} from "../workbench/sector-analysis.js";
import { buildSectorSummary } from "../workbench/sector-summary.js";
import { ensureSectorTerminalSelf, probeSectorTerminalCoverage } from "./sector-terminal.js";
import { sectorConclusionEligibility, writeFormalSectorPool } from "./sector-formal.js";
import type { ServiceDeps } from "../../datasource/service.js";
import { buildSectorMembers } from "../workbench/sector-radar.js";
import { listSubmissions, readSectorStagedSelection } from "../workbench/submission-service.js";
import { DataAcquirer } from "./data-acquirer.js";
import { createMarketDatasetFetchers } from "./market-datasets.js";
import { resolveDataAsOf, validateEveryStamp } from "./data-asof.js";
import { readSnapshotForRun } from "./snapshot-service.js";
import type { SectorCell, SectorCoverage } from "../workbench/sector-analysis.js";
import type { SectorSummary } from "../workbench/sector-summary.js";
import type {
  AcquiredData, AnalysisTaskHandler, FrozenSnapshot, PipelineRunContext, ProcessedData,
  PromptAssembly, SnapshotPartInput,
} from "./types.js";

function partOf<T>(snapshot: FrozenSnapshot, partKey: string, fallback: T): T {
  const part = snapshot.parts.find((item) => item.partKey === partKey);
  return (part?.payload as T | undefined) ?? fallback;
}

interface BoardQuote {
  code: string;
  name: string;
  board_type: string | null;
  close: number;
  prev_close: number | null;
  turnover: number | null;
  ret_1d: number | null;
  as_of: string;
}

export interface IntradaySectorFacts {
  coverage: SectorCoverage;
  summary: SectorSummary;
  gaps: string[];
}

/**
 * 盘中板块事实：只用同一次快照里的实时报价与同一时点沪深300，
 * 不进收盘日线。成分与历史成交额均值拿不到就明确降档，不补造。
 */
export function intradaySectorFacts(
  quotes: BoardQuote[],
  benchmarkRet: number | null,
  date: string,
  asOf: string,
  context: {
    /** 同一快照窗口的个股报价，按代码索引。 */
    stockQuotes?: Map<string, { close: number; prev_close: number | null; ret_1d: number | null }>;
    /** 点时有效成分：板块代码 → 成员代码。 */
    membership?: Record<string, string[]>;
  } = {},
): IntradaySectorFacts & { membersByBoard: Record<string, string[]> } {
  const stockQuotes = context.stockQuotes ?? new Map();
  const membership = context.membership ?? {};
  const usable = quotes.filter((quote) => (quote.board_type === "industry" || quote.board_type === "concept"));
  const membersByBoard: Record<string, string[]> = {};
  const rows = usable.map((quote, position) => {
    const members = membership[quote.code] ?? [];
    membersByBoard[quote.code] = members;
    const priced = members.filter((code) => stockQuotes.has(code));
    const comparable = priced.filter((code) => {
      const stock = stockQuotes.get(code)!;
      return stock.prev_close !== null && stock.prev_close > 0;
    });
    const advancers = comparable.filter((code) => (stockQuotes.get(code)!.ret_1d ?? 0) > 0).length;
    const hasBoardPrice = quote.prev_close !== null && quote.prev_close > 0;
    // 成分覆盖够且板块自身有前收才算可评估；否则降档，不按“请求成功”假设齐备
    const ratio = members.length > 0 ? comparable.length / members.length : 0;
    const status = hasBoardPrice && ratio >= 0.95 ? "evaluable" : (comparable.length > 0 ? "partial" : "unevaluable");
    return {
      board_code: quote.code, board_name: quote.name,
      board_type: quote.board_type as "industry" | "concept",
      coverage: status as "evaluable" | "partial" | "unevaluable",
      members: members.length, with_bar: priced.length, price_ratio: Math.round(ratio * 10000) / 10000,
      ret_1d: quote.ret_1d,
      ret_5d: null as number | null, ret_20d: null as number | null,
      rel_1d: quote.ret_1d !== null && benchmarkRet !== null
        ? Math.round((quote.ret_1d - benchmarkRet) * 100) / 100 : null,
      rel_5d: null as number | null, rel_20d: null as number | null,
      advancers, comparable: comparable.length,
      advance_ratio: comparable.length > 0 ? Math.round((advancers / comparable.length) * 10000) / 10000 : null,
      turnover_ratio: null as number | null,
      board_bar: false,
      gaps: ["盘中口径：无成分明细与历史成交额均值"],
      // 证据短号必须用工具链下发的形状（^[A-Z]\d+$），完整引用由服务解析
      evidence_no: `S${position + 1}`,
    };
  });
  const count = (type: "industry" | "concept", status: string): number =>
    rows.filter((row) => row.board_type === type && row.coverage === status).length;
  const cells: SectorCell[] = rows.map((row) => ({
    board_code: row.board_code, board_name: row.board_name, board_type: row.board_type,
    members: row.members, with_bar: row.with_bar, price_ratio: row.price_ratio,
    status: row.coverage,
    gaps: row.gaps,
  }));
  const gaps = rows.length === 0 ? ["板块实时快照为空：本次没有可评估板块"] : [];
  return {
    coverage: {
      date, prev_open: null, cells,
      summary: {
        total: cells.length,
        evaluable: count("industry", "evaluable") + count("concept", "evaluable"),
        partial: count("industry", "partial") + count("concept", "partial"),
        unevaluable: count("industry", "unevaluable") + count("concept", "unevaluable"),
      },
      gaps, excluded: ["资金流：首期不取数、不展示，也不作为筛选或入池条件"],
    },
    summary: {
      date, prev_open: null, version: `intraday:${asOf}`,
      rows,
      coverage_counts: {
        industry: {
          evaluable: count("industry", "evaluable"),
          partial: count("industry", "partial"),
          unevaluable: count("industry", "unevaluable"),
        },
        concept: {
          evaluable: count("concept", "evaluable"),
          partial: count("concept", "partial"),
          unevaluable: count("concept", "unevaluable"),
        },
      },
      benchmark: benchmarkRet === null ? null : { code: "000300.SH", ret_1d: benchmarkRet, ret_5d: null, ret_20d: null },
      gaps: ["盘中板块摘要按实时快照计算：成分明细与历史成交额均值本次不可用"],
    },
    gaps,
    membersByBoard,
  };
}

export interface SectorHandlerDeps {
  /** 单测用的执行器注入；不传时按运行环境解析真实执行器。 */
  executor?: SectorExecutor;
  /** 盘后终态自补的上游注入：隔离测试只替换最外层供应商，编排与落库仍是生产代码。 */
  terminalDeps?: ServiceDeps;
}


/** 冻结前准备展开工具所需的有界分段：只覆盖可评估板块的冻结成分，缺项就留空不冒充。 */
async function buildToolParts(
  db: pg.Pool,
  options: { date: string; cutoff: string; members: Record<string, string[]>; barsDays: number; beforeDate?: boolean },
): Promise<SnapshotPartInput[]> {
  const codes = [...new Set(Object.values(options.members).flat())].sort();
  if (codes.length === 0) return [];
  const bars = await db.query<{
    code: string; name: string | null; bar_date: string; close: string | null;
    base_close: string | null; turnover: string | null;
  }>(
    `SELECT i.code, i.name, b.bar_date::text,
            b.close::text, b.prev_close::text AS base_close, b.turnover::text
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = ANY($1::text[]) AND b.freq = 'day'
        AND b.bar_date ${options.beforeDate ? "<" : "<="} $2::date
        AND b.fetched_at <= $3::timestamptz
      ORDER BY i.code, b.bar_date DESC`,
    [codes, options.date, options.cutoff],
  );
  const byCode = new Map<string, Array<Record<string, unknown>>>();
  for (const row of bars.rows) {
    const list = byCode.get(row.code) ?? [];
    if (list.length >= options.barsDays) continue;
    list.push({
      code: row.code, name: row.name, bar_date: row.bar_date,
      close: row.close === null ? null : Number(row.close),
      base_close: row.base_close === null ? null : Number(row.base_close),
      turnover: row.turnover === null ? null : Number(row.turnover),
    });
    byCode.set(row.code, list);
  }
  const flatBars = [...byCode.values()].flat();

  const valuation = await db.query<{ code: string; as_of_date: string; pe_ttm: string | null; pb: string | null }>(
    `SELECT i.code, v.as_of_date::text, v.pe_ttm::text, v.pb::text
       FROM valuation_snapshot v JOIN market_instrument i ON i.id = v.instrument_id
      WHERE i.code = ANY($1::text[]) AND v.as_of_date <= $2::date
        AND v.created_at <= $3::timestamptz
      ORDER BY i.code, v.as_of_date DESC, v.created_at DESC, v.id DESC`, [codes, options.date, options.cutoff]);
  const fundamentals = await db.query<{ code: string; report_period: string; revenue: string | null; net_profit: string | null }>(
    `SELECT i.code, f.report_period::text, f.revenue::text, f.net_profit::text
       FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
      WHERE i.code = ANY($1::text[]) AND f.report_period <= $2::date
        AND f.created_at <= $3::timestamptz
      ORDER BY i.code, f.report_period DESC, f.created_at DESC, f.id DESC`, [codes, options.date, options.cutoff]);
  const latestValuation = new Map<string, Record<string, unknown>>();
  for (const row of valuation.rows) if (!latestValuation.has(row.code)) latestValuation.set(row.code, row);
  const latestFundamental = new Map<string, Record<string, unknown>>();
  for (const row of fundamentals.rows) if (!latestFundamental.has(row.code)) latestFundamental.set(row.code, row);
  const fundamentalsRows = codes.map((code) => ({
    code,
    valuation: latestValuation.get(code) ?? null,
    fundamentals: latestFundamental.get(code) ? [latestFundamental.get(code)] : [],
    dividends: [],
  }));

  return [
    ...(flatBars.length > 0
      ? [{ partKey: "tool_bars", dataSource: "stored_db" as const, asOf: options.cutoff,
          rowCount: flatBars.length, algoVersion: "sector_handler@v1", payload: flatBars }]
      : []),
    ...(fundamentalsRows.length > 0
      ? [{ partKey: "tool_fundamentals", dataSource: "stored_db" as const, asOf: options.cutoff,
          rowCount: fundamentalsRows.length, algoVersion: "sector_handler@v1", payload: fundamentalsRows }]
      : []),
  ];
}

export function createSectorAnalysisHandler(
  pool: pg.Pool,
  deps: SectorHandlerDeps = {},
): AnalysisTaskHandler {
  return {
    domain: "sector",
    // 盘中走同一次快照的板块实时报价 + 同一时点沪深300；盘后仍用收盘日线口径
    supportsPhase: () => true,


    async acquire(ctx: PipelineRunContext): Promise<AcquiredData> {
      if (ctx.sessionPhase === "intraday") {
        const now = ctx.now();
        // 取数时点用本次可核业务时点（午休 11:30 / 排队跨过 11:30 也是 11:30），不用执行时钟冒充行情时点
        const asOf = ctx.analysisAt;
        const fetchers = createMarketDatasetFetchers(pool);
        const acquirer = new DataAcquirer(pool, { fetchers: { ...fetchers }, pool, now: ctx.now });
        const acquired = await acquirer.acquire(
          { required: ["all_boards_quote", "core_indices_quote"], optional: ["all_stocks_quote"] },
          // 强刷必须真进采集层；没勾选就走共享短缓存
          { tradeDate: ctx.tradeDate, asOf, expiresAt: ctx.cacheExpiresAt ?? new Date(asOf.getTime() + 4 * 60_000),
            phase: "intraday", forceRefresh: ctx.forceRefresh === true },
        );
        const payloadOf = <T,>(key: string, fallback: T): T =>
          (acquired.parts.find((part) => part.partKey === key)?.payload as T | undefined) ?? fallback;
        const boards = payloadOf<BoardQuote[]>("all_boards_quote", []);
        const indices = payloadOf<Array<{ code: string; ret_1d: number | null }>>("core_indices_quote", []);
        const stockRows = payloadOf<Array<{ code: string; close: number; prev_close: number | null; ret_1d: number | null }>>("all_stocks_quote", []);
        const benchmark = indices.find((item) => item.code === "000300.SH")?.ret_1d ?? null;
        // 点时有效成分：成员只取目标日生效的归属，价格一律用同一盘中窗口的个股报价
        const membership: Record<string, string[]> = {};
        // 概念成分走不可变快照：按 available_at 与有效日取「当时可得」的那一版，不用实时表反推
        const conceptBoards = boards.filter((board) => board.board_type === "concept").map((board) => board.code);
        if (conceptBoards.length > 0) {
          const { rows } = await pool.query<{ board_code: string; member_code: string }>(
            `WITH latest AS (
               SELECT DISTINCT ON (s.concept_id) s.id, s.concept_id
                 FROM market_concept_snapshot s
                WHERE s.available_at <= $3::timestamptz
                  AND (s.effective_date IS NULL OR s.effective_date <= $1::date)
                ORDER BY s.concept_id, s.effective_date DESC NULLS LAST, s.available_at DESC, s.id DESC
             )
             SELECT mi_board.code AS board_code, mi.code AS member_code
               FROM latest l
               JOIN market_concept_snapshot_member m ON m.snapshot_id = l.id
               JOIN market_concept c ON c.id = l.concept_id
               JOIN market_instrument mi_board ON mi_board.id = c.instrument_id
               JOIN market_instrument mi ON mi.id = m.member_instrument_id
              WHERE mi_board.code = ANY($2::text[])
                AND mi.lifecycle_status = 'active'
              ORDER BY mi_board.code, mi.code`,
            [ctx.tradeDate, conceptBoards, now.toISOString()],
          );
          for (const row of rows) (membership[row.board_code] ??= []).push(row.member_code);
        }
        // 行业用当前归属表；概念已在上面按不可变快照取，避免两个来源混用
        const industryBoards = boards.filter((board) => board.board_type === "industry").map((board) => board.code);
        if (industryBoards.length > 0) {
          const { rows } = await pool.query<{ board_code: string; member_code: string }>(
            `SELECT bi.code AS board_code, mi.code AS member_code
               FROM market_board_membership m
               JOIN market_instrument bi ON bi.id = m.board_instrument_id
               JOIN market_instrument mi ON mi.id = m.member_instrument_id
              WHERE bi.code = ANY($2::text[])
                AND mi.lifecycle_status = 'active'
                AND m.effective_from <= $1::date
                AND (m.effective_to IS NULL OR m.effective_to > $1::date)
              ORDER BY bi.code, mi.code`,
            [ctx.tradeDate, industryBoards],
          );
          for (const row of rows) (membership[row.board_code] ??= []).push(row.member_code);
        }
        // 映射必须建立在剔除坏批次之后的报价上，否则坏时点仍会进入强弱/广度计算
        const stockQuotes = new Map<string, { close: number; prev_close: number | null; ret_1d: number | null }>();
        const latestOf = (values: Array<string | null | undefined>): string | null => {
          let newest: { raw: string; at: number } | null = null;
          for (const raw of values) {
            if (!raw) continue;
            const at = Date.parse(raw);
            if (!Number.isFinite(at)) continue;
            if (!newest || at > newest.at) newest = { raw, at };
          }
          return newest?.raw ?? null;
        };
        // 板块行情时点同样取可核来源，不拿 now 冒充
        let dataAsOf: Date;
        const optionalGaps: string[] = [];
        try {
          const batchCheck = validateEveryStamp({
            tradeDate: ctx.tradeDate, analysisAt: ctx.analysisAt, now,
            requiredDatasets: ["all_boards_quote", "core_indices_quote"],
            entries: [
              ...boards.map((board) => ({ dataset: "all_boards_quote", asOf: board.as_of ?? null })),
              ...indices.map((item) => ({ dataset: "core_indices_quote", asOf: (item as { as_of?: string }).as_of ?? null })),
              ...stockRows.map((row) => ({ dataset: "all_stocks_quote", asOf: (row as { as_of?: string }).as_of ?? null })),
            ],
          });
          // 可选来源的坏批次必须先剔除：广度与成分强弱只用通过校验的个股报价
          const badStock = new Set(batchCheck.dropped.filter((item) => item.dataset === "all_stocks_quote").map((item) => item.asOf));
          if (badStock.size > 0) {
            const keep = stockRows.filter((row) => !badStock.has((row as { as_of?: string }).as_of ?? null));
            stockRows.length = 0;
            stockRows.push(...keep);
          }
          if (badStock.size > 0) {
            optionalGaps.push(`个股快照剔除 ${badStock.size} 个不合格批次${stockRows.length === 0 ? "（全部剔除，本次不带广度）" : ""}`);
          }
          for (const row of stockRows) stockQuotes.set(row.code, row);
          dataAsOf = resolveDataAsOf({
            tradeDate: ctx.tradeDate,
            analysisAt: ctx.analysisAt, now,
            // 多批板块/个股报价取各自最新合法时点；沪深300 是板块相对强弱的必需来源
            stamps: [
              { dataset: "all_boards_quote", asOf: latestOf(boards.map((board) => board.as_of)), fetchedAt: now.toISOString() },
              { dataset: "core_indices_quote", asOf: latestOf(indices.map((item) => (item as { as_of?: string }).as_of)), fetchedAt: now.toISOString() },
              ...(stockRows.length > 0
                ? [{ dataset: "all_stocks_quote", asOf: latestOf(stockRows.map((row) => (row as { as_of?: string }).as_of)), fetchedAt: now.toISOString() }]
                : []),
            ],
            requiredDatasets: ["all_boards_quote", "core_indices_quote"],
          }).asOf;
        } catch (error) {
          // 底层缺项（例如采集阶段写缓存失败）要带出来，不能只剩"缺行情时点"
          return {
            asOf: now, parts: [], gaps: [...acquired.gaps, ...acquired.requiredGaps],
            requiredGaps: [`${(error as { code?: string }).code}: ${(error as Error).message}`, ...acquired.requiredGaps],
            coverage: {}, complete: false,
          };
        }
        const facts = intradaySectorFacts(boards, benchmark, ctx.tradeDate, dataAsOf.toISOString(), {
          stockQuotes, membership,
        });
        const gaps = [...acquired.gaps, ...facts.gaps, ...optionalGaps];
        const partOfKey = (key: string) => acquired.parts.find((part) => part.partKey === key);
        const sourceOf = (key: string) => partOfKey(key)?.dataSource ?? "computed";
        const asOfOf = (key: string) => partOfKey(key)?.asOf ?? dataAsOf;
        const intradayToolBars = [...stockQuotes.values()].map((quote) => quote as unknown as Record<string, unknown>);
        const intradayToolParts = await buildToolParts(pool, {
          // 展开明细只能含本次截点之前已入库的事实，不用执行时钟放过截后数据
          date: ctx.tradeDate, cutoff: ctx.analysisAt.toISOString(),
          members: Object.fromEntries(Object.entries(membership).map(([code, list]) => [code, [...list]])),
          barsDays: 60,
          // 盘中：历史只到上一开市日，当日未收盘的日线不能冒充历史
          beforeDate: true,
        });
        return {
          asOf: dataAsOf,
          parts: [
            ...(intradayToolBars.length > 0
              ? [{ partKey: "tool_quotes", dataSource: sourceOf("all_stocks_quote"), asOf: asOfOf("all_stocks_quote"),
                  rowCount: intradayToolBars.length, payload: intradayToolBars, algoVersion: "sector_handler@v1" }]
              : []),
            ...intradayToolParts,
            // 来源与源时间来自实际采集分段，不硬标 cache_reuse；派生结果如实标 computed
            { partKey: "coverage", dataSource: sourceOf("all_boards_quote"), asOf: asOfOf("all_boards_quote"), rowCount: facts.coverage.cells.length, payload: facts.coverage.cells, algoVersion: "sector_handler@v1" },
            { partKey: "summary", dataSource: "computed", asOf: dataAsOf, rowCount: facts.summary.rows.length, payload: facts.summary, algoVersion: "sector_handler@v1" },
            { partKey: "members", dataSource: "computed", asOf: dataAsOf, rowCount: Object.keys(facts.membersByBoard).length, payload: facts.membersByBoard, algoVersion: "sector_handler@v1" },
            { partKey: "board_quotes", dataSource: sourceOf("all_boards_quote"), asOf: asOfOf("all_boards_quote"), rowCount: boards.length, payload: boards, algoVersion: "sector_handler@v1" },
          ],
          gaps, requiredGaps: acquired.requiredGaps,
          coverage: facts.coverage.summary, complete: acquired.requiredGaps.length === 0 && gaps.length === 0,
        };
      }
      // 盘后自主补缺：旧独立采集不跑时，先探终态水位，只补板块自己需要的缺项，再按实际覆盖复探。
      // 已齐就不调用任何采集服务；补不上则明确缺项，必要项仍缺就不冻结、不进模型。
      const startedAt = ctx.now();
      const initial = await probeSectorTerminalCoverage(pool, ctx.tradeDate, startedAt);
      const filled: string[] = [];
      const selfGaps: string[] = [];
      let stillMissing = {
        benchmark: !initial.benchmark,
        boards: initial.boardMissing,
        members: initial.memberMissing,
      };
      let totals = { boardTotal: initial.boardTotal, memberTotal: initial.memberTotal };
      if (stillMissing.benchmark || stillMissing.boards.length > 0 || stillMissing.members.length > 0) {
        const outcome = await ensureSectorTerminalSelf(
          pool, { tradeDate: ctx.tradeDate, jobRunId: ctx.runId, cutoff: startedAt.toISOString() }, deps.terminalDeps,
        ).catch((error: Error) => ({
          filled: [] as string[], gaps: [`终态自补失败：${error.message}`],
          stillMissing, totals, boundary: startedAt.toISOString(),
        }));
        filled.push(...outcome.filled);
        selfGaps.push(...outcome.gaps);
        stillMissing = outcome.stillMissing;
        totals = outcome.totals;
      }
      // 概念/成分按分析起始截点选；行情用不早于本次实际写入时刻的冻结边界，不互相冒充
      const analysisCutoff = startedAt.toISOString();
      // 补缺落库用的是库内 now()：冻结边界取起始时钟与真实写入时刻的较晚者，不能用回放时钟挡掉刚补的终态
      const asOf = filled.length > 0 ? new Date(Math.max(startedAt.getTime(), Date.now())) : startedAt;
      const barCutoff = asOf.toISOString();
      const coverage = await buildSectorCoverage(pool, ctx.tradeDate, { cutoff: analysisCutoff });
      if (!coverage.date) {
        return {
          asOf,
          parts: [], gaps: [...selfGaps, ...coverage.gaps],
          requiredGaps: ["板块日线未就绪：没有可用目标日"],
          coverage: { ...coverage.summary, terminal_filled: filled }, complete: false,
        };
      }
      const summary = await buildSectorSummary(pool, coverage.date, { cutoff: analysisCutoff, barCutoff });
      const members: Record<string, unknown[]> = {};
      for (const cell of coverage.cells.filter((item) => item.status !== "unevaluable")) {
        // 成分明细按需展开，但冻结时把可评估板块一次备好，续跑不再查库
        members[cell.board_code] = (await buildSectorMembers(pool, cell.board_code, coverage.date, { cutoff: analysisCutoff })).members ?? [];
      }
      const parts: SnapshotPartInput[] = [
        { partKey: "coverage", dataSource: "computed", asOf, rowCount: coverage.cells.length, payload: coverage.cells, algoVersion: "sector_handler@v1" },
        { partKey: "summary", dataSource: "computed", asOf, rowCount: 1, payload: summary, algoVersion: "sector_handler@v1" },
        { partKey: "members", dataSource: "computed", asOf, rowCount: Object.keys(members).length, payload: members, algoVersion: "sector_handler@v1" },
      ];
      const toolParts = await buildToolParts(pool, {
        date: coverage.date, cutoff: barCutoff,
        members: Object.fromEntries(Object.entries(members).map(([code, rows]) => [
          code, (rows as unknown as Array<{ code?: unknown }>).map((row) => String(row.code ?? "")).filter(Boolean),
        ])),
        barsDays: 60,
      });
      // 只把"无法计算板块强弱"的项当必需缺项；单板块/单成员缺与历史窗口不足记为缺口
      const requiredGaps: string[] = [];
      if (stillMissing.benchmark) requiredGaps.push("沪深300 目标日日线未就绪：板块相对强弱无法计算");
      if (coverage.cells.length === 0) requiredGaps.push("板块目录为空：没有可评估的行业或概念");
      else if (coverage.cells.every((cell) => cell.with_bar === 0)) requiredGaps.push("目标日成分日线全部未就绪：板块强弱无法计算");
      const gaps = [...selfGaps, ...coverage.gaps];
      if (stillMissing.boards.length > 0) {
        gaps.push(`板块指数日线仍缺 ${stillMissing.boards.length}/${totals.boardTotal} 个：${stillMissing.boards.slice(0, 5).join("、")}`);
      }
      if (stillMissing.members.length > 0) {
        gaps.push(`成分日线仍缺 ${stillMissing.members.length}/${totals.memberTotal} 个：${stillMissing.members.slice(0, 5).join("、")}`);
      }
      return {
        asOf, parts: [...parts, ...toolParts], gaps, requiredGaps,
        coverage: { ...coverage.summary, terminal_filled: filled },
        complete: requiredGaps.length === 0 && gaps.length === 0,
      };
    },

    async process(acquired: AcquiredData, ctx: PipelineRunContext): Promise<ProcessedData> {
      // 大盘背景必须落在本次冻结边界内：同交易日、同阶段、发布与行情时点都不晚于本次截点。
      // 冻结成快照 part，后续 assemble/工具只读这一份，不再回查实时库。
      const cutoff = ctx.analysisAt;
      const background = (await pool.query<{
        run_id: string; analysis_at: string; published_at: string; digest: string | null; summary: string | null;
      }>(
        `SELECT r.id::text AS run_id, r.analysis_at::text AS analysis_at,
                COALESCE(i.published_at, r.finished_at)::text AS published_at,
                s.digest_sha256 AS digest, m.commentary_json->>'summary' AS summary
           FROM market_analysis_result m
           JOIN job_run r ON r.id = m.run_id
           LEFT JOIN analysis_run_index i ON i.run_id = r.id
           LEFT JOIN analysis_snapshot s ON s.id = r.snapshot_id
          WHERE r.target_date = $1::date
            AND r.session_phase = $2
            AND r.pipeline_protocol IS NOT NULL
            AND r.status IN ('success', 'partial')
            AND (i.status IS NULL OR i.status IN ('success', 'complete'))
            AND COALESCE(i.published_at, r.finished_at) <= $3::timestamptz
            AND r.analysis_at <= $3::timestamptz
          ORDER BY COALESCE(i.published_at, r.finished_at) DESC, r.id DESC
          LIMIT 1`,
        [ctx.tradeDate, ctx.sessionPhase, cutoff.toISOString()],
      )).rows[0];
      const backgroundPart = background && background.run_id
        ? [{ partKey: "market_context", dataSource: "computed" as const, asOf: background.analysis_at,
            rowCount: 1, algoVersion: "sector_handler@v1",
            payload: {
              run_id: background.run_id, analysis_at: background.analysis_at,
              published_at: background.published_at, digest: background.digest,
              summary: background.summary ?? "",
            } }]
        : [];
      return {
        asOf: acquired.asOf, parts: [...acquired.parts, ...backgroundPart], gaps: acquired.gaps,
        requiredGaps: acquired.requiredGaps, coverage: acquired.coverage, complete: acquired.complete,
      };
    },

    async assemble(snapshot: FrozenSnapshot, ctx: PipelineRunContext): Promise<PromptAssembly> {
      const runSnapshot = await readRunSnapshot(pool, ctx.runId);
      if (runSnapshot.agents.length === 0) {
        throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的板块分支");
      }
      const branches = [];
      for (const branch of runSnapshot.agents) {
        const identity = await loadFrozenBranch(pool, { runId: ctx.runId, branchId: branch.branch_id });
        branches.push({
          branch_id: identity.branch_id,
          agent: {
            id: identity.agent_id, version_id: identity.agent_version_id, version_no: identity.version_no,
            model_id: identity.model_id, tools: identity.tools,
            prompt_content: identity.prompt_content ?? "",
          },
        });
      }
      return {
        promptRefs: branches.map((branch) => `agent_version:${branch.agent.version_id}`),
        payload: {
          run_id: ctx.runId,
          date: ctx.tradeDate,
          branches,
          for_date: runSnapshot.for_date,
          cutoff: snapshot.asOf,
          coverage: partOf(snapshot, "coverage", []),
          summary: partOf(snapshot, "summary", null),
          members: partOf(snapshot, "members", {}),
          snapshotMembers: partOf<Record<string, string[]>>(snapshot, "members", {}),
          // 冻结协议随运行带进执行器：llm-agent-executor 按它选分批还是旧一次性提示，
          // 不传就会退回旧协议，提交侧按 staged.v1 校验必然不一致。
          sector_submission_protocol: runSnapshot.sector_submission_protocol ?? undefined,
          // 大盘背景只来自本次冻结快照；没有就是不设门禁，不在这里回查实时结果
          market_context: partOf<Record<string, unknown> | null>(snapshot, "market_context", null),
          snapshot_id: String(snapshot.id),
        },
      };
    },

    async execute(assembly: PromptAssembly, ctx: PipelineRunContext): Promise<unknown> {
      const executor = deps.executor ?? resolveSectorExecutor(pool);
      if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置板块执行器，拒绝生成");
      const payload = assembly.payload as {
        run_id: string; date: string;
        branches: Array<{ branch_id: string; agent: SectorRunInput["agent"] }>;
        for_date: string | null; cutoff: string;
        coverage: SectorRunInput["coverage"]; summary: SectorRunInput["summary"];
        members: SectorRunInput["members"]; snapshotMembers?: Record<string, string[]>;
        sector_submission_protocol?: string;
        /** 冻结时选中的同日同阶段大盘背景；没有就是 null，不设门禁。 */
        market_context?: Record<string, unknown> | null;
        snapshot_id?: string | null;
      };
      const results: Array<{ branch_id: string; status: string; error?: string }> = [];
      // 协议以本次运行冻结的为准；读不到快照时不启用"跳过已完成分支"的捷径，保持原执行语义
      let stagedProtocol: boolean | null = null;
      try {
        const runSnapshot = await readRunSnapshot(pool, payload.run_id);
        stagedProtocol = runSnapshot.sector_submission_protocol === "staged.v1";
      } catch {
        stagedProtocol = null;
      }
      // 先逐支判定「是否已完成」，只为真正缺项的分支派发模型：
      // 已完成的（含显式只重试失败分支的场景）不调用模型、不重交回执。
      const pending: Array<(typeof payload.branches)[number]> = [];
      for (const branch of payload.branches) {
        const staged = await readSectorStagedSelection(pool, { runId: payload.run_id, branchId: branch.branch_id });
        const done = stagedProtocol === null
          ? false
          : stagedProtocol ? staged.completed : Boolean(staged.legacy) || staged.completed;
        if (done) {
          results.push({ branch_id: branch.branch_id, status: "success" });
          continue;
        }
        // 保持冻结顺序占位：并发完成顺序不影响报告顺序
        results.push({ branch_id: branch.branch_id, status: "pending" });
        pending.push(branch);
      }
      // 有限并行：默认最多两支，且只有真正缺项的分支参与；模型请求另有总配额把关。
      // 这里只等模型，不持数据库事务；单支失败不影响其它分支。
      await mapWithLimit(pending, sectorBranchParallelism(), async (branch) => {
        try {
            await executor({
              date: payload.date,
              for_date: payload.for_date,
              agent: branch.agent,
              coverage: payload.coverage,
              summary: payload.summary ?? undefined,
              members: payload.members,
              snapshotMembers: payload.snapshotMembers,
              sector_submission_protocol: payload.sector_submission_protocol,
              cutoff: payload.cutoff,
              run: { run_id: payload.run_id, branch_id: branch.branch_id, stage: "sector", attempt: ctx.attempt },
              // 背景只透传本次冻结的那份，执行器按它写进提示词
              ...(payload.market_context ? { market_context: payload.market_context } : {}),
              snapshot_id: payload.snapshot_id ?? undefined,
            });
            const slot = results.find((item) => item.branch_id === branch.branch_id);
            if (slot) slot.status = "success";
          } catch (error) {
            // 单分支失败（含等模型配额超时）只记本支，由运行状态体现 partial
            const slot = results.find((item) => item.branch_id === branch.branch_id);
            if (slot) {
              slot.status = "failed";
              slot.error = (error as Error).message;
            }
        }
      });
      return { branches: results, generator: executor.generator };
    },

    async commit(client: TransactionDb, result: unknown, ctx: PipelineRunContext) {
      // 分支完成与否只看真实落库的最终回执，不信执行器自报的分支状态
      const reported = (result as { branches?: Array<{ branch_id: string; error?: string }> } | null)?.branches ?? [];
      const generator = (result as { generator?: "model" | "stub" } | null)?.generator
        ?? sectorGeneratorFromEnv();
      return publishBranches(client, ctx, reported, generator);
    },

    /**
     * 提交阶段失主后的续提交：只核对已存在的回执，不重跑分支、不重采数。
     * 分支按冻结快照逐个核对，没回执的分支标失败原因，绝不伪造成功。
     */
    async resumeCommit(client: TransactionDb, ctx: PipelineRunContext) {
      // 续提交与正常提交共用同一判定：只核对已接受的最终回执，不重跑分支
      return publishBranches(client, ctx, [], sectorGeneratorFromEnv());
    },

    /**
     * 正式版结论通知：沿用大盘同一套订阅入队（门禁、用途/演练判定、双渠道去重都在该服务里）。
     * 发布时已固定渠道资格：当时没订阅就不因后来打开而补发历史结论。
     */
    async deliverAction(intent, ctx: PipelineRunContext) {
      if (intent.kind !== "conclusion_notification") return;
      const eligible = (intent.payload as { eligible?: { feishu?: boolean; email?: boolean } }).eligible;
      if (eligible && eligible.feishu === false && eligible.email === false) return;
      const { enqueueRunConclusion } = await import("../notifications/task-conclusion.js");
      const result = await enqueueRunConclusion(pool, { run_id: ctx.runId });
      // 未订阅/不满足门禁是返回值不是故障；只有明确的渠道入队失败才让意图记 failed
      if (!result.queued_feishu && !result.queued_email && result.reason && /失败/.test(result.reason)) {
        throw new Error(result.reason);
      }
    },
  };

  /** 续提交不知道执行器种类时按配置判定；stub 执行器不算正式产物。 */
  function sectorGeneratorFromEnv(): "model" | "stub" {
    return (process.env.WORKBENCH_SECTOR_EXECUTOR ?? "").trim() === "stub" ? "stub" : "model";
  }

  async function publishBranches(
    client: TransactionDb,
    ctx: PipelineRunContext,
    reported: Array<{ branch_id: string; error?: string }>,
    generator: "model" | "stub",
  ) {
      const snapshot = await readSnapshotForRun(client, ctx.runId);
      if (!snapshot) throw new ApiError(409, "SNAPSHOT_MISSING", "本次运行没有冻结快照，拒绝落结论");
      const runSnapshot = await readRunSnapshot(client, ctx.runId);
      // 协议以入队时冻结的为准：staged.v1 必须有 sector_complete（空名单也要说明），
      // 只有旧协议才认一次性 sector_selection。任何分支缺最终回执都不算完成。
      const staged = runSnapshot.sector_submission_protocol === "staged.v1";
      const reportedError = new Map(reported.map((item) => [item.branch_id, item.error]));
      const branches: Array<{ branch_id: string; status: string; error?: string }> = [];
      for (const branch of runSnapshot.agents) {
        const state = await readSectorStagedSelection(client, { runId: ctx.runId, branchId: branch.branch_id });
        const done = staged
          ? state.completed
          : Boolean(state.legacy) || state.completed;
        branches.push(done
          ? { branch_id: branch.branch_id, status: "success" }
          : {
            branch_id: branch.branch_id, status: "failed",
            error: (staged ? "该分支没有最终完成回执（sector_complete）" : "该分支没有已接受的旧版回执")
              + (reportedError.get(branch.branch_id) ? `；执行器报告：${reportedError.get(branch.branch_id)}` : ""),
          });
      }
      const failed = branches.filter((branch) => branch.status !== "success");
      const submissions = await listSubmissions(client, ctx.runId);
      await client.query(
        // 同一个 run 的显式续跑/重试：投影按本次真实分支结果更新，
        // 已完成分支的回执本来就来自库，不会被抹成失败；历史其它运行不受影响。
        `INSERT INTO sector_analysis_result (run_id, branches_json, gaps_json)
         VALUES ($1::bigint, $2::jsonb, $3::jsonb)
         ON CONFLICT (run_id) DO UPDATE SET
           branches_json = EXCLUDED.branches_json, gaps_json = EXCLUDED.gaps_json`,
        [
          ctx.runId,
          JSON.stringify({ branches, submissions: submissions.length }),
          JSON.stringify(failed.map((branch) => `${branch.branch_id} 失败：${branch.error ?? "未知原因"}`)),
        ],
      );
      const complete = failed.length === 0;
      // 正式版资格：盘后 + 定时正式标记 + 允许业务写 + 分支全部有最终回执 + 模型产物。
      // 只靠 cron 或预置 formal 不够：回执不齐、非盘后、stub 产物都不算正式。
      const formalEligible = ctx.sideEffectPolicy === "full"
        && ctx.formal === true && ctx.sessionPhase === "postclose"
        && ctx.scopeKey === "global" && generator === "model" && complete;
      let pooled: { added: number; idempotent: number; rejected: number; dropped: number } | null = null;
      let poolRejected: Array<{ code: string; reason: string }> = [];
      const actions: Array<{ kind: string; dedupKey: string; payload: Record<string, unknown> }> = [];
      if (formalEligible) {
        // 自动入池与结论同一事务：额度、幂等与业务写要么一起成功，要么整体回滚。
        const identity = new Map(runSnapshot.agents.map((item) => [item.branch_id, item]));
        const poolResult = await writeFormalSectorPool(client, pool, {
          runId: ctx.runId, tradeDate: ctx.tradeDate,
          branches: branches.map((branch) => {
            const frozen = identity.get(branch.branch_id);
            return {
              branch_id: branch.branch_id,
              agent_id: frozen?.agent_id ?? "",
              agent_version_id: frozen?.agent_version_id ?? "",
              status: branch.status,
            };
          }).filter((branch) => branch.agent_id && branch.agent_version_id),
        });
        pooled = {
          added: poolResult.added.length, idempotent: poolResult.idempotent.length,
          rejected: poolResult.rejected.length, dropped: poolResult.dropped.length,
        };
        poolRejected = poolResult.rejected.slice(0, 20);
        actions.push({
          kind: "conclusion_notification",
          dedupKey: `conclusion:run:${ctx.runId}`,
          payload: { run_id: ctx.runId, eligible: await sectorConclusionEligibility(pool, "workbench_sector_analysis") },
        });
      }
      return {
        outcome: complete ? ("complete" as const) : ("partial" as const),
        headline: {
          branches: branches.length, submissions: submissions.length,
          formal: formalEligible,
          formal_ineligible_reason: formalEligible ? null
            : !complete ? "分支未全部完成：不是完整结论"
              : ctx.sessionPhase !== "postclose" ? "本次不是盘后运行"
                : generator !== "model" ? "本次是替身产物，不计正式" : "本次不是定时正式版",
          pooled,
          ...(poolRejected.length > 0 ? { pool_rejected: poolRejected } : {}),
        },
        ...(actions.length > 0 ? { actions } : {}),
        gaps: failed.map((branch) => `${branch.branch_id} 失败：${branch.error ?? "未知原因"}`),
      };
  }
}
