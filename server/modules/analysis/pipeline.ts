// 七步统一流水线骨架：准入 → 取数 → 入库 → 处理 → 冻结 → 组装 → 执行 → 发布。
// 业务实现全部交给各域的 AnalysisTaskHandler；这里只管时点、状态机、时间线、
// 冻结复用、代次护栏和副作用策略（none 时绝不调用域的后置动作）。
// 只处理显式声明了 pipeline_protocol 的新协议运行；旧运行仍走旧链路。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";
import { assignDispatchNumber } from "../../scheduler/repo.js";
import type { Db } from "../../scheduler/types.js";
import { appendRunEvent } from "../workbench/agent-timeline.js";
import { freezeSnapshot, readSnapshotForRun } from "./snapshot-service.js";
import {
  resolveIntradayWindow, resolveTrigger, triggerRejection, type TriggerMode,
} from "./time-window.js";
import { analysisNow } from "./clock.js";
import { tryLockAnalysisRun } from "./run-lock.js";
import { deliverRunActions } from "./actions.js";
import { lockAnalysisScope } from "./planned.js";
import { buildRunSnapshot } from "../../scheduler/run-snapshot.js";
import { ANALYSIS_EVIDENCE_SCHEMA, ANALYSIS_PIPELINE_SCHEMA } from "./types.js";
import type {
  AnalysisDomain, AnalysisTaskHandler, CommitOutcome, FrozenSnapshot, PipelineRunContext,
  RunOutcome, SessionPhase, SideEffectPolicy, TriggerKind,
} from "./types.js";

export { ANALYSIS_PIPELINE_SCHEMA, ANALYSIS_EVIDENCE_SCHEMA };

interface PipelineRunRow {
  id: string;
  job_id: string;
  target_date: string;
  status: string;
  snapshot_id: string | null;
  session_phase: SessionPhase | null;
  side_effect_policy: SideEffectPolicy;
  pipeline_protocol: string | null;
  formal: boolean;
  force_refresh: boolean;
  scope_key: string;
  analysis_at: string;
  attempt_count: number | string;
  trigger_kind: TriggerKind | string;
  evidence_replay_only?: boolean;
  pipeline_resume_stage?: string | null;
}

const RUN_COLUMNS = `id::text, job_id::text, target_date::text, status, snapshot_id::text,
  session_phase, side_effect_policy, pipeline_protocol, formal, force_refresh, scope_key, analysis_at,
  attempt_count, trigger_kind, evidence_replay_only, pipeline_resume_stage`;

const ACTIVE_STATUSES = ["queued", "acquiring", "running", "committing"];

/**
 * 换尝试时把上一尝试的缺项归档进 artifacts（内部历史），data_gaps 归零。
 * 失败重试成功时，旧尝试的错误码不得冒充本次运行的材料缺项进入报告与页面。
 */
export const ARCHIVE_ATTEMPT_GAPS_SQL = `artifacts = CASE
              WHEN data_gaps IS NULL OR jsonb_typeof(data_gaps) <> 'array' OR data_gaps = '[]'::jsonb
                THEN artifacts
              ELSE COALESCE(artifacts, '[]'::jsonb) || jsonb_build_array(jsonb_build_object(
                'kind', 'attempt_gaps', 'attempt', attempt_count, 'gaps', data_gaps))
            END,
            data_gaps = '[]'::jsonb`;

/**
 * 领取代次失配：这次尝试已经被判失主并被别人接管（或已结束）。
 * 一律不写库、不改状态——旧回包既不能改成功也不能记失败。
 */
export class AttemptSuperseded extends Error {
  constructor(runId: string, attempt: number) {
    super(`运行 ${runId} 的第 ${attempt} 次执行已失效：不再推进、不发布`);
    this.name = "AttemptSuperseded";
  }
}

async function loadRun(db: Db, runId: string): Promise<PipelineRunRow | null> {
  const { rows } = await db.query<PipelineRunRow>(
    `SELECT ${RUN_COLUMNS} FROM job_run WHERE id = $1::bigint`, [runId]);
  return rows[0] ?? null;
}

/** 同任务同作用范围已有在途运行（含已提升的正式计划）时，把运行号一起告诉前端。 */
async function activeRunId(db: Db, jobId: string, scopeKey: string): Promise<string | null> {
  const { rows } = await db.query<{ id: string }>(
    `SELECT id::text FROM job_run
      WHERE job_id = $1::bigint AND scope_key = $2
        AND status = ANY($3::text[])
        AND COALESCE(run_snapshot->>'shadow_product', 'false') <> 'true'
      ORDER BY id DESC LIMIT 1`,
    [jobId, scopeKey, ACTIVE_STATUSES],
  );
  return rows[0]?.id ?? null;
}

/**
 * 一次运行的完整落行意图：手工受理与定时计划都构造这个结构再插入，
 * 保证两边用的是同一套协议列（不是两套 INSERT 各写各的）。
 */
