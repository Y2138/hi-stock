// 内核唯一循环：两轮模型→工具→模型、槽释放、截止/取消、本轮工具边界与用量口径。
// 不含任何行业依赖、不连库、不出站。

import { afterEach, describe, expect, it, vi } from "vitest";
import { runKernelLoop, type KernelLoopSettings } from "./loop.js";
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { executeKernelTool } from "./execute.js";
import { validateToolArguments } from "./tool-schema.js";

const echoSpec = { name: "echo", description: "回显", parameters: { type: "object" }, strictArgs: true };
const searchSpec = { name: "search", description: "检索", parameters: { type: "object" }, strictArgs: true };
const submitSpec = { name: "submit", description: "提交", parameters: { type: "object" }, strictArgs: true };

function buildRuntime(completeSimple: ReturnType<typeof vi.fn>) {
  return {
    model: { id: "stub", api: "openai-completions" },
    models: { completeSimple, complete: completeSimple },
  };
}

function buildSettings(runtime: unknown, overrides: Record<string, unknown> = {}) {
  const released = { count: 0 };
  const events: Array<{ kind: string; status?: string | null; payload?: Record<string, unknown> }> = [];
  const closed: Array<{ usage: Record<string, unknown>; status: string }> = [];
  const diag: Array<Record<string, unknown>> = [];
  const base: KernelLoopSettings = {
    runtime: runtime as never,
    systemPrompt: "系统",
    messages: [{ role: "user", content: [{ type: "text", text: "开始" }] }],
    maxSteps: 4, callTimeoutMs: 5_000, totalTimeoutMs: 20_000,
    outputBudget: () => 1024,
    quota: {
      acquire: async () => ({ release: async () => { released.count += 1; } }),
      waitMs: () => 0, holder: () => "test", leaseMs: 60_000,
    },
    events: { emit: async (event) => { events.push(event as never); } },
    metrics: {
      open: async () => "m1",
      close: async (input) => { closed.push(input as never); },
    },
    diag: (entry) => diag.push(entry),
    timeoutError: (kind, detail) => Object.assign(new Error(`${kind}_timeout:${detail}`), { kind }),
    cancelError: () => Object.assign(new Error("cancelled"), { kind: "cancel" }),
    providerError: () => Object.assign(new Error("provider"), { kind: "provider" }),
  };
  return { settings: { ...base, ...overrides }, released, events, closed, diag };
}

const hooks = (overrides: Record<string, unknown> = {}) => ({
  prepare: async () => ({
    tools: [echoSpec, searchSpec, submitSpec] as never,
    handlers: {
      echo: async (args: Record<string, unknown>) => ({ ok: true, payload: { echoed: args.text } }),
      search: async () => ({ ok: true, payload: { hits: [] } }),
      submit: async () => ({ ok: true, payload: { accepted: true } }),
    } as never,
    ctx: {},
  }),
  planStep: async () => ({ tools: [echoSpec] as never, forceToolChoice: false }),
  onModel: async (state: { text: string }, _ctx: unknown, info: { toolCallCount: number }) =>
    (info.toolCallCount === 0 && state.text.trim()
      ? { done: { text: state.text, stopReason: "done", toolCalls: [], last_stop_reason: "stop", last_tool_calls: 0 } }
      : {}),
  onTools: async () => ({}),
  finalize: (state: { text: string }) => ({ text: state.text, stopReason: "max_steps", toolCalls: [], last_stop_reason: null, last_tool_calls: 0 }),
  ...overrides,
});

afterEach(() => {
  vi.useRealTimers();
});

