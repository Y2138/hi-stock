// 数据就绪的持久交接：数据侧在数据任务落终态后发布，Agent 侧按记录消费。
// 以前是"每次等待都现算"，两侧各自看库、时间点不同，也就没法说清"到底等到的是哪一次就绪"。
// 这里每条记录带 version：同一次发布被重复读到只推进一次。
import type pg from "pg";

type Db = Pick<pg.Pool | pg.PoolClient, "query">;

export type ReadinessScope = "facts" | "sector_coverage";

export interface ReadinessRecord {
  target_date: string;
  scope: ReadinessScope;
  ready: boolean;
  ready_count: number | null;
  missing: string[];
  gaps: string[];
  source_run_id: string | null;
  published_by: string | null;
  version: number;
  published_at: string;
}

/** 数据侧发布：同一 (日期, 口径) 只有一行，重复发布是更新并把 version 加一。 */
export async function publishDataReadiness(
  db: Db,
  input: {
    date: string;
    scope: ReadinessScope;
    ready: boolean;
    readyCount?: number | null;
    missing?: string[];
    gaps?: string[];
    sourceRunId?: string | null;
    publishedBy?: string | null;
  },
): Promise<ReadinessRecord> {
  const { rows } = await db.query<{
    target_date: string; scope: ReadinessScope; ready: boolean; ready_count: number | null;
    missing: string[]; gaps: string[]; source_run_id: string | null; published_by: string | null;
    version: string; published_at: string;
  }>(
    `INSERT INTO data_readiness
       (target_date, scope, ready, ready_count, missing, gaps, source_run_id, published_by, version)
     VALUES ($1::date, $2, $3, $4, $5::text[], $6::text[], $7::bigint, $8, 1)
     ON CONFLICT (target_date, scope) DO UPDATE SET
       ready = EXCLUDED.ready,
       ready_count = EXCLUDED.ready_count,
       missing = EXCLUDED.missing,
       gaps = EXCLUDED.gaps,
       source_run_id = EXCLUDED.source_run_id,
       published_by = EXCLUDED.published_by,
       version = data_readiness.version + 1,
       checked_at = now(),
       published_at = now()
     -- 幂等：结论与来源都没变就不推进版本，重试或重复回调不会伪造出"新的就绪"
     WHERE data_readiness.ready IS DISTINCT FROM EXCLUDED.ready
        OR data_readiness.ready_count IS DISTINCT FROM EXCLUDED.ready_count
        OR data_readiness.missing IS DISTINCT FROM EXCLUDED.missing
        OR data_readiness.gaps IS DISTINCT FROM EXCLUDED.gaps
        OR data_readiness.source_run_id IS DISTINCT FROM EXCLUDED.source_run_id
     RETURNING target_date::text, scope, ready, ready_count, missing, gaps,
               source_run_id::text, published_by, version::text,
               to_char(published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS published_at`,
    [
      input.date, input.scope, input.ready,
      input.readyCount === undefined || input.readyCount === null ? null : Math.round(input.readyCount),
      input.missing ?? [], input.gaps ?? [],
      input.sourceRunId ?? null, input.publishedBy ?? null,
    ],
  );
  // 命中幂等分支时没有 RETURNING 行：读回现状，版本保持原值
  const row = rows[0] ?? (await readDataReadiness(db, { date: input.date, scopes: [input.scope] }))[0];
  if (!row) throw new Error(`就绪记录写入既未返回也未读回：${input.date} ${input.scope}`);
  return {
    target_date: row.target_date, scope: row.scope, ready: row.ready,
    ready_count: row.ready_count, missing: row.missing ?? [], gaps: row.gaps ?? [],
    source_run_id: row.source_run_id, published_by: row.published_by,
    version: Number(row.version), published_at: row.published_at,
  };
}

/** Agent 侧消费：读当天已发布的记录；没有记录返回空，由调用方回退现算。 */
export async function readDataReadiness(
  db: Db,
  input: { date: string; scopes?: ReadinessScope[] },
): Promise<ReadinessRecord[]> {
  const scopes = input.scopes ?? ["facts", "sector_coverage"];
  const { rows } = await db.query<{
    target_date: string; scope: ReadinessScope; ready: boolean; ready_count: number | null;
    missing: string[]; gaps: string[]; source_run_id: string | null; published_by: string | null;
    version: string; published_at: string;
  }>(
    `SELECT target_date::text, scope, ready, ready_count, missing, gaps,
            source_run_id::text, published_by, version::text,
            to_char(published_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS published_at
       FROM data_readiness
      WHERE target_date = $1::date AND scope = ANY($2::text[])`,
    [input.date, scopes],
  );
  return rows.map((row) => ({
    target_date: row.target_date, scope: row.scope, ready: row.ready,
    ready_count: row.ready_count, missing: row.missing ?? [], gaps: row.gaps ?? [],
    source_run_id: row.source_run_id, published_by: row.published_by,
    version: Number(row.version), published_at: row.published_at,
  }));
}
