// 03 · 全局记忆：来源必须是精确可核的正式复盘版本；证据齐备才自动应用。
// 演练/替身/回放/缺证据一律不进正式上下文；归档由系统提出、用户执行，历史产物不回改。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";
import { sameTimestampVersion } from "../../db/timestamp.js";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";

export type MemoryCategory = "research_method" | "evaluation_template" | "data_source_knowledge" | "task_playbook" | "incident_resolution" | "user_preference";
export type MemoryStatus = "active" | "review_required" | "superseded" | "deprecated";

/** 大盘类记忆的适用范围；后续板块/标的按 kind 扩展，不改表。 */
/**
 * 可计算的失效条件：与记忆同存 applies_to.invalidation_condition（jsonb，不改表）。
 * 只有这种结构化条件才能让服务端判定“反例已核实”；没有就一律待核。
 */
export interface InvalidationCondition {
  /** 对象：指数代码，例如 000300.SH。 */
  object: string;
  /** 时点：目前只支持本次复盘的目标交易日。 */
  date: "target_date";
  metric: "return_pct" | "close" | "open" | "high" | "low" | "prev_close";
  op: "gt" | "gte" | "lt" | "lte";
  value: number;
}

export interface MemoryAppliesTo {
  kind: "market" | "agent" | "instrument";
  indices?: string[];
  agent_id?: string;
  instrument_code?: string;
  invalidation_condition?: InvalidationCondition;
}

/** 复盘事实的通用视图：对象 + 日期 + 指标值。 */
export interface FactPoint {
  code: string;
  date: string;
  values: Partial<Record<InvalidationCondition["metric"], number | null>>;
}

export interface MemoryRow {
  id: string;
  title: string;
  category: MemoryCategory;
  summary: string;
  content: string;
  tags: string[];
  scope: string;
  source_session_id: string | null;
  source_run_type: "job" | "backtest" | "analysis" | "tool" | null;
  source_run_id: string | null;
  review_ref: string | null;
  refuted_by_ref: string | null;
  refutation_conflict: string | null;
  refutation_pending_ref: string | null;
  invalidation: string | null;
  applies_to: MemoryAppliesTo;
  memory_version: number;
  evidence: string;
  status: MemoryStatus;
  supersedes_id: string | null;
  last_verified_at: string;
  created_at: string;
  updated_at: string;
}

/**
 * 记忆参数默认值：2026-11-26 经用户确认（90 天提醒复验不停引用、待核 30 天列入清理建议、单次最多 6 条）。
 * 仍可在 system_setting.memory_policy 覆盖；pending_confirmation 只在用户改过参数未确认时为 true。
 */
export const DEFAULT_MEMORY_POLICY = {
  validity_days: 90,
  stale_days: 30,
  inject_limit: 6,
  pending_confirmation: false,
} as const;

export interface MemoryPolicy {
  validity_days: number;
  stale_days: number;
  inject_limit: number;
  /** true 表示这些参数尚未经用户确认，只作默认值使用。 */
  pending_confirmation: boolean;
}

function clampInt(value: unknown, fallback: number, min: number, max: number): number {
  const parsed = Number(value);
  if (!Number.isFinite(parsed)) return fallback;
  return Math.min(Math.max(Math.round(parsed), min), max);
}

/** 纯函数：把库里的参数合并到默认值上，越界值收敛到合法区间。 */
export function normalizeMemoryPolicy(stored: Record<string, unknown> | null | undefined): MemoryPolicy {
  const raw = stored ?? {};
  const hasStored = Object.keys(raw).length > 0;
  return {
    validity_days: clampInt(raw.validity_days, DEFAULT_MEMORY_POLICY.validity_days, 1, 3650),
    stale_days: clampInt(raw.stale_days, DEFAULT_MEMORY_POLICY.stale_days, 1, 3650),
    inject_limit: clampInt(raw.inject_limit, DEFAULT_MEMORY_POLICY.inject_limit, 1, 20),
    pending_confirmation: hasStored ? raw.pending_confirmation === true : false,
  };
}

