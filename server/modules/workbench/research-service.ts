// P2.2 研究产物：周期 / 成长 / 待分类。独立 schema 与独立任务 code，绑定关注对象版本。
// 证据逐条核验：价格与商品走 market_bar，财报/估值走对应快照表；核不到就标待验证，不硬生成结论。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { PLAN_NAMESPACE, WORKBENCH_TASK_CODES, ensureWorkbenchTasks } from "./registry.js";
import { ATTENTION_SCHEMA } from "./attention-service.js";

export const RESEARCH_SCHEMA = "workbench.research.v1";
export const RESEARCH_OUTPUT_TYPE = "research_note";
export type ResearchType = "cyclical" | "growth" | "unclassified";
export type EvidenceKind = "price" | "commodity" | "financial" | "valuation" | "direction" | "factor";

/** 周期：固定下一开市日，两合约收盘与近月价差。 */
export interface ContractSpreadRule {
  kind: "contract_spread";
  pinned_date: string;
  anchor_contract: string;
  near_contract: string;
  anchor_trigger_above: number;
  premium_trigger_above: number;
  anchor_invalid_below: number;
  premium_invalid_below: number;
}

/** 成长：锚定报告之后同口径可核报告 + 去年同期。 */
export interface PeriodicReportRule {
  kind: "periodic_report";
  anchor_report_period: string;
  anchor_as_of: string;
  fields: Array<"revenue" | "net_profit" | "operating_cashflow">;
}

export type ResearchRuleSpec = ContractSpreadRule | PeriodicReportRule;

export interface ResearchEvidenceInput {
  kind: EvidenceKind;
  /** 可核引用：market_bar:CODE:DATE / fundamental_snapshot:ID / valuation_snapshot:CODE:DATE / direction:RUN:VERSION */
  ref: string;
  label: string;
}

export interface ResearchEvidence extends ResearchEvidenceInput {
  verified: boolean;
  verified_at: string | null;
  value: string | null;
  reason: string | null;
}

export interface ResearchEnvelope {
  schema: typeof RESEARCH_SCHEMA;
  namespace: string;
  output_type: string;
  object_key: string;
  object_type: "stock" | "industry";
  code: string;
  /** 样例的行情锚定日；验证窗口由它推算，不随数据晚到漂移。 */
  target_date: string;
  research_type: ResearchType;
  type_rationale: string;
  status: "verified" | "pending_evidence";
  gaps: string[];
  thesis: {
    summary: string;
    cycle_path: string[];
    demand: string;
    financial: string;
    valuation: string;
  };
  evidence: ResearchEvidence[];
  /** 验证窗口：周期用下一开市日行情，成长用下一可核定期报告，不用次日股价代替。 */
  verification: {
    basis: "next_open_day" | "next_report" | "unclassified";
    /** next_open_day 时固定为 T 的下一开市日；数据晚到只重核该日，不向后跳。 */
    pinned_date: string | null;
    window: string;
    trigger_rules: string[];
    invalidation_rules: string[];
    status: "pending" | "verified" | "invalidated";
    note: string;
    /** 结构化判据：只有带 rule_spec 的版本才可机器求值；旧版本一律不可验证。 */
    rule_spec?: ResearchRuleSpec | null;
  };
  /** 利润传导是否已验证；价格信号与传导分开标状态。 */
  transmission: { status: "pending" | "verified"; note: string };
  trigger: string[];
  invalidation: string[];
  risks: string[];
  attention: { run_id: string; version_id: string; revision: number };
  version_id: string;
  version_no: number;
  changed_at: string;
  changed_date: string;
  target_date_note: string;
  supersedes: { run_id: string; version_id: string } | null;
}

const DATE_RE = /^\d{4}-\d{2}-\d{2}$/u;

async function researchJobId(client: pg.Pool | pg.PoolClient): Promise<string> {
  const { rows } = await client.query<{ id: string; job_type: string }>(
    "SELECT id::text, job_type FROM job_definition WHERE code = $1",
    [WORKBENCH_TASK_CODES.research],
  );
  const row = rows[0];
  if (!row) throw new ApiError(409, "TASK_NOT_REGISTERED", "研究任务未注册，请先通过写入口初始化");
  if (row.job_type !== "analysis") throw new ApiError(409, "TASK_CODE_CONFLICT", "研究任务 code 被其它类型占用");
  return row.id;
}

