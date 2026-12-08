// 运行详情时间线：每一步模型调用、工具调用、失败原因与就绪事件都落一次，
// 失败运行也能回看卡在哪一步。同一 (运行, 分支, 尝试, 序号, 类别) 只推进一次，
// runner 重试或重复回调不会把同一事件记两遍。
import type pg from "pg";

type Db = Pick<pg.Pool | pg.PoolClient, "query">;

export interface RunTimelineEvent {
  runId: string;
  branchId?: string | null;
  stage?: string | null;
  attempt?: number | null;
  seq: number;
  kind:
    | "model" | "tool" | "failure" | "ready"
    | "trigger" | "queue" | "wait" | "claim" | "freeze" | "retry" | "receipt" | "publish" | "delivery";
  name?: string | null;
  status?: string | null;
  durationMs?: number | null;
  payload?: Record<string, unknown>;
}

/** 写一条事件：重复事件按唯一键只保留第一次，后续不覆盖已记录的过程。 */
export async function appendRunEvent(db: Db, event: RunTimelineEvent): Promise<void> {
  await db.query(
    `INSERT INTO run_timeline_event
       (run_id, branch_id, stage, attempt, seq, kind, name, status, duration_ms, payload)
     VALUES ($1::bigint, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb)
     ON CONFLICT (run_id, coalesce(branch_id, ''), attempt, seq, kind) DO NOTHING`,
    [
      event.runId,
      event.branchId ?? null,
      event.stage ?? null,
      Number.isFinite(event.attempt) ? Number(event.attempt) : 0,
      event.seq,
      event.kind,
      event.name ?? null,
      event.status ?? null,
      typeof event.durationMs === "number" && Number.isFinite(event.durationMs)
        ? Math.round(event.durationMs) : null,
      JSON.stringify(event.payload ?? {}),
    ],
  );
}


/**
 * 时间线查询参数解析：缺失与显式 0 必须区分开。
 * `Number(null)` 是 0，直接用会把「不传 attempt=全部」误筛成「只看 attempt=0」。
 */
export function parseTimelineQuery(query: URLSearchParams): {
  cursor: number | null;
  limit: number | undefined;
  branchId: string | null;
  attempt: number | null;
} {
  const intOf = (key: string): number | null => {
    const raw = query.get(key);
    if (raw === null || raw.trim() === "") return null;
    const value = Number(raw);
    return Number.isFinite(value) ? value : null;
  };
  const cursor = intOf("cursor");
  const limit = intOf("limit");
  const attempt = intOf("attempt");
  const branch = query.get("branch_id");
  return {
    cursor: cursor !== null && cursor > 0 ? cursor : null,
    limit: limit !== null && limit > 0 ? limit : undefined,
    // 空串是"只看没有分支的事件"，null 是"不过滤"
    branchId: branch,
    attempt,
  };
}
/** 读时间线：按写入顺序 keyset 分页，cursor 就是上一页最后一条的 id。 */
export async function readRunTimeline(
  db: Db,
  input: {
    runId: string; cursor?: number | null; limit?: number;
    /** 空串代表"没有分支"的事件（旧运行不带分支）。 */
    branchId?: string | null; attempt?: number | null;
  },
): Promise<{ events: Array<Record<string, unknown>>; next_cursor: number | null }> {
  const limit = Math.min(Math.max(input.limit ?? 100, 1), 500);
  const branchFilter = input.branchId === undefined || input.branchId === null ? null : input.branchId;
  const attemptFilter = Number.isFinite(input.attempt as number) ? Number(input.attempt) : null;
  const { rows } = await db.query<Record<string, unknown>>(
    `SELECT id::text AS id, seq, kind, name, status, duration_ms,
            coalesce(branch_id, '') AS branch_id, stage, attempt, payload,
            to_char(occurred_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS occurred_at
       FROM run_timeline_event
      WHERE run_id = $1::bigint AND id > $2::bigint
        AND ($4::text IS NULL OR coalesce(branch_id, '') = $4)
        AND ($5::integer IS NULL OR attempt = $5)
      ORDER BY id
      LIMIT $3`,
    [input.runId, input.cursor ?? 0, limit + 1, branchFilter, attemptFilter],
  );
  // 多取一条判断是否还有下一页，不靠总数扫描
  const hasMore = rows.length > limit;
  const page = hasMore ? rows.slice(0, limit) : rows;
  return {
    events: page,
    next_cursor: hasMore ? Number(page[page.length - 1]!.id) : null,
  };
}