describe("内核唯一循环", () => {
  it("两轮模型→工具→模型：工具结果回喂、用量累加、槽释放、计量收口", async () => {
    const requests: Array<{ messages: Array<{ role: string; content: Array<{ type: string; text?: string }> }>; tools: string[] }> = [];
    const completeSimple = vi.fn(async (_model: unknown, context: { messages: Array<{ role: string; content: Array<{ type: string; text?: string }> }>; tools: Array<{ name: string }> }) => {
      requests.push({ messages: context.messages, tools: context.tools.map((tool) => tool.name) });
      const round = requests.length;
      if (round === 1) {
        return { content: [{ type: "toolCall", id: "c1", name: "echo", arguments: { text: "hi" } }], stopReason: "toolUse", usage: { input: 10, output: 5 } };
      }
      return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 8, output: 3 } };
    });
    const { settings, released, events, closed } = buildSettings(buildRuntime(completeSimple));
    const final = await runKernelLoop(settings, hooks() as never);
    expect(requests).toHaveLength(2);
    const roles = requests[1]!.messages.map((message) => message.role);
    expect(roles).toContain("toolResult");
    expect(roles).toContain("assistant");
    expect(requests[1]!.messages.some((message) =>
      message.role === "toolResult" && message.content[0]?.text === JSON.stringify({ echoed: "hi" }))).toBe(true);
    expect(final.text).toBe("完成");
    expect(final.usage.input).toBe(18);
    expect(final.usage.output).toBe(8);
    expect(final.usage.status).toBe("measured");
    expect(released.count).toBe(2);
    expect(closed.at(-1)?.status).toBe("complete");
    expect(events.filter((event) => event.kind === "model").length).toBeGreaterThanOrEqual(2);
  });

  it("业务钩子给出 done 时立即结束，不再多请求一次模型", async () => {
    const completeSimple = vi.fn(async () => ({ content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } }));
    const { settings } = buildSettings(buildRuntime(completeSimple));
    const final = await runKernelLoop(settings, hooks({
      onModel: async (state: { text: string }) => ({ done: { text: state.text, stopReason: "done", toolCalls: [], last_stop_reason: null, last_tool_calls: 0 } }),
    }) as never);
    expect(completeSimple).toHaveBeenCalledTimes(1);
    expect(final.stopReason).toBe("done");
  });

  it("beforeRequest 抛错：零模型调用、释放恰好一次、无残留定时器、计量按失败收口", async () => {
    vi.useFakeTimers();
    const completeSimple = vi.fn(async () => ({ content: [], stopReason: "stop" }));
    const { settings, released, closed, events } = buildSettings(buildRuntime(completeSimple));
    await expect(runKernelLoop(settings, hooks({
      beforeRequest: () => { throw new Error("diag hook failed"); },
    }) as never)).rejects.toThrow("diag hook failed");
    expect(completeSimple).toHaveBeenCalledTimes(0);
    expect(released.count).toBe(1);
    expect(vi.getTimerCount()).toBe(0);
    expect(closed.at(-1)?.status).toBe("failed");
    expect(events.some((event) => event.kind === "failure")).toBe(true);
  });

  it("等槽耗尽整轮时间：剩余为零不出站，释放一次", async () => {
    const completeSimple = vi.fn(async () => ({ content: [], stopReason: "stop" }));
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      totalTimeoutMs: 10,
      quota: {
        acquire: async () => {
          await new Promise((resolve) => setTimeout(resolve, 25));
          return { release: async () => { released.count += 1; } };
        },
        waitMs: () => 10, holder: () => "test", leaseMs: 60_000,
      },
    });
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toMatchObject({ kind: "total" });
    expect(completeSimple).toHaveBeenCalledTimes(0);
    expect(released.count).toBe(1);
  });

  it("外部取消：与超时区分，释放一次，模型 signal 不被诊断选项覆盖", async () => {
    const external = new AbortController();
    const seen: Array<{ signal?: AbortSignal }> = [];
    const completeSimple = vi.fn(async (_model: unknown, _context: unknown, options: { signal: AbortSignal }) => {
      seen.push(options);
      await new Promise<void>((resolve) => {
        if (options.signal.aborted) resolve();
        else options.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      throw Object.assign(new Error("transport aborted"), { name: "AbortError" });
    });
    const { settings, released, closed } = buildSettings(buildRuntime(completeSimple), {
      signal: external.signal, callTimeoutMs: 2_000, totalTimeoutMs: 5_000,
    });
    setTimeout(() => external.abort(), 5);
    await expect(runKernelLoop(settings, hooks({
      beforeRequest: () => ({ options: { signal: "must-not-override" } }),
    }) as never)).rejects.toMatchObject({ kind: "cancel" });
    expect(seen).toHaveLength(1);
    expect(seen[0]!.signal).toBeInstanceOf(AbortSignal);
    expect(seen[0]!.signal?.aborted).toBe(true);
    expect(released.count).toBe(1);
    expect(closed.at(-1)?.status).toBe("failed");
  });

  it("工具分发只认本轮 plan.tools：仅提交阶段返回检索工具 → TOOL_NOT_AVAILABLE，handler 0 次", async () => {
    let searchCalls = 0;
    const emitSink: Array<{ kind: string; payload?: Record<string, unknown> }> = [];
    const completeSimple = vi.fn(async () => ({
      content: [{ type: "toolCall", id: "c1", name: "search", arguments: {} }],
      stopReason: "toolUse", usage: { input: 2, output: 1 },
    }));
    const { settings } = buildSettings(buildRuntime(completeSimple), {
      maxSteps: 1,
      events: { emit: async (event: never) => { emitSink.push(event); } },
    });
    const final = await runKernelLoop(settings, hooks({
      prepare: async () => ({
        tools: [echoSpec, searchSpec, submitSpec],
        handlers: {
          echo: async () => ({ ok: true, payload: {} }),
          search: async () => { searchCalls += 1; return { ok: true, payload: {} }; },
          submit: async () => ({ ok: true, payload: {} }),
        },
        ctx: {},
      }),
      planStep: async () => ({ tools: [submitSpec], forceToolChoice: true, forcedTool: "submit" }),
      onModel: async () => ({}),
      finalize: () => ({ text: "", stopReason: "max_steps", toolCalls: [], last_stop_reason: null, last_tool_calls: 0 }),
    }) as never);
    expect(searchCalls).toBe(0);
    expect(final.stopReason).toBe("max_steps");
    const toolEvent = emitSink.find((event) => event.kind === "tool");
    expect(toolEvent?.payload?.error).toBe("TOOL_NOT_AVAILABLE");
  });

  it("第一把工具后取消：第二把工具不再执行", async () => {
    const external = new AbortController();
    let echoCalls = 0;
    const completeSimple = vi.fn(async () => ({
      content: [
        { type: "toolCall", id: "c1", name: "echo", arguments: { text: "1" } },
        { type: "toolCall", id: "c2", name: "echo", arguments: { text: "2" } },
      ],
      stopReason: "toolUse", usage: { input: 2, output: 1 },
    }));
    const { settings } = buildSettings(buildRuntime(completeSimple), { signal: external.signal });
    await expect(runKernelLoop(settings, hooks({
      prepare: async () => ({
        tools: [echoSpec, searchSpec, submitSpec],
        handlers: {
          echo: async () => { echoCalls += 1; external.abort(); return { ok: true, payload: {} }; },
          search: async () => ({ ok: true, payload: {} }),
          submit: async () => ({ ok: true, payload: {} }),
        },
        ctx: {},
      }),
    }) as never)).rejects.toMatchObject({ kind: "cancel" });
    expect(echoCalls).toBe(1);
  });

  it("供应商返回 aborted 但本地未超时：按供应商错误收口，不算单次超时", async () => {
    const completeSimple = vi.fn(async () => ({ content: [], stopReason: "aborted" }));
    const { settings, released } = buildSettings(buildRuntime(completeSimple));
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toMatchObject({ kind: "provider" });
    expect(released.count).toBe(1);
  });

  it("第二轮无 usage：只报已知小计并标 partial，不冒充总量", async () => {
    const completeSimple = vi.fn()
      .mockResolvedValueOnce({ content: [{ type: "toolCall", id: "c1", name: "echo", arguments: {} }], stopReason: "toolUse", usage: { input: 10, output: 5 } })
      .mockResolvedValueOnce({ content: [{ type: "text", text: "完成" }], stopReason: "stop" });
    const { settings } = buildSettings(buildRuntime(completeSimple));
    const final = await runKernelLoop(settings, hooks() as never);
    expect(final.usage.input).toBe(10);
    expect(final.usage.output).toBe(5);
    expect(final.usage.status).toBe("partial");
  });

  it("已出站但 transport 抛错：计量标 unknown，不是 not_dispatched", async () => {
    const completeSimple = vi.fn(async () => { throw new Error("socket closed"); });
    const { settings, closed, released } = buildSettings(buildRuntime(completeSimple));
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toThrow("socket closed");
    expect(released.count).toBe(1);
    expect(closed.at(-1)?.status).toBe("failed");
    expect(closed.at(-1)?.usage.status).toBe("unknown");
  });

  it("整轮在出站前已到期：计量标 unknown，不冒充未出站，模型 0 次", async () => {
    const completeSimple = vi.fn(async () => ({ content: [], stopReason: "stop" }));
    const released = { count: 0 };
    const { settings, closed } = buildSettings(buildRuntime(completeSimple), {
      totalTimeoutMs: 50,
      quota: {
        acquire: async () => {
          // 等槽确定吃掉整轮预算；不靠调度时序制造截止。
          await new Promise((resolve) => setTimeout(resolve, 120));
          return { release: async () => { released.count += 1; } };
        },
        waitMs: () => 1, holder: () => "test", leaseMs: 60_000,
      },
    });
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toMatchObject({ kind: "total" });
    expect(completeSimple).toHaveBeenCalledTimes(0);
    expect(released.count).toBe(1);
    // 失败发生在 assertAlive 之后：dispatched 已经置位，不能再写 not_dispatched。
    expect(closed.at(-1)?.usage.status).toBe("unknown");
  });
  it("模型返回后不再持槽：工具挂起时另一运行能取得同一槽", async () => {
    let held = false;
    const waiters: Array<() => void> = [];
    const acquired = { count: 0 };
    const quota = {
      acquire: async () => {
        acquired.count += 1;
        if (held) await new Promise<void>((resolve) => waiters.push(resolve));
        held = true;
        return {
          release: async () => {
            held = false;
            waiters.shift()?.();
          },
        };
      },
      waitMs: () => 1_000, holder: () => "h", leaseMs: 60_000,
    };

    let releaseTool: (() => void) | null = null;
    let startedTool: (() => void) | null = null;
    const toolStarted = new Promise<void>((resolve) => { startedTool = resolve; });
    const toolGate = new Promise<void>((resolve) => { releaseTool = resolve; });
    let heldAtToolStart: boolean | null = null;

    const firstRuntime = buildRuntime(vi.fn(async () => ({
      content: [{ type: "toolCall", id: "c1", name: "echo", arguments: {} }],
      stopReason: "toolUse", usage: { input: 3, output: 1 },
    })));
    const first = buildSettings(firstRuntime, { maxSteps: 1, quota });
    const firstRun = runKernelLoop(first.settings, hooks({
      prepare: async () => ({
        tools: [echoSpec, searchSpec, submitSpec],
        handlers: {
          echo: async () => {
            heldAtToolStart = held;
            startedTool?.();
            await toolGate;
            return { ok: true, payload: {} };
          },
          search: async () => ({ ok: true, payload: {} }),
          submit: async () => ({ ok: true, payload: {} }),
        },
        ctx: {},
      }),
      finalize: () => ({ text: "first", stopReason: "max_steps", toolCalls: [], last_stop_reason: null, last_tool_calls: 0 }),
    }) as never);

    await toolStarted;
    expect(held).toBe(false);
    expect(heldAtToolStart).toBe(false);

    const secondRuntime = buildRuntime(vi.fn(async () => ({
      content: [{ type: "text", text: "second" }], stopReason: "stop", usage: { input: 1, output: 1 },
    })));
    const second = buildSettings(secondRuntime, { maxSteps: 1, quota });
    const secondFinal = await runKernelLoop(second.settings, hooks({
      planStep: async () => ({ tools: [], forceToolChoice: false }),
    }) as never);
    expect(secondFinal.text).toBe("second");
    expect(acquired.count).toBe(2);

    releaseTool?.();
    await firstRun;
  });

  it("第一轮已知、第二轮已出站后抛错：标 partial 并保留已知小计", async () => {
    const completeSimple = vi.fn()
      .mockResolvedValueOnce({ content: [{ type: "toolCall", id: "c1", name: "echo", arguments: {} }], stopReason: "toolUse", usage: { input: 10, output: 5 } })
      .mockRejectedValueOnce(new Error("socket closed"));
    const { settings, closed, released } = buildSettings(buildRuntime(completeSimple));
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toThrow("socket closed");
    expect(released.count).toBe(2);
    expect(closed.at(-1)?.status).toBe("failed");
    expect(closed.at(-1)?.usage.status).toBe("partial");
    expect(closed.at(-1)?.usage.input).toBe(10);
  });

  it("出站事件期间取消：真正调用前复核，transport 0 次", async () => {
    const external = new AbortController();
    const completeSimple = vi.fn(async () => ({ content: [{ type: "text", text: "x" }], stopReason: "stop" }));
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      signal: external.signal,
      events: {
        emit: async (event: { kind: string }) => {
          if (event.kind === "model") external.abort();
        },
      },
    });
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toMatchObject({ kind: "cancel" });
    expect(completeSimple).toHaveBeenCalledTimes(0);
    expect(released.count).toBe(1);
  });

  it("beforeRequest 钩子期间取消：真正调用前复核，transport 0 次", async () => {
    const external = new AbortController();
    const completeSimple = vi.fn(async () => ({ content: [{ type: "text", text: "x" }], stopReason: "stop" }));
    const { settings, released } = buildSettings(buildRuntime(completeSimple), { signal: external.signal });
    await expect(runKernelLoop(settings, hooks({
      beforeRequest: () => { external.abort(); return null; },
    }) as never)).rejects.toMatchObject({ kind: "cancel" });
    expect(completeSimple).toHaveBeenCalledTimes(0);
    expect(released.count).toBe(1);
  });

  it("单次定时器触发且 transport 抛错：归单次超时，不是整轮超时", async () => {
    const completeSimple = vi.fn(async (_model: unknown, _context: unknown, options: { signal: AbortSignal }) => {
      await new Promise<void>((resolve) => {
        if (options.signal.aborted) resolve();
        else options.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      throw Object.assign(new Error("aborted"), { name: "AbortError" });
    });
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: 10, totalTimeoutMs: 5_000,
    });
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toMatchObject({ kind: "call" });
    expect(released.count).toBe(1);
  });

  it("最后一把工具后的业务钩子取消：不得误报完成", async () => {
    const external = new AbortController();
    const completeSimple = vi.fn(async () => ({
      content: [{ type: "toolCall", id: "c1", name: "echo", arguments: {} }],
      stopReason: "toolUse", usage: { input: 2, output: 1 },
    }));
    const { settings } = buildSettings(buildRuntime(completeSimple), { signal: external.signal });
    await expect(runKernelLoop(settings, hooks({
      onTools: async () => { external.abort(); return { stop: true }; },
    }) as never)).rejects.toMatchObject({ kind: "cancel" });
  });

});

