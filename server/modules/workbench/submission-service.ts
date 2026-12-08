// 分支提交服务：Agent 用工具提交结构化结论，系统负责准入、幂等与审计。
//
// 契约（Code Master 定稿）：
// - 运行器绑定 run/branch/stage，模型不能指定身份、目标日、正式标记或入池状态；
// - 只允许提交本分支冻结事实里的证据，目标日必须与运行快照一致；
// - 幂等键 (run_id, branch_id, stage, schema_version)：同内容返回原回执，不同内容 409，修订另开版本；
// - 审计写 agent_tool_audit，记录身份版本、工具、时点、内容摘要与结果原因，不造会话、不记密钥。
import crypto from "node:crypto";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import type { Db } from "../../scheduler/types.js";
import type { MarketCommentary } from "./market-expectation-service.js";
import { readSectorEvidenceBranch } from "./sector-evidence.js";
import { RUN_SNAPSHOT_SCHEMA, STAGE_TOOLS } from "../../scheduler/run-snapshot.js";
import { assertBranchTool, loadFrozenBranch, readRunSnapshot } from "../../scheduler/frozen-identity.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "../analysis/types.js";
import {
  BREADTH_TOOL, INTRADAY_TOOL, MESSAGES_TOOL, SECTOR_TOOL,
} from "../analysis/market-read/context-tools.js";

export const SUBMISSION_SCHEMA_VERSION = "submission.v1";

export const MARKET_INDEX_CODES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"] as const;
const B_POINT_STATES = ["有条件", "暂无", "待核"] as const;

export interface MarketConclusionInput {
  run_id: string;
  branch_id: string;
  /** 本次执行的领取代次；不传（旧协议）不作代次校验。 */
  attempt?: number | null;
  /** 指数稳定代码；四个指数各提交一次。 */
  index_code: string;
  trend_summary: string;
  scenarios: Array<{
    key: "bull" | "base" | "bear";
    probability: number;
    path_hint: string;
    invalidation: string;
    /** 每种情景各有 B 点：有条件 / 暂无 / 待核，附触发依据或缺口。 */
    b_point: { state: (typeof B_POINT_STATES)[number]; trigger: string | null; missing: string | null };
  }>;
  facts_refs: string[];
  evidence_refs: string[];
  /** 盘前任务必填：维持或调整上一正式盘后预期。 */
  decision?: "maintain" | "adjust";
  /** decision=adjust 时必填：依据哪些事实调整。 */
  adjust_reason?: string;
}

export type SectorStagedStage = "boards" | "candidates" | "complete";

export interface SectorSelectionInput {
  run_id: string;
  branch_id: string;
  /** 本次执行的领取代次；不传（旧协议）不作代次校验。 */
  attempt?: number | null;
  /**
   * 分批提交阶段：boards 先交板块判断，candidates 分批交候选与介入依据，complete 显式收尾。
   * 不传 = 旧的一次性提交（历史运行与旧批次照旧可用），等价于"交完即完成"。
   */
  stage?: SectorStagedStage;
  empty_reason?: string;
  boards: Array<{ board_code: string; reason: string; evidence_refs: string[] }>;
  candidates: Array<{
    code: string;
    /** 所属板块：入池按 (board_code, code) 校验当日成分，跨板块各留一份来源。 */
    board_code: string;
    reason: string;
    evidence_refs: string[];
    indicators: Array<{ name: string; value: string; unit: string | null; observed_at: string; evidence_ref: string }>;
    entry: {
      target_date: string;
      status: "到位" | "待触发";
      price_zone: string | null;
      condition: string;
      invalidation: string;
    };
  }>;
}

export interface SubmissionReceipt {
  submission_id: string;
  run_id: string;
  branch_id: string;
  stage: string;
  schema_version: string;
  version_no: number;
  digest: string;
  /** 相同内容重复提交时为 true，返回的是原回执。 */
  reused: boolean;
  /** 分批提交的进度回执：模型据此判断还差哪一批。 */
  boards_count?: number;
  candidates_count?: number;
  completed?: boolean;
  snapshot_for_date?: string | null;
}



function digestOf(content: unknown): string {
  return crypto.createHash("sha256").update(JSON.stringify(content)).digest("hex");
}

async function loadRunContext(db: Db, runId: string, attempt?: number | null) {
  const row = await db.query<{
    id: string; task_code: string; target_date: string; run_snapshot: Record<string, unknown>;
    attempt_count: number; pipeline_protocol: string | null;
  }>(
    `SELECT r.id::text, d.code AS task_code, r.target_date::text AS target_date, r.run_snapshot,
            r.attempt_count, r.pipeline_protocol
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1::bigint`,
    [runId],
  );
  const run = row.rows[0];
  if (!run) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
  // 被回收的旧尝试不能补写回执：它的模型调用已经不再代表这次运行
  if (attempt !== undefined && attempt !== null && Number(run.attempt_count) !== Number(attempt)) {
    throw new ApiError(409, "ATTEMPT_SUPERSEDED",
      `本次执行是第 ${attempt} 次尝试，运行已被第 ${run.attempt_count} 次接管，拒绝写入回执`);
  }
  const snapshot = run.run_snapshot ?? {};
  if ((snapshot as { schema?: string }).schema !== RUN_SNAPSHOT_SCHEMA) {
    throw new ApiError(409, "RUN_SNAPSHOT_MISSING", "本次运行没有冻结快照，拒绝接收提交");
  }
  return { ...run, snapshot };
}

/**
 * 回执写入前的权威校验：在写入的同一个事务里锁住运行行。
 * 新协议运行必须带代次且处于活动阶段；旧协议运行保持兼容（不校验代次与阶段）。
 * 这样即使"外层校验通过之后、落库之前"运行被另一次尝试接管，也插不进去。
 */
async function assertWritableRun(
  client: Db,
  runId: string,
  attempt?: number | null,
): Promise<void> {
  const { rows } = await client.query<{
    attempt_count: number; status: string; pipeline_protocol: string | null;
  }>(
    "SELECT attempt_count, status, pipeline_protocol FROM job_run WHERE id = $1::bigint FOR UPDATE",
    [runId],
  );
  const run = rows[0];
  if (!run) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
  if (!run.pipeline_protocol) return;
  if (attempt === undefined || attempt === null) {
    throw new ApiError(409, "ATTEMPT_REQUIRED", "统一流水线运行必须带本次领取代次才能写回执");
  }
  if (Number(run.attempt_count) !== Number(attempt)) {
    throw new ApiError(409, "ATTEMPT_SUPERSEDED",
      `本次执行是第 ${attempt} 次尝试，运行已被第 ${run.attempt_count} 次接管，拒绝写入回执`);
  }
  // 只在实际执行分析的阶段收工具回执：排队/取数中的运行还没有模型在跑，
  // 被回收重排的旧执行者即使在排队间隙回来，也写不进来。
  if (!["running", "committing"].includes(run.status)) {
    throw new ApiError(409, "RUN_NOT_WRITABLE",
      `运行当前状态 ${run.status} 不接受工具回执（只收执行分析阶段的提交）`);
  }
}