/** 本运行实际出现过的分支与尝试：前端只展示真实存在的筛选项，不造空分支。 */
export async function readRunTimelineOptions(
  db: Db,
  input: { runId: string },
): Promise<{ branches: string[]; attempts: number[]; has_unmetered: boolean }> {
  const branches = await db.query<{ branch_id: string }>(
    `SELECT DISTINCT coalesce(branch_id, '') AS branch_id FROM run_timeline_event
      WHERE run_id = $1::bigint ORDER BY 1`,
    [input.runId],
  );
  const attempts = await db.query<{ attempt: number }>(
    `SELECT DISTINCT attempt FROM run_timeline_event WHERE run_id = $1::bigint ORDER BY 1`,
    [input.runId],
  );
  // 有事件但没有对应计量行的尝试，前端要按"历史未计量"展示，不能补 0
  const unmetered = await db.query<{ n: string }>(
    `SELECT count(*)::text AS n FROM (
       SELECT DISTINCT attempt FROM run_timeline_event WHERE run_id = $1::bigint
     ) a
     WHERE NOT EXISTS (
       SELECT 1 FROM agent_run_metric m WHERE m.run_key LIKE $2 AND m.run_key LIKE '%:' || a.attempt
     )`,
    [input.runId, `job_run:${input.runId}:%`],
  );
  return {
    branches: branches.rows.map((row) => row.branch_id),
    attempts: attempts.rows.map((row) => Number(row.attempt)),
    has_unmetered: Number(unmetered.rows[0]?.n ?? 0) > 0,
  };
}

/**
 * 本次运行的计量汇总。
 * 覆盖口径以 model 事件为准：一次模型调用算一次，供应商没给 usage 的那次计入 unknown，
 * 所以"有 3 次调用、1 次没数"不会被读成完整消耗——合计只加已知值，未知单独计数。
 */
