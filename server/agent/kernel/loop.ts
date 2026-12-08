// 唯一的模型↔工具循环（与行业无关）：步数、整轮/单次时限、取消、模型槽、用量与事件都在这里。
// 业务只通过钩子注入：本步给哪些工具、完成/纠错怎么判定、工具结果后是否收束、最终返回什么。
// 这里不认识证券、行情、提交回执或数据库表。
import { accumulateUsage, type Usage } from "./types.js";
import { executeKernelTool, type KernelToolHandler, type KernelToolOutcome, type KernelToolResult } from "./execute.js";
import type { ToolCall, ToolSpec } from "./types.js";

export interface KernelMessage {
  role: string;
  content: Array<{ type: string; text?: string } & Record<string, unknown>>;
  timestamp?: number;
  [key: string]: unknown;
}

export interface KernelLoopState {
  steps: number;
  text: string;
  lastStopReason: string | null;
  lastToolCalls: number;
  messages: KernelMessage[];
  usageTotal: Usage;
  firstTextMs: number | null;
  /** 是否至少真正出站过一次模型请求；用于区分“未出站”和“已出站但用量未知”。 */
  dispatched: boolean;
}

export interface KernelFinal {
  text: string;
  stopReason: string;
  toolCalls: string[];
  last_stop_reason: string | null;
  last_tool_calls: number;
}

export interface KernelStepPlan {
  /** 本步真正下发的工具（可为空数组：收尾轮只让模型给正文）。 */
  tools: ToolSpec[];
  forceToolChoice: boolean;
  /** 强制提交时指定的工具名（openai-responses 用它走完整调用链）。 */
  forcedTool?: string;
  /** 本步开始前追加给模型的一条纠偏/收束提示。 */
  nudge?: string;
}

export interface KernelModelDecision {
  /** 给出即结束循环（业务判定完成或按失败收口）。 */
  done?: KernelFinal;
  /** 不结束但要补一条提示，让模型下一步改正。 */
  nudge?: string;
}

export interface KernelLoopHooks<Ctx> {
  prepare(): Promise<{
    tools: ToolSpec[];
    handlers: Record<string, KernelToolHandler>;
    ctx: Ctx;
    diagnostics?: Record<string, unknown>;
  }>;
  planStep(
    state: KernelLoopState, ctx: Ctx,
    info: { remainingMs: number; remainingSteps: number },
  ): Promise<KernelStepPlan>;
  /** 模型返回后：业务在这里判定"回执齐了/还缺/要纠错"。 */
  onModel(
    state: KernelLoopState, ctx: Ctx, info: { text: string; toolCallCount: number },
  ): Promise<KernelModelDecision>;
  /** 一批工具执行完后：业务收窄检索、累计回执；返回 stop 表示提前结束。 */
  onTools(
    state: KernelLoopState, ctx: Ctx,
    batch: { calls: ToolCall[]; outcomes: KernelToolOutcome[] },
  ): Promise<{ stop?: boolean }>;
  finalize(state: KernelLoopState, ctx: Ctx, reason: string): KernelFinal;
  /** 业务错误类型 → 回喂模型的错误码；内核不认识 ApiError。 */
  errorCodeOf?(error: unknown): string;
  /** 单次请求的外挂选项（例如诊断捕获）；返回值在请求结束后回调收尾。内核信号永远排在最后，不能被覆盖。 */
  beforeRequest?(state: KernelLoopState, ctx: Ctx): { options?: Record<string, unknown>; finish?: () => Promise<Record<string, unknown>> } | null;
}

