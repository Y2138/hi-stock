// P2.2 可行性原型：关注档案（对象 = 行业或个股）用 job_run.artifacts 追加版本承载。
// 不新建表、不迁移；不改旧策略表的枚举与字段。
// 每个对象一条版本链：revision 单调递增，当前状态 = 最新版本；暂停/恢复、证据绑定都会追加新版本。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { PLAN_NAMESPACE, WORKBENCH_TASK_CODES, ensureWorkbenchTasks } from "./registry.js";
// 历史关注来源里的方向产物 schema 只作只读兼容，方向预案本身已退役。
const DIRECTION_SCHEMA = "workbench.direction.v1";

export const ATTENTION_SCHEMA = "workbench.attention.v1";
export const ATTENTION_OUTPUT_TYPE = "attention_subject";

export type AttentionObjectType = "stock" | "industry";
export type AttentionStatus = "active" | "paused";

export interface AttentionSource {
  kind: "direction" | "manual";
  run_id?: string;
  version_id?: string;
}

export interface AttentionEnvelope {
  schema: typeof ATTENTION_SCHEMA;
  namespace: string;
  output_type: string;
  object_key: string;
  object_type: AttentionObjectType;
  code: string;
  status: AttentionStatus;
  revision: number;
  note: string | null;
  source: AttentionSource;
  changed_at: string;
  /** job_run.target_date 记录变更日（北京时间），不是行情交易日。 */
  changed_date: string;
  target_date_note: string;
  version_id: string;
  supersedes: { run_id: string; version_id: string } | null;
}

export interface AttentionVersionRef {
  run_id: string;
  version_id: string;
  revision: number;
  status: AttentionStatus;
  changed_at: string;
  /** 幂等命中时为 true：没有新增版本。 */
  idempotent?: boolean;
}

/** 旧版本信封没有 changed_date 时，用变更时间换算北京时间日期。 */
function beijingDate(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(date);
}

function objectKey(type: AttentionObjectType, code: string): string {
  return `${type}:${code.toUpperCase()}`;
}

async function attentionJobId(client: pg.Pool | pg.PoolClient): Promise<string> {
  const { rows } = await client.query<{ id: string; job_type: string }>(
    "SELECT id::text, job_type FROM job_definition WHERE code = $1",
    [WORKBENCH_TASK_CODES.attention],
  );
  const row = rows[0];
  if (!row) throw new ApiError(409, "TASK_NOT_REGISTERED", "关注任务未注册，请先通过写入口初始化");
  if (row.job_type !== "analysis") throw new ApiError(409, "TASK_CODE_CONFLICT", "关注任务 code 被其它类型占用");
  return row.id;
}

async function latestVersion(
  client: pg.Pool | pg.PoolClient,
  jobId: string,
  key: string,
): Promise<{ run_id: string; envelope: AttentionEnvelope } | null> {
  const { rows } = await client.query<{ run_id: string; artifacts: AttentionEnvelope[] }>(
    `SELECT r.id::text AS run_id, r.artifacts
       FROM job_run r
      WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2 AND r.artifacts->0->>'object_key' = $3
      ORDER BY r.id DESC LIMIT 1`,
    [jobId, ATTENTION_SCHEMA, key],
  );
  const row = rows[0];
  if (!row?.artifacts?.[0]) return null;
  return { run_id: row.run_id, envelope: row.artifacts[0] };
}

async function assertDirectionEvidence(
  client: pg.Pool | pg.PoolClient,
  source: AttentionSource,
): Promise<void> {
  if (source.kind === "manual") return;
  if (!source.run_id || !source.version_id) {
    throw new ApiError(400, "EVIDENCE_REQUIRED", "从方向加入时必须绑定方向的 run_id 与 version_id");
  }
  const { rows } = await client.query<{ id: string }>(
    `SELECT r.id::text
       FROM job_run r
      WHERE r.id = $1::bigint AND r.artifacts->0->>'schema' = $2 AND r.artifacts->0->>'version_id' = $3`,
    [source.run_id, DIRECTION_SCHEMA, source.version_id],
  );
  if (!rows[0]) throw new ApiError(400, "EVIDENCE_NOT_FOUND", "绑定的方向版本不存在，拒绝写入关注档案");
}

