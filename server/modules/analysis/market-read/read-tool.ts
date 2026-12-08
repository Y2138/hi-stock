// 大盘只读工具的真实取数链：取数（复用既有指数日线服务）→ 证据落库 → 才返回模型。
// 依赖全部由调用方注入（正式装配复用 indexStructureBars；测试只给假实现，不连库、不出站）。
//
// 契约（评审 §八 1–2 修正）：
//   - 是否首次运行/仅回放由可信运行上下文传入（mode），不由模型选择；
//   - 精确键回放是必经步骤：命中、无记录、读取失败都不取数；
//   - 首次写入或并发冲突后，只把持久层回读的原 payload/gaps 交给模型；
//   - 当前报价必须与运行锚点同截面；历史日线可更早，但版本必须在可信截止前可得。
import {
  evidenceRequestHash,
  readEvidenceByKey,
  recordToolEvidence,
  stableEvidenceError,
  type ToolEvidenceRow,
} from "../../../agent/evidence/store.js";

/** 指数日线必要字段；MA 由既有 indexStructureBars 计算，本工具不重写指标。 */
export interface IndexDailyBarFact {
  code: string;
  name: string;
  date: string;
  open?: number | null;
  high?: number | null;
  low?: number | null;
  close: number | null;
  prev_close?: number | null;
  /** 前收来源：source=源列；previous_open=交易日历精确上一开市日收盘；null=缺。 */
  prev_close_source?: "source" | "previous_open" | null;
  /** 前收所属交易日；缺前收时为 null。 */
  prev_close_date?: string | null;
  /** 该行实际入库时间；只用于判定事后补数，不改变字段语义。 */
  fetched_at?: string | null;
  return_pct?: number | null;
  volume?: number | null;
  turnover?: number | null;
  ma5: number | null;
  ma10: number | null;
  ma20: number | null;
  ma60: number | null;
  ref: string;
}

export interface IndexDailyBarsData {
  rows: IndexDailyBarFact[];
  gaps: string[];
  source: string;
  dataVersion: string;
  /** 行情自身的业务时点（如日线所属交易日收盘），不是抓取时刻。 */
  asOf: string;
  /** 本条数据版本变为可得的时刻；不得晚于运行可信截止。 */
  availableAt: string;
}

export interface IndexDailyBarsDeps {
  /** 复用既有指数日线服务；不得在这一层写正式日线，也不得把抓取时刻当 as_of。 */
  readIndexBars: (input: { codes: string[]; lookback: number; cutoffAt: string }) => Promise<IndexDailyBarsData>;
  /** 证据入口：默认走事务版 recordToolEvidence；测试注入假实现。 */
  recordEvidence?: typeof recordToolEvidence;
  /** 精确键回放：默认走 readEvidenceByKey；测试注入假实现。 */
  readEvidence?: typeof readEvidenceByKey;
}

export interface IndexDailyBarsRuntime extends IndexDailyBarsDeps {
  pool: unknown;
  runId: string;
  branchId: string;
  attempt: number;
  /** 本次运行的截面口径（如 trade_date + 指数范围）。 */
  scopeKey: string;
  /** 由可信运行上下文传入，不是模型参数。 */
  mode: "first" | "replay_only";
  /** 运行行情锚点（市场时点）。 */
  anchorAt: string;
  /** 可信信息可得截止。 */
  cutoffAt: string;
  /** 服务端授权范围：只允许大盘核心指数。 */
  authorizedCodes: readonly string[];
  /** 服务端固定的回看窗口，模型不能放大。 */
  lookback: number;
}

export interface IndexDailyBarsToolOutcome {
  ok: boolean;
  payload: Record<string, unknown>;
  /** 证据行（新写或回放）：排查与重试用。 */
  evidence?: ToolEvidenceRow;
}

const TOOL_NAME = "read_index_daily_bars";
const TOOL_VERSION = "index-daily-bars@v1";
const ALGO_VERSION = "index-structure-bars@v1";
const DATA_KIND = "historical_bar" as const;

function fail(code: string, message: string, gaps?: unknown[]): IndexDailyBarsToolOutcome {
  return { ok: false, payload: gaps ? { error: code, message, gaps } : { error: code, message } };
}

