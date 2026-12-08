// 统一分析入口的读写服务：触发、时点目录、单次回读、冻结数据查看。
// 只做编排与轻量读模型；结论正文仍从各域自己的结果表与既有读取接口取。
import type pg from "pg";
import { ApiError, apiErrors } from "../../http/router.js";
import type { Db } from "../../scheduler/types.js";
import { ANALYSIS_DOMAINS, ANALYSIS_EVIDENCE_SCHEMA, ANALYSIS_PIPELINE_SCHEMA, type AnalysisDomain } from "./types.js";
import { DOMAIN_JOB_CODES, resolveAnalysisHandler } from "./registry.js";
import { hasActiveRunAtScope, lockAnalysisScope } from "./planned.js";
/** 与 planned.ts 同源的"在途"定义：受理/重试/放行共用一个口径，别再各自硬编码。 */
const ACTIVE_RUN_STATUSES = ["queued", "acquiring", "running", "committing"];
import { inServiceTransaction } from "../../db/transaction.js";
import { enqueueAnalysisRun, ARCHIVE_ATTEMPT_GAPS_SQL } from "./pipeline.js";
import { readSnapshot, summarizeSnapshotForRead, readSnapshotPart } from "./snapshot-service.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";
import type { TriggerMode } from "./time-window.js";
import { evidencePipelineEnabled, pipelineEnabled } from "./switch.js";
import { readRunSnapshot } from "../../scheduler/frozen-identity.js";
import { readSectorStagedSelection } from "../workbench/submission-service.js";
import { adoptEligibility } from "./sector-adopt.js";
import { analysisNow } from "./clock.js";
import { isCalendarDate, shanghaiDate } from "../../scheduler/time.js";
import { drainRequested } from "../../scheduler/service.js";
import { ENVELOPE_SQL, EXPECTATION_SCHEMA } from "../workbench/market-expectation-envelope.js";

const MARKET_JOB_CODES = [DOMAIN_JOB_CODES.market, "market_preopen_adjust"];
const MARKET_ENVELOPE_SQL = `COALESCE((${ENVELOPE_SQL}), r.artifacts->0->'preopen')`;

/**
 * 停领期间不受理新的分析任务：停领的用途是安全排空再切协议，
 * 这时受理只会让用户看着"已受理"却永远排不上，切换后还得人工清队。
 * 只封"新受理"，已在队列/在途的运行按各自落行时的协议继续。
 */
export function assertNotDraining(): void {
  if (drainRequested("agent")) {
    throw new ApiError(409, "DRAINING",
      "调度正在停领排空：暂不受理新的分析任务或分支重试，请等排空完成后再试");
  }
}

export function parseDomain(raw: string | undefined): AnalysisDomain {
  const domain = (raw ?? "").trim();
  if (!(ANALYSIS_DOMAINS as readonly string[]).includes(domain)) {
    throw apiErrors.badRequest(`domain 必须是 ${ANALYSIS_DOMAINS.join(" / ")}`);
  }
  return domain as AnalysisDomain;
}

export interface TriggerBody {
  mode?: unknown;
  target_date?: unknown;
  scope_key?: unknown;
  force_refresh?: unknown;
}

/**
 * 统一触发：先确认该域已接入 Handler（否则不建运行），再按 mode 走时窗。
 * 返回 202 语义的受理内容；在途冲突由 enqueueAnalysisRun 抛 409 带 active_run_id。
 */
/**
 * 用户显式"只重试未完成分支"：同一个 run、同一份快照与适用日，只把没有最终回执的冻结分支重新派发。
 * 原子防重：只有处于 partial/failed 且没有在途尝试时才能受理；两个会话同时点只有一个成功。
 */
