// 05 · 大盘预期与复盘：主 Agent 固定版本执行；概率与差异都由 Agent 输出并校验。
// 服务只做事实装配、校验、正式标记与版本化；不做单指数硬编码分档，也不在失败时降级成正式产物。
import type pg from "pg";
import crypto from "node:crypto";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { marketSubmissionCoverage } from "./submission-service.js";
import { PLAN_NAMESPACE, ensureWorkbenchTasks } from "./registry.js";
import { mainAgentStatus, resolveAgentVersion } from "../agents/service.js";
import { createLlmMarketExecutor } from "./market-executor.js";
import {
  applyMemoryRefutations, memoryRef, recordRecapMemories, selectApplicableMemories,
  type MemoryCandidate, type MemorySource,
} from "../memory/service.js";

export { EXPECTATION_SCHEMA, ENVELOPE_SQL } from "./market-expectation-envelope.js";
import { EXPECTATION_SCHEMA, ENVELOPE_SQL } from "./market-expectation-envelope.js";
/** 产物落库归属：按产物种类落到对应的新任务，不再写已下线的旧大盘任务。 */
export function expectationTaskCodeFor(kind: "postclose" | "preopen" | "recap"): string {
  if (kind === "postclose") return "market_postclose_expectation";
  if (kind === "preopen") return "market_preopen_adjust";
  return "market_postclose_review";
}
export const RULES_VERSION = "expectation-rules-v2";
export { FIVE_INDICES } from "./market-indices.js";
import { FIVE_INDICES, MARKET_FACT_INDICES } from "./market-indices.js";
import {
  freezeMessages, indexHistory, intradayWithVolume, marketBreadth, marketStructure, observationFacts,
  readFrozenMessages, sectorDigest, sentimentBoards,
} from "./market-facts.js";
import {
  FACTS_PACK_KIND, collectPackRefs, factsPackDigest, freezeFactsPack, readFactsPack, type MarketFactsPack,
} from "./market-facts-pack.js";
import { marketCommentaryOf } from "./submission-service.js";

/** A 股统一按北京时间判定时点；不依赖进程本地时区。 */
export const BEIJING_TZ = "Asia/Shanghai";
/** 收盘价就绪时点：15:00 之后当日日线才可当收盘事实。 */
export const CLOSE_AT = "15:00";
/** 开盘时点：盘前版本必须在 09:30 之前执行完成。 */
export const OPEN_AT = "09:30";

export type ScenarioKey = "bull" | "base" | "bear";
export type ExpectationKind = "postclose" | "preopen" | "recap";
/** 产物类别：只有 formal 占正式业务键，演练/迟到/回放各占自己的键。 */
export type ArtifactClass = "formal" | "drill" | "late" | "replay" | "nonformal";
export type MessageStatus = "verified" | "none" | "unverified_only";

/** 情景里的结构化价位：角色固定为开盘假设 / 回踩（B 点区域）/ 失效位。 */
export type PriceLevelRole = "open" | "pullback" | "invalidation";
/** 价位来源：prev_close 是适用日前收；bar_* 是事实日（昨日）的历史结构位，必须带日期。 */
export type PriceLevelSource =
  | "prev_close" | "bar_open" | "bar_low" | "bar_high" | "bar_close" | "custom";

export interface PriceLevelInput {
  label?: string;
  price?: number;
  low?: number;
  high?: number;
  source?: PriceLevelSource;
  source_date?: string;
  note?: string;
  /** 开盘假设的明确方向：只用于和价位符号对齐，不卡幅度大小。 */
  direction?: "平开" | "高开" | "低开";
}

export interface PriceLevel extends PriceLevelInput {
  /** 相对适用日前收的幅度（%）：服务端算，模型不填。 */
  pct?: number;
  pct_low?: number;
  pct_high?: number;
  /**
   * 相对昨日涨幅的回吐比例（%），只在昨日收涨时给出。
   * 这是给模型和界面核对量级的说明，不参与任何拒收判断。
   */
  giveback_pct?: number;
}

export interface ScenarioLevels {
  open?: PriceLevel;
  pullback?: PriceLevel;
  invalidation?: PriceLevel;
}

export interface Scenario {
  key: ScenarioKey;
  label: string;
  probability: number;
  path_hint: string;
  invalidation: string;
  /** 结构化价位：缺省表示这次没有可靠价位，页面回落到正文，不猜。 */
  levels?: ScenarioLevels;
}

export interface IndexFact {
  code: string;
  name: string;
  close: number | null;
  prev_close: number | null;
  high: number | null;
  low: number | null;
  open: number | null;
  return_pct: number | null;
  ref: string;
}

export interface IntradayPoint {
  time: string;
  /** 该段开高低收：判断日内反转、冲高回落要靠它，不能只有收盘价。 */
  open?: number | null;
  high?: number | null;
  low?: number | null;
  close: number;
  /** 该段成交量/成交额：量价配合要靠它，缺段就是缺段，不补 0。 */
  volume?: number | null;
  turnover?: number | null;
  /** 该段的证据引用，模型提交时要能指到具体这一段。 */
  ref?: string;
}

export interface IntradaySegment {
  code: string;
  name: string;
  freq: string;
  points: IntradayPoint[];
}

/** 近一周同口径日线：开高低收、量额、前收与 MA。 */
export interface IndexDailyBar {
  /** 指数代码：显式带上，不靠 ref 反推（ref 以日期结尾，endsWith 会错） */
  code: string;
  name: string;
  date: string;
  open: number | null;
  high: number | null;
  low: number | null;
  close: number | null;
  prev_close: number | null;
  /** 源日线原始 prev_close；为空表示源没给，不能用上一条可见行回填。 */
  prev_close_raw?: number | null;
  /** 前收来源：source=源列；previous_open=交易日历精确上一开市日收盘；null=都取不到。 */
  prev_close_source?: "source" | "previous_open" | null;
  /** 前收所属交易日；只有已知才给，缺前收时为 null。 */
  prev_close_date?: string | null;
  /** 该行实际入库时间；用于判定是否属于事后补数。 */
  fetched_at?: string | null;
  return_pct: number | null;
  volume: number | null;
  turnover: number | null;
  ma5: number | null;
  ma10: number | null;
  ma20: number | null;
  ma60: number | null;
  ref: string;
}

/** 市场广度：分母是可比母集，缺数单独计数，不拿指数涨跌代替。 */
export interface MarketBreadth {
  date: string;
  advancers: number;
  decliners: number;
  flat: number;
  comparable: number;
  missing: number;
  median_return_pct: number | null;
  up_over_3pct: number;
  down_over_3pct: number;
  note: string;
  /** 当日有日线的样本数（含前收不足）。 */
  today_total?: number;
  /** 前收不足：缺前收行 / 截止后才可得 / 前收价格无效，分开计。 */
  prev_missing?: number;
  prev_late?: number;
  prev_invalid?: number;
  /** 可信母集（在册 A 股、不含北交所）；拿不到就是 null，不给比例。 */
  universe?: number | null;
  universe_comparable?: number | null;
  coverage_ratio?: number | null;
  /** 数据版本的实际可得时刻（抓取时间）；没有就 null，不拿截止冒充。 */
  source_available_at?: { earliest: string; latest: string } | null;
}

/** 当日市场结构：只有完整采集且确无记录才算 0，未采到就是缺。 */
export interface MarketStructureSummary {
  date: string;
  datasets: Array<{ dataset: string; status: string; rows: number | null }>;
  limit_up: number | null;
  limit_down: number | null;
  limit_break: number | null;
  ladder: Record<string, number> | null;
  note: string;
}

/** 全量板块最新日线紧凑行：用于判断轮动，不是选股结论。 */
export interface SectorDigestRow {
  code: string;
  name: string;
  type: "industry" | "concept";
  ret_1d: number | null;
  rel_1d: number | null;
  advance_ratio: number | null;
  ret_5d?: number | null;
  ret_20d?: number | null;
  rel_5d?: number | null;
  rel_20d?: number | null;
  comparable?: number;
  members?: number;
  turnover_ratio?: number | null;
  turnover_coverage?: { known: number; expected: number; prior_days: number };
  coverage: string;
  /** 当日板块日 K：判断轮动用，缺 K 就是 null。 */
  open?: number | null;
  high?: number | null;
  low?: number | null;
  close?: number | null;
  volume?: number | null;
  turnover?: number | null;
  /** 短证据引用，模型可回查到具体板块与日期。 */
  ref?: string;
}

/** 盘面解读：一次运行只交一份，正文 + 证据 + 反证 + 改判条件 + 缺项。 */
export interface MarketCommentary {
  summary: string;
  findings: Array<{
    title: string;
    detail: string;
    evidence_refs: string[];
    counter?: string | null;
  }>;
  invalidation: string;
  gaps: string[];
}

export interface MessageEvidence {
  title: string;
  source: string | null;
  url: string | null;
  published_at: string | null;
  fetched_at: string | null;
  ref: string;
  summary?: string;
  facts?: string;
  direction?: string;
  scope?: string;
  expired?: boolean;
}

/** 一次运行冻结的输入快照：同一份事实既交给执行器，也原样落库。 */
export interface FactsSnapshot {
  captured_at: string;
  digest: string;
  facts: IndexFact[];
  intraday: IntradaySegment[];
  /** 盘面解读用的事实包：近一周日线、广度、结构、板块紧凑行。 */
  history: IndexDailyBar[][];
  index_series?: IndexDailyBar[][];
  observation_facts: IndexFact[];
  sentiment: import("./market-sentiment.js").SentimentTrend | null;
  intraday_digest: import("./market-structure-levels.js").IntradayDigest[];
  market_turnover: number | null;
  breadth_history: import("./market-structure-levels.js").BreadthDayPoint[];
  structure_levels: import("./market-structure-levels.js").StructureLevels[];
  breadth: MarketBreadth | null;
  structure: MarketStructureSummary | null;
  sectors: SectorDigestRow[];
  complete: boolean;
  missing: string[];
}

export interface MarketAgentRun {
  /** intraday 只用于盘中推演：不参与正式发布、不写预期版本。 */
  kind: ExpectationKind | "intraday";
  /** 近一周同口径日线（五个核心指数）：量价与 MA 的解释基础。 */
  history?: IndexDailyBar[][];
  index_series?: IndexDailyBar[][];
  breadth?: MarketBreadth | null;
  structure?: MarketStructureSummary | null;
  /** 全量行业与概念板块的最新日线紧凑行。 */
  sectors?: SectorDigestRow[];
  /** P0：分时摘要（OHLC+量额、高低时段、早午盘额、30m 指标）。 */
  intraday_digest?: import("./market-structure-levels.js").IntradayDigest[];
  /** P0：全市场不重复口径总成交额与近五开市日广度序列。 */
  market_turnover?: number | null;
  breadth_history?: import("./market-structure-levels.js").BreadthDayPoint[];
  /** P0：确定性结构位（前高/低、连续放量区、观察位、MA）。 */
  structure_levels?: import("./market-structure-levels.js").StructureLevels[];
  /** 本次事实包的冻结截止：只读下钻按它取数，历史回放不读更晚数据。 */
  facts_pack_cutoff?: string | null;
  /** 观察指数（上证50/中证500/深证成指）：只作风格参照，不参与正式回执与五指数门槛。 */
  observation_facts?: IndexFact[];
  /** P2：近三日情绪（涨停/跌停/炸板、梯队、最高板与逐标的晋级率）。 */
  sentiment?: import("./market-sentiment.js").SentimentTrend | null;
  date: string;
  plan_date: string;
  for_date: string | null;
  /** 本次输入冻结时点（北京时间语义的绝对时刻）。 */
  now: string;
  agent: {
    id: string; version_id: string; version_no: number; model_id: string | null;
    prompt_content: string; prompt_sha256: string; tools: string[];
    model_key: string | null; model_snapshot: Record<string, unknown> | null;
  };
  facts: IndexFact[];
  intraday: IntradaySegment[];
  recap: { count: number; texts: string[] };
  messages: MessageEvidence[];
  message_status: MessageStatus | null;
  unverified_messages: number;
  messages_degraded?: boolean;
  /** 本次注入的有效记忆（只有 active 且未过期的正式记忆）。 */
  memories: Array<{ id: string; title: string; scope: string; content: string; evidence: string; memory_version: number; last_verified_at: string }>;
  /** 基线版本：整体情景 + 逐指数情景（有就带，盘前要用逐指数的上一版点位对照）。 */
  previous?: {
    version_id: string;
    scenarios: Scenario[];
    indices?: Array<{ index_code: string; trend_summary: string; scenarios: Scenario[] }>;
  } | null;
  /** 复盘对照的两版：上一开市日盘后 + 目标日盘前；盘前缺失时 preopen=null 并在输入里明示。 */
  previous_versions?: Array<{
    kind: "postclose" | "preopen";
    version_id: string;
    target_date: string;
    scenarios: Scenario[];
    indices?: Array<{ index_code: string; trend_summary: string; scenarios: Scenario[] }>;
    artifact_class: string;
    formal: boolean;
  }>;
  /** 运行器绑定的 run/branch：提交工具据此落库，模型不能自己指定。 */
  run?: { run_id: string; branch_id: string };
  /** 本次运行已接受的回执（续跑/重启用）：带进循环，不让模型重做已交部分。 */
  received_receipts?: Array<{
    submission_id: string; run_id: string; branch_id: string; stage: string;
    schema_version: string; version_no: number; digest: string; reused: boolean;
    index_code?: string | null;
  }>;
  /** 已保存的盘面解读：续跑时回带全文与证据，第二段接着用，不重写。 */
  existing_commentary?: MarketCommentary | null;
  /**
   * 没有提交工具的任务（如盘后复盘）的运行上下文：
   * 用它把联网查证与 Token/时间线记到本次运行，但不挂大盘提交工具。
   */
  run_context?: { run_id: string; branch_id: string; attempt: number | null };
  /** 已收到回执的指数与仍缺的指数：续跑只补缺项。 */
  received_indexes?: string[];
  missing_indexes?: string[];
}


