// 内核对一次工具调用的统一执行边界：未知工具、参数不合法、handler 抛错都在这里收口。
// 不依赖证券、行情或数据库；业务方只提供 spec 与 handler。
import { validateToolArguments, type KernelToolSpec } from "./tool-schema.js";

export interface KernelToolResult {
  ok: boolean;
  payload: unknown;
}

/** 工具处理函数；第二个参数是可协作取消信号，存量 handler 可以忽略。 */
export type KernelToolHandler = (
  args: Record<string, unknown>,
  context?: { signal?: AbortSignal },
) => Promise<KernelToolResult>;

export interface KernelToolCall {
  name: string;
  arguments?: unknown;
}

export interface KernelToolOutcome extends KernelToolResult {
  /** 内核层的拒绝码；handler 自己返回的 ok=false 不带这个字段。 */
  code?: "TOOL_NOT_AVAILABLE" | "TOOL_ARGS_INVALID" | "TOOL_FAILED";
  errors?: Array<{ path: string; code: string; message: string }>;
}

export async function executeKernelTool(input: {
  specs: KernelToolSpec[];
  handlers: Record<string, KernelToolHandler>;
  call: KernelToolCall;
  /**
   * 整轮中止信号；支持协作取消的工具应监听它。
   * 存量 handler 可以忽略：内核不用 Promise.race 假装已撤销，仍在执行的 I/O 会自然结束。
   */
  signal?: AbortSignal;
  /**
   * 业务错误码分类由调用方注入：内核不认识 ApiError 之类的业务类型，
   * 只负责把 handler 的异常收口成一次失败的工具结果（默认 TOOL_FAILED）。
   */
  errorCodeOf?: (error: unknown) => string;
}): Promise<KernelToolOutcome> {
  const spec = input.specs.find((item) => item.name === input.call.name);
  const handler = input.handlers[input.call.name];
  if (!spec || !handler) {
    return {
      ok: false, code: "TOOL_NOT_AVAILABLE",
      payload: { error: "TOOL_NOT_AVAILABLE", message: `本次运行没有 ${input.call.name}` },
    };
  }
  const args = input.call.arguments ?? {};
  const errors = validateToolArguments(spec, args);
  if (errors.length > 0) {
    return {
      ok: false, code: "TOOL_ARGS_INVALID", errors,
      payload: { error: "TOOL_ARGS_INVALID", message: errors.map((item) => item.message).join("；"), errors },
    };
  }
  try {
    const result = await handler(args as Record<string, unknown>, { signal: input.signal });
    // 内核出口保证 payload 一定是可序列化值：undefined 会让调用方 JSON.stringify 得到 undefined
    return { ok: result?.ok === true, payload: result?.payload ?? null };
  } catch (error) {
    const code = input.errorCodeOf?.(error) ?? "TOOL_FAILED";
    return {
      ok: false, code: "TOOL_FAILED",
      payload: { error: code, message: (error as Error).message },
    };
  }
}
