// 07 · 系统关注池：入池（同标的多来源、每 Agent 每交易日 ≤2）与每日逐来源复核。
// 复核归属：原产出 Agent 负责；改版/停用由全局主 Agent 接手；恢复启用不自动接回，用户主动交回才切换。
// 主 Agent 不可用时记待复核，不删除、不移出。
import crypto from "node:crypto";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import {
  rollbackSession, tryLockAnalysisRunOnClient, tryLockPoolEntryReviewSlot,
  unlockSessionLock, wrapBorrowedClient, type BorrowedSession, type SessionLock,
} from "../analysis/run-lock.js";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";
import { mainAgentStatus, resolveAgentVersion } from "../agents/service.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { ensureWorkbenchTasks } from "./registry.js";
import { createLlmPoolReviewExecutor } from "./llm-agent-executor.js";
import { shanghaiDate } from "../../scheduler/time.js";

export const POOL_ENTRY_TABLE = "workbench_pool_entry";
/** 每个 Agent 每交易日最多新增的标的数；全池不设上限。 */
export const AGENT_DAILY_NEW_LIMIT = 2;

export type PoolEntryStatus = "active" | "review_required" | "invalidated";
export type ReviewOwner = "source_agent" | "main_agent";

export interface PoolEntryRow {
  id: string;
  pool: "attention";
  instrument_code: string;
  agent_id: string;
  agent_version_id: string;
  source_run_id: string;
  source_ref: string;
  entry_date: string;
  review_owner: ReviewOwner;
  status: PoolEntryStatus;
  evidence: string;
  invalidation: string;
  invalidated_by_ref: string | null;
  invalidated_reason: string | null;
  last_reviewed_at: string | null;
  reviewed_by_agent_id: string | null;
  review_baseline_version_id: string | null;
  updated_at: string;
}

const SELECT = `id::text, pool, instrument_code, agent_id::text, agent_version_id::text,
  source_run_id::text, source_ref, entry_date::text, review_owner, status, evidence, invalidation,
  invalidated_by_ref, invalidated_reason,
  to_char(last_reviewed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS last_reviewed_at,
  reviewed_by_agent_id::text, review_baseline_version_id::text,
  to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at`;

/** 稳定来源引用：同一来源重试得到同一个 ref，入池按它幂等。 */
export function sourceRefOf(input: {
  runId: string; agentId: string; versionId: string; boardCode: string; instrumentCode: string;
}): string {
  // 必须带 Agent 身份与 Agent 版本身份：同一次运行里两个 Agent 可能产出同板块同标的。
  return `sector:${input.runId}:${input.agentId}:${input.versionId}:${input.boardCode}:${input.instrumentCode}`;
}

/** 纯函数：当日还能新增几只（不解释额度来源，便于单测）。 */
export function remainingDailyQuota(usedDistinctInstruments: number, limit = AGENT_DAILY_NEW_LIMIT): number {
  return Math.max(0, limit - usedDistinctInstruments);
}

export interface AddEntryInput {
  instrument_code: string;
  agent_id: string;
  agent_version_id: string;
  source_run_id: string;
  board_code: string;
  evidence: string;
  invalidation: string;
  entry_date: string;
  /** 该来源在正式产物里必须出现这个标的，否则拒绝入池。 */
  require_in_artifact?: boolean;
  /** 来源类型：盘后定时自动（默认）或盘中用户确认，两种额度分开算。 */
  entry_origin?: "postclose_auto" | "intraday_confirmed";
  /** 盘中手动采纳的来源运行；自动入池为空。 */
  adopted_from_run_id?: string | null;
  /** 盘中手动采纳的冻结分支：与下方回执一起随首次写入持久化，重复确认时按原记录回读。 */
  adopted_branch_id?: string | null;
  /** 盘中手动采纳时被接受的候选回执 task_submission.id；自动入池为空。 */
  adopted_submission_id?: string | null;
  /** 是否套用「每 Agent 每日新增」额度；盘中手动采纳按每次运行限额，不套这一层。 */
  enforce_daily_limit?: boolean;
}

export interface AddEntryResult {
  id: string;
  instrument_code: string;
  status: PoolEntryStatus;
  idempotent: boolean;
  /** 因当日额度被挡下时给出原因（不静默丢弃）。 */
  rejected_reason: string | null;
}

interface BranchSlotLite { status?: string; output?: { instruments?: Array<{ code?: string }> } | null }

/** 从来源运行的分支槽里核对：该 Agent 版本在这个 run 里确实产出了这个标的。 */
async function assertSourceProduced(
  client: pg.PoolClient | pg.Pool,
  input: AddEntryInput,
  sourceRef: string,
): Promise<void> {
  const { rows } = await client.query<{ artifacts: unknown[]; status: string }>(
    "SELECT artifacts, status FROM job_run WHERE id = $1::bigint",
    [input.source_run_id],
  );
  const run = rows[0];
  if (!run) throw new ApiError(404, "SOURCE_RUN_NOT_FOUND", "来源运行不存在");
  if (run.status !== "success" && run.status !== "partial") {
    throw new ApiError(409, "SOURCE_NOT_FORMAL", `来源运行状态为 ${run.status}，不能入池`);
  }
  const artifacts = Array.isArray(run.artifacts) ? run.artifacts : [];
  for (const item of artifacts) {
    const branch = item as { kind?: string; slots?: Record<string, BranchSlotLite> };
    if (branch.kind !== "agent_branches") continue;
    const slot = branch.slots?.[input.agent_version_id];
    if (!slot || slot.status !== "success") continue;
    const codes = (slot.output?.instruments ?? []).map((pick) => pick.code);
    if (codes.includes(input.instrument_code)) return;
  }
  throw new ApiError(409, "SOURCE_ARTIFACT_MISMATCH",
    `来源产物里没有 ${input.instrument_code}（${sourceRef}），拒绝入池`);
}

/**
 * 入池：事务内按 (Agent, 交易日) 加 advisory lock，再查重、算当日新增额度、插入。
 * - 同一来源重试：唯一键命中，返回 idempotent=true，不占额度；
 * - 不同来源/不同组合：按 Agent+交易日 的“当日新增标的”计数，最多 2 只；
 * - 并发：锁在同一张事务内串行，后到者能看到前者已用额度。
 */
export async function addPoolEntry(
  db: pg.Pool,
  input: AddEntryInput,
  options: { client?: TransactionDb } = {},
): Promise<AddEntryResult> {
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(input.entry_date)) throw new ApiError(400, "BAD_REQUEST", "entry_date 必须是 YYYY-MM-DD");
  if (!input.instrument_code?.trim()) throw new ApiError(400, "BAD_REQUEST", "instrument_code 必须提供");
  if (!input.board_code?.trim()) throw new ApiError(400, "BAD_REQUEST", "board_code 必须提供");
  await assertWorkbenchWriteAllowed(db, "plan");
  const sourceRef = sourceRefOf({
    runId: input.source_run_id, agentId: input.agent_id, versionId: input.agent_version_id,
    boardCode: input.board_code, instrumentCode: input.instrument_code,
  });

  // 调用方已有事务（如分析发布事务）时直接沿用同一个 client，不另开事务。
  const run = async (client: TransactionDb): Promise<AddEntryResult> => {
    const origin = input.entry_origin ?? "postclose_auto";
    await client.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [
      `pool:${input.agent_id}:${input.entry_date}`,
    ]);

    const existing = await client.query<{ id: string; instrument_code: string; status: PoolEntryStatus }>(
      `SELECT id::text, instrument_code, status FROM ${POOL_ENTRY_TABLE}
        WHERE pool = 'attention' AND instrument_code = $1 AND source_ref = $2`,
      [input.instrument_code, sourceRef],
    );
    if (existing.rows[0]) {
      return {
        id: existing.rows[0].id, instrument_code: existing.rows[0].instrument_code,
        status: existing.rows[0].status, idempotent: true, rejected_reason: null,
      };
    }

    if (input.require_in_artifact !== false) {
      await assertSourceProduced(client, input, sourceRef);
    }

    // 当日该 Agent 已新增的标的（同一标的当天重复来源只算一次，不重复吃额度）。
    // 额度按来源类型分别计算：盘中手动采纳不占盘后自动额度。
    const used = await client.query<{ instrument_code: string }>(
      `SELECT DISTINCT instrument_code FROM ${POOL_ENTRY_TABLE}
        WHERE pool = 'attention' AND agent_id = $1::bigint AND entry_date = $2::date
          AND entry_origin = $3`,
      [input.agent_id, input.entry_date, origin],
    );
    const usedCodes = used.rows.map((row) => row.instrument_code);
    const alreadyCounted = usedCodes.includes(input.instrument_code);
    if ((input.enforce_daily_limit ?? true) && !alreadyCounted && usedCodes.length >= AGENT_DAILY_NEW_LIMIT) {
      return {
        id: "", instrument_code: input.instrument_code,
        status: "review_required", idempotent: false,
        rejected_reason: `该 Agent 在 ${input.entry_date} 已新增 ${usedCodes.length} 只，达上限 ${AGENT_DAILY_NEW_LIMIT}`,
      };
    }

    const inserted = await client.query<{ id: string; status: PoolEntryStatus }>(
      `INSERT INTO ${POOL_ENTRY_TABLE}
         (pool, instrument_code, agent_id, agent_version_id, source_run_id, source_ref, entry_date,
          evidence, invalidation, entry_origin, adopted_from_run_id,
          adopted_branch_id, adopted_submission_id)
       VALUES ('attention', $1, $2::bigint, $3::bigint, $4::bigint, $5, $6::date, $7, $8, $9, $10::bigint,
               $11, $12::bigint)
       RETURNING id::text, status`,
      [input.instrument_code, input.agent_id, input.agent_version_id, input.source_run_id,
        sourceRef, input.entry_date, input.evidence.slice(0, 4000), input.invalidation.slice(0, 1000),
        origin, input.adopted_from_run_id ?? null,
        input.adopted_branch_id ?? null, input.adopted_submission_id ?? null],
    );
    return {
      id: inserted.rows[0]!.id, instrument_code: input.instrument_code,
      status: inserted.rows[0]!.status, idempotent: false, rejected_reason: null,
    };
  };
  return options.client ? run(options.client) : inServiceTransaction(db, run);
}

/** 某一来源失效：只失效这一行，其它来源的同一标的仍在池里。 */
export async function invalidatePoolEntry(
  db: TransactionDb,
  input: { entry_id: string; reason: string; expected_updated_at?: string },
): Promise<PoolEntryRow> {
  const reason = input.reason?.trim();
  if (!reason) throw new ApiError(400, "BAD_REQUEST", "必须写明失效原因");
  await assertWorkbenchWriteAllowed(db, "plan");
  return inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<{ updated_at: string; status: PoolEntryStatus }>(
      `SELECT to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at, status
         FROM ${POOL_ENTRY_TABLE} WHERE id = $1::bigint FOR UPDATE`,
      [input.entry_id],
    );
    const row = rows[0];
    if (!row) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
    if (row.status === "invalidated") {
      throw new ApiError(409, "ALREADY_INVALIDATED", "该来源已失效");
    }
    if (input.expected_updated_at && row.updated_at !== input.expected_updated_at) {
      throw new ApiError(409, "REVISION_CONFLICT", "该记录已变化，请重新读取后再操作");
    }
    const updated = await client.query<PoolEntryRow>(
      `UPDATE ${POOL_ENTRY_TABLE}
          SET status = 'invalidated', invalidated_reason = $2, invalidated_by_ref = 'manual:invalidated',
              updated_at = now()
        WHERE id = $1::bigint RETURNING ${SELECT}`,
      [input.entry_id, reason.slice(0, 500)],
    );
    return updated.rows[0]!;
  });
}

