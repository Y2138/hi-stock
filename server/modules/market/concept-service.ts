// 概念板块：独立目录 + 不可变成分快照。旧 market_board 的概念只做单向导入，
// 新写入一律落 market_concept*；历史成分按「入库可得时点 + 截止时间」选最近快照，不用当前成分回填历史。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";

export const CONCEPT_SOURCE = "hithink";
const SHA_RE = /^[0-9a-f]{64}$/u;

export interface ConceptRow {
  id: string;
  source: string;
  source_code: string;
  instrument_id: string;
  code: string;
  name: string;
  status: "active" | "inactive";
  source_updated_at: string | null;
  last_catalog_batch: string | null;
}

export interface ConceptSnapshotRow {
  id: string;
  concept_id: string;
  observed_at: string;
  available_at: string;
  effective_date: string | null;
  content_sha256: string;
  member_count: number;
  revision_no: number;
}

export interface ConceptMemberRow {
  instrument_id: string;
  code: string;
  name: string;
  weight: string | null;
}

/** 目录单向导入：把旧目录里的概念搬进新表，复用标的 ID；(source, source_code) 幂等。 */
export async function importConceptCatalogFromLegacy(
  db: pg.Pool,
  options: { source?: string; batch?: string } = {},
): Promise<{ imported: number; skipped: number }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const source = options.source ?? CONCEPT_SOURCE;
  return inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<{ code: string; name: string; instrument_id: string; source_updated_at: string | null }>(
      `SELECT i.code, i.name, i.id::text AS instrument_id, b.source_updated_at::text AS source_updated_at
         FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.board_type = 'concept' AND b.active
        ORDER BY i.code`,
    );
    let imported = 0;
    let skipped = 0;
    for (const row of rows) {
      const result = await client.query<{ id: string }>(
        `INSERT INTO market_concept (source, source_code, instrument_id, name, source_updated_at, last_catalog_batch)
         VALUES ($1, $2, $3::bigint, $4, $5::timestamptz, $6)
         ON CONFLICT (source, source_code) DO UPDATE
           SET name = EXCLUDED.name,
               source_updated_at = COALESCE(EXCLUDED.source_updated_at, market_concept.source_updated_at),
               last_catalog_batch = COALESCE(EXCLUDED.last_catalog_batch, market_concept.last_catalog_batch),
               updated_at = now()
         RETURNING (xmax = 0) AS inserted`,
        [source, row.code, row.instrument_id, row.name, row.source_updated_at, options.batch ?? null],
      );
      if (result.rows[0]) imported += 1;
      else skipped += 1;
    }
    return { imported, skipped };
  });
}

/** 成分内容校验值：按标的代码排序后拼接，保证同一成分集合得到同一 sha。 */
export function conceptMembersSha(codes: string[]): string {
  const normalized = [...new Set(codes.map((code) => code.trim()).filter(Boolean))].sort();
  return crypto.createHash("sha256").update(normalized.join(",")).digest("hex");
}

export interface PublishSnapshotInput {
  concept_key: { source?: string; source_code: string };
  observed_at: string;
  available_at: string;
  effective_date?: string | null;
  fetch_run_id?: string | null;
  /** 来源明确提供的权重等元数据，可选。 */
  members: Array<{ code: string; weight?: number | null; extra?: Record<string, unknown> }>;
  /** 来源确证「成分已清空」时才传 true；空结果默认不发布，避免把限流/失败当成清空。 */
  allow_empty?: boolean;
  notes?: string;
}

export interface PublishSnapshotResult {
  snapshot_id: string;
  reused: boolean;
  member_count: number;
}

/**
 * 发布一次成分观测：快照与成员同事务写入。
 * 同一概念、同一观测时点、同一内容 → 复用已有快照；内容不同 → 追加新版本（源修订）。
 */
