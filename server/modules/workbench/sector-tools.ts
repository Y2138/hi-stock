// 板块分支的只读展开工具：板块详情、成分分页、行情/指标。
// 授权与截止由服务端把握：只允许本次运行摘要里的板块、本次冻结成分里的标的，
// 所有行情取值带 fetched_at <= cutoff，晚到 K 线不会穿透旧运行。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { readResearchBars } from "./market-structure-levels.js";

/** 本次运行冻结给分支的只读上下文。 */
export interface SectorToolScope {
  date: string;
  cutoff: string;
  /** 摘要里的板块：代码 → 名称与覆盖，用于校验"只读本次摘要里的板块"。 */
  boards: Map<string, { name: string; coverage: string }>;
  /** 冻结成分归属：board_code → member codes，用于校验标的是否属于该板块。 */
  boardMembers: Record<string, string[]>;
  /** 本分支已实际提供的证据号 → 数据引用，供后续回查与提交校验。 */
  evidence: Map<string, string>;
  /** 短号计数器：同分支稳定唯一，多次取证不会互相覆盖。 */
  counter: { n: number };
  /** 本次摘要下发的行（含 S* 号），用于登记到证据账。 */
  summaryRows?: Array<{ evidence_no: string; board_code: string }>;
  /** 本分支冻结的工具授权：决定能补哪些数据模块。 */
  granted?: readonly string[];
  /** 当前实例是否具备采集写能力：只读时工具只查不补。 */
  allowCollect?: boolean;
  /** 本次运行是否"当前研究"：true 才允许补采并注明真实可得时点，历史回放按原截止封闭。 */
  live?: boolean;
  /** 本次运行 id：补采写库时带审计。 */
  jobRunId?: string | null;
  /** 归属分支（agent_version_id）：写入证据账时标注归属，跨分支引用无从解析。 */
  owner?: string;
  /** 取证后立即落运行账，重试可回读；未装配时只在内存里有效（旧执行与测试）。 */
  persist?: (provided: Array<{ no: string; ref: string; value: string | null }>) => Promise<void>;
  /** 短号对应的具体值，供落账与复核。 */
  values?: Map<string, string>;
  /** 已记进内存但还没落运行账的短号。 */
  pending?: Set<string>;
  /**
   * 新协议：本次运行绑定的不可变快照。设置后展开工具只读这份快照分段，
   * 不回查行情/目录/基本面，也不补采；缺项就明示「本次未记录」。
   */
  snapshot?: {
    id: string;
    /** 按段读取冻结内容；没有该段返回 null。 */
    readPart: (partKey: string) => Promise<unknown | null>;
  } | null;
}

/** 记一条证据：内存立即可解析，同时标记为待落账。 */
function rememberEvidence(scope: SectorToolScope, no: string, ref: string, value?: string): void {
  scope.evidence.set(no, ref);
  if (value) (scope.values ??= new Map()).set(no, value);
  (scope.pending ??= new Set()).add(no);
}

/** 把待落账的短号写进本次运行：重试时据此恢复计数器与可解析的旧号。 */
export async function flushProvidedEvidence(scope: SectorToolScope): Promise<void> {
  if (!scope.persist) return;
  const pending = scope.pending;
  if (!pending || pending.size === 0) return;
  const provided = [...pending].map((no) => ({
    no,
    ref: scope.evidence.get(no) ?? "",
    value: scope.values?.get(no) ?? null,
  })).filter((item) => item.ref !== "");
  if (provided.length === 0) { pending.clear(); return; }
  // 只有真正写成功才清 pending：写失败时保留，重试还能再落一次
  await scope.persist(provided);
  for (const item of provided) pending.delete(item.no);
}

/** 取下一个短号：同一分支内单调递增，重试时由持久证据账继续。 */
function nextEvidenceNo(scope: SectorToolScope, prefix: "S" | "D" | "M" | "B" | "V" | "F"): string {
  scope.counter.n += 1;
  return `${prefix}${scope.counter.n}`;
}