export const MANUAL_REMOVED_REASON = "用户手动移除";

/**
 * 标的级移除：把该标的当前所有未失效来源一并标失效，历史保留。
 * 之后板块分析再次选中该标的时作为新来源重新入池；同一来源重复入池仍按原记录幂等，不会自动恢复。
 */
export async function removePoolInstrument(
  db: pg.Pool,
  input: { instrument_code: string; reason?: string },
): Promise<{ instrument_code: string; entries: PoolEntryRow[] }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const code = input.instrument_code?.trim();
  if (!code) throw new ApiError(400, "BAD_REQUEST", "instrument_code 必须提供");
  const reason = input.reason?.trim() || MANUAL_REMOVED_REASON;
  return inServiceTransaction(db, async (client) => {
    // 按 id 顺序锁行：并发移除同一标的时串行执行，后到者看不到未失效来源。
    await client.query(
      `SELECT id FROM ${POOL_ENTRY_TABLE}
        WHERE pool = 'attention' AND instrument_code = $1 AND status <> 'invalidated'
        ORDER BY id FOR UPDATE`,
      [code],
    );
    const removed = await client.query<PoolEntryRow>(
      `UPDATE ${POOL_ENTRY_TABLE}
          SET status = 'invalidated', invalidated_reason = $2, invalidated_by_ref = 'manual:removed',
              updated_at = now()
        WHERE pool = 'attention' AND instrument_code = $1 AND status <> 'invalidated'
        RETURNING ${SELECT}`,
      [code, reason.slice(0, 500)],
    );
    if (removed.rows.length === 0) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "该标的不在关注池，或来源已全部失效");
    return { instrument_code: code, entries: removed.rows };
  });
}

export interface PoolInstrumentView {
  instrument_code: string;
  /** 标的中文名：随入池来源一起冻结，用户看到的是名字而不是代码。 */
  instrument_name: string | null;
  status: PoolEntryStatus;
  review_owner: ReviewOwner;
  sources: Array<{
    id: string; agent_id: string; agent_version_id: string; source_run_id: string;
    source_ref: string; entry_date: string; status: PoolEntryStatus;
    agent_version_no: number | null;
    /** 入池时的证据与失效条件：冻结文本，直接给用户看。 */
    evidence: string; invalidation: string;
    board_code: string | null; board_name: string | null;
    /** 该来源当前的复核归属：改版/停用后由主 Agent 接管时与标的聚合层一致。 */
    review_owner: ReviewOwner;
    last_reviewed_at: string | null;
    /** 从冻结提交还原的可读入池理由；旧提交缺字段或无法唯一定位时为 null 并说明缺什么。 */
    evidence_detail: PoolEvidenceDetail | null;
    invalidated_reason: string | null; updated_at: string;
  }>;
  updated_at: string;
}

export interface PoolEvidenceDetail {
  /** 入池理由（冻结提交里的 candidates[].reason）。 */
  reason: string;
  /** 关键指标：名称、取值、单位、观测时点与引用。 */
  key_metrics: Array<{ name: string; value: string; unit: string | null; observed_at: string; evidence_ref: string }>;
  /** 介入条件：目标日、是否到位、价格区间、触发条件、失效条件。 */
  entry: {
    for_date: string; status: string; price_zone: string | null;
    condition: string; invalidation: string;
  } | null;
  evidence_refs: string[];
  /** 缺项说明：提交里没有对应字段时写清缺什么，不补默认值。 */
  missing: string[];
}

/**
 * 证据明细的键：一次运行里同一标的可能被多个 Agent 选中，
 * 所以要带 Agent 版本与板块，只有"运行 + 版本 + 板块 + 标的"才是唯一来源。
 */
export function evidenceKey(input: {
  runId: string; agentVersionId: string | null; boardCode: string; code: string; loose?: boolean;
}): string {
  return [input.runId, input.agentVersionId ?? "", input.boardCode, input.code, input.loose ? "loose" : ""].join(":");
}

/** 来源引用里带板块：sector:run:agent:version:board:code，缺字段返回 null。 */
/** 从稳定来源引用里读回板块代码（服务端生成、格式固定）；读不出就是 null。 */
export function boardCodeOfSourceRef(sourceRef: string): string | null {
  const parts = sourceRef.split(":");
  return parts.length >= 5 && parts[0] === "sector" ? parts[4]! : null;
}

/**
 * 读：按标的聚合，多来源保留在一行内；分页按标的而不是按来源，避免同一标的出现多行。
 */
export async function listPool(
  db: pg.Pool,
  options: { status?: PoolEntryStatus; page?: number; page_size?: number } = {},
): Promise<{ items: PoolInstrumentView[]; total: number; page: number; page_size: number }> {
  const page = Math.max(1, Math.floor(options.page ?? 1));
  const pageSize = Math.min(Math.max(Math.floor(options.page_size ?? 20), 1), 100);
  const params: unknown[] = [];
  let filter = "";
  if (options.status) { params.push(options.status); filter = ` AND status = $${params.length}`; }

  const totalRows = await db.query<{ total: string }>(
    `SELECT count(DISTINCT instrument_code)::text AS total FROM ${POOL_ENTRY_TABLE} WHERE pool = 'attention'${filter}`,
    params,
  );
  const total = Number(totalRows.rows[0]?.total ?? 0);

  const listParams = [...params, pageSize, (page - 1) * pageSize];
  const { rows } = await db.query<PoolEntryRow & { agent_version_no: number | null }>(
    `SELECT ${SELECT},
            (SELECT version_no FROM agent_version v WHERE v.id = ${POOL_ENTRY_TABLE}.agent_version_id) AS agent_version_no
       FROM ${POOL_ENTRY_TABLE}
      WHERE pool = 'attention'${filter}
        AND instrument_code IN (
          SELECT instrument_code FROM ${POOL_ENTRY_TABLE}
           WHERE pool = 'attention'${filter}
           GROUP BY instrument_code
           ORDER BY max(updated_at) DESC, instrument_code
           LIMIT $${params.length + 1} OFFSET $${params.length + 2}
        )
      ORDER BY instrument_code, entry_date, id`,
    listParams,
  );

  // 名字与板块名一次补齐：代码对用户不可读，证据要能直接展示
  const codes = [...new Set(rows.map((row) => row.instrument_code))];
  const boardCodes = [...new Set(rows.map((row) => boardCodeOfSourceRef(row.source_ref)).filter((code): code is string => !!code))];
  const nameRows = codes.length + boardCodes.length > 0
    ? await db.query<{ code: string; name: string }>(
      "SELECT code, name FROM market_instrument WHERE code = ANY($1::text[])",
      [[...codes, ...boardCodes]],
    )
    : { rows: [] as Array<{ code: string; name: string }> };
  const nameOf = new Map(nameRows.rows.map((row) => [row.code, row.name]));

  // 可读入池理由来自本次运行的冻结提交，不回查当前绑定。
  // 旧协议一次提交落在 sector_selection；分阶段协议落在 sector_candidates，两个阶段都要读，
  // 否则新入池的来源读不到理由、指标与介入计划。
  // 同一次运行里多个 Agent 可能选中同一标的：必须按 Agent 版本身份建键，否则会串用最后一份理由。
  const runIds = [...new Set(rows.map((row) => row.source_run_id).filter(Boolean))];
  const detailOf = new Map<string, PoolEvidenceDetail>();
  if (runIds.length > 0) {
    const submissions = await db.query<{ run_id: string; agent_version_id: string | null; content: unknown }>(
      `SELECT run_id::text, agent_version_id::text, content FROM task_submission
        WHERE run_id = ANY($1::bigint[]) AND stage IN ('sector_selection', 'sector_candidates')`, [runIds],
    );
    for (const submission of submissions.rows) {
      const content = (submission.content ?? {}) as { candidates?: unknown };
      const candidates = Array.isArray(content.candidates) ? content.candidates : [];
      for (const raw of candidates) {
        const candidate = (raw ?? {}) as {
          code?: string; board_code?: string; reason?: string; evidence_refs?: unknown;
          indicators?: unknown; entry?: unknown;
        };
        const code = String(candidate.code ?? "");
        if (!code) continue;
        const missing: string[] = [];
        const reason = typeof candidate.reason === "string" ? candidate.reason.trim() : "";
        if (!reason) missing.push("reason");
        const metrics = Array.isArray(candidate.indicators)
          ? candidate.indicators.map((item) => {
            const row = (item ?? {}) as Record<string, unknown>;
            return {
              name: String(row.name ?? ""), value: String(row.value ?? ""),
              unit: row.unit == null ? null : String(row.unit),
              observed_at: String(row.observed_at ?? ""), evidence_ref: String(row.evidence_ref ?? ""),
            };
          }).filter((item) => item.name.length > 0)
          : [];
        if (metrics.length === 0) missing.push("indicators");
        const entryRaw = (candidate.entry ?? null) as Record<string, unknown> | null;
        const entry = entryRaw ? {
          for_date: String(entryRaw.target_date ?? ""), status: String(entryRaw.status ?? ""),
          price_zone: entryRaw.price_zone == null ? null : String(entryRaw.price_zone),
          condition: String(entryRaw.condition ?? ""), invalidation: String(entryRaw.invalidation ?? ""),
        } : null;
        if (!entry) missing.push("entry");
        const refs = Array.isArray(candidate.evidence_refs) ? candidate.evidence_refs.map((ref) => String(ref)) : [];
        if (refs.length === 0) missing.push("evidence_refs");
        // 候选自带板块时按板块精确定位；没有板块字段时留空，回读时按"缺唯一匹配"处理
        const boardCode = typeof candidate.board_code === "string" && candidate.board_code.trim() !== ""
          ? candidate.board_code.trim() : "";
        const key = evidenceKey({
          runId: submission.run_id,
          agentVersionId: submission.agent_version_id,
          boardCode,
          code,
        });
        // 同一键出现两次说明提交本身有歧义：不猜，标记为缺
        if (detailOf.has(key)) {
          detailOf.set(key, { reason: "", key_metrics: [], entry: null, evidence_refs: [], missing: ["ambiguous_candidate"] });
          continue;
        }
        detailOf.set(key, { reason, key_metrics: metrics, entry, evidence_refs: refs, missing });
        // 无板块字段的旧提交：保留一个不带板块的备用键，只在唯一匹配时使用
        if (!boardCode) detailOf.set(evidenceKey({ runId: submission.run_id, agentVersionId: submission.agent_version_id, boardCode: "", code, loose: true }), { reason, key_metrics: metrics, entry, evidence_refs: refs, missing });
      }
    }
  }

  const grouped = new Map<string, PoolInstrumentView>();
  for (const row of rows) {
    const boardCode = boardCodeOfSourceRef(row.source_ref);
    const current = grouped.get(row.instrument_code) ?? {
      instrument_code: row.instrument_code,
      instrument_name: nameOf.get(row.instrument_code) ?? null,
      status: row.status,
      review_owner: row.review_owner, sources: [], updated_at: row.updated_at,
    };
    current.sources.push({
      id: row.id, agent_id: row.agent_id, agent_version_id: row.agent_version_id,
      source_run_id: row.source_run_id, source_ref: row.source_ref, entry_date: row.entry_date,
      status: row.status, agent_version_no: row.agent_version_no ?? null,
      evidence: row.evidence ?? "", invalidation: row.invalidation ?? "",
      board_code: boardCode, board_name: boardCode ? nameOf.get(boardCode) ?? null : null,
      // 与写入同口径：运行 + Agent 版本 + 板块 + 标的；缺唯一匹配就明确标缺
      evidence_detail: detailOf.get(evidenceKey({
        runId: row.source_run_id, agentVersionId: row.agent_version_id,
        boardCode: boardCode ?? "", code: row.instrument_code,
      })) ?? detailOf.get(evidenceKey({
        runId: row.source_run_id, agentVersionId: row.agent_version_id,
        boardCode: "", code: row.instrument_code, loose: true,
      })) ?? null,
      review_owner: row.review_owner,
      last_reviewed_at: row.last_reviewed_at,
      invalidated_reason: row.invalidated_reason, updated_at: row.updated_at,
    });
    // 汇总状态：任一来源 active 即 active；否则有待复核就待复核；全失效才是失效。
    const statuses = current.sources.map((source) => source.status);
    current.status = statuses.includes("active") ? "active"
      : statuses.includes("review_required") ? "review_required" : "invalidated";
    if (row.updated_at > current.updated_at) current.updated_at = row.updated_at;
    grouped.set(row.instrument_code, current);
  }
  return { items: [...grouped.values()], total, page, page_size: pageSize };
}