/**
 * 证据准入：必须是本次冻结集合的成员，并带可得时点。
 * 不接受“日期/编号在上界内”的任意引用——不存在的 ref 也不能过。
 */
function assertFrozenEvidence(
  snapshot: { facts_refs: string[]; ref_times: Record<string, string>; cutoff_at: string },
  refs: string[],
): void {
  for (const ref of refs) {
    if (!snapshot.facts_refs.includes(ref)) {
      throw new ApiError(400, "EVIDENCE_NOT_FROZEN", `证据 ${ref} 不在本次冻结事实里（不接受按上界放行的任意引用）`);
    }
    const at = snapshot.ref_times[ref];
    if (!at) {
      throw new ApiError(400, "EVIDENCE_NO_TIME", `证据 ${ref} 没有可得时点，无法证明当时已存在`);
    }
    if (snapshot.cutoff_at && at > snapshot.cutoff_at) {
      throw new ApiError(400, "EVIDENCE_AFTER_CUTOFF", `证据 ${ref} 的可得时点 ${at} 晚于本次冻结截止 ${snapshot.cutoff_at}`);
    }
  }
}

/** 旧调度链路的完整事实包与消息批次也是本次运行的不可变证据。 */
async function assertMarketFrozenEvidence(db: Db, runId: string, snapshot: Awaited<ReturnType<typeof readRunSnapshot>>, refs: string[]): Promise<void> {
  const { readFactsPack } = await import("./market-facts-pack.js");
  const { readFrozenMessages } = await import("./market-facts.js");
  const [pack, messages] = await Promise.all([readFactsPack(db, runId), readFrozenMessages(db as pg.Pool, runId)]);
  const allowed = new Set(pack?.refs ?? []);
  for (const message of messages?.messages ?? []) allowed.add(message.ref);
  assertFrozenEvidence(snapshot, refs.filter((ref) => !allowed.has(ref)));
}

/**
 * 工具按需证据协议的回执准入：只认本运行、本冻结分支经工具实际取得并已落账的引用。
 * 旧 facts.refs、未请求、本轮未返回或别支的证据一律不接受；不平行再存一份引用。
 */
async function assertRecordedEvidence(
  db: Db,
  input: { runId: string; branchId: string; refs: string[] },
): Promise<void> {
  if (input.refs.length === 0) return;
  const { rows } = await db.query<{
    payload: { rows?: Array<{ code?: string; date?: string; ref?: string }>; refs?: unknown } | null;
  }>(
    `SELECT payload_json AS payload FROM agent_tool_evidence
      WHERE run_id = $1::bigint AND branch_id = $2 AND tool_name = ANY($3::text[])
      ORDER BY id`,
    // 日线工具名与日线读工具同源字面量；分时/广度用共享常量，避免两处各写一份。
    [input.runId, input.branchId, [
      "read_index_daily_bars", INTRADAY_TOOL, BREADTH_TOOL, SECTOR_TOOL, MESSAGES_TOOL,
    ]],
  );
  const recorded = new Set<string>();
  for (const row of rows) {
    if (Array.isArray(row.payload?.refs)) {
      for (const ref of row.payload.refs) if (typeof ref === "string" && ref) recorded.add(ref);
    }
    for (const item of row.payload?.rows ?? []) {
      if (!item.code || !item.date) continue;
      recorded.add(item.ref ?? `market_bar:${item.code}:${item.date}`);
    }
  }
  for (const ref of input.refs) {
    if (!recorded.has(ref)) {
      throw new ApiError(400, "EVIDENCE_NOT_RECORDED",
        `证据 ${ref} 不是本次运行由工具实际取得并已落账的事实（不接受旧引用、未请求或别支证据）`);
    }
  }
}

/**
 * 板块工具按需协议的回执准入：只认本运行、本分支经板块读工具实际取得并已落账的引用。
 * 旧 v1 仍走短号账（sector-evidence）；这里只给证据协议用，避免把另一套规则混进来。
 */
async function assertRecordedSectorEvidence(
  db: Db,
  input: { runId: string; branchId: string; refs: string[] },
): Promise<void> {
  if (input.refs.length === 0) return;
  const { rows } = await db.query<{
    payload: { refs?: unknown; members?: Array<{ ref?: unknown }> } | null;
  }>(
    `SELECT payload_json AS payload FROM agent_tool_evidence
      WHERE run_id = $1::bigint AND branch_id = $2 AND tool_name = ANY($3::text[])
      ORDER BY id`,
    [input.runId, input.branchId, ["read_sector_boards", "read_board_members"]],
  );
  const recorded = new Set<string>();
  for (const row of rows) {
    if (Array.isArray(row.payload?.refs)) {
      for (const ref of row.payload.refs) if (typeof ref === "string" && ref) recorded.add(ref);
    }
    for (const member of row.payload?.members ?? []) {
      if (typeof member?.ref === "string" && member.ref) recorded.add(member.ref);
    }
  }
  for (const ref of input.refs) {
    if (!recorded.has(ref)) {
      throw new ApiError(400, "EVIDENCE_NOT_RECORDED",
        `证据 ${ref} 不是本次运行由本分支工具实际取得并已落账的事实（不接受旧引用、未请求或别支证据）`);
    }
  }
}

/**
 * 成分归属：用本次运行冻结的名单校验，不查当前目录。
 * 入队后补录/更正历史成分只影响新运行；旧运行重试仍按自己的快照判定。
 */
function assertBoardMembership(
  snapshot: { board_members?: Record<string, string[]> },
  pairs: Array<{ board_code: string; code: string }>,
): void {
  if (pairs.length === 0) return;
  const frozen = snapshot.board_members ?? {};
  if (Object.keys(frozen).length === 0) {
    throw new ApiError(409, "SNAPSHOT_MEMBERSHIP_MISSING",
      "本次运行没有冻结板块成分，无法证明归属；请重新入队，不用当前目录补证");
  }
  const missing = pairs.filter((pair) => !(frozen[pair.board_code] ?? []).includes(pair.code));
  if (missing.length > 0) {
    throw new ApiError(400, "BOARD_MEMBERSHIP_MISMATCH",
      `以下标的不在本次运行冻结的成分名单里：${missing.map((pair) => `${pair.code}→${pair.board_code}`).join("、")}`);
  }
}

