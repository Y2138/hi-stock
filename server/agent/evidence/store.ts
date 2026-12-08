// 统一 Agent 内核的证据写读契约（2.0 §五：按需冻结、先落库后返回）。
// 只做证据本身：规范化请求、指纹、运行级锚点/截止绑定、只追加写入与按精确键回放；
// 不创建运行、不调模型、不发布、不重新采集。
//
// 时点口径（评审 §八 1 修正）：运行锚点（anchor_at）与可信可得截止（cutoff_at）分开；
// 当前报价必须与锚点同截面，历史日线可早于锚点，但数据版本必须在截止前可得。
import crypto from "node:crypto";
import type pg from "pg";

export type EvidenceDataKind = "quote" | "historical_bar";

export interface ToolEvidenceInput {
  runId: string;
  branchId: string;
  toolName: string;
  toolVersion: string;
  algoVersion: string;
  /** 本次截面：同一运行里判"同一份数据"的口径（如 trade_date + scope）。 */
  scopeKey: string;
  /** 数据源自身的业务时点（行情时点/消息发布时间），不是抓取时刻。 */
  asOf: Date;
  /** 本次运行的行情锚点（市场时点）；首次写入时绑定到运行行。 */
  anchorAt: Date;
  /** 可信信息可得截止；首次写入时绑定到运行行，同运行不得变更。 */
  cutoffAt: Date;
  /** 本条数据版本变为可得的时刻；不得晚于 cutoffAt。 */
  availableAt: Date;
  dataKind: EvidenceDataKind;
  source: string;
  dataVersion?: string;
  /** 交给模型的必要数据与缺项；调用方负责只放实际用到的部分。 */
  payload: unknown;
  gaps?: unknown[];
  /** 领取代次：必须等于运行当前代次，否则按迟到拒绝。 */
  attempt: number;
}

export interface ToolEvidenceRow {
  metric_id: string;
  run_id: string;
  branch_id: string;
  tool_name: string;
  tool_version: string;
  algo_version: string;
  request_hash: string;
  scope_key: string;
  as_of: string;
  available_at: string;
  data_kind: EvidenceDataKind;
  source: string;
  data_version: string;
  attempt: number;
  replayed: boolean;
  /** 重放时返回首次落库的原始载荷与缺项，不重新采集、不覆盖。 */
  payload: unknown;
  gaps: unknown[];
}

export interface RunEvidenceBinding {
  run_id: string;
  scope_key: string;
  anchor_at: string;
  cutoff_at: string;
  source: string;
  data_version: string;
  attempt: number;
}

type Queryable = Pick<pg.Pool, "query">;

/** 稳定 JSON：对象键排序、去 undefined、数组保序；同一语义请求得到同一字符串。 */
export function normalizeEvidenceRequest(value: unknown): string {
  const walk = (input: unknown): unknown => {
    if (input === undefined) return null;
    if (Array.isArray(input)) return input.map(walk);
    if (input instanceof Date) return input.toISOString();
    if (input && typeof input === "object") {
      const out: Record<string, unknown> = {};
      for (const key of Object.keys(input as Record<string, unknown>).sort()) {
        const item = (input as Record<string, unknown>)[key];
        if (item === undefined) continue;
        out[key] = walk(item);
      }
      return out;
    }
    if (typeof input === "number" && !Number.isFinite(input)) return null;
    return input;
  };
  return JSON.stringify(walk(value));
}

/** 唯一键里的请求指纹：只覆盖规范化请求，不含时点与载荷。 */
export function evidenceRequestHash(request: unknown): string {
  return crypto.createHash("sha256").update(normalizeEvidenceRequest(request), "utf8").digest("hex");
}

const EVIDENCE_COLUMNS = `id::text AS metric_id, run_id::text, branch_id, tool_name, tool_version, algo_version,
  request_hash, scope_key, as_of::text, available_at::text, data_kind, source, data_version, attempt,
  payload_json AS payload, gaps_json AS gaps`;

const INSERT_EVIDENCE = `INSERT INTO agent_tool_evidence
   (run_id, branch_id, tool_name, tool_version, algo_version, request_hash, request_json,
    scope_key, as_of, available_at, data_kind, source, data_version, payload_json, gaps_json, attempt)
 VALUES ($1::bigint, $2, $3, $4, $5, $6, $7::jsonb, $8, $9::timestamptz, $10::timestamptz, $11, $12, $13,
    $14::jsonb, $15::jsonb, $16::int)
 ON CONFLICT (run_id, branch_id, tool_name, tool_version, algo_version, request_hash, scope_key)
 DO NOTHING
 RETURNING ${EVIDENCE_COLUMNS}`;

const SELECT_EVIDENCE = `SELECT ${EVIDENCE_COLUMNS} FROM agent_tool_evidence`;