/** 把摘要里已下发的 S* 号登记进分支证据账，提交时才能按短号回查。 */
export function registerSummaryEvidence(
  scope: SectorToolScope,
  rows: Array<{ evidence_no: string }>,
): void {
  for (const row of rows) {
    if (!row.evidence_no) continue;
    if (scope.evidence.has(row.evidence_no)) continue;
    const boardCode = (row as { board_code?: string }).board_code ?? "";
    const meta = scope.boards.get(boardCode);
    rememberEvidence(
      scope,
      row.evidence_no,
      `sector:${boardCode}:${scope.date}`,
      `${meta?.name ?? boardCode} 覆盖 ${meta?.coverage ?? "未知"}`,
    );
    const digits = Number(row.evidence_no.replace(/\D/gu, ""));
    if (Number.isFinite(digits) && digits > scope.counter.n) scope.counter.n = digits;
  }
}

/** 短号解析：只认本分支已提供的编号，其它分支或未下发的编号一律拒绝。 */
export function resolveEvidenceRefs(
  scope: SectorToolScope,
  refs: string[],
): string[] {
  return refs.map((ref) => {
    const trimmed = ref.trim();
    // 已经是完整引用（canonical）的不在本工具链里放行：必须用服务实际提供的短号
    if (/^[A-Z]\d+$/u.test(trimmed)) {
      const resolved = scope.evidence.get(trimmed);
      if (!resolved) {
        throw new ApiError(400, "EVIDENCE_NOT_PROVIDED", `证据号 ${trimmed} 不在本分支已提供的证据里，不能引用`);
      }
      return resolved;
    }
    throw new ApiError(400, "EVIDENCE_NOT_PROVIDED", `只接受本次运行下发的证据号（如 S1/M3/B2），收到 ${trimmed}`);
  });
}

export const SECTOR_TOOL_LIMITS = {
  detailBoards: 5,
  membersPageSize: 20,
  membersMaxPage: 50,
  barsCodes: 5,
  barsDays: 120,
} as const;

interface ToolSpec {
  name: string;
  parameters: Record<string, unknown>;
}

/** 错误信息里只给可执行的最小提示：合法代码样例 + 下一步用哪个工具，不放整张清单。 */
function previewCodes(codes: Iterable<string>, limit = 8): string {
  const list = [...codes];
  const head = list.slice(0, limit).join("、");
  return list.length > limit ? `${head} 等 ${list.length} 个` : head;
}

function assertBoards(scope: SectorToolScope, codes: string[]): void {
  if (codes.length === 0) throw new ApiError(400, "BAD_REQUEST", "board_codes 不能为空");
  if (codes.length > SECTOR_TOOL_LIMITS.detailBoards) {
    throw new ApiError(400, "TOOL_LIMIT_EXCEEDED", `每次最多查 ${SECTOR_TOOL_LIMITS.detailBoards} 个板块，请拆分查询`);
  }
  const unknown = codes.filter((code) => !scope.boards.has(code));
  if (unknown.length > 0) {
    throw new ApiError(403, "BOARD_NOT_IN_SUMMARY",
      `以下板块不在本次摘要范围：${unknown.join("、")}；本次可用板块示例：${previewCodes(scope.boards.keys())}`
      + "（用 read_sector_rows 或 read_sector_detail 取准确代码，不要换成本次摘要外的板块）");
  }
}

function assertMembers(scope: SectorToolScope, boardCode: string, codes: string[]): void {
  const members = new Set(scope.boardMembers[boardCode] ?? []);
  if (members.size === 0) {
    throw new ApiError(409, "NO_FROZEN_MEMBERS", `板块 ${boardCode} 在本次运行里没有冻结成分，按缺项处理`);
  }
  const outside = codes.filter((code) => !members.has(code));
  if (outside.length > 0) {
    throw new ApiError(403, "INSTRUMENT_NOT_IN_BOARD",
      `以下标的不是 ${boardCode} 的冻结成分：${outside.join("、")}；该板块合法成分配对示例：${
        previewCodes([...members].map((code) => `${boardCode}/${code}`))}`
      + "（用 read_sector_members 按 board_code 翻页取合法 board_code/member_code 配对；也可以直接报缺，不要改挂到其它板块）");
  }
}