/**
 * 板块证据：分析日由运行固定，板块必须当日存在、标的中文日必须有日线。
 * 这不是“按上界放行任意引用”——日期钉死在本次运行目标日，且成员归属另行按当日成分校验。
 */
async function assertSectorEvidence(
  db: Db,
  analysisDate: string,
  refs: string[],
): Promise<void> {
  for (const ref of refs) {
    const boardMatch = /^(?:board|sector):([^:]+):(\d{4}-\d{2}-\d{2})$/u.exec(ref);
    if (boardMatch) {
      if (boardMatch[2] !== analysisDate) {
        throw new ApiError(400, "EVIDENCE_DATE_MISMATCH", `证据 ${ref} 的日期不是分析日 ${analysisDate}`);
      }
      const found = await db.query(
        `SELECT 1 FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
          WHERE i.code = $1 AND b.active LIMIT 1`, [boardMatch[1]]);
      if (found.rows.length === 0) throw new ApiError(400, "EVIDENCE_NOT_EXIST", `板块 ${boardMatch[1]} 不存在或未启用`);
      continue;
    }
    const barMatch = /^market_bar:([^:]+):(\d{4}-\d{2}-\d{2})$/u.exec(ref);
    if (barMatch) {
      if (barMatch[2] !== analysisDate) {
        throw new ApiError(400, "EVIDENCE_DATE_MISMATCH", `证据 ${ref} 的日期不是分析日 ${analysisDate}`);
      }
      const found = await db.query(
        `SELECT 1 FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
          WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date LIMIT 1`, [barMatch[1], analysisDate]);
      if (found.rows.length === 0) throw new ApiError(400, "EVIDENCE_NOT_EXIST", `标的 ${barMatch[1]} 在 ${analysisDate} 没有日线`);
      continue;
    }
    // 估值/财报/分红：按"实际落库记录"校验，不要求日期等于分析日。
    // 这些数据是本次按需补采或库内已有，记录本身带真实可得时点，日期可以是更早的估值日或报告期。
    const valuationMatch = /^valuation_snapshot:([^:]+):(\d{4}-\d{2}-\d{2})$/u.exec(ref);
    if (valuationMatch) {
      const found = await db.query(
        `SELECT 1 FROM valuation_snapshot v JOIN market_instrument i ON i.id = v.instrument_id
          WHERE i.code = $1 AND v.as_of_date = $2::date LIMIT 1`, [valuationMatch[1], valuationMatch[2]]);
      if (found.rows.length === 0) throw new ApiError(400, "EVIDENCE_NOT_EXIST", `估值快照 ${ref} 不存在`);
      continue;
    }
    const fundamentalMatch = /^fundamental_snapshot:([^:]+):(\d{4}-\d{2}-\d{2})$/u.exec(ref);
    if (fundamentalMatch) {
      const found = await db.query(
        `SELECT 1 FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
          WHERE i.code = $1 AND f.report_period = $2::date LIMIT 1`, [fundamentalMatch[1], fundamentalMatch[2]]);
      if (found.rows.length === 0) throw new ApiError(400, "EVIDENCE_NOT_EXIST", `财报快照 ${ref} 不存在`);
      continue;
    }
    const dividendMatch = /^market_corporate_action:([^:]+):(\d{4}-\d{2}-\d{2})$/u.exec(ref);
    if (dividendMatch) {
      const found = await db.query(
        `SELECT 1 FROM market_corporate_action a JOIN market_instrument i ON i.id = a.instrument_id
          WHERE i.code = $1 AND a.ex_date = $2::date LIMIT 1`, [dividendMatch[1], dividendMatch[2]]);
      if (found.rows.length === 0) throw new ApiError(400, "EVIDENCE_NOT_EXIST", `分红记录 ${ref} 不存在`);
      continue;
    }
    throw new ApiError(400, "EVIDENCE_OUT_OF_SCOPE", `板块提交不接受证据 ${ref}`);
  }
}

/** 证据必须来自本次冻结事实集合（格式：market_bar:CODE:DATE / news:ID / recap:VERSION 等）。 */
function assertEvidence(evidence: string[], allowedPrefixes: string[]) {
  for (const ref of evidence) {
    if (typeof ref !== "string" || !allowedPrefixes.some((prefix) => ref.startsWith(prefix))) {
      throw new ApiError(400, "EVIDENCE_OUT_OF_SCOPE", `证据 ${ref} 不在本分支冻结事实里`);
    }
  }
}

async function persistSubmission(
  db: Db,
  input: {
    runId: string; taskCode: string; branchId: string; stage: string;
    content: unknown; agentId: string | null; agentVersionId: string | null; modelId: string | null;
    /** 分批提交：内容变化时追加新版本，而不是按"一份提交"拒绝。 */
    newVersion?: boolean;
    /** 本次执行的领取代次：落库事务内按它锁行复核，外层校验之后被接管也写不进来。 */
    attempt?: number | null;
    /** 证据协议：回执所属冻结主分支；branch_id 仍按指数分支去重。 */
    agentBranchId?: string | null;
  },
): Promise<SubmissionReceipt> {
  const digest = digestOf(input.content);
  return inServiceTransaction(db as pg.Pool, async (client) => {
    await assertWritableRun(client, input.runId, input.attempt);
    // 幂等：先锁同一分支键，避免并发重复提交各写一条
    await client.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [
      `${input.runId}:${input.branchId}:${input.stage}:${SUBMISSION_SCHEMA_VERSION}`,
    ]);
    const existing = await client.query<{ id: string; version_no: number; digest: string }>(
      `SELECT id::text, version_no, digest FROM task_submission
        WHERE run_id = $1::bigint AND branch_id = $2 AND stage = $3 AND schema_version = $4
        ORDER BY version_no DESC LIMIT 1`,
      [input.runId, input.branchId, input.stage, SUBMISSION_SCHEMA_VERSION],
    );
    const current = existing.rows[0];
    if (current && current.digest === digest) {
      return {
        submission_id: current.id, run_id: input.runId, branch_id: input.branchId,
        stage: input.stage, schema_version: SUBMISSION_SCHEMA_VERSION,
        version_no: current.version_no, digest, reused: true,
      };
    }
    if (current && !input.newVersion) {
      throw new ApiError(
        409, "SUBMISSION_CONFLICT",
        `本次运行的 ${input.branchId}/${input.stage} 已提交过不同内容（v${current.version_no}）；修订请另开版本，不能覆盖`,
      );
    }
    const inserted = await client.query<{ id: string; version_no: number }>(
      `INSERT INTO task_submission
         (run_id, task_code, branch_id, stage, schema_version, version_no, agent_id, agent_version_id, model_id, content, digest, agent_branch_id)
       VALUES ($1::bigint, $2, $3, $4, $5, $6, $7::bigint, $8::bigint, $9::bigint, $10::jsonb, $11, $12)
       RETURNING id::text, version_no`,
      [input.runId, input.taskCode, input.branchId, input.stage, SUBMISSION_SCHEMA_VERSION,
        (current?.version_no ?? 0) + 1,
        input.agentId, input.agentVersionId, input.modelId, JSON.stringify(input.content), digest,
        input.agentBranchId ?? null],
    );
    const row = inserted.rows[0]!;
    // 审计是提交的一部分：写不进去就明确失败，不把“没记录”说成通过
    try {
      await client.query(
        `INSERT INTO agent_tool_audit (tool_name, args, result_sha256, status)
         VALUES ($1, $2::jsonb, $3, 'ok')`,
        [`submit_${input.stage}`,
          JSON.stringify({
            run_id: input.runId, branch_id: input.branchId, agent_id: input.agentId,
            agent_version_id: input.agentVersionId, model_id: input.modelId, submission_id: row.id,
          }),
          digest],
      );
    } catch (error) {
      throw new ApiError(
        500, "AUDIT_WRITE_FAILED",
        `提交已生成但审计写入失败，未记录为通过：${(error as Error).message}`,
      );
    }
    return {
      submission_id: row.id, run_id: input.runId, branch_id: input.branchId, stage: input.stage,
      schema_version: SUBMISSION_SCHEMA_VERSION, version_no: row.version_no, digest, reused: false,
    };
  });
}