describe("单次调用不设固定截断（仅证据协议使用）", () => {
  it("650 秒单次调用仍在整轮内成功：无单次定时器、出站如实记 null、释放一次", async () => {
    vi.useFakeTimers();
    let finish: (() => void) | null = null;
    const requests: number[] = [];
    const completeSimple = vi.fn(async () => {
      requests.push(1);
      await new Promise<void>((resolve) => { finish = resolve; });
      return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } };
    });
    const { settings, released, events } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: null, totalTimeoutMs: 30 * 60_000, maxSteps: 2,
    });
    const run = runKernelLoop(settings, hooks() as never);
    await vi.advanceTimersByTimeAsync(650_000);
    // 650 秒后仍在等模型：没有被单次定时器中止
    expect(requests).toHaveLength(1);
    finish!();
    const final = await run;
    expect(final.stopReason).toBe("done");
    expect(released.count).toBe(1);
    const outbound = events.find((event) => event.kind === "model" && event.status === "outbound");
    expect(outbound?.payload?.timeout_ms).toBeNull();
  });

  it("整轮截止仍生效：到期中止且不额外出站、释放一次", async () => {
    vi.useFakeTimers();
    const requests: number[] = [];
    const completeSimple = vi.fn(async (_model: unknown, _context: unknown, options: { signal: AbortSignal }) => {
      requests.push(1);
      await new Promise<void>((resolve) => {
        if (options.signal.aborted) resolve();
        else options.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      throw Object.assign(new Error("aborted"), { name: "AbortError" });
    });
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: null, totalTimeoutMs: 5_000, maxSteps: 3,
    });
    const run = runKernelLoop(settings, hooks() as never);
    const settled = expect(run).rejects.toMatchObject({ kind: "total" });
    await vi.advanceTimersByTimeAsync(5_001);
    await settled;
    expect(requests).toHaveLength(1);
    expect(released.count).toBe(1);
  });

  it("人工取消仍生效：不计单次超时、不额外出站、释放一次", async () => {
    vi.useFakeTimers();
    const external = new AbortController();
    const requests: number[] = [];
    const completeSimple = vi.fn(async (_model: unknown, _context: unknown, options: { signal: AbortSignal }) => {
      requests.push(1);
      await new Promise<void>((resolve) => {
        if (options.signal.aborted) resolve();
        else options.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      throw Object.assign(new Error("aborted"), { name: "AbortError" });
    });
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      signal: external.signal, callTimeoutMs: null, totalTimeoutMs: 30 * 60_000,
    });
    const run = runKernelLoop(settings, hooks() as never);
    const settled = expect(run).rejects.toMatchObject({ kind: "cancel" });
    await vi.advanceTimersByTimeAsync(1_000);
    external.abort();
    await vi.advanceTimersByTimeAsync(0);
    await settled;
    expect(requests).toHaveLength(1);
    expect(released.count).toBe(1);
  });

  it("传输层自身超时按原错误抛出，不冒充本地单次超时", async () => {
    const completeSimple = vi.fn(async () => { throw new Error("socket closed"); });
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: null, totalTimeoutMs: 30 * 60_000,
    });
    await expect(runKernelLoop(settings, hooks() as never)).rejects.toThrow("socket closed");
    expect(released.count).toBe(1);
  });

  it("旧协议仍按 600 秒单次截断", async () => {
    vi.useFakeTimers();
    const completeSimple = vi.fn(async (_model: unknown, _context: unknown, options: { signal: AbortSignal }) => {
      await new Promise<void>((resolve) => {
        if (options.signal.aborted) resolve();
        else options.signal.addEventListener("abort", () => resolve(), { once: true });
      });
      throw Object.assign(new Error("aborted"), { name: "AbortError" });
    });
    const { settings, released } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: 600_000, totalTimeoutMs: 30 * 60_000,
    });
    const run = runKernelLoop(settings, hooks() as never);
    const settled = expect(run).rejects.toMatchObject({ kind: "call" });
    await vi.advanceTimersByTimeAsync(600_001);
    await settled;
    expect(released.count).toBe(1);
  });

  it("不设单次上限时按剩余整轮时间计算槽租约", async () => {
    const leases: number[] = [];
    const released = { count: 0 };
    const completeSimple = vi.fn(async () => ({ content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } }));
    const { settings } = buildSettings(buildRuntime(completeSimple), {
      callTimeoutMs: null, totalTimeoutMs: 20 * 60_000,
      quota: {
        acquire: async () => ({ release: async () => { released.count += 1; } }),
        waitMs: () => 0, holder: () => "test",
        leaseMs: (remainingMs: number) => { leases.push(remainingMs); return remainingMs + 60_000; },
      },
    });
    await runKernelLoop(settings, hooks() as never);
    expect(leases).toHaveLength(1);
    // 租约覆盖剩余整轮（约 20 分钟），不是固定的 10 分钟
    expect(leases[0]).toBeGreaterThan(19 * 60_000);
    expect(released.count).toBe(1);
  });
});