export async function retryFailedBranches(
  pool: pg.Pool,
  domain: AnalysisDomain,
  runId: string,
): Promise<{ run_id: string; status: string; retried: boolean; attempt: number }> {
  if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
  if (domain !== "sector" && domain !== "market") {
    throw new ApiError(409, "DOMAIN_NOT_READY", `${domain} 暂不支持分支级重试`);
  }
  if (!pipelineEnabled(domain)) {
    throw new ApiError(409, "PIPELINE_DISABLED", `${domain} 的统一分析流水线未启用`);
  }
  // 重试同样是"新受理"：停领期间不再往队列里塞活
  assertNotDraining();
  await assertWorkbenchWriteAllowed(pool, "plan");
  // 校验与受理在同一事务、同一把范围锁下完成：与同范围的新触发/定时放行严格串行
  const claimed = await inServiceTransaction(pool, async (client) => {
    const row = (await client.query<{
      id: string; job_id: string; scope_key: string; status: string;
      snapshot_id: string | null; attempt_count: number; pipeline_protocol: string | null;
      trigger_kind: string; side_effect_policy: string; formal: boolean;
    }>(
      `SELECT r.id::text, r.job_id::text, r.scope_key, r.status, r.snapshot_id::text,
              r.attempt_count, r.pipeline_protocol, r.trigger_kind, r.side_effect_policy, r.formal
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE r.id = $1::bigint AND d.code = $2
        FOR UPDATE OF r`,
      [runId, DOMAIN_JOB_CODES[domain]],
    )).rows[0];
    if (!row) throw apiErrors.notFound(`运行 ${runId} 不属于 ${domain}`);
    if (!row.pipeline_protocol) {
      throw new ApiError(409, "LEGACY_RUN", "旧协议运行不支持分支级重试", { run_id: runId });
    }
    const evidenceMode = row.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA;
    // 协议分流：工具证据运行本来就没有最终快照，按证据重放，不拿 snapshot_id 判协议。
    if (!row.snapshot_id && !evidenceMode) {
      throw new ApiError(409, "SNAPSHOT_MISSING", "这次运行没有冻结快照，不能按分支重试");
    }
    // 大盘沿原快照重验只放手工、零副作用、非正式的那一次：不重新取数、不动正式基线。
    if (domain === "market" && (row.trigger_kind !== "manual" || row.side_effect_policy !== "none" || row.formal)) {
      throw new ApiError(409, "RETRY_REQUIRES_MANUAL",
        "大盘只允许沿原快照重试手工、零副作用、非正式的运行", { run_id: runId });
    }
    if (!["partial", "failed"].includes(row.status)) {
      throw new ApiError(409, "RUN_NOT_RETRYABLE",
        `运行当前状态是 ${row.status}，只有部分成功或失败才能重试分支`,
        { active_run_id: runId, status: row.status });
    }
    await lockAnalysisScope(client, row.job_id, row.scope_key);
    // 同任务同范围已有别的在途运行：按实际在途返回，不靠数据库唯一键冲突兜底
    if (await hasActiveRunAtScope(client, { jobId: row.job_id, scopeKey: row.scope_key, excludeRunId: runId })) {
      const active = (await client.query<{ id: string; status: string }>(
        `SELECT id::text, status FROM job_run
          WHERE job_id = $1::bigint AND scope_key = $2 AND status = ANY($3::text[]) AND id <> $4::bigint
          LIMIT 1`,
        [row.job_id, row.scope_key, ACTIVE_RUN_STATUSES, runId],
      )).rows[0];
      throw new ApiError(409, "SCOPE_BUSY", "同任务同范围已有在途运行，先等它结束再重试", {
        active_run_id: active?.id ?? null, status: active?.status ?? null, run_id: runId,
      });
    }
    // 只推进尝试号并回到队列：trigger_kind / 副作用资格 / 快照 / 适用日一律不动。
    // retry_requested_attempt 记下"用户显式重试的这一次"，调度据此按 P3 排序；
    // 系统失主恢复只加 attempt_count，不写这一列，所以不会被误当成显式重试。
    const updated = await client.query<{ attempt_count: number }>(
      `UPDATE job_run SET status = 'queued', attempt_count = attempt_count + 1,
              evidence_replay_only = (pipeline_protocol = $4),
              retry_requested_attempt = attempt_count + 1, next_retry_at = NULL,
              started_at = NULL, finished_at = NULL, pipeline_resume_stage = NULL,
              ${ARCHIVE_ATTEMPT_GAPS_SQL}
        WHERE id = $1::bigint AND status = $2 AND attempt_count = $3
        RETURNING attempt_count`,
      [row.id, row.status, row.attempt_count, ANALYSIS_EVIDENCE_SCHEMA],
    );
    if (!updated.rows[0]) {
      throw new ApiError(409, "RETRY_IN_PROGRESS", "这次运行已经有人在对账或重试，稍后再看", {
        active_run_id: runId,
      });
    }
    return { run_id: runId, status: "queued", retried: true, attempt: updated.rows[0]!.attempt_count };
  });
  return claimed;
}

