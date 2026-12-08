import { apiErrors } from "../http/router.js";
import { inServiceTransaction, type TransactionDb } from "../db/transaction.js";
import { sameTimestampVersion } from "../db/timestamp.js";
import { assertJobType, isWorkbenchJob, validateJobConfig } from "./config.js";
import { buildRunSnapshot } from "./run-snapshot.js";
import { assertBackupAllowed, assertWorkbenchWriteAllowed } from "../modules/workbench/write-guard.js";
import { hasActiveRunAtScope, lockAnalysisScope } from "../modules/analysis/planned.js";
import {
  assertCron, cronOccurrences, dailyMarketGate, isCalendarDate, isScheduledTradingDay, nextCronRun,
  SCHEDULER_TIMEZONE, shanghaiDate, shanghaiMinuteOfDay, upcomingCronRuns,
} from "./time.js";
import {
  evaluateDependency, findScheduledTask, MANUAL_TASK_CODES, SCHEDULED_TASKS, SCHEDULED_TASK_CODES, type TaskDependency,
} from "./task-catalog.js";
import { describeCron } from "./schedule-text.js";
import type {
  DatasourceJobConfig,
  Db,
  JobDefinitionRow,
  JobDefinitionWithLatest,
  JobRunRow,
  JobRunOutputRow,
  JobPhase,
  JobType,
} from "./types.js";
import { JOB_PHASES } from "./types.js";

const CODE_RE = /^[a-z][a-z0-9_]{0,62}$/;

function runCapability(jobType: string, requires: readonly string[] = []): string {
  return requires[0] ?? (jobType === "datasource" ? "collect" : "plan");
}

function assertCode(value: unknown): string {
  if (typeof value !== "string" || !CODE_RE.test(value)) {
    throw apiErrors.badRequest("code 必须以小写字母开头，且只含小写字母、数字和下划线");
  }
  return value;
}

function assertName(value: unknown): string {
  if (typeof value !== "string" || !value.trim() || value.trim().length > 100) {
    throw apiErrors.badRequest("name 必须是 1–100 字符的非空字符串");
  }
  return value.trim();
}

function validationError(error: unknown): never {
  throw apiErrors.badRequest((error as Error).message);
}

function assertPurpose(value: unknown): string | null {
  if (value === undefined || value === null) return null;
  if (typeof value !== "string") throw apiErrors.badRequest("purpose 必须是字符串或 null");
  const trimmed = value.trim();
  if (!trimmed) return null;
  if (trimmed.length > 500) throw apiErrors.badRequest("purpose 不得超过 500 字符");
  return trimmed;
}

function assertPhase(value: unknown): JobPhase | null {
  if (value === undefined || value === null) return null;
  if (typeof value !== "string" || !(JOB_PHASES as readonly string[]).includes(value)) {
    throw apiErrors.badRequest(`phase 只能是：${JOB_PHASES.join("、")}`);
  }
  return value as JobPhase;
}

function assertPriority(value: unknown): number | null {
  if (value === undefined || value === null) return null;
  if (typeof value !== "number" || !Number.isInteger(value) || value < 1 || value > 999) {
    throw apiErrors.badRequest("priority 必须是 1–999 的整数或 null");
  }
  return value;
}

function assertTradingDayOnly(value: unknown): boolean {
  if (value === undefined || value === null) return true;
  if (typeof value !== "boolean") throw apiErrors.badRequest("trading_day_only 必须是布尔值");
  return value;
}

/** 页面分组：datasource/worker 归数据与运维，analysis 归 Agent。 */
function groupOf(jobType: string): "data" | "agent" | "ops" {
  if (jobType === "analysis") return "agent";
  if (jobType === "worker") return "ops";
  return "data";
}

export async function listJobDefinitions(db: Db): Promise<JobDefinitionWithLatest[]> {
  // 最近一次运行随定义一起取，避免页面逐条再查。
  const result = await db.query<JobDefinitionRow & { latest_run_id: string | null }>(
    `SELECT d.id::text, d.code, d.name, d.cron, d.job_type, d.config, d.prompt_id::text, to_jsonb(d)->>'model_id' AS model_id,
            d.purpose, d.phase, d.priority, d.strategy_code, d.agent_role, d.trading_day_only, d.execution_scope, d.enabled,
            to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
            to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at,
            latest.id::text AS latest_run_id
       FROM job_definition d
       LEFT JOIN LATERAL (
         SELECT r.id FROM job_run r
          WHERE r.job_id = d.id
            AND coalesce(r.run_snapshot->>'shadow_product', 'false') <> 'true'
          ORDER BY r.created_at DESC LIMIT 1
       ) latest ON true
      ORDER BY d.priority NULLS LAST, d.code`,
  );
  const latestIds = result.rows.map((row) => row.latest_run_id).filter((id): id is string => Boolean(id));
  const latestRuns = new Map<string, Partial<JobRunRow>>();
  if (latestIds.length > 0) {
    const runs = await db.query<JobRunRow>(
      `SELECT id::text, target_date::text AS target_date, status, attempt_count,
              to_char(scheduled_for AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS scheduled_for,
              to_char(started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS started_at,
              to_char(finished_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS finished_at,
              data_gaps
         FROM job_run WHERE id = ANY($1::bigint[])`,
      [latestIds],
    );
    for (const run of runs.rows) latestRuns.set(run.id, run);
  }
  return result.rows.map((row) => ({
    ...row,
    latest_run: row.latest_run_id ? latestRuns.get(row.latest_run_id) ?? null : null,
    next_run: row.enabled ? nextCronRun(row.cron)?.toISOString() ?? null : null,
    upcoming: row.enabled ? upcomingCronRuns(row.cron, 3) : [],
    schedule_text: describeCron(row.cron, row.trading_day_only).text,
    group: groupOf(row.job_type),
    unsupported: !isWorkbenchJob(row.code),
  })) as JobDefinitionWithLatest[];
}