export interface KernelLoopSettings {
  runtime: {
    model: { id?: unknown; api?: string };
    models: {
      completeSimple: (model: unknown, context: unknown, options: unknown) => Promise<KernelModelResponse>;
      complete: (model: unknown, context: unknown, options: unknown) => Promise<KernelModelResponse>;
    };
  };
  systemPrompt: string;
  /** 宿主给的初始消息（例如首轮 user prompt）。 */
  messages?: KernelMessage[];
  maxSteps: number;
  /** 单次调用上限；null = 不建单次定时器（只受整轮截止与人工取消约束）。 */
  callTimeoutMs: number | null;
  totalTimeoutMs: number;
  closeReserveMs?: number;
  /** 外部取消信号：与整轮超时共用中止通道，但保留“取消”这一独立原因。 */
  signal?: AbortSignal;
  /** 供应商上限与调用方上限一起决定本步输出预算；内核只做上限收敛。 */
  outputBudget(context: { systemPrompt: string; messages: unknown; tools: unknown }): number;
  quota: {
    acquire(input: { holder: string; waitMs: number; leaseMs: number }): Promise<{ release: () => Promise<void> }>;
    waitMs(deadline: number): number;
    holder(steps: number): string;
    /** 固定租约，或按剩余整轮时间计算（不设单次上限时必须覆盖到整轮截止之后）。 */
    leaseMs: number | ((remainingMs: number) => number);
  };
  events: { emit(event: { kind: "model" | "tool" | "failure" | "ready"; name?: string | null; status?: string | null; durationMs?: number | null; payload?: Record<string, unknown> }): Promise<void> };
  metrics: {
    open(): Promise<string | null>;
    close(input: { usage: Usage; totalMs: number; firstTextMs: number | null; status: "complete" | "failed" }): Promise<void>;
    /** 单次工具计量；没有该能力时由宿主给空实现。 */
    recordTool?(input: { toolCallId: string | null; toolName: string; sequenceNo: number; durationMs: number; status: string; argsBytes: number; resultBytes: number }): Promise<void>;
  };
  diag?(entry: Record<string, unknown>): void;
  /** 宿主给工具事件补充业务字段（阶段、回执号等），内核只保证通用字段。 */
  toolEventPayload?(state: KernelLoopState, call: ToolCall, outcome: KernelToolOutcome): Record<string, unknown>;
  /** 整轮超时/单次超时的错误构造由宿主给，内核不依赖 Http ApiError。 */
  timeoutError(kind: "call" | "total", detail: string): Error;
  /** 外部取消的错误构造；未提供时退化为单次错误，但 detail 仍标明“已取消”。 */
  cancelError?(detail: string): Error;
  providerError(input: { message: KernelModelResponse; stopReason: string | null }): Error;
}

interface KernelModelResponse {
  content: Array<{ type: string; text?: string; [key: string]: unknown }>;
  stopReason?: string;
  usage?: Usage;
  errorMessage?: string;
  rawStopReason?: string;
  [key: string]: unknown;
}

/** 整轮兜底只用来兜住卡死的进程；高推理档模型单次出站可能就要十几分钟，不能被它压回去。 */
const MAX_TOTAL_MS = 60 * 60_000;