export async function triggerAnalysisRun(
  pool: pg.Pool,
  domain: AnalysisDomain,
  body: TriggerBody,
): Promise<Record<string, unknown>> {
  // 按域开关默认关闭：关闭的域不建新协议运行，避免同一域出现"定时旧、手动新"两条路。
  if (!pipelineEnabled(domain)) {
    throw new ApiError(409, "PIPELINE_DISABLED",
      `${domain} 的统一分析流水线未启用（需按域显式开启 ANALYSIS_PIPELINE_DOMAINS），当前实例不接收该域的手工触发`);
  }
  const mode = body.mode === "postclose_rerun" ? "postclose_rerun" : body.mode === "intraday" ? "intraday" : null;
  if (!mode) throw apiErrors.badRequest("mode 必须是 intraday 或 postclose_rerun");
  // 旧 v1 域开关不自动切换手动盘后到新协议：新协议有独立、默认关闭的准入。
  // 板块与大盘共用同一套按需证据协议入口；准入默认关闭，只有显式开启的域才可绑定。
  const evidenceEligible = (domain === "market" || domain === "sector")
    && mode === "postclose_rerun" && evidencePipelineEnabled(domain);
  const protocol = evidenceEligible ? ANALYSIS_EVIDENCE_SCHEMA : ANALYSIS_PIPELINE_SCHEMA;
  const handler = resolveAnalysisHandler(pool, domain, protocol);
  if (!handler) {
    throw new ApiError(409, "DOMAIN_NOT_READY", `${domain} 的 Handler 尚未接入统一流水线，暂不接收触发`);
  }
  const phase = mode === "intraday" ? "intraday" : "postclose";
  if (handler.supportsPhase && !handler.supportsPhase(phase)) {
    throw new ApiError(409, "PHASE_NOT_SUPPORTED", `${domain} 暂不支持 ${phase} 分析`);
  }
  // 先判域是否接入，再说写权限：没接入时不应因实例是只读而给出误导性的写拒绝。
  // 停领期间不再受理手工触发：排空中的实例接了也领不到。
  assertNotDraining();
  await assertWorkbenchWriteAllowed(pool, "plan");
  const targetDate = typeof body.target_date === "string" ? body.target_date : undefined;
  if (targetDate !== undefined && !/^\d{4}-\d{2}-\d{2}$/u.test(targetDate)) {
    throw apiErrors.badRequest("target_date 必须是 YYYY-MM-DD");
  }
  const scopeKey = typeof body.scope_key === "string" && body.scope_key.trim() !== ""
    ? body.scope_key.trim() : undefined;
  const accepted = await enqueueAnalysisRun(pool, {
    jobCode: DOMAIN_JOB_CODES[domain],
    domain,
    mode: mode as TriggerMode,
    targetDate,
    scopeKey,
    forceRefresh: body.force_refresh === true,
    protocol,
  });
  return {
    run_id: accepted.runId,
    status: accepted.status,
    analysis_at: accepted.analysisAt,
    session_phase: accepted.sessionPhase,
    side_effect_policy: accepted.sideEffectPolicy,
    /** 入队时点只是请求时刻，冻结后才改写为实际分析时点。 */
    analysis_at_provisional: true,
  };
}

interface TimelineRow {
  id: string;
  status: string;
  session_phase: string | null;
  analysis_at: string;
  snapshot_id: string | null;
  trigger_kind: string;
  pipeline_protocol: string | null;
  published: boolean;
  formal: boolean | null;
  index_status: string | null;
  data_mode: string | null;
  headline_json: Record<string, unknown> | null;
}

