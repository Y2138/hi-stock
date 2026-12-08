// 板块按需证据读面：全量行业/概念摘要 + 单个板块成分。
// 与大盘读面同一契约（共享 read-through）：精确键回放必经 → replay_only 零取数 →
// 首次取数先落账再返回；只读目标日、按截止过滤，缺数如实报缺，不补造。
import type pg from "pg";
import {
  evidenceFail, runEvidenceReadThrough, type EvidenceReadDeps, type EvidenceReadOutcome,
  type EvidenceReadRuntime,
} from "../../../agent/evidence/read-through.js";
import { sectorDigestCoverage } from "../../workbench/market-facts.js";

export const SECTOR_BOARDS_TOOL = "read_sector_boards";
export const BOARD_MEMBERS_TOOL = "read_board_members";
const BOARDS_VERSION = "sector-boards@v1";
const MEMBERS_VERSION = "board-members@v1";
const ALGO_BOARDS = "sector-digest@v1";
const ALGO_MEMBERS = "board-members@v1";
const DEFAULT_BOARDS = 12;
const DEFAULT_MEMBERS = 20;

export interface SectorBoardRow {
  code: string; name: string; ret_1d: number; rel_1d: number | null;
  turnover: number | null; coverage: string; ref: string;
}
export interface SectorBoardsData {
  tradeDate: string;
  industry: { total: number; quoted: number; prev_missing: number; representatives: SectorBoardRow[] };
  concept: { total: number; quoted: number; prev_missing: number; representatives: SectorBoardRow[] };
  gaps: string[];
  refs: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  availableAt: string;
}
export interface BoardMemberRow {
  code: string; name: string; close: number; prev_close: number | null;
  ret_1d: number | null; turnover: number | null; ref: string;
}
export interface BoardMembersData {
  tradeDate: string;
  boardCode: string;
  members: BoardMemberRow[];
  coverage: { members: number; with_bar: number; quoted: number };
  gaps: string[];
  refs: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  availableAt: string;
}

export interface SectorReadDeps extends EvidenceReadDeps {
  readBoards?: (input: { tradeDate: string; cutoffAt: string; limit: number }) => Promise<SectorBoardsData>;
  readMembers?: (input: { tradeDate: string; cutoffAt: string; boardCode: string; limit: number }) => Promise<BoardMembersData>;
}

export interface SectorReadRuntime extends EvidenceReadRuntime {
  tradeDate: string;
  /** 本次运行冻结的成分范围：不在名单里的板块一律不查。 */
  authorizedBoards: ReadonlySet<string>;
}

function fail(code: string, message: string, gaps?: unknown[]): EvidenceReadOutcome {
  return evidenceFail(code, message, gaps);
}

/** 默认实现：复用既有板块摘要服务（同一套 buildSectorSummary），不另算指标。 */
export async function defaultReadBoards(
  pool: pg.Pool, input: { tradeDate: string; cutoffAt: string; limit: number },
): Promise<SectorBoardsData> {
  const digest = await sectorDigestCoverage(pool, input.tradeDate, input.cutoffAt, { limit: input.limit });
  const pick = (bucket: typeof digest.industry): SectorBoardsData["industry"] => ({
    total: bucket.total,
    quoted: bucket.quoted,
    prev_missing: bucket.prev_missing,
    representatives: bucket.representatives.map((row) => ({
      code: row.code, name: row.name, ret_1d: row.ret_1d as number,
      rel_1d: row.rel_1d ?? null, turnover: row.turnover ?? null,
      coverage: row.coverage, ref: row.ref,
    })),
  });
  const industry = pick(digest.industry);
  const concept = pick(digest.concept);
  const refs = [...industry.representatives, ...concept.representatives].map((row) => row.ref);
  return {
    tradeDate: input.tradeDate,
    industry, concept,
    gaps: digest.gaps,
    refs,
    source: "sector_summary",
    dataVersion: `sector_summary:fetched_at<=${input.cutoffAt}`,
    asOf: `${input.tradeDate}T15:00:00+08:00`,
    // 板块摘要是派生汇总，不保存逐行抓取时刻：如实退回可信截止，不冒充真实抓取时间。
    availableAt: input.cutoffAt,
  };
}