/** 读取记忆参数：库里有就用库里的，没有就用待确认的默认值。 */
export async function readMemoryPolicy(db: Pick<pg.Pool, "query">): Promise<MemoryPolicy> {
  const { rows } = await db.query<{ memory_policy: Record<string, unknown> | null }>(
    "SELECT memory_policy FROM system_setting WHERE singleton = true",
  );
  return normalizeMemoryPolicy(rows[0]?.memory_policy ?? null);
}

/** 用户确认参数：保存时默认把 pending_confirmation 置 false（只有显式保留才继续待确认）。 */
export async function updateMemoryPolicy(
  db: Pick<pg.Pool, "query">,
  patch: Partial<MemoryPolicy>,
): Promise<MemoryPolicy> {
  const current = await readMemoryPolicy(db);
  const next: MemoryPolicy = {
    validity_days: clampInt(patch.validity_days ?? current.validity_days, current.validity_days, 1, 3650),
    stale_days: clampInt(patch.stale_days ?? current.stale_days, current.stale_days, 1, 3650),
    inject_limit: clampInt(patch.inject_limit ?? current.inject_limit, current.inject_limit, 1, 20),
    pending_confirmation: patch.pending_confirmation ?? false,
  };
  await db.query(
    `INSERT INTO system_setting (singleton, memory_policy, updated_at)
     VALUES (true, $1::jsonb, now())
     ON CONFLICT (singleton) DO UPDATE SET memory_policy = EXCLUDED.memory_policy, updated_at = now()`,
    [JSON.stringify(next)],
  );
  return next;
}

const SELECT = `id::text, title, category, summary, content, tags, scope,
  source_session_id::text, source_run_type, source_run_id::text, review_ref, refuted_by_ref,
  refutation_conflict, refutation_pending_ref, invalidation, applies_to,
  memory_version, evidence, status, supersedes_id::text,
  to_char(last_verified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS last_verified_at,
  created_at,
  to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at`;

const FORBIDDEN_PATTERNS: Array<[RegExp, string]> = [
  [/-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----/i, "私钥"],
  [/\b(?:api[_ -]?key|access[_ -]?token|secret[_ -]?key)\b\s*[:=]/i, "密钥或令牌"],
  [/\b(?:sk|rk|pk)-[A-Za-z0-9_-]{16,}\b/, "疑似密钥"],
  [/(?:当前持仓|portfolio_position)\s*[:：].*(?:数量|成本|quantity|cost)/i, "当前持仓副本"],
  [/(?:当前策略正文|strategy_document)\s*[:：][\s\S]{200,}/i, "策略正文副本"],
];

/** 复盘产物里由 Agent 提出的记忆候选。 */
export interface MemoryCandidate {
  title: string;
  scope: string;
  summary?: string;
  content?: string;
  invalidation?: string;
  tags?: string[];
  category?: MemoryCategory;
  /** 该记忆的可计算失效条件；没有它，本次候选只作为待核。 */
  invalidation_condition?: InvalidationCondition;
  /** 声明该记忆被本次复盘的事实推翻：必须给可核证据引用，否则不生效。 */
  invalidates?: { memory_id: string; counterexample_ref: string; conflict?: string; note?: string };
}

/** 复盘来源：只有正式复盘版本才能作为记忆来源。 */
export interface MemorySource {
  run_id: string;
  version_id: string;
  target_date: string;
  plan_date: string;
  formal: boolean;
  artifact_class: string;
  facts_complete: boolean;
  fact_refs: string[];
  deviation_texts: string[];
  /** 本次复盘产物里所有可核引用（事实、盘后/盘前版本），用于校验反例证据。 */
  evidence_refs: string[];
}

export interface StoredMemory {
  id: string;
  title: string;
  status: MemoryStatus;
  memory_version: number;
  review_ref: string | null;
  applied: boolean;
  reason: string | null;
}

/** 来源引用必须形如 recap:<run_id>:<version_id>，不允许空壳来源。 */
export function reviewRef(source: Pick<MemorySource, "run_id" | "version_id">): string {
  return `recap:${source.run_id}:${source.version_id}`;
}