export const SECTOR_READ_TOOL_SPECS: ToolSpec[] = [
  {
    // 读板块冻结成分的估值/财报/分红：库内缺的按需补采后落库再回读（单次 ≤5 只）
    name: "ensure_member_fundamentals",
    parameters: {
      type: "object",
      properties: {
        board_code: { type: "string", description: "板块代码，必须是本次摘要里的板块" },
        codes: { type: "array", items: { type: "string" }, description: "标的代码，最多 5 个，必须是该板块当日冻结成分" },
      },
      required: ["board_code", "codes"],
    },
  },
  {
    name: "read_sector_detail",
    parameters: {
      type: "object",
      properties: {
        board_codes: { type: "array", items: { type: "string" }, description: `本次摘要里的板块代码，每次最多 ${SECTOR_TOOL_LIMITS.detailBoards} 个` },
      },
      required: ["board_codes"],
    },
  },
  {
    name: "read_sector_members",
    parameters: {
      type: "object",
      properties: {
        board_code: { type: "string" },
        sort: { type: "string", enum: ["code", "change", "turnover"] },
        cursor: { type: "integer", description: "从第几条开始（0 起）" },
        limit: { type: "integer", description: `每页 ${SECTOR_TOOL_LIMITS.membersPageSize}，最多 ${SECTOR_TOOL_LIMITS.membersMaxPage}` },
      },
      required: ["board_code"],
    },
  },
  {
    name: "read_market_bars",
    parameters: {
      type: "object",
      properties: {
        codes: { type: "array", items: { type: "string" }, description: `已授权标的，每次最多 ${SECTOR_TOOL_LIMITS.barsCodes} 个` },
        days: { type: "integer", description: `最近多少根行情，日线即交易日，最多 ${SECTOR_TOOL_LIMITS.barsDays}` },
        freq: { type: "string", enum: ["day", "30m", "60m"], description: "日线、30分钟或60分钟，默认日线" },
        board_code: { type: "string", description: "这些标的所属板块，用于成分校验" },
      },
      required: ["codes", "board_code"],
    },
  },
];

/** 读板块详情：只从本次冻结摘要行返回，不重新算。 */
export async function readSectorDetail(
  db: Pick<pg.Pool, "query">,
  scope: SectorToolScope,
  input: { board_codes: string[] },
): Promise<{ boards: Array<Record<string, unknown>>; evidence: Record<string, string> }> {
  assertBoards(scope, input.board_codes);
  if (scope.snapshot) {
    // 新协议：只从本次冻结的板块摘要行返回，不重新查库、不重算
    const cells = (await scope.snapshot.readPart("coverage")) as Array<Record<string, unknown>> | null;
    const evidence: Record<string, string> = {};
    const boards = input.board_codes.map((code) => {
      const meta = scope.boards.get(code)!;
      const cell = Array.isArray(cells) ? cells.find((item) => String(item.board_code) === code) : undefined;
      if (!cell) return { board_code: code, board_name: meta.name, coverage: meta.coverage, recorded: false };
      const no = nextEvidenceNo(scope, "S");
      const ref = `sector:${code}:${scope.date}`;
      evidence[no] = ref;
      rememberEvidence(scope, no, ref, `${code} ${String(cell.status ?? "")}`);
      return { ...cell, evidence_no: no, evidence_ref: ref, recorded: true };
    });
    await flushProvidedEvidence(scope);
    return { boards, evidence };
  }
  const rows = await db.query<{
    code: string; name: string; board_type: string; d: string; close: number;
  }>(
    `SELECT i.code, i.name, b.board_type, bar.bar_date::text AS d, bar.close::float8 AS close
       FROM market_board b
       JOIN market_instrument i ON i.id = b.instrument_id
       LEFT JOIN market_bar bar ON bar.instrument_id = b.instrument_id AND bar.freq = 'day'
        AND bar.bar_date = $2::date AND bar.fetched_at <= $3::timestamptz
      WHERE i.code = ANY($1::text[])`,
    [input.board_codes, scope.date, scope.cutoff],
  );
  const byCode = new Map(rows.rows.map((row) => [row.code, row]));
  const evidence: Record<string, string> = {};
  const boards = input.board_codes.map((code) => {
    const meta = scope.boards.get(code)!;
    const row = byCode.get(code);
    const ref = `sector:${code}:${scope.date}`;
    const evidenceNo = nextEvidenceNo(scope, "D");
    evidence[evidenceNo] = ref;
    rememberEvidence(scope, evidenceNo, ref,
      `${meta.name} 收盘 ${row?.close ?? "缺"}，覆盖 ${meta.coverage}`);
    return {
      board_code: code,
      board_name: meta.name,
      board_type: row?.board_type ?? null,
      coverage: meta.coverage,
      close: row?.close ?? null,
      has_bar: row?.close !== null && row?.close !== undefined,
      evidence_no: evidenceNo,
      evidence_ref: ref,
    };
  });
  await flushProvidedEvidence(scope);
  return { boards, evidence };
}