export async function findJobByCode(db: Db, code: string): Promise<JobDefinitionRow | null> {
  const result = await db.query<JobDefinitionRow>(
    `SELECT d.id::text, d.code, d.name, d.cron, d.job_type, d.config, d.prompt_id::text,
            to_jsonb(d)->>'model_id' AS model_id, d.purpose, d.phase, d.priority, d.strategy_code, d.agent_role,
            d.trading_day_only, d.execution_scope, d.enabled,
            to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
            to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at
       FROM job_definition d WHERE d.code = $1`,
    [code],
  );
  return result.rows[0] ?? null;
}

export async function createJobDefinition(
  db: Db,
  input: {
    code: unknown; name: unknown; cron: unknown; job_type: unknown; config: unknown;
    model_id?: unknown; enabled?: unknown;
    purpose?: unknown; phase?: unknown; priority?: unknown; trading_day_only?: unknown;
  },
): Promise<JobDefinitionRow> {
  const code = assertCode(input.code);
  if (!isWorkbenchJob(code)) {
    throw apiErrors.badRequest(`code ${code} 未登记为工作台任务，不能写入作业定义`);
  }
  const name = assertName(input.name);
  let cron: string;
  let jobType: JobType;
  let config;
  try {
    cron = assertCron(input.cron);
    jobType = assertJobType(input.job_type);
    config = validateJobConfig(jobType, input.config);
  } catch (error) {
    validationError(error);
  }
  if (input.enabled !== undefined && typeof input.enabled !== "boolean") {
    throw apiErrors.badRequest("enabled 必须是布尔值");
  }
  const purpose = assertPurpose(input.purpose);
  const phase = assertPhase(input.phase);
  const priority = assertPriority(input.priority);
  const tradingDayOnly = assertTradingDayOnly(input.trading_day_only);
  if (input.model_id !== undefined && input.model_id !== null) {
    throw apiErrors.badRequest("工作台数据任务不能指定模型");
  }
  const result = await db.query<JobDefinitionRow>(
    `INSERT INTO job_definition (code, name, cron, job_type, config, model_id, purpose, phase, priority, trading_day_only, enabled)
     VALUES ($1, $2, $3, $4, $5, NULL, $6, $7, $8, $9, $10)
     RETURNING id::text, code, name, cron, job_type, config, prompt_id::text, model_id::text, purpose, phase, priority,
               strategy_code, agent_role, trading_day_only, execution_scope, enabled,
               to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
               to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at`,
    [code, name, cron, jobType, JSON.stringify(config), purpose, phase, priority, tradingDayOnly, input.enabled ?? true],
  );
  return result.rows[0]!;
}

export async function updateJobDefinition(
  db: Db,
  code: string,
  patch: Record<string, unknown>,
): Promise<JobDefinitionRow> {
  const allowed = ["name", "cron", "job_type", "config", "enabled", "purpose", "phase", "priority", "trading_day_only", "base_updated_at"];
  const unknown = Object.keys(patch).filter((key) => !allowed.includes(key));
  if (unknown.length > 0) throw apiErrors.badRequest(`包含未知字段：${unknown.join(", ")}`);
  if (Object.keys(patch).length === 0) throw apiErrors.badRequest("缺少可更新字段");
  if (!isWorkbenchJob(code)) throw apiErrors.badRequest(`任务 ${code} 不在工作台任务白名单内`);
  const current = await findJobByCode(db, code);
  if (!current) throw apiErrors.notFound(`未知作业 code：${code}`);

  const name = patch.name === undefined ? current.name : assertName(patch.name);
  let cron: string;
  let jobType: JobType;
  let config;
  try {
    cron = patch.cron === undefined ? current.cron : assertCron(patch.cron);
    jobType = patch.job_type === undefined ? current.job_type : assertJobType(patch.job_type);
    // 只在真的改 config 时重新校验：工作台的 datasource 任务用适配器执行、没有 pipeline，
    // 纯启停/改名不应该被旧的 pipeline 白名单挡住。
    config = patch.config === undefined ? current.config : validateJobConfig(jobType, patch.config);
  } catch (error) {
    validationError(error);
  }
  if (patch.enabled !== undefined && typeof patch.enabled !== "boolean") {
    throw apiErrors.badRequest("enabled 必须是布尔值");
  }
  if (patch.base_updated_at !== undefined && typeof patch.base_updated_at !== "string") {
    throw apiErrors.badRequest("base_updated_at 必须是时间字符串");
  }
  if (patch.base_updated_at !== undefined && Number.isNaN(new Date(patch.base_updated_at).getTime())) {
    throw apiErrors.badRequest("base_updated_at 必须是有效时间字符串");
  }
  const baseUpdatedAt = patch.base_updated_at === undefined
    ? null
    : sameTimestampVersion(current.updated_at, patch.base_updated_at) ? current.updated_at : patch.base_updated_at;
  const purpose = patch.purpose === undefined ? current.purpose : assertPurpose(patch.purpose);
  const phase = patch.phase === undefined ? current.phase : assertPhase(patch.phase);
  const priority = patch.priority === undefined ? current.priority : assertPriority(patch.priority);
  const tradingDayOnly = patch.trading_day_only === undefined ? current.trading_day_only : assertTradingDayOnly(patch.trading_day_only);
  const result = await db.query<JobDefinitionRow>(
    `UPDATE job_definition
        SET name = $2, cron = $3, job_type = $4, config = $5, enabled = $6,
            purpose = $7, phase = $8, priority = $9, trading_day_only = $10, updated_at = now()
      WHERE code = $1
        AND ($11::timestamptz IS NULL OR updated_at = $11::timestamptz)
      RETURNING id::text, code, name, cron, job_type, config, prompt_id::text, model_id::text, purpose, phase, priority,
                strategy_code, agent_role, trading_day_only, execution_scope, enabled,
                to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
                to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at`,
    [code, name, cron, jobType, JSON.stringify(config), patch.enabled ?? current.enabled, purpose, phase, priority, tradingDayOnly, baseUpdatedAt],
  );
  if (!result.rows[0]) throw apiErrors.conflict("作业定义已被其他会话更新，请刷新后重试");
  return result.rows[0];
}