/** 服务端自己拼证据：不采信 Agent 给的证据文本，只用可核引用。 */
export function buildEvidence(source: MemorySource, candidate: MemoryCandidate): string {
  const parts = [
    `来源：正式复盘 ${source.target_date}（${reviewRef(source)}）`,
    `证据日期：${source.target_date}`,
    `事实：${source.fact_refs.slice(0, 12).join("、") || "缺事实引用"}`,
    `原复盘差异：${source.deviation_texts.slice(0, 3).join("；").slice(0, 600) || "缺差异说明"}`,
  ];
  if (candidate.invalidation?.trim()) parts.push(`失效条件：${candidate.invalidation.trim().slice(0, 300)}`);
  return parts.join("\n");
}

/**
 * 可自动应用的条件：正式复盘 + 五指数事实齐备 + 候选自带结论、适用场景、失效条件。
 * 缺任一条只存待核，不注入上下文——这是“缺证据不注入”的唯一开关。
 */
export function judgeMemoryApplicable(
  source: MemorySource,
  candidate: MemoryCandidate,
): { status: MemoryStatus; reason: string | null } {
  if (!source.formal) return { status: "review_required", reason: "来源不是正式复盘版本" };
  if (!source.facts_complete || source.fact_refs.length === 0) return { status: "review_required", reason: "来源复盘缺事实证据" };
  if (reviewRef(source).length <= 12) return { status: "review_required", reason: "来源引用不完整" };
  if (!candidate.title?.trim() || !candidate.scope?.trim()) return { status: "review_required", reason: "缺少结论标题或适用场景" };
  if (!(candidate.content?.trim() || candidate.summary?.trim())) return { status: "review_required", reason: "缺少结论正文" };
  if (!candidate.invalidation?.trim()) return { status: "review_required", reason: "缺少反例或失效条件" };
  return { status: "active", reason: null };
}

function assertSafeText(value: string): void {
  for (const [pattern, label] of FORBIDDEN_PATTERNS) {
    if (pattern.test(value)) throw new ApiError(400, "MEMORY_TEXT_FORBIDDEN", `记忆不得保存${label}`);
  }
}

function contentSha(content: string): string {
  return crypto.createHash("sha256").update(content).digest("hex");
}

/**
 * 记录复盘候选：同主题同范围只保留一条 active/review_required。
 * 内容未变 = 刷新核验时间（不升版）；内容变了 = 旧条 superseded，新条接版本号。
 * 全部在一个事务内；重复调用同一 review_ref 幂等。
 */
