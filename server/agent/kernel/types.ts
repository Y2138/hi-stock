// 与行业无关的 Agent 内核接口：工具结构、预算、用量、模型槽与计量端口。
// 业务层只实现这些端口（传 prompt、工具、完成判定），内核不认识证券/行情/数据库实现细节。

export interface ToolSpec {
  name: string;
  description?: string;
  parameters: Record<string, unknown>;
  /** 严格模式：内核按 parameters 校验参数后才调用 handler（新工具用；存量业务工具默认关）。 */
  strictArgs?: boolean;
}

export interface ToolCall {
  name: string;
  arguments?: unknown;
}

export interface ToolResult {
  ok: boolean;
  payload: unknown;
}

export type ToolHandler = (args: Record<string, unknown>) => Promise<ToolResult>;

export type UsageStatus = "not_dispatched" | "unknown" | "partial" | "measured";

export interface Usage {
  input?: number | null;
  output?: number | null;
  cacheRead?: number | null;
  cacheWrite?: number | null;
  reasoning?: number | null;
  /**
   * 汇总口径：not_dispatched=还没出站；unknown=已出站但供应商没给任何用量；
   * partial=部分轮次没有用量，数值只是已知小计；measured=每轮都拿到了用量。
   * 该字段只服务内核/计量展示，不进入数据库列。
   */
  status?: UsageStatus;
}

/** 一次模型请求的预算：步数、单次调用时限（null = 不截断单次）、整轮时限。 */
export interface LoopLimits {
  maxSteps: number;
  callTimeoutMs: number | null;
  totalTimeoutMs: number;
  outputBudget: number;
}

/** 模型调用槽端口：由宿主用现有配额表实现，内核不注入通用 DB。 */
export interface QuotaPort {
  acquire(input: { holder: string; waitMs: number; leaseMs: number }): Promise<{ release: () => Promise<void> }>;
}

/** 计量端口：写入沿用现有运行计量表，内核只上报事件与用量。 */
export interface MetricsPort {
  open(input: { runId: string; branchId: string; stage: string; attempt: number | null; modelId?: unknown }): Promise<string | null>;
  recordTool(input: { metricId: string; toolCallId: string | null; toolName: string; sequenceNo: number; durationMs: number; status: string; argsBytes: number; resultBytes: number }): Promise<void>;
  close(input: { metricId: string; usage: Usage; totalMs: number; firstTextMs: number | null; status: "complete" | "failed" }): Promise<void>;
}

export interface KernelEvent {
  kind: "model" | "tool" | "failure" | "ready";
  name?: string | null;
  status?: string | null;
  durationMs?: number | null;
  payload?: Record<string, unknown>;
}

/** 计算一次模型请求的预算：输出额度取供应商上限与调用方上限的较小值。 */
export function computeLoopLimits(input: {
  maxSteps?: number; callTimeoutMs?: number; totalTimeoutMs?: number; providerMaxTokens: number; requestedMaxTokens?: number;
}): LoopLimits {
  const requested = input.requestedMaxTokens ?? input.providerMaxTokens;
  const callTimeoutMs = input.callTimeoutMs === undefined ? null
    : Math.max(1000, input.callTimeoutMs);
  const totalTimeoutMs = Math.max(input.totalTimeoutMs ?? (callTimeoutMs ?? 0) * 4,
    callTimeoutMs ?? 0, 60 * 60_000);
  return {
    maxSteps: Math.max(1, Math.trunc(input.maxSteps ?? 8)),
    callTimeoutMs,
    totalTimeoutMs,
    outputBudget: Math.max(1, Math.min(input.providerMaxTokens, requested)),
  };
}

/** 用量累加：内核不计费，但要把供应商返回的真实 token 汇总给计量端口。 */
export function accumulateUsage(total: Usage, next: Usage | undefined): Usage {
  const add = (a?: number | null, b?: number | null): number | null => {
    if (a === undefined || a === null) return b === undefined || b === null ? null : b;
    if (b === undefined || b === null) return a;
    return a + b;
  };
  const has = (usage: Usage | undefined): boolean => !!usage && [
    usage.input, usage.output, usage.cacheRead, usage.cacheWrite, usage.reasoning,
  ].some((value) => typeof value === "number" && Number.isFinite(value));
  const nextHasUsage = has(next);
  const totalHasUsage = has(total);
  // 只要有一轮完全没给用量，之后所有已知数字都只能算“部分”，不能当整次总量。
  const status = nextHasUsage
    ? (total.status === "partial" || total.status === "unknown" ? "partial" : "measured")
    : (totalHasUsage || total.status === "partial" ? "partial" : "unknown");
  return {
    input: add(total.input, next?.input),
    output: add(total.output, next?.output),
    cacheRead: add(total.cacheRead, next?.cacheRead),
    cacheWrite: add(total.cacheWrite, next?.cacheWrite),
    reasoning: add(total.reasoning, next?.reasoning),
    status,
  };
}