/**
 * 给情景的结构化价位补上「相对适用日前收」的幅度。
 * 模型只填数字，幅度一律服务端算；没有事实或用不上就原样返回，不改写模型给的正文。
 */
export function attachLevelPcts(scenarios: Scenario[] | undefined, fact: IndexFact | undefined): Scenario[] | undefined {
  if (!scenarios || !fact || fact.close === null) return scenarios;
  const baseline = fact.close;
  return scenarios.map((scenario) => {
    if (!scenario.levels) return scenario;
    const levels: NonNullable<Scenario["levels"]> = {};
    for (const role of ["open", "pullback", "invalidation"] as const) {
      const level = scenario.levels[role];
      if (!level) continue;
      const pct = (value: unknown) => {
        const n = Number(value), b = baseline;
        return Number.isFinite(n) && b > 0 ? Math.round(((n - b) / b) * 10000) / 100 : undefined;
      };
      const price = Number(level.price), low = Number(level.low), high = Number(level.high);
      // 没有数字的价位对页面没用，直接丢掉，别留空壳
      if (![level.price, level.low, level.high].some((v) => typeof v === "number" && Number.isFinite(v))) continue;
      // 回吐比例：昨日确实收涨才算，纯粹给核对量级用，不卡任何判定
      const gain = fact.prev_close !== null && Number.isFinite(fact.prev_close) && baseline > fact.prev_close
        ? baseline - fact.prev_close : null;
      const back = (value: unknown) => {
        const n = Number(value);
        if (gain === null || !Number.isFinite(n)) return undefined;
        return Math.round(((baseline - n) / gain) * 10000) / 100;
      };
      const anchor = Number.isFinite(price) ? price : Number.isFinite(low) ? low : high;
      const giveback = back(anchor);
      levels[role] = {
        ...level,
        ...(Number.isFinite(price) ? { pct: pct(price) } : {}),
        ...(Number.isFinite(low) ? { pct_low: pct(low) } : {}),
        ...(Number.isFinite(high) ? { pct_high: pct(high) } : {}),
        ...(giveback === undefined ? {} : { giveback_pct: giveback }),
      };
    }
    return { ...scenario, levels: Object.keys(levels).length > 0 ? levels : undefined };
  });
}

/** 按指数找到它的事实，再补幅度；没有该指数事实就原样返回。 */
export function attachLevelsForIndex(facts: IndexFact[], indexCode: string, scenarios: Scenario[]): Scenario[] {
  const fact = facts.find((item) => item.code === indexCode);
  return attachLevelPcts(scenarios, fact) ?? scenarios;
}

function branchOf(agent: MarketAgentRun["agent"]): string {
  return `agent:${agent.id}`;
}

/** 本次运行已接受的提交回执（盘面 + 逐指数），供续跑种入工具循环。 */
export async function submissionReceiptsOf(
  db: pg.Pool,
  runId: string,
  scope: { branchId?: string | null; agentVersionId?: string | null; agentBranchId?: string | null } = {},
): Promise<NonNullable<MarketAgentRun["received_receipts"]>> {
  const { rows } = await db.query<{
    submission_id: string; run_id: string; branch_id: string; stage: string;
    schema_version: string; version_no: number; digest: string; index_code: string | null;
  }>(
    `SELECT id::text AS submission_id, run_id::text, branch_id, stage, schema_version, version_no, digest,
            content->>'index_code' AS index_code
       FROM task_submission
      WHERE run_id = $1::bigint
        AND ((stage = 'market_commentary' AND ($2::text IS NULL OR branch_id = $2)
            AND ($3::text IS NULL OR agent_version_id = $3::bigint)
            AND ($4::text IS NULL OR agent_branch_id = $4))
          OR (stage = 'market_conclusion'
            AND ($3::text IS NULL OR agent_version_id = $3::bigint)
            AND ($4::text IS NULL OR agent_branch_id = $4)))
      ORDER BY id`,
    [runId, scope.branchId ?? null, scope.agentVersionId ?? null, scope.agentBranchId ?? null],
  );
  return rows.map((row) => ({ ...row, reused: false }));
}

/** 读取本次运行已接受的大盘提交内容。 */
export async function submissionContents(
  db: Pick<pg.Pool, "query">,
  runId: string,
  scope: { branchId?: string | null; agentVersionId?: string | null; agentBranchId?: string | null } = {},
): Promise<Array<{ submission_id: string; content: unknown }>> {
  const { rows } = await db.query<{ id: string; content: unknown }>(
    `SELECT id::text, content FROM task_submission
      WHERE run_id = $1::bigint AND stage = 'market_conclusion'
        AND ($2::text IS NULL OR agent_version_id = $2::bigint)
        AND ($3::text IS NULL OR agent_branch_id = $3) ORDER BY id`,
    [runId, scope.agentVersionId ?? null, scope.agentBranchId ?? null]);
  return rows.map((row) => ({ submission_id: row.id, content: row.content }));
}

export interface MarketAgentOutput {
  /** 产出方：模型还是隔离替身。替身一律不能挂正式。 */
  generator: "model" | "stub";
  scenarios?: Scenario[];
  decision?: "maintain" | "adjust";
  adjust_reason?: string;
  deviations?: string[];
  gaps?: string[];
  memory_candidates?: MemoryCandidate[];
  /** 本次实际查到的公开来源（服务端按工具返回写入，模型自填网址不入账）。 */
  web_evidence?: import("./web-evidence.js").WebEvidence | null;
  rationale: string;
}

/** 冻结身份输入：由运行快照解析而来，执行器不得回退到当前绑定。 */
export interface FrozenIdentityInput {
  agent_id: string; agent_version_id: string; version_no: number;
  prompt_content: string | null; prompt_sha256: string | null;
  model_id: string | null; model_snapshot: Record<string, unknown> | null; tools: string[];
}

export type MarketAgentExecutor = ((run: MarketAgentRun) => Promise<MarketAgentOutput>) & {
  /** 执行器自称的产出方；服务端校验不得与输出声明不一致。 */
  generator: "model" | "stub";
};

export interface ExpectationEnvelope {
  schema: typeof EXPECTATION_SCHEMA;
  /** 本次复盘/预期实际联网查到的公开来源（服务端写入，回放不写）。 */
  web_evidence?: import("./web-evidence.js").WebEvidence | null;
  namespace: string;
  output_type: string;
  kind: ExpectationKind;
  artifact_class: ArtifactClass;
  version_id: string;
  business_key: string;
  target_date: string;
  plan_date: string;
  for_date: string | null;
  agent: {
    id: string; version_id: string; version_no: number; model_id: string | null;
    prompt_sha256: string; prompt_chars: number; tools: string[];
    model_snapshot: Record<string, unknown> | null;
  };
  rules_version: string;
  generator: "model" | "stub";
  scenarios: Scenario[];
  /** 按指数分别保存的当日走势与三情景；旧版本没有这个字段，按原版本回读。 */
  indices?: Array<{ index_code: string; trend_summary: string; scenarios: Scenario[] }>;
  /** 盘后盘面解读：同一次运行的第一段提交；旧产物没有这个字段。 */
  commentary?: MarketCommentary | null;
  /** 提交完整性：四个指数都收到回执才算完整正式版。 */
  submissions?: { received: string[]; missing: string[]; complete: boolean };
  facts: IndexFact[];
  intraday: IntradaySegment[];
  snapshot: { captured_at: string; digest: string; complete: boolean; missing: string[] };
  evidence: string[];
  messages: MessageEvidence[];
  message_status: MessageStatus | null;
  unverified_messages: number;
  recap_refs: Array<{ day: string; text: string }>;
  decision: "maintain" | "adjust" | null;
  adjust_diff: string | null;
  /** 盘前调整原因：decision=adjust 时由提交回执带出，缺了就没有可核依据。 */
  adjust_reason?: string | null;
  deviations: string[];
  gaps: string[];
  /** 缺正式盘后基线的盘面复盘。 */
  postclose_baseline_missing?: boolean;
  memory_candidates: Array<MemoryCandidate & { status: "review_required" | "active"; reason: string | null }>;
  memory_applied: Array<{ id: string; version: number; title: string; sha8: string }>;
  /** 复盘对照过的版本清单：盘后 + 盘前（缺盘前就只有一条），用于回查当次对照了哪些快照。 */
  previous_versions?: Array<{ kind: "postclose" | "preopen"; version_id: string; target_date: string }>;
  /** 反例核实结果（只对正式复盘）：verified 只暂停引用，pending 只进待核建议。 */
  memory_refutations?: Array<{
    memory_id: string; verdict: "verified" | "pending"; reason: string | null;
    refuted_by_ref: string | null; pending_ref: string | null;
  }>;
  formal: boolean;
  non_formal_reason: string | null;
  late: boolean;
  created_at: string;
}

const SCENARIO_LABEL: Record<ScenarioKey, string> = { bull: "偏强", base: "震荡", bear: "偏弱" };

/** Agent 输出的三档必须齐全、概率非负且合计 100（容差 0.1）。 */
export function validateScenarios(input: Scenario[] | undefined): { ok: true; scenarios: Scenario[] } | { ok: false; reason: string } {
  if (!Array.isArray(input) || input.length !== 3) return { ok: false, reason: "情景必须恰好三档" };
  const keys = input.map((item) => item.key).sort().join(",");
  if (keys !== "base,bear,bull") return { ok: false, reason: "情景键必须是 bull/base/bear" };
  const bad = input.find((item) => !Number.isFinite(item.probability) || item.probability < 0 || item.probability > 100);
  if (bad) return { ok: false, reason: `概率非法：${bad.key}=${String(bad.probability)}` };
  const total = Math.round(input.reduce((sum, item) => sum + item.probability, 0) * 10) / 10;
  if (Math.abs(total - 100) > 0.1) return { ok: false, reason: `三档概率合计 ${total}，不是 100` };
  const empty = input.find((item) => !item.path_hint?.trim() || !item.invalidation?.trim());
  if (empty) return { ok: false, reason: `情景 ${empty.key} 缺少路径或失效条件` };
  return { ok: true, scenarios: input.map((item) => ({ ...item, label: item.label || SCENARIO_LABEL[item.key] })) };
}