/** 读成分分页：只从本次冻结成分读，行情按截止过滤。 */
export async function readSectorMembers(
  db: Pick<pg.Pool, "query">,
  scope: SectorToolScope,
  input: { board_code: string; sort?: "code" | "change" | "turnover"; cursor?: number; limit?: number },
): Promise<{
  board_code: string;
  members: Array<Record<string, unknown>>;
  next_cursor: number | null;
  total: number;
  sort: string;
  evidence: Record<string, string>;
}> {
  assertBoards(scope, [input.board_code]);
  const frozen = scope.boardMembers[input.board_code];
  if (!frozen || frozen.length === 0) {
    throw new ApiError(409, "NO_FROZEN_MEMBERS", `板块 ${input.board_code} 在本次运行里没有冻结成分，按缺项处理`);
  }
  const limit = Math.min(Math.max(input.limit ?? SECTOR_TOOL_LIMITS.membersPageSize, 1), SECTOR_TOOL_LIMITS.membersMaxPage);
  const cursor = Math.max(input.cursor ?? 0, 0);
  const sort = input.sort ?? "code";
  if (scope.snapshot) {
    // 当期报价与历史日线是两份事实：盘中当期取 tool_quotes，历史取 tool_bars
    const quotes = (await scope.snapshot.readPart("tool_quotes")) as Array<{
      code: string; close: number | null; prev_close: number | null; turnover: number | null; name?: string | null;
    }> | null;
    const bars = (await scope.snapshot.readPart("tool_bars")) as Array<{
      code: string; name: string | null; close: number | null; base_close: number | null; turnover: number | null;
    }> | null;
    const source = new Map<string, { close: number | null; base_close: number | null; turnover: number | null; name: string | null }>();
    for (const row of bars ?? []) {
      if (!source.has(row.code)) source.set(row.code, { close: row.close, base_close: row.base_close, turnover: row.turnover, name: row.name });
    }
    for (const row of quotes ?? []) {
      source.set(row.code, {
        close: row.close, base_close: row.prev_close, turnover: row.turnover, name: row.name ?? source.get(row.code)?.name ?? null,
      });
    }
    const list = frozen.map((code) => {
      const row = source.get(code);
      const close = row?.close ?? null;
      const base = row?.base_close ?? null;
      return {
        code, name: row?.name ?? null, close, turnover: row?.turnover ?? null,
        change_pct: close !== null && base !== null && base > 0 ? Math.round((close / base - 1) * 10000) / 100 : null,
        has_bar: close !== null && Number(close) > 0,
        recorded: row !== undefined,
      };
    });
    if (sort === "change") list.sort((a, b) => (b.change_pct ?? -Infinity) - (a.change_pct ?? -Infinity));
    else if (sort === "turnover") list.sort((a, b) => (b.turnover ?? -Infinity) - (a.turnover ?? -Infinity));
    else list.sort((a, b) => a.code.localeCompare(b.code));
    const page = list.slice(cursor, cursor + limit);
    const evidence: Record<string, string> = {};
    const members = page.map((row) => {
      const ref = `market_bar:${row.code}:${scope.date}`;
      const no = nextEvidenceNo(scope, "M");
      evidence[no] = ref;
      rememberEvidence(scope, no, ref,
        row.recorded ? `${row.code} 收盘 ${row.close ?? "缺"}` : `${row.code} 本次未记录`);
      return { ...row, board_code: input.board_code, evidence_no: no, evidence_ref: ref };
    });
    await flushProvidedEvidence(scope);
    return {
      board_code: input.board_code, members, next_cursor: cursor + limit < list.length ? cursor + limit : null,
      total: list.length, sort, evidence,
    };
  }
  const rows = await db.query<{
    code: string; name: string; close: number | null; base_close: number | null; turnover: number | null;
  }>(
    `SELECT i.code, i.name, today.close::float8 AS close,
            CASE WHEN today.adjustment = 'none' AND today.prev_close > 0 THEN today.prev_close::float8
                 WHEN today.adjustment = prev.adjustment THEN prev.close END AS base_close,
            today.turnover::float8 AS turnover
       FROM market_instrument i
       LEFT JOIN market_bar today
              ON today.instrument_id = i.id AND today.freq = 'day'
             AND today.bar_date = $2::date AND today.fetched_at <= $3::timestamptz
       LEFT JOIN LATERAL (
         SELECT b.close::float8 AS close, b.adjustment FROM market_bar b
          WHERE b.instrument_id = i.id AND b.freq = 'day' AND b.fetched_at <= $3::timestamptz
            AND b.bar_date = (SELECT max(trade_date) FROM market_trading_day
                               WHERE is_open AND trade_date < $2::date)
          LIMIT 1
       ) prev ON true
      WHERE i.code = ANY($1::text[])`,
    [frozen, scope.date, scope.cutoff],
  );
  const list = rows.rows.map((row) => ({
    code: row.code,
    name: row.name,
    close: row.close,
    change_pct: row.close !== null && row.base_close !== null && Number(row.base_close) > 0
      ? Math.round(((Number(row.close) / Number(row.base_close)) - 1) * 10000) / 100 : null,
    turnover: row.turnover,
    has_bar: row.close !== null && Number(row.close) > 0,
  }));
  if (sort === "change") list.sort((left, right) => (right.change_pct ?? -Infinity) - (left.change_pct ?? -Infinity));
  else if (sort === "turnover") list.sort((left, right) => (right.turnover ?? -Infinity) - (left.turnover ?? -Infinity));
  else list.sort((left, right) => left.code.localeCompare(right.code));
  const page = list.slice(cursor, cursor + limit);
  const evidence: Record<string, string> = {};
  const members = page.map((row) => {
    const ref = `market_bar:${row.code}:${scope.date}`;
    const evidenceNo = nextEvidenceNo(scope, "M");
    evidence[evidenceNo] = ref;
    rememberEvidence(scope, evidenceNo, ref,
      `${row.code} 收盘 ${row.close ?? "缺"}，涨跌 ${row.change_pct ?? "缺"}%，额 ${row.turnover ?? "缺"}`);
    return { ...row, evidence_no: evidenceNo, evidence_ref: ref };
  });
  await flushProvidedEvidence(scope);
  return {
    board_code: input.board_code,
    members,
    next_cursor: cursor + page.length < list.length ? cursor + page.length : null,
    total: list.length,
    sort,
    evidence,
  };
}