// 内核工具边界：未知工具、严格模式的参数校验、错误码注入、载荷归一；同时检查内核不反向依赖业务。

const strictSpec = {
  name: "read_quote",
  parameters: {
    type: "object",
    additionalProperties: false,
    required: ["codes"],
    properties: {
      codes: { type: "array", items: { type: "string" }, maxItems: 3 },
      days: { type: "integer" },
      mode: { type: "string", enum: ["intraday", "postclose"] },
    },
  },
  strictArgs: true,
};

describe("内核参数校验", () => {
  it("严格模式：缺必填、多余字段、类型/枚举/条数不合法都按字段路径返回", () => {
    const errors = validateToolArguments(strictSpec, { days: "20", mode: "night", extra: 1 });
    const codes = errors.map((item) => `${item.code}@${item.path}`);
    expect(codes).toContain("REQUIRED@$.codes");
    expect(codes).toContain("UNKNOWN_PROPERTY@$.extra");
    expect(codes).toContain("TYPE@$.days");
    expect(codes).toContain("ENUM@$.mode");
    const tooMany = validateToolArguments(strictSpec, { codes: ["a", "b", "c", "d"] });
    expect(tooMany.map((item) => item.code)).toContain("TOO_MANY_ITEMS");
  });

  it("严格模式：合法参数通过，数组元素类型也校验", () => {
    expect(validateToolArguments(strictSpec, { codes: ["600000.SH"], mode: "intraday" })).toEqual([]);
    expect(validateToolArguments(strictSpec, { codes: [600000] }).map((item) => item.code)).toContain("TYPE");
  });

  it("存量工具（未声明 strictArgs）只校验参数信封，业务校验仍留给 handler", () => {
    const legacy = { name: "submit_market_conclusion", parameters: { type: "object", required: ["index_code"] } };
    // 缺必填也放行到 handler：否则会把"证据不在冻结事实里"这类可纠正原因压成通用参数错误
    expect(validateToolArguments(legacy, {})).toEqual([]);
    expect(validateToolArguments(legacy, "not-an-object")[0]?.code).toBe("TOOL_ARGS_NOT_OBJECT");
  });
});