/** 复盘差异：Agent 必须写清阶段差异，缺项由服务补充，不得输出评分。 */
export function validateDeviations(input: string[] | undefined): { ok: true; deviations: string[] } | { ok: false; reason: string } {
  if (!Array.isArray(input) || input.filter((item) => item.trim().length > 0).length === 0) {
    return { ok: false, reason: "复盘缺少差异说明" };
  }
  const banned = /命中率|胜率|准确率|得分|打分/u;
  if (input.some((item) => banned.test(item))) {
    return { ok: false, reason: "复盘输出不得包含胜负或准确率评分" };
  }
  return { ok: true, deviations: input.map((item) => item.trim()).filter(Boolean) };
}

/** 五指数当日路径：有分时优先分时，否则只按日线并明确覆盖范围。 */
export function computeIndexPaths(facts: IndexFact[], intraday: IntradaySegment[]): Array<{
  code: string; name: string; open: number | null; close: number | null;
  high: number | null; low: number | null; return_pct: number | null;
  path_note: string;
}> {
  return FIVE_INDICES.map((item) => {
    const fact = facts.find((candidate) => candidate.code === item.code);
    const segment = intraday.find((candidate) => candidate.code === item.code);
    const close = fact?.close ?? null;
    const prev = fact?.prev_close ?? null;
    const ret = close !== null && prev !== null && prev > 0 ? Math.round((close / prev - 1) * 10000) / 100 : null;
    const pathNote = close === null
      ? "缺日线，无法描述当日路径"
      : segment && segment.points.length > 0
        ? `${segment.freq} ${segment.points.length} 个时点：${segment.points.map((point) => `${point.time.slice(11, 16)}=${point.close}`).join(" → ")}`
        : "仅有日线：开高低收可用，无分时路径";
    return { code: item.code, name: item.name, open: fact?.open ?? null, close, high: fact?.high ?? null, low: fact?.low ?? null, return_pct: ret, path_note: pathNote };
  });
}

function beijingToday(now: Date): string {
  return new Intl.DateTimeFormat("en-CA", { timeZone: BEIJING_TZ, year: "numeric", month: "2-digit", day: "2-digit" }).format(now);
}

/** 北京时间的绝对时刻（ISO 串）。所有时点判断都走这里，不用进程时区。 */
function beijingInstant(date: string, hhmm: string): number {
  return Date.parse(`${date}T${hhmm}:00+08:00`);
}

/** 五指数当日日线是否齐备（开高低收+前收，缺一即不齐）。 */
export function missingIndexFacts(facts: IndexFact[]): string[] {
  const missing: string[] = [];
  for (const item of FIVE_INDICES) {
    const fact = facts.find((candidate) => candidate.code === item.code);
    if (!fact) { missing.push(`${item.name} 无记录`); continue; }
    const empty = (["open", "high", "low", "close", "prev_close"] as const).filter((field) => fact[field] === null);
    if (empty.length > 0) missing.push(`${item.name} 缺 ${empty.join("/")}`);
  }
  return missing;
}

/** 快照摘要：一次运行里交给执行器与落库的事实必须完全一致。 */
export function snapshotDigest(
  facts: IndexFact[],
  intraday: IntradaySegment[],
  extra: { history?: unknown; breadth?: unknown; structure?: unknown; sectors?: unknown } = {},
): string {
  // 摘要要覆盖整包事实：只算旧两样的话，广度/结构/板块晚到也看不出来
  return crypto.createHash("sha256")
    .update(JSON.stringify({ facts, intraday, ...extra }))
    .digest("hex").slice(0, 16);
}

/**
 * 产物类别：只有正式判定通过才占正式业务键。
 * 演练（替身）、迟到、回放、当日条件不满足各占自己的键——
 * 否则一次演练或一次缺数的当日尝试会把当天正式键占掉，补齐数据后再也生成不出正式版。
 */
/**
 * 运行用途：normal（正式运行）/ simulation（显式模拟）/ unknown（旧运行或缺标记）。
 * 未知用途允许回读，但不得据此新增正式产物、入池或记忆。
 */
export type RunPurpose = "normal" | "simulation" | "unknown";

export async function runPurposeOf(
  db: Pick<pg.Pool, "query">,
  runId: string | undefined,
): Promise<RunPurpose> {
  if (!runId) return "unknown";
  const row = (await db.query<{ purpose: string | null; simulation: unknown }>(
    `SELECT run_snapshot->>'purpose' AS purpose, run_snapshot->'simulation' AS simulation
       FROM job_run WHERE id = $1::bigint`, [runId])).rows[0];
  if (!row) return "unknown";
  if (row.purpose === "normal" || row.purpose === "simulation") return row.purpose;
  if (row.simulation === true) return "simulation";
  if (row.simulation === false) return "normal";
  return "unknown";
}

/** 模拟运行（WORKBENCH_SIMULATION=1）：真实模型产出，但不占正式业务键、不进基线/记忆。 */
export function simulationRun(): boolean {
  return process.env.WORKBENCH_SIMULATION === "1";
}

export function classifyArtifact(input: {
  generator: "model" | "stub";
  kind: ExpectationKind;
  date: string;
  now: Date;
  late: boolean;
  formal: boolean;
  /** 运行用途：模拟单独归 drill；用途未知归 nonformal，不进正式键。 */
  purpose?: RunPurpose;
}): ArtifactClass {
  if (input.formal) return "formal";
  if (input.purpose === "simulation") return "drill";
  if (input.generator !== "model") return "drill";
  if (input.kind === "preopen" && input.late) return "late";
  if (input.date !== beijingToday(input.now)) return "replay";
  return "nonformal";
}

export function businessKey(kind: ExpectationKind, date: string, artifactClass: ArtifactClass): string {
  return `expectation:${kind}:${date}:${artifactClass}`;
}

/**
 * 版本键：同一天同一类的每次「成功发布」各成一条，旧的仍可直链回看。
 * 去重与并发保护仍在（同一个运行的键唯一，重复发布复用自己那条），
 * 去掉的是"首版占住业务键、后版永远进不来"的锁。
 * 没有运行号时（历史路径/脚本）退化为单键，保持原行为。
 */
export function versionedBusinessKey(
  kind: ExpectationKind, date: string, artifactClass: ArtifactClass, runId?: string | null,
): string {
  const base = businessKey(kind, date, artifactClass);
  return runId ? `${base}:run:${runId}` : base;
}

/** 目标交易日是否已收盘（收盘事实就绪的前提）。 */
export function dayClosed(date: string, now: Date): boolean {
  const today = beijingToday(now);
  if (date < today) return true;
  if (date > today) return false;
  return now.getTime() >= beijingInstant(date, CLOSE_AT);
}

/**
 * 正式判定：逐 kind 给条件，不共用一套兜底。
 * - 盘后/复盘：模型产出 + 当日生成 + 已收盘 + 五指数事实齐备（不是只看沪深300非空）。
 * - 盘前：模型产出 + 严格早于 09:30 执行完成 + 所基于的前日盘后版是正式版 + 盘前事实齐备；
 *   明确不要求、也不读取目标日收盘。
 */
export function judgeFormal(input: {
  kind: ExpectationKind;
  generator: "model" | "stub";
  date: string;
  now: Date;
  late: boolean;
  facts: IndexFact[];
  baseFormal?: boolean;
  /** 本次运行用途（来自 run_snapshot，不看进程环境）。 */
  purpose?: RunPurpose;
}): { formal: boolean; reason: string | null } {
  if (input.purpose === "simulation" || simulationRun()) return { formal: false, reason: "模拟运行产出，不计正式" };
  if (input.purpose === "unknown") return { formal: false, reason: "运行用途未知（缺用途标记），不得新增正式产物" };
  if (input.generator !== "model") return { formal: false, reason: "隔离替身产出，不计正式" };
  const today = beijingToday(input.now);
  if (input.date !== today) {
    return { formal: false, reason: `非当日生成（目标日 ${input.date}，今天 ${today}），按回放处理` };
  }
  const missing = missingIndexFacts(input.facts);
  if (input.kind === "preopen") {
    if (input.late) return { formal: false, reason: "执行完成不早于 09:30 开盘，标非正式" };
    if (input.baseFormal !== true) return { formal: false, reason: "所基于的盘后版本不是正式版" };
    if (missing.length > 0) return { formal: false, reason: `前日事实不齐：${missing.join("、")}` };
    return { formal: true, reason: null };
  }
  if (!dayClosed(input.date, input.now)) {
    return { formal: false, reason: `当日 ${input.date} 未到收盘（${CLOSE_AT}），收盘事实未就绪` };
  }
  if (missing.length > 0) return { formal: false, reason: `五指数事实不齐：${missing.join("、")}` };
  return { formal: true, reason: null };
}

/**
 * 盘前消息的可纳入口径（与 SQL 同规则，纯函数便于验证）：
 * 出处非空、有发布时间、发布与抓取都不晚于截止时点、未过期，且发布日在目标日或其前 3 天内（北京日期）。
 */
export function isPreopenMessageAcceptable(
  row: {
    source_name: string | null;
    source_url: string | null;
    published_at: string | null;
    fetched_at: string | null;
    expires_at?: string | null;
  },
  cutoffMs: number,
  dateValue: string,
): boolean {
  if (!row.source_name || row.source_name.trim().length === 0) return false;
  if (!row.source_url || row.source_url.trim().length === 0) return false;
  if (!row.published_at) return false;
  const published = Date.parse(row.published_at);
  if (!Number.isFinite(published) || published > cutoffMs) return false;
  if (row.fetched_at) {
    const fetched = Date.parse(row.fetched_at);
    if (!Number.isFinite(fetched) || fetched > cutoffMs) return false;
  }
  if (row.expires_at) {
    const expires = Date.parse(row.expires_at);
    if (Number.isFinite(expires) && expires <= cutoffMs) return false;
  }
  const publishedDay = new Intl.DateTimeFormat("en-CA", { timeZone: BEIJING_TZ, year: "numeric", month: "2-digit", day: "2-digit" }).format(new Date(published));
  const floor = new Date(Date.parse(`${dateValue}T00:00:00+08:00`) - 3 * 86400_000);
  return publishedDay <= dateValue && publishedDay >= new Intl.DateTimeFormat("en-CA", { timeZone: BEIJING_TZ, year: "numeric", month: "2-digit", day: "2-digit" }).format(floor);
}

/** 盘前消息状态：没有可核消息与有消息但未核必须区分。 */
export function classifyMessages(verified: number, unverified: number): MessageStatus {
  if (verified > 0) return "verified";
  return unverified > 0 ? "unverified_only" : "none";
}

async function assertOpenDay(db: pg.Pool, dateValue: string): Promise<void> {
  const { rows } = await db.query<{ is_open: boolean }>("SELECT is_open FROM market_trading_day WHERE trade_date = $1::date", [dateValue]);
  if (!rows[0]) throw new ApiError(409, "NO_CALENDAR", `${dateValue} 不在交易日历`);
  if (!rows[0].is_open) throw new ApiError(409, "MARKET_CLOSED", `${dateValue} 休市，不生成大盘产物`);
}

export async function nextOpenDay(db: pg.Pool, dateValue: string): Promise<string | null> {
  const { rows } = await db.query<{ date: string | null }>(
    "SELECT min(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date > $1::date", [dateValue]);
  return rows[0]?.date ?? null;
}

export async function prevOpenDay(db: pg.Pool, dateValue: string): Promise<string | null> {
  const { rows } = await db.query<{ date: string | null }>(
    "SELECT max(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date < $1::date", [dateValue]);
  return rows[0]?.date ?? null;
}

/**
 * 执行身份：有冻结身份就必须用冻结的，不再解析当前绑定；
 * 摘要对不上直接拒绝，避免拿新提示词跑旧运行。
 */