/** 读行情/指标：已授权标的、截止前的量价序列与均线。 */
export async function readMarketBars(
  db: Pick<pg.Pool, "query">,
  scope: SectorToolScope,
  input: { codes: string[]; board_code: string; days?: number; freq?: "day" | "30m" | "60m" },
): Promise<{ bars: Array<Record<string, unknown>>; evidence: Record<string, string>; gaps: string[] }> {
  if (input.codes.length === 0) throw new ApiError(400, "BAD_REQUEST", "codes 不能为空");
  assertBoards(scope, [input.board_code]);
  if (input.codes.length > SECTOR_TOOL_LIMITS.barsCodes) {
    throw new ApiError(400, "TOOL_LIMIT_EXCEEDED", `每次最多查 ${SECTOR_TOOL_LIMITS.barsCodes} 个标的，请拆分查询`);
  }
  assertMembers(scope, input.board_code, input.codes);
  const days = input.days ?? 20;
  if (!Number.isInteger(days) || days < 1 || days > SECTOR_TOOL_LIMITS.barsDays) {
    throw new ApiError(400, "BAD_REQUEST", "行情根数超出允许范围");
  }
  const freq = input.freq ?? "day";
  if (scope.snapshot) {
    // 新协议：只从本次冻结的行情分段取，不查 market_bar、不补采
    if (freq !== "day") return { bars: [], gaps: ["本次冻结分段没有记录所请求的分时频率"], evidence: {} };
    const frozenBars = (await scope.snapshot.readPart("tool_bars")) as Array<Record<string, unknown>> | null;
    if (!frozenBars) {
      return { bars: [], gaps: ["本次运行没有冻结行情分段：以下按本次未记录处理，不补查"], evidence: {} };
    }
    const evidence: Record<string, string> = {};
    const bars = input.codes.flatMap((code) => {
      const rowsIn = frozenBars.filter((row) => String(row.code) === code);
      if (rowsIn.length === 0) return [];
      const no = nextEvidenceNo(scope, "B");
      const ref = `market_bar:${code}:${scope.date}`;
      evidence[no] = ref;
      rememberEvidence(scope, no, ref, `${code} 冻结 ${rowsIn.length} 根日线`);
      return rowsIn.slice(-days).map((row) => ({ ...row, evidence_no: no, evidence_ref: ref }));
    });
    return { bars, gaps: [], evidence };
  }
  const gaps: string[] = [];
  const evidence: Record<string, string> = {};
  const bars: Array<Record<string, unknown>> = [];
  for (const code of input.codes) {
    const series = await readResearchBars(db, { code, date: scope.date, cutoff: scope.cutoff, freq, count: days });
    const last = series.at(-1);
    if (!last) {
      gaps.push(`${code} 截止前没有可核 ${freq} 行情`);
      continue;
    }
    if (last.date !== scope.date) gaps.push(`${code} ${freq} 最后可用日为 ${last.date}，目标日缺资料`);
    const evidenceNo = nextEvidenceNo(scope, "B");
    evidence[evidenceNo] = last.ref;
    rememberEvidence(scope, evidenceNo, last.ref, `${code} ${freq} ${series.length} 根，最新 ${last.time} 收 ${last.close}`);
    bars.push({ code, freq, days: series.length, evidence_no: evidenceNo, series });
  }
  await flushProvidedEvidence(scope);
  return { bars, evidence, gaps };
}