export async function publishConceptSnapshot(
  db: pg.Pool,
  input: PublishSnapshotInput,
): Promise<PublishSnapshotResult> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const source = input.concept_key.source ?? CONCEPT_SOURCE;
  const codes = input.members.map((member) => member.code);
  if (codes.length === 0 && !input.allow_empty) {
    throw new ApiError(409, "EMPTY_MEMBERS_NOT_CONFIRMED", "空成分默认不发布：限流/失败/解析不完整不能当成概念被清空");
  }
  if (!input.observed_at || !input.available_at) {
    throw new ApiError(400, "BAD_REQUEST", "observed_at 与 available_at 必须提供");
  }
  const sha = conceptMembersSha(codes);
  return inServiceTransaction(db, async (client) => {
    const concept = await client.query<{ id: string }>(
      "SELECT id::text FROM market_concept WHERE source = $1 AND source_code = $2",
      [source, input.concept_key.source_code],
    );
    const conceptId = concept.rows[0]?.id;
    if (!conceptId) throw new ApiError(404, "CONCEPT_NOT_FOUND", "概念目录里没有这个来源代码");

    const existing = await client.query<{ id: string; member_count: number }>(
      `SELECT id::text, member_count FROM market_concept_snapshot
        WHERE concept_id = $1::bigint AND observed_at = $2::timestamptz AND content_sha256 = $3`,
      [conceptId, input.observed_at, sha],
    );
    if (existing.rows[0]) {
      return { snapshot_id: existing.rows[0].id, reused: true, member_count: existing.rows[0].member_count };
    }

    const revision = await client.query<{ n: string }>(
      "SELECT (COALESCE(max(revision_no), 0) + 1)::text AS n FROM market_concept_snapshot WHERE concept_id = $1::bigint",
      [conceptId],
    );
    const created = await client.query<{ id: string }>(
      `INSERT INTO market_concept_snapshot
         (concept_id, fetch_run_id, observed_at, available_at, effective_date, content_sha256, member_count, revision_no, notes)
       VALUES ($1::bigint, $2::bigint, $3::timestamptz, $4::timestamptz, $5::date, $6, $7, $8, $9)
       RETURNING id::text`,
      [
        conceptId, input.fetch_run_id ?? null, input.observed_at, input.available_at,
        input.effective_date ?? null, sha, input.members.length, Number(revision.rows[0]!.n),
        input.notes ?? "",
      ],
    );
    const snapshotId = created.rows[0]!.id;
    for (const member of input.members) {
      const instrument = await client.query<{ id: string }>(
        "SELECT id::text FROM market_instrument WHERE code = $1", [member.code.trim()],
      );
      const instrumentId = instrument.rows[0]?.id;
      if (!instrumentId) {
        throw new ApiError(409, "MEMBER_INSTRUMENT_MISSING", `成分 ${member.code} 不在标的目录，先同步标的再发布快照`);
      }
      await client.query(
        `INSERT INTO market_concept_snapshot_member (snapshot_id, member_instrument_id, weight, extra)
         VALUES ($1::bigint, $2::bigint, $3, $4::jsonb)
         ON CONFLICT (snapshot_id, member_instrument_id) DO NOTHING`,
        [snapshotId, instrumentId, member.weight ?? null, JSON.stringify(member.extra ?? {})],
      );
    }
    return { snapshot_id: snapshotId, reused: false, member_count: input.members.length };
  });
}

/** 某概念在截止时点前最近可用的快照（按入库可得时点判定，不看观测时点）。 */
export async function latestConceptSnapshot(
  db: pg.Pool,
  conceptId: string,
  cutoff: string,
): Promise<ConceptSnapshotRow | null> {
  const { rows } = await db.query<ConceptSnapshotRow>(
    `SELECT id::text, concept_id::text, observed_at::text, available_at::text,
            effective_date::text, content_sha256, member_count, revision_no
       FROM market_concept_snapshot
      WHERE concept_id = $1::bigint AND available_at <= $2::timestamptz
      ORDER BY available_at DESC, id DESC LIMIT 1`,
    [conceptId, cutoff],
  );
  return rows[0] ?? null;
}