export interface ReviewDecision {
  entry_id: string;
  instrument_code: string;
  reviewer: "source_agent" | "main_agent" | "none";
  reviewer_agent_id: string | null;
  reviewer_version_id: string | null;
  reviewer_version_no: number | null;
  /** 本次复核采用的基线版本（交回后为基线，原产出版本始终不变）。 */
  review_baseline_version_id: string | null;
  review_baseline_version_no: number | null;
  state: "success" | "failed" | "pending" | "skipped";
  /** 本次是否由主 Agent 接手（原 Agent 改版/停用）。 */
  takeover: boolean;
  verdict: "revalidated" | "invalidated" | "pending" | null;
  reason: string | null;
  evidence: string[];
  /** 本次复核用到的公开来源与查证时点，历史回放不写。 */
  web_evidence?: import("./web-evidence.js").WebEvidence | null;
  error: string | null;
}

export interface PoolReviewFacts {
  code: string; date: string; close: number; prev_close: number | null; return_pct: number | null;
}

export interface PoolReviewInput {
  date: string;
  /** 运行上下文：有了它才走联网查证工具循环，计量与时间线按 run/分支归集。 */
  run?: { run_id: string; branch_id: string; attempt: number | null };
  entry: PoolEntryRow;
  reviewer: {
    agent_id: string; version_id: string; version_no: number;
    model_id?: string | null;
    tools: string[]; model_snapshot: Record<string, unknown> | null;
    /** 该版本冻结的提示词正文（不用硬编码 systemPrompt）。 */
    prompt_content: string | null;
  };
  /** 目标日冻结的行情事实：缺数时服务端直接记待核，不调用模型。 */
  facts: PoolReviewFacts[];
  research?: import("./watch-service.js").WatchResearchFacts;
  original_candidate?: unknown;
  read_refs?: string[];
}

export interface PoolReviewOutput {
  verdict: "revalidated" | "invalidated" | "pending";
  reason: string;
  evidence: string[];
  /** 该来源复核时实际查到的公开页面（服务端按工具返回写入，模型自填网址不入账）。 */
  web_evidence?: import("./web-evidence.js").WebEvidence | null;
}

export type PoolReviewExecutor = ((input: PoolReviewInput) => Promise<PoolReviewOutput>) & {
  generator: "model" | "stub";
};

/** 与 resolve 同义，但未配置直接失败：路由与任务不得把“没执行器”当成“已复核”。 */
export function requirePoolReviewExecutor(pool?: pg.Pool): PoolReviewExecutor {
  const executor = resolvePoolReviewExecutor(pool);
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置复核执行器，拒绝把归属结算当成复核交付");
  return executor;
}

/** 执行器装配：只装配真实模型执行器；替身已退役，未配置就拒绝。 */
export function resolvePoolReviewExecutor(pool?: pg.Pool): PoolReviewExecutor | undefined {
  const kind = (process.env.WORKBENCH_POOL_REVIEW_EXECUTOR ?? "").trim();
  if (kind === "") return undefined;
  if (kind === "stub") {
    // 已退役隔离走查：运行实例不再装配替身执行器
    throw new ApiError(409, "STUB_FORBIDDEN", "运行实例不提供复核替身执行器，请配置 llm");
  }
  if (kind === "llm") {
    if (!pool) throw new ApiError(409, "EXECUTOR_REQUIRED", "接入真实模型执行器需要数据库连接");
    return createLlmPoolReviewExecutor(pool);
  }
  throw new ApiError(501, "EXECUTOR_NOT_CONFIGURED", `未接入的复核执行器：${kind}`);
}

const POOL_REVIEW_KIND = "pool_review";

interface PoolReviewArtifact {
  kind: typeof POOL_REVIEW_KIND;
  business_key: string;
  date: string;
  entries: Record<string, ReviewDecision>;
}

export function readPoolReviewArtifact(artifacts: unknown, businessKey: string): PoolReviewArtifact {
  const list = Array.isArray(artifacts) ? artifacts : [];
  const found = list.find((item): item is PoolReviewArtifact =>
    typeof item === "object" && item !== null
    && (item as { kind?: string }).kind === POOL_REVIEW_KIND
    && (item as { business_key?: string }).business_key === businessKey);
  return found ?? { kind: POOL_REVIEW_KIND, business_key: businessKey, date: "", entries: {} };
}

async function writeReviewResultLocked(
  db: pg.Pool,
  input: { run_id: string; business_key: string; decision: ReviewDecision },
): Promise<void> {
  const client = await db.connect();
  try {
    await client.query("BEGIN");
    const current = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE", [input.run_id],
    );
    if (!current.rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
    const artifact = readPoolReviewArtifact(current.rows[0].artifacts, input.business_key);
    artifact.entries[input.decision.entry_id] = input.decision;
    const list = Array.isArray(current.rows[0].artifacts) ? [...(current.rows[0].artifacts as unknown[])] : [];
    const index = list.findIndex((item) => typeof item === "object" && item !== null
      && (item as { kind?: string }).kind === POOL_REVIEW_KIND
      && (item as { business_key?: string }).business_key === input.business_key);
    if (index >= 0) list[index] = artifact; else list.push(artifact);
    await client.query("UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint", [input.run_id, JSON.stringify(list)]);
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK").catch(() => undefined);
    throw error;
  } finally {
    client.release();
  }
}

interface ResolvedReviewer {
  reviewer: ReviewDecision["reviewer"];
  agent_id: string | null;
  version_id: string | null;
  version_no: number | null;
  model_id?: string | null;
  baseline_version_id: string | null;
  baseline_version_no: number | null;
  tools: string[];
  model_snapshot: Record<string, unknown> | null;
  prompt_content: string | null;
  state: "ready" | "takeover" | "pending";
  reason: string | null;
}

/** 结算复核归属：原 Agent 未改版由自己复核；改版/停用转主 Agent；主 Agent 缺失就待复核。 */
async function resolveReviewer(
  db: pg.Pool,
  entry: PoolEntryRow,
  main: Awaited<ReturnType<typeof mainAgentStatus>>,
): Promise<ResolvedReviewer> {
  const baselineId = entry.review_baseline_version_id ?? entry.agent_version_id;
  const latest = await db.query<{ version_no: number }>(
    "SELECT version_no FROM agent_version WHERE id = $1::bigint", [baselineId]);
  const baselineNo = latest.rows[0]?.version_no ?? null;
  const source = await db.query<{ status: string; latest_version_no: number | null }>(
    `SELECT a.status, (SELECT max(version_no) FROM agent_version v WHERE v.agent_id = a.id) AS latest_version_no
       FROM agent a WHERE a.id = $1::bigint`, [entry.agent_id]);
  const sourceRow = source.rows[0];
  const needsTakeover = entry.review_owner === "main_agent"
    || !sourceRow || sourceRow.status !== "enabled"
    || (sourceRow.latest_version_no !== null && baselineNo !== null && sourceRow.latest_version_no > baselineNo);

  if (!needsTakeover) {
    const version = await resolveAgentVersion(db, entry.agent_id);
    return {
      reviewer: "source_agent", agent_id: entry.agent_id, version_id: version.agent_version_id,
      model_id: version.model_id,
      version_no: version.version_no, baseline_version_id: baselineId, baseline_version_no: baselineNo, tools: version.tools,
      model_snapshot: version.model_snapshot ?? null, prompt_content: version.prompt_content ?? null,
      state: "ready", reason: "原 Agent 复核",
    };
  }
  if (!main.agent || !main.available) {
    return {
      reviewer: "none", agent_id: null, version_id: null, version_no: null,
      baseline_version_id: baselineId, baseline_version_no: baselineNo, tools: [],
      model_snapshot: null, prompt_content: null, state: "pending",
      reason: `主 Agent 不可用：${main.reasons.join("、") || "未指定"}`,
    };
  }
  const version = await resolveAgentVersion(db, main.agent.id);
  return {
    reviewer: "main_agent", agent_id: main.agent.id, version_id: version.agent_version_id,
    model_id: version.model_id,
    version_no: version.version_no, baseline_version_id: baselineId, baseline_version_no: baselineNo,
    tools: version.tools, model_snapshot: version.model_snapshot ?? null,
    prompt_content: version.prompt_content ?? null,
    state: entry.review_owner === "main_agent" ? "ready" : "takeover",
    reason: entry.review_owner === "main_agent"
      ? "原 Agent 恢复启用也不自动接回，继续由主 Agent 复核"
      : `原 Agent ${sourceRow?.status !== "enabled" ? "已停用" : "已改版"}，转主 Agent 复核`,
  };
}

/** 目标日冻结行情：当日与上一开市日两条日线；任缺即视为缺数（由调用方记待核）。 */
async function loadPoolReviewFacts(
  db: pg.Pool, date: string, instrumentCode: string,
): Promise<PoolReviewFacts[]> {
  const { rows } = await db.query<PoolReviewFacts>(
    `SELECT i.code AS code, b.bar_date::text AS date, b.close::float8 AS close,
            b.prev_close::float8 AS prev_close,
            CASE WHEN b.prev_close > 0 THEN round((b.close / b.prev_close - 1) * 10000) / 100 ELSE NULL END AS return_pct
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $2 AND b.freq = 'day' AND b.bar_date <= $1::date
      ORDER BY b.bar_date DESC LIMIT 2`,
    [date, instrumentCode],
  );
  const sameDay = rows.find((row) => row.date === date);
  return sameDay && rows.length >= 2 ? rows : [];
}