export async function recordRecapMemories(
  db: TransactionDb,
  input: { source: MemorySource; candidates: MemoryCandidate[] },
): Promise<StoredMemory[]> {
  if (input.candidates.length === 0) return [];

  return inServiceTransaction(db, async (client) => {
    const stored: StoredMemory[] = [];
    for (const candidate of input.candidates) {
      const title = candidate.title?.trim() ?? "";
      const scope = candidate.scope?.trim() ?? "";
      if (!title || !scope) {
        stored.push({ id: "", title, status: "review_required", memory_version: 0, review_ref: null, applied: false, reason: "缺少结论标题或适用场景" });
        continue;
      }
      const verdict = judgeMemoryApplicable(input.source, candidate);
      const appliesTo: MemoryAppliesTo = {
        kind: "market",
        ...(candidate.invalidation_condition ? { invalidation_condition: candidate.invalidation_condition } : {}),
      };
      const content = (candidate.content?.trim() || candidate.summary?.trim() || "").slice(0, 16000);
      const summary = (candidate.summary?.trim() || content).slice(0, 1000);
      const evidence = buildEvidence(input.source, candidate).slice(0, 4000);
      assertSafeText([title, summary, content, evidence, candidate.invalidation ?? ""].join("\n"));
      const ref = reviewRef(input.source);
      const normalizedTitle = title.toLowerCase();

      const existing = await client.query<{ id: string; title: string; status: MemoryStatus; content: string; memory_version: number; evidence: string }>(
        `SELECT id::text, title, status, content, memory_version, evidence
           FROM agent_memory_artifact
          WHERE lower(title) = $1 AND scope = $2 AND status IN ('active','review_required')
          FOR UPDATE`,
        [normalizedTitle, scope],
      );
      const row = existing.rows[0];
      if (!row) {
        const inserted = await client.query<{ id: string; memory_version: number }>(
          `INSERT INTO agent_memory_artifact
             (title, category, summary, content, tags, scope, source_session_id,
              source_run_type, source_run_id, review_ref, applies_to, memory_version,
              evidence, status, invalidation, last_verified_at)
           VALUES ($1,$2,$3,$4,$5::jsonb,$6,NULL,'job',$7,$8,$9::jsonb,1,$10,$11,$12,now())
           RETURNING id::text, memory_version`,
          [title, candidate.category ?? "research_method", summary, content,
            JSON.stringify(candidate.tags ?? ["大盘", input.source.target_date]), scope,
            input.source.run_id, ref, JSON.stringify(appliesTo), evidence, verdict.status,
            candidate.invalidation?.trim() ?? null],
        );
        stored.push({
          id: inserted.rows[0]!.id, title, status: verdict.status, memory_version: inserted.rows[0]!.memory_version,
          review_ref: ref, applied: verdict.status === "active", reason: verdict.reason,
        });
        continue;
      }

      const sameContent = contentSha(row.content) === contentSha(content);
      if (sameContent) {
        await client.query(
          `UPDATE agent_memory_artifact
              SET last_verified_at = now(), review_ref = $2, source_run_id = $3,
                  evidence = $4, applies_to = $5::jsonb, updated_at = now()
            WHERE id = $1`,
          [row.id, ref, input.source.run_id, evidence, JSON.stringify(appliesTo)],
        );
        stored.push({
          id: row.id, title, status: row.status === "active" ? "active" : verdict.status,
          memory_version: row.memory_version, review_ref: ref,
          applied: row.status === "active" && verdict.status === "active", reason: verdict.reason,
        });
        continue;
      }

      await client.query("UPDATE agent_memory_artifact SET status = 'superseded', updated_at = now() WHERE id = $1", [row.id]);
      const nextVersion = row.memory_version + 1;
      const inserted = await client.query<{ id: string }>(
        `INSERT INTO agent_memory_artifact
           (title, category, summary, content, tags, scope, source_session_id,
            source_run_type, source_run_id, review_ref, applies_to, memory_version,
            evidence, status, supersedes_id, invalidation, last_verified_at)
         VALUES ($1,$2,$3,$4,$5::jsonb,$6,NULL,'job',$7,$8,$9::jsonb,$10,$11,$12,$13,$14,now())
         RETURNING id::text`,
        [title, candidate.category ?? "research_method", summary, content,
          JSON.stringify(candidate.tags ?? ["大盘", input.source.target_date]), scope,
          input.source.run_id, ref, JSON.stringify(appliesTo), nextVersion, evidence, verdict.status, row.id,
          candidate.invalidation?.trim() ?? null],
      );
      stored.push({
        id: inserted.rows[0]!.id, title, status: verdict.status, memory_version: nextVersion,
        review_ref: ref, applied: verdict.status === "active", reason: verdict.reason,
      });
    }
    return stored;
  });
}

export interface ApplicableMemory {
  id: string;
  title: string;
  scope: string;
  content: string;
  evidence: string;
  memory_version: number;
  review_ref: string | null;
  last_verified_at: string;
  applies_to: MemoryAppliesTo;
  /** 超过重新核验提醒天数：仍然引用，只提示该复验，不作停用依据。 */
  reverify_due: boolean;
}

/**
 * 注入上下文用：active、有可核来源、未被反例核实暂停、适用范围匹配。
 * 年龄不参与过滤：超过「重新核验提醒」天数只标 reverify_due 提醒复验，不停止引用。
 * 待核（review_required）、被替代（superseded）、已归档（deprecated）都不返回。
 */
export async function selectApplicableMemories(
  db: pg.Pool,
  options: { kind: MemoryAppliesTo["kind"]; limit?: number; now?: Date },
): Promise<ApplicableMemory[]> {
  const now = options.now ?? new Date();
  const policy = await readMemoryPolicy(db);
  const reverifyBefore = now.getTime() - policy.validity_days * 86400_000;
  const { rows } = await db.query<ApplicableMemory>(
    `SELECT id::text, title, scope, content, evidence, memory_version, review_ref,
            to_char(last_verified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS last_verified_at,
            applies_to, (last_verified_at < $2::timestamptz) AS reverify_due
       FROM agent_memory_artifact
      WHERE status = 'active'
        AND review_ref IS NOT NULL
        AND refuted_by_ref IS NULL
        AND applies_to->>'kind' = $1
      ORDER BY last_verified_at DESC, id DESC
      LIMIT $3`,
    [options.kind, new Date(reverifyBefore).toISOString(), Math.min(Math.max(options.limit ?? policy.inject_limit, 1), 20)],
  );
  return rows.map((row) => ({ ...row, memory_version: Number(row.memory_version) }));
}