/** 逐条核验证据；核不到的保留在列表里并标待验证。经验候选复用同一套可核引用规则。 */
export async function verifyEvidence(
  db: pg.Pool | pg.PoolClient,
  item: ResearchEvidenceInput,
  now: Date,
): Promise<ResearchEvidence> {
  const fail = (reason: string): ResearchEvidence => ({
    ...item, verified: false, verified_at: null, value: null, reason,
  });
  const parts = item.ref.split(":");
  if (item.kind === "price" || item.kind === "commodity") {
    if (parts.length !== 3 || !parts[1] || !DATE_RE.test(parts[2] ?? "")) {
      return fail("引用格式应为 market_bar:CODE:YYYY-MM-DD");
    }
    const [table, code, date] = parts;
    if (table !== "market_bar") return fail("价格类证据必须引用 market_bar");
    const { rows } = await db.query<{ close: number; adjustment: string | null }>(
      `SELECT b.close::float8 AS close, b.adjustment
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1
          AND b.freq = CASE WHEN i.kind = 'futures' THEN 'futures_day' ELSE 'day' END
          AND b.bar_date = $2::date`,
      [code, date],
    );
    const row = rows[0];
    if (!row || row.close <= 0) return fail(`${code} ${date} 没有有效日线`);
    return { ...item, verified: true, verified_at: now.toISOString(), value: `${row.close}（${row.adjustment ?? "价基未知"}）`, reason: null };
  }
  if (item.kind === "financial") {
    if (parts.length !== 2 || parts[0] !== "fundamental_snapshot") return fail("引用格式应为 fundamental_snapshot:ID");
    const { rows } = await db.query<{ n: string }>(
      "SELECT count(*)::text AS n FROM fundamental_snapshot WHERE id = $1::bigint",
      [parts[1]],
    );
    if (Number(rows[0]?.n ?? 0) === 0) return fail("本地没有该财报快照");
    return { ...item, verified: true, verified_at: now.toISOString(), value: `快照 ${parts[1]}`, reason: null };
  }
  if (item.kind === "factor") {
    if (parts.length !== 3 || parts[0] !== "factor") return fail("引用格式应为 factor:SERIES:DATE");
    const { rows } = await db.query<{ value: number }>(
      `SELECT value::float8 AS value FROM market_factor_observation
        WHERE series_id::text = $1 AND period_end = $2::date
        ORDER BY revision_no DESC, id DESC LIMIT 1`,
      [parts[1], parts[2]],
    );
    const row = rows[0];
    if (row === undefined) return fail(`本地没有因子 ${parts[1]} 在 ${parts[2]} 的观察值`);
    return { ...item, verified: true, verified_at: now.toISOString(), value: String(row.value), reason: null };
  }
  if (item.kind === "valuation") {
    if (parts.length !== 3 || parts[0] !== "valuation_snapshot") return fail("引用格式应为 valuation_snapshot:CODE:DATE");
    const { rows } = await db.query<{ n: string }>(
      `SELECT count(*)::text AS n FROM valuation_snapshot v JOIN market_instrument i ON i.id = v.instrument_id
        WHERE i.code = $1 AND v.as_of_date = $2::date`,
      [parts[1], parts[2]],
    );
    if (Number(rows[0]?.n ?? 0) === 0) return fail("本地没有该估值快照");
    return { ...item, verified: true, verified_at: now.toISOString(), value: `估值 ${parts[1]} ${parts[2]}`, reason: null };
  }
  // direction
  if (parts.length !== 3 || parts[0] !== "direction") return fail("引用格式应为 direction:RUN:VERSION");
  const { rows } = await db.query<{ id: string }>(
    `SELECT r.id::text FROM job_run r
      WHERE r.id = $1::bigint AND r.artifacts->0->>'schema' = 'workbench.direction.v1'
        AND r.artifacts->0->>'version_id' = $2`,
    [parts[1], parts[2]],
  );
  if (!rows[0]) return fail("方向版本不存在");
  return { ...item, verified: true, verified_at: now.toISOString(), value: `方向版本 ${(parts[2] ?? "").slice(0, 8)}`, reason: null };
}