/** 默认实现：按目标日成分 + 当日日线取成员；前收只认交易日历精确上一开市日。 */
export async function defaultReadMembers(
  pool: pg.Pool, input: { tradeDate: string; cutoffAt: string; boardCode: string; limit: number },
): Promise<BoardMembersData> {
  const prev = (await pool.query<{ d: string | null }>(
    `SELECT max(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date`,
    [input.tradeDate])).rows[0]?.d ?? null;
  const { rows } = await pool.query<{
    code: string; name: string; close: number | null; prev_close: number | null;
    turnover: number | null; fetched_at: string | null;
  }>(
    `SELECT i.code, i.name, today.close::float8 AS close, prev_bar.close::float8 AS prev_close,
            today.turnover::float8 AS turnover, today.fetched_at::text AS fetched_at
       FROM market_board_membership m
       JOIN market_instrument mb ON mb.id = m.board_instrument_id AND mb.code = $1
       JOIN market_instrument i ON i.id = m.member_instrument_id AND i.kind = 'stock'
       LEFT JOIN market_bar today ON today.instrument_id = i.id AND today.freq = 'day'
              AND today.bar_date = $2::date AND today.fetched_at <= $3::timestamptz
       LEFT JOIN market_bar prev_bar ON prev_bar.instrument_id = i.id AND prev_bar.freq = 'day'
              AND prev_bar.bar_date = $4::date AND prev_bar.fetched_at <= $3::timestamptz
      WHERE m.effective_from <= $2::date AND (m.effective_to IS NULL OR m.effective_to > $2::date)
      ORDER BY i.code`,
    [input.boardCode, input.tradeDate, input.cutoffAt, prev ?? input.tradeDate],
  );
  const quotes = rows.filter((row) => typeof row.close === "number" && row.close > 0);
  const members: BoardMemberRow[] = quotes
    .sort((a, b) => Math.abs((b.turnover ?? 0) - (a.turnover ?? 0)))
    .slice(0, input.limit)
    .map((row) => ({
      code: row.code, name: row.name, close: row.close as number,
      prev_close: row.prev_close ?? null,
      ret_1d: typeof row.prev_close === "number" && row.prev_close > 0
        ? Math.round((((row.close as number) / row.prev_close) - 1) * 10000) / 100 : null,
      turnover: row.turnover ?? null,
      ref: `market_bar:${row.code}:${input.tradeDate}`,
    }));
  const gaps: string[] = [];
  if (rows.length === 0) gaps.push(`NO_QUALIFIED_DATA：板块 ${input.boardCode} 在 ${input.tradeDate} 没有可用成分`);
  else if (quotes.length === 0) gaps.push(`NO_QUALIFIED_DATA：板块 ${input.boardCode} 成分当日均无日线`);
  if (members.some((row) => row.prev_close === null)) {
    gaps.push(`MEMBER_PREV_CLOSE_MISSING：${input.boardCode} 部分成分缺上一开市日收盘，涨跌幅不可算`);
  }
  const fetched = rows.map((row) => row.fetched_at).filter((at): at is string => typeof at === "string" && at.length > 0).sort();
  return {
    tradeDate: input.tradeDate,
    boardCode: input.boardCode,
    members,
    coverage: { members: rows.length, with_bar: quotes.length, quoted: members.length },
    gaps,
    refs: members.map((row) => row.ref),
    source: "market_bar",
    dataVersion: `market_bar:day:fetched_at<=${input.cutoffAt}`,
    asOf: `${input.tradeDate}T15:00:00+08:00`,
    availableAt: fetched.at(-1) ?? input.cutoffAt,
  };
}