/** 大盘分支提交：按指数代码分支，四个指数各一条；概率须合计 100。 */
/** 盘面解读提交输入：正文 + 有证据的发现 + 反证 + 改判条件 + 缺项。 */
export interface MarketCommentaryInput {
  run_id: string;
  /** 本次执行的领取代次；不传（旧协议）不作代次校验。 */
  attempt?: number | null;
  summary: string;
  findings: Array<{ title: string; detail: string; evidence_refs: string[]; counter?: string | null }>;
  invalidation: string;
  gaps?: string[];
  facts_refs?: string[];
  evidence_refs?: string[];
}

/**
 * 盘后盘面解读：一次运行只收一份，先于逐指数预期。
 * 校验只盯可核事实：证据必须来自本次冻结引用，判断不必按固定类别写。
 */
export async function submitMarketCommentary(db: Db, input: MarketCommentaryInput): Promise<SubmissionReceipt> {
  const run = await loadRunContext(db, input.run_id, input.attempt);
  if (run.task_code !== "market_postclose_expectation") {
    throw new ApiError(400, "TOOL_NOT_GRANTED", `任务 ${run.task_code} 不接受盘面解读提交`);
  }
  const summary = typeof input.summary === "string" ? input.summary.trim() : "";
  if (!summary) throw new ApiError(400, "COMMENTARY_SUMMARY_MISSING", "盘面解读必须给一段总判断");
  const findings = Array.isArray(input.findings) ? input.findings : [];
  if (findings.length === 0) {
    throw new ApiError(400, "COMMENTARY_FINDINGS_MISSING", "盘面解读至少要给一条有证据的发现");
  }
  const normalized = findings.map((finding, position) => {
    const title = typeof finding.title === "string" ? finding.title.trim() : "";
    const detail = typeof finding.detail === "string" ? finding.detail.trim() : "";
    // 证据可以空（缺数时按已有材料说话），但有发现就必须能落到具体现象
    if (!title || !detail) {
      throw new ApiError(400, "COMMENTARY_FINDING_INCOMPLETE", `第 ${position + 1} 条发现缺标题或说明`);
    }
    const refs = Array.isArray(finding.evidence_refs) ? finding.evidence_refs.filter((ref): ref is string => typeof ref === "string" && ref.length > 0) : [];
    const counter = typeof finding.counter === "string" && finding.counter.trim() ? finding.counter.trim() : null;
    return { title, detail, evidence_refs: refs, ...(counter ? { counter } : {}) };
  });
  const invalidation = typeof input.invalidation === "string" ? input.invalidation.trim() : "";
  if (!invalidation) {
    throw new ApiError(400, "COMMENTARY_INVALIDATION_MISSING", "盘面解读必须写明什么变化会改判");
  }
  const gaps = Array.isArray(input.gaps)
    ? input.gaps.map((gap) => String(gap).trim()).filter((gap) => gap.length > 0) : [];
  const refs = [...(input.facts_refs ?? []), ...(input.evidence_refs ?? [])]
    .concat(normalized.flatMap((finding) => finding.evidence_refs));
  assertEvidence(refs, ["market_bar:", "news:", "recap:", "expectation:", "sector:", "market_breadth:", "market_structure:", "intraday_"]);
  const evidenceMode = run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA;
  // 证据协议的盘面解读必须有可核引用：空引用等于用未取到的数据下判断。
  if (evidenceMode && refs.length === 0) {
    throw new ApiError(400, "EVIDENCE_REFS_REQUIRED",
      "证据协议的盘面解读必须引用本轮模型请求里已收到的行情证据，不接受无引用提交");
  }
  const snapshot = await readRunSnapshot(db as pg.Pool, input.run_id);
  const branch = snapshot.agents[0];
  if (!branch) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的执行分支");
  const identity = await loadFrozenBranch(db as pg.Pool, { runId: input.run_id, branchId: branch.branch_id });
  assertBranchTool(identity, "submit_market_commentary", STAGE_TOOLS.market);
  if (evidenceMode) {
    await assertRecordedEvidence(db, { runId: input.run_id, branchId: branch.branch_id, refs });
  } else {
    await assertMarketFrozenEvidence(db, input.run_id, snapshot, refs);
  }
  return persistSubmission(db, {
    runId: input.run_id, taskCode: run.task_code, branchId: branch.branch_id,
    stage: "market_commentary",
    content: { summary, findings: normalized, invalidation, gaps },
    agentId: identity.agent_id, agentVersionId: identity.agent_version_id, modelId: identity.model_id,
    attempt: input.attempt,
    // 证据协议记下来源冻结主分支，第二段只认同一分支同一版本交的盘面解读。
    agentBranchId: evidenceMode ? branch.branch_id : null,
  });
}

/** 本次运行是否已收到盘面解读：盘后预期必须先有它。 */
export interface MarketSubmissionScope {
  /** 盘面解读写入时的冻结主分支（agent:<id>）。 */
  branchId?: string | null;
  /** 四指数回执的物理指数分支（index:<code>），按它可精确定位单指数。 */
  agentVersionId?: string | null;
  /** 证据协议回执来源冻结主分支；用于排除同版本别支。 */
  agentBranchId?: string | null;
}