async function assertAttentionBinding(
  client: pg.Pool | pg.PoolClient,
  input: { object_type: "stock" | "industry"; code: string; run_id: string; version_id: string },
): Promise<{ run_id: string; version_id: string; revision: number }> {
  const key = `${input.object_type}:${input.code.toUpperCase()}`;
  const { rows } = await client.query<{ revision: number }>(
    `SELECT (r.artifacts->0->>'revision')::int AS revision
       FROM job_run r
      WHERE r.id = $1::bigint AND r.artifacts->0->>'schema' = $2
        AND r.artifacts->0->>'version_id' = $3 AND r.artifacts->0->>'object_key' = $4
      ORDER BY r.id DESC LIMIT 1`,
    [input.run_id, ATTENTION_SCHEMA, input.version_id, key],
  );
  const revision = rows[0]?.revision;
  if (!revision) throw new ApiError(400, "ATTENTION_BINDING_REQUIRED", "研究产物必须绑定该对象的有效关注版本");
  return { run_id: input.run_id, version_id: input.version_id, revision };
}

export interface SaveResearchInput {
  object_type: "stock" | "industry";
  code: string;
  research_type: ResearchType;
  type_rationale: string;
  thesis: ResearchEnvelope["thesis"];
  evidence: ResearchEvidenceInput[];
  trigger: string[];
  invalidation: string[];
  risks: string[];
  attention: { run_id: string; version_id: string };
  target_date: string;
  verification?: {
    basis: "next_open_day" | "next_report" | "unclassified";
    rule_spec?: ResearchRuleSpec;
    window: string;
    trigger_rules: string[];
    invalidation_rules: string[];
    note?: string;
  };
  transmission?: { status: "pending" | "verified"; note: string };
}

export interface ResearchVersionRef {
  run_id: string;
  version_id: string;
  version_no: number;
  research_type: ResearchType;
  status: "verified" | "pending_evidence";
  changed_at: string;
  attention_revision: number;
}