/** 运行记录里引用的版本标识：id + 版本号 + 正文指纹，便于日后核对当时到底注入过什么。 */
export function memoryRef(memory: ApplicableMemory): { id: string; version: number; title: string; sha8: string } {
  return {
    id: memory.id,
    version: Number(memory.memory_version),
    title: memory.title,
    sha8: contentSha(memory.content).slice(0, 8),
  };
}

const PUNCT = /[\s，。；、：（）()\[\]{}"'“”·,.;:!?/|+\-=_*#0-9]+/u;

/** 中文按二元字组比对照应，避免“证据对得上但内容与该条无关”也被算作推翻。 */
function bigrams(text: string | null | undefined): Set<string> {
  const cleaned = (text ?? "").replace(PUNCT, "");
  const out = new Set<string>();
  for (let i = 0; i + 1 < cleaned.length; i += 1) out.add(cleaned.slice(i, i + 2));
  return out;
}

/** 冲突说明是否真的指向这条记忆的失效条件或适用范围（至少共享 2 个字组）。 */
export function conflictOverlapsInvalidation(
  conflict: string | null | undefined,
  invalidation: string | null | undefined,
  scope: string | null | undefined,
): boolean {
  const target = bigrams(`${invalidation ?? ""} ${scope ?? ""}`);
  if (target.size === 0) return false;
  const shared = [...bigrams(conflict)].filter((pair) => target.has(pair));
  return shared.length >= 2;
}

export type RefutationVerdict = "verified" | "pending";

/**
 * 纯函数：按记忆预先记录的结构化失效条件，判断本次复盘事实是否真的触发。
 * 对象、时点、指标任一对不上都不算触发——不做“看着像”的判断。
 */
export function evaluateInvalidationCondition(
  condition: InvalidationCondition | null | undefined,
  facts: FactPoint[],
  targetDate: string,
): { triggered: boolean; reason: string | null } {
  if (!condition) return { triggered: false, reason: "该记忆没有可计算的失效条件" };
  if (condition.date !== "target_date") return { triggered: false, reason: `失效条件时点不支持：${String(condition.date)}` };
  if (!condition.object?.trim()) return { triggered: false, reason: "失效条件缺少对象" };
  const point = facts.find((fact) => fact.code === condition.object && fact.date === targetDate);
  if (!point) return { triggered: false, reason: `复盘缺少 ${condition.object} 在 ${targetDate} 的事实` };
  const value = point.values[condition.metric];
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return { triggered: false, reason: `复盘缺少 ${condition.metric} 指标值` };
  }
  const hit = condition.op === "gt" ? value > condition.value
    : condition.op === "gte" ? value >= condition.value
      : condition.op === "lt" ? value < condition.value
        : value <= condition.value;
  return {
    triggered: hit,
    reason: hit ? null : `事实未触发条件（${condition.metric}=${value}，要求 ${condition.op} ${condition.value}）`,
  };
}

/**
 * 纯函数：反例核实结论。
 * - verified：正式复盘 + 证据引用在本次证据里 + 记忆有结构化失效条件 + 该次复盘事实确实触发。
 * - pending：其余情况一律待核；仅字词重合不构成核实。
 */