export async function marketCommentaryOf(
  db: Db, runId: string, scope: MarketSubmissionScope = {},
): Promise<MarketCommentary | null> {
  const { rows } = await db.query<{ content: unknown }>(
    `SELECT content FROM task_submission
      WHERE run_id = $1::bigint AND stage = 'market_commentary'
        AND ($2::text IS NULL OR branch_id = $2)
        AND ($3::text IS NULL OR agent_version_id = $3::bigint)
        AND ($4::text IS NULL OR agent_branch_id = $4)
      ORDER BY id DESC LIMIT 1`,
    [runId, scope.branchId ?? null, scope.agentVersionId ?? null, scope.agentBranchId ?? null],
  );
  const content = rows[0]?.content as MarketCommentary | undefined;
  return content ?? null;
}

export async function submitMarketConclusion(
  db: Db,
  input: MarketConclusionInput,
  options: { storageBranchId?: string | null; agentBranchId?: string | null } = {},
): Promise<SubmissionReceipt> {
  const run = await loadRunContext(db, input.run_id, input.attempt);
  if (run.task_code !== "market_postclose_expectation" && run.task_code !== "market_preopen_adjust") {
    throw new ApiError(400, "TOOL_NOT_GRANTED", `任务 ${run.task_code} 不接受大盘结论提交`);
  }
  if (!(MARKET_INDEX_CODES as readonly string[]).includes(input.index_code)) {
    throw new ApiError(400, "INDEX_NOT_SUPPORTED", `${input.index_code} 不在四个重点指数内`);
  }
  const keys = input.scenarios.map((item) => item.key);
  if (input.scenarios.length !== 3 || new Set(keys).size !== 3
    || !["bull", "base", "bear"].every((key) => keys.includes(key as "bull" | "base" | "bear"))) {
    throw new ApiError(400, "SCENARIO_KEYS_INVALID", "必须正好三条情景且键为 bull/base/bear，不能重复");
  }
  for (const scenario of input.scenarios) {
    if (!Number.isInteger(scenario.probability) || scenario.probability < 0 || scenario.probability > 100) {
      throw new ApiError(400, "SCENARIO_PROBABILITY_INVALID", `${scenario.key} 的概率必须是 0–100 的整数`);
    }
    const bPoint = scenario.b_point;
    if (!bPoint || !B_POINT_STATES.includes(bPoint.state)) {
      throw new ApiError(400, "B_POINT_INVALID", `${scenario.key} 的 b_point.state 只能是 有条件/暂无/待核`);
    }
    if (bPoint.state === "有条件" && !bPoint.trigger) {
      throw new ApiError(400, "B_POINT_TRIGGER_MISSING", `${scenario.key} 的 B 点为“有条件”时必须写明触发条件`);
    }
    if (bPoint.state === "待核" && !bPoint.missing) {
      throw new ApiError(400, "B_POINT_MISSING_REASON", `${scenario.key} 的 B 点为“待核”时必须写明缺什么事实`);
    }
  }
  const total = input.scenarios.reduce((sum, item) => sum + item.probability, 0);
  if (total !== 100) throw new ApiError(400, "SCENARIO_PROBABILITY_INVALID", `三档情景概率必须合计 100，当前 ${total}`);
  // 盘前调整必须明确维持或调整；调整要写明原因，否则产物没有可核依据
  if (run.task_code === "market_preopen_adjust") {
    const decision = (input as { decision?: unknown }).decision;
    if (decision !== "maintain" && decision !== "adjust") {
      throw new ApiError(400, "PREOPEN_DECISION_MISSING", "盘前提交必须给 decision=maintain|adjust");
    }
    const reason = (input as { adjust_reason?: unknown }).adjust_reason;
    if (decision === "adjust" && (typeof reason !== "string" || reason.trim().length === 0)) {
      throw new ApiError(400, "PREOPEN_REASON_MISSING", "decision=adjust 时必须写明 adjust_reason");
    }
  }
  assertEvidence([...input.facts_refs, ...input.evidence_refs], ["market_bar:", "news:", "recap:", "expectation:", "intraday_", "market_breadth:", "sector:", "market_structure:"]);
  // 授权按分支：只有冻结了 submit_market_conclusion 的分支才能提交
  const evidenceMode = run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA;
  const snapshot = await readRunSnapshot(db as pg.Pool, input.run_id);
  const branch = snapshot.agents[0];
  if (!branch) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的执行分支");
  const identity = await loadFrozenBranch(db as pg.Pool, { runId: input.run_id, branchId: branch.branch_id });
  assertBranchTool(identity, "submit_market_conclusion", STAGE_TOOLS.market);
  // 盘后双段：必须先有同一冻结主分支、同一版本交的盘面解读；版本不同或别支的不能许可第二段。
  if (run.task_code === "market_postclose_expectation") {
    const commentary = evidenceMode
      ? await marketCommentaryOf(db, input.run_id, {
        branchId: branch.branch_id,
        agentVersionId: branch.agent_version_id,
        agentBranchId: branch.branch_id,
      })
      : await marketCommentaryOf(db, input.run_id, { branchId: branch.branch_id });
    if (!commentary) {
      throw new ApiError(400, "COMMENTARY_REQUIRED",
        "盘后必须先提交「今日盘面解读」（submit_market_commentary），再交逐指数预期");
    }
  }
  if (evidenceMode) {
    // 逐指数预期必须引用本指数在目标日的合格行情证据，不能只引别的指数或更早的日线。
    const targetRef = `market_bar:${input.index_code}:${run.target_date}`;
    if (![...input.facts_refs, ...input.evidence_refs].includes(targetRef)) {
      throw new ApiError(400, "EVIDENCE_INDEX_MISMATCH",
        `${input.index_code} 的结论必须引用目标日 ${run.target_date} 的本指数行情证据 ${targetRef}`);
    }
    await assertRecordedEvidence(db, {
      runId: input.run_id, branchId: branch.branch_id,
      refs: [...input.facts_refs, ...input.evidence_refs],
    });
  } else {
    await assertMarketFrozenEvidence(db, input.run_id, snapshot, [...input.facts_refs, ...input.evidence_refs]);
  }
  return persistSubmission(db, {
    runId: input.run_id, taskCode: run.task_code,
    branchId: `index:${input.index_code}`,
    stage: "market_conclusion", content: input,
    agentId: identity.agent_id, agentVersionId: identity.agent_version_id, modelId: identity.model_id,
    attempt: input.attempt,
    // 物理指数分支仍用于按指数去重；另存来源冻结主分支用于读取隔离。
    agentBranchId: options.agentBranchId ?? (evidenceMode ? branch.branch_id : null),
  });
}