async function appendVersion(
  client: pg.PoolClient,
  jobId: string,
  next: Omit<
    AttentionEnvelope,
    "version_id" | "supersedes" | "schema" | "namespace" | "output_type" | "changed_at" | "changed_date" | "target_date_note"
  >,
  supersedes: { run_id: string; version_id: string } | null,
  now: Date,
): Promise<{ run_id: string; envelope: AttentionEnvelope }> {
  const envelope: AttentionEnvelope = {
    schema: ATTENTION_SCHEMA,
    namespace: PLAN_NAMESPACE,
    output_type: ATTENTION_OUTPUT_TYPE,
    ...next,
    changed_at: now.toISOString(),
    changed_date: new Intl.DateTimeFormat("en-CA", {
      timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    }).format(now),
    target_date_note: "target_date 为变更日，不是行情交易日",
    version_id: crypto.randomUUID(),
    supersedes,
  };
  // job_run.target_date 非空：用变更日的北京时间占位（档案生效日），不参与版本唯一键。
  const inserted = await client.query<{ id: string }>(
    `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count,
                          artifacts, data_gaps, log, started_at, finished_at, created_at)
     VALUES ($1, $2::date, 'manual', 'success', 0, $3::jsonb, '[]'::jsonb, $4, $5, $5, $5)
     RETURNING id::text`,
    [jobId, envelope.changed_date, JSON.stringify([envelope]), `关注档案：${envelope.object_key} rev ${envelope.revision}`, now],
  );
  return { run_id: inserted.rows[0]!.id, envelope };
}

export async function addAttention(
  db: pg.Pool,
  input: { object_type: AttentionObjectType; code: string; note?: string | null; source: AttentionSource },
  now = new Date(),
): Promise<AttentionVersionRef> {
  await assertWorkbenchWriteAllowed(db, "plan");
  await ensureWorkbenchTasks(db);
  const key = objectKey(input.object_type, input.code);
  return inServiceTransaction(db, async (client) => {
    const jobId = await attentionJobId(client);
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6174746e, key]);
    await assertDirectionEvidence(client, input.source);
    const latest = await latestVersion(client, jobId, key);
    if (latest) {
      // 同键幂等：已存在就返回当前版本，不新增行、不改变状态。
      if (latest.envelope.status === "active") {
        return {
          run_id: latest.run_id,
          version_id: latest.envelope.version_id,
          revision: latest.envelope.revision,
          status: "active" as const,
          changed_at: latest.envelope.changed_at,
          idempotent: true,
        };
      }
      throw new ApiError(409, "ALREADY_PAUSED", `${key} 已暂停（rev ${latest.envelope.revision}），请用恢复`);
    }
    const saved = await appendVersion(client, jobId, {
      object_key: key,
      object_type: input.object_type,
      code: input.code.toUpperCase(),
      status: "active",
      revision: 1,
      note: input.note ?? null,
      source: input.source,
    }, null, now);
    return {
      run_id: saved.run_id,
      version_id: saved.envelope.version_id,
      revision: 1,
      status: "active" as const,
      changed_at: saved.envelope.changed_at,
    };
  });
}

async function changeStatus(
  db: pg.Pool,
  input: { object_type: AttentionObjectType; code: string; expected_revision: number; status: AttentionStatus; note?: string | null },
  now: Date,
): Promise<AttentionVersionRef> {
  await assertWorkbenchWriteAllowed(db, "plan");
  await ensureWorkbenchTasks(db);
  const key = objectKey(input.object_type, input.code);
  return inServiceTransaction(db, async (client) => {
    const jobId = await attentionJobId(client);
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6174746e, key]);
    const latest = await latestVersion(client, jobId, key);
    if (!latest) throw new ApiError(404, "NOT_FOUND", `${key} 不在关注档案`);
    if (latest.envelope.revision !== input.expected_revision) {
      throw new ApiError(409, "REVISION_CONFLICT", `当前是 rev ${latest.envelope.revision}，与提交的 ${input.expected_revision} 不一致`);
    }
    if (latest.envelope.status === input.status) {
      throw new ApiError(409, "NO_CHANGE", `${key} 已经是 ${input.status}`);
    }
    const saved = await appendVersion(client, jobId, {
      object_key: key,
      object_type: input.object_type,
      code: latest.envelope.code,
      status: input.status,
      revision: latest.envelope.revision + 1,
      note: input.note ?? latest.envelope.note,
      source: latest.envelope.source,
    }, { run_id: latest.run_id, version_id: latest.envelope.version_id }, now);
    return {
      run_id: saved.run_id,
      version_id: saved.envelope.version_id,
      revision: saved.envelope.revision,
      status: input.status,
      changed_at: saved.envelope.changed_at,
    };
  });
}