function payloadFromEvidence(evidence: ToolEvidenceRow): Record<string, unknown> {
  const saved = evidence.payload;
  return saved && typeof saved === "object" && !Array.isArray(saved)
    ? saved as Record<string, unknown>
    : {};
}

/**
 * 执行一次大盘核心指数历史日线读取工具。
 * 顺序固定：先按精确键找已存证据（命中即回放）→ replay_only 未命中直接报缺 →
 * 首次取数 → 证据在同一事务里落库成功后才把数据库回读的事实返回给模型。
 */
export async function readIndexDailyBarsTool(
  deps: IndexDailyBarsRuntime,
  input: { codes: string[]; algoVersion?: string },
): Promise<IndexDailyBarsToolOutcome> {
  const requested = [...new Set((input.codes ?? []).map((code) => String(code).trim()).filter(Boolean))].sort();
  if (requested.length === 0) return fail("BAD_REQUEST", "codes 不能为空");
  const authorized = new Set(deps.authorizedCodes);
  const unauthorized = requested.filter((code) => !authorized.has(code));
  if (unauthorized.length > 0) {
    return fail("SCOPE_NOT_AUTHORIZED", `指数不在本次授权范围：${unauthorized.join(",")}`);
  }
  const lookback = Math.min(Math.max(Math.trunc(deps.lookback || 20), 1), 120);
  const request = { codes: requested, lookback };
  const requestHash = evidenceRequestHash(request);
  const base = {
    runId: deps.runId, branchId: deps.branchId, attempt: deps.attempt,
    toolName: TOOL_NAME, toolVersion: TOOL_VERSION, algoVersion: input.algoVersion ?? ALGO_VERSION,
    scopeKey: deps.scopeKey, anchorAt: new Date(deps.anchorAt), cutoffAt: new Date(deps.cutoffAt),
    dataKind: DATA_KIND,
  };

  // 1) 精确键回放必经：命中即原样返回，不取数；读取失败也停止，不按“未命中”取数。
  const lookup = deps.readEvidence ?? readEvidenceByKey;
  let saved: ToolEvidenceRow | null;
  try {
    saved = await lookup(deps.pool as never, {
      ...base, request, requestHash,
      asOf: new Date(deps.anchorAt), availableAt: new Date(deps.cutoffAt),
      source: "", payload: null,
    } as never);
  } catch {
    return fail("EVIDENCE_READ_FAILED", "原证据读取失败，未取数");
  }
  if (saved) {
    return { ok: true, payload: payloadFromEvidence(saved), evidence: saved };
  }
  if (deps.mode === "replay_only") {
    return fail("EVIDENCE_NOT_FOUND", "缺少原证据，未取数；需要新行情请另开运行");
  }

  // 2) 首次取数：业务时点与可得时间由读取服务给出，不在这里造当前时刻。
  let fetched: IndexDailyBarsData;
  try {
    fetched = await deps.readIndexBars({ codes: requested, lookback, cutoffAt: deps.cutoffAt });
  } catch {
    return fail("MARKET_READ_FAILED", "行情读取失败，未返回事实");
  }
  if (fetched.rows.length === 0) {
    return fail("NO_DATA", "本次没有可核行情", fetched.gaps);
  }
  const payload = {
    as_of: fetched.asOf,
    source: fetched.source,
    rows: fetched.rows,
    gaps: fetched.gaps,
  };

  // 3) 先落库后返回：落库失败不把本次计算值交给模型。
  const record = deps.recordEvidence ?? recordToolEvidence;
  let evidence: ToolEvidenceRow;
  try {
    evidence = await record(deps.pool as never, {
      ...base, request,
      asOf: new Date(fetched.asOf),
      availableAt: new Date(fetched.availableAt),
      source: fetched.source,
      dataVersion: fetched.dataVersion,
      payload,
      gaps: fetched.gaps,
    } as never);
  } catch (error) {
    const stable = stableEvidenceError(error);
    return fail(stable.code, stable.message);
  }

  // 4) 冲突时以数据库已提交的原行为准（可能是并发输家），绝不回传本次价格。
  return { ok: true, payload: payloadFromEvidence(evidence), evidence };
}