/** 分批提交的阶段名：与 tool 的 stage 一一对应，回执与续跑都按它回读。 */
export const SECTOR_STAGE = {
  boards: "sector_boards",
  candidates: "sector_candidates",
  complete: "sector_complete",
  legacy: "sector_selection",
} as const;

/**
 * 提交载荷不合法时的可执行提示：只给下一合法阶段与该阶段最小字段示例，
 * 不放宽成员/板块校验，也不把中间回执当完成。
 */
export function sectorStagePayloadHint(staged: {
  boards: unknown | null; candidates: unknown[]; completed: boolean;
}): string {
  if (staged.completed) {
    return "本分支已显式完成：不要再提交，回执已落账；需要补充只能回读已接受的回执。";
  }
  if (!Array.isArray(staged.boards)) {
    return '下一合法阶段：boards，最小载荷 {"stage":"boards","boards":[{"board_code":"<本次摘要里的板块代码>",'
      + '"name":"<板块名>","reason":"<为什么关注>","evidence_refs":["sector:<board_code>:<YYYY-MM-DD>"]}]}';
  }
  return '下一合法阶段：candidates，最小载荷 {"stage":"candidates","candidates":[{"code":"<600000.SH 形式>",'
    + '"board_code":"<该标的所属的本次板块代码>","reason":"<入选理由>","evidence_refs":["market_bar:<code>:<YYYY-MM-DD>"],'
    + '"indicators":[{"name":"收盘","value":"<数字>","unit":"元","observed_at":"<YYYY-MM-DD>T15:00:00+08:00",'
    + '"evidence_ref":"market_bar:<code>:<YYYY-MM-DD>"}],"entry":{"target_date":"<下一开市日>",'
    + '"status":"待触发","condition":"<触发条件>","invalidation":"<失效条件>"}}]}；没有剩余候选则交 '
    + '{"stage":"complete","empty_reason":"<为什么没有候选>"}';
}

/** 板块分支提交：每个 Agent 一条；候选必须给下一开市日与触发/失效条件。 */
export async function submitSectorSelection(db: Db, input: SectorSelectionInput): Promise<SubmissionReceipt> {
  const scope = await loadSectorScope(db, input);
  const protocol = scope.snapshot.sector_submission_protocol;
  if (protocol === undefined && input.stage === undefined) return submitSectorSelectionOnce(db, input, scope);
  if (protocol !== "staged.v1" || !["boards", "candidates", "complete"].includes(input.stage ?? "")) {
    throw new ApiError(400, "SECTOR_PROTOCOL_MISMATCH",
      "提交必须遵循本次入队冻结的协议：本次是 staged.v1，stage 只能是 boards → candidates → complete（旧版一次性提交才不写 stage）");
  }
  const { stage, boards, candidates } = input;
  if ((stage === "boards" && !Array.isArray(boards)) || (stage !== "boards" && boards !== undefined && (!Array.isArray(boards) || boards.length))
    || (stage === "candidates" && (!Array.isArray(candidates) || !candidates.length || candidates.length > 3))
    || (stage !== "candidates" && candidates !== undefined && (!Array.isArray(candidates) || candidates.length))
    || (input.empty_reason !== undefined && (stage !== "complete" || typeof input.empty_reason !== "string" || !input.empty_reason.trim()))) {
    const staged = await readSectorStagedSelection(db, { runId: input.run_id, branchId: input.branch_id })
      .catch(() => ({ boards: null, candidates: [], completed: false }));
    throw new ApiError(400, "SECTOR_STAGE_PAYLOAD",
      `仅提交本阶段的数据：boards 数组、每批 1–3 只 candidates、或 complete 的空候选原因；${sectorStagePayloadHint(staged)}`);
  }
  const request = stage === "boards" ? { boards } : stage === "candidates" ? { candidates }
    : { empty_reason: input.empty_reason?.trim() ?? null };
  const key = { runId: scope.run.id, branchId: scope.identity.branch_id };
  return inServiceTransaction(db as pg.Pool, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [`sector:${key.runId}:${key.branchId}`]);
    // 先按原请求找历史回执。JSONB 比较忽略对象键顺序；已完成后只读，不重新验证可变行情。
    const { rows } = await client.query<SubmissionReceipt>(
      `SELECT id::text AS submission_id, run_id::text, branch_id, stage, schema_version, version_no, digest,
              (content->>'boards_count')::int AS boards_count, (content->>'candidates_count')::int AS candidates_count
         FROM task_submission WHERE run_id=$1::bigint AND branch_id=$2 AND stage=$3 AND schema_version=$4
          AND content->'request'=$5::jsonb ORDER BY version_no LIMIT 1`,
      [key.runId, key.branchId, SECTOR_STAGE[stage!], SUBMISSION_SCHEMA_VERSION, JSON.stringify(request)]);
    if (rows[0]) return { ...rows[0], reused: true, completed: stage === "complete", snapshot_for_date: scope.forDate };
    const state = await readSectorStagedSelection(client, key);
    if (state.completed || state.legacy) throw new ApiError(409, "BRANCH_COMPLETED", "本分支已完成，只能重取相同批次回执");
    if (stage !== "boards" && !state.boards) throw new ApiError(409, "BOARDS_NOT_SUBMITTED", "先提交本分支的板块判断");
    let merged = state.candidates;
    const refs = stage === "boards" ? boards.flatMap(b => b?.evidence_refs ?? []) : stage === "candidates"
      ? candidates.flatMap(p => [...(p?.evidence_refs ?? []), ...(p?.indicators ?? []).map(i => i?.evidence_ref)]) : [];
    if (refs.length) {
      if (scope.run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA) {
        // 工具按需协议：证据已按分支落账，按 run+branch 直接核，不另存短号账。
        await assertRecordedSectorEvidence(client, {
          runId: key.runId, branchId: scope.identity.branch_id, refs,
        });
      } else {
        const ledger = await readSectorEvidenceBranch(client, { runId: key.runId, owner: scope.identity.agent_version_id });
        const allowed = new Set(Object.values(ledger.entries).map(e => e.ref));
        if (refs.some(ref => !allowed.has(ref))) throw new ApiError(400, "EVIDENCE_NOT_PROVIDED", "只能引用本次运行实际提供给本分支的证据");
      }
    }
    if (stage === "boards") {
      if (state.boards) throw new ApiError(409, "SUBMISSION_CONFLICT", "不能覆盖已接受的板块判断");
      for (const board of boards) {
        if (!board?.reason?.trim() || !scope.snapshot.board_members[board.board_code] || !board.evidence_refs?.length) {
          throw new ApiError(400, "INVALID_SECTOR_BOARD", "板块必须属于本次冻结范围，并附入选理由和证据");
        }

      }
    } else if (stage === "candidates") {
      validateSectorCandidates(input, scope, state.boards!);
      merged = mergeCandidateBatch(merged, candidates);
    } else if (Boolean(input.empty_reason) !== (merged.length === 0)) {
      throw new ApiError(400, "EMPTY_REASON_INVALID", "仅在没有合格候选时必须提交 empty_reason 说明原因");
    }
    const counts = { boards_count: (state.boards ?? boards).length, candidates_count: merged.length };
    const receipt = await persistSubmission(client, {
      ...key, taskCode: scope.run.task_code, stage: SECTOR_STAGE[stage!], newVersion: stage === "candidates",
      content: { stage, request, ...request, ...(stage === "candidates" ? { candidates: merged } : {}), ...counts },
      agentId: scope.identity.agent_id, agentVersionId: scope.identity.agent_version_id, modelId: scope.identity.model_id,
      attempt: input.attempt,
    });
    return { ...receipt, ...counts, completed: stage === "complete", snapshot_for_date: scope.forDate };
  });
}