function insertParams(input: { request: unknown } & ToolEvidenceInput, requestHash: string): unknown[] {
  return [
    input.runId, input.branchId, input.toolName, input.toolVersion, input.algoVersion,
    requestHash, normalizeEvidenceRequest(input.request), input.scopeKey, input.asOf.toISOString(),
    input.availableAt.toISOString(), input.dataKind, input.source, input.dataVersion ?? "",
    JSON.stringify(input.payload ?? null), JSON.stringify(input.gaps ?? []), input.attempt,
  ];
}

function keyParams(input: ToolEvidenceInput, requestHash: string): unknown[] {
  return [input.runId, input.branchId, input.toolName, input.toolVersion, input.algoVersion, requestHash, input.scopeKey];
}

/** 按精确键回放：返回首次落库的载荷与缺项，调用方不得用它触发重新采集。 */
export async function readEvidenceByKey(
  db: Queryable,
  input: ToolEvidenceInput & { requestHash: string },
): Promise<ToolEvidenceRow | null> {
  const { rows } = await db.query<ToolEvidenceRow>(
    `${SELECT_EVIDENCE} WHERE run_id = $1::bigint AND branch_id = $2 AND tool_name = $3
       AND tool_version = $4 AND algo_version = $5 AND request_hash = $6 AND scope_key = $7`,
    keyParams(input, input.requestHash),
  );
  const row = rows[0];
  return row ? { ...row, replayed: true, gaps: row.gaps ?? [] } : null;
}

/** 读取运行级绑定（排障/续跑用）。旧协议运行这些列为 NULL。 */
export async function readRunEvidenceBinding(db: Queryable, runId: string): Promise<RunEvidenceBinding | null> {
  const { rows } = await db.query<RunEvidenceBinding>(
    `SELECT id::text AS run_id, evidence_scope_key AS scope_key,
            evidence_anchor_at::text AS anchor_at, evidence_cutoff_at::text AS cutoff_at,
            evidence_source AS source, evidence_data_version AS data_version,
            evidence_attempt AS attempt
       FROM job_run WHERE id = $1::bigint AND evidence_scope_key IS NOT NULL`, [runId]);
  return rows[0] ?? null;
}

interface LockedRun {
  status: string;
  attempt_count: number;
  scope_key: string | null;
  anchor_at: string | null;
  cutoff_at: string | null;
  source: string | null;
  data_version: string | null;
  attempt: number | null;
}

const BIND_RUN = `UPDATE job_run
   SET evidence_scope_key = $2, evidence_anchor_at = $3::timestamptz,
       evidence_cutoff_at = $4::timestamptz, evidence_source = $5,
       evidence_data_version = $6, evidence_attempt = $7::int
 WHERE id = $1::bigint AND evidence_scope_key IS NULL`;

function assertSameBinding(binding: RunEvidenceBinding, input: ToolEvidenceInput): void {
  if (binding.scope_key !== input.scopeKey) {
    throw Object.assign(
      new Error(`本次运行已绑定截面 ${binding.scope_key}，拒绝 ${input.scopeKey}`),
      { code: "CROSS_SECTION_MISMATCH" },
    );
  }
  if (new Date(binding.anchor_at).getTime() !== input.anchorAt.getTime()) {
    throw Object.assign(new Error("本次运行已绑定行情锚点，拒绝不同锚点"), { code: "CROSS_SECTION_MISMATCH" });
  }
  if (new Date(binding.cutoff_at).getTime() !== input.cutoffAt.getTime()) {
    throw Object.assign(new Error("本次运行已绑定可信截止，拒绝变更截止"), { code: "CROSS_SECTION_MISMATCH" });
  }
  assertWithinCutoff(input);
}

function assertWithinCutoff(input: ToolEvidenceInput): void {
  if (input.availableAt.getTime() > input.cutoffAt.getTime()) {
    throw Object.assign(
      new Error(`数据可得 ${input.availableAt.toISOString()} 晚于可信截止 ${input.cutoffAt.toISOString()}`),
      { code: "CROSS_SECTION_LATE" },
    );
  }
  if (input.dataKind === "quote" && input.asOf.getTime() !== input.anchorAt.getTime()) {
    throw Object.assign(new Error("当前报价与运行锚点不是同一截面"), { code: "CROSS_SECTION_MISMATCH" });
  }
  if (input.dataKind === "historical_bar" && input.asOf.getTime() > input.anchorAt.getTime()) {
    throw Object.assign(new Error("历史日线晚于运行锚点"), { code: "CROSS_SECTION_MISMATCH" });
  }
}

/**
 * 在调用方的事务里写证据：同一 client 先锁 job_run 核当前代次/状态，
 * 首次写入把运行锚点与可信截止绑定到运行行，随后按绑定校验本条证据。
 * 迟到、异截面或截止后发布的数据抛错且不写入任何行。
 * committing 之后不再接受新事实。
 */