export interface AnalysisRunIntent {
  jobCode: string;
  targetDate: string;
  triggerKind: TriggerKind;
  sessionPhase: SessionPhase;
  analysisAt: Date;
  scopeKey: string;
  scopeLabel: string;
  formal: boolean;
  sideEffectPolicy: SideEffectPolicy;
  forceRefresh: boolean;
  scheduledFor: Date | null;
  runSnapshot: unknown;
  /** 入队时绑定的执行协议；缺省仍走 v1 预冻结，执行/恢复/重试都以它为唯一分流依据。 */
  protocol?: string;
}

/** 插入一条新协议运行并分配域内编号；计划重复 tick 由计划唯一键吞掉，返回 null。 */
export async function insertAnalysisRun(
  db: TransactionDb,
  intent: AnalysisRunIntent,
): Promise<PipelineRunRow | null> {
  return inServiceTransaction(db, async (client) => {
    const job = await client.query<{ id: string; job_type: string }>(
      "SELECT id::text, job_type FROM job_definition WHERE code = $1", [intent.jobCode]);
    const definition = job.rows[0];
    if (!definition) throw new ApiError(404, "NOT_FOUND", `未知作业 code：${intent.jobCode}`);
    // 与计划放行同一把范围锁：受理与放行对同一 (任务, 范围) 严格串行
    if (intent.scheduledFor === null) await lockAnalysisScope(client, definition.id, intent.scopeKey);
    const { rows } = await client.query<PipelineRunRow>(
      `INSERT INTO job_run
         (job_id, target_date, trigger_kind, status, analysis_at, session_phase, scheduled_for,
          scope_key, side_effect_policy, pipeline_protocol, force_refresh, formal, run_snapshot)
       VALUES ($1::bigint, $2::date, $3, 'queued', $4::timestamptz, $5, $6::timestamptz,
               $7, $8, $9, $10, $11, $12::jsonb)
       ON CONFLICT (job_id, COALESCE(account_id, 0), scheduled_for) WHERE scheduled_for IS NOT NULL
       DO NOTHING
       RETURNING ${RUN_COLUMNS}`,
      [
        definition.id, intent.targetDate, intent.triggerKind, intent.analysisAt.toISOString(),
        intent.sessionPhase, intent.scheduledFor ? intent.scheduledFor.toISOString() : null,
        intent.scopeKey, intent.sideEffectPolicy, intent.protocol ?? ANALYSIS_PIPELINE_SCHEMA,
        intent.forceRefresh, intent.formal, JSON.stringify(intent.runSnapshot),
      ],
    );
    const created = rows[0];
    if (!created) return null;
    await assignDispatchNumber(client, { runId: created.id, jobType: definition.job_type as never });
    return created;
  });
}

export interface EnqueueAnalysisRunInput {
  jobCode: string;
  domain: AnalysisDomain;
  mode: TriggerMode;
  targetDate?: string;
  scopeKey?: string;
  scopeLabel?: string;
  forceRefresh?: boolean;
  now?: Date;
  ttlMinutes?: number;
  /** 显式指定入队协议；不传保持 v1。 */
  protocol?: string;
}

export interface EnqueuedRun {
  runId: string;
  status: "queued";
  /** 入队时只是请求时刻；真正冻结后会改写为实际分析时点。 */
  analysisAt: string;
  sessionPhase: SessionPhase;
  sideEffectPolicy: SideEffectPolicy;
  targetDate: string;
}

/**
 * 手工触发入口：时窗/交易日先判，过了再入队；并发在途由部分唯一索引原子拒绝。
 * 盘中与当日补跑都固定 side_effect_policy='none'、formal=false。
 */