export async function saveResearchNote(
  db: pg.Pool,
  input: SaveResearchInput,
  now = new Date(),
): Promise<ResearchVersionRef> {
  await assertWorkbenchWriteAllowed(db, "plan");
  await ensureWorkbenchTasks(db);
  if (!["cyclical", "growth", "unclassified"].includes(input.research_type)) {
    throw new ApiError(400, "BAD_REQUEST", "research_type 必须是 cyclical/growth/unclassified");
  }
  if (!input.evidence || input.evidence.length === 0) {
    throw new ApiError(400, "EVIDENCE_REQUIRED", "研究产物至少需要一条证据引用");
  }
  const key = `${input.object_type}:${input.code.toUpperCase()}`;
  if (!DATE_RE.test(input.target_date)) throw new ApiError(400, "BAD_REQUEST", "target_date 必须是 YYYY-MM-DD");
  return inServiceTransaction(db, async (client) => {
    const jobId = await researchJobId(client);
    // next_open_day 的窗口固定为 T 的下一开市日：数据晚到只重核该日，不向后漂移。
    let pinnedDate: string | null = null;
    if ((input.verification?.basis ?? "unclassified") === "next_open_day") {
      const next = await client.query<{ date: string | null }>(
        "SELECT min(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date > $1::date",
        [input.target_date],
      );
      pinnedDate = next.rows[0]?.date ?? null;
      if (!pinnedDate) throw new ApiError(409, "NO_NEXT_OPEN", `找不到 ${input.target_date} 的下一开市日`);
      // 固定日只允许服务端按日历生成：请求自带且不一致的直接拒绝，不静默改写。
      const requested = input.verification?.rule_spec;
      if (requested && requested.kind === "contract_spread" && requested.pinned_date !== pinnedDate) {
        throw new ApiError(
          400,
          "PINNED_DATE_MISMATCH",
          `请求的 fixed 日期 ${requested.pinned_date} 与日历推算的 ${pinnedDate} 不一致；固定日由服务端生成`,
        );
      }
    }
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x7265736e, key]);
    const attention = await assertAttentionBinding(client, {
      object_type: input.object_type,
      code: input.code,
      run_id: input.attention.run_id,
      version_id: input.attention.version_id,
    });

    const evidence: ResearchEvidence[] = [];
    for (const item of input.evidence) evidence.push(await verifyEvidence(client, item, now));
    const gaps = evidence.filter((item) => !item.verified).map((item) => `${item.label} 待验证：${item.reason}`);
    const verifiedCount = evidence.filter((item) => item.verified).length;
    // 至少两条已核证据且无待验证项才算事实齐备；否则标待验证，不硬生成结论。
    const status: ResearchEnvelope["status"] = verifiedCount >= 2 && gaps.length === 0 ? "verified" : "pending_evidence";

    const latest = await client.query<{ run_id: string; version_no: number; version_id: string }>(
      `SELECT r.id::text AS run_id, (r.artifacts->0->>'version_no')::int AS version_no,
              r.artifacts->0->>'version_id' AS version_id
         FROM job_run r
        WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2 AND r.artifacts->0->>'object_key' = $3
        ORDER BY r.id DESC LIMIT 1`,
      [jobId, RESEARCH_SCHEMA, key],
    );
    const base = latest.rows[0] ?? null;
    const changedDate = new Intl.DateTimeFormat("en-CA", {
      timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
    }).format(now);
    const envelope: ResearchEnvelope = {
      schema: RESEARCH_SCHEMA,
      namespace: PLAN_NAMESPACE,
      output_type: RESEARCH_OUTPUT_TYPE,
      object_key: key,
      object_type: input.object_type,
      code: input.code.toUpperCase(),
      target_date: input.target_date,
      research_type: input.research_type,
      type_rationale: input.type_rationale,
      status,
      gaps,
      thesis: input.thesis,
      evidence,
      verification: {
        basis: input.verification?.basis ?? "unclassified",
        pinned_date: pinnedDate,
        window: pinnedDate
          ? `${pinnedDate}（T=${input.target_date} 的下一开市日，固定窗口）`
          : (input.verification?.window ?? "未声明验证窗口"),
        trigger_rules: input.verification?.trigger_rules ?? input.trigger,
        invalidation_rules: input.verification?.invalidation_rules ?? input.invalidation,
        status: "pending",
        note: input.verification?.note ?? "等待验证窗口内的事实",
        rule_spec: input.verification?.rule_spec
          ? {
              ...input.verification.rule_spec,
              ...(input.verification.rule_spec.kind === "contract_spread" && pinnedDate
                ? { pinned_date: pinnedDate }
                : {}),
            }
          : null,
      },
      transmission: input.transmission ?? { status: "pending", note: "未声明传导状态" },
      trigger: input.trigger,
      invalidation: input.invalidation,
      risks: input.risks,
      attention,
      version_id: crypto.randomUUID(),
      version_no: base ? base.version_no + 1 : 1,
      changed_at: now.toISOString(),
      changed_date: changedDate,
      target_date_note: "target_date 为变更日，不是行情交易日",
      supersedes: base ? { run_id: base.run_id, version_id: base.version_id } : null,
    };
    const inserted = await client.query<{ id: string }>(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count,
                            artifacts, data_gaps, log, started_at, finished_at, created_at)
       VALUES ($1, $2::date, 'manual', 'success', 0, $3::jsonb, $4::jsonb, $5, $6, $6, $6)
       RETURNING id::text`,
      [jobId, changedDate, JSON.stringify([envelope]), JSON.stringify(envelope.gaps), `研究产物：${key} v${envelope.version_no}`, now],
    );
    return {
      run_id: inserted.rows[0]!.id,
      version_id: envelope.version_id,
      version_no: envelope.version_no,
      research_type: envelope.research_type,
      status: envelope.status,
      changed_at: envelope.changed_at,
      attention_revision: attention.revision,
    };
  });
}

export interface ResearchNoteSummary {
  object_key: string;
  object_type: "stock" | "industry";
  code: string;
  /** 样例的行情锚定日；验证窗口由它推算，不随数据晚到漂移。 */
  target_date: string;
  research_type: ResearchType;
  type_rationale: string;
  status: "verified" | "pending_evidence";
  gaps: string[];
  evidence_count: number;
  verified_count: number;
  version_no: number;
  changed_at: string;
  changed_date: string;
  attention_status: string | null;
  verification_basis: string;
  verification_pinned: string | null;
  verification_status: string;
  transmission_status: string;
  run_id: string;
  version_id: string;
}

export async function listResearchNotes(
  db: pg.Pool,
  options: { limit?: number; offset?: number; type?: ResearchType | "all" } = {},
): Promise<ResearchNoteSummary[]> {
  const jobId = await researchJobId(db);
  const limit = Math.min(Math.max(options.limit ?? 20, 1), 100);
  const offset = Math.max(options.offset ?? 0, 0);
  const type = options.type && options.type !== "all" ? options.type : null;
  const { rows } = await db.query<{
    run_id: string;
    artifacts: ResearchEnvelope[];
    attention_status: string | null;
  }>(
    `SELECT * FROM (
       SELECT DISTINCT ON (r.artifacts->0->>'object_key')
              r.id::text AS run_id, r.artifacts,
              (SELECT a.artifacts->0->>'status'
                 FROM job_run a JOIN job_definition ad ON ad.id = a.job_id
                WHERE ad.code = 'workbench_attention'
                  AND a.artifacts->0->>'object_key' = r.artifacts->0->>'object_key'
                ORDER BY a.id DESC LIMIT 1) AS attention_status
         FROM job_run r
        WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2
        ORDER BY r.artifacts->0->>'object_key', r.id DESC
     ) latest
     WHERE ($3::text IS NULL OR artifacts->0->>'research_type' = $3)
     ORDER BY (artifacts->0->>'changed_at') DESC
     LIMIT $4 OFFSET $5`,
    [jobId, RESEARCH_SCHEMA, type, limit, offset],
  );
  return rows.map((row) => {
    const envelope = row.artifacts[0]!;
    return {
      object_key: envelope.object_key,
      object_type: envelope.object_type,
      code: envelope.code,
      target_date: envelope.target_date,
      research_type: envelope.research_type,
      type_rationale: envelope.type_rationale,
      status: envelope.status,
      gaps: envelope.gaps,
      evidence_count: envelope.evidence.length,
      verified_count: envelope.evidence.filter((item) => item.verified).length,
      version_no: envelope.version_no,
      changed_at: envelope.changed_at,
      changed_date: envelope.changed_date,
      attention_status: row.attention_status,
      verification_basis: envelope.verification?.basis ?? "unclassified",
      verification_pinned: envelope.verification?.pinned_date ?? null,
      verification_status: envelope.verification?.status ?? "pending",
      transmission_status: envelope.transmission?.status ?? "pending",
      run_id: row.run_id,
      version_id: envelope.version_id,
    };
  });
}

export async function readResearchVersion(db: pg.Pool, runId: string, versionId: string): Promise<ResearchEnvelope> {
  const jobId = await researchJobId(db);
  const { rows } = await db.query<{ artifacts: ResearchEnvelope[] }>(
    `SELECT artifacts FROM job_run
      WHERE id = $1::bigint AND job_id = $2 AND artifacts->0->>'schema' = $3`,
    [runId, jobId, RESEARCH_SCHEMA],
  );
  const envelope = rows[0]?.artifacts?.[0];
  if (!envelope || envelope.version_id !== versionId) {
    throw new ApiError(404, "RESEARCH_VERSION_NOT_FOUND", "研究版本不存在");
  }
  return envelope;
}

export async function researchHistory(
  db: pg.Pool,
  object: { object_type: "stock" | "industry"; code: string },
): Promise<ResearchVersionRef[]> {
  const jobId = await researchJobId(db);
  const key = `${object.object_type}:${object.code.toUpperCase()}`;
  const { rows } = await db.query<{ run_id: string; artifacts: ResearchEnvelope[] }>(
    `SELECT r.id::text AS run_id, r.artifacts
       FROM job_run r
      WHERE r.job_id = $1 AND r.artifacts->0->>'schema' = $2 AND r.artifacts->0->>'object_key' = $3
      ORDER BY r.id`,
    [jobId, RESEARCH_SCHEMA, key],
  );
  return rows.map((row) => {
    const envelope = row.artifacts[0]!;
    return {
      run_id: row.run_id,
      version_id: envelope.version_id,
      version_no: envelope.version_no,
      research_type: envelope.research_type,
      status: envelope.status,
      changed_at: envelope.changed_at,
      attention_revision: envelope.attention.revision,
    };
  });
}