export async function pauseAttention(
  db: pg.Pool,
  input: { object_type: AttentionObjectType; code: string; expected_revision: number; note?: string | null },
  now = new Date(),
): Promise<AttentionVersionRef> {
  return changeStatus(db, { ...input, status: "paused" }, now);
}

export async function resumeAttention(
  db: pg.Pool,
  input: { object_type: AttentionObjectType; code: string; expected_revision: number; note?: string | null },
  now = new Date(),
): Promise<AttentionVersionRef> {
  return changeStatus(db, { ...input, status: "active" }, now);
}

export interface AttentionSubject {
  object_key: string;
  object_type: AttentionObjectType;
  code: string;
  status: AttentionStatus;
  revision: number;
  note: string | null;
  source: AttentionSource;
  changed_at: string;
  changed_date: string;
  run_id: string;
  version_id: string;
}

export interface AttentionPage {
  items: AttentionSubject[];
  total: number;
  limit: number;
  offset: number;
}

export async function listAttention(
  db: pg.Pool,
  options: { limit?: number; offset?: number; q?: string } = {},
): Promise<AttentionPage> {
  const jobId = await attentionJobId(db);
  const limit = Math.min(Math.max(options.limit ?? 20, 1), 100);
  const offset = Math.max(options.offset ?? 0, 0);
  const keyword = (options.q ?? "").trim().toUpperCase();
  const params: unknown[] = [jobId, ATTENTION_SCHEMA];
  let filter = "";
  if (keyword) {
    params.push(`%${keyword}%`);
    filter = ` AND (upper(r.artifacts->0->>'code') LIKE $3 OR upper(r.artifacts->0->>'object_key') LIKE $3)`;
  }
  const total = await db.query<{ n: string }>(
    `SELECT count(DISTINCT r.artifacts->0->>'object_key')::text AS n
       FROM job_run r
      WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2${filter}`,
    params,
  );
  const { rows } = await db.query<{ run_id: string; artifacts: AttentionEnvelope[] }>(
    `SELECT DISTINCT ON (r.artifacts->0->>'object_key') r.id::text AS run_id, r.artifacts
       FROM job_run r
      WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2${filter}
      ORDER BY r.artifacts->0->>'object_key', r.id DESC
      LIMIT $${params.length + 1} OFFSET $${params.length + 2}`,
    [...params, limit, offset],
  );
  const items = rows.map((row) => {
    const envelope = row.artifacts[0]!;
    return {
      object_key: envelope.object_key,
      object_type: envelope.object_type,
      code: envelope.code,
      status: envelope.status,
      revision: envelope.revision,
      note: envelope.note,
      source: envelope.source,
      changed_at: envelope.changed_at,
      changed_date: envelope.changed_date ?? beijingDate(envelope.changed_at),
      run_id: row.run_id,
      version_id: envelope.version_id,
    };
  });
  return { items, total: Number(total.rows[0]?.n ?? 0), limit, offset };
}

export async function getAttention(
  db: pg.Pool,
  object: { object_type: AttentionObjectType; code: string },
): Promise<AttentionSubject | null> {
  const jobId = await attentionJobId(db);
  const key = objectKey(object.object_type, object.code);
  const latest = await latestVersion(db, jobId, key);
  if (!latest) return null;
  const envelope = latest.envelope;
  return {
    object_key: envelope.object_key,
    object_type: envelope.object_type,
    code: envelope.code,
    status: envelope.status,
    revision: envelope.revision,
    note: envelope.note,
    source: envelope.source,
    changed_at: envelope.changed_at,
    changed_date: envelope.changed_date ?? beijingDate(envelope.changed_at),
    run_id: latest.run_id,
    version_id: envelope.version_id,
  };
}

export async function attentionHistory(db: pg.Pool, object: { object_type: AttentionObjectType; code: string }): Promise<AttentionVersionRef[]> {
  const jobId = await attentionJobId(db);
  const key = objectKey(object.object_type, object.code);
  const { rows } = await db.query<{ run_id: string; artifacts: AttentionEnvelope[] }>(
    `SELECT r.id::text AS run_id, r.artifacts
       FROM job_run r
      WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2 AND r.artifacts->0->>'object_key' = $3
      ORDER BY r.id`,
    [jobId, ATTENTION_SCHEMA, key],
  );
  return rows.map((row) => {
    const envelope = row.artifacts[0]!;
    return {
      run_id: row.run_id,
      version_id: envelope.version_id,
      revision: envelope.revision,
      status: envelope.status,
      changed_at: envelope.changed_at,
    };
  });
}