export async function enqueueAnalysisRun(
  db: Db,
  input: EnqueueAnalysisRunInput,
): Promise<EnqueuedRun> {
  const now = analysisNow(input.now);
  const decision = await resolveTrigger(db, {
    mode: input.mode, now, targetDate: input.targetDate, ttlMinutes: input.ttlMinutes,
  });
  if (!decision.ok) throw triggerRejection(decision.code, decision.message);
  const job = await db.query<{ id: string; job_type: string }>(
    "SELECT id::text, job_type FROM job_definition WHERE code = $1", [input.jobCode]);
  const definition = job.rows[0];
  if (!definition) throw new ApiError(404, "NOT_FOUND", `未知作业 code：${input.jobCode}`);
  if (definition.job_type !== "analysis") {
    throw triggerRejection("NOT_ANALYSIS_JOB", `作业 ${input.jobCode} 不是分析任务，不能走分析触发入口`);
  }
  const targetDate = input.targetDate ?? shanghaiToday(now);
  // 盘中只分析上海当日：历史目标日交给盘后补跑，避免建出注定时点校验失败的运行。
  if (decision.sessionPhase === "intraday" && targetDate !== shanghaiToday(now)) {
    throw triggerRejection("TARGET_DATE_NOT_TODAY", `盘中实时分析只能分析当日 ${shanghaiToday(now)}`);
  }
  const scopeKey = input.scopeKey ?? "global";
  // 入队即冻结本次身份/绑定/事实截止：Handler 只读这份快照，不回落到“当前配置”。
  // 冻结不成功不拦入队，但把原因写进快照：后续 Handler 会因缺分支显式失败，不偷偷用当前配置。
  let runSnapshot: unknown;
  try {
    // 工具按需证据协议不预取事实：证据只由模型经受限工具按需取得并落账，
    // 入队阶段不扫描行情/消息，避免用旧引用掩盖真实取证。
    runSnapshot = await buildRunSnapshot(db, {
      code: input.jobCode, targetDate, now,
      prefetchFacts: input.protocol !== ANALYSIS_EVIDENCE_SCHEMA,
    });
  } catch (error) {
    runSnapshot = {
      schema: "run_snapshot.v1", agents: [],
      facts: { target_date: targetDate, cutoff_at: now.toISOString() },
      freeze_error: `冻结执行身份失败：${(error as Error).message}`,
    };
  }
  let created: PipelineRunRow | null;
  try {
    created = await insertAnalysisRun(db as TransactionDb, {
      jobCode: input.jobCode, targetDate, triggerKind: "manual",
      sessionPhase: decision.sessionPhase, analysisAt: decision.analysisAt,
      scopeKey, scopeLabel: input.scopeLabel ?? (scopeKey === "global" ? "全市场" : scopeKey),
      formal: false, sideEffectPolicy: "none", forceRefresh: input.forceRefresh === true,
      scheduledFor: null, runSnapshot, protocol: input.protocol,
    });
  } catch (error) {
    if ((error as { code?: string }).code === "23505") {
      const active = await activeRunId(db, definition.id, scopeKey);
      throw new ApiError(409, "RUN_IN_PROGRESS", "同任务同范围已有在途运行，稍候或先看那条结果", {
        active_run_id: active,
      });
    }
    throw error;
  }
  if (!created) {
    // 计划唯一键冲突只可能来自计划行，手工行不该走到这里
    throw new ApiError(409, "RUN_IN_PROGRESS", "同任务同范围的计划已在排队");
  }
  return {
    runId: created.id,
    status: "queued",
    analysisAt: new Date(created.analysis_at).toISOString(),
    sessionPhase: decision.sessionPhase,
    sideEffectPolicy: created.side_effect_policy,
    targetDate: created.target_date,
  };
}

/** 读入队时冻结的事实日期：只取 for_date，缺就回落到交易日。 */
async function loadFrozenFacts(db: Db, runId: string): Promise<{ for_date: string | null }> {
  const { rows } = await db.query<{ for_date: string | null }>(
    `SELECT NULLIF(run_snapshot->'facts'->>'for_date', '') AS for_date
       FROM job_run WHERE id = $1::bigint`, [runId]);
  return { for_date: rows[0]?.for_date ?? null };
}

/** 只做上海日期字符串，避免依赖服务器本地时区。 */
function shanghaiToday(now: Date): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(now);
}

export type PipelineStage =
  | "gate" | "acquire" | "persist" | "process" | "freeze" | "assemble" | "execute" | "commit";

export interface ExecutePipelineOptions {
  handler: AnalysisTaskHandler;
  runId: string;
  /** 领取时拿到的 attempt_count：每次写库都按它校验，旧尝试一律不能推进。 */
  attempt?: number;
  now?: () => Date;
}

export interface PipelineResult {
  runId: string;
  /** superseded：本次尝试已失效，没写任何库，也没重复调模型。 */
  status: "success" | "partial" | "failed" | "superseded";
  outcome: RunOutcome | null;
  snapshotId: number | null;
  stage: PipelineStage;
  gaps: string[];
  error?: string;
}

const TERMINAL = new Set(["success", "failed", "partial", "missed", "cancelled"]);

/** 允许进入用户可见区域的业务错误码与固定文案；未知异常一律通用码。 */
const USER_FAILURE_TEXT: Record<string, string> = {
  EVIDENCE_INCOMPLETE: "必需证据不足，本次未生成报告",
  REQUIRED_DATA_MISSING: "必需数据未就绪，本次未生成报告",
  BRANCH_NOT_FROZEN: "本次运行缺少冻结分支，未生成报告",
  SUBMISSION_INCOMPLETE: "分析回执不完整，本次未生成报告",
  RUN_NOT_ACTIVE: "运行状态已变化，未生成报告",
  ATTEMPT_SUPERSEDED: "本次尝试已失效，未生成报告",
};
const GENERIC_FAILURE_CODE = "AGENT_EXECUTION_FAILED";
const GENERIC_FAILURE_TEXT = "本次运行异常结束，未生成报告";

/** 内部日志脱敏：凭据/连接串/供应商 key 不落日志。 */
function redactFailureLog(raw: string): string {
  return raw
    .replace(/postgres(?:ql)?:\/\/[^\s]+/giu, "[postgres-url-redacted]")
    .replace(/sk-[A-Za-z0-9_-]{8,}/gu, "sk-***")
    .replace(/(?:password|token|secret|api[_-]?key)\s*[=:]\s*[^\s,;]+/giu, "$1=***")
    .slice(0, 100000);
}