/** 运行唯一循环；返回业务 finalize 给出的最终结果。 */
export async function runKernelLoop<Ctx>(
  settings: KernelLoopSettings, hooks: KernelLoopHooks<Ctx>,
): Promise<KernelFinal & { usage: Usage }> {
  const startedAt = Date.now();
  // 调用方给的整轮时限不设上限，兜底只保证永远有限、不会把 Infinity 交给计时器。
  const totalMs = Number.isFinite(settings.totalTimeoutMs) && settings.totalTimeoutMs > 0
    ? settings.totalTimeoutMs : MAX_TOTAL_MS;
  const deadline = startedAt + totalMs;
  const runController = new AbortController();
  const runAbort = (reason: "cancelled" | "total"): void => {
    if (!runController.signal.aborted) runController.abort(reason);
  };
  const onExternalAbort = (): void => runAbort("cancelled");
  if (settings.signal?.aborted) runAbort("cancelled");
  else settings.signal?.addEventListener("abort", onExternalAbort, { once: true });
  const totalTimer = setTimeout(() => runAbort("total"), Math.max(0, deadline - Date.now()));

  const cancelFailure = (): Error => settings.cancelError?.("运行已取消")
    ?? settings.timeoutError("call", "运行已取消");
  const totalFailure = (): Error => settings.timeoutError("total", `工具循环超出总时限（${totalMs}ms）`);
  const callFailure = (ms: number): Error => settings.timeoutError("call", `单次模型调用超时（${ms}ms）`);
  /** 正常返回与 transport 抛错共用同一原因映射，避免同一中止在不同路径归成不同类目。 */
  const abortFailure = (controller: AbortController): Error => {
    const reason = controller.signal.reason;
    if (reason === "cancelled") return cancelFailure();
    if (reason === "call_timeout") return callFailure(settings.callTimeoutMs ?? 0);
    return totalFailure();
  };
  const assertAlive = (): void => {
    if (runController.signal.aborted) {
      throw runController.signal.reason === "cancelled" ? cancelFailure() : totalFailure();
    }
    if (Date.now() >= deadline) throw totalFailure();
  };
  /** 已真正出站但没有拿到 usage：把汇总降级为“部分已知”或“未知”，不留下 measured。 */
  const noteDispatchWithoutUsage = (state: KernelLoopState): void => {
    if (state.dispatched) {
      const status = state.usageTotal.status;
      state.usageTotal = {
        ...state.usageTotal,
        status: status === "measured" || status === "partial" ? "partial" : "unknown",
      };
      return;
    }
    // 没出站就失败的调用只能记“未知”：既不能算已计量，也不留 not_dispatched 冒充未发请求。
    state.usageTotal = { status: "unknown" };
  };

  try {
    const prepared = await hooks.prepare();
    assertAlive();
    const { handlers, ctx } = prepared;
    const metricId = await settings.metrics.open().catch(() => null);
    const state: KernelLoopState = {
      steps: 0, text: "", lastStopReason: null, lastToolCalls: 0,
      messages: [...(settings.messages ?? [])], usageTotal: { status: "not_dispatched" },
      firstTextMs: null, dispatched: false,
    };
    const finalize = async (status: "complete" | "failed"): Promise<void> => {
      if (status === "failed" && state.dispatched && state.usageTotal.status === "not_dispatched") {
        state.usageTotal = { ...state.usageTotal, status: "unknown" };
      }
      if (!metricId) return;
      await settings.metrics.close({
        usage: state.usageTotal, totalMs: Date.now() - startedAt,
        firstTextMs: state.firstTextMs, status,
      }).catch(() => {});
    };
    try {
      while (state.steps < settings.maxSteps) {
        assertAlive();
        state.steps += 1;
        const plan = await hooks.planStep(state, ctx, {
          remainingMs: deadline - Date.now(),
          remainingSteps: settings.maxSteps - state.steps,
        });
        assertAlive();
        if (plan.nudge) {
          state.messages.push({ role: "user", content: [{ type: "text", text: plan.nudge }], timestamp: Date.now() } as KernelMessage);
        }
        // 本步真正暴露给模型的工具；工具分发也只能按这一份校验。
        const callTools = plan.tools;
        const context = { systemPrompt: settings.systemPrompt, messages: state.messages as never, tools: callTools as never };
        // 序列化与会话形状检查放在取槽之前：取槽后任何一步抛错都必须进入 try/finally。
        const maxTokens = settings.outputBudget(context);
        const requestBytes = Buffer.byteLength(JSON.stringify(context), "utf8");
        assertAlive();
        const waitMs = Math.max(0, Math.min(settings.quota.waitMs(deadline), deadline - Date.now()));
        // 不设单次上限时，调用可能一直跑到整轮截止；租约必须覆盖到截止之后，
        // 否则模型还在运行、槽位却已过期被别的请求领走。
        const leaseMs = typeof settings.quota.leaseMs === "function"
          ? settings.quota.leaseMs(Math.max(0, deadline - Date.now()))
          : settings.quota.leaseMs;
        const quota = await settings.quota.acquire({
          holder: settings.quota.holder(state.steps), waitMs, leaseMs,
        });

        // 槽只覆盖一次 transport：出站准备异常也释放，但模型返回后不再持槽。
        let timer: ReturnType<typeof setTimeout> | null = null;
        let callController: AbortController | null = null;
        let onRunAbort: (() => void) | null = null;
        let requestHook: ReturnType<NonNullable<KernelLoopHooks<Ctx>["beforeRequest"]>> = null;
        let pendingError: unknown = null;
        /** 本次单次上限；null = 不建单次定时器。 */
        let callLimitMs: number | null = null;
        let modelStartedAt = 0;
        let message: KernelModelResponse | null = null;
        try {
          assertAlive();
          const remaining = deadline - Date.now();
          if (remaining <= 0) throw totalFailure();
          callLimitMs = settings.callTimeoutMs === null
            ? null : Math.max(1, Math.min(settings.callTimeoutMs, remaining));
          callController = new AbortController();
          const controller = callController;
          onRunAbort = (): void => {
            if (!controller.signal.aborted) {
              controller.abort(runController.signal.reason === "cancelled" ? "cancelled" : "total");
            }
          };
          runController.signal.addEventListener("abort", onRunAbort, { once: true });
          if (callLimitMs !== null) {
            timer = setTimeout(() => {
              if (!controller.signal.aborted) controller.abort("call_timeout");
            }, callLimitMs);
          }

          const outboundAt = new Date().toISOString();
          await settings.events.emit({
            kind: "model", name: String(settings.runtime.model.id ?? "") || null, status: "outbound",
            payload: {
              step: state.steps, max_tokens: maxTokens, timeout_ms: settings.callTimeoutMs,
              request_bytes: requestBytes, request_tokens_est: Math.ceil(requestBytes / 3),
              outbound_at: outboundAt, ...(prepared.diagnostics ?? {}),
            },
          });
          requestHook = hooks.beforeRequest?.(state, ctx) ?? null;

          // 出站事件/钩子都可能耗时并在此期间被取消：真正调用前必须再核一次。
          if (runController.signal.aborted) {
            throw runController.signal.reason === "cancelled" ? cancelFailure() : totalFailure();
          }
          if (controller.signal.aborted) throw abortFailure(controller);
          if (Date.now() >= deadline) throw totalFailure();

          modelStartedAt = Date.now();
          state.dispatched = true;
          try {
            // 内核控制信号永远最后写入：诊断/业务选项不能覆盖取消与超时通道。
            const baseOptions = {
              ...(requestHook?.options ?? {}),
              signal: controller.signal, maxRetries: 0, maxTokens,
            };
            const explicitChoice = plan.forceToolChoice && !!plan.forcedTool && settings.runtime.model.api === "openai-responses";
            message = explicitChoice
              ? await settings.runtime.models.complete(settings.runtime.model, context as never, {
                ...baseOptions, toolChoice: { type: "function", name: plan.forcedTool },
              } as never)
              : await settings.runtime.models.completeSimple(settings.runtime.model, context as never, {
                ...baseOptions,
                ...(plan.forceToolChoice ? { toolChoice: "required" as const } : {}),
              } as never);
          } catch (error) {
            noteDispatchWithoutUsage(state);
            if (controller.signal.aborted) throw abortFailure(controller);
            throw error;
          }
        } catch (error) {
          pendingError = error;
          throw error;
        } finally {
          if (timer) clearTimeout(timer);
          if (callController && onRunAbort) runController.signal.removeEventListener("abort", onRunAbort);
          try {
            await quota.release();
          } catch (releaseError) {
            if (pendingError === null) throw releaseError;
            settings.diag?.({ step: state.steps, quota_release_error: String((releaseError as Error).message).slice(0, 200) });
          }
        }

        // 从这里开始不再持有模型槽：工具执行、业务钩子、下一轮准备都在槽外。
        const controller = callController!;
        if (controller.signal.aborted) throw abortFailure(controller);
        if (!message) throw new Error("模型调用未返回结果");
        const modelDurationMs = Date.now() - modelStartedAt;
        if (runController.signal.aborted) {
          throw runController.signal.reason === "cancelled" ? cancelFailure() : totalFailure();
        }
        state.lastStopReason = message.stopReason ?? null;
        state.usageTotal = accumulateUsage(state.usageTotal, message.usage);
        const providerError = String(message.errorMessage ?? "").replace(/sk-[A-Za-z0-9_-]{8,}/gu, "sk-***").slice(0, 200);
        const toolCallsThisRound = message.content.filter((part) => part.type === "toolCall").length;
        state.lastToolCalls = toolCallsThisRound;
        settings.diag?.({
          step: state.steps, tools: callTools.map((tool) => tool.name),
          stop_reason: state.lastStopReason, tool_calls_returned: toolCallsThisRound,
          input_messages: state.messages.length, usage_input: message.usage?.input ?? null,
          usage_output: message.usage?.output ?? null, usage_status: state.usageTotal.status ?? null,
          max_tokens: maxTokens, aborted: controller.signal.aborted, error: providerError || null,
          ...(requestHook?.finish ? await requestHook.finish() : {}),
        });
        // 供应商自己返回 aborted 不等于本地超时：本地信号未中止时按供应商错误处理。
        if (state.lastStopReason === "aborted") {
          throw settings.providerError({ message, stopReason: state.lastStopReason });
        }
        if (state.lastStopReason === "error") throw settings.providerError({ message, stopReason: state.lastStopReason });
        state.text = message.content
          .filter((part) => part.type === "text")
          .map((part) => part.text ?? "").join("\n");
        if (state.firstTextMs === null && state.text.trim().length > 0) state.firstTextMs = Date.now() - startedAt;
        await settings.events.emit({
          kind: "model", name: String(settings.runtime.model.id ?? "") || null, status: state.lastStopReason,
          durationMs: modelDurationMs,
          payload: {
            step: state.steps, tool_calls: toolCallsThisRound,
            input_tokens: message.usage?.input ?? null, output_tokens: message.usage?.output ?? null,
            usage_status: state.usageTotal.status ?? null,
            forced_submit: plan.forceToolChoice, aborted: controller.signal.aborted, error: providerError || null,
            request_tools: callTools.map((tool) => tool.name), max_tokens: maxTokens,
            timeout_ms: settings.callTimeoutMs, stopped_at: new Date().toISOString(),
          },
        });
        state.messages.push({ ...message, role: "assistant" } as KernelMessage);

        const decision = await hooks.onModel(state, ctx, { text: state.text, toolCallCount: toolCallsThisRound });
        assertAlive();
        if (decision.done) {
          await finalize("complete");
          return { ...decision.done, usage: state.usageTotal };
        }
        if (decision.nudge) {
          state.messages.push({ role: "user", content: [{ type: "text", text: decision.nudge }], timestamp: Date.now() } as KernelMessage);
        }
        const calls = message.content.filter((part) => part.type === "toolCall") as unknown as ToolCall[];
        if (calls.length > 0) {
          const outcomes: KernelToolOutcome[] = [];
          for (const call of calls) {
            assertAlive();
            const toolStartedAt = Date.now();
            const outcome = await executeKernelTool({
              // 只按本轮实际暴露的 callTools 校验；prepare 的全集不能越权。
              specs: callTools, handlers, call, signal: runController.signal,
              errorCodeOf: hooks.errorCodeOf,
            });
            outcomes.push(outcome);
            const result: KernelToolResult = { ok: outcome.ok, payload: outcome.payload };
            const resultText = JSON.stringify(result.payload ?? null);
            const argsBytes = JSON.stringify((call as { arguments?: unknown }).arguments ?? {}).length;
            await settings.metrics.recordTool?.({
              toolCallId: (call as { id?: string }).id ?? null, toolName: call.name,
              sequenceNo: outcomes.length, durationMs: Date.now() - toolStartedAt,
              status: result.ok ? "ok" : "error", argsBytes, resultBytes: resultText.length,
            }).catch(() => {});
            await settings.events.emit({
              kind: "tool", name: call.name, status: result.ok ? "ok" : "error",
              durationMs: Date.now() - toolStartedAt,
              payload: {
                ok: result.ok,
                error: (result.payload as { error?: string } | null)?.error ?? null,
                result_bytes: resultText.length,
                ...(settings.toolEventPayload?.(state, call, outcome) ?? {}),
              },
            });
            state.messages.push({
              role: "toolResult", toolCallId: (call as { id?: string }).id, toolName: call.name,
              content: [{ type: "text", text: resultText }], isError: !result.ok, timestamp: Date.now(),
            } as KernelMessage);
          }
          assertAlive();
          const after = await hooks.onTools(state, ctx, { calls, outcomes });
          assertAlive();
          if (after.stop) {
            const final = hooks.finalize(state, ctx, "stopped");
            await finalize("complete");
            return { ...final, usage: state.usageTotal };
          }
        }
      }
      assertAlive();
      const final = hooks.finalize(state, ctx, "max_steps");
      await finalize("complete");
      return { ...final, usage: state.usageTotal };
    } catch (error) {
      try {
        // 失败事件也要如实反映“出站了没、用量知不知道”，别让日志一直说没出站。
        noteDispatchWithoutUsage(state);
        await settings.events.emit({
          kind: "failure", name: hooks.errorCodeOf?.(error) ?? "AGENT_EXECUTION_FAILED",
          status: "failed",
          payload: {
            message: String((error as Error).message).slice(0, 300),
            usage_status: state.usageTotal.status ?? null,
            dispatched: state.dispatched,
            steps: state.steps,
          },
        });
      } catch {
        // 失败事件本身写不成，也不能遮蔽原错误或跳过计量收尾。
      }
      await finalize("failed");
      throw error;
    }
  } finally {
    clearTimeout(totalTimer);
    settings.signal?.removeEventListener("abort", onExternalAbort);
  }
}