export function judgeRefutation(
  source: Pick<MemorySource, "formal" | "evidence_refs">,
  claim: { memory_id: string; counterexample_ref: string; conflict?: string },
  memory: {
    invalidation?: string | null; scope?: string | null;
    invalidation_condition?: InvalidationCondition | null;
  },
  facts: FactPoint[],
  targetDate: string,
): { verdict: RefutationVerdict; reason: string | null } {
  if (!claim.memory_id.trim() || !claim.counterexample_ref.trim()) {
    return { verdict: "pending", reason: "反例声明缺少记忆或证据引用" };
  }
  if (!source.formal) return { verdict: "pending", reason: "来源不是正式复盘版本" };
  if (!source.evidence_refs.includes(claim.counterexample_ref.trim())) {
    return { verdict: "pending", reason: `反例证据未出现在本次复盘证据里：${claim.counterexample_ref.trim()}` };
  }
  if (!memory.invalidation_condition) {
    return { verdict: "pending", reason: "该记忆没有可计算的失效条件，首版只记待核" };
  }
  const evaluated = evaluateInvalidationCondition(memory.invalidation_condition, facts, targetDate);
  if (!evaluated.triggered) return { verdict: "pending", reason: evaluated.reason };
  if (claim.conflict?.trim() && !conflictOverlapsInvalidation(claim.conflict, memory.invalidation, memory.scope)) {
    return { verdict: "pending", reason: "冲突说明与该记忆失效条件不符，与事实不符，待核" };
  }
  return { verdict: "verified", reason: null };
}

export interface RefutationResult {
  memory_id: string;
  /** verified=已核实并暂停引用；pending=只进待核建议。 */
  verdict: RefutationVerdict;
  reason: string | null;
  refuted_by_ref: string | null;
  pending_ref: string | null;
}

/**
 * 反例核实：不代替用户归档。
 * 核实通过 → 只暂停后续引用（status 保持 active，refuted_by_ref 记录可回查来源与冲突说明），
 * 并进入“待你归档”建议；核实不了 → 记 refutation_pending_ref 作为待核建议，引用照常。
 */
export async function applyMemoryRefutations(
  db: TransactionDb,
  input: { source: MemorySource; candidates: MemoryCandidate[]; facts: FactPoint[] },
): Promise<RefutationResult[]> {
  const claimed = input.candidates.filter((item) => item.invalidates?.memory_id && item.invalidates?.counterexample_ref);
  if (claimed.length === 0) return [];
  const ref = reviewRef(input.source);
  return inServiceTransaction(db, async (client) => {
    const results: RefutationResult[] = [];
    for (const item of claimed) {
      const claim = item.invalidates!;
      const memoryId = claim.memory_id.trim();
      const counterRef = claim.counterexample_ref.trim();
      const current = await client.query<{
        id: string; status: MemoryStatus; refuted_by_ref: string | null;
        invalidation: string | null; scope: string; applies_to: MemoryAppliesTo;
      }>(
        "SELECT id::text, status, refuted_by_ref, invalidation, scope, applies_to FROM agent_memory_artifact WHERE id = $1::bigint FOR UPDATE",
        [memoryId],
      );
      const row = current.rows[0];
      if (!row) {
        results.push({ memory_id: memoryId, verdict: "pending", reason: "记忆不存在", refuted_by_ref: null, pending_ref: null });
        continue;
      }
      const verdict = judgeRefutation(
        input.source,
        { memory_id: memoryId, counterexample_ref: counterRef, conflict: claim.conflict },
        {
          invalidation: row.invalidation, scope: row.scope,
          invalidation_condition: row.applies_to?.invalidation_condition ?? null,
        },
        input.facts,
        input.source.target_date,
      );
      const pointer = `${ref}#${counterRef}`;
      if (verdict.verdict === "pending") {
        await client.query(
          `UPDATE agent_memory_artifact
              SET refutation_pending_ref = $2, updated_at = now()
            WHERE id = $1::bigint`,
          [memoryId, pointer],
        );
        results.push({ memory_id: memoryId, verdict: "pending", reason: verdict.reason, refuted_by_ref: null, pending_ref: pointer });
        continue;
      }
      if (row.refuted_by_ref) {
        results.push({ memory_id: memoryId, verdict: "verified", reason: "此前已核实并暂停引用", refuted_by_ref: row.refuted_by_ref, pending_ref: null });
        continue;
      }
      if (row.status !== "active") {
        results.push({ memory_id: memoryId, verdict: "pending", reason: `状态为 ${row.status}，不再参与核实`, refuted_by_ref: null, pending_ref: null });
        continue;
      }
      const conflict = claim.conflict!.trim().slice(0, 500);
      const note = claim.note?.trim() ? `\n反例说明：${claim.note.trim().slice(0, 300)}` : "";
      await client.query(
        `UPDATE agent_memory_artifact
            SET refuted_by_ref = $2, refutation_conflict = $3, refutation_pending_ref = NULL,
                evidence = left(evidence || $4, 4000), updated_at = now()
          WHERE id = $1::bigint`,
        [memoryId, pointer, conflict, `\n反例核实（已暂停引用，待你归档）：${pointer}\n冲突：${conflict}${note}`],
      );
      results.push({ memory_id: memoryId, verdict: "verified", reason: null, refuted_by_ref: pointer, pending_ref: null });
    }
    return results;
  });
}

