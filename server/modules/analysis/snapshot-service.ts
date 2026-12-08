// 不可变冻结快照：每次运行只冻一份，重试直接回读，绝不重新查库覆盖。
// 并发首冻用 job_run 行锁串行化；后来者读到已存在那份直接返回。
// 指纹覆盖整份快照（头 + 各段 payload 指纹），晚到数据改不了一份已冻结的事实。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";
import type { Db } from "../../scheduler/types.js";
import { payloadSha256 } from "./data-acquirer.js";
import type {
  AnalysisDomain, FrozenPart, FrozenSnapshot, SessionPhase, SnapshotPartInput,
} from "./types.js";

export interface FreezeSnapshotInput {
  runId: string;
  domain: AnalysisDomain;
  tradeDate: string;
  forDate: string;
  sessionPhase: SessionPhase;
  asOf: Date;
  parts: SnapshotPartInput[];
  gaps: string[];
  coverage?: Record<string, unknown>;
  complete?: boolean;
  /** 领取代次：只有当前代次能绑定冻结头，旧尝试回滚。 */
  attempt?: number;
}

/** 指纹：段按 part_key 排序后与头信息一起算，段内容由各行 payload_sha256 代表。 */
export function snapshotDigest(input: {
  domain: AnalysisDomain;
  tradeDate: string;
  forDate: string;
  sessionPhase: SessionPhase;
  asOf: string | Date;
  parts: Array<{ partKey: string; payloadSha256: string }>;
}): string {
  const asOf = input.asOf instanceof Date ? input.asOf.toISOString() : new Date(input.asOf).toISOString();
  const parts = [...input.parts]
    .sort((a, b) => a.partKey.localeCompare(b.partKey))
    .map((part) => ({ k: part.partKey, s: part.payloadSha256 }));
  return crypto.createHash("sha256").update(JSON.stringify({
    domain: input.domain, trade_date: input.tradeDate, for_date: input.forDate,
    session_phase: input.sessionPhase, as_of: asOf, parts,
  })).digest("hex");
}

interface SnapshotRow {
  id: string;
  run_id: string;
  domain: AnalysisDomain;
  trade_date: string;
  for_date: string;
  session_phase: SessionPhase;
  as_of: string;
  captured_at: string;
  complete: boolean;
  coverage_json: Record<string, unknown> | null;
  gaps_json: string[] | null;
  digest_sha256: string;
}

interface PartRow {
  id: string;
  part_key: string;
  data_source: FrozenPart["dataSource"];
  source_cache_id: string | null;
  as_of: string;
  row_count: number;
  payload_json: unknown;
  payload_sha256: string;
  algo_version: string;
  fetched_at: string | null;
}

const HEADER_COLUMNS = `id::text, run_id::text, domain, trade_date::text, for_date::text,
  session_phase, as_of, captured_at, complete, coverage_json, gaps_json, digest_sha256`;

function toSnapshot(row: SnapshotRow, parts: PartRow[]): FrozenSnapshot {
  return {
    id: Number(row.id),
    runId: row.run_id,
    domain: row.domain,
    tradeDate: row.trade_date,
    forDate: row.for_date,
    sessionPhase: row.session_phase,
    asOf: new Date(row.as_of).toISOString(),
    capturedAt: new Date(row.captured_at).toISOString(),
    complete: row.complete,
    coverage: row.coverage_json ?? {},
    gaps: row.gaps_json ?? [],
    digest: row.digest_sha256,
    parts: parts.map((part) => ({
      id: Number(part.id),
      partKey: part.part_key,
      dataSource: part.data_source,
      sourceCacheId: part.source_cache_id === null ? null : Number(part.source_cache_id),
      asOf: new Date(part.as_of).toISOString(),
      rowCount: part.row_count,
      payload: part.payload_json,
      payloadSha256: part.payload_sha256,
      algoVersion: part.algo_version ?? "",
      fetchedAt: part.fetched_at ? new Date(part.fetched_at).toISOString() : null,
    })),
  };
}