/** 共同前置：任务、冻结分支、授权、下一开市日；分批与一次性提交都走这里。 */
async function loadSectorScope(
  db: Db,
  input: { run_id: string; branch_id: string; attempt?: number | null },
): Promise<{
  run: Awaited<ReturnType<typeof loadRunContext>>;
  snapshot: Awaited<ReturnType<typeof readRunSnapshot>>;
  identity: Awaited<ReturnType<typeof loadFrozenBranch>>;
  forDate: string;
}> {
  const run = await loadRunContext(db, input.run_id, input.attempt);
  if (run.task_code !== "workbench_sector_analysis") {
    throw new ApiError(400, "TOOL_NOT_GRANTED", `任务 ${run.task_code} 不接受板块提交`);
  }
  const snapshot = await readRunSnapshot(db as pg.Pool, input.run_id);
  const identity = await loadFrozenBranch(db as pg.Pool, { runId: input.run_id, branchId: input.branch_id });
  assertBranchTool(identity, "submit_sector_selection", STAGE_TOOLS.sector);
  const forDate = snapshot.for_date;
  if (!forDate) throw new ApiError(409, "FOR_DATE_MISSING", "本次快照没有下一开市日，拒绝落介入结论");
  return { run, snapshot, identity, forDate };
}

function validateSectorCandidates(input: SectorSelectionInput, scope: Awaited<ReturnType<typeof loadSectorScope>>, boards: SectorSelectionInput["boards"]) {
  const { snapshot, forDate } = scope;
  const selected = new Set(boards.map((board) => board.board_code));
  const batch = input.candidates;
  for (const pick of batch) {
    if (!pick?.reason?.trim() || !pick.evidence_refs?.length || !pick.indicators?.length
      || !pick.indicators.every((i) => i?.name?.trim() && i.value?.trim() && i.observed_at?.trim() && i.evidence_ref?.trim())
      || !["到位", "待触发"].includes(pick.entry?.status)) throw new ApiError(400, "CANDIDATE_INCOMPLETE", "候选缺少理由、证据、指标或介入状态");
    if (!pick.board_code?.trim()) {
      throw new ApiError(400, "BOARD_ATTRIBUTION_MISSING", `标的 ${pick.code} 必须给出所属板块 board_code`);
    }
    if (!selected.has(pick.board_code)) {
      throw new ApiError(400, "BOARD_NOT_SELECTED", `标的 ${pick.code} 的板块 ${pick.board_code} 不在本分支入选板块里`);
    }
    if (pick.entry?.target_date !== forDate) {
      throw new ApiError(400, "TARGET_DATE_MISMATCH",
        `标的 ${pick.code} 的介入目标日应为下一开市日 ${forDate}（本次快照），收到 ${pick.entry?.target_date}`);
    }
    if (!pick.entry?.condition || !pick.entry.invalidation) {
      throw new ApiError(400, "ENTRY_INCOMPLETE", `标的 ${pick.code} 必须写明下一开市日、触发条件与失效条件`);
    }
  }
  assertBoardMembership(snapshot, batch.map((item) => ({ board_code: item.board_code, code: item.code })));
}

interface SectorBoardsContent { stage: "boards"; boards: SectorSelectionInput["boards"] }
interface SectorCandidatesContent { stage: "candidates"; candidates: SectorSelectionInput["candidates"] }

/**
 * 续跑用的已收批次：一次性旧提交、分批的板块/候选/完成各自回读。
 * 组装时优先用分批结果；旧运行没有分批回执就沿用一次性提交。
 */
export async function readSectorStagedSelection(
  db: Db,
  input: { runId: string; branchId: string },
): Promise<{
  legacy: unknown | null;
  boards: SectorSelectionInput["boards"] | null;
  candidates: SectorSelectionInput["candidates"];
  completed: boolean;
  empty_reason?: string | null;
}> {
  // 单条 SELECT 共用同一 MVCC 快照，不能拼到 complete 之后和之前两个不同版本。
  const { rows } = await db.query<{ stage: string; content: unknown }>(
    `SELECT DISTINCT ON (stage) stage, content FROM task_submission
      WHERE run_id=$1::bigint AND branch_id=$2 AND schema_version=$3 ORDER BY stage, version_no DESC`,
    [input.runId, input.branchId, SUBMISSION_SCHEMA_VERSION]);
  const byStage = new Map(rows.map(row => [row.stage, row]));
  const legacy = byStage.get(SECTOR_STAGE.legacy), boards = byStage.get(SECTOR_STAGE.boards),
    candidates = byStage.get(SECTOR_STAGE.candidates), complete = byStage.get(SECTOR_STAGE.complete);
  return {
    empty_reason: (complete?.content as { empty_reason?: string } | undefined)?.empty_reason ?? null,
    legacy: legacy?.content ?? null,
    boards: (boards?.content as SectorBoardsContent | null)?.boards ?? null,
    candidates: (candidates?.content as SectorCandidatesContent | null)?.candidates ?? [],
    completed: Boolean(complete),
  };
}

/**
 * 新批次只能追加新来源；原批重试在进入此处前已返回原回执。
 * 恢复时只补未提交的，已接受的批次仍留在累计结果里。
 */