describe("executeKernelTool", () => {
  const specs = [strictSpec, { name: "echo", parameters: { type: "object" } }];

  it("不加载证券/PG 也能执行一个简单工具协议", async () => {
    const outcome = await executeKernelTool({
      specs, call: { name: "echo", arguments: { text: "hi" } },
      handlers: { echo: async (args) => ({ ok: true, payload: { echoed: args.text } }) },
    });
    expect(outcome).toEqual({ ok: true, payload: { echoed: "hi" } });
  });

  it("未知工具在正确层拒绝，不调用任何 handler", async () => {
    let called = false;
    const outcome = await executeKernelTool({
      specs, call: { name: "write_everything" },
      handlers: { write_everything: async () => { called = true; return { ok: true, payload: {} }; } },
    });
    expect(outcome.code).toBe("TOOL_NOT_AVAILABLE");
    expect(called).toBe(false);
  });

  it("严格工具的参数错误在 handler 之前拒绝并带上字段路径", async () => {
    let called = false;
    const outcome = await executeKernelTool({
      specs, call: { name: "read_quote", arguments: { extra: 1 } },
      handlers: { read_quote: async () => { called = true; return { ok: true, payload: {} }; } },
    });
    expect(outcome.code).toBe("TOOL_ARGS_INVALID");
    expect(outcome.errors?.map((item) => item.code)).toContain("REQUIRED");
    expect(called).toBe(false);
  });

  it("handler 抛错由注入的分类器给业务错误码，内核不认识业务异常类型", async () => {
    const outcome = await executeKernelTool({
      specs, call: { name: "echo", arguments: {} },
      handlers: { echo: async () => { throw new Error("拒绝写入"); } },
      errorCodeOf: () => "EVIDENCE_PERSIST_FAILED",
    });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("EVIDENCE_PERSIST_FAILED");
  });

  it("handler 返回 undefined 载荷时归一成 null，调用方 JSON 序列化不会拿到 undefined", async () => {
    const outcome = await executeKernelTool({
      specs, call: { name: "echo", arguments: {} },
      handlers: { echo: async () => ({ ok: true }) as never },
    });
    expect(outcome.payload).toBeNull();
    expect(JSON.stringify(outcome.payload)).toBe("null");
  });
});

describe("内核依赖边界", () => {
  it("kernel 目录不 import 业务模块、数据源或调度器（含动态 import 与 re-export）", () => {
    const dir = path.resolve("server/agent/kernel");
    const files = readdirSync(dir).filter((name) => name.endsWith(".ts") && !name.endsWith(".test.ts"));
    expect(files.length).toBeGreaterThan(0);
    for (const file of files) {
      const source = readFileSync(path.join(dir, file), "utf8");
      const imports = [...source.matchAll(/(?:from\s+|import\s*\(\s*)["']([^"']+)["']/gu)].map((m) => m[1]!);
      for (const target of imports) {
        expect(target.startsWith("../modules/") || target.startsWith("../datasource/") || target.startsWith("../scheduler/"))
          .toBe(false);
      }
    }
  });
});