function userFailureOf(error: unknown): { code: string; text: string; codes: string[] } {
  const typed = error as { code?: string; details?: { missing_codes?: unknown; trade_date?: unknown } };
  const known = typeof typed.code === "string" && Object.hasOwn(USER_FAILURE_TEXT, typed.code)
    ? typed.code : GENERIC_FAILURE_CODE;
  const missingRaw = Array.isArray(typed.details?.missing_codes) ? typed.details!.missing_codes : [];
  const codes = missingRaw
    .filter((code): code is string => typeof code === "string" && /^[A-Z0-9._-]{2,24}$/iu.test(code))
    .slice(0, 20);
  return { code: known, text: USER_FAILURE_TEXT[known] ?? GENERIC_FAILURE_TEXT, codes };
}

/**
 * 执行一次分析运行。
 * - 有 snapshot_id：跳过取数/处理/冻结，只从组装续跑（重试严格复用原事实）；
 * - status = committing：只核对结果与动作回执，绝不重新调模型；
 * - 必需数据缺项：调用模型前失败，零 Token。
 * 失败不抛给调用方：如实落 failed 与时间线，由调度或页面决定下一步。
 */
/**
 * 无快照的盘中运行必须具备可核交易时窗：收盘后仍在跑就不再冻结、也不改跑盘后。
 * 返回本次实际可核的业务时点与缓存水位：排队跨过 11:30 的运行按 11:30 算，
 * 不沿用入队时刻（入队只记录受理时点，冻结时点以真实可核截面为准）。
 */
async function assertIntradayWindow(
  db: Db,
  run: PipelineRunRow,
  now: Date,
): Promise<{ analysisAt: Date; cacheExpiresAt: Date } | null> {
  if (run.session_phase !== "intraday" || run.snapshot_id) return null;
  const window = await resolveIntradayWindow(db, now);
  if (!window.ok) {
    throw new ApiError(409, "INTRADAY_WINDOW_CLOSED",
      `盘中运行 ${run.id} 没有有效快照，${window.message}；已停止且不改跑盘后`);
  }
  return { analysisAt: window.analysisAt, cacheExpiresAt: window.cacheExpiresAt };
}

