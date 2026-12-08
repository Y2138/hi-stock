// Agent 运行的 Token 与工具计量：复用 agent_run_metric / agent_tool_metric。
// 一次「运行 + 分支 + 尝试」一行运行账，工具调用按 (运行账, tool_call_id) 唯一；
// 供应商没返回的数字留 NULL，不用 0 冒充已计量。
import type pg from "pg";

type Db = Pick<pg.Pool | pg.PoolClient, "query">;

export interface RunMetricKeyInput {
  runId: string;
  branchId?: string | null;
  stage: string;
  attempt?: number | null;
}

/** 运行账唯一键：同一运行、同一分支、同一阶段、同一次尝试各一行。 */
export function runMetricKey(input: RunMetricKeyInput): string {
  const branch = input.branchId ?? "-";
  const attempt = Number.isFinite(input.attempt) ? Number(input.attempt) : 0;
  return `job_run:${input.runId}:${branch}:${input.stage}:${attempt}`;
}

export interface TokenUsage {
  input?: number | null;
  output?: number | null;
  cacheRead?: number | null;
  cacheWrite?: number | null
  reasoning?: number | null;
}

function finite(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) ? Math.round(value) : null;
}

/** 开或续用运行账：重试同一 key 只把状态拉回 running，历史行不重复插。 */
export async function openRunMetric(
  db: Db,
  input: { runKey: string; modelId?: unknown; sessionId?: unknown },
): Promise<string> {
  const { rows } = await db.query<{ id: string }>(
    `INSERT INTO agent_run_metric (run_key, session_id, model_id, status)
     VALUES ($1, $2, $3, 'running')
     ON CONFLICT (run_key) DO UPDATE SET status = 'running'
     RETURNING id::text`,
    [
      input.runKey,
      typeof input.sessionId === "number" ? input.sessionId : null,
      typeof input.modelId === "number" ? input.modelId : null,
    ],
  );
  return rows[0]!.id;
}

/**
 * 结束运行账：真实 token 逐个 COALESCE，未知保持 NULL；
 * 计量失败不能盖过任务本身的结果，所以调用方要自己 try/catch。
 */
export async function closeRunMetric(
  db: Db,
  input: {
    id: string;
    usage?: TokenUsage;
    totalMs?: number | null;
    firstTextMs?: number | null;
    status: "complete" | "failed";
  },
): Promise<void> {
  const usage = input.usage ?? {};
  await db.query(
    `UPDATE agent_run_metric SET
       input_tokens = COALESCE($2, input_tokens),
       output_tokens = COALESCE($3, output_tokens),
       cache_read_tokens = COALESCE($4, cache_read_tokens),
       cache_write_tokens = COALESCE($5, cache_write_tokens),
       reasoning_tokens = COALESCE($6, reasoning_tokens),
       total_ms = COALESCE($7, total_ms),
       first_text_ms = COALESCE($8, first_text_ms),
       status = $9
     WHERE id = $1::bigint`,
    [
      input.id,
      finite(usage.input), finite(usage.output), finite(usage.cacheRead),
      finite(usage.cacheWrite), finite(usage.reasoning),
      finite(input.totalMs), finite(input.firstTextMs),
      input.status,
    ],
  );
}

export interface ToolMetricInput {
  runMetricId: string;
  toolCallId: string;
  toolName: string;
  sequenceNo: number;
  durationMs?: number | null;
  /** 表约束：running/ok/error/blocked/cancelled。 */
  status: "running" | "ok" | "error" | "blocked" | "cancelled";
  argsBytes?: number | null;
  resultBytes?: number | null;
  resultRows?: number | null;
  truncated?: boolean;
}

/** 单次工具调用一行：同一 (运行账, tool_call_id) 重复写只更新，不重复计数。 */
export async function recordToolCall(db: Db, input: ToolMetricInput): Promise<void> {
  await db.query(
    `INSERT INTO agent_tool_metric
       (run_metric_id, tool_call_id, tool_name, sequence_no, duration_ms, status,
        args_bytes, result_bytes, result_rows, truncated, finished_at)
     VALUES ($1::bigint, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
     ON CONFLICT (run_metric_id, tool_call_id) DO UPDATE SET
       tool_name = EXCLUDED.tool_name, sequence_no = EXCLUDED.sequence_no,
       duration_ms = COALESCE(EXCLUDED.duration_ms, agent_tool_metric.duration_ms),
       status = EXCLUDED.status,
       args_bytes = COALESCE(EXCLUDED.args_bytes, agent_tool_metric.args_bytes),
       result_bytes = COALESCE(EXCLUDED.result_bytes, agent_tool_metric.result_bytes),
       result_rows = COALESCE(EXCLUDED.result_rows, agent_tool_metric.result_rows),
       truncated = EXCLUDED.truncated,
       finished_at = now()`,
    [
      input.runMetricId, input.toolCallId, input.toolName, input.sequenceNo,
      finite(input.durationMs), input.status,
      finite(input.argsBytes), finite(input.resultBytes), finite(input.resultRows),
      input.truncated === true,
    ],
  );
}

/** token 累计：供应商没给就不加，保持"未知"而不是累加成 0。 */
export function accumulateUsage(total: TokenUsage, step: TokenUsage | undefined): TokenUsage {
  if (!step) return total;
  const add = (left: number | null | undefined, right: number | null | undefined): number | null => {
    const value = finite(right);
    if (value === null) return left ?? null;
    return (left ?? 0) + value;
  };
  return {
    input: add(total.input, step.input),
    output: add(total.output, step.output),
    cacheRead: add(total.cacheRead, step.cacheRead),
    cacheWrite: add(total.cacheWrite, step.cacheWrite),
    reasoning: add(total.reasoning, step.reasoning),
  };
}