async function agentIdentity(db: pg.Pool, frozen?: FrozenIdentityInput): Promise<MarketAgentRun["agent"]> {
  if (frozen) {
    const prompt = frozen.prompt_content ?? "";
    const digest = crypto.createHash("sha256").update(prompt).digest("hex");
    if (frozen.prompt_sha256 && frozen.prompt_sha256 !== digest) {
      throw new ApiError(409, "FROZEN_PROMPT_MISMATCH", "冻结提示词与版本内容不一致，拒绝执行");
    }
    return {
      id: frozen.agent_id,
      version_id: frozen.agent_version_id,
      version_no: frozen.version_no,
      model_id: frozen.model_id,
      prompt_content: prompt,
      prompt_sha256: digest,
      tools: frozen.tools,
      model_key: (frozen.model_snapshot as { model_key?: string } | null)?.model_key ?? null,
      model_snapshot: frozen.model_snapshot,
    };
  }
  const status = await mainAgentStatus(db);
  if (!status.agent) throw new ApiError(409, "MAIN_AGENT_MISSING", "未指定全局主 Agent，不能生成大盘产物");
  if (!status.available) throw new ApiError(409, "MAIN_AGENT_UNAVAILABLE", `主 Agent 不可用：${status.reasons.join("、")}；不会静默换人`);
  const version = await resolveAgentVersion(db, status.agent.id);
  const prompt = version.prompt_content ?? "";
  return {
    id: version.agent_id, version_id: version.agent_version_id, version_no: version.version_no,
    model_id: version.model_id,
    prompt_content: prompt,
    prompt_sha256: crypto.createHash("sha256").update(prompt).digest("hex"),
    tools: version.tools,
    model_key: (version.model_snapshot as { model_key?: string } | null)?.model_key ?? null,
    model_snapshot: version.model_snapshot,
  };
}

async function indexFacts(db: pg.Pool, dates: string[], cutoff?: string): Promise<IndexFact[]> {
  const facts: IndexFact[] = [];
  for (const item of FIVE_INDICES) {
    const current = await db.query<{ open: number; high: number; low: number; close: number; prev_close: number | null }>(
      `SELECT b.open::float8, b.high::float8, b.low::float8, b.close::float8, b.prev_close::float8 AS prev_close
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date
          ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}`,
      cutoff ? [item.code, dates[0], cutoff] : [item.code, dates[0]],
    );
    const prev = dates[1]
      ? await db.query<{ close: number }>(
          `SELECT b.close::float8 FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
            WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date
              ${cutoff ? "AND b.fetched_at <= $3::timestamptz" : ""}`,
          cutoff ? [item.code, dates[1], cutoff] : [item.code, dates[1]],
        )
      : { rows: [] as Array<{ close: number }> };
    const bar = current.rows[0];
    const prevClose = bar?.prev_close ?? prev.rows[0]?.close ?? null;
    facts.push({
      code: item.code, name: item.name,
      open: bar?.open ?? null, high: bar?.high ?? null, low: bar?.low ?? null, close: bar?.close ?? null,
      prev_close: prevClose,
      return_pct: bar && prevClose !== null && prevClose > 0 ? Math.round((bar.close / prevClose - 1) * 10000) / 100 : null,
      ref: `market_bar:${item.code}:${dates[0]}`,
    });
  }
  return facts;
}

/** 优先读已有分时存量（30m/60m），没有就返回空数组，由调用方标明只日线。 */
async function intradaySegments(db: pg.Pool, dateValue: string): Promise<IntradaySegment[]> {
  const segments: IntradaySegment[] = [];
  for (const item of FIVE_INDICES) {
    const { rows } = await db.query<{ freq: string; bar_time: string; close: number }>(
      `SELECT b.freq, to_char(b.bar_time AT TIME ZONE $3, 'YYYY-MM-DD HH24:MI') AS bar_time, b.close::float8
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.bar_date = $2::date AND b.freq IN ('30m', '60m')
        ORDER BY b.freq, b.bar_time`,
      [item.code, dateValue, BEIJING_TZ],
    );
    if (rows.length === 0) continue;
    segments.push({
      code: item.code, name: item.name, freq: rows[0]!.freq,
      points: rows.map((row) => ({ time: row.bar_time, close: row.close })),
    });
  }
  return segments;
}

/** 近三日情绪：按本次冻结截止取数，缺项在结果里。 */
async function sentimentTrendOf(
  db: pg.Pool, dateValue: string, cutoffAt: string,
): Promise<FactsSnapshot["sentiment"]> {
  const { sentimentTrend } = await import("./market-sentiment.js");
  return sentimentTrend(db, dateValue, 3, cutoffAt).catch(() => null);
}

/** 一次装配：执行器与落库用的是同一个对象，不允许二次查询产生两套事实。 */
export async function buildSnapshot(
  db: pg.Pool,
  dates: string[],
  intradayDate: string | null,
  now: Date,
  options: { commentaryPack?: boolean; runId?: string } = {},
): Promise<FactsSnapshot> {
  // 盘后整包：每个运行只冻结一次，重试直接回读，晚到数据不改已冻结的事实
  if (intradayDate && options.commentaryPack && options.runId) {
    const frozen = await readFactsPack(db, options.runId);
    if (frozen) {
      return {
        captured_at: frozen.captured_at,
        digest: frozen.digest,
        facts: frozen.facts, intraday: frozen.intraday,
        index_series: frozen.index_series,
        history: frozen.history, breadth: frozen.breadth, structure: frozen.structure, sectors: frozen.sectors,
        observation_facts: frozen.observation_facts ?? [],
        sentiment: (frozen as { sentiment?: FactsSnapshot["sentiment"] }).sentiment ?? null,
        intraday_digest: frozen.intraday_digest ?? [],
        market_turnover: frozen.market_turnover ?? null,
        breadth_history: frozen.breadth_history ?? [],
        structure_levels: frozen.structure_levels ?? [],
        complete: missingIndexFacts(frozen.facts).length === 0, missing: frozen.missing,
      };
    }
  }
  const cutoffAt = now.toISOString();
  let sectors: SectorDigestRow[] = [];
  const facts = await indexFacts(db, dates, cutoffAt);
  const intraday = intradayDate
    ? (options.commentaryPack
      ? await intradayWithVolume(db, intradayDate, BEIJING_TZ, cutoffAt)
      : await intradaySegments(db, intradayDate))
    : [];
  const missing = missingIndexFacts(facts);
  // 盘后预期和复盘共用完整盘面事实。
  const [history, breadth, structure, sectorsBase] = intradayDate && options.commentaryPack
    ? await Promise.all([
      indexHistory(db, intradayDate, cutoffAt).catch(() => [] as IndexDailyBar[][]),
      marketBreadth(db, intradayDate, cutoffAt).catch(() => null),
      marketStructure(db, intradayDate, cutoffAt).catch(() => null),
      sectorDigest(db, intradayDate, cutoffAt).catch(() => [] as SectorDigestRow[]),
    ])
    : [[], null, null, []];
  // 情绪类板块是 special 类型，不在行业/概念摘要里，单独取并合并（分类仍按名称规则）
  sectors = sectorsBase;
  // P0：服务端确定性计算分时指标、市场总额与广度序列、结构位
  let intradayDigest: FactsSnapshot["intraday_digest"] = [];
  let turnoverTotal: number | null = null;
  let breadthSeries: FactsSnapshot["breadth_history"] = [];
  let levels: FactsSnapshot["structure_levels"] = [];
  let indexSeries: IndexDailyBar[][] = [];
  let observation: IndexFact[] = [];
  let sentimentTrend: FactsSnapshot["sentiment"] = null;
  if (intradayDate && options.commentaryPack) {
    const [{ buildIntradayDigest, marketTurnover, breadthHistory, extractStructureLevels, indexStructureBars }] =
      [await import("./market-structure-levels.js")];
    intradayDigest = await Promise.all(intraday.map((segment) =>
      buildIntradayDigest(db, segment, { date: intradayDate, timezone: BEIJING_TZ, cutoff: cutoffAt })
        .catch(() => null))).then((rows) => rows.filter((row): row is NonNullable<typeof row> => row !== null));
    turnoverTotal = await marketTurnover(db, intradayDate, cutoffAt).catch(() => null);
    breadthSeries = await breadthHistory(db, intradayDate, 5, cutoffAt).catch(() => []);
    const sentiment = await sentimentBoards(db, intradayDate, cutoffAt).catch(() => [] as SectorDigestRow[]);
    sectors = [...sectorsBase, ...sentiment];
    observation = await observationFacts(db, intradayDate, cutoffAt).catch(() => []);
    sentimentTrend = await sentimentTrendOf(db, intradayDate, cutoffAt).catch(() => null);
    indexSeries = await indexStructureBars(db, intradayDate, 120, cutoffAt, MARKET_FACT_INDICES).catch(() => []);
    levels = indexSeries.map((series) => {
      const ma20 = intradayDigest.find((item) => item.code === series[0]?.code)?.indicators.ma20 ?? null;
      return extractStructureLevels(series[0]?.code ?? "", series[0]?.name ?? "", series, ma20);
    }).filter((item) => item.code.length > 0);
  }

  // 首次执行时点就是冻结时点：之后补采的数据不进来
  if (intradayDate && options.commentaryPack && options.runId) {
    const draft = {
      captured_at: cutoffAt, cutoff_at: cutoffAt,
      facts, intraday, history, index_series: indexSeries, breadth, structure, sectors,
      intraday_digest: intradayDigest, market_turnover: turnoverTotal,
      breadth_history: breadthSeries, structure_levels: levels, observation_facts: observation,
      sentiment: sentimentTrend,
      missing,
    };
    const refs = collectPackRefs(draft);
    const pack: MarketFactsPack = {
      kind: FACTS_PACK_KIND, schema: "market_facts_pack.v1",
      ...draft, refs,
      coverage: {
        facts: facts.length,
        intraday_points: intraday.reduce((total, segment) => total + segment.points.length, 0),
        history_bars: history.reduce((total, bars) => total + bars.length, 0),
        sectors: sectors.length,
      },
      digest: factsPackDigest(draft),
    };
    // 并发首冻只留一份：后来者拿到已冻结的那份，不覆盖
    const saved = await freezeFactsPack(db, options.runId, pack);
    return {
      captured_at: saved.captured_at, digest: saved.digest,
      facts: saved.facts, intraday: saved.intraday,
      index_series: saved.index_series,
      history: saved.history, breadth: saved.breadth, structure: saved.structure, sectors: saved.sectors,
      observation_facts: saved.observation_facts ?? [],
      sentiment: (saved as { sentiment?: FactsSnapshot["sentiment"] }).sentiment ?? null,
      intraday_digest: saved.intraday_digest ?? [],
      market_turnover: saved.market_turnover ?? null,
      breadth_history: saved.breadth_history ?? [],
      structure_levels: saved.structure_levels ?? [],
      complete: missingIndexFacts(saved.facts).length === 0, missing: saved.missing,
    };
  }
  return {
    captured_at: cutoffAt,
    digest: snapshotDigest(facts, intraday, { history, breadth, structure, sectors }),
    facts, intraday, history, index_series: indexSeries, breadth, structure, sectors,
    intraday_digest: intradayDigest, market_turnover: turnoverTotal,
    breadth_history: breadthSeries, structure_levels: levels, observation_facts: observation,
    sentiment: sentimentTrend,
    complete: missing.length === 0, missing,
  };
}

export async function recapSummary(db: pg.Pool, planDate: string): Promise<{ count: number; texts: string[]; refs: Array<{ day: string; text: string }> }> {
  const { rows } = await db.query<{ day: string; envelope: ExpectationEnvelope | null }>(
    `SELECT target_date::text AS day, (${ENVELOPE_SQL}) AS envelope FROM job_run
      WHERE (${ENVELOPE_SQL})->>'schema' = $1 AND (${ENVELOPE_SQL})->>'kind' = 'recap'
        AND (${ENVELOPE_SQL})->>'formal' = 'true'
        AND target_date >= ($2::date - INTERVAL '1 month') AND target_date <= $2::date
      ORDER BY target_date`,
    [EXPECTATION_SCHEMA, planDate],
  );
  const refs = rows.map((row) => ({
    day: row.day,
    // 投影列才是正文；包装行直接取 artifacts[0] 会拿到外层对象
    text: (row.envelope?.deviations ?? []).join("；").slice(0, 400),
  }));
  return { count: refs.length, texts: refs.map((item) => `${item.day}：${item.text}`), refs };
}

/**
 * 盘前消息：只取截止时点前已发布、已抓取、带非空出处的消息。
 * 日期比较显式用 Asia/Shanghai；截止时点 = min(本次冻结时点, 当日 09:30)。
 * 同时统计窗口内“有消息但未核”的数量，供区分无消息与未核。
 */