export async function executeAnalysisPipeline(
  pool: pg.Pool,
  options: ExecutePipelineOptions,
): Promise<PipelineResult> {
  const now = options.now ?? (() => new Date());
  const handler = options.handler;
  let seq = 0;
  let stage: PipelineStage = "gate";
  const event = async (
    kind: "trigger" | "claim" | "freeze" | "failure" | "publish" | "retry" | "model",
    name: string,
    status: string,
    payload: Record<string, unknown> = {},
  ): Promise<void> => {
    seq += 1;
    await appendRunEvent(pool, {
      runId: options.runId, stage, seq, kind, name, status, payload,
    }).catch(() => {
      // 时间线只是过程记录，写失败不能改写业务运行的终态
    });
  };

  const run = await loadRun(pool, options.runId);
  if (!run) throw new Error(`运行不存在：${options.runId}`);
  const evidenceMode = run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA;
  const attempt = Number(run.attempt_count);
  if (options.attempt !== undefined && Number(options.attempt) !== attempt) {
    return {
      runId: run.id, status: "superseded", outcome: null,
      snapshotId: run.snapshot_id ? Number(run.snapshot_id) : null, stage, gaps: [],
      error: `领取代次 ${options.attempt} 与库内 ${attempt} 不一致`,
    };
  }
  const superseded = (): PipelineResult => ({
    runId: run.id, status: "superseded", outcome: null,
    snapshotId: snapshot?.id ?? null, stage, gaps: [],
    error: `运行 ${run.id} 已被回收或另一次尝试接管（第 ${attempt} 次不再推进）`,
  });
  if (TERMINAL.has(run.status)) {
    throw new ApiError(409, "RUN_ALREADY_FINISHED", `运行 ${run.id} 已结束（${run.status}），不能重复执行`);
  }
  if (run.pipeline_protocol !== ANALYSIS_PIPELINE_SCHEMA && !evidenceMode) {
    throw new ApiError(409, "PROTOCOL_MISMATCH", `运行 ${run.id} 不是统一流水线协议，交给旧链路执行`);
  }

  const runFacts = await loadFrozenFacts(pool, run.id);
  const analysisAt = new Date(run.analysis_at);
  const ctx: PipelineRunContext = {
    runId: run.id,
    domain: handler.domain,
    tradeDate: run.target_date,
    // 结论适用日：盘中就是当日；盘后/盘前取入队冻结的事实（下一开市日），不拿交易日顶替
    forDate: (run.session_phase === "intraday" ? run.target_date : runFacts.for_date) ?? run.target_date,
    sessionPhase: run.session_phase ?? "postclose",
    analysisAt,
    attempt,
    scopeKey: run.scope_key,
    sideEffectPolicy: run.side_effect_policy,
    protocol: run.pipeline_protocol,
    formal: run.formal,
    forceRefresh: run.force_refresh,
    evidenceReplayOnly: run.evidence_replay_only === true,
    cacheExpiresAt: null,
    now,
  };

  let snapshot: FrozenSnapshot | null = null;
  let gaps: string[] = [];

  /** 阶段推进：条件里带 attempt 和允许的旧状态，失配就是失主，不写也不报成功。 */
  const advance = async (to: string, from: string[], extra = ""): Promise<boolean> => {
    const { rowCount } = await pool.query(
      `UPDATE job_run SET status = $2, started_at = COALESCE(started_at, $3::timestamptz)${extra}
        WHERE id = $1::bigint AND attempt_count = $4 AND status = ANY($5::text[])`,
      [run.id, to, now().toISOString(), attempt, from],
    );
    return (rowCount ?? 0) > 0;
  };

  const fail = async (
    message: string,
    options: { code?: string; userMessage?: string; gaps?: string[] } = {},
  ): Promise<PipelineResult> => {
    // 页面不读 log：只投影已知业务码与结构化缺项；未知异常用通用码，绝不拼原始 message。
    const safeCode = options.code && Object.hasOwn(USER_FAILURE_TEXT, options.code)
      ? options.code : GENERIC_FAILURE_CODE;
    const safeText = options.userMessage ?? USER_FAILURE_TEXT[safeCode] ?? GENERIC_FAILURE_TEXT;
    const safeStructured = (options.gaps ?? [])
      .filter((gap) => /^[A-Z0-9._-]{2,24}(?:\s.*)?$/iu.test(gap))
      .slice(0, 20);
    const exposedGaps = [...new Set([`${safeCode}：${safeText}`, ...safeStructured])];
    const { rowCount } = await pool.query(
      `UPDATE job_run SET status = 'failed', finished_at = $2::timestamptz,
              log = left($3, 100000), data_gaps = $6::jsonb
        WHERE id = $1::bigint AND attempt_count = $4 AND status = ANY($5::text[])`,
      // queued 也允许：被受理但未开工的运行（如排队跨过收盘）要如实记失败。
      // 被回收的运行代次已递增，旧执行者的 attempt 对不上，这里写不进去。
      [run.id, now().toISOString(), redactFailureLog(`统一流水线在 ${stage} 阶段失败：${message}`), attempt,
        ["queued", "acquiring", "running", "committing"], JSON.stringify(exposedGaps)],
    );
    if ((rowCount ?? 0) === 0) return superseded();
    await event("failure", `${stage} 阶段失败`, "error", {
      message: redactFailureLog(message), gaps: exposedGaps,
    });
    return {
      runId: run.id, status: "failed", outcome: null,
      snapshotId: snapshot?.id ?? null, stage, gaps: exposedGaps, error: message,
    };
  };

  try {
    // committing 崩溃续跑：不重新调模型，只核对已存结果与动作回执；状态不动。
    if (run.status === "committing" || run.pipeline_resume_stage === "commit") {
      await event("trigger", "统一流水线接管", "commit_resume");
      stage = "commit";
      if (!handler.resumeCommit) {
        return await fail("提交阶段崩溃且该域未提供回执核对，需人工核对后再发布");
      }
      await event("retry", "提交阶段续跑：核对既有结果", "reused", { snapshot_id: run.snapshot_id });
      snapshot = run.snapshot_id ? await readSnapshotForRun(pool, run.id) : null;
      const resumed = await publishTransaction(pool, {
        handler, ctx, run, attempt, snapshot, result: null, gaps, expect: ["running", "committing"], now, resume: true,
      });
      return await finishPublished(pool, handler, ctx, run, snapshot, resumed, gaps, event);
    }

    // 领取即复核时窗：没有快照的盘中运行过了窗口就不再开工（零模型调用）
    const intradayWindow = await assertIntradayWindow(pool, run, now());
    if (intradayWindow) {
      // 冻结时点/缓存水位按本次实际可核截面：排队跨过 11:30 就按 11:30，不沿入队时刻
      ctx.analysisAt = intradayWindow.analysisAt;
      ctx.cacheExpiresAt = intradayWindow.cacheExpiresAt;
    }
    if (!(await advance("acquiring", ["running", "queued"]))) return superseded();
    await event("trigger", "统一流水线接管", run.side_effect_policy === "none" ? "read_only" : "full");

    if (evidenceMode) {
      if (run.snapshot_id) return await fail("工具按需运行不应绑定预冻结快照，拒绝执行");
      if (!handler.executeEvidence) return await fail("该域尚未实现工具按需执行，拒绝假发布");
      // 提交服务要求运行处于 running；证据运行不经过 assemble，但仍要按同一状态机推进。
      if (!(await advance("running", ["acquiring"]))) return superseded();
      stage = "execute";
      await event("model", "按需工具分析", "started", { protocol: run.pipeline_protocol });
      const result = await handler.executeEvidence(ctx);
      stage = "commit";
      if (!(await advance("committing", ["running", "acquiring"], ", pipeline_resume_stage = 'commit'"))) return superseded();
      const committed = await publishTransaction(pool, {
        handler, ctx, run, attempt, snapshot: null, result, gaps, expect: ["committing"], now,
      });
      return await finishPublished(pool, handler, ctx, run, null, committed, gaps, event);
    }

    if (run.snapshot_id) {
      snapshot = await readSnapshotForRun(pool, run.id);
      if (!snapshot) return await fail(`运行 ${run.id} 绑定的快照 ${run.snapshot_id} 读不到`);
      stage = "assemble";
      await event("retry", "复用原冻结快照，跳过取数与处理", "reused", {
        snapshot_id: snapshot.id, digest: snapshot.digest,
      });
      gaps = snapshot.gaps;
    } else {
      stage = "acquire";
      await event("claim", "开始取数", "started");
      const acquired = await handler.acquire(ctx);
      stage = "persist";
      if (handler.persistRaw) await handler.persistRaw(acquired, ctx);
      stage = "process";
      const processed = await handler.process(acquired, ctx);
      gaps = [...new Set([...acquired.gaps, ...processed.gaps])];
      const requiredGaps = [...new Set([...acquired.requiredGaps, ...processed.requiredGaps])];
      // 必需数据缺：不冻结、不调模型，零 Token 失败，重试重新取数。
      if (requiredGaps.length > 0) {
        gaps = [...new Set([...gaps, ...requiredGaps])];
        return await fail(`必需数据未就绪：${requiredGaps.join("；")}`,
          { code: "REQUIRED_DATA_MISSING" });
      }
      stage = "freeze";
      // 取数期间可能已经收盘：冻结前再复核一次，未冻就不调模型
      await assertIntradayWindow(pool, run, now());
      snapshot = await freezeSnapshot(pool, {
        runId: run.id,
        domain: handler.domain,
        tradeDate: ctx.tradeDate,
        forDate: ctx.forDate,
        sessionPhase: ctx.sessionPhase,
        asOf: processed.asOf,
        parts: processed.parts,
        gaps,
        coverage: processed.coverage,
        complete: processed.complete,
        attempt,
      });
      await event("freeze", "数据冻结完成", processed.complete ? "complete" : "partial", {
        snapshot_id: snapshot.id, digest: snapshot.digest, gaps: gaps.length,
      });
    }

    stage = "assemble";
    if (!(await advance("running", ["acquiring"]))) return superseded();
    const assembly = await handler.assemble(snapshot, ctx);
    stage = "execute";
    await event("model", "提交模型分析", "started", { prompt_refs: assembly.promptRefs });
    const result = await handler.execute(assembly, ctx);
    stage = "commit";
    // 提交阶段标记先落库（在域写入前）：崩溃留下的 committing 只核对回执，不重新调模型。
    if (!(await advance("committing", ["running"], ", pipeline_resume_stage = 'commit'"))) return superseded();
    // 一次事务落齐：域正文 → 时点目录 → 动作意图 → 终态。任一步失败整笔回滚。
    const committed = await publishTransaction(pool, {
      handler, ctx, run, attempt, snapshot, result, gaps, expect: ["committing"], now,
    });
    return await finishPublished(pool, handler, ctx, run, snapshot, committed, gaps, event);
  } catch (error) {
    if (error instanceof AttemptSuperseded) return superseded();
    const typed = error as { message: string; details?: { trade_date?: unknown } };
    const safe = userFailureOf(error);
    const tradeDate = typeof typed.details?.trade_date === "string" && /^\d{4}-\d{2}-\d{2}$/u.test(typed.details.trade_date)
      ? typed.details.trade_date : run.target_date;
    const gaps = safe.codes.map((code) => `${code} 缺目标日 ${tradeDate} 的必要证据`);
    return await fail(typed.message, { code: safe.code, userMessage: safe.text, gaps });
  }
}