/** 盘前旧报告和统一流水线共用时点目录。历史产物的编号仍用于回读正文。 */
async function marketTimeline(db: Db, input: { date?: string; scopeKey?: string }) {
  const today = shanghaiDate(analysisNow());
  const { rows } = await db.query<TimelineRow & {
    target_date: string; published_at: string | Date | null; job_code: string;
    business_key: string | null; direct: boolean; shadow: boolean;
  }>(
    `WITH candidates AS (
       SELECT r.id, r.target_date, r.status, r.snapshot_id, r.trigger_kind, r.pipeline_protocol,
              r.analysis_at, r.session_phase, d.code AS job_code,
              i.status AS index_status, i.formal AS indexed_formal, i.data_mode, i.headline_json,
              COALESCE(i.published_at, r.finished_at, r.created_at) AS published_at,
              (i.status IN ('complete', 'partial') AND (
                COALESCE(btrim(m.commentary_json->>'summary'), '') <> ''
                OR COALESCE(jsonb_array_length(m.indices_json), 0) > 0
              )) IS TRUE AS indexed_report,
              ${MARKET_ENVELOPE_SQL} AS envelope,
              (r.artifacts->0->>'schema' = $5) IS TRUE AS direct,
              (r.run_snapshot->>'shadow_product' = 'true') IS TRUE AS shadow
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
         LEFT JOIN analysis_run_index i ON i.run_id = r.id
         LEFT JOIN market_analysis_result m ON m.run_id = r.id
        WHERE d.code = ANY($1::text[])
          AND ($2::date IS NULL OR r.target_date = $2::date)
          AND ($3::text IS NULL OR r.scope_key = $3)
          AND r.target_date <= COALESCE($2::date, $4::date)
          AND r.status = ANY($6::text[])
     ), points AS (
       SELECT *, (status IN ('success', 'partial') AND (
         indexed_report OR (envelope->>'schema' = $5 AND envelope->>'kind' IN ('preopen', 'postclose') AND (
           COALESCE(btrim(envelope->'commentary'->>'summary'), '') <> ''
           OR COALESCE(jsonb_array_length(envelope->'indices'), 0) > 0
           OR COALESCE(jsonb_array_length(envelope->'scenarios'), 0) > 0
         ))
       )) IS TRUE AS published
       FROM candidates
     )
     SELECT p.id::text, p.target_date::text, p.status, p.snapshot_id::text, p.analysis_at, p.trigger_kind,
            COALESCE(p.session_phase, CASE WHEN p.job_code = 'market_preopen_adjust' THEN 'preopen' ELSE 'postclose' END) AS session_phase,
            p.pipeline_protocol, p.data_mode, p.published, p.published_at, p.index_status,
            COALESCE(p.indexed_formal, p.envelope->>'formal' = 'true') AS formal, p.headline_json,
            p.job_code, p.envelope->>'business_key' AS business_key, p.direct, p.shadow
       FROM points p
      WHERE p.target_date = COALESCE($2::date, (SELECT max(target_date) FROM points WHERE published), $4::date)
        AND (p.published OR p.status = ANY($7::text[]))
      ORDER BY p.analysis_at, p.id`,
    [MARKET_JOB_CODES, input.date ?? null, input.scopeKey ?? null, today, EXPECTATION_SCHEMA,
      ["success", "partial", ...ACTIVE_RUN_STATUSES], ACTIVE_RUN_STATUSES],
  );
  // 旧调度回执与正文承载行可能引用同一份产物，保留可精确打开的正文编号。
  const directKeys = new Set(rows.filter((row) => row.direct).map((row) => row.business_key).filter(Boolean));
  const visible = rows.filter((row) => row.direct || !row.business_key || !directKeys.has(row.business_key));
  const latest = visible.filter((row) => row.published).reduce<typeof visible[number] | null>((best, row) => {
    const publishedAt = (item: typeof row) => new Date(item.published_at ?? item.analysis_at).getTime();
    return !best || publishedAt(row) >= publishedAt(best) ? row : best;
  }, null);
  return {
    date: input.date ?? visible[0]?.target_date ?? today,
    domain: "market",
    items: visible.map((row) => ({
      ...timelinePoint(row), job_code: row.job_code,
      task_run_id: (row.shadow ? /:run:(\d+)(?::partial:\d+)?$/u.exec(row.business_key ?? "")?.[1] : null) ?? row.id,
    })),
    default_run_id: latest?.id ?? null,
  };
}