export async function readSectorBoardsTool(
  runtime: SectorReadRuntime, deps: SectorReadDeps, args: { limit?: unknown } = {},
): Promise<EvidenceReadOutcome> {
  const limitRaw = Number(args.limit ?? DEFAULT_BOARDS);
  const limit = Number.isFinite(limitRaw) ? Math.min(Math.max(Math.trunc(limitRaw), 1), 20) : DEFAULT_BOARDS;
  const request = { trade_date: runtime.tradeDate, scope: "industry+concept", limit };
  return runEvidenceReadThrough(runtime, deps, {
    toolName: SECTOR_BOARDS_TOOL, toolVersion: BOARDS_VERSION, algoVersion: ALGO_BOARDS,
    readErrorCode: "SECTOR_READ_FAILED", readErrorMessage: "板块摘要读取失败，未返回事实",
    request,
    fetch: async () => {
      const reader = deps.readBoards ?? ((input) => defaultReadBoards(runtime.pool as pg.Pool, input));
      const data = await reader({ tradeDate: runtime.tradeDate, cutoffAt: runtime.cutoffAt, limit });
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source, dataVersion: data.dataVersion,
        gaps: data.gaps,
        payload: {
          as_of: data.asOf, trade_date: data.tradeDate, source: data.source,
          industry: data.industry, concept: data.concept,
          note: "行业/概念分开；只给当日有报价且涨跌可核的有限代表，成分重叠不加总",
          gaps: data.gaps, refs: data.refs,
        },
      };
    },
  });
}

export async function readBoardMembersTool(
  runtime: SectorReadRuntime, deps: SectorReadDeps,
  args: { board_code?: unknown; limit?: unknown },
): Promise<EvidenceReadOutcome> {
  const boardCode = String(args.board_code ?? "").trim();
  if (!boardCode) return fail("BOARD_CODE_REQUIRED", "必须给出 board_code");
  if (!runtime.authorizedBoards.has(boardCode)) {
    return fail("BOARD_NOT_AUTHORIZED", `${boardCode} 不在本次运行冻结的成分范围里，未查询`);
  }
  const limitRaw = Number(args.limit ?? DEFAULT_MEMBERS);
  const limit = Number.isFinite(limitRaw) ? Math.min(Math.max(Math.trunc(limitRaw), 1), 30) : DEFAULT_MEMBERS;
  const request = { trade_date: runtime.tradeDate, board_code: boardCode, limit };
  return runEvidenceReadThrough(runtime, deps, {
    toolName: BOARD_MEMBERS_TOOL, toolVersion: MEMBERS_VERSION, algoVersion: ALGO_MEMBERS,
    readErrorCode: "SECTOR_READ_FAILED", readErrorMessage: "板块成分读取失败，未返回事实",
    request,
    fetch: async () => {
      const reader = deps.readMembers ?? ((input) => defaultReadMembers(runtime.pool as pg.Pool, input));
      const data = await reader({ tradeDate: runtime.tradeDate, cutoffAt: runtime.cutoffAt, boardCode, limit });
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source, dataVersion: data.dataVersion,
        gaps: data.gaps,
        payload: {
          as_of: data.asOf, trade_date: data.tradeDate, board_code: data.boardCode,
          coverage: data.coverage, members: data.members, source: data.source,
          note: "成分重叠不做跨板块加总；缺前收的成员涨跌幅留空，不补算",
          gaps: data.gaps, refs: data.refs,
        },
      };
    },
  });
}

export function sectorReadToolSpecs(): Array<Record<string, unknown>> {
  return [
    {
      name: SECTOR_BOARDS_TOOL,
      description: "读取目标日全量行业/概念板块摘要：分开两类，只给当日有报价且涨跌可核的有限代表；成分重叠不加总",
      parameters: {
        type: "object",
        properties: { limit: { type: "integer", description: "每类代表条数，1–20，默认 12" } },
        required: [],
      },
    },
    {
      name: BOARD_MEMBERS_TOOL,
      description: "读取某个板块在目标日的成分股与当日表现；只能查本次运行冻结范围内的板块",
      parameters: {
        type: "object",
        properties: {
          board_code: { type: "string", description: "板块代码，必须来自 read_sector_boards 返回的代码" },
          limit: { type: "integer", description: "返回成员条数，1–30，默认 20" },
        },
        required: ["board_code"],
      },
    },
  ];
}