/**
 * 目录行：与域正文、终态同事务写入。
 * 时点取冻结时的实际 as_of（不是入队时刻），触发来源照抄运行行（定时就是 cron）。
 */
async function writeIndex(
  client: TransactionDb,
  run: PipelineRunRow,
  attempt: number,
  snapshot: FrozenSnapshot | null,
  committed: CommitOutcome,
  extraGaps: string[],
  ctx?: PipelineRunContext,
): Promise<void> {
  // 目录模式由入队协议决定，不由 snapshot_id 是否为空猜。
  const dataMode = run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA ? "tool_evidence" : "snapshot";
  if (dataMode === "snapshot" && !snapshot) return;
  const domain = snapshot?.domain ?? ctx?.domain ?? "market";
  const forDate = snapshot?.forDate ?? ctx?.forDate ?? run.target_date;
  let asOf = snapshot?.asOf ?? ctx?.analysisAt.toISOString() ?? run.analysis_at;
  if (!snapshot && ctx && run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA) {
    // 证据运行的目录“分析时点”必须取已绑定的行情锚点，而不是 17:00 的受理时钟。
    const bound = await client.query<{ anchor_at: string | null }>(
      `SELECT evidence_anchor_at::text AS anchor_at FROM job_run WHERE id = $1::bigint`, [run.id]);
    if (bound.rows[0]?.anchor_at) asOf = bound.rows[0].anchor_at;
  }
  const sessionPhase = snapshot?.sessionPhase ?? ctx?.sessionPhase ?? run.session_phase ?? "postclose";
  const allGaps = [...new Set([...extraGaps, ...(committed.gaps ?? [])])];
  await client.query(
    `INSERT INTO analysis_run_index
       (run_id, domain, sub_kind, target_date, for_date, analysis_at, session_phase,
        trigger_kind, scope_key, scope_label, snapshot_id, formal, status, headline_json, data_mode)
     SELECT $1::bigint, $2, $3, $4::date, $5::date, $6::timestamptz, $7,
            $8, $9, $10, $11::bigint, $12, $13, $14::jsonb, $16
       FROM job_run WHERE id = $1::bigint AND attempt_count = $15
     ON CONFLICT (run_id) DO UPDATE SET
       status = EXCLUDED.status, headline_json = EXCLUDED.headline_json,
       snapshot_id = COALESCE(EXCLUDED.snapshot_id, analysis_run_index.snapshot_id),
       data_mode = EXCLUDED.data_mode,
       published_at = COALESCE(analysis_run_index.published_at, EXCLUDED.published_at)`,
    [
      run.id, domain, sessionPhase,
      run.target_date, forDate, asOf,
      sessionPhase, run.trigger_kind, run.scope_key,
      run.scope_key === "global" ? "全市场" : run.scope_key,
      snapshot?.id ?? null, run.formal, committed.outcome,
      JSON.stringify({ ...(committed.headline ?? {}), gaps: allGaps }),
      attempt, dataMode,
    ],
  );
}