function timelinePoint(row: TimelineRow) {
  const dataMode = row.data_mode ?? (row.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA ? "tool_evidence" : "snapshot");
  return {
    run_id: row.id, analysis_at: row.analysis_at, session_phase: row.session_phase, trigger_kind: row.trigger_kind,
    status: row.status, formal: row.formal === true, published: row.published, index_status: row.index_status,
    headline: row.headline_json ?? {}, data_mode: dataMode,
    awaiting_data: dataMode !== "tool_evidence"
      && row.snapshot_id === null && ["queued", "acquiring", "running"].includes(row.status),
    time_source: row.pipeline_protocol === null ? "legacy_proxy"
      : (row.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA ? "tool_evidence" : "pipeline"),
  };
}

/** 按天 + 范围的时间点目录：在途与已发布合并，按 analysis_at 升序。 */
export async function analysisTimeline(
  db: Db,
  domain: AnalysisDomain,
  input: { date?: string; scopeKey?: string },
): Promise<Record<string, unknown>> {
  if (input.date !== undefined && !isCalendarDate(input.date)) {
    throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
  }
  if (domain === "market") return marketTimeline(db, input);
  if (!input.date) throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
  const { rows } = await db.query<TimelineRow>(
    `SELECT r.id::text, r.status, r.session_phase, r.analysis_at, r.snapshot_id::text,
            r.trigger_kind, r.pipeline_protocol,
            (i.run_id IS NOT NULL) AS published, i.formal, i.status AS index_status,
            i.data_mode, i.headline_json
       FROM job_run r
       JOIN job_definition d ON d.id = r.job_id
       LEFT JOIN analysis_run_index i ON i.run_id = r.id
      WHERE d.code = $1 AND r.target_date = $2::date
        AND ($3::text IS NULL OR r.scope_key = $3)
      ORDER BY r.analysis_at ASC, r.id ASC`,
    [DOMAIN_JOB_CODES[domain], input.date, input.scopeKey ?? null],
  );
  const items = rows.map(timelinePoint);
  // 默认取最新已发布且非 partial 的一条；partial 不盖过已完成
  const defaultRun = [...items].reverse().find((item) =>
    item.published && item.status === "success" && item.index_status !== "partial");
  return { date: input.date, domain, items, default_run_id: defaultRun?.run_id ?? null };
}