export async function listJobRuns(db: Db, jobId: string, limit: number, targetDate?: string) {
  const result = await db.query<Pick<JobRunRow, "id" | "target_date" | "trigger_kind" | "scheduled_for"
    | "status" | "attempt_count" | "next_retry_at" | "log" | "started_at" | "finished_at" | "created_at" | "backfill_of"> & { can_backfill: boolean }>(
    `SELECT id::text, target_date::text, trigger_kind, scheduled_for, status, attempt_count, next_retry_at,
            left(log, 500) AS log, started_at, finished_at, created_at,
            run_snapshot->>'backfill_of' AS backfill_of,
            (scope_key = 'global' AND account_id IS NULL AND status IN ('missed','failed','partial')) AS can_backfill
       FROM job_run WHERE job_id = $1 AND ($3::date IS NULL OR target_date = $3::date)
        AND coalesce(run_snapshot->>'shadow_product', 'false') <> 'true'
      ORDER BY COALESCE(started_at, scheduled_for, created_at) DESC, job_run.id DESC LIMIT $2`,
    [jobId, limit, targetDate ?? null],
  );
  return result.rows;
}

/** 全任务运行目录。用原始 bigint 编号翻页，避免转换成字符串后按字典序排列。 */
export async function listAllJobRuns(db: Db, limit: number, beforeId: string | null) {
  const { rows } = await db.query<Pick<JobRunRow, "id" | "status" | "target_date" | "trigger_kind"
    | "started_at" | "scheduled_for" | "created_at"> & { task_name: string; task_code: string }>(
    `SELECT r.id::text, d.name AS task_name, d.code AS task_code, r.status, r.target_date::text,
            r.trigger_kind, r.started_at, r.scheduled_for, r.created_at
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE ($1::bigint IS NULL OR r.id < $1::bigint)
        AND COALESCE(r.run_snapshot->>'shadow_product', 'false') <> 'true'
      ORDER BY r.id DESC LIMIT $2`,
    [beforeId, limit + 1],
  );
  const items = rows.slice(0, limit);
  return { items, next_cursor: rows.length > limit ? items.at(-1)!.id : null };
}

export async function findJobRunById(db: Db, id: string): Promise<(JobRunRow & { job: JobDefinitionRow }) | null> {
  const result = await db.query<JobRunRow & { job: JobDefinitionRow }>(
    `SELECT r.id::text, r.job_id::text, r.prompt_revision_id::text,
            r.session_id::text, r.account_id::text, r.strategy_change_seq::text, r.strategy_snapshot_hash,
            r.target_date::text,
            r.trigger_kind, r.scheduled_for, r.status, r.attempt_count, r.next_retry_at,
            r.log, r.artifacts, r.data_gaps, r.result_md, r.started_at, r.finished_at, r.created_at,
            r.dispatch_scope, r.dispatch_no, r.side_effect_policy,
            r.run_snapshot->>'backfill_of' AS backfill_of,
            (r.scope_key = 'global' AND r.account_id IS NULL AND r.status IN ('missed','failed','partial')
              AND coalesce(r.run_snapshot->>'shadow_product', 'false') <> 'true') AS can_backfill,
            json_build_object('id', d.id::text, 'code', d.code, 'name', d.name,
              'cron', d.cron, 'job_type', d.job_type, 'config', d.config, 'prompt_id', d.prompt_id::text,
              'model_id', to_jsonb(d)->>'model_id',
              'trading_day_only', d.trading_day_only, 'execution_scope', d.execution_scope, 'enabled', d.enabled,
              'created_at', to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
              'updated_at', to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')) AS job
       FROM job_run r JOIN job_definition d ON d.id = r.job_id WHERE r.id = $1`,
    [id],
  );
  return result.rows[0] ?? null;
}

const OUTPUT_SELECT = `SELECT account_id::text,id::text, job_id::text, run_id::text, session_id::text,
  output_type, target_date::text, markdown, sha256, status, source,
  supersedes_output_id::text, strategy_change_seq::text, strategy_snapshot_hash,
  created_at FROM job_run_output`;