/**
 * 读成分的估值/财报/分红：先查原库，缺项按需补采并落库再回读。
 * 证据号按分支发放，只有真正落库且对目标日可用的记录才编号。
 */
export async function readMemberFundamentals(
  db: pg.Pool,
  scope: SectorToolScope,
  input: { codes: string[]; board_code: string },
): Promise<{
  board_code: string;
  members: Array<Record<string, unknown>>;
  evidence: Record<string, string>;
  gaps: string[];
}> {
  assertBoards(scope, [input.board_code]);
  assertMembers(scope, input.board_code, input.codes);
  const { ensureMemberFundamentals } = await import("./member-fundamentals.js");
  const items = await ensureMemberFundamentals(db, {
    kind: "board",
    date: scope.date,
    cutoff: scope.cutoff,
    boardCode: input.board_code,
    boardMembers: scope.boardMembers[input.board_code] ?? [],
    allowCollect: scope.allowCollect === true,
    // 按分支授权只补所需项：有 valuation 才补估值，有 financial 才补财报与分红
    needs: {
      valuation: (scope.granted ?? []).includes("valuation") || (scope.granted ?? []).includes("financial"),
      fundamental: (scope.granted ?? []).includes("financial"),
      dividends: (scope.granted ?? []).includes("financial"),
    },
    jobRunId: scope.jobRunId ?? null,
    live: scope.live,
  }, input.codes);
  const evidence: Record<string, string> = {};
  const gaps: string[] = [];
  const members = items.map((item) => {
    const valuationRef = item.valuation
      ? `valuation_snapshot:${item.code}:${String(item.valuation.as_of_date)}`
      : null;
    const fundamentalRef = item.fundamentals[0]
      ? `fundamental_snapshot:${item.code}:${String(item.fundamentals[0].report_period)}`
      : null;
    const dividendRef = item.dividends[0]
      ? `market_corporate_action:${item.code}:${item.dividends[0].ex_date}`
      : null;
    const numbers: Record<string, string> = {};
    if (valuationRef) {
      const no = nextEvidenceNo(scope, "V");
      rememberEvidence(scope, no, valuationRef,
        `${item.code} 估值 ${item.as_of.valuation}${item.available_at?.valuation ? `（本次补采 ${item.available_at.valuation}）` : ""}`);
      evidence[no] = valuationRef;
      numbers.valuation = no;
    }
    if (fundamentalRef) {
      const no = nextEvidenceNo(scope, "F");
      rememberEvidence(scope, no, fundamentalRef,
        `${item.code} 财报 ${String(item.fundamentals[0]!.report_period)}${item.available_at?.fundamental ? `（本次补采 ${item.available_at.fundamental}）` : ""}`);
      evidence[no] = fundamentalRef;
      numbers.fundamental = no;
    }
    if (dividendRef) {
      const no = nextEvidenceNo(scope, "D");
      rememberEvidence(scope, no, dividendRef, `${item.code} 分红 ${item.dividends[0]!.ex_date} ${item.dividends[0]!.dividend_per_share} 元/股`);
      evidence[no] = dividendRef;
      numbers.dividend = no;
    }
    gaps.push(...item.gaps);
    return { ...item, evidence_no: numbers };
  });
  await flushProvidedEvidence(scope);
  return { board_code: input.board_code, members, evidence, gaps };
}