async function preopenMessages(
  db: pg.Pool,
  dateValue: string,
  freezeAt: Date,
): Promise<{ verified: MessageEvidence[]; unverified: number; status: MessageStatus }> {
  const cutoff = new Date(Math.min(freezeAt.getTime(), beijingInstant(dateValue, OPEN_AT)));
  const { rows } = await db.query<{ id: string; title: string; source_name: string; source_url: string; published_at: string; fetched_at: string;
    summary: string; facts: string; direction: string; scope: string }>(
    `SELECT id::text, title, source_name, source_url, published_at::text, fetched_at::text, summary, facts, direction, scope
       FROM market_news_item
      WHERE btrim(source_name) <> ''
        AND btrim(source_url) <> ''
        AND source_level IN ('primary', 'professional')
        AND published_at IS NOT NULL
        AND published_at <= $2::timestamptz
        AND fetched_at <= $2::timestamptz
        AND (expires_at IS NULL OR expires_at > $2::timestamptz)
        AND (published_at AT TIME ZONE $3)::date BETWEEN ($1::date - 3) AND $1::date
      ORDER BY published_at DESC, id DESC LIMIT 20`,
    [dateValue, cutoff.toISOString(), BEIJING_TZ],
  );
  const { rows: pending } = await db.query<{ total: string }>(
    `SELECT count(*)::text AS total
       FROM market_news_item
      WHERE (COALESCE(published_at, fetched_at) AT TIME ZONE $3)::date BETWEEN ($1::date - 3) AND $1::date
        AND fetched_at <= $2::timestamptz
        AND (published_at IS NULL OR published_at <= $2::timestamptz)
        AND (published_at IS NULL OR btrim(source_name) = '' OR btrim(source_url) = ''
             OR source_level NOT IN ('primary', 'professional'))`,
    [dateValue, cutoff.toISOString(), BEIJING_TZ],
  );
  const verified = rows.filter((row) => isPreopenMessageAcceptable(row, cutoff.getTime(), dateValue)).map((row) => ({
    title: row.title,
    source: row.source_name,
    url: row.source_url,
    published_at: row.published_at,
    fetched_at: row.fetched_at,
    summary: row.summary, facts: row.facts, direction: row.direction, scope: row.scope,
    ref: `news:${row.id}`,
  }));
  const unverified = Number(pending[0]?.total ?? 0);
  return { verified, unverified, status: classifyMessages(verified.length, unverified) };
}

interface FoundEnvelope { run_id: string; envelope: ExpectationEnvelope }

/**
 * 业务正文一律取投影列，不取 artifacts[0]：
 * 执行包装行（task_run）的 artifacts[0] 是外层包装，正文在内层 expectation 里；
 * 直接把 artifacts[0] 当正文会让 scenarios/gaps 变成 undefined。
 * 优先「真载体行」（artifacts[0] 本身就是产物），执行包装行只作兜底，避免同名运行混进版本序列。
 */
const ENVELOPE_PICK_SQL = `SELECT id::text AS run_id,
         (${ENVELOPE_SQL}) AS envelope,
         (artifacts->0->>'schema' = '${EXPECTATION_SCHEMA}') AS is_direct
    FROM job_run`;

export async function findByBusinessKey(db: pg.Pool, key: string): Promise<FoundEnvelope | null> {
  const { rows } = await db.query<{ run_id: string; envelope: ExpectationEnvelope | null }>(
    `${ENVELOPE_PICK_SQL}
      WHERE (${ENVELOPE_SQL})->>'schema' = $1 AND (${ENVELOPE_SQL})->>'business_key' = $2
      ORDER BY is_direct DESC, id DESC LIMIT 1`,
    [EXPECTATION_SCHEMA, key],
  );
  const row = rows[0];
  return row?.envelope ? { run_id: row.run_id, envelope: row.envelope } : null;
}

export async function latestEnvelope(
  db: pg.Pool,
  kind: ExpectationKind,
  targetDate: string,
  options: { forDate?: string; formalOnly?: boolean } = {},
): Promise<FoundEnvelope | null> {
  const params: unknown[] = [EXPECTATION_SCHEMA, kind, targetDate];
  let filter = "";
  if (options.forDate) { params.push(options.forDate); filter += ` AND (${ENVELOPE_SQL})->>'for_date' = $${params.length}`; }
  if (options.formalOnly) { filter += ` AND (${ENVELOPE_SQL})->>'formal' = 'true'`; }
  const { rows } = await db.query<{ run_id: string; envelope: ExpectationEnvelope | null }>(
    `${ENVELOPE_PICK_SQL}
      WHERE (${ENVELOPE_SQL})->>'schema' = $1 AND (${ENVELOPE_SQL})->>'kind' = $2 AND target_date = $3::date${filter}
      ORDER BY is_direct DESC, id DESC LIMIT 1`,
    params,
  );
  const row = rows[0];
  const legacyFound = row?.envelope ? { run_id: row.run_id, envelope: row.envelope } : null;
  // 新源同样参与比较：谁的真实发布时刻更晚谁是默认，旧结果不得提前短路
  const fresh = await newProtocolFormalRows(db, {
    kind, date: targetDate, ...(options.forDate ? { forDate: options.forDate } : {}), limit: 1,
  });
  const newest = fresh[0] ?? null;
  if (!legacyFound) return newest ? { run_id: newest.run_id, envelope: newest as ExpectationEnvelope } : null;
  if (!newest) return legacyFound;
  // 时间一律按 Date 比较：PG 返回 'YYYY-MM-DD HH:MM:SS+08' 与 envelope 的 ISO 字符串不能直接比大小
  const legacyAt = Date.parse(String(legacyFound.envelope.created_at ?? "")) || 0;
  const newestAt = Date.parse(String((newest as { created_at?: string }).created_at ?? "")) || 0;
  return newestAt > legacyAt ? { run_id: newest.run_id, envelope: newest as ExpectationEnvelope } : legacyFound;
}

/**
 * 落库唯一：业务键加事务级 advisory lock → 复查是否已存在 → 只插一条。
 * 演练/迟到/回放各有自己的键，所以不会占掉正式键；并发同一键只有一条能落。
 */