export async function listJobOutputs(
  db: Db,
  jobId: string,
  limit: number,
  targetDate?: string,
): Promise<JobRunOutputRow[]> {
  const result = await db.query<JobRunOutputRow>(
    `${OUTPUT_SELECT} WHERE job_id = $1 AND ($3::date IS NULL OR target_date = $3::date)
      ORDER BY target_date DESC, id DESC LIMIT $2`,
    [jobId, limit, targetDate ?? null],
  );
  return result.rows;
}

export async function listRunOutputs(db: Db, runId: string): Promise<JobRunOutputRow[]> {
  const result = await db.query<JobRunOutputRow>(
    `${OUTPUT_SELECT} WHERE run_id = $1 ORDER BY id DESC`,
    [runId],
  );
  return result.rows;
}

export async function findJobOutputById(
  db: Db,
  id: string,
): Promise<(JobRunOutputRow & { job: JobDefinitionRow }) | null> {
  const result = await db.query<JobRunOutputRow & { job: JobDefinitionRow }>(
    `SELECT o.id::text, o.job_id::text, o.run_id::text, o.session_id::text, o.account_id::text,
            o.output_type, o.target_date::text, o.markdown, o.sha256, o.status, o.source,
            o.supersedes_output_id::text, o.strategy_change_seq::text, o.strategy_snapshot_hash,
            o.created_at,
            json_build_object('id', d.id::text, 'code', d.code, 'name', d.name,
              'cron', d.cron, 'job_type', d.job_type, 'config', d.config,
              'prompt_id', d.prompt_id::text, 'model_id', to_jsonb(d)->>'model_id', 'enabled', d.enabled,
              'created_at', to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
              'updated_at', to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')) AS job
       FROM job_run_output o JOIN job_definition d ON d.id = o.job_id
      WHERE o.id = $1`,
    [id],
  );
  return result.rows[0] ?? null;
}

/**
 * 调度域与域内编号：数据侧（datasource/worker）与 Agent 侧（analysis）各自独立递增。
 * 编号只是展示号，同时保留 job_run.id 与历史深链；域内唯一由唯一索引兜底。
 */
export async function assignDispatchNumber(
  client: Pick<import("pg").PoolClient, "query">,
  input: { runId: string; jobType: string },
): Promise<{ scope: "data" | "agent"; no: string }> {
  const scope: "data" | "agent" = input.jobType === "analysis" ? "agent" : "data";
  const sequence = scope === "agent" ? "job_run_no_agent_seq" : "job_run_no_data_seq";
  const assigned = await client.query<{ no: string }>(
    `UPDATE job_run
        SET dispatch_scope = $2,
            dispatch_no = nextval('${sequence}')
      WHERE id = $1::bigint
      RETURNING dispatch_no::text AS no`,
    [input.runId, scope],
  );
  return { scope, no: assigned.rows[0]?.no ?? "" };
}