/**
 * 动作意图与正文、目录、终态同事务登记。
 * none（盘中/历史/当日补跑）一律不登记：公共层替域兜住"零自动副作用"。
 */
async function writeActionIntents(
  client: TransactionDb,
  run: PipelineRunRow,
  committed: CommitOutcome,
  ctx: PipelineRunContext,
): Promise<void> {
  if (ctx.sideEffectPolicy !== "full") return;
  for (const action of committed.actions ?? []) {
    await client.query(
      `INSERT INTO analysis_action_intent (run_id, action_kind, dedup_key, payload_json)
       VALUES ($1::bigint, $2, $3, $4::jsonb)
       ON CONFLICT (run_id, dedup_key) DO NOTHING`,
      [run.id, action.kind, action.dedupKey, JSON.stringify(action.payload ?? {})],
    );
  }
}

/** 终态：只写一次，重复发布保持首条不变；代次不符就不写。 */
async function markTerminal(
  db: TransactionDb,
  run: PipelineRunRow,
  attempt: number,
  committed: CommitOutcome,
  gaps: string[],
  now: () => Date,
): Promise<boolean> {
  const status = committed.outcome === "partial" ? "partial" : "success";
  const { rowCount } = await db.query(
    `UPDATE job_run SET status = $2, finished_at = $3::timestamptz, pipeline_resume_stage = NULL,
            log = COALESCE(NULLIF($4, ''), log), data_gaps = $5::jsonb
      WHERE id = $1::bigint AND attempt_count = $6 AND status = ANY($7::text[])`,
    [run.id, status, now().toISOString(), committed.log ?? "", JSON.stringify(gaps), attempt,
      ["running", "committing", "acquiring"]],
  );
  return (rowCount ?? 0) > 0;
}

/** 发布事务：域正文、时点目录、动作意图、终态要么一起成功，要么一起回滚。 */
async function publishTransaction(
  pool: pg.Pool,
  input: {
    handler: AnalysisTaskHandler;
    ctx: PipelineRunContext;
    run: PipelineRunRow;
    attempt: number;
    snapshot: FrozenSnapshot | null;
    result: unknown;
    gaps: string[];
    expect: string[];
    now: () => Date;
    resume?: boolean;
  },
): Promise<CommitOutcome> {
  return inServiceTransaction(pool, async (client) => {
    const guard = await client.query<{ attempt_count: string; status: string }>(
      "SELECT attempt_count::text, status FROM job_run WHERE id = $1::bigint FOR UPDATE",
      [input.run.id],
    );
    const row = guard.rows[0];
    if (!row || Number(row.attempt_count) !== input.attempt || !input.expect.includes(row.status)) {
      throw new AttemptSuperseded(input.run.id, input.attempt);
    }
    const outcome = input.resume
      ? await input.handler.resumeCommit!(client, input.ctx)
      : await input.handler.commit(client, input.result, input.ctx);
    const allGaps = [...new Set([...input.gaps, ...(outcome.gaps ?? [])])];
    await writeIndex(client, input.run, input.attempt, input.snapshot, outcome, allGaps, input.ctx);
    await writeActionIntents(client, input.run, outcome, input.ctx);
    if (!(await markTerminal(client, input.run, input.attempt, outcome, allGaps, input.now))) {
      throw new AttemptSuperseded(input.run.id, input.attempt);
    }
    return outcome;
  });
}