/** 单次回读：运行元数据 + 冻结快照摘要 + 本域结果。 */
export async function analysisRunDetail(
  db: Db,
  domain: AnalysisDomain,
  runId: string,
): Promise<Record<string, unknown>> {
  if (!/^\d+$/u.test(runId)) throw apiErrors.badRequest("runId 必须是数字");
  const { rows } = await db.query<{
    id: string; status: string; target_date: string; session_phase: string | null;
    analysis_at: string; snapshot_id: string | null; side_effect_policy: string; formal: boolean;
    trigger_kind: string; scope_key: string; data_gaps: unknown; log: string;
    pipeline_protocol: string | null; evidence_anchor_at: string | null;
    job_code: string; report: (Record<string, unknown> & { schema?: string; kind?: string; formal?: boolean }) | null;
  }>(
    `SELECT r.id::text, r.status, r.target_date::text, r.session_phase, r.analysis_at,
            r.snapshot_id::text, r.side_effect_policy, r.formal, r.trigger_kind, r.scope_key,
            r.data_gaps, r.log, r.pipeline_protocol, r.evidence_anchor_at::text AS evidence_anchor_at, d.code AS job_code,
            CASE WHEN $3::boolean THEN ${MARKET_ENVELOPE_SQL} END AS report
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1::bigint AND d.code = ANY($2::text[])`,
    [runId, domain === "market" ? MARKET_JOB_CODES : [DOMAIN_JOB_CODES[domain]], domain === "market"],
  );
  const run = rows[0];
  if (!run) throw apiErrors.notFound(`运行 ${runId} 不属于 ${domain}`);
  if (run.report?.schema === EXPECTATION_SCHEMA && ["success", "partial"].includes(run.status)) {
    return {
      run: {
        run_id: run.id, status: run.status, target_date: run.target_date, session_phase: run.session_phase ?? run.report.kind,
        analysis_at: run.analysis_at, formal: run.report.formal === true, trigger_kind: run.trigger_kind, data_mode: "legacy",
      },
      report: { ...run.report, run_id: run.id },
      market_as_of: run.evidence_anchor_at ?? null,
    };
  }
  const result = await readDomainResult(db, domain, runId);
  // 工具证据协议：页面只拿结论、时点、缺项和业务状态；不读也不返回快照/原始载荷。
  if (run.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA) {
    // 板块证据运行：只给分支/候选/缺项的最小投影，不读快照、不返回原始工具载荷。
    if (domain === "sector") {
      // 只有已发布（目录有终态行）的运行，其完成分支的候选才算可读；
      // DTO 只给结论、时点与缺项，不带内部证据 refs、日志或冻结载荷。
      const published = (await db.query(
        "SELECT 1 FROM analysis_run_index WHERE run_id = $1::bigint", [runId],
      )).rows.length > 0;
      const raw = await readSectorBranches(db, runId);
      // 只有「已发布 + 该支发布状态成功 + 最终回执完成」才算可读结论；
      // 失败与在途分支保留可读状态，但一律不给草稿（boards/candidates/empty_reason）。
      const branches = raw.map((branch) => {
        const readable = published && branch.completed
          && (branch.status === "success" || branch.status === "complete");
        return {
          branch_id: branch.branch_id,
          agent_id: branch.agent_id,
          agent_name: branch.agent_name,
          version_no: branch.version_no,
          status: published ? branch.status : "unpublished",
          completed: readable,
          read_only: true as const,
          empty_reason: readable ? (branch.empty_reason ?? null) : null,
          boards: readable ? (branch.boards ?? []).map((board) => ({
            board_code: board.board_code, name: board.name, reason: board.reason,
          })) : [],
          candidates: readable ? (branch.candidates ?? []).map((candidate) => ({
            instrument_code: candidate.instrument_code, board_code: candidate.board_code,
            name: candidate.name, reason: candidate.reason,
            counter_evidence: candidate.counter_evidence, indicators: candidate.indicators,
            entry: candidate.entry, invalidation: candidate.invalidation,
          })) : [],
        };
      });
      const candidates = branches
        .filter((branch) => branch.completed)
        .flatMap((branch) => branch.candidates.map((candidate) => ({ ...candidate, branch_id: branch.branch_id })));
      const identity = await readRunSnapshot(db, runId).catch(() => null);
      const gaps = Array.isArray(run.data_gaps) ? run.data_gaps : [];
      return {
        branches,
        candidates,
        run: {
          run_id: run.id, status: run.status, target_date: run.target_date,
          session_phase: run.session_phase, analysis_at: run.analysis_at,
          side_effect_policy: run.side_effect_policy, formal: run.formal,
          trigger_kind: run.trigger_kind, scope_key: run.scope_key,
          data_mode: "tool_evidence", gaps,
        },
        /** 行情截至用运行已绑定的锚点；没有绑定就是 null，不用目标日 15:00 硬造。 */
        market_as_of: run.evidence_anchor_at ?? null,
        for_date: identity?.for_date ?? null,
        /** 板块结论只读：本协议不提供采纳入口，也不表示已入池。 */
        adopt: null,
        error_code: run.status === "failed" ? (String(gaps[0] ?? "").split("：")[0] || null) : null,
        gaps,
      };
    }
    const row = (result ?? {}) as {
      commentary_json?: unknown; indices_json?: unknown; recap_json?: Record<string, unknown> | null;
    };
    const recap = row.recap_json ?? {};
    const gaps = Array.isArray(recap.gaps) ? recap.gaps
      : (Array.isArray(run.data_gaps) ? run.data_gaps : []);
    return {
      run: {
        run_id: run.id, status: run.status, target_date: run.target_date,
        session_phase: run.session_phase, analysis_at: run.analysis_at,
        side_effect_policy: run.side_effect_policy, formal: run.formal,
        trigger_kind: run.trigger_kind, scope_key: run.scope_key,
        data_mode: "tool_evidence", gaps,
      },
      /** 行情截至：已绑定行情锚点；run.analysis_at 是受理/分析时点，两者不能混用。 */
      market_as_of: recap.as_of ?? null,
      /** 失败时给稳定错误码（取自分组后的缺项前缀），不转发日志。 */
      error_code: run.status === "failed" ? (String(gaps[0] ?? "").split("：")[0] || null) : null,
      conclusion: {
        commentary: row.commentary_json ?? null,
        indices: row.indices_json ?? [],
        as_of: recap.as_of ?? null,
        for_date: recap.for_date ?? null,
        index_values: recap.index_values ?? [],
        gaps,
      },
      gaps,
    };
  }
  const snapshot = run.snapshot_id ? await readSnapshot(db, run.snapshot_id) : null;
  // 板块：候选按冻结分支及其最终回执展开，页面据此核对并显式采纳
  const branches = domain === "sector" ? await readSectorBranches(db, runId) : [];
  const candidates = branches
    .filter((branch) => branch.completed)
    .flatMap((branch) => branch.candidates.map((candidate) => ({ ...candidate, branch_id: branch.branch_id })));
  // 页面只展示"能不能采纳"：判定在服务端按同一口径算，浏览器时钟不参与
  const adopt = domain === "sector"
    ? adoptEligibility({
      pipeline_protocol: (await db.query<{ pipeline_protocol: string | null }>(
        "SELECT pipeline_protocol FROM job_run WHERE id = $1::bigint", [runId])).rows[0]?.pipeline_protocol ?? null,
      session_phase: run.session_phase, side_effect_policy: run.side_effect_policy,
      status: run.status, target_date: run.target_date, has_snapshot: Boolean(snapshot),
    }, shanghaiDate(analysisNow()))
    : null;
  return {
    candidates,
    branches,
    adopt,
    run: {
      run_id: run.id, status: run.status, target_date: run.target_date,
      session_phase: run.session_phase, analysis_at: run.analysis_at,
      side_effect_policy: run.side_effect_policy, formal: run.formal,
      trigger_kind: run.trigger_kind, scope_key: run.scope_key,
      data_mode: "snapshot", gaps: run.data_gaps, log: run.log,
    },
    snapshot: snapshot ? summarizeSnapshotForRead(snapshot) : null,
    result,
    // 页面要把这次运行自己的指数数值贴出来：取该运行快照里 indices 分段的实际值，缺项就是空
    facts: snapshot
      ? ((snapshot.parts.find((part) => part.partKey === "indices")?.payload ?? []) as Array<Record<string, unknown>>)
      : [],
  };
}