export async function queueManualJob(
  db: TransactionDb,
  code: string,
  requestedTargetDate?: string,
  now = new Date(),
  options: { simulation?: boolean; rerun?: boolean; sourceRunId?: string } = {},
): Promise<JobRunRow & { reused: boolean }> {
  const today = shanghaiDate(now);
  if (requestedTargetDate !== undefined && !isCalendarDate(requestedTargetDate)) {
    throw apiErrors.badRequest("目标日必须为有效日期（年-月-日）");
  }
  const sourceRunId = options.sourceRunId;
  if (sourceRunId !== undefined && (!/^[1-9]\d{0,18}$/u.test(sourceRunId) || BigInt(sourceRunId) > 9223372036854775807n)) {
    throw apiErrors.badRequest("原运行编号无效");
  }
  if (!isWorkbenchJob(code)) throw apiErrors.badRequest(`任务 ${code} 不在工作台任务白名单内`);
  return inServiceTransaction(db, async (client) => {
    const def = await findJobByCode(client, code);
    if (!def) throw apiErrors.notFound(`未知作业 code：${code}`);
    const spec = findScheduledTask(code);
    if (spec && (spec.executor !== "ready" || spec.job_type !== def.job_type)) {
      throw apiErrors.conflict("此任务的执行器尚不可用");
    }
    if (def.execution_scope === "account") throw apiErrors.conflict("账户级任务须从对应业务入口执行");
    const capability = runCapability(def.job_type, spec?.requires);
    if (capability === "export") await assertBackupAllowed(client, "export");
    else await assertWorkbenchWriteAllowed(client, capability);

    let originalDate: string | undefined;
    if (sourceRunId) {
      const original = (await client.query<{ target_date: string; status: string }>(
        `SELECT target_date::text, status FROM job_run
          WHERE id = $1::bigint AND job_id = $2::bigint AND account_id IS NULL AND scope_key = 'global'
            AND coalesce(run_snapshot->>'shadow_product', 'false') <> 'true'`,
        [sourceRunId, def.id],
      )).rows[0];
      if (!original) throw apiErrors.notFound("此任务下没有对应的可补跑运行");
      if (!["missed", "failed", "partial"].includes(original.status)) throw apiErrors.conflict("只能补跑错过、失败或部分完成的运行");
      originalDate = original.target_date;
    }
    let config: DatasourceJobConfig | undefined;
    if (def.job_type !== "datasource" || spec?.pipeline || !spec) {
      try {
        config = validateJobConfig(def.job_type, def.config) as DatasourceJobConfig;
      } catch (error) {
        throw apiErrors.badRequest(`作业配置不可执行：${(error as Error).message}`);
      }
    }
    if (def.job_type === "datasource" && config?.export_volume) await assertBackupAllowed(client, "export");
    const supportsHistory = spec?.historical_run === true || config?.pipeline === "daily_market_update";
    const targetDate = requestedTargetDate ?? (supportsHistory ? originalDate : undefined) ?? today;
    if (!isCalendarDate(targetDate)) throw apiErrors.badRequest("原记录的目标日无效");
    if (targetDate > today) throw apiErrors.badRequest("目标日不能晚于北京时间今天");
    if (originalDate && supportsHistory && targetDate !== originalDate) {
      throw apiErrors.badRequest("补跑的目标日与原记录不一致");
    }
    if (targetDate < today && !supportsHistory) {
      throw apiErrors.badRequest("此任务使用当前数据或当前对象，请在当天执行");
    }
    if (code === "workbench_collect_daily" || config?.pipeline === "daily_market_update") {
      const gate = await dailyMarketGate(client, targetDate, now);
      if (gate.action !== "run") throw apiErrors.badRequest(gate.reason);
    } else if (def.trading_day_only || spec?.trading_day_only) {
      const day = (await client.query<{ is_open: boolean }>(
        "SELECT is_open FROM market_trading_day WHERE trade_date = $1::date", [targetDate],
      )).rows[0];
      if (!day?.is_open) throw apiErrors.badRequest(day ? "目标日休市" : "目标日缺少交易日历记录");
    }
    const minute = shanghaiMinuteOfDay(now);
    if ((code === "market_news_preopen" || code === "market_preopen_adjust") && minute >= 9 * 60 + 30) {
      throw apiErrors.badRequest("盘前任务须在北京时间当天 09:30 前手动执行");
    }
    if (targetDate === today && spec?.historical_run && minute < 15 * 60) {
      throw apiErrors.badRequest("目标日尚未收盘，请在北京时间 15:00 后执行");
    }

    await lockAnalysisScope(client, def.id, "global");
    const active = (await client.query<JobRunRow & { simulation: boolean }>(
      `SELECT id::text, job_id::text, prompt_revision_id::text, session_id::text, account_id::text,
              strategy_change_seq::text, strategy_snapshot_hash, target_date::text, trigger_kind,
              scheduled_for, status, attempt_count, next_retry_at, log, artifacts, data_gaps,
              result_md, started_at, finished_at, created_at, dispatch_scope, dispatch_no::text,
              run_snapshot->>'backfill_of' AS backfill_of,
              coalesce(run_snapshot->>'simulation', 'false') = 'true' AS simulation
         FROM job_run WHERE job_id = $1::bigint AND scope_key = 'global'
          AND status IN ('queued', 'acquiring', 'running', 'committing')
          AND coalesce(run_snapshot->>'shadow_product', 'false') <> 'true'
        LIMIT 1`, [def.id],
    )).rows[0];
    if (active) {
      const { simulation, ...existing } = active;
      if (existing.target_date !== targetDate) throw apiErrors.conflict(`任务已有 ${existing.target_date} 的运行 #${existing.id} 在途`);
      if (simulation !== (options.simulation === true)) throw apiErrors.conflict("同一目标日有不同用途的运行在途");
      return { ...existing, reused: true };
    }
    // 创建运行时一次冻结配置与身份：之后改绑定/排程都不会影响这次运行
    const snapshot = await buildRunSnapshot(client, { code, targetDate, now, ...(def.job_type !== "analysis" ? { prefetchFacts: false } : {}) });
    // 用途只由这一次手动运行显式声明并冻结：正常 / 模拟，缺标记按未知处理（旧运行）
    snapshot.purpose = options.simulation === true ? "simulation" : "normal";
    // 显式重跑：只影响发布方式（另存一版），不改事实与冻结口径
    if (options.rerun === true) snapshot.rerun = true;
    snapshot.simulation = options.simulation === true;
    if (sourceRunId) snapshot.backfill_of = sourceRunId;
    const result = await client.query<JobRunRow>(
      // 工作流版本随运行冻结：prompt_revision_id 指向该任务的工作流修订，重试沿用同一份
      `INSERT INTO job_run (job_id, target_date, trigger_kind, run_snapshot, prompt_revision_id, side_effect_policy)
       VALUES ($1, $2, 'manual', $3::jsonb, $4::bigint, $5)
       RETURNING id::text, job_id::text, prompt_revision_id::text,
                 session_id::text, account_id::text, strategy_change_seq::text, strategy_snapshot_hash,
                 target_date::text, trigger_kind,
                 scheduled_for, status, attempt_count, next_retry_at, log, artifacts, data_gaps,
                 result_md, started_at, finished_at, created_at`,
      [def.id, targetDate, JSON.stringify(snapshot), snapshot.workflow?.revision_id ?? null,
        def.job_type === "analysis" && supportsHistory ? "none" : "full"],
    );
    const created = result.rows[0]!;
    const dispatch = await assignDispatchNumber(client, { runId: created.id, jobType: def.job_type });
    return { ...created, dispatch_scope: dispatch.scope, dispatch_no: dispatch.no, backfill_of: sourceRunId ?? null, reused: false };
  });
}