/** 定时判定未应用（来源在复核期间被更新）：保留真实原因，不显示成成功。 */
function sourceChangedDecision(decision: ReviewDecision): ReviewDecision {
  return {
    ...decision, state: "skipped", verdict: null, error: "SOURCE_CHANGED",
    reason: "复核期间来源已被用户确认、交回或其它动作更新，本次判定未应用",
  };
}

/**
 * 定时复核的共享写回：来源版本 + 预期状态双条件。零行＝该来源在复核期间已被更新，
 * 本次判定不应用（不改变定时判断规则）。成功、无责任 Agent、缺行情三条写回共用。
 */
async function applyScheduledEntryReview(
  db: pg.Pool,
  entry: PoolEntryRow,
  patch: {
    status: PoolEntryStatus;
    review_owner?: ReviewOwner;
    reviewed_by_agent_id?: string | null;
    invalidated_by_ref?: string | null;
    invalidated_reason?: string | null;
  },
): Promise<boolean> {
  const { rowCount } = await db.query(
    `UPDATE ${POOL_ENTRY_TABLE}
        SET status = $2, review_owner = COALESCE($3, review_owner), reviewed_by_agent_id = $4::bigint,
            invalidated_by_ref = $5, invalidated_reason = $6,
            last_reviewed_at = now(), updated_at = now()
      WHERE id = $1::bigint AND updated_at = $7::timestamptz AND status = $8
      RETURNING id`,
    [
      entry.id, patch.status, patch.review_owner ?? null, patch.reviewed_by_agent_id ?? null,
      patch.invalidated_by_ref ?? null, patch.invalidated_reason ?? null,
      entry.updated_at, entry.status,
    ],
  );
  return (rowCount ?? 0) > 0;
}

export interface PoolReviewRun {
  run_id: string;
  date: string;
  decisions: ReviewDecision[];
  summary: Record<string, number>;
}

/**
 * 每日全量逐来源复核：数据就绪后由责任 Agent 逐条执行，记录实际复核身份/版本与结论证据。
 * 失败只影响该来源（result=failed），可单独重试；主 Agent 缺失的条目记待复核。
 */