export interface CandidateView {
  instrument_code: string; board_code: string | null; name: string | null;
  reason: string | null; counter_evidence: string[]; evidence_refs: string[];
  indicators: unknown[]; entry: Record<string, unknown> | null;
  invalidation: string | null;
  /** 该候选所属的已接受候选回执：确认采纳时随请求带回，服务端按它复核。 */
  submission_id: string; receipt_version_no: number;
}

export interface SectorBoardView {
  board_code: string; name: string | null; reason: string; evidence_refs: string[];
}

export interface SectorBranchView {
  branch_id: string; agent_id: string; agent_name: string | null; version_no: number;
  status: string; error: string | null;
  /** 有最终完成回执才算可采纳分支；未完成分支只展示状态与原因。 */
  completed: boolean;
  empty_reason: string | null;
  boards: SectorBoardView[];
  candidates: CandidateView[];
}

type StagedCandidate = {
  code?: unknown; board_code?: unknown; reason?: unknown; evidence_refs?: unknown;
  counter_evidence?: unknown; indicators?: unknown; entry?: Record<string, unknown> | null;
};

/**
 * 板块分支视图：冻结身份 + 本次运行的域结果 + 每个分支的最终接受回执。
 * 只从"已完成的最终回执"推导可采纳候选，不合并未完成暂存批、不读其它运行。
 */