/**
 * 已发布之后只做两件事：记时间线、消费动作意图。
 * 这里的任何异常都不能回退已提交的结论与终态，也不能把失败写回运行。
 */
async function finishPublished(
  pool: pg.Pool,
  handler: AnalysisTaskHandler,
  ctx: PipelineRunContext,
  run: PipelineRunRow,
  snapshot: FrozenSnapshot | null,
  committed: CommitOutcome,
  gaps: string[],
  event: (
    kind: "trigger" | "claim" | "freeze" | "failure" | "publish" | "retry" | "model",
    name: string,
    status: string,
    payload?: Record<string, unknown>,
  ) => Promise<void>,
): Promise<PipelineResult> {
  const allGaps = [...new Set([...gaps, ...(committed.gaps ?? [])])];
  const status = committed.outcome === "partial" ? "partial" : "success";
  let delivered = 0;
  try {
    await event("publish", "结论已落库", status, { snapshot_id: snapshot?.id ?? null });
    const result = await deliverRunActions(pool, handler, ctx, async (intent, error) => {
      await event("publish", "后置动作失败（结论已发布）", "error", {
        dedup_key: intent.dedupKey, message: error.message,
      });
    });
    delivered = result.delivered;
  } catch (error) {
    // 投递阶段自身出错也不改运行状态：待投递意图由调度器的消费路径接续
    await event("publish", "后置动作未完成（结论已发布）", "error", {
      message: (error as Error).message,
    }).catch(() => {});
  }
  return {
    runId: run.id, status, outcome: committed.outcome,
    snapshotId: snapshot?.id ?? null, stage: "commit", gaps: allGaps,
    ...(delivered > 0 ? {} : {}),
  };
}

/**
 * 服务重启/失主后的流水线收敛（旧协议运行由旧恢复器处理）：
 * 只收没人在跑的活动行——执行者活着就持着运行锁，取不到锁的一律跳过，不按 started_at 猜死。
 * 取到锁后一直持有到改完状态，防止"刚判空闲、就被另一个 worker 领走、又被我改成 queued"。
 * 无快照回到可领队列重新取数；有快照连同 committing 一起回队列，
 * 由流水线按 snapshot_id 跳过取数、只续未完成部分。
 */
export async function recoverAnalysisPipelineRuns(
  pool: pg.Pool,
  options: {
    inScope?: (jobType: string) => boolean;
    tryLock?: (runId: string) => Promise<{ release(): Promise<void> } | null>;
  } = {},
): Promise<{ requeued: number; skippedLive: number }> {
  const tryLock = options.tryLock ?? ((runId: string) => tryLockAnalysisRun(pool, runId));
  const { rows } = await pool.query<{ id: string; job_type: string; attempt_count: string }>(
    `SELECT r.id::text, d.job_type, r.attempt_count::text
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.pipeline_protocol = ANY($1::text[]) AND r.status = ANY($2::text[])
      ORDER BY r.id`,
    [[ANALYSIS_PIPELINE_SCHEMA, ANALYSIS_EVIDENCE_SCHEMA], ["acquiring", "running", "committing"]],
  );
  let requeued = 0;
  let skippedLive = 0;
  for (const run of rows) {
    if (options.inScope && !options.inScope(run.job_type)) continue;
    const lock = await tryLock(run.id);
    if (!lock) {
      skippedLive += 1;
      continue;
    }
    try {
      // 锁内复核状态与代次：拿到的还是刚才那条活动行才回收。
      // 回收即递增代次：排队期间旧执行者的回包、冻结、终态与失败标记全部失效。
      // committing 留下续跑标记，重新领取后只核对回执，不重跑模型。
      const { rowCount } = await pool.query(
        `UPDATE job_run
            SET status = 'queued', next_retry_at = NULL, finished_at = NULL,
                attempt_count = attempt_count + 1,
                evidence_replay_only = (pipeline_protocol = $5),
                -- 已有 commit 标记必须保留：恢复领取后再次失主时不能退回重跑模型
                pipeline_resume_stage = CASE
                  WHEN status = 'committing' OR pipeline_resume_stage = 'commit' THEN 'commit'
                  ELSE NULL END,
                ${ARCHIVE_ATTEMPT_GAPS_SQL}
          WHERE id = $1::bigint AND pipeline_protocol = ANY($2::text[]) AND status = ANY($3::text[])
            AND attempt_count = $4::int`,
        [run.id, [ANALYSIS_PIPELINE_SCHEMA, ANALYSIS_EVIDENCE_SCHEMA], ["acquiring", "running", "committing"],
          run.attempt_count, ANALYSIS_EVIDENCE_SCHEMA],
      );
      requeued += rowCount ?? 0;
    } finally {
      await lock.release();
    }
  }
  return { requeued, skippedLive };
}