async function persistOnce(db: pg.Pool, envelope: ExpectationEnvelope): Promise<FoundEnvelope & { reused: boolean }> {
  await ensureWorkbenchTasks(db);
  const taskCode = expectationTaskCodeFor(envelope.kind);
  const job = await db.query<{ id: string }>("SELECT id::text FROM job_definition WHERE code = $1", [taskCode]);
  if (!job.rows[0]) throw new ApiError(409, "TASK_NOT_REGISTERED", `大盘产物任务未注册：${taskCode}`);
  const client = await db.connect();
  try {
    await client.query("BEGIN");
    await client.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [envelope.business_key]);
    const existing = await client.query<{ run_id: string; envelope: ExpectationEnvelope | null }>(
      `${ENVELOPE_PICK_SQL}
        WHERE (${ENVELOPE_SQL})->>'schema' = $1 AND (${ENVELOPE_SQL})->>'business_key' = $2
        ORDER BY is_direct DESC, id DESC LIMIT 1`,
      [EXPECTATION_SCHEMA, envelope.business_key],
    );
    const found = existing.rows[0];
    if (found?.envelope) {
      await client.query("COMMIT");
      return { run_id: found.run_id, envelope: found.envelope, reused: true };
    }
    const inserted = await client.query<{ id: string }>(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, finished_at, created_at)
       VALUES ($1::bigint, $2::date, 'manual', 'success', 0, $3::jsonb, $4::jsonb, $5, now(), now(), now())
       RETURNING id::text`,
      [
        job.rows[0].id, envelope.target_date, JSON.stringify([envelope]),
        JSON.stringify(envelope.gaps), `大盘${envelope.kind}：${envelope.target_date}`,
      ],
    );
    // 这条只是产物承载行，不是一次真实执行：显式标记，任务页最近运行与依赖计算都要排除它，
    // 否则它会把同一任务真实运行的 waiting/partial 盖成 success。
    await client.query(
      `UPDATE job_run SET run_snapshot = jsonb_build_object('shadow_product', true, 'carrier', 'expectation_persist')
        WHERE id = $1::bigint`,
      [inserted.rows[0]!.id],
    );
    await client.query("COMMIT");
    return { run_id: inserted.rows[0]!.id, envelope, reused: false };
  } catch (error) {
    await client.query("ROLLBACK").catch(() => undefined);
    throw error;
  } finally {
    client.release();
  }
}

function requireExecutor(executor: MarketAgentExecutor | undefined): MarketAgentExecutor {
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置 Agent 执行器，拒绝生成（不会用硬编码概率充数）");
  return executor;
}

/** 执行器不得自称与自身类型不符的产出方：替身不能声明成模型产出。 */
function assertGenerator(executor: MarketAgentExecutor, output: MarketAgentOutput): void {
  if (output.generator !== executor.generator) {
    throw new ApiError(400, "AGENT_OUTPUT_INVALID", `执行器类型 ${executor.generator} 与输出声明 ${output.generator} 不一致`);
  }
}

function envelopeMeta(agent: MarketAgentRun["agent"]) {
  return {
    id: agent.id, version_id: agent.version_id, version_no: agent.version_no, model_id: agent.model_id,
    prompt_sha256: agent.prompt_sha256, prompt_chars: agent.prompt_content.length,
    tools: agent.tools, model_snapshot: agent.model_snapshot,
  };
}

/** 盘后：主 Agent 输出三档概率；非法输出直接拒绝，不降级成正式产物。 */
export async function generatePostclose(
  db: pg.Pool,
  input: {
    date: string; executor?: MarketAgentExecutor; now?: Date; frozen?: FrozenIdentityInput; runId?: string;
    /** 显式重跑：另存一版供核对，不覆盖当天唯一正式版。 */
    publishAsRerun?: boolean;
  },
): Promise<ExpectationEnvelope & { run_id: string; reused: boolean }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = requireExecutor(input.executor);
  await assertOpenDay(db, input.date);
  const now = input.now ?? new Date();
  if (now.getTime() < beijingInstant(input.date, CLOSE_AT) && input.date >= beijingToday(now)) {
    throw new ApiError(409, "DAY_NOT_CLOSED", `${input.date} 尚未到 ${CLOSE_AT} 收盘，盘后预期不能基于未收盘事实`);
  }
  const agent = await agentIdentity(db, input.frozen);
  const forDate = await nextOpenDay(db, input.date);
  if (!forDate) throw new ApiError(409, "NO_NEXT_OPEN", "找不到下一开市日");
  const prev = await prevOpenDay(db, input.date);
  const snapshot = await buildSnapshot(db, prev ? [input.date, prev] : [input.date], input.date, now,
    { commentaryPack: true, ...(input.runId ? { runId: input.runId } : {}) });
  const recap = await recapSummary(db, input.date);
  const memories = input.date === beijingToday(now) ? await selectApplicableMemories(db, { kind: "market", now }) : [];
  // 盘后消息按运行冻结：首次执行时取截止前 36h 内已核中高影响消息，重试沿用同一批，
  // 不能每次重试用新的 now 重查，否则晚到的催化会混进已经提交的判断。
  const frozenMessages = await readFrozenMessages(db, input.runId)
    ?? await freezeMessages(db, input.runId, input.date, snapshot.captured_at);
  const postNews = frozenMessages;
  // 已经提交过的指数：续跑只补缺项；四份齐了就不再请求模型，只做发布。
  const before = input.runId ? await marketSubmissionCoverage(db, input.runId) : { received: [], missing: [], complete: false };
  // 续跑：读本次已接受的回执与已存盘面，一起交给循环，避免重做和工具锁死
  const priorReceipts = input.runId ? await submissionReceiptsOf(db, input.runId) : [];
  const savedCommentary = input.runId ? await marketCommentaryOf(db, input.runId) : null;
  const output = before.complete && input.runId
    ? { generator: executor.generator, scenarios: [] as Scenario[], gaps: [] as string[] } as MarketAgentOutput
    : await executor({
      kind: "postclose", date: input.date, plan_date: input.date, for_date: forDate, now: now.toISOString(),
      agent, facts: snapshot.facts, intraday: snapshot.intraday,
      // 盘面解读的事实包：与预期共用同一份冻结快照
      history: snapshot.history, index_series: snapshot.index_series, breadth: snapshot.breadth, structure: snapshot.structure, sectors: snapshot.sectors,
      intraday_digest: snapshot.intraday_digest, market_turnover: snapshot.market_turnover,
      breadth_history: snapshot.breadth_history, structure_levels: snapshot.structure_levels,
      facts_pack_cutoff: snapshot.captured_at, observation_facts: snapshot.observation_facts,
      sentiment: snapshot.sentiment,
      recap: { count: recap.count, texts: recap.texts },
      messages: postNews.messages.map((message) => ({
        ...message,
      })) as MessageEvidence[],
      message_status: postNews.status, unverified_messages: postNews.unverified, messages_degraded: postNews.degraded, memories,
      run: input.runId ? { run_id: input.runId, branch_id: branchOf(agent) } : undefined,
      received_indexes: before.received, missing_indexes: before.missing,
      received_receipts: priorReceipts, existing_commentary: savedCommentary,
    });
  assertGenerator(executor, output);
  // 有提交就以提交为准：完成与否看四个不同指数的回执，不看模型结束语
  const coverage = input.runId ? await marketSubmissionCoverage(db, input.runId) : before;
  const submitted = coverage.received.length > 0 ? await submissionContents(db, input.runId!) : [];
  const perIndex = submitted.map((item: { content: unknown }) => ({
    index_code: String((item.content as { index_code?: string }).index_code ?? ""),
    trend_summary: String((item.content as { trend_summary?: string }).trend_summary ?? ""),
    scenarios: attachLevelsForIndex(snapshot.facts, String((item.content as { index_code?: string }).index_code ?? ""),
      (item.content as { scenarios?: Scenario[] }).scenarios ?? []),
  })).filter((item: { index_code: string }) => item.index_code.length > 0);
  const check = validateScenarios(perIndex[0]?.scenarios ?? output.scenarios);
  if (!check.ok) throw new ApiError(400, "AGENT_OUTPUT_INVALID", `主 Agent 输出不合规：${check.reason}`);
  const purpose = await runPurposeOf(db, input.runId);
  const commentary = input.runId ? await marketCommentaryOf(db, input.runId) : null;
  const verdict = judgeFormal({ kind: "postclose", generator: executor.generator, date: input.date, now, late: false, facts: snapshot.facts, purpose });
  // 四个指数没交齐就不是完整正式版，哪怕其它条件都满足
  if (!coverage.complete) verdict.formal = false;
  const gaps = [
    ...(output.gaps ?? []),
    ...(coverage.complete ? [] : [`大盘结论缺指数：${coverage.missing.join("、") || "尚未提交"}`]),
    ...snapshot.missing.map((item) => `五指数事实不齐：${item}`),
  ];
  return publishPostcloseExpectation(db, {
    date: input.date, forDate, agent, generator: output.generator, snapshot,
    coverage, submitted, commentary, recapRefs: recap.refs, memories, purpose,
    runId: input.runId, now, gaps,
    fallbackScenarios: output.scenarios,
    formal: verdict.formal, nonFormalReason: verdict.reason,
  });
}

/**
 * 用已有回执与已冻结事实校验并发布：只在大盘域内共用。
 * 旧入口（generatePostclose）与本轮统一流水线的 Handler 都走这里，
 * 业务键、版本选择、正式性、幂等与订阅行为保持原样，不另造发布口径。
 */
export interface PostclosePublishInput {
  date: string;
  forDate: string | null;
  agent: MarketAgentRun["agent"];
  generator: MarketAgentOutput["generator"];
  snapshot: Pick<FactsSnapshot, "facts" | "intraday" | "captured_at" | "digest" | "complete" | "missing">;
  coverage: { received: string[]; missing: string[]; complete: boolean };
  submitted: Array<{ submission_id?: string; content: unknown }>;
  commentary: MarketCommentary | null;
  recapRefs: Array<{ day: string; text: string }>;
  memories: import("../memory/service.js").ApplicableMemory[];
  purpose: Awaited<ReturnType<typeof runPurposeOf>> | null;
  runId?: string;
  now: Date;
  gaps: string[];
  /** 兼容输出模式：没有逐指数回执时用模型整体情景兜底。 */
  fallbackScenarios?: Scenario[];
  formal: boolean;
  nonFormalReason: string | null;
}

export async function publishPostcloseExpectation(
  db: pg.Pool,
  input: PostclosePublishInput,
): Promise<ExpectationEnvelope & { run_id: string; reused: boolean }> {
  const perIndex = input.submitted.map((item) => ({
    index_code: String((item.content as { index_code?: string }).index_code ?? ""),
    trend_summary: String((item.content as { trend_summary?: string }).trend_summary ?? ""),
    scenarios: attachLevelsForIndex(input.snapshot.facts, String((item.content as { index_code?: string }).index_code ?? ""),
      (item.content as { scenarios?: Scenario[] }).scenarios ?? []),
  })).filter((item) => item.index_code.length > 0);
  const check = validateScenarios(perIndex[0]?.scenarios ?? input.fallbackScenarios ?? []);
  if (!check.ok) throw new ApiError(400, "AGENT_OUTPUT_INVALID", `主 Agent 输出不合规：${check.reason}`);
  // 四指数回执不齐就不算正式版：不完整不得顶替已有效果
  const formal = input.formal && input.coverage.complete;
  const nonFormalReason = formal ? input.nonFormalReason
    : (input.formal ? "四指数回执不齐" : input.nonFormalReason);
  const artifactClass = classifyArtifact({
    generator: input.generator, kind: "postclose", date: input.date, now: input.now,
    late: false, formal, purpose: input.purpose ?? undefined,
  });
  // 不完整用单独的业务键：3/4 不能挡住之后的完整正式版；显式重跑再带运行号，避免和正式版撞键
  const key = versionedBusinessKey("postclose", input.date, artifactClass, input.runId)
    + (input.coverage.complete ? "" : `:partial:${input.coverage.received.length}`);
  const early = await findByBusinessKey(db, key);
  if (early) return { ...early.envelope, run_id: early.run_id, reused: true };
  const written = await persistOnce(db, {
    schema: EXPECTATION_SCHEMA, namespace: PLAN_NAMESPACE, output_type: "market_expectation",
    kind: "postclose", artifact_class: artifactClass, version_id: crypto.randomUUID(),
    business_key: key, target_date: input.date, plan_date: input.date, for_date: input.forDate,
    agent: envelopeMeta(input.agent),
    rules_version: RULES_VERSION, generator: input.generator,
    scenarios: check.scenarios,
    ...(perIndex.length > 0 ? { indices: perIndex } : {}),
    ...(input.commentary ? { commentary: input.commentary } : {}),
    submissions: input.coverage,
    facts: input.snapshot.facts, intraday: input.snapshot.intraday,
    snapshot: {
      captured_at: input.snapshot.captured_at, digest: input.snapshot.digest,
      complete: input.snapshot.complete, missing: input.snapshot.missing,
    },
    evidence: [
      ...input.snapshot.facts.filter((fact) => fact.close !== null).map((fact) => fact.ref),
      ...input.recapRefs.map((ref) => `recap:${ref.day}`),
    ],
    messages: [], message_status: null, unverified_messages: 0,
    recap_refs: input.recapRefs, decision: null, adjust_diff: null,
    deviations: [], gaps: [...new Set([...input.gaps, ...(input.commentary?.gaps ?? [])])],
    memory_candidates: [],
    memory_applied: input.memories.map((memory) => memoryRef(memory)),
    formal, non_formal_reason: nonFormalReason,
    late: false, created_at: new Date().toISOString(),
  });
  return { ...written.envelope, run_id: written.run_id, reused: written.reused };
}

/** 盘前提交回执的组装结果：发布只认回执，不看模型结束语。 */
export interface PreopenAssembly {
  perIndex: Array<{ index_code: string; trend_summary: string; scenarios: Scenario[]; decision: string | null; adjust_reason: string | null }>;
  scenarios: Scenario[];
  decision: "maintain" | "adjust" | null;
  adjust_reason: string | null;
  adjust_diff: string;
  gaps: string[];
}

/**
 * 把 task_submission 回执组装成盘前发布内容（纯函数，便于回归）：
 * 四份齐才算完整；各指数维持/调整必须一致；缺项写进 gaps，不占正式键。
 */
export function assemblePreopenPublish(input: {
  submitted: Array<{ submission_id: string; content: unknown }>;
  coverage: { received: string[]; missing: string[]; complete: boolean };
  baseScenarios: Scenario[];
  fallbackScenarios?: Scenario[];
  fallbackDecision?: "maintain" | "adjust";
  fallbackReason?: string;
  /** 本次冻结的五指数事实：给结构化价位补相对前收的幅度。 */
  facts?: IndexFact[];
}): PreopenAssembly {
  const perIndex = input.submitted.map((item) => {
    const content = item.content as {
      index_code?: string; trend_summary?: string; scenarios?: Scenario[];
      decision?: string; adjust_reason?: string;
    };
    return {
      index_code: String(content.index_code ?? ""),
      trend_summary: String(content.trend_summary ?? ""),
      scenarios: attachLevelsForIndex(input.facts ?? [], String(content.index_code ?? ""), content.scenarios ?? []),
      decision: content.decision ?? null,
      adjust_reason: content.adjust_reason ?? null,
    };
  }).filter((item) => item.index_code.length > 0);
  const rawScenarios = perIndex[0]?.scenarios ?? input.fallbackScenarios ?? [];
  const check = validateScenarios(rawScenarios);
  if (!check.ok) throw new ApiError(400, "AGENT_OUTPUT_INVALID", `主 Agent 输出不合规：${check.reason}`);
  const decisions = new Set(perIndex.map((item) => item.decision).filter((item): item is string => !!item));
  if (decisions.size > 1) {
    throw new ApiError(502, "PREOPEN_DECISION_CONFLICT", `盘前各指数提交的维持/调整不一致：${[...decisions].join("、")}`);
  }
  const decision = (decisions.size === 1 ? [...decisions][0] as "maintain" | "adjust" : (input.fallbackDecision ?? null));
  if (!decision) throw new ApiError(400, "AGENT_OUTPUT_INVALID", "盘前必须明确维持或调整");
  const adjustReason = perIndex.map((item) => item.adjust_reason ?? "").find((text) => text.trim().length > 0)
    ?? input.fallbackReason ?? null;
  const adjustDiff = check.scenarios
    .map((scenario) => {
      const before = input.baseScenarios.find((item) => item.key === scenario.key)?.probability ?? null;
      return `${scenario.label} ${before ?? "缺"}% → ${scenario.probability}%`;
    })
    .join("；");
  const gaps = input.coverage.complete
    ? []
    : [`大盘结论缺指数：${input.coverage.missing.join("、") || "尚未提交"}`];
  return { perIndex, scenarios: check.scenarios, decision, adjust_reason: adjustReason, adjust_diff: adjustDiff, gaps };
}

/** 盘前：读取截止前带出处的消息，由主 Agent 决定维持/调整，并记录与盘后版的差异。 */
export async function generatePreopen(
  db: pg.Pool,
  input: {
    date: string; executor?: MarketAgentExecutor; now?: Date; frozen?: FrozenIdentityInput; runId?: string;
    /** 完成时刻来源：默认真实时钟；正式截止按它判定，不用启动时刻。 */
    clock?: () => Date;
  },
): Promise<ExpectationEnvelope & { run_id: string; reused: boolean }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = requireExecutor(input.executor);
  await assertOpenDay(db, input.date);
  const now = input.now ?? new Date();
  const agent = await agentIdentity(db, input.frozen);
  const prev = await prevOpenDay(db, input.date);
  if (!prev) throw new ApiError(409, "NO_PREV_OPEN", "找不到上一开市日");
  // 正式准入：只认 target_date=上一开市日、for_date=目标日、artifact_class=formal 的版本；
  // 演练/迟到/回放/替身一律不当作基线。
  const base = await latestEnvelope(db, "postclose", prev, { forDate: input.date, formalOnly: true });
  if (!base) {
    throw new ApiError(
      409, "NO_POSTCLOSE_VERSION",
      `${prev}→${input.date} 没有正式的盘后预期（演练/迟到/回放版本不作基线），不能做盘前调整`,
    );
  }
  // 盘前事实要能算出前收：只给基线日会拿不到 dates[1]，而指数行的 prev_close 本来就可能为空。
  // 按交易日历再往前取一个开市日，数据齐时不会因为缺前收被判不正式。
  const prevPrev = await prevOpenDay(db, prev);
  const preopenCutoff = new Date(Math.min(now.getTime(), beijingInstant(input.date, OPEN_AT)));
  const snapshot = await buildSnapshot(db, prevPrev ? [prev, prevPrev] : [prev], prev, preopenCutoff,
    { commentaryPack: true, ...(input.runId ? { runId: input.runId } : {}) });
  const messages = await preopenMessages(db, input.date, new Date(snapshot.captured_at));
  const memories = await selectApplicableMemories(db, { kind: "market", now });
  // 已提交过的指数：续跑只补缺项；四份齐了就不再请求模型，只做发布（与盘后同一口径）
  const before = input.runId
    ? await marketSubmissionCoverage(db, input.runId)
    : { received: [] as string[], missing: FIVE_INDICES.map((item) => item.code) as string[], complete: false };
  const output = before.complete && input.runId
    ? { generator: executor.generator, scenarios: [] as Scenario[], gaps: [] as string[] } as MarketAgentOutput
    : await executor({
      kind: "preopen", date: input.date, plan_date: prev, for_date: input.date, now: now.toISOString(),
      agent, facts: snapshot.facts, intraday: snapshot.intraday,
      history: snapshot.history, index_series: snapshot.index_series, breadth: snapshot.breadth, structure: snapshot.structure, sectors: snapshot.sectors,
      intraday_digest: snapshot.intraday_digest, market_turnover: snapshot.market_turnover,
      breadth_history: snapshot.breadth_history, structure_levels: snapshot.structure_levels,
      observation_facts: snapshot.observation_facts, sentiment: snapshot.sentiment, facts_pack_cutoff: snapshot.captured_at,
      recap: { count: 0, texts: [] }, messages: messages.verified,
      message_status: messages.status, unverified_messages: messages.unverified,
      memories,
      previous: {
        version_id: base.envelope.version_id, scenarios: base.envelope.scenarios,
        // 盘前要逐指数对照上一版点位：只给整体 scenarios 会让模型看不到各指数自己的基准与 B 点
        ...(Array.isArray(base.envelope.indices) ? { indices: base.envelope.indices } : {}),
      },
      // 有运行上下文才走"提交工具"路径；缺了会退回旧 JSON 解析，与已绑工作流不一致
      run: input.runId ? { run_id: input.runId, branch_id: branchOf(agent) } : undefined,
      received_indexes: before.received, missing_indexes: before.missing,
    });
  assertGenerator(executor, output);
  const coverage = input.runId ? await marketSubmissionCoverage(db, input.runId) : before;
  const submitted = coverage.received.length > 0 && input.runId ? await submissionContents(db, input.runId) : [];
  // 发布只认回执：情景取第一个已提交指数做代表校验，四份齐不齐另算
  const assembled = assemblePreopenPublish({
    submitted, coverage, baseScenarios: base.envelope.scenarios,
    fallbackScenarios: output.scenarios, fallbackDecision: output.decision, fallbackReason: output.adjust_reason,
    facts: snapshot.facts,
  });
  const { perIndex, decision, adjust_reason: adjustReason } = assembled;
  // 正式截止按实际完成时刻核：09:29 开始、09:30 之后才完成，不能按启动时刻记正式
  const completedAt = input.clock ? input.clock() : new Date();
  const lateAtCompletion = completedAt.getTime() >= beijingInstant(input.date, OPEN_AT);
  const purpose = await runPurposeOf(db, input.runId);
  const verdict = judgeFormal({
    kind: "preopen", generator: executor.generator, date: input.date, now: completedAt, late: lateAtCompletion,
    facts: snapshot.facts, baseFormal: base.envelope.formal === true,
    purpose,
  });
  // 四个指数没交齐就不是完整正式版
  if (!coverage.complete) verdict.formal = false;
  const artifactClass = classifyArtifact({
    generator: executor.generator, kind: "preopen", date: input.date, now: completedAt, late: lateAtCompletion,
    formal: verdict.formal, purpose,
  });
  // 不完整用单独业务键：3/4 不能挡住之后的完整正式版
  const key = versionedBusinessKey("preopen", input.date, artifactClass, input.runId)
    + (coverage.complete ? "" : `:partial:${coverage.received.length}`);
  const early = await findByBusinessKey(db, key);
  if (early) return { ...early.envelope, run_id: early.run_id, reused: true };
  const diff = assembled.adjust_diff;
  const gaps = [...(output.gaps ?? []), ...assembled.gaps];
  if (messages.status === "unverified_only") gaps.push(`截止 ${OPEN_AT} 前有 ${messages.unverified} 条消息未核（缺发布时间或可信来源），未纳入本次盘前判断`);
  if (!snapshot.complete) gaps.push(...snapshot.missing.map((item) => `五指数事实不齐：${item}`));
  if (base.envelope.formal !== true) gaps.push("基线盘后版本不是正式版，盘前版本随之不计正式");
  const written = await persistOnce(db, {
    schema: EXPECTATION_SCHEMA, namespace: PLAN_NAMESPACE, output_type: "market_expectation",
    kind: "preopen", artifact_class: artifactClass, version_id: crypto.randomUUID(),
    business_key: key, target_date: input.date, plan_date: prev, for_date: input.date,
    agent: envelopeMeta(agent),
    rules_version: RULES_VERSION, generator: output.generator,
    scenarios: assembled.scenarios,
    ...(perIndex.length > 0 ? { indices: perIndex } : {}),
    submissions: coverage,
    adjust_reason: adjustReason ?? null,
    facts: snapshot.facts, intraday: snapshot.intraday,
    snapshot: { captured_at: snapshot.captured_at, digest: snapshot.digest, complete: snapshot.complete, missing: snapshot.missing },
    evidence: [
      `preopen_based_on:${base.envelope.version_id}`,
      `messages_cutoff:${new Date(Math.min(now.getTime(), beijingInstant(input.date, OPEN_AT))).toISOString()}`,
      ...messages.verified.map((message) => message.ref),
    ],
    messages: messages.verified, message_status: messages.status, unverified_messages: messages.unverified,
    recap_refs: [], decision, adjust_diff: diff,
    deviations: [], gaps,
    memory_candidates: [],
    memory_applied: memories.map(memoryRef),
    formal: verdict.formal, non_formal_reason: verdict.reason,
    // 落库的 late 必须与正式判定同源：按完成时刻，不按启动时刻
    late: lateAtCompletion, created_at: new Date().toISOString(),
  });
  return { ...written.envelope, run_id: written.run_id, reused: written.reused };
}

/** 复盘：主 Agent 按五指数时点事实写差异；缺时点只降级到日线并标注。 */
export async function generateRecap(
  db: pg.Pool,
  input: {
    date: string; executor?: MarketAgentExecutor; now?: Date; frozen?: FrozenIdentityInput; runId?: string;
    allowMemoryWrites?: boolean;
  },
): Promise<ExpectationEnvelope & { run_id: string; reused: boolean }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = requireExecutor(input.executor);
  await assertOpenDay(db, input.date);
  const now = input.now ?? new Date();
  if (now.getTime() < beijingInstant(input.date, CLOSE_AT) && input.date >= beijingToday(now)) {
    throw new ApiError(409, "DAY_NOT_CLOSED", `${input.date} 尚未到 ${CLOSE_AT} 收盘，复盘不能基于未收盘事实`);
  }
  const agent = await agentIdentity(db, input.frozen);
  const prev = await prevOpenDay(db, input.date);
  if (!prev) throw new ApiError(409, "NO_PREV_OPEN", "找不到上一开市日");
  // 正式准入：盘后版按 target_date=上一开市日、for_date=目标日、formal 选取；
  // 盘前版按同一 target_date 可选，缺失或只有演练版时按缺口标注，不改用其他日期的盘前版。
  const postclose = await latestEnvelope(db, "postclose", prev, { forDate: input.date, formalOnly: true });
  const preopen = await latestEnvelope(db, "preopen", input.date, { forDate: input.date, formalOnly: true });
  const baselineGap = postclose ? null : `缺 ${prev} 面向 ${input.date} 的正式盘后预期，仅对已核实的盘面及可用版本作复盘`;
  const previousVersions: NonNullable<MarketAgentRun["previous_versions"]> = [];
  for (const [kind, version] of [["postclose", postclose], ["preopen", preopen]] as const) {
    if (version) previousVersions.push({
      kind, version_id: version.envelope.version_id, target_date: version.envelope.target_date,
      scenarios: version.envelope.scenarios, artifact_class: version.envelope.artifact_class,
      indices: version.envelope.indices,
      formal: version.envelope.formal === true,
    });
  }
  const snapshot = await buildSnapshot(db, [input.date, prev], input.date, now,
    { commentaryPack: true, ...(input.runId ? { runId: input.runId } : {}) });
  const purpose = await runPurposeOf(db, input.runId);
  const verdict = baselineGap ? { formal: false, reason: baselineGap } : judgeFormal({
    kind: "recap", generator: executor.generator, date: input.date, now, late: false, facts: snapshot.facts, purpose,
  });
  const artifactClass = classifyArtifact({
    generator: executor.generator, kind: "recap", date: input.date, now, late: false,
    formal: verdict.formal, purpose,
  });
  const key = versionedBusinessKey("recap", input.date, artifactClass, input.runId);
  const early = await findByBusinessKey(db, key);
  if (early) return { ...early.envelope, run_id: early.run_id, reused: true };
  const paths = computeIndexPaths(snapshot.facts, snapshot.intraday);
  const memories = input.date === beijingToday(now) ? await selectApplicableMemories(db, { kind: "market", now }) : [];
  const recap = await recapSummary(db, prev);
  const recapNews = await readFrozenMessages(db, input.runId)
    ?? await freezeMessages(db, input.runId, input.date, snapshot.captured_at);
  const output = await executor({
    kind: "recap", date: input.date, plan_date: prev, for_date: input.date, now: now.toISOString(), agent,
    // 复盘没有提交工具：用 run_context 记运行账并允许联网查证
    ...(input.runId ? { run_context: { run_id: input.runId, branch_id: branchOf(agent), attempt: null } } : {}),
    facts: snapshot.facts, intraday: snapshot.intraday, facts_pack_cutoff: snapshot.captured_at,
    history: snapshot.history, index_series: snapshot.index_series, breadth: snapshot.breadth, structure: snapshot.structure, sectors: snapshot.sectors,
    intraday_digest: snapshot.intraday_digest, market_turnover: snapshot.market_turnover,
    breadth_history: snapshot.breadth_history, structure_levels: snapshot.structure_levels,
    observation_facts: snapshot.observation_facts, sentiment: snapshot.sentiment,
    recap: { count: recap.count, texts: recap.texts },
    messages: recapNews.messages.map((message) => ({
      ...message,
    })) as MessageEvidence[],
    message_status: recapNews.status, unverified_messages: recapNews.unverified, messages_degraded: recapNews.degraded,
    memories,
    previous: postclose ? { version_id: postclose.envelope.version_id, scenarios: postclose.envelope.scenarios } : null,
    previous_versions: previousVersions,
  });
  assertGenerator(executor, output);
  const check = validateDeviations(output.deviations);
  if (!check.ok) throw new ApiError(400, "AGENT_OUTPUT_INVALID", `主 Agent 输出不合规：${check.reason}`);
  const intradayNote = snapshot.intraday.length === 0 ? ["分时存量不足：以下仅为日线覆盖，不编造分时路径。"] : [];
  const deviations = [...check.deviations, ...intradayNote, ...paths.map((path) => `${path.name}：${path.path_note}`)];
  const gaps = [
    ...(baselineGap ? [baselineGap] : []),
    ...(output.gaps ?? []),
    ...snapshot.missing.map((item) => `五指数事实不齐：${item}`),
    ...(preopen ? [] : [`${input.date} 缺正式盘前调整版本，盘前对照缺失`]),
  ];
  const written = await persistOnce(db, {
    schema: EXPECTATION_SCHEMA, namespace: PLAN_NAMESPACE, output_type: "market_expectation",
    ...(output.web_evidence ? { web_evidence: output.web_evidence } : {}),
    kind: "recap", artifact_class: artifactClass, version_id: crypto.randomUUID(),
    business_key: key, target_date: input.date, plan_date: prev, for_date: input.date,
    agent: envelopeMeta(agent),
    rules_version: RULES_VERSION, generator: output.generator,
    scenarios: postclose?.envelope.scenarios ?? [], facts: snapshot.facts, intraday: snapshot.intraday,
    snapshot: { captured_at: snapshot.captured_at, digest: snapshot.digest, complete: snapshot.complete, missing: snapshot.missing },
    previous_versions: previousVersions.map(({ kind, version_id, target_date }) => ({ kind, version_id, target_date })),
    evidence: [
      ...previousVersions.map((version) => `${version.kind}:${version.version_id}`),
      ...snapshot.facts.filter((fact) => fact.close !== null).map((fact) => fact.ref),
    ],
    messages: recapNews.messages as MessageEvidence[], message_status: recapNews.status, unverified_messages: recapNews.unverified,
    recap_refs: recap.refs, decision: null, adjust_diff: null,
    deviations, gaps,
    ...(baselineGap ? { postclose_baseline_missing: true } : {}),
    memory_candidates: [],
    memory_applied: memories.map(memoryRef),
    formal: verdict.formal, non_formal_reason: verdict.reason,
    late: false, created_at: new Date().toISOString(),
  });

  // 记忆只在正式复盘上入库：演练/回放/迟到产出的候选不写库、不注入。
  const candidates = postclose ? (output.memory_candidates ?? []).filter((item) => item.title?.trim() && item.scope?.trim()) : [];
  if (candidates.length > 0) {
    const source: MemorySource = {
      run_id: written.run_id, version_id: written.envelope.version_id, target_date: input.date, plan_date: prev,
      formal: written.envelope.formal, artifact_class: written.envelope.artifact_class,
      facts_complete: snapshot.complete,
      fact_refs: snapshot.facts.filter((fact) => fact.close !== null).map((fact) => fact.ref),
      deviation_texts: check.deviations,
      evidence_refs: written.envelope.evidence,
    };
    // 非正式复盘（演练/回放/迟到）只把候选留在本次产物里给人看，不写记忆库。
    if (!written.envelope.formal || input.allowMemoryWrites === false) {
      const reason = written.envelope.formal ? "本次手动运行仅发布复盘" : "来源不是正式复盘版本";
      const kept = candidates.map((item) => ({ ...item, status: "review_required" as const, reason }));
      await db.query(
        `UPDATE job_run SET artifacts = jsonb_set(artifacts, '{0,memory_candidates}', $2::jsonb) WHERE id = $1::bigint`,
        [written.run_id, JSON.stringify(kept)],
      );
      return { ...written.envelope, run_id: written.run_id, reused: written.reused, memory_candidates: kept };
    }
    // 带 invalidates 的候选是“推翻声明”，不是新记忆：只走反例流程，不入记忆库。
    const memoryCandidates = candidates.filter((item) => !item.invalidates);
    const stored = memoryCandidates.length > 0
      ? await recordRecapMemories(db, { source, candidates: memoryCandidates })
      : [];
    // 反例声明只认本次复盘证据里出现过的引用；对不上就拒绝，不影响记忆入库。
    const refutations = await applyMemoryRefutations(db, {
      source, candidates,
      // 只把本次复盘自己的五指数事实交给判定，时点就是这次复盘的目标日。
      facts: snapshot.facts.map((fact) => ({
        code: fact.code,
        date: input.date,
        values: {
          return_pct: fact.return_pct, close: fact.close, open: fact.open,
          high: fact.high, low: fact.low, prev_close: fact.prev_close,
        },
      })),
    });
    const byTitle = new Map(stored.map((item) => [item.title.trim().toLowerCase(), item]));
    const enriched = candidates.map((item) => {
      const hit = byTitle.get(item.title.trim().toLowerCase());
      if (item.invalidates) {
        return { ...item, status: "review_required" as const, reason: "推翻声明：不作为新记忆入库" };
      }
      return {
        ...item,
        status: hit?.status === "active" ? ("active" as const) : ("review_required" as const),
        reason: hit?.reason ?? null,
      };
    });
    // 候选状态回写到本次复盘产物：记忆入库结果与来源版本一一对应。
    await db.query(
      `UPDATE job_run SET artifacts = jsonb_set(artifacts, '{0,memory_candidates}', $2::jsonb) WHERE id = $1::bigint`,
      [written.run_id, JSON.stringify(enriched)],
    );
    return { ...written.envelope, run_id: written.run_id, reused: written.reused, memory_candidates: enriched, memory_refutations: refutations };
  }
  return { ...written.envelope, run_id: written.run_id, reused: written.reused };
}

export async function listExpectations(
  db: pg.Pool,
  options: {
    kind?: ExpectationKind; limit?: number; formalOnly?: boolean; date?: string;
    /** 只取"适用某个开市日"的版本：盘后预期用 target_date=分析日 + for_date=下一开市日定位。 */
    forDate?: string;
    /** 按运行 id 精确取一条：盘前调整这类不混入次日选择的报告靠深链回查。 */
    runId?: string;
  } = {},
): Promise<Array<ExpectationEnvelope & { run_id: string }>> {
  const params: unknown[] = [EXPECTATION_SCHEMA];
  let filter = "";
  if (options.kind) { params.push(options.kind); filter = ` AND (${ENVELOPE_SQL})->>'kind' = $${params.length}`; }
  // 按产物 target_date 精确筛选：必须在 LIMIT 之前生效，否则老日期会被最近的记录挤出窗口
  if (options.date) { params.push(options.date); filter += ` AND (${ENVELOPE_SQL})->>'target_date' = $${params.length}`; }
  if (options.forDate) { params.push(options.forDate); filter += ` AND (${ENVELOPE_SQL})->>'for_date' = $${params.length}`; }
  if (options.runId) { params.push(options.runId); filter += ` AND id = $${params.length}::bigint`; }
  // 正式版查询：替身/演练/迟到/回放一律不返回，哪怕提交回执已齐全
  if (options.formalOnly) filter += ` AND (${ENVELOPE_SQL})->>'formal' = 'true'`;
  params.push(Math.min(Math.max(options.limit ?? 20, 1), 100));
  const { rows } = await db.query<{ run_id: string; envelope: ExpectationEnvelope | null }>(
    `SELECT id::text AS run_id, (${ENVELOPE_SQL}) AS envelope FROM job_run
      WHERE artifacts->0->>'schema' = $1${filter}
      ORDER BY id DESC LIMIT $${params.length}`,
    params,
  );
  const legacy = rows
    .filter((row): row is { run_id: string; envelope: ExpectationEnvelope } => !!row.envelope)
    .map((row) => ({ ...row.envelope, run_id: row.run_id }));
  // 新协议正式产物：合并同一读面，去重后按实际发布顺序（运行号）倒序。
  // 失败/缺回执/回放的新版不会进这里（formal 由 commit 判定），旧深链不受影响。
  // 新读源始终参与：formalOnly 只过滤资格，不决定是否查询（否则首页/next-open 永远看不到新版）
  const merged = await newProtocolFormalRows(db, options);
  const seen = new Set(legacy.map((row) => `${row.target_date}|${row.for_date ?? ""}|${row.business_key}`));
  const eligible = options.formalOnly
    ? merged.filter((row) => (row as { formal?: boolean }).formal === true)
    : merged;
  const combined = [...legacy, ...eligible.filter((row) => !seen.has(`${row.target_date}|${row.for_date ?? ""}|${row.business_key}`))]
    // 按真实发布时间排序（转成时间戳再比），运行号只作同一时刻的稳定次序
    .sort((a, b) => (Date.parse(String(b.created_at ?? "")) || 0) - (Date.parse(String(a.created_at ?? "")) || 0)
      || Number(b.run_id) - Number(a.run_id));
  return combined.slice(0, Math.min(Math.max(options.limit ?? 20, 1), 100));
}

/**
 * 新协议（统一流水线）的正式大盘结果 → 旧读面形状。
 * 只取 formal=true 的行；同一 (分析日, 适用日) 只保留最新一条，交给调用方按发布顺序合并。
 */
async function newProtocolFormalRows(
  db: pg.Pool,
  options: { kind?: ExpectationKind; date?: string; forDate?: string; runId?: string; limit?: number },
): Promise<Array<ExpectationEnvelope & { run_id: string }>> {
  if (options.kind && options.kind !== "postclose") return [];
  const params: unknown[] = [];
  let filter = "WHERE r.pipeline_protocol IS NOT NULL";
  if (options.date) { params.push(options.date); filter += ` AND r.target_date = $${params.length}::date`; }
  if (options.forDate) { params.push(options.forDate); filter += ` AND (m.recap_json->>'for_date') = $${params.length}`; }
  if (options.runId) { params.push(options.runId); filter += ` AND r.id = $${params.length}::bigint`; }
  params.push(Math.min(Math.max(options.limit ?? 20, 1), 100));
  const { rows } = await db.query<{
    run_id: string; target_date: string; for_date: string | null;
    commentary: MarketCommentary | null; indices: unknown; published_at: string;
    gaps: string[] | null; run_snapshot: Record<string, unknown> | null;
  }>(
    `SELECT r.id::text AS run_id, r.target_date::text AS target_date,
            m.recap_json->>'for_date' AS for_date, m.commentary_json AS commentary,
            m.indices_json AS indices, m.gaps_json AS gaps, r.run_snapshot AS run_snapshot,
            COALESCE(i.published_at, r.finished_at, r.created_at)::text AS published_at
       FROM market_analysis_result m
       JOIN job_run r ON r.id = m.run_id
       LEFT JOIN analysis_run_index i ON i.run_id = r.id
      ${filter}
        AND m.recap_json->>'formal' = 'true'
      ORDER BY COALESCE(i.published_at, r.finished_at, r.created_at) DESC, r.id DESC LIMIT $${params.length}`,
    params,
  );
  return rows.map((row) => ({
    schema: EXPECTATION_SCHEMA, namespace: PLAN_NAMESPACE, output_type: "market_expectation",
    kind: "postclose", artifact_class: "formal", version_id: `run:${row.run_id}`,
    business_key: `run:${row.run_id}`, target_date: row.target_date,
    plan_date: row.target_date, for_date: row.for_date ?? row.target_date,
    rules_version: RULES_VERSION, generator: "model",
    scenarios: [], indices: (row.indices ?? []) as never,
    ...(row.commentary ? { commentary: row.commentary } : {}),
    formal: true, non_formal_reason: null, late: false,
    // created_at 一律用真实发布时刻，绝不拿分析时点冒充发布顺序
    created_at: row.published_at, run_id: row.run_id,
  } as unknown as ExpectationEnvelope & { run_id: string }));
}

/**
 * 分析日 D 的「下一交易日预期」：只认盘后任务、target_date=D、for_date=交易日历 nextOpen(D) 的已发布版本。
 * 盘前调整不混进这里（它面向的是 D 当天），执行记录（没有预期产物）也不会出现。
 * 过滤在分页之前生效；无结果就是未发布，不回退到当日盘前或更早历史。
 */
export async function listNextOpenExpectations(
  db: pg.Pool,
  date: string,
): Promise<{
  date: string;
  for_date: string | null;
  versions: Array<ExpectationEnvelope & { run_id: string }>;
  pagination: { limit: number; returned: number };
}> {
  const forDate = await nextOpenDay(db, date);
  if (!forDate) return { date, for_date: null, versions: [], pagination: { limit: 0, returned: 0 } };
  const limit = 20;
  const versions = await listExpectations(db, {
    kind: "postclose", date, forDate, limit,
  });
  return { date, for_date: forDate, versions, pagination: { limit, returned: versions.length } };
}

/**
 * 执行器装配：替身已退役，llm 走真实模型接线（显式配置才装配）。
 * 未配置一律拒绝，不用硬编码概率充数。
 */
export function resolveMarketExecutor(pool: pg.Pool): MarketAgentExecutor | undefined {
  const kind = (process.env.WORKBENCH_MARKET_EXECUTOR ?? "").trim();
  if (kind === "") return undefined;
  if (kind === "stub") {
    // 已退役隔离走查：运行实例不再装配替身执行器
    throw new ApiError(409, "STUB_FORBIDDEN", "运行实例不提供大盘替身执行器，请配置 llm");
  }
  if (kind === "llm") return createLlmMarketExecutor(pool);
  throw new ApiError(501, "EXECUTOR_NOT_CONFIGURED", `未接入的大盘执行器：${kind}`);
}