/** 计划行要落的协议字段：由入口按域开关算好，仓库层只负责照抄，不自己判断开关。 */
export interface ScheduledProtocol {
  pipelineProtocol: string;
  sessionPhase: string;
  formal: boolean;
  sideEffectPolicy: "none" | "full";
  scopeKey: string;
}

/** cron/missed 共用唯一 scheduled_for；并发 tick 只会有一个插入成功。 */
export async function insertScheduledJobRun(
  db: TransactionDb,
  jobId: string,
  scheduledFor: Date,
  status: "queued" | "missed",
  protocol?: ScheduledProtocol,
): Promise<JobRunRow | null> {
  return inServiceTransaction(db, async (client) => {
    const definition = await client.query<{ name: string; job_type: JobType; trading_day_only: boolean }>(
      "SELECT name, job_type, trading_day_only FROM job_definition WHERE id = $1",
      [jobId],
    );
    const def = definition.rows[0];
    if (!def) throw apiErrors.notFound(`作业不存在：${jobId}`);
    const targetDate = shanghaiDate(scheduledFor);
    if (def.trading_day_only && !(await isScheduledTradingDay(client, targetDate))) return null;
    const scopeKey = protocol?.scopeKey ?? "global";
    let effectiveStatus: "queued" | "planned" | "missed" = status;
    if (status === "queued") {
      await lockAnalysisScope(client, jobId, scopeKey);
      if (protocol || await hasActiveRunAtScope(client, { jobId, scopeKey })) effectiveStatus = "planned";
    }
    const snapshot = await buildRunSnapshot(client as unknown as Db, {
      code: (await client.query<{ code: string }>("SELECT code FROM job_definition WHERE id = $1", [jobId])).rows[0]!.code,
      targetDate,
      now: scheduledFor,
    });
    // 新协议计划与手工受理用同一套列：协议只在插入时定，之后 worker 只按行上协议分流。
    const protocolColumns = protocol
      ? `, analysis_at, session_phase, scope_key, side_effect_policy, pipeline_protocol, formal`
      : "";
    const protocolValues = protocol
      ? `, $6::timestamptz, $7, $8, $9, $10, $11`
      : "";
    const result = await client.query<JobRunRow>(
      `INSERT INTO job_run
         (job_id, target_date, trigger_kind, scheduled_for, status, finished_at, log, run_snapshot${protocolColumns})
       VALUES ($1, $2, 'cron', $3, $4,
               CASE WHEN $4 = 'missed' THEN now() ELSE NULL END,
               CASE WHEN $4 = 'missed' THEN '服务停机期间错过计划时刻；未自动补跑。' ELSE '' END,
               $5::jsonb${protocolValues})
       ON CONFLICT (job_id, COALESCE(account_id, 0), scheduled_for) WHERE scheduled_for IS NOT NULL DO NOTHING
       RETURNING id::text, job_id::text, prompt_revision_id::text,
                 session_id::text, account_id::text, strategy_change_seq::text, strategy_snapshot_hash,
                 target_date::text, trigger_kind,
                 scheduled_for, status, attempt_count, next_retry_at, log, artifacts, data_gaps,
                 result_md, started_at, finished_at, created_at`,
      protocol
        ? [jobId, targetDate, scheduledFor.toISOString(), effectiveStatus, JSON.stringify(snapshot),
          scheduledFor.toISOString(), protocol.sessionPhase, protocol.scopeKey,
          protocol.sideEffectPolicy, protocol.pipelineProtocol, protocol.formal]
        : [jobId, targetDate, scheduledFor.toISOString(), effectiveStatus, JSON.stringify(snapshot)],
    );
    const created = result.rows[0] ?? null;
    // 定时入队也分配域内编号：漏号（missed）同样占号，保证展示号连续可对账
    if (created) {
      const jobType = (await client.query<{ job_type: string }>(
        "SELECT job_type FROM job_definition WHERE id = $1", [jobId])).rows[0]?.job_type ?? "analysis";
      await assignDispatchNumber(client, { runId: created.id, jobType });
    }
    return created;
  });
}

export async function latestScheduledFor(db: Db, jobId: string): Promise<Date | null> {
  const result = await db.query<{ scheduled_for: string | null }>(
    "SELECT MAX(scheduled_for) AS scheduled_for FROM job_run WHERE job_id = $1 AND scheduled_for IS NOT NULL",
    [jobId],
  );
  return result.rows[0]?.scheduled_for ? new Date(result.rows[0].scheduled_for) : null;
}