async function readSectorBranches(db: Db, runId: string): Promise<SectorBranchView[]> {
  const identity = await readRunSnapshot(db, runId).catch(() => null);
  const agents = identity?.agents ?? [];
  const resultRow = (await db.query<{
    branches: Array<{ branch_id: string; status: string; error?: string }>;
  }>(`SELECT branches_json->'branches' AS branches FROM sector_analysis_result WHERE run_id = $1::bigint`, [runId])).rows[0];
  const statusById = new Map((resultRow?.branches ?? []).map((branch) => [branch.branch_id, branch]));
  const names = new Map<string, string>();
  const agentsRow = await db.query<{ id: string; name: string }>(
    `SELECT id::text, name FROM agent WHERE id = ANY($1::bigint[])`,
    [agents.map((agent) => agent.agent_id)],
  ).catch(() => ({ rows: [] as Array<{ id: string; name: string }> }));
  for (const row of agentsRow.rows) names.set(row.id, row.name);

  const out: SectorBranchView[] = [];
  for (const agent of agents) {
    const staged = await readSectorStagedSelection(db, { runId, branchId: agent.branch_id });
    // 最终回执的 id 必须来自该分支 stage 的最后一版接受行
    const receipt = (await db.query<{ id: string; version_no: number }>(
      `SELECT id::text, version_no FROM task_submission
        WHERE run_id = $1::bigint AND branch_id = $2 AND stage = 'sector_candidates'
        ORDER BY version_no DESC, id DESC LIMIT 1`, [runId, agent.branch_id],
    )).rows[0];
    const candidates: CandidateView[] = (staged.candidates ?? []).map((item: StagedCandidate) => ({
      instrument_code: String(item.code ?? ""),
      board_code: item.board_code ? String(item.board_code) : null,
      name: null,
      reason: item.reason ? String(item.reason) : null,
      counter_evidence: Array.isArray(item.counter_evidence) ? (item.counter_evidence as unknown[]).map(String) : [],
      evidence_refs: Array.isArray(item.evidence_refs) ? (item.evidence_refs as unknown[]).map(String) : [],
      indicators: Array.isArray(item.indicators) ? item.indicators : [],
      entry: item.entry ?? null,
      invalidation: item.entry?.invalidation ? String(item.entry.invalidation) : null,
      submission_id: receipt?.id ?? "",
      receipt_version_no: Number(receipt?.version_no ?? 0),
    }));
    out.push({
      branch_id: agent.branch_id,
      agent_id: agent.agent_id,
      agent_name: names.get(agent.agent_id) ?? null,
      version_no: agent.version_no,
      status: statusById.get(agent.branch_id)?.status ?? "unknown",
      error: statusById.get(agent.branch_id)?.error ?? null,
      completed: staged.completed,
      empty_reason: staged.empty_reason ?? null,
      boards: (staged.boards ?? []).map((board) => ({
        board_code: board.board_code,
        name: null,
        reason: String(board.reason ?? ""),
        evidence_refs: Array.isArray(board.evidence_refs) ? board.evidence_refs.map(String) : [],
      })),
      candidates,
    });
  }
  // 代码 → 名称：只补已存目录，缺名就留空
  const codes = [...new Set(out.flatMap((branch) =>
    [...branch.candidates.map((candidate) => candidate.instrument_code), ...branch.boards.map((board) => board.board_code)]))];
  if (codes.length > 0) {
    const rows = (await db.query<{ code: string; name: string | null }>(
      `SELECT code, name FROM market_instrument WHERE code = ANY($1::text[])`, [codes],
    )).rows;
    const byCode = new Map(rows.map((row) => [row.code, row.name]));
    for (const branch of out) {
      for (const candidate of branch.candidates) candidate.name = byCode.get(candidate.instrument_code) ?? null;
      for (const board of branch.boards) board.name = byCode.get(board.board_code) ?? null;
    }
  }
  return out;
}

async function readDomainResult(db: Db, domain: AnalysisDomain, runId: string): Promise<unknown> {
  const table = {
    market: "market_analysis_result",
    sector: "sector_analysis_result",
    pool_review: "pool_review_result",
    watch_research: "watch_research_result",
  }[domain];
  const { rows } = await db.query(`SELECT * FROM ${table} WHERE run_id = $1::bigint`, [runId]);
  return rows[0] ?? null;
}

/** 冻结数据：不给整包，只给摘要；带 part 时才取那一段。 */
export async function analysisSnapshotView(
  db: Db,
  snapshotId: string,
  partKey?: string,
): Promise<Record<string, unknown>> {
  if (!/^\d+$/u.test(snapshotId)) throw apiErrors.badRequest("snapshotId 必须是数字");
  if (partKey) {
    const part = await readSnapshotPart(db, snapshotId, partKey);
    if (!part) throw apiErrors.notFound(`快照 ${snapshotId} 没有分段 ${partKey}`);
    return { snapshot_id: Number(snapshotId), part_key: part.partKey, data_source: part.dataSource, payload: part.payload };
  }
  const snapshot = await readSnapshot(db, snapshotId);
  if (!snapshot) throw apiErrors.notFound(`快照 ${snapshotId} 不存在`);
  return summarizeSnapshotForRead(snapshot);
}