export async function runPoolReview(
  db: pg.Pool,
  options: { date: string; executor?: PoolReviewExecutor; persist?: boolean; run_id?: string; entry_ids?: string[] },
): Promise<PoolReviewRun> {
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(options.date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  // 先判只读：只读实例上的写请求应当直接报 WRITE_READONLY，而不是先抱怨执行器没配。
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = options.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置复核执行器，拒绝把归属结算当成复核交付");
  const main = await mainAgentStatus(db);
  const businessKey = `pool_review:${options.date}`;

  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks["workbench_pool_review"];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "关注池复核任务未注册");

  let runId = options.run_id ?? null;
  if (!runId) {
    const created = await db.query<{ id: string }>(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, created_at)
       VALUES ($1::bigint, $2::date, 'manual', 'running', 0, '[]'::jsonb, '[]'::jsonb, '', now(), now())
       RETURNING id::text`,
      [taskId, options.date],
    );
    runId = created.rows[0]!.id;
  }

  const params: unknown[] = [];
  let filter = "";
  if (options.entry_ids && options.entry_ids.length > 0) {
    params.push(options.entry_ids);
    filter = ` AND id = ANY($${params.length}::bigint[])`;
  }
  const { rows } = await db.query<PoolEntryRow>(
    `SELECT ${SELECT} FROM ${POOL_ENTRY_TABLE}
      WHERE pool = 'attention' AND status <> 'invalidated'${filter}
      ORDER BY instrument_code, id`,
    params,
  );

  const decisions: ReviewDecision[] = [];
  for (const entry of rows) {
    const reviewer = await resolveReviewer(db, entry, main);
    const base: ReviewDecision = {
      entry_id: entry.id, instrument_code: entry.instrument_code,
      reviewer: reviewer.reviewer, reviewer_agent_id: reviewer.agent_id,
      reviewer_version_id: reviewer.version_id, reviewer_version_no: reviewer.version_no,
      review_baseline_version_id: reviewer.baseline_version_id, review_baseline_version_no: reviewer.baseline_version_no,
      state: "pending", verdict: null, reason: reviewer.reason, evidence: [], error: null,
      takeover: reviewer.state === "takeover",
    };
    if (reviewer.state === "pending") {
      const pending: ReviewDecision = { ...base, state: "pending", verdict: "pending" };
      const applied = await applyScheduledEntryReview(db, entry, { status: "review_required" });
      const decision = applied ? pending : sourceChangedDecision(pending);
      decisions.push(decision);
      await writeReviewResultLocked(db, { run_id: runId, business_key: businessKey, decision });
      continue;
    }
    // 冻结当日事实：缺目标日行情就记待核，不拿旧证据凑结论、也不调模型。
    const facts = await loadPoolReviewFacts(db, options.date, entry.instrument_code);
    if (facts.length === 0) {
      const missing: ReviewDecision = {
        ...base, state: "pending", verdict: "pending",
        reason: `缺 ${options.date} 当日行情事实，无法核对失效条件`, evidence: [],
      };
      const applied = await applyScheduledEntryReview(db, entry, { status: "review_required" });
      const decision = applied ? missing : sourceChangedDecision(missing);
      decisions.push(decision);
      await writeReviewResultLocked(db, { run_id: runId, business_key: businessKey, decision });
      continue;
    }
    try {
      const output = await executor({
        date: options.date, entry, facts,
        // 运行上下文：联网查证与计量按本次 run + 该来源的分支归集
        run: { run_id: runId!, branch_id: entry.id, attempt: null },
        reviewer: {
          agent_id: reviewer.agent_id!, version_id: reviewer.version_id!, version_no: reviewer.version_no!,
          model_id: reviewer.model_id,
          tools: reviewer.tools, model_snapshot: reviewer.model_snapshot,
          prompt_content: reviewer.prompt_content,
        },
      });
      const verdict = output.verdict;
      const decision: ReviewDecision = {
        ...base, state: "success", verdict,
        reason: output.reason, evidence: output.evidence.slice(0, 20),
        web_evidence: output.web_evidence ?? null, error: null,
      };
      const applied = await applyScheduledEntryReview(db, entry, {
        status: verdict === "invalidated" ? "invalidated" : verdict === "pending" ? "review_required" : "active",
        review_owner: reviewer.reviewer === "main_agent" ? "main_agent" : entry.review_owner,
        reviewed_by_agent_id: reviewer.agent_id,
        invalidated_by_ref: verdict === "invalidated" ? `review:${runId}:${reviewer.version_id}` : entry.invalidated_by_ref,
        invalidated_reason: verdict === "invalidated" ? output.reason.slice(0, 500) : entry.invalidated_reason,
      });
      const recorded = applied ? decision : sourceChangedDecision(decision);
      decisions.push(recorded);
      await writeReviewResultLocked(db, { run_id: runId, business_key: businessKey, decision: recorded });
    } catch (error) {
      const failed: ReviewDecision = {
        ...base, state: "failed", verdict: null, error: (error as Error).message,
      };
      decisions.push(failed);
      await writeReviewResultLocked(db, { run_id: runId, business_key: businessKey, decision: failed });
    }
  }

  const summary: Record<string, number> = { total: decisions.length };
  for (const item of decisions) summary[item.state] = (summary[item.state] ?? 0) + 1;
  const status = reviewRunStatus(summary);
  await db.query("UPDATE job_run SET status = $2, log = $3, finished_at = now() WHERE id = $1::bigint", [
    runId, status,
    `关注池复核 ${options.date}：成功 ${summary.success ?? 0}/${decisions.length}，未应用 ${summary.skipped ?? 0}`,
  ]);
  return { run_id: runId, date: options.date, decisions, summary };
}

/** 只重试失败来源：已成功的来源不重跑、不改写。 */
export async function retryPoolReview(
  db: pg.Pool,
  input: { run_id: string; date: string; executor: PoolReviewExecutor },
): Promise<PoolReviewRun> {
  // 先判只读：只读实例的重试请求直接报 WRITE_READONLY。
  await assertWorkbenchWriteAllowed(db, "plan");
  const { rows } = await db.query<{ artifacts: unknown }>(
    "SELECT artifacts FROM job_run WHERE id = $1::bigint", [input.run_id],
  );
  if (!rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
  const artifact = readPoolReviewArtifact(rows[0].artifacts, `pool_review:${input.date}`);
  const failedIds = [...new Set(
    Object.values(artifact.entries).filter((item) => item.state === "failed").map((item) => item.entry_id),
  )];
  if (failedIds.length === 0) {
    return { run_id: input.run_id, date: input.date, decisions: [], summary: { total: 0, retried: 0 } };
  }
  const rerun = await runPoolReview(db, {
    date: input.date, executor: input.executor, run_id: input.run_id, entry_ids: failedIds,
  });
  return { ...rerun, summary: { ...rerun.summary, retried: failedIds.length } };
}

function summarizeReviewEntries(entries: Record<string, ReviewDecision>): Record<string, number> {
  const summary: Record<string, number> = { total: Object.keys(entries).length };
  for (const item of Object.values(entries)) summary[item.state] = (summary[item.state] ?? 0) + 1;
  return summary;
}

async function settleReviewRun(
  db: pg.Pool, runId: string, date: string, summary: Record<string, number>,
): Promise<void> {
  await db.query("UPDATE job_run SET status = $2, log = $3, finished_at = now() WHERE id = $1::bigint", [
    runId, reviewRunStatus(summary),
    `关注池复核 ${date}：成功 ${summary.success ?? 0}/${summary.total ?? 0}，未应用 ${summary.skipped ?? 0}`,
  ]);
}

/** 运行终态口径：有未应用/待核/失败的都不算全成功。 */
function reviewRunStatus(summary: Record<string, number>): string {
  if (summary.failed) return summary.success ? "partial" : "failed";
  if (summary.pending || summary.skipped) return "partial";
  return "success";
}

/**
 * 调度器再领取：同一目标日复用原复核运行，已成功的来源不重跑，只补失败/待复核/新入池来源。
 * 未就绪或来源失败返回的状态留给 runner 决定是否再领取，这里不改调用的成功语义。
 */
export async function resumePoolReview(
  db: pg.Pool,
  options: { date: string; executor?: PoolReviewExecutor },
): Promise<PoolReviewRun> {
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(options.date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = options.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置复核执行器，拒绝把归属结算当成复核交付");
  const businessKey = `pool_review:${options.date}`;
  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks["workbench_pool_review"];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "关注池复核任务未注册");

  const existing = await db.query<{ run_id: string; artifacts: unknown }>(
    `SELECT id::text AS run_id, artifacts FROM job_run
      WHERE job_id = $1::bigint AND target_date = $2::date AND artifacts @> $3::jsonb
      ORDER BY id DESC LIMIT 1`,
    [taskId, options.date, JSON.stringify([{ kind: POOL_REVIEW_KIND, business_key: businessKey }])],
  );
  const previous = existing.rows[0];
  if (!previous) return runPoolReview(db, { date: options.date, executor });

  const artifact = readPoolReviewArtifact(previous.artifacts, businessKey);
  const current = await db.query<{ id: string }>(
    `SELECT id::text FROM ${POOL_ENTRY_TABLE} WHERE pool = 'attention' AND status <> 'invalidated' ORDER BY id`,
  );
  // 没审过的（含复核后新入池的）也要补：不能只看上次的失败清单。
  // 已成功与被判「未应用」（skipped：来源已被用户改过）都不再反复执行；
  // 只有失败/待核/没审过的来源才补跑。
  const outstanding = current.rows
    .filter((row) => {
      const state = artifact.entries[row.id]?.state;
      return state !== "success" && state !== "skipped";
    })
    .map((row) => row.id);

  if (outstanding.length > 0) {
    await runPoolReview(db, {
      date: options.date, executor, run_id: previous.run_id, entry_ids: outstanding,
    });
  }
  const refreshed = await db.query<{ artifacts: unknown }>(
    "SELECT artifacts FROM job_run WHERE id = $1::bigint", [previous.run_id],
  );
  const latest = readPoolReviewArtifact(refreshed.rows[0]?.artifacts, businessKey);
  const summary = summarizeReviewEntries(latest.entries);
  await settleReviewRun(db, previous.run_id, options.date, summary);
  return { run_id: previous.run_id, date: options.date, decisions: Object.values(latest.entries), summary };
}

/** 用户主动交回：只有原 Agent 可用时才允许切回 source_agent，恢复启用本身不会触发。 */
export async function handoverPoolEntry(
  db: pg.Pool,
  input: { entry_id: string; expected_updated_at?: string },
): Promise<PoolEntryRow> {
  await assertWorkbenchWriteAllowed(db, "plan");
  return inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<PoolEntryRow>(
      `SELECT ${SELECT} FROM ${POOL_ENTRY_TABLE} WHERE id = $1::bigint FOR UPDATE`,
      [input.entry_id],
    );
    const row = rows[0];
    if (!row) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
    if (input.expected_updated_at && row.updated_at !== input.expected_updated_at) {
      throw new ApiError(409, "REVISION_CONFLICT", "该记录已变化，请重新读取后再操作");
    }
    const version = await resolveAgentVersion(client as unknown as pg.Pool, row.agent_id);
    if (!version) throw new ApiError(409, "AGENT_UNAVAILABLE", "原 Agent 不可用，不能交回");
    // 原产出版本不可更改：交回只写“复核基线版本”，复核用基线判断是否改版。
    const updated = await client.query<PoolEntryRow>(
      `UPDATE ${POOL_ENTRY_TABLE}
          SET review_owner = 'source_agent', reviewed_by_agent_id = NULL, status = 'active',
              review_baseline_version_id = $2::bigint, updated_at = now()
        WHERE id = $1::bigint RETURNING ${SELECT}`,
      [input.entry_id, version.agent_version_id],
    );
    return updated.rows[0]!;
  });
}

/* ============================================================================
 * 单来源手动复核（#1226）：发起 → 回读建议 → 用户确认失效。
 * 与每日全池复核共用「解析责任人 + 精确取证 + 逐来源判断」，但不共用自动失效分支：
 * 手动路径只写复核记录，来源状态保持到用户明确确认；独立 manual 运行与业务键，
 * 不被全池续跑/批量重试选中。
 *
 * 并发约定（G1282）：来源行锁只在短事务里持有；执行权由 (run_id, attempt_count)
 * 单调标识，只有 CAS 抢到的那次尝试能结算；模型调用永远在事务与行锁之外。
 * ========================================================================== */

export const POOL_ENTRY_REVIEW_KIND = "pool_entry_review";
/**
 * 持锁协议标记：只有带这个标记的工件才是「执行方持会话锁」的新协议运行。
 * 恢复器据此决定能不能判失主；没有标记的旧行只读，不自动收敛。
 */
export const POOL_ENTRY_REVIEW_LOCK_PROTOCOL = "session-lock-v1";
/** 单来源复核挂在与每日全池复核同一个任务下，用独立 scope_key 与业务键隔离。 */
export const POOL_ENTRY_REVIEW_TASK = "workbench_pool_review";
const ENTRY_REVIEW_ACTIVE_STATUSES = ["queued", "acquiring", "running", "committing"] as const;
const ENTRY_REVIEW_RETRY_STATUSES = ["failed", "partial", "cancelled", "missed"] as const;

type Queryable = { query: pg.Pool["query"] };

export function poolEntryReviewBusinessKey(date: string, entryId: string): string {
  return `${POOL_ENTRY_REVIEW_KIND}:${date}:${entryId}`;
}

/** 运行级范围键：调度器领取显式排除 entry:*，单来源复核不会被当成全池批次。 */
export function poolEntryReviewScopeKey(entryId: string): string {
  return `entry:${entryId}`;
}

export function reviewInvalidatedByRef(runId: string, versionId: string): string {
  return `review:${runId}:${versionId}`;
}

export interface PoolEntryReviewConfirmation {
  at: string;
  run_id: string;
  entry_id: string;
  entry_version_id: string;
  invalidated_by_ref: string;
  reason: string;
}

export interface PoolEntryReviewArtifact {
  kind: typeof POOL_ENTRY_REVIEW_KIND;
  business_key: string;
  entry_id: string;
  instrument_code: string;
  /** 目标交易日（上海）。 */
  date: string;
  /** 执行标识：同一运行内单调递增，只有持有它的尝试能结算。 */
  attempt: number;
  /** 持锁协议标记：新协议运行在结算前一直持有会话锁，恢复器只判这类运行的失主。 */
  lock_protocol: string;
  /** running=已受理未结算；settled=判定已落。 */
  stage: "running" | "settled";
  /** 建议生成时的来源身份：确认时用来判断建议是否仍对应当前来源。 */
  entry_version_id: string;
  entry_updated_at: string;
  /** 复核时刻的原失效条件与入池证据原文：历史回读不拼当前来源条件。 */
  entry_invalidation: string;
  entry_evidence: string;
  /** 本次实际取证的两根日线日期（目标日 + 确切上一开市日）。 */
  facts_dates: string[];
  /** 实际交给模型的两根行情的稳定指纹；同日数据被修订后不再复用旧建议。 */
  facts_fingerprint: string;
  /** 每根行情的来源通道、行情时点与入库抓取时点（market_bar.fetched_at）。 */
  facts_meta: {
    code: string; date: string; channel: string | null;
    bar_time: string | null; source_fetched_at: string | null;
  }[];
  /** 本次真实读取时点（数据库时钟）；未取到行情时为 null。 */
  captured_at: string | null;
  /** 本条来源的复核判定；verdict=invalidated 时只是「建议」，不改来源状态。 */
  decision: ReviewDecision | null;
  /** 用户确认回执；重复确认直接返回这一份，不重复写。 */
  confirmation: PoolEntryReviewConfirmation | null;
}

export function readPoolEntryReviewArtifact(
  artifacts: unknown, entryId: string,
): PoolEntryReviewArtifact | null {
  const list = Array.isArray(artifacts) ? artifacts : [];
  const found = list.find((item): item is PoolEntryReviewArtifact => {
    if (!item || typeof item !== "object") return false;
    const row = item as { kind?: unknown; entry_id?: unknown };
    return row.kind === POOL_ENTRY_REVIEW_KIND && row.entry_id === entryId;
  });
  return found ?? null;
}

/** 兼容早先未写 stage 的工件：有判定即视为已结算。 */
function entryReviewStage(artifact: PoolEntryReviewArtifact): "running" | "settled" {
  if (artifact.stage === "running" || artifact.stage === "settled") return artifact.stage;
  return artifact.decision ? "settled" : "running";
}

/** 失效建议的动作状态：已确认、陈旧、被其它复核失效等要分开，不能只按当前状态猜。 */
export type PoolEntryReviewAction =
  | "pending_confirmation" | "confirmed" | "stale" | "invalidated_elsewhere"
  | "no_action" | "in_flight" | "failed" | "none";

export interface PoolEntryReviewView {
  run_id: string; date: string; status: string;
  entry_id: string; instrument_code: string; instrument_name: string | null;
  entry_status: PoolEntryStatus; entry_version_id: string; entry_updated_at: string;
  /** 当前来源的条件（展示用），与下面「复核时刻的条件」分开。 */
  invalidation: string; evidence: string;
  /** 复核时刻保存的原失效条件与入池证据：历史回读不拼当前来源。 */
  entry_invalidation: string | null; entry_evidence: string | null;
  facts_dates: string[]; captured_at: string | null;
  reviewer_agent_id: string | null; reviewer: string | null;
  decision: ReviewDecision | null;
  confirmation: PoolEntryReviewConfirmation | null;
  action: PoolEntryReviewAction;
}

async function readPoolEntryById(db: Queryable, entryId: string): Promise<PoolEntryRow> {
  if (!/^\d+$/u.test(entryId)) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
  const { rows } = await db.query<PoolEntryRow>(
    `SELECT ${SELECT} FROM ${POOL_ENTRY_TABLE} WHERE id = $1::bigint AND pool = 'attention'`,
    [entryId],
  );
  if (!rows[0]) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
  return rows[0];
}

/** 指定日必须是交易日历里的开市日；日历缺失不能猜成休市。 */
async function assertReviewTradingDay(db: Queryable, date: string): Promise<void> {
  const { rows } = await db.query<{ is_open: boolean }>(
    "SELECT is_open FROM market_trading_day WHERE trade_date = $1::date", [date]);
  if (!rows[0]) throw new ApiError(409, "TRADING_DAY_UNCONFIRMED", "交易日日历未确认该日期，不能发起复核");
  if (!rows[0].is_open) throw new ApiError(400, "NOT_TRADING_DAY", "该日期不是开市日");
}

async function previousOpenDay(db: Queryable, date: string): Promise<string | null> {
  const { rows } = await db.query<{ d: string | null }>(
    "SELECT max(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date",
    [date]);
  return rows[0]?.d ?? null;
}

interface EntryReviewFactRow extends PoolReviewFacts {
  /** 本次取证 SQL 的开始时刻（statement_timestamp，两行同一时刻），不是事务开始时刻。 */
  read_at?: string;
  /** 行情行自带的时间：bar_time 是行情时点，fetched_at 是入库抓取时点。 */
  bar_time?: string | null;
  source_fetched_at?: string | null;
  source_channel?: string | null;
}

/** 指纹只覆盖实际交给模型的字段：任一变化都说明当日依据变了。 */
export function poolEntryFactsFingerprint(facts: PoolReviewFacts[]): string {
  const normalized = facts.map((row) => ({
    code: row.code, date: row.date,
    close: row.close, prev_close: row.prev_close, return_pct: row.return_pct,
  }));
  return crypto.createHash("sha256").update(JSON.stringify(normalized)).digest("hex");
}

function factsMetaOf(facts: EntryReviewFactRow[]): PoolEntryReviewArtifact["facts_meta"] {
  return facts.map((row) => ({
    code: row.code, date: row.date,
    channel: row.source_channel ?? null,
    bar_time: row.bar_time ?? null,
    source_fetched_at: row.source_fetched_at ?? null,
  }));
}

/**
 * 单来源取证：严格取「目标日 + 确切上一开市日」两条日线，两条都在才算就绪。
 * 不复用全池那套「最近两行」，避免拿更早的日线补位。
 */
async function loadPoolEntryReviewFacts(
  db: Queryable, date: string, prevDate: string, instrumentCode: string,
): Promise<EntryReviewFactRow[]> {
  const { rows } = await db.query<EntryReviewFactRow>(
    `SELECT i.code AS code, b.bar_date::text AS date, b.close::float8 AS close,
            b.prev_close::float8 AS prev_close,
            CASE WHEN b.prev_close > 0 THEN round((b.close / b.prev_close - 1) * 10000) / 100 ELSE NULL END AS return_pct,
            b.bar_time::text AS bar_time, b.channel AS source_channel,
            to_char(b.fetched_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS source_fetched_at,
            to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS read_at
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = ANY($2::date[])`,
    [instrumentCode, [date, prevDate]],
  );
  const byDate = new Map(rows.map((row) => [row.date, row]));
  const day = byDate.get(date);
  const prev = byDate.get(prevDate);
  return day && prev ? [day, prev] : [];
}

function buildEntryReviewArtifact(
  entry: PoolEntryRow,
  date: string,
  attempt: number,
  stage: "running" | "settled",
  decision: ReviewDecision | null,
  extra: {
    factsDates?: string[]; capturedAt?: string | null;
    factsFingerprint?: string; factsMeta?: PoolEntryReviewArtifact["facts_meta"];
  } = {},
): PoolEntryReviewArtifact {
  return {
    kind: POOL_ENTRY_REVIEW_KIND,
    business_key: poolEntryReviewBusinessKey(date, entry.id),
    entry_id: entry.id,
    instrument_code: entry.instrument_code,
    date,
    attempt,
    lock_protocol: POOL_ENTRY_REVIEW_LOCK_PROTOCOL,
    stage,
    entry_version_id: entry.agent_version_id,
    entry_updated_at: entry.updated_at,
    entry_invalidation: entry.invalidation,
    entry_evidence: entry.evidence,
    facts_dates: extra.factsDates ?? [],
    facts_fingerprint: extra.factsFingerprint ?? "",
    facts_meta: extra.factsMeta ?? [],
    captured_at: extra.capturedAt ?? null,
    decision,
    confirmation: null,
  };
}

/**
 * 同日成功建议只在来源版本、更新时间、责任身份与实际依据版本都没变时才复用；
 * 变了就保留旧号可读、另起一次，避免把旧建议当成当前成功结果。
 */
function entryReviewReusable(
  artifact: PoolEntryReviewArtifact,
  entry: PoolEntryRow,
  date: string,
  reviewer: ResolvedReviewer | null,
  facts: PoolReviewFacts[],
): boolean {
  if (!artifact.decision || artifact.decision.state !== "success") return false;
  if (entryReviewStage(artifact) !== "settled") return false;
  if (artifact.date !== date) return false;
  // 旧工件没有指纹时不能推定依据相同，宁可重新受理。
  if (!artifact.facts_fingerprint || artifact.facts_fingerprint !== poolEntryFactsFingerprint(facts)) return false;
  if (artifact.entry_version_id !== entry.agent_version_id) return false;
  if (artifact.entry_updated_at !== entry.updated_at) return false;
  // 复核基线：没交回过时就是原产出版本，不能直接拿可空的 review_baseline_version_id 比较。
  const baseline = entry.review_baseline_version_id ?? entry.agent_version_id;
  if ((artifact.decision.review_baseline_version_id ?? null) !== baseline) return false;
  if (reviewer) {
    if (artifact.decision.reviewer !== reviewer.reviewer) return false;
    if (artifact.decision.reviewer_agent_id !== reviewer.agent_id) return false;
    if (artifact.decision.reviewer_version_id !== reviewer.version_id) return false;
  }
  return true;
}

interface EntryReviewClaim {
  kind: "in_flight" | "reused" | "execute";
  run_id: string;
  entry: PoolEntryRow | null;
  /** 本次执行代次：记录在工件内、单调递增，与 job_run.attempt_count 解耦（旧协议上限仍是 2）。 */
  generation: number;
  decision: ReviewDecision | null;
  facts: EntryReviewFactRow[];
  factsReadAt: string | null;
  /** 本次核对用的上一开市日（缺行情时用来如实说明找的是哪一天）。 */
  prevDate: string | null;
  /** execute 时移交的执行权：持 session lock 的连接，结算与释放都由执行方负责。 */
  lease: EntryReviewLease | null;
}

/**
 * 执行权租约：连接、运行锁与准入锁一起移交。
 * settle 在该连接上用短事务完成，不再另借连接；finish 必须调用且只生效一次。
 */
export interface EntryReviewLease {
  settle(input: {
    run_id: string; generation: number; date: string;
    state: "success" | "pending" | "failed";
    artifact: PoolEntryReviewArtifact;
  }): Promise<boolean>;
  finish(): Promise<void>;
}

const ENTRY_REVIEW_CLAIM_ROUNDS = 3;
/** 同任务同范围在途唯一的索引名（0234）：只有这条冲突可以按「已在跑」处理。 */
const ACTIVE_SCOPE_INDEX = "job_run_active_scope_unique";

/**
 * 结算：在移交来的连接上用短事务先按 (running + 工件代次) 抢到终态，再合并写回本条工件。
 * 抢不到就不动任何东西；代次写在工件里，不依赖 job_run.attempt_count。
 */
async function settleEntryReviewRunOn(
  client: pg.PoolClient,
  session: BorrowedSession,
  input: {
    run_id: string; generation: number; date: string;
    state: "success" | "pending" | "failed";
    artifact: PoolEntryReviewArtifact;
  },
): Promise<boolean> {
  const status = input.state === "success" ? "success" : input.state === "failed" ? "failed" : "partial";
  const label = input.state === "success" ? "完成" : input.state === "failed" ? "失败" : "待复核";
  await client.query("BEGIN");
  try {
    const guarded = await client.query<{ id: string }>(
      `UPDATE job_run SET status = $3, finished_at = now(), log = $4
        WHERE id = $1::bigint AND status = 'running'
          AND (SELECT max((item->>'attempt')::int) FROM jsonb_array_elements(artifacts) item
                WHERE item->>'kind' = $5) = $2::int
        RETURNING id::text`,
      [input.run_id, input.generation, status, `单来源复核 ${input.date}：${label}`, POOL_ENTRY_REVIEW_KIND],
    );
    if (!guarded.rows[0]) {
      await client.query("ROLLBACK");
      return false;
    }
    const current = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint", [input.run_id]);
    const list = replaceArtifact(current.rows[0]?.artifacts, input.artifact);
    await client.query("UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
      [input.run_id, JSON.stringify(list)]);
    await client.query("COMMIT");
    return true;
  } catch (error) {
    await rollbackSession(client, session);
    throw error;
  }
}

/**
 * 领取执行权：短事务锁来源行 → 按 job_id + scope_key 找在途 → 同日成功且依据未变则复用
 * → 抢 P1 准入位（全系统同时只允许一条长期占用连接的手动复核）→ 同号按工件代次重入或新建
 * → 在同一连接上取运行锁，提交后把这条连接连同两把锁移交执行方。
 *
 * 全程不在持有连接时再向同一个池申请第二条连接：行锁随 COMMIT 释放，连接只多占一条且全局限一条。
 */
async function claimEntryReviewExecution(
  db: pg.Pool,
  input: {
    entry_id: string; date: string; expected_updated_at?: string;
    /** 受理前解析到的责任人：只用于判断同日成功建议能否复用。 */
    reviewer: ResolvedReviewer | null;
  },
): Promise<EntryReviewClaim> {
  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks[POOL_ENTRY_REVIEW_TASK];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "关注池复核任务未注册");
  const scopeKey = poolEntryReviewScopeKey(input.entry_id);
  const session = wrapBorrowedClient(await db.connect());
  const client = session.client;
  let handedOver = false;
  let slot: SessionLock | null = null;
  let runLock: SessionLock | null = null;
  // 只解锁，不决定归还：是否销毁由 session 这唯一出口按“可信/不可信”决定。
  const releaseLocks = async (): Promise<void> => {
    const locks = [runLock, slot];
    runLock = null;
    slot = null;
    for (const lock of locks) await unlockSessionLock(lock, session);
  };
  const leaseOf = (): EntryReviewLease => {
    const locks = [runLock!, slot!];
    runLock = null;
    slot = null;
    handedOver = true;
    let finished = false;
    return {
      settle: (settleInput) => settleEntryReviewRunOn(client, session, settleInput),
      async finish() {
        if (finished) return;
        finished = true;
        for (const lock of locks) await unlockSessionLock(lock, session);
        session.dispose();
      },
    };
  };
  const activeRunOf = async (): Promise<string | null> => {
    const { rows } = await client.query<{ run_id: string }>(
      `SELECT id::text AS run_id FROM job_run
        WHERE job_id = $1::bigint AND scope_key = $2 AND status = ANY($3::text[])
        ORDER BY id DESC LIMIT 1`,
      [taskId, scopeKey, [...ENTRY_REVIEW_ACTIVE_STATUSES]],
    );
    return rows[0]?.run_id ?? null;
  };
  const waiting = (runId: string): EntryReviewClaim => ({
    kind: "in_flight", run_id: runId, entry: null, generation: 0, decision: null,
    facts: [], factsReadAt: null, prevDate: null, lease: null,
  });
  try {
    for (let round = 1; round <= ENTRY_REVIEW_CLAIM_ROUNDS; round += 1) {
      await client.query("BEGIN");
      try {
        const locked = await client.query<PoolEntryRow>(
          `SELECT ${SELECT} FROM ${POOL_ENTRY_TABLE}
            WHERE id = $1::bigint AND pool = 'attention' FOR UPDATE`,
          [input.entry_id],
        );
        const entry = locked.rows[0];
        if (!entry) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
        if (entry.status === "invalidated") throw new ApiError(409, "ALREADY_INVALIDATED", "该来源已失效，不再发起复核");
        if (input.expected_updated_at && entry.updated_at !== input.expected_updated_at) {
          throw new ApiError(409, "REVISION_CONFLICT", "该来源已变化，请刷新后重试");
        }
        await assertReviewTradingDay(client, input.date);

        const inFlight = await activeRunOf();
        if (inFlight) {
          await client.query("COMMIT");
          return waiting(inFlight);
        }

        // 依据只在本事务里读一次：既用于复用判断，也原样交给模型并据此生成指纹。
        const prevDate = await previousOpenDay(client, input.date);
        const facts = prevDate
          ? await loadPoolEntryReviewFacts(client, input.date, prevDate, entry.instrument_code)
          : [];
        const factsReadAt = facts[0]?.read_at ?? null;
        const initialExtra = {
          factsDates: facts.map((row) => row.date),
          capturedAt: factsReadAt,
          factsFingerprint: facts.length >= 2 ? poolEntryFactsFingerprint(facts) : "",
          factsMeta: factsMetaOf(facts),
        };

        const latest = await client.query<{ run_id: string; status: string; artifacts: unknown }>(
          `SELECT id::text AS run_id, status, artifacts FROM job_run
            WHERE job_id = $1::bigint AND scope_key = $2 AND target_date = $3::date
            ORDER BY id DESC LIMIT 1`,
          [taskId, scopeKey, input.date],
        );
        const previous = latest.rows[0] ?? null;
        const previousArtifact = previous ? readPoolEntryReviewArtifact(previous.artifacts, entry.id) : null;
        if (previous && previousArtifact
          && entryReviewReusable(previousArtifact, entry, input.date, input.reviewer, facts)) {
          await client.query("COMMIT");
          return {
            kind: "reused", run_id: previous.run_id, entry, generation: 0,
            decision: previousArtifact.decision, facts, factsReadAt, prevDate, lease: null,
          };
        }

        // 准入位：不同来源的手动复核全系统同时只允许一条长期占用连接；拿不到就明确报忙，不排队。
        try {
          slot = await tryLockPoolEntryReviewSlot(client);
        } catch (error) {
          // 取锁查询抛错：服务端是否已持锁不明，这条会话不可信。
          session.distrust();
          throw error;
        }
        if (!slot) {
          await client.query("ROLLBACK");
          throw new ApiError(409, "REVIEW_BUSY", "已有另一条来源的复核在进行，请稍后再试");
        }

        let runId: string;
        let generation: number;
        if (previous && (ENTRY_REVIEW_RETRY_STATUSES as readonly string[]).includes(previous.status)) {
          // 同号重入：只认状态与工件代次，不碰 job_run.attempt_count（旧协议 0..2 的上限保持原意）。
          generation = Math.max(previousArtifact?.attempt ?? 0, 0) + 1;
          const claimed = await client.query<{ id: string }>(
            `UPDATE job_run
                SET status = 'running', started_at = now(), finished_at = NULL, log = ''
              WHERE id = $1::bigint AND job_id = $2::bigint AND scope_key = $3 AND status = $4
              RETURNING id::text`,
            [previous.run_id, taskId, scopeKey, previous.status],
          );
          if (!claimed.rows[0]) {
            const winner = await activeRunOf();
            await client.query("COMMIT");
            await releaseLocks();
            return waiting(winner ?? previous.run_id);
          }
          runId = previous.run_id;
        } else {
          generation = 1;
          const created = await client.query<{ id: string }>(
            `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, scope_key, created_at)
             VALUES ($1::bigint, $2::date, 'manual', 'running', 1, $3::jsonb, '[]'::jsonb, '', now(), $4, now())
             RETURNING id::text`,
            [
              taskId, input.date,
              JSON.stringify([buildEntryReviewArtifact(entry, input.date, generation, "running", null, initialExtra)]),
              scopeKey,
            ],
          );
          runId = created.rows[0]!.id;
        }

        // 运行对外可见前就在同一条连接上取会话锁；取不到说明别人正在跑这条运行。
        try {
          runLock = await tryLockAnalysisRunOnClient(client, runId);
        } catch (error) {
          session.distrust();
          throw error;
        }
        if (!runLock) {
          await rollbackSession(client, session);
          await releaseLocks();
          return waiting(runId);
        }
        if (generation > 1) {
          const running = buildEntryReviewArtifact(entry, input.date, generation, "running", null, initialExtra);
          await client.query("UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
            [runId, JSON.stringify([running])]);
        }
        await client.query("COMMIT");
        return {
          kind: "execute", run_id: runId, entry, generation,
          decision: null, facts, factsReadAt, prevDate, lease: leaseOf(),
        };
      } catch (error) {
        await rollbackSession(client, session);
        await releaseLocks();
        // 会话状态不可信（取锁结果未知/解锁未明确成功/回滚失败）：交给唯一出口销毁，
        // 不再在这条连接上查询，也不覆盖原始失败信息。
        if (!session.isTrusted()) throw error;
        const failure = error as { code?: string; constraint?: string };
        // 只吞「同任务同范围在途唯一」这一条约束；缺名或别的唯一冲突照旧走真实错误路径。
        if (failure.code !== "23505" || failure.constraint !== ACTIVE_SCOPE_INDEX) throw error;
        // 已回滚的连接可以继续查询：只按活动 scope 读赢家；赢家已经结束就重新判定复用/重入。
        const winner = await activeRunOf();
        if (winner) return waiting(winner);
      }
    }
    throw new ApiError(409, "REVIEW_CLAIM_CONFLICT", "该来源的复核受理冲突，请稍后重试");
  } finally {
    if (!handedOver) {
      await releaseLocks();
      session.dispose();
    }
  }
}

export interface PoolEntryReviewRun {
  run_id: string;
  date: string;
  entry_id: string;
  state: "success" | "pending" | "failed" | "in_flight" | "reused";
  decision: ReviewDecision | null;
  reused: boolean;
  in_flight: boolean;
}

function baseReviewDecision(
  entry: PoolEntryRow, reviewer: ResolvedReviewer | null, reason: string | null,
): ReviewDecision {
  return {
    entry_id: entry.id, instrument_code: entry.instrument_code,
    reviewer: reviewer?.reviewer ?? "none",
    reviewer_agent_id: reviewer?.agent_id ?? null,
    reviewer_version_id: reviewer?.version_id ?? null,
    reviewer_version_no: reviewer?.version_no ?? null,
    review_baseline_version_id: reviewer?.baseline_version_id ?? entry.review_baseline_version_id ?? entry.agent_version_id,
    review_baseline_version_no: reviewer?.baseline_version_no ?? null,
    state: "pending", takeover: reviewer?.state === "takeover",
    verdict: null, reason, evidence: [], error: null,
  };
}

/**
 * 发起单来源复核：只复核当前来源。在途直接回原号，同日同依据成功直接回读，
 * 失败/待核按同一运行号的新代次重入，绝不重复调用模型。
 * 模型调用在事务与来源行锁之外；执行期间只持「一条连接 + 运行锁 + 准入锁」，结算也用这条连接。
 */
export async function reviewPoolEntry(
  db: pg.Pool,
  input: { entry_id: string; date?: string; expected_updated_at?: string; executor: PoolReviewExecutor },
): Promise<PoolEntryReviewRun> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const date = input.date ?? shanghaiDate(new Date());
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  if (!/^\d+$/u.test(input.entry_id)) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");

  // 受理前先解析一次责任人与基线，只用于判断同日结果能否复用（真正的复核仍按受理后的解析结果）。
  const previewEntry = await readPoolEntryById(db, input.entry_id);
  const previewReviewer = await resolveReviewer(db, previewEntry, await mainAgentStatus(db));
  const claim = await claimEntryReviewExecution(db, {
    entry_id: input.entry_id, date, expected_updated_at: input.expected_updated_at,
    reviewer: previewReviewer,
  });
  if (claim.kind === "in_flight") {
    return { run_id: claim.run_id, date, entry_id: input.entry_id, state: "in_flight", decision: null, reused: false, in_flight: true };
  }
  if (claim.kind === "reused") {
    return { run_id: claim.run_id, date, entry_id: input.entry_id, state: "reused", decision: claim.decision, reused: true, in_flight: false };
  }

  const entry = claim.entry!;
  const runId = claim.run_id;
  const facts = claim.facts;
  const lease = claim.lease!;
  let reviewer: ResolvedReviewer | null = null;
  let decision: ReviewDecision = baseReviewDecision(entry, null, null);
  let state: "success" | "pending" | "failed" = "failed";
  try {
    const main = await mainAgentStatus(db);
    reviewer = await resolveReviewer(db, entry, main);
    const base = baseReviewDecision(entry, reviewer, reviewer.reason);
    if (reviewer.state === "pending") {
      decision = { ...base, reason: reviewer.reason || "无可用责任 Agent，待复核" };
      state = "pending";
    } else if (facts.length < 2) {
      decision = {
        ...base,
        reason: `缺 ${date} 或上一开市日 ${claim.prevDate ?? "（日历未确认）"} 的日线，无法核对失效条件；未调用模型`,
      };
      state = "pending";
    } else {
      const output = await input.executor({
        date, entry, facts,
        run: { run_id: runId, branch_id: entry.id, attempt: claim.generation },
        reviewer: {
          agent_id: reviewer.agent_id!, version_id: reviewer.version_id!, version_no: reviewer.version_no!,
          model_id: reviewer.model_id,
          tools: reviewer.tools, model_snapshot: reviewer.model_snapshot,
          prompt_content: reviewer.prompt_content,
        },
      });
      decision = {
        ...base, state: "success", verdict: output.verdict,
        reason: output.reason, evidence: output.evidence.slice(0, 20),
        web_evidence: output.web_evidence ?? null, error: null,
      };
      state = "success";
    }
  } catch (error) {
    decision = {
      ...baseReviewDecision(entry, reviewer, null),
      state: "failed", reason: null, error: (error as Error).message,
    };
    state = "failed";
  }

  const artifact = buildEntryReviewArtifact(entry, date, claim.generation, "settled", decision, {
    factsDates: facts.map((row) => row.date),
    capturedAt: claim.factsReadAt,
    factsFingerprint: facts.length >= 2 ? poolEntryFactsFingerprint(facts) : "",
    factsMeta: factsMetaOf(facts),
  });
  let settled = false;
  try {
    settled = await lease.settle({
      run_id: runId, generation: claim.generation, date, state, artifact,
    });
  } finally {
    // 结算完成（或结算失败）后释放锁与连接：恢复端据此判断执行方已退出。
    await lease.finish();
  }
  if (!settled) {
    // 执行权已被回收（服务重启收敛 / 同号被重新领取）：不覆盖工件与终态，也不谎报成功。
    const lost: ReviewDecision = {
      ...baseReviewDecision(entry, null, "本次执行权已被回收，判定未写入"),
      state: "failed", error: "EXECUTION_LOST",
    };
    return { run_id: runId, date, entry_id: entry.id, state: "failed", decision: lost, reused: false, in_flight: false };
  }
  return { run_id: runId, date, entry_id: entry.id, state, decision, reused: false, in_flight: false };
}

/** 动作状态：已确认/陈旧/被其它复核失效分开，只按真实产物与当前来源判断。 */
export function deriveEntryReviewAction(input: {
  runStatus: string | null;
  artifact: PoolEntryReviewArtifact | null;
  entry: { status: PoolEntryStatus; updated_at: string; agent_version_id: string; invalidated_by_ref?: string | null };
  /** 原运行号：判断当前失效是否正是本建议写入的结果。 */
  runId?: string | null;
}): PoolEntryReviewAction {
  const { runStatus, artifact, entry } = input;
  if (!runStatus || !artifact) return "none";
  if ((ENTRY_REVIEW_ACTIVE_STATUSES as readonly string[]).includes(runStatus)) return "in_flight";
  if (artifact.confirmation) return "confirmed";
  // 已受理未结算（服务中断/执行权被回收）：没有可确认的建议，不能当成成功。
  if (entryReviewStage(artifact) !== "settled") return "failed";
  if (!artifact.decision) return "failed";
  if (artifact.decision.state === "failed") return "failed";
  if (artifact.decision.state !== "success") return "no_action";
  if (artifact.decision.verdict !== "invalidated") return "no_action";
  if (entry.status === "invalidated") {
    const ownRef = input.runId
      ? reviewInvalidatedByRef(input.runId, artifact.entry_version_id)
      : null;
    // 同一建议的失效：回执缺失也仍然是「已确认」；其余是定时复核或另一次操作写入的。
    return ownRef && entry.invalidated_by_ref === ownRef ? "confirmed" : "invalidated_elsewhere";
  }
  const sameVersion = entry.agent_version_id === artifact.entry_version_id;
  const sameRow = entry.updated_at === artifact.entry_updated_at;
  return sameVersion && sameRow ? "pending_confirmation" : "stale";
}

/** 确认前阻塞检查：只认同一来源、同版本、已结算成功的失效建议。 */
export type EntryReviewConfirmBlocker = "ok" | "already_invalidated" | "not_suggestion" | "stale";

export function entryReviewConfirmBlocker(
  entry: { status: PoolEntryStatus; updated_at: string; agent_version_id: string },
  artifact: PoolEntryReviewArtifact,
): EntryReviewConfirmBlocker {
  if (entry.status === "invalidated") return "already_invalidated";
  if (entryReviewStage(artifact) !== "settled" || !artifact.decision) return "not_suggestion";
  if (artifact.decision.state !== "success" || artifact.decision.verdict !== "invalidated") return "not_suggestion";
  if (entry.agent_version_id !== artifact.entry_version_id || entry.updated_at !== artifact.entry_updated_at) return "stale";
  return "ok";
}

/**
 * 回读建议：指定原号时严格校验运行与来源归属，不匹配不回落。
 * 历史条件取自保存的工件，不拼当前来源字段。
 */
export async function readPoolEntryReview(
  db: pg.Pool,
  input: { entry_id: string; run_id?: string },
): Promise<PoolEntryReviewView> {
  const entry = await readPoolEntryById(db, input.entry_id);
  let run: { run_id: string; status: string; artifacts: unknown } | null = null;
  let scopedOnly = false;
  if (input.run_id) {
    if (!/^\d+$/u.test(input.run_id)) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
    const { rows } = await db.query<{
      run_id: string; status: string; artifacts: unknown;
      trigger_kind: string | null; scope_key: string | null; job_code: string | null;
    }>(
      `SELECT r.id::text AS run_id, r.status, r.artifacts, r.trigger_kind, r.scope_key, d.code AS job_code
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE r.id = $1::bigint`,
      [input.run_id],
    );
    const row = rows[0];
    if (!row) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
    run = { run_id: row.run_id, status: row.status, artifacts: row.artifacts };
    if (!readPoolEntryReviewArtifact(row.artifacts, entry.id)) {
      // 老行可能还没有工件：只按真实任务码 + manual + 精确 scope 认作在途，不允许确认。
      const scopedActive = row.job_code === POOL_ENTRY_REVIEW_TASK
        && row.trigger_kind === "manual"
        && row.scope_key === poolEntryReviewScopeKey(entry.id)
        && (ENTRY_REVIEW_ACTIVE_STATUSES as readonly string[]).includes(row.status);
      if (!scopedActive) throw new ApiError(409, "RUN_SOURCE_MISMATCH", "该运行不属于所选来源");
      scopedOnly = true;
    }
  } else {
    const { rows } = await db.query<{ run_id: string; status: string; artifacts: unknown }>(
      `SELECT id::text AS run_id, status, artifacts FROM job_run
        WHERE artifacts @> $1::jsonb ORDER BY id DESC LIMIT 1`,
      [JSON.stringify([{ kind: POOL_ENTRY_REVIEW_KIND, entry_id: entry.id }])],
    );
    run = rows[0] ?? null;
  }
  const artifact = run ? readPoolEntryReviewArtifact(run.artifacts, entry.id) : null;
  const { rows: nameRows } = await db.query<{ name: string }>(
    "SELECT name FROM market_instrument WHERE code = $1 LIMIT 1", [entry.instrument_code]);
  const decision = artifact?.decision ?? null;
  // 无工件但确认是本来源的在途运行：明确报「复核中」，既不虚构建议，也不当作来源不匹配。
  const action: PoolEntryReviewAction = scopedOnly
    ? "in_flight"
    : deriveEntryReviewAction({
      runStatus: run?.status ?? null, artifact, entry, runId: run?.run_id ?? null,
    });

  return {
    run_id: run?.run_id ?? "", date: artifact?.date ?? "", status: run?.status ?? "",
    entry_id: entry.id, instrument_code: entry.instrument_code,
    instrument_name: nameRows[0]?.name ?? null,
    entry_status: entry.status, entry_version_id: entry.agent_version_id,
    entry_updated_at: entry.updated_at, invalidation: entry.invalidation, evidence: entry.evidence,
    entry_invalidation: artifact?.entry_invalidation ?? null,
    entry_evidence: artifact?.entry_evidence ?? null,
    facts_dates: artifact?.facts_dates ?? [], captured_at: artifact?.captured_at ?? null,
    reviewer_agent_id: decision?.reviewer_agent_id ?? null, reviewer: decision?.reviewer ?? null,
    decision, confirmation: artifact?.confirmation ?? null, action,
  };
}

export interface PoolEntryConfirmationResult {
  entry: PoolEntryRow;
  confirmation: PoolEntryReviewConfirmation;
  idempotent: boolean;
}

/**
 * 用户确认失效：只认服务端已保存、同来源、同版本、已成功结算的「手动失效建议」。
 * 同一事务按固定顺序锁来源行与运行行 → 校验 → 只改这一条 → 写回执；重复确认返回原回执。
 */
export async function confirmPoolEntryInvalidation(
  db: pg.Pool,
  input: { entry_id: string; run_id: string; expected_updated_at?: string },
): Promise<PoolEntryConfirmationResult> {
  await assertWorkbenchWriteAllowed(db, "plan");
  if (!/^\d+$/u.test(input.entry_id)) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
  if (!/^\d+$/u.test(input.run_id)) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
  return inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<PoolEntryRow>(
      `SELECT ${SELECT} FROM ${POOL_ENTRY_TABLE}
        WHERE id = $1::bigint AND pool = 'attention' FOR UPDATE`,
      [input.entry_id],
    );
    const entry = rows[0];
    if (!entry) throw new ApiError(404, "POOL_ENTRY_NOT_FOUND", "入池记录不存在");
    const run = await client.query<{ artifacts: unknown; status: string }>(
      "SELECT artifacts, status FROM job_run WHERE id = $1::bigint FOR UPDATE", [input.run_id]);
    if (!run.rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "复核运行不存在");
    const artifact = readPoolEntryReviewArtifact(run.rows[0].artifacts, entry.id);
    if (!artifact) throw new ApiError(409, "RUN_SOURCE_MISMATCH", "该运行不属于所选来源");
    if (artifact.confirmation) {
      return { entry, confirmation: artifact.confirmation, idempotent: true };
    }
    // 只认已成功结算的建议：判定还在跑或结算失败时，不能拿半成品去失效来源。
    if (entryReviewStage(artifact) !== "settled" || run.rows[0].status !== "success") {
      throw new ApiError(409, "RUN_NOT_SETTLED", "该建议尚未成功结算，不能确认");
    }
    const decision = artifact.decision;
    const blocker = entryReviewConfirmBlocker(entry, artifact);
    if (blocker === "already_invalidated") {
      if (entry.invalidated_by_ref === reviewInvalidatedByRef(input.run_id, artifact.entry_version_id)) {
        // 回执缺失但状态已是本建议写入的结果：补回执，仍按幂等返回。
        const confirmation = buildConfirmation(input.run_id, entry, artifact);
        artifact.confirmation = confirmation;
        await client.query("UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
          [input.run_id, JSON.stringify(replaceArtifact(run.rows[0].artifacts, artifact))]);
        return { entry, confirmation, idempotent: true };
      }
      throw new ApiError(409, "ALREADY_INVALIDATED", "该来源已失效，不能再用旧建议确认");
    }
    if (blocker === "not_suggestion") {
      throw new ApiError(409, "NOT_INVALIDATION_SUGGESTION", "该建议不是成功的失效建议，不能确认");
    }
    if (blocker === "stale") {
      throw new ApiError(409, "REVISION_CONFLICT", "该来源在复核后已更新，旧建议不能确认");
    }
    if (input.expected_updated_at && entry.updated_at !== input.expected_updated_at) {
      throw new ApiError(409, "REVISION_CONFLICT", "该来源已变化，请刷新后重新核对");
    }
    const reason = (decision?.reason ?? "手动复核建议失效").slice(0, 500);
    const invalidatedByRef = reviewInvalidatedByRef(input.run_id, artifact.entry_version_id);
    const updated = await client.query<PoolEntryRow>(
      `UPDATE ${POOL_ENTRY_TABLE}
          SET status = 'invalidated', invalidated_reason = $2, invalidated_by_ref = $3,
              last_reviewed_at = now(), reviewed_by_agent_id = $4::bigint, updated_at = now()
        WHERE id = $1::bigint AND updated_at = $5::timestamptz AND status = $6
        RETURNING ${SELECT}`,
      [entry.id, reason, invalidatedByRef, decision?.reviewer_agent_id ?? null, entry.updated_at, entry.status],
    );
    if (!updated.rows[0]) {
      throw new ApiError(409, "REVISION_CONFLICT", "该来源已变化，请刷新后重新核对");
    }
    const confirmation: PoolEntryReviewConfirmation = {
      at: new Date().toISOString(), run_id: input.run_id, entry_id: entry.id,
      entry_version_id: artifact.entry_version_id, invalidated_by_ref: invalidatedByRef, reason,
    };
    artifact.confirmation = confirmation;
    await client.query("UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
      [input.run_id, JSON.stringify(replaceArtifact(run.rows[0].artifacts, artifact))]);
    return { entry: updated.rows[0], confirmation, idempotent: false };
  });
}

function buildConfirmation(
  runId: string, entry: PoolEntryRow, artifact: PoolEntryReviewArtifact,
): PoolEntryReviewConfirmation {
  return {
    at: new Date().toISOString(), run_id: runId, entry_id: entry.id,
    entry_version_id: artifact.entry_version_id,
    invalidated_by_ref: reviewInvalidatedByRef(runId, artifact.entry_version_id),
    reason: (artifact.decision?.reason ?? "手动复核建议失效").slice(0, 500),
  };
}

function replaceArtifact(artifacts: unknown, next: PoolEntryReviewArtifact): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const index = list.findIndex((item) => {
    if (!item || typeof item !== "object") return false;
    const row = item as { kind?: unknown; entry_id?: unknown };
    return row.kind === POOL_ENTRY_REVIEW_KIND && row.entry_id === next.entry_id;
  });
  if (index >= 0) list[index] = next; else list.push(next);
  return list;
}

// 热更新自检：2026-12-07T05:37:33Z（仅注释，不改行为）