async function loadSnapshot(db: Db, where: string, params: unknown[]): Promise<FrozenSnapshot | null> {
  const { rows } = await db.query<SnapshotRow>(
    `SELECT ${HEADER_COLUMNS} FROM analysis_snapshot WHERE ${where}`, params);
  const header = rows[0];
  if (!header) return null;
  const parts = await db.query<PartRow>(
    `SELECT id::text, part_key, data_source, source_cache_id::text, as_of,
            row_count, payload_json, payload_sha256, algo_version, fetched_at
       FROM analysis_snapshot_part WHERE snapshot_id = $1::bigint ORDER BY part_key`,
    [header.id],
  );
  return toSnapshot(header, parts.rows);
}

/**
 * 冻结这次运行的事实。已冻结过就直接返回原快照（重试不重采、不覆盖）。
 */
export async function freezeSnapshot(
  db: TransactionDb,
  input: FreezeSnapshotInput,
): Promise<FrozenSnapshot> {
  return inServiceTransaction(db, async (client) => {
    const run = await client.query<{ snapshot_id: string | null; attempt_count: string; status: string }>(
      "SELECT snapshot_id::text, attempt_count::text, status FROM job_run WHERE id = $1::bigint FOR UPDATE",
      [input.runId]);
    if (run.rows.length === 0) throw new Error(`运行不存在：${input.runId}`);
    // 旧代次不能绑定冻结头：否则被回收的运行会和新尝试抢同一份事实
    if (input.attempt !== undefined && Number(run.rows[0]!.attempt_count) !== input.attempt) {
      throw new Error(`运行 ${input.runId} 的领取代次已变（${run.rows[0]!.attempt_count} ≠ ${input.attempt}），拒绝冻结`);
    }
    // 只有真正在取数/执行的尝试能绑定冻结头：被回收排队的运行不许再冻
    if (input.attempt !== undefined && !["acquiring", "running"].includes(run.rows[0]!.status)) {
      throw new Error(`运行 ${input.runId} 当前状态 ${run.rows[0]!.status}，不是执行阶段，拒绝冻结`);
    }
    const existingId = run.rows[0]!.snapshot_id;
    if (existingId) {
      const existing = await loadSnapshot(client, "id = $1::bigint", [existingId]);
      if (existing) return existing;
      // 头行被删（理论上不该发生）：保持显式失败，不悄悄冻一份新的。
      throw new Error(`运行 ${input.runId} 已绑定快照 ${existingId}，但快照头不存在`);
    }
    const keyed = input.parts.map((part) => ({
      part, partKey: part.partKey, payloadSha256: payloadSha256(part.payload),
    }));
    const digest = snapshotDigest({
      domain: input.domain, tradeDate: input.tradeDate, forDate: input.forDate,
      sessionPhase: input.sessionPhase, asOf: input.asOf, parts: keyed,
    });
    const header = await client.query<SnapshotRow>(
      `INSERT INTO analysis_snapshot
         (run_id, domain, trade_date, for_date, session_phase, as_of,
          complete, coverage_json, gaps_json, digest_sha256)
       VALUES ($1::bigint, $2, $3::date, $4::date, $5, $6::timestamptz, $7, $8::jsonb, $9::jsonb, $10)
       RETURNING ${HEADER_COLUMNS}`,
      [
        input.runId, input.domain, input.tradeDate, input.forDate, input.sessionPhase,
        input.asOf.toISOString(), input.complete !== false,
        JSON.stringify(input.coverage ?? {}), JSON.stringify(input.gaps ?? []), digest,
      ],
    );
    const snapshotId = header.rows[0]!.id;
    const partRows: PartRow[] = [];
    for (const item of keyed) {
      const inserted = await client.query<PartRow>(
        `INSERT INTO analysis_snapshot_part
           (snapshot_id, part_key, data_source, source_cache_id, as_of, row_count,
            payload_json, payload_sha256, algo_version, fetched_at)
         VALUES ($1::bigint, $2, $3, $4::bigint, $5::timestamptz, $6, $7::jsonb, $8, $9, $10::timestamptz)
         RETURNING id::text, part_key, data_source, source_cache_id::text, as_of,
                   row_count, payload_json, payload_sha256, algo_version`,
        [
          snapshotId, item.partKey, item.part.dataSource, item.part.sourceCacheId ?? null,
          (item.part.asOf instanceof Date ? item.part.asOf : new Date(item.part.asOf)).toISOString(),
          item.part.rowCount ?? 0, JSON.stringify(item.part.payload), item.payloadSha256,
          item.part.algoVersion ?? "",
          item.part.fetchedAt ? (item.part.fetchedAt instanceof Date ? item.part.fetchedAt : new Date(item.part.fetchedAt)).toISOString() : null,
        ],
      );
      partRows.push(inserted.rows[0]!);
    }
    await client.query(
      `UPDATE job_run
          SET snapshot_id = $2::bigint,
              analysis_at = $3::timestamptz
        WHERE id = $1::bigint`,
      [input.runId, snapshotId, input.asOf.toISOString()],
    );
    return toSnapshot(header.rows[0]!, partRows);
  });
}