/** 只提醒复验、不停引用：超过重新核验提醒天数仍处于 active 的记忆。 */
export async function listReverifyDue(
  db: pg.Pool,
  options: { now?: Date; limit?: number } = {},
): Promise<Array<{ id: string; title: string; last_verified_at: string; days_since_verified: number }>> {
  const now = options.now ?? new Date();
  const policy = await readMemoryPolicy(db);
  const before = new Date(now.getTime() - policy.validity_days * 86400_000).toISOString();
  const { rows } = await db.query<{ id: string; title: string; last_verified_at: string; days: string }>(
    `SELECT id::text, title,
            to_char(last_verified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS last_verified_at,
            floor(extract(epoch FROM (now() - last_verified_at)) / 86400)::text AS days
       FROM agent_memory_artifact
      WHERE status = 'active' AND last_verified_at < $1::timestamptz
      ORDER BY last_verified_at ASC, id ASC
      LIMIT $2`,
    [before, Math.min(Math.max(options.limit ?? 50, 1), 200)],
  );
  return rows.map((row) => ({
    id: row.id, title: row.title, last_verified_at: row.last_verified_at, days_since_verified: Number(row.days ?? 0),
  }));
}

export interface MemoryArchiveCandidate {
  id: string;
  title: string;
  status: MemoryStatus;
  review_ref: string | null;
  last_verified_at: string;
  /** 乐观并发的基线时间戳；归档时必须原样回传。 */
  updated_at: string;
  reasons: string[];
}

/**
 * 归档建议由系统提出，不代替用户归档。
 * 只看：待核长期未补证、正文完全重复、反例已核实（待归档）、反例待核。
 * 年龄本身不是归档理由——超过重新核验天数只提醒复验，仍照常引用。
 */
export async function listArchiveCandidates(
  db: pg.Pool,
  options: { now?: Date; limit?: number } = {},
): Promise<MemoryArchiveCandidate[]> {
  const now = options.now ?? new Date();
  const policy = await readMemoryPolicy(db);
  const unverifiedBefore = new Date(now.getTime() - policy.stale_days * 86400_000).toISOString();
  const { rows } = await db.query<MemoryArchiveCandidate & { content_sha: string }>(
    `WITH live AS (
       SELECT id, title, status, review_ref, refuted_by_ref, refutation_pending_ref, last_verified_at, updated_at, content,
              encode(sha256(convert_to(content, 'UTF8')), 'hex') AS content_sha,
              lower(btrim(title)) AS norm_title
         FROM agent_memory_artifact
        WHERE status IN ('active','review_required')
     )
     SELECT id::text, title, status, review_ref, refuted_by_ref, refutation_pending_ref,
            to_char(last_verified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS last_verified_at,
            to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at,
            content_sha,
            ARRAY_REMOVE(ARRAY[
              CASE WHEN status = 'review_required' AND last_verified_at < $1::timestamptz
                   THEN '待核：超过 ' || $3 || ' 天未补证' END,

              CASE WHEN EXISTS (SELECT 1 FROM live other WHERE other.id <> live.id AND other.content_sha = live.content_sha)
                   THEN '重复：与另一条正文完全相同' END,
              CASE WHEN refuted_by_ref IS NOT NULL
                   THEN '反例已核实、已暂停引用，待你归档：' || refuted_by_ref END,
              CASE WHEN refuted_by_ref IS NULL AND refutation_pending_ref IS NOT NULL
                   THEN '反例待核（未核实，仍在引用）：' || refutation_pending_ref END
            ], NULL) AS reasons
       FROM live
      ORDER BY last_verified_at ASC, id ASC
      LIMIT $2`,
    [unverifiedBefore, Math.min(Math.max(options.limit ?? 100, 1), 200), policy.stale_days],
  );
  return rows
    .filter((row) => row.reasons.length > 0)
    .map((row) => ({
      id: row.id, title: row.title, status: row.status, review_ref: row.review_ref,
      last_verified_at: row.last_verified_at, updated_at: row.updated_at, reasons: row.reasons,
    }));
}