export async function recordToolEvidenceInTx(
  client: Queryable,
  input: { request: unknown } & ToolEvidenceInput,
): Promise<ToolEvidenceRow> {
  const runRes = await client.query<LockedRun>(
    `SELECT status, attempt_count, evidence_scope_key AS scope_key,
            evidence_anchor_at::text AS anchor_at, evidence_cutoff_at::text AS cutoff_at,
            evidence_source AS source, evidence_data_version AS data_version,
            evidence_attempt AS attempt
       FROM job_run WHERE id = $1::bigint FOR UPDATE`, [input.runId]);
  const run = runRes.rows[0];
  if (!run) throw Object.assign(new Error(`运行 ${input.runId} 不存在`), { code: "RUN_NOT_FOUND" });
  if (run.attempt_count !== input.attempt) {
    throw Object.assign(
      new Error(`运行当前代次=${run.attempt_count}，拒绝写入 attempt=${input.attempt} 的证据`),
      { code: "STALE_ATTEMPT" },
    );
  }
  if (!["acquiring", "running"].includes(run.status)) {
    throw Object.assign(new Error(`运行状态 ${run.status} 不接受新证据`), { code: "RUN_NOT_ACTIVE" });
  }

  let binding: RunEvidenceBinding;
  if (run.scope_key === null) {
    assertWithinCutoff(input);
    const bound = await client.query(
      BIND_RUN,
      [input.runId, input.scopeKey, input.anchorAt.toISOString(), input.cutoffAt.toISOString(),
        input.source, input.dataVersion ?? "", input.attempt],
    );
    void bound;
    binding = {
      run_id: input.runId, scope_key: input.scopeKey, anchor_at: input.anchorAt.toISOString(),
      cutoff_at: input.cutoffAt.toISOString(), source: input.source,
      data_version: input.dataVersion ?? "", attempt: input.attempt,
    };
  } else {
    binding = {
      run_id: input.runId, scope_key: run.scope_key,
      anchor_at: run.anchor_at ?? "", cutoff_at: run.cutoff_at ?? "",
      source: run.source ?? "", data_version: run.data_version ?? "", attempt: run.attempt ?? input.attempt,
    };
    assertSameBinding(binding, input);
  }

  const requestHash = evidenceRequestHash(input.request);
  const inserted = await client.query<ToolEvidenceRow>(INSERT_EVIDENCE, insertParams(input, requestHash));
  const created = inserted.rows[0];
  if (created) return { ...created, replayed: false, gaps: created.gaps ?? [] };
  const existing = await readEvidenceByKey(client, { ...input, requestHash });
  if (!existing) throw new Error("证据写入失败：冲突后读不到原证据");
  return existing;
}

/** 开事务的便捷入口：调用方不需要自己管 BEGIN/COMMIT；失败即回滚，不落半条证据。 */
export async function recordToolEvidence(
  pool: Pick<pg.Pool, "connect">,
  input: { request: unknown } & ToolEvidenceInput,
): Promise<ToolEvidenceRow> {
  const client = await pool.connect();
  try {
    await client.query("BEGIN");
    const row = await recordToolEvidenceInTx(client as unknown as Queryable, input);
    await client.query("COMMIT");
    return row;
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
}

/** 证据失败对模型只暴露稳定、脱敏的错误码，不转发原始 message/SQL 细节。 */
export function stableEvidenceError(error: unknown): { code: string; message: string } {
  const known = error && typeof error === "object"
    ? (error as { code?: unknown }).code
    : undefined;
  const code = typeof known === "string" && /^[A-Z][A-Z0-9_]{2,48}$/u.test(known)
    ? known
    : "EVIDENCE_PERSIST_FAILED";
  const message = code === "EVIDENCE_PERSIST_FAILED"
    ? "证据落库失败，未返回事实"
    : `证据未写入（${code}），未返回事实`;
  return { code, message };
}

/** 按运行回读证据（排查/重试用）：只给后台，不做页面接口。 */
export async function readToolEvidence(
  db: Queryable,
  input: { runId: string; branchId?: string },
): Promise<Array<Record<string, unknown>>> {
  const { rows } = await db.query(
    `SELECT id::text AS metric_id, run_id::text, branch_id, tool_name, tool_version, algo_version,
            request_hash, request_json, scope_key, as_of::text, available_at::text, data_kind,
            source, data_version, payload_json AS payload, gaps_json AS gaps, attempt,
            created_at::text AS created_at
       FROM agent_tool_evidence
      WHERE run_id = $1::bigint AND ($2::text IS NULL OR branch_id = $2)
      ORDER BY id`,
    [input.runId, input.branchId ?? null],
  );
  return rows as Array<Record<string, unknown>>;
}