export async function readSnapshot(db: Db, snapshotId: string | number): Promise<FrozenSnapshot | null> {
  return loadSnapshot(db, "id = $1::bigint", [snapshotId]);
}

export async function readSnapshotForRun(db: Db, runId: string): Promise<FrozenSnapshot | null> {
  const { rows } = await db.query<{ snapshot_id: string | null }>(
    "SELECT snapshot_id::text FROM job_run WHERE id = $1::bigint", [runId]);
  const snapshotId = rows[0]?.snapshot_id;
  if (!snapshotId) return null;
  return readSnapshot(db, snapshotId);
}

/** 读接口不重复透出整包：列表/时间线只要摘要，明细按 part 懒加载。 */
export function summarizeSnapshotForRead(snapshot: FrozenSnapshot): Record<string, unknown> {
  return {
    snapshot_id: snapshot.id,
    run_id: snapshot.runId,
    domain: snapshot.domain,
    trade_date: snapshot.tradeDate,
    for_date: snapshot.forDate,
    session_phase: snapshot.sessionPhase,
    as_of: snapshot.asOf,
    captured_at: snapshot.capturedAt,
    complete: snapshot.complete,
    digest: snapshot.digest,
    coverage: snapshot.coverage,
    gaps: snapshot.gaps,
    parts: snapshot.parts.map((part) => ({
      part_key: part.partKey,
      data_source: part.dataSource,
      as_of: part.asOf,
      fetched_at: part.fetchedAt ?? null,
      row_count: part.rowCount,
      payload_sha256: part.payloadSha256,
    })),
  };
}

/** 单段懒加载：按 part_key 取冻结内容，供「查看冻结数据」抽屉审计。 */
export async function readSnapshotPart(
  db: Db,
  snapshotId: string | number,
  partKey: string,
): Promise<FrozenPart | null> {
  const { rows } = await db.query<PartRow & { part_key: string }>(
    `SELECT id::text, part_key, data_source, source_cache_id::text, as_of,
            row_count, payload_json, payload_sha256
       FROM analysis_snapshot_part
      WHERE snapshot_id = $1::bigint AND part_key = $2`,
    [snapshotId, partKey],
  );
  const row = rows[0];
  if (!row) return null;
  return {
    id: Number(row.id),
    partKey: row.part_key,
    dataSource: row.data_source,
    sourceCacheId: row.source_cache_id === null ? null : Number(row.source_cache_id),
    asOf: new Date(row.as_of).toISOString(),
    rowCount: row.row_count,
    payload: row.payload_json,
    payloadSha256: row.payload_sha256,
    algoVersion: row.algo_version ?? "",
  };
}

export type { pg };