export interface ArchiveResult {
  id: string;
  ok: boolean;
  status: MemoryStatus | null;
  error: string | null;
}

/**
 * 用户归档：只改本条状态，不动物化历史产物；已归档不再被注入。
 * 用 updated_at 做乐观并发，重试不会重复改写同一条。
 */
export async function archiveMemories(
  db: TransactionDb,
  input: { items: Array<{ id: string; expected_updated_at?: string }>; reason: string },
): Promise<{ results: ArchiveResult[] }> {
  const reason = input.reason.trim();
  if (!reason) throw new ApiError(400, "ARCHIVE_REASON_REQUIRED", "归档必须写明原因");
  assertSafeText(reason);
  await assertWorkbenchWriteAllowed(db, "settings");
  return inServiceTransaction(db, async (client) => {
    const results: ArchiveResult[] = [];
    for (const item of input.items) {
      const current = await client.query<{ id: string; status: MemoryStatus; updated_at: string }>(
        `SELECT id::text, status,
                to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at
           FROM agent_memory_artifact WHERE id = $1 FOR UPDATE`,
        [item.id],
      );
      const row = current.rows[0];
      if (!row) { results.push({ id: item.id, ok: false, status: null, error: "记忆不存在" }); continue; }
      if (row.status === "deprecated") { results.push({ id: item.id, ok: true, status: row.status, error: null }); continue; }
      if (row.status === "superseded") { results.push({ id: item.id, ok: false, status: row.status, error: "已被新版本替代，不需要归档" }); continue; }
      if (item.expected_updated_at && !sameTimestampVersion(row.updated_at, item.expected_updated_at)) {
        results.push({ id: item.id, ok: false, status: row.status, error: "基线已变化，请重新读取后再归档" });
        continue;
      }
      const updated = await client.query<{ status: MemoryStatus }>(
        `UPDATE agent_memory_artifact
            SET status = 'deprecated',
                evidence = left(evidence || E'\\n归档原因：' || $2, 4000),
                updated_at = now()
          WHERE id = $1 RETURNING status`,
        [item.id, reason.slice(0, 300)],
      );
      results.push({ id: item.id, ok: true, status: updated.rows[0]?.status ?? "deprecated", error: null });
    }
    return { results };
  });
}

export async function queryMemories(
  db: pg.Pool,
  query: { status?: MemoryStatus; kind?: MemoryAppliesTo["kind"]; keyword?: string; limit?: number } = {},
): Promise<MemoryRow[]> {
  const params: unknown[] = [];
  const where: string[] = [];
  if (query.status) { params.push(query.status); where.push(`status = $${params.length}`); }
  if (query.kind) { params.push(query.kind); where.push(`applies_to->>'kind' = $${params.length}`); }
  const keyword = query.keyword?.trim();
  if (keyword) {
    params.push(keyword);
    where.push(`(title ILIKE '%' || $${params.length} || '%' OR summary ILIKE '%' || $${params.length} || '%' OR content ILIKE '%' || $${params.length} || '%')`);
  }
  params.push(Math.min(Math.max(query.limit ?? 50, 1), 200));
  const { rows } = await db.query<MemoryRow>(
    `SELECT ${SELECT} FROM agent_memory_artifact
      ${where.length > 0 ? `WHERE ${where.join(" AND ")}` : ""}
      ORDER BY last_verified_at DESC, id DESC LIMIT $${params.length}`,
    params,
  );
  return rows;
}

export async function getMemory(db: pg.Pool, id: string): Promise<MemoryRow | null> {
  const { rows } = await db.query<MemoryRow>(`SELECT ${SELECT} FROM agent_memory_artifact WHERE id = $1`, [id]);
  return rows[0] ?? null;
}