/** 任务清单一条：目录规格 + 已登记的 job_definition（未登记时 definition 为空）。 */
export interface ScheduledTaskView {
  code: string;
  name: string;
  group: "data" | "agent" | "ops";
  category: "data" | "market" | "sector" | "ops";
  job_type: string;
  cron: string;
  schedule_text: string | null;
  trading_day_only: boolean;
  deadline: string | null;
  expected_by: string | null;
  enabled: boolean;
  registered: boolean;
  executor: "ready" | "pending";
  historical_run: boolean;
  run_capability: string;
  /** 执行器真实状态：未接入 / 已接入 / 已接入但还没有一次成功（待验证）。 */
  executor_state: "not_wired" | "wired" | "wired_unverified";
  /** 运行前需要的写入或备份能力；空表示不需要额外授权。 */
  requires: string[];
  legacy_code: string | null;
  legacy_enabled: boolean;
  depends_on: Array<{
    code: string;
    mode: TaskDependency["mode"];
    ready: boolean;
    blocking: boolean;
    reason: string;
  }>;
  /** 阻断型依赖是否全部就绪；可选产物缺失不算阻断。 */
  dependencies_ready: boolean;
  /** 非阻断缺口，仅作明示。 */
  dependency_gaps: string[];
  congestion_note: string | null;
  purpose: string;
  next_run: string | null;
  /** 预计执行时间：依赖没就绪时只是预计，不代表一定会跑。 */
  upcoming: string[];
  plan_is_estimate: boolean;
  latest_run: Partial<JobRunRow> | null;
  updated_at: string | null;
}

/** 未来计划要按业务日历算：声明仅开市日的任务跳过休市日，最多看 30 天。 */
async function upcomingTradingRuns(
  db: Db,
  cron: string,
  tradingDayOnly: boolean,
  count: number,
): Promise<string[]> {
  if (!tradingDayOnly) return upcomingCronRuns(cron, count);
  const opened = await db.query<{ d: string }>("SELECT trade_date::text AS d FROM market_trading_day WHERE is_open");
  const openDays = new Set(opened.rows.map((row) => row.d));
  const from = new Date();
  const through = new Date(from.getTime() + 30 * 86_400_000);
  const result: string[] = [];
  for (const item of cronOccurrences(cron, from, through, 400)) {
    const day = item.toLocaleDateString("en-CA", { timeZone: SCHEDULER_TIMEZONE });
    if (!openDays.has(day)) continue;
    result.push(item.toISOString());
    if (result.length >= count) break;
  }
  return result;
}

interface UpstreamState {
  enabled: boolean;
  last_success_date: string | null;
  success_on_target: boolean;
  previous_success_date: string | null;
}