export function mergeCandidateBatch(
  prior: SectorSelectionInput["candidates"],
  batch: SectorSelectionInput["candidates"],
): SectorSelectionInput["candidates"] {
  const merged = new Map<string, SectorSelectionInput["candidates"][number]>();
  for (const pick of [...prior, ...batch]) {
    const key = `${pick.board_code}:${pick.code}`;
    if (merged.has(key)) throw new ApiError(409, "CANDIDATE_ALREADY_RECEIVED", `候选 ${key} 已接收，补交时不要重复`);
    merged.set(key, pick);
  }
  return [...merged.values()];
}

/**
 * 组装：显式完成才算交完（空名单也是有效结论）；未完成时返回缺什么，
 * 调用方据此写可回读的失败原因，并把已收批次留在分支槽里。
 */
export function selectionFromStaged(
  staged: Awaited<ReturnType<typeof readSectorStagedSelection>>,
): { ok: true; selection: { boards: SectorSelectionInput["boards"]; candidates: SectorSelectionInput["candidates"]; empty_reason?: string | null } }
  | { ok: false; reason: string } {
  if (staged.legacy) {
    return { ok: true, selection: staged.legacy as { boards: SectorSelectionInput["boards"]; candidates: SectorSelectionInput["candidates"]; empty_reason?: string | null } };
  }
  if (!staged.completed) {
    return {
      ok: false,
      reason: `未显式完成：已收板块 ${staged.boards?.length ?? 0} 个、候选 ${staged.candidates.length} 只，`
        + "还差 stage=complete（空名单也要显式完成）",
    };
  }
  return { ok: true, selection: { boards: staged.boards ?? [], candidates: staged.candidates, empty_reason: staged.empty_reason } };
}

/** 一次性提交（旧路径）：保留原有全部校验，历史运行与旧提示词照常可用。 */
async function submitSectorSelectionOnce(db: Db, input: SectorSelectionInput, scope: Awaited<ReturnType<typeof loadSectorScope>>): Promise<SubmissionReceipt> {
  const { run, snapshot, identity, forDate } = scope;
  if (!Array.isArray(input.boards) || !Array.isArray(input.candidates)) throw new ApiError(400, "SECTOR_STAGE_PAYLOAD", "旧协议必须一次交齐 boards 与 candidates");
  for (const board of input.boards) {
    await assertSectorEvidence(db, run.target_date, board.evidence_refs ?? []);
  }
  const boards = new Set(input.boards.map((board) => board.board_code));
  for (const pick of input.candidates) {
    if (!pick.board_code?.trim()) {
      throw new ApiError(400, "BOARD_ATTRIBUTION_MISSING", `标的 ${pick.code} 必须给出所属板块 board_code`);
    }
    if (!boards.has(pick.board_code)) {
      throw new ApiError(400, "BOARD_NOT_SELECTED", `标的 ${pick.code} 的板块 ${pick.board_code} 不在本分支入选板块里`);
    }
  }
  assertBoardMembership(snapshot, input.candidates.map((item) => ({
    board_code: item.board_code, code: item.code,
  })));
  for (const candidate of input.candidates) {
    if (candidate.entry.target_date !== forDate) {
      throw new ApiError(
        400, "TARGET_DATE_MISMATCH",
        `标的 ${candidate.code} 的介入目标日应为下一开市日 ${forDate}（本次快照），收到 ${candidate.entry.target_date}`,
      );
    }
  }
  for (const candidate of input.candidates) {
    if (!candidate.entry?.target_date || !candidate.entry.condition || !candidate.entry.invalidation) {
      throw new ApiError(
        400, "ENTRY_INCOMPLETE",
        `标的 ${candidate.code} 必须写明下一开市日、触发条件与失效条件`, 
      );
    }
    await assertSectorEvidence(db, run.target_date, [
      ...candidate.indicators.map((item) => item.evidence_ref), ...(candidate.evidence_refs ?? []),
    ]);
  }
  return persistSubmission(db, {
    runId: input.run_id, taskCode: run.task_code, branchId: input.branch_id,
    stage: "sector_selection", content: input,
    agentId: identity.agent_id, agentVersionId: identity.agent_version_id, modelId: identity.model_id,
    attempt: input.attempt,
  });
}

export interface StoredSubmission {
  submission_id: string;
  branch_id: string;
  stage: string;
  agent_id: string | null;
  agent_version_id: string | null;
  content: unknown;
}

/** 某分支当前有效的提交：续跑与入池都以它为准，不看模型结束语。 */
export async function latestBranchSubmission(
  db: Db,
  input: { runId: string; branchId: string; stage: string },
): Promise<StoredSubmission | null> {
  const { rows } = await db.query<{
    id: string; branch_id: string; stage: string; agent_id: string | null;
    agent_version_id: string | null; content: unknown;
  }>(
    `SELECT id::text, branch_id, stage, agent_id::text, agent_version_id::text, content
       FROM task_submission
      WHERE run_id = $1::bigint AND branch_id = $2 AND stage = $3
      ORDER BY version_no DESC LIMIT 1`,
    [input.runId, input.branchId, input.stage],
  );
  const row = rows[0];
  if (!row) return null;
  return {
    submission_id: row.id, branch_id: row.branch_id, stage: row.stage,
    agent_id: row.agent_id, agent_version_id: row.agent_version_id, content: row.content,
  };
}

/** 大盘：按四个不同指数代码判断完成，收到 3/4 就保留三份并列出缺项。 */
export async function marketSubmissionCoverage(
  db: Db,
  runId: string,
  scope: MarketSubmissionScope = {},
): Promise<{ received: string[]; missing: string[]; complete: boolean }> {
  const { rows } = await db.query<{ index_code: string }>(
    `SELECT DISTINCT content->>'index_code' AS index_code FROM task_submission
      WHERE run_id = $1::bigint AND stage = 'market_conclusion'
        AND ($2::text IS NULL OR agent_version_id = $2::bigint)
        AND ($3::text IS NULL OR agent_branch_id = $3)`,
    [runId, scope.agentVersionId ?? null, scope.agentBranchId ?? null]);
  const received = rows.map((row) => row.index_code).filter((code) => (MARKET_INDEX_CODES as readonly string[]).includes(code));
  const missing = MARKET_INDEX_CODES.filter((code) => !received.includes(code));
  return { received: [...received].sort(), missing, complete: missing.length === 0 };
}

/** 回读：某次运行各分支当前有效的提交。 */
export async function listSubmissions(db: Db, runId: string): Promise<unknown[]> {
  const rows = await db.query(
    `SELECT id::text, branch_id, stage, schema_version, version_no, digest, received_at::text, content
       FROM task_submission WHERE run_id = $1::bigint
       ORDER BY stage, branch_id`,
    [runId],
  );
  return rows.rows;
}