export async function readRunMetrics(
  db: Db,
  input: { runId: string },
): Promise<{
  attempts: Array<Record<string, unknown>>;
  coverage: {
    model_calls: number;
    metered_calls: number;
    unknown_calls: number;
    /** 部分未知：有已知也有未知，合计不是完整消耗。 */
    partial: boolean;
    /** 完全没有计量行的尝试（历史运行）：界面按"历史未计量"展示，不填 0。 */
    unmetered_branches: string[];
    by_branch: Array<Record<string, unknown>>;
  };
  totals: {
    /** metric_rows=计量行原始值；model_events=计量行缺数时按逐次事件回读；none=完全无已知用量。 */
    source: "metric_rows" | "model_events" | "none";
    input_tokens: number | null; output_tokens: number | null;
    cache_read_tokens: number | null; cache_write_tokens: number | null;
    reasoning_tokens: number | null; tool_calls: number; metered_attempts: number;
    model_calls: number; unknown_calls: number;
  };
}> {
  const num = (value: unknown): number | null => {
    if (value === null || value === undefined) return null;
    const parsed = Number(value);
    return Number.isFinite(parsed) ? parsed : null;
  };

  const metricRows = await db.query<Record<string, unknown>>(
    `SELECT m.id::text AS id, m.run_key, m.status,
            m.input_tokens::text AS input_tokens, m.output_tokens::text AS output_tokens,
            m.cache_read_tokens::text AS cache_read_tokens,
            m.cache_write_tokens::text AS cache_write_tokens,
            m.reasoning_tokens::text AS reasoning_tokens,
            m.total_ms,
            (SELECT count(*)::text FROM agent_tool_metric t WHERE t.run_metric_id = m.id) AS tool_calls
       FROM agent_run_metric m
      WHERE m.run_key LIKE $1
      ORDER BY m.id`,
    [`job_run:${input.runId}:%`],
  );

  // 逐次模型调用的 usage：计量覆盖的唯一依据
  // 逐次事件的真实用量：计量行缺数时按事件汇总回读，不把已知用量当未知
  const eventRows = await db.query<Record<string, unknown>>(
    `SELECT coalesce(sum((payload->>'input_tokens')::numeric), 0)::text AS input_tokens,
            coalesce(sum((payload->>'output_tokens')::numeric), 0)::text AS output_tokens,
            count(*) FILTER (WHERE (payload->>'input_tokens') IS NOT NULL
                              OR (payload->>'output_tokens') IS NOT NULL)::text AS metered
       FROM run_timeline_event
      WHERE run_id = $1::bigint AND kind = 'model'`,
    [input.runId],
  );
  const eventUsage = eventRows.rows[0] ?? {};
  const eventInput = num(eventUsage.input_tokens);
  const eventOutput = num(eventUsage.output_tokens);
  const eventMetered = Number(eventUsage.metered ?? 0);

  const callRows = await db.query<Record<string, unknown>>(
    `SELECT coalesce(branch_id, '') AS branch_id, attempt,
            count(*)::text AS calls,
            count(*) FILTER (
              WHERE (payload->>'input_tokens') IS NOT NULL OR (payload->>'output_tokens') IS NOT NULL
            )::text AS metered
       FROM run_timeline_event
      WHERE run_id = $1::bigint AND kind = 'model'
      GROUP BY 1, 2
      ORDER BY 1, 2`,
    [input.runId],
  );

  const rows = metricRows.rows;
  const sumOf = (field: string): number | null => {
    const values = rows.map((row) => num(row[field])).filter((value): value is number => value !== null);
    return values.length === 0 ? null : values.reduce((left, right) => left + right, 0);
  };

  const metricInput = sumOf("input_tokens");
  const metricOutput = sumOf("output_tokens");
  const byBranch = callRows.rows.map((row) => ({
    branch_id: String(row.branch_id ?? ""),
    attempt: Number(row.attempt ?? 0),
    model_calls: Number(row.calls ?? 0),
    metered_calls: Number(row.metered ?? 0),
    unknown_calls: Number(row.calls ?? 0) - Number(row.metered ?? 0),
  }));
  const modelCalls = byBranch.reduce((sum, item) => sum + item.model_calls, 0);
  const meteredCalls = byBranch.reduce((sum, item) => sum + item.metered_calls, 0);
  const unknownCalls = modelCalls - meteredCalls;
  // 有计量行但一个 usage 都没拿到，也算未知覆盖
  const meteredAttempts = rows.length;
  const unmeteredBranches = meteredAttempts === 0 && modelCalls > 0
    ? [...new Set(byBranch.map((item) => `${item.branch_id || "-"}#${item.attempt}`))]
    : [];

  return {
    attempts: rows.map((row) => ({
      run_key: row.run_key, status: row.status,
      input_tokens: num(row.input_tokens), output_tokens: num(row.output_tokens),
      cache_read_tokens: num(row.cache_read_tokens), cache_write_tokens: num(row.cache_write_tokens),
      reasoning_tokens: num(row.reasoning_tokens), total_ms: row.total_ms === null ? null : Number(row.total_ms),
      tool_calls: Number(row.tool_calls ?? 0),
    })),
    coverage: {
      model_calls: modelCalls,
      metered_calls: meteredCalls,
      unknown_calls: unknownCalls,
      partial: meteredCalls > 0 && unknownCalls > 0,
      unmetered_branches: unmeteredBranches,
      by_branch: byBranch,
    },
    totals: {
      // 计量行可能整批缺数（历史 bug 或供应商未落账）：此时按逐次事件汇总，
      // source 明示来自哪一边，避免把回读值当成计量行原始值。
      source: metricInput !== null || metricOutput !== null ? "metric_rows" : (eventMetered > 0 ? "model_events" : "none"),
      input_tokens: metricInput ?? (eventMetered > 0 ? eventInput : null),
      output_tokens: metricOutput ?? (eventMetered > 0 ? eventOutput : null),
      cache_read_tokens: sumOf("cache_read_tokens"), cache_write_tokens: sumOf("cache_write_tokens"),
      reasoning_tokens: sumOf("reasoning_tokens"),
      tool_calls: rows.reduce((sum, row) => sum + Number(row.tool_calls ?? 0), 0),
      metered_attempts: meteredAttempts,
      model_calls: modelCalls,
      unknown_calls: unknownCalls,
    },
  };
}