/** 任务清单：只返回目录里登记为日常调度的任务，旧系统定义走 listLegacyJobDefinitions。 */
export async function listScheduledTasks(db: Db): Promise<ScheduledTaskView[]> {
  const definitions = await listJobDefinitions(db);
  const byCode = new Map(definitions.map((row) => [row.code, row]));
  const targetDate = shanghaiDate(new Date());

  const upstreamCodes = [...new Set(SCHEDULED_TASKS.flatMap((task) => task.depends_on
    .filter((dep) => dep.mode === "same_day" || dep.mode === "latest").map((dep) => dep.code)))];
  const upstream = new Map<string, UpstreamState>();
  for (const code of upstreamCodes) {
    const definition = byCode.get(code);
    // 成功记录按目标日聚一次，同时给出「目标日成功」「严格更早的最近成功」两种口径
    const runs = await db.query<{ d: string }>(
      `SELECT DISTINCT to_char(r.target_date, 'YYYY-MM-DD') AS d
         FROM job_run r JOIN job_definition jd ON jd.id = r.job_id
        WHERE jd.code = $1 AND r.status = 'success'
          AND coalesce(r.run_snapshot->>'shadow_product', 'false') <> 'true'
        ORDER BY d DESC LIMIT 60`,
      [code],
    );
    const successDates = runs.rows.map((row) => row.d);
    upstream.set(code, {
      enabled: definition?.enabled ?? false,
      last_success_date: successDates[0] ?? null,
      success_on_target: successDates.includes(targetDate),
      previous_success_date: successDates.find((date) => date < targetDate) ?? null,
    });
  }

  // 板块成分的可用性按库里真实覆盖判定，不按"有没有成功运行记录"：
  // 没有同步记录不代表没成分，页面另用 latest_run 展示最近同步状态。
  const boardCoverage = (await db.query<{ boards: string; members: string }>(
    `SELECT (SELECT count(DISTINCT board_instrument_id) FROM market_board_membership WHERE effective_to IS NULL)::text AS boards,
            (SELECT count(*) FROM market_board_membership WHERE effective_to IS NULL)::text AS members`,
  )).rows[0];
  const boardCoverageReady = Number(boardCoverage?.boards ?? 0) > 0;
  const [{ computeMarketFactsReadiness }, { hasStoredDailyBars }, { latestEnvelope, prevOpenDay }] = await Promise.all([
    import("../modules/workbench/tasks.js"), import("../modules/workbench/readiness.js"),
    import("../modules/workbench/market-expectation-service.js"),
  ]);
  const [marketFacts, sectorFacts, hasDaily, priorDay, preopen] = await Promise.all([
    computeMarketFactsReadiness(db, "market_postclose_review", targetDate),
    computeMarketFactsReadiness(db, "workbench_sector_analysis", targetDate),
    hasStoredDailyBars(db, targetDate),
    prevOpenDay(db as import("pg").Pool, targetDate),
    latestEnvelope(db as import("pg").Pool, "preopen", targetDate, { forDate: targetDate, formalOnly: true }),
  ]);
  const postclose = priorDay
    ? await latestEnvelope(db as import("pg").Pool, "postclose", priorDay, { forDate: targetDate, formalOnly: true })
    : null;

  const views: ScheduledTaskView[] = [];
  for (const spec of SCHEDULED_TASKS) {
    const row = byCode.get(spec.code);
    const cron = row?.cron ?? spec.cron;
    const tradingDayOnly = row?.trading_day_only ?? spec.trading_day_only;
    const enabled = row?.enabled ?? false;

    const deps = spec.depends_on.map((dep) => {
      const blocking = dep.blocking !== false;
      if (dep.mode === "market_facts") {
        const facts = spec.code === "workbench_sector_analysis" ? sectorFacts : marketFacts;
        const indicators = spec.code === "workbench_indicators_refresh";
        const ready = indicators ? hasDaily : facts.ready;
        const reason = ready ? `库内 ${targetDate} 行情已达本任务要求`
          : indicators ? `库内缺 ${targetDate} 日线` : facts.gaps.join("；");
        return { code: dep.code, mode: dep.mode, ready, blocking, reason };
      }
      if (dep.mode === "previous_official" || dep.mode === "same_target_optional") {
        const version = dep.mode === "previous_official" ? postclose : preopen;
        const reason = version ? `正式预期 #${version.run_id} 可用`
          : dep.mode === "previous_official" ? `缺面向 ${targetDate} 的上一开市日正式盘后预期`
            : `缺 ${targetDate} 正式盘前调整版本`;
        return { code: dep.code, mode: dep.mode, ready: Boolean(version), blocking, reason };
      }
      const state = upstream.get(dep.code) ?? {
        enabled: false, last_success_date: null, success_on_target: false, previous_success_date: null,
      };
      const evaluation = dep.code === "data_board_membership" && boardCoverageReady
        ? {
          ready: true, blocking: dep.blocking !== false,
          reason: `库内现有 ${Number(boardCoverage!.boards)} 个板块、${Number(boardCoverage!.members)} 条在效成分（按覆盖判定；最近同步状态见运行记录）`,
        }
        : evaluateDependency(dep, state, targetDate);
      return { code: dep.code, mode: dep.mode, ...evaluation };
    });
    const blockingDeps = deps.filter((dep) => dep.blocking);
    // 状态只按真实信号：目录标记 + 最近运行是否有过成功，不把"已注册"当成可运行
    const latest = row?.latest_run ?? null;
    const executorState: ScheduledTaskView["executor_state"] = spec.executor === "pending"
      ? "not_wired"
      : latest && latest.status !== "success" ? "wired_unverified" : "wired";
    const requires: string[] = spec.requires ?? [];

    views.push({
      code: spec.code,
      name: spec.name,
      group: spec.group,
      category: spec.category,
      job_type: row?.job_type ?? spec.job_type,
      cron,
      schedule_text: describeCron(cron, tradingDayOnly).text,
      trading_day_only: tradingDayOnly,
      deadline: spec.deadline ?? null,
      expected_by: spec.expected_by ?? null,
      enabled,
      registered: Boolean(row),
      executor: spec.executor,
      historical_run: spec.historical_run === true,
      run_capability: runCapability(spec.job_type, spec.requires),
      executor_state: executorState,
      requires,
      legacy_code: spec.legacy_code,
      legacy_enabled: spec.legacy_enabled,
      depends_on: deps,
      dependencies_ready: blockingDeps.every((dep) => dep.ready),
      dependency_gaps: deps.filter((dep) => !dep.ready && !dep.blocking).map((dep) => `${dep.code}：${dep.reason}`),
      congestion_note: spec.congestion_note ?? null,
      purpose: spec.purpose,
      next_run: row?.next_run ?? null,
      upcoming: enabled ? await upcomingTradingRuns(db, cron, tradingDayOnly, 3) : [],
      plan_is_estimate: enabled && blockingDeps.some((dep) => !dep.ready),
      latest_run: row?.latest_run ?? null,
      updated_at: row?.updated_at ?? null,
    });
  }
  return views;
}

/**
 * 旧系统任务定义：只作历史归档查看，新调度不领取。
 * 手动产物（关注档案、研究笔记、自选报告）不是任务，不进归档；退役清单里的 code 清理后自然消失。
 */
export async function listLegacyJobDefinitions(db: Db): Promise<JobDefinitionWithLatest[]> {
  const definitions = await listJobDefinitions(db);
  const manual = new Set<string>(MANUAL_TASK_CODES);
  return definitions.filter((row) => !SCHEDULED_TASK_CODES.has(row.code)
    && !manual.has(row.code)
    && (row.config as Record<string, unknown> | null)?.retired !== true);
}

/**
 * 取消一条排队中的工作台运行：只允许取消 queued 的运行，
 * 已进入执行的运行必须等它自己收敛，避免半途改状态留下半份产物。
 */
export async function cancelQueuedRun(
  db: Db,
  input: { runId: string; reason: string },
): Promise<{ runId: string; cancelled: boolean; status: string }> {
  const result = await db.query<{ status: string }>(
    `UPDATE job_run SET status = 'cancelled', finished_at = now(),
       log = COALESCE(log, '') || $2
     WHERE id = $1::bigint AND status = 'queued'
     RETURNING status`,
    [input.runId, `\n[取消] ${input.reason}`],
  );
  const row = result.rows[0];
  if (row) return { runId: input.runId, cancelled: true, status: row.status };
  const current = await db.query<{ status: string }>(
    "SELECT status FROM job_run WHERE id = $1::bigint", [input.runId]);
  return { runId: input.runId, cancelled: false, status: current.rows[0]?.status ?? "missing" };
}