/** 目录列表：带最近一次快照的可得时点与成分数，方便页面如实显示覆盖情况。 */
export async function listConcepts(
  db: pg.Pool,
  options: { cutoff?: string; source?: string; limit?: number } = {},
): Promise<Array<ConceptRow & { latest_snapshot: { available_at: string; member_count: number; snapshot_id: string } | null }>> {
  const cutoff = options.cutoff ?? new Date().toISOString();
  const { rows } = await db.query<ConceptRow & {
    snapshot_id: string | null; available_at: string | null; member_count: number | null;
  }>(
    `SELECT c.id::text, c.source, c.source_code, c.instrument_id::text, i.code, c.name, c.status,
            c.source_updated_at::text, c.last_catalog_batch,
            s.id::text AS snapshot_id, s.available_at::text, s.member_count
       FROM market_concept c
       JOIN market_instrument i ON i.id = c.instrument_id
       LEFT JOIN LATERAL (
         SELECT id, available_at, member_count FROM market_concept_snapshot
          WHERE concept_id = c.id AND available_at <= $1::timestamptz
          ORDER BY available_at DESC, id DESC LIMIT 1
       ) s ON true
      WHERE c.status = 'active' AND c.source = $2
      ORDER BY lower(c.name)
      LIMIT $3`,
    [cutoff, options.source ?? CONCEPT_SOURCE, Math.min(Math.max(options.limit ?? 500, 1), 2000)],
  );
  return rows.map(({ snapshot_id, available_at, member_count, ...row }) => ({
    ...row,
    latest_snapshot: snapshot_id && available_at
      ? { snapshot_id, available_at, member_count: Number(member_count ?? 0) }
      : null,
  }));
}

/** 某概念在截止时点的成分；没有可核快照就明确返回缺失，不回退当前成分。 */
export async function conceptMembersAt(
  db: pg.Pool,
  conceptId: string,
  cutoff: string,
): Promise<{ snapshot: ConceptSnapshotRow | null; members: ConceptMemberRow[] }> {
  const snapshot = await latestConceptSnapshot(db, conceptId, cutoff);
  if (!snapshot) return { snapshot: null, members: [] };
  const { rows } = await db.query<ConceptMemberRow>(
    `SELECT m.member_instrument_id::text AS instrument_id, i.code, i.name, m.weight::text
       FROM market_concept_snapshot_member m JOIN market_instrument i ON i.id = m.member_instrument_id
      WHERE m.snapshot_id = $1::bigint
      ORDER BY i.code`,
    [snapshot.id],
  );
  return { snapshot, members: rows };
}

/**
 * 只读接口合并：旧目录里的概念 + 新概念目录，按来源代码去重。
 * 同一概念在新表出现后只保留新表那份（带快照水位），避免页面重复。
 */
export async function mergedBoardCatalog(
  db: pg.Pool,
  options: { cutoff?: string } = {},
): Promise<{
  concepts: Array<{ code: string; name: string; from: "legacy" | "concept"; snapshot: string | null; member_count: number | null }>;
  counts: { legacy: number; concept: number; merged: number };
}> {
  const cutoff = options.cutoff ?? new Date().toISOString();
  const { rows } = await db.query<{
    code: string; name: string; legacy: boolean; concept_id: string | null;
    snapshot_id: string | null; available_at: string | null; member_count: number | null;
  }>(
    `WITH legacy AS (
       SELECT i.code, i.name, true AS legacy
         FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.active AND b.board_type = 'concept'
     ), concepts AS (
       SELECT c.id::text AS concept_id, i.code, i.name,
              s.id::text AS snapshot_id, s.available_at::text, s.member_count
         FROM market_concept c
         JOIN market_instrument i ON i.id = c.instrument_id
         LEFT JOIN LATERAL (
           SELECT id, available_at, member_count FROM market_concept_snapshot
            WHERE concept_id = c.id AND available_at <= $1::timestamptz
            ORDER BY available_at DESC, id DESC LIMIT 1
         ) s ON true
        WHERE c.status = 'active'
     )
     SELECT COALESCE(concepts.code, legacy.code) AS code,
            COALESCE(concepts.name, legacy.name) AS name,
            COALESCE(legacy.legacy, false) AS legacy,
            concepts.concept_id, concepts.snapshot_id, concepts.available_at, concepts.member_count
       FROM legacy FULL OUTER JOIN concepts ON concepts.code = legacy.code
      ORDER BY lower(COALESCE(concepts.name, legacy.name))`,
    [cutoff],
  );
  const merged = rows.map((row) => ({
    code: row.code,
    name: row.name,
    from: (row.concept_id ? "concept" : "legacy") as "legacy" | "concept",
    snapshot: row.snapshot_id,
    member_count: row.member_count === null ? null : Number(row.member_count),
  }));
  const legacyCount = rows.filter((row) => row.legacy).length;
  const conceptCount = rows.filter((row) => row.concept_id).length;
  return { concepts: merged, counts: { legacy: legacyCount, concept: conceptCount, merged: merged.length } };
}

export function assertConceptSha(value: string): string {
  if (!SHA_RE.test(value)) throw new ApiError(400, "BAD_REQUEST", "content_sha256 格式不对");
  return value;
}
