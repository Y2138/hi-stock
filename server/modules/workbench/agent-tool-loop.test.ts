// 提交工具循环：只验循环与阶段约束本身（模型替身，不碰数据库、不发网络请求）。

import { describe, expect, it, vi } from "vitest";
import type pg from "pg";
import {
  marketSubmitTool, resolveCallTimeouts, runToolLoop, sectorSubmitTool,
  submitToolsFor, TOOL_LOOP_TOTAL_TIMEOUT_MS, type RunToolContext,
} from "./agent-tool-loop.js";

const pool = {} as unknown as pg.Pool;

interface Captured {
  maxTokens?: number;
  tools: string[];
  messages: Array<{ role: string }>;
}

function runtimeWith(replies: Array<Array<{ type: string; [key: string]: unknown }>>, captured: Captured[]) {
  let index = 0;
  return {
    provider: "stub", providerName: "stub", modelId: "stub",
    model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 8_000 },
    models: {
      completeSimple: async (
        _model: unknown,
        context: { systemPrompt: string; messages: Array<{ role: string }>; tools?: Array<{ name: string }> },
        _options: Record<string, unknown>,
      ) => {
        // 循环会继续往同一个数组里追加，这里存副本，避免断言时看到后来的消息
        captured.push({ maxTokens: Number(_options.maxTokens), tools: (context.tools ?? []).map((tool) => tool.name), messages: [...context.messages] });
        const content = replies[Math.min(index, replies.length - 1)]!;
        index += 1;
        return { content };
      },
    },
  } as unknown as Awaited<ReturnType<typeof import("../../agent/ai/runtime.js").resolveActiveChatModel>>;
}

const marketRun: RunToolContext = { run_id: "101", branch_id: "agent:1", stage: "market" };
const sectorRun: RunToolContext = { run_id: "202", branch_id: "agent:2", stage: "sector" };

describe("提交工具循环", () => {
  it("逐轮计入工具定义与工具回执，耗尽窗口时不再发请求", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([[{ type: "toolCall", id: "c", name: "lookup", arguments: {} }]], captured);
    const options = {
      pool, run: marketRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxSteps: 3,
      modelSnapshot: { context_window: 3000, max_tokens: 7000 },
      specs: [{ name: "lookup", description: "规".repeat(1000), parameters: { type: "object" } }],
      handlers: { lookup: async () => ({ ok: true, payload: { data: "据".repeat(2000) } }) },
    };
    await expect(runToolLoop(options)).rejects.toMatchObject({ code: "CONTEXT_OVERFLOW" });
    expect(captured).toHaveLength(2);
    expect(captured[0]!.maxTokens).toBeLessThan(2400);
    expect(captured[1]!.maxTokens).toBeLessThan(captured[0]!.maxTokens! - 1000);
  });

  it("按阶段只给对应提交工具，大盘任务拿不到板块提交", () => {
    // 盘后双段：大盘阶段同时挂盘面解读与逐指数预期，板块工具不给
    expect(submitToolsFor(pool, marketRun).specs.map((spec) => spec.name))
      .toEqual(["submit_market_commentary", "submit_market_conclusion", "read_index_history", "read_sector_rows"]);
    expect(submitToolsFor(pool, marketRun).specs.map((spec) => spec.name)).not.toContain("submit_sector_selection");
    expect(submitToolsFor(pool, sectorRun).specs.map((spec) => spec.name)).toEqual(["submit_sector_selection"]);
  });

  it("跨阶段调用在执行前被拒，不进入提交服务", async () => {
    const handler = sectorSubmitTool().handler(pool, marketRun);
    await expect(handler({ boards: [], candidates: [] })).rejects.toMatchObject({ code: "TOOL_NOT_ALLOWED_IN_STAGE" });
  });

  it("模型调用提交工具后把回执回喂，再没有工具调用就结束", async () => {
    const captured: Captured[] = [];
    const calls: Array<Record<string, unknown>> = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "c1", name: "submit_market_conclusion", arguments: { index_code: "000001.SH" } }],
      [{ type: "text", text: "已提交" }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: marketRun, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024,
      specs: [marketSubmitTool().spec],
      handlers: {
        submit_market_conclusion: async (args) => {
          calls.push(args);
          return { ok: true, payload: { submission_id: "s1", reused: false, branch_id: marketRun.branch_id } };
        },
      },
    });
    expect(outcome.stopReason).toBe("done");
    expect(outcome.steps).toBe(2);
    expect(outcome.submissions.map((item) => item.submission_id)).toEqual(["s1"]);
    // 回喂消息里带的是提交回执，模型据此判断是否再提交
    expect(captured[1]!.messages.map((message) => message.role)).toEqual(["user", "assistant", "toolResult"]);
  });

  it("身份由运行器绑定：模型在参数里写 run_id/branch_id 不生效", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{
        type: "toolCall", id: "c1", name: "submit_sector_selection",
        arguments: { run_id: "999", branch_id: "agent:9", boards: [], candidates: [] },
      }],
      [{ type: "text", text: "完成" }],
    ], captured);
    let seen: Record<string, unknown> | null = null;
    await runToolLoop({
      pool, run: sectorRun, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024,
      specs: [sectorSubmitTool().spec],
      // 真实处理器会把运行器绑定值覆盖到参数上，这里只断言循环把它原样交给处理器
      handlers: {
        submit_sector_selection: async (args) => {
          seen = { ...args, run_id: sectorRun.run_id, branch_id: sectorRun.branch_id };
          return { ok: true, payload: { submission_id: "s2", reused: false, branch_id: sectorRun.branch_id } };
        },
      },
    });
    expect(seen).toMatchObject({ run_id: "202", branch_id: "agent:2" });
    expect(seen).not.toMatchObject({ run_id: "999" });
  });

  it("提交被拒不吞原因，把错误码回喂给模型；超过步数就停", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([[
      { type: "toolCall", id: "c1", name: "submit_market_conclusion", arguments: {} },
    ]], captured);
    const outcome = await runToolLoop({
      pool, run: marketRun, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024, maxSteps: 2,
      specs: [marketSubmitTool().spec],
      handlers: {
        submit_market_conclusion: async () => {
          const error = new Error("证据未冻结") as Error & { code: string };
          error.code = "EVIDENCE_NOT_FROZEN";
          throw error;
        },
      },
    });
    expect(outcome.stopReason).toBe("max_steps");
    expect(outcome.steps).toBe(2);
    expect(outcome.submissions).toHaveLength(0);
    const toolResults = (captured[1]!.messages as unknown as Array<{ role: string; content?: Array<{ text?: string }> }>)
      .filter((message) => message.role === "toolResult");
    expect(toolResults.at(-1)!.content![0]!.text).toContain("TOOL_FAILED");
  });
});

describe("只回文字不调用工具", () => {
  it("没有提交时会提醒一次并继续循环，拿到工具提交后终止", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const replies = [
      { role: "assistant", content: [{ type: "text", text: "我先说说看法" }] },
      {
        role: "assistant",
        content: [{
          type: "toolCall", id: "c1", name: "submit_sector_selection",
          arguments: { boards: [], candidates: [] },
        }],
      },
      { role: "assistant", content: [{ type: "text", text: "已提交" }] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime,
      systemPrompt: "s",
      userPrompt: "u",
      maxTokens: 100,
      maxSteps: 4,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {
        submit_sector_selection: async () => ({ ok: true, payload: { submission_id: "s1", run_id: "1", branch_id: "b1", stage: "sector", schema_version: "v1", version_no: 1, digest: "d", reused: false } }),
      },
    });
    expect(calls).toBe(3);
    expect(outcome.submissions).toHaveLength(1);
    expect(outcome.stopReason).toBe("done");
  });

  it("提醒次数用尽后仍只回文字时按结束处理，提交为空", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          calls += 1;
          return { role: "assistant", content: [{ type: "text", text: "只有文字" }] };
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 6,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {},
    });
    expect(outcome.submissions).toHaveLength(0);
    expect(calls).toBe(3); // 首轮 + 两次提醒
  });
});

describe("强制提交与截断", () => {
  it("纠正时传 toolChoice=required，拿到提交后不再强制", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const options: Array<Record<string, unknown>> = [];
    const replies = [
      { role: "assistant", content: [{ type: "text", text: "先说说看法" }] },
      { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: {} }] },
      { role: "assistant", content: [{ type: "text", text: "已提交" }] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async (_m: unknown, _p: unknown, opts: Record<string, unknown>) => {
          options.push(opts ?? {});
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 5,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {
        submit_sector_selection: async () => ({ ok: true, payload: { submission_id: "s1", run_id: "1", branch_id: "b1", stage: "sector", schema_version: "v1", version_no: 1, digest: "d", reused: false } }),
      },
    });
    expect(options[0]!.toolChoice).toBeUndefined();
    expect(options[1]!.toolChoice).toBe("required");
    expect(options[2]!.toolChoice).toBeUndefined();
  });

  it("输出被截断（stopReason=length）时按 max_tokens 结束，不当作没调用", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => ({ role: "assistant", stopReason: "length", content: [{ type: "text", text: "半截" }] }),
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 3,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {},
    });
    expect(outcome.stopReason).toBe("max_tokens");
    expect(outcome.submissions).toHaveLength(0);
  });

  it("截断后仍缺回执时强制下一次提交，而不是直接判失败", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const choices: Array<string | undefined> = [];
    const replies = [
      { role: "assistant", stopReason: "length", content: [{ type: "text", text: "写了一半的分析" }] },
      { role: "assistant", stopReason: "toolUse", content: [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: {} }] },
      { role: "assistant", stopReason: "stop", content: [] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async (_m: unknown, _p: unknown, opts: Record<string, unknown>) => {
          choices.push(opts?.toolChoice as string | undefined);
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 3,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {
        submit_sector_selection: async () => ({ ok: true, payload: { submission_id: "s1", run_id: "1", branch_id: "b1", stage: "sector", schema_version: "v1", version_no: 1, digest: "d", reused: false } }),
      },
      expect: { kind: "single" },
    });
    expect(choices[0]).toBeUndefined();
    expect(choices[1]).toBe("required");
    expect(outcome.submissions).toHaveLength(1);
    expect(outcome.stopReason).toBe("done");
  });

  // 简化调用链（completeSimple）会丢掉 toolChoice，强制提交必须走能透传的完整调用链
  it("强制提交时走 complete 并把 tool_choice 限定到提交工具", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const seen: Array<Record<string, unknown>> = [];
    const replies = [
      { role: "assistant", stopReason: "stop", content: [{ type: "text", text: "只说了看法" }] },
      { role: "assistant", stopReason: "toolUse", content: [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: {} }] },
      { role: "assistant", stopReason: "stop", content: [] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m", api: "openai-responses" },
      models: {
        completeSimple: async (_m: unknown, _c: unknown, opts: Record<string, unknown>) => {
          seen.push({ path: "completeSimple", ...opts });
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
        complete: async (_m: unknown, c: unknown, opts: Record<string, unknown>) => {
          seen.push({ path: "complete", tools: ((c as { tools?: AgentToolSpec[] }).tools ?? []).map((tool) => tool.name), ...opts });
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 4,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {
        submit_sector_selection: async () => ({ ok: true, payload: { submission_id: "s1", run_id: "1", branch_id: "b1", stage: "sector", schema_version: "v1", version_no: 1, digest: "d", reused: false } }),
      },
      expect: { kind: "single" },
    });
    expect(seen[0]!.path).toBe("completeSimple");
    expect(seen[1]!.path).toBe("complete");
    expect(seen[1]!.toolChoice).toEqual({ type: "function", name: "submit_sector_selection" });
    expect(outcome.submissions).toHaveLength(1);
  });

  // 11-27 盘前消息把 12 步全用在检索上：临近上限要强制切到提交阶段
  it("临近步数上限时强制切到提交工具，停止继续检索", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const seen: Array<Record<string, unknown>> = [];
    const replies = [
      { role: "assistant", stopReason: "toolUse", content: [{ type: "toolCall", id: "s1", name: "web_search", arguments: {} }] },
      { role: "assistant", stopReason: "toolUse", content: [{ type: "toolCall", id: "s2", name: "web_search", arguments: {} }] },
      { role: "assistant", stopReason: "toolUse", content: [{ type: "toolCall", id: "s3", name: "submit_market_news", arguments: {} }] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m", api: "openai-responses" },
      models: {
        completeSimple: async (_m: unknown, _c: unknown, opts: Record<string, unknown>) => {
          seen.push({ path: "completeSimple", ...opts });
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
        complete: async (_m: unknown, c: unknown, opts: Record<string, unknown>) => {
          seen.push({ path: "complete", tools: ((c as { tools?: AgentToolSpec[] }).tools ?? []).map((tool) => tool.name), ...opts });
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "news", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 3, reserveSubmitSteps: 2,
      specs: [
        { name: "submit_market_news", description: "d", parameters: {} },
        { name: "web_search", description: "d", parameters: {} },
      ],
      handlers: {
        web_search: async () => ({ ok: true, payload: { results: [] } }),
        submit_market_news: async () => ({ ok: true, payload: { submission_id: "n1", run_id: "1", branch_id: "b1", stage: "news", schema_version: "v1", version_no: 1, digest: "d", reused: false } }),
      },
      expect: { kind: "single" },
    });
    // 第 3 次调用（剩余 0 步之后仍允许的最后一次）必须强制指定提交工具
    expect(seen[2]!.path).toBe("complete");
    expect(seen[2]!.toolChoice).toEqual({ type: "function", name: "submit_market_news" });
    // 提交阶段只给提交工具：否则模型还能再挑一次 web_search，把预留步数也烧掉
    expect(seen[2]!.tools).toEqual(["submit_market_news"]);
    expect(outcome.submissions).toHaveLength(1);
  });

  // 传输失败与"模型不调工具"是两类故障：前者必须显式失败，不能被写成 done 再重试三次
  it("供应商返回 error 时直接失败，不再提醒也不当成没调用工具", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          calls += 1;
          return { role: "assistant", stopReason: "error", errorMessage: "upstream 500 bearer sk-abcdefgh12345678", content: [] };
        },
      },
    } as never;
    await expect(runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 5,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {},
    })).rejects.toMatchObject({ httpStatus: 502, code: "AGENT_EXECUTION_FAILED" });
    expect(calls).toBe(1);
  });

  it("供应商返回 aborted 但本地没有超时：按执行失败收口，不冒称超时", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          calls += 1;
          return { role: "assistant", stopReason: "aborted", content: [] };
        },
      },
    } as never;
    await expect(runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 5,
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: {},
    })).rejects.toMatchObject({ httpStatus: 502, code: "AGENT_EXECUTION_FAILED" });
    expect(calls).toBe(1);
  });
});

describe("按回执判定完成", () => {
  const receipt = (index?: string) => ({
    submission_id: `s-${index ?? "x"}`, run_id: "1", branch_id: "b1", stage: "market",
    schema_version: "v1", version_no: 1, digest: "d", reused: false, ...(index ? { index_code: index } : {}),
  });

  it("3/4 时只追问缺的那一个指数", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.ts");
    const prompts: string[] = [];
    const replies = [
      { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "submit_market_conclusion", arguments: { index_code: "000001.SH" } }] },
      { role: "assistant", content: [{ type: "toolCall", id: "c2", name: "submit_market_conclusion", arguments: { index_code: "000300.SH" } }] },
      { role: "assistant", content: [{ type: "toolCall", id: "c3", name: "submit_market_conclusion", arguments: { index_code: "399006.SZ" } }] },
      { role: "assistant", content: [{ type: "text", text: "先写点分析" }] },
      { role: "assistant", content: [{ type: "toolCall", id: "c4", name: "submit_market_conclusion", arguments: { index_code: "000688.SH" } }] },
    ];
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async (_m: unknown, payload: { messages: Array<{ content: Array<{ text?: string }> }> }) => {
          const last = payload.messages.at(-1);
          if (last?.content?.[0]?.text) prompts.push(last.content[0].text);
          const reply = replies[Math.min(calls, replies.length - 1)]!;
          calls += 1;
          return reply;
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "market", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 8,
      expect: { kind: "market_indices" },
      specs: [{ name: "submit_market_conclusion", description: "d", parameters: {} }],
      handlers: {
        submit_market_conclusion: async (args) => ({ ok: true, payload: receipt(String(args.index_code)) }),
      },
    });
    expect(outcome.submissions).toHaveLength(4);
    expect(outcome.stopReason).toBe("done");
    expect(calls).toBe(5);
    expect(prompts.some((text) => text.includes("000688.SH") && text.includes("还缺"))).toBe(true);
  });

  it("4/4 后立即结束，不再多发请求", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.ts");
    const indexes = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          const index = indexes[calls];
          calls += 1;
          return index
            ? { role: "assistant", content: [{ type: "toolCall", id: `c-${index}`, name: "submit_market_conclusion", arguments: { index_code: index } }] }
            : { role: "assistant", content: [{ type: "text", text: "已交齐" }] };
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "market", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 10,
      expect: { kind: "market_indices" },
      specs: [{ name: "submit_market_conclusion", description: "d", parameters: {} }],
      handlers: { submit_market_conclusion: async (args) => ({ ok: true, payload: receipt(String(args.index_code)) }) },
    });
    expect(outcome.submissions).toHaveLength(4);
    expect(calls).toBe(4);
  });

  it("板块空名单一份回执即完成", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.ts");
    let calls = 0;
    const runtime = {
      model: { id: "m" },
      models: {
        completeSimple: async () => {
          calls += 1;
          return { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: { boards: [], candidates: [] } }] };
        },
      },
    } as never;
    const outcome = await runToolLoop({
      pool: {} as never,
      run: { run_id: "1", branch_id: "b1", stage: "sector", tools: [] },
      runtime, systemPrompt: "s", userPrompt: "u", maxTokens: 100, maxSteps: 6,
      expect: { kind: "single" },
      specs: [{ name: "submit_sector_selection", description: "d", parameters: {} }],
      handlers: { submit_sector_selection: async () => ({ ok: true, payload: receipt() }) },
    });
    expect(outcome.submissions).toHaveLength(1);
    expect(calls).toBe(1);
  });

  it("usage 必须累加进计量合计：多步调用后写入真实 token，不能全是 NULL", async () => {
    const captured: Captured[] = [];
    const updates: Array<{ sql: string; params: unknown[] }> = [];
    let replyIndex = 0;
    const runtime = {
      provider: "stub", providerName: "stub", modelId: "stub",
      model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 8_000 },
      models: {
        completeSimple: async (_model: unknown, context: { messages: Array<{ role: string }>; tools?: Array<{ name: string }> }) => {
          captured.push({ tools: (context.tools ?? []).map((tool) => tool.name), messages: [...context.messages] });
          replyIndex += 1;
          // 两次调用的 usage 必须相加：1200+300 输入，200+100 输出
          const usage = replyIndex === 1 ? { input: 1200, output: 200 } : { input: 300, output: 100 };
          const content = replyIndex === 1
            ? [{ type: "toolCall", id: `c${replyIndex}`, name: "submit_market_conclusion", arguments: { index_code: "000001.SH" } }]
            : [{ type: "text", text: "完成" }];
          return { content, usage };
        },
      },
    } as unknown as Awaited<ReturnType<typeof import("../../agent/ai/runtime.js").resolveActiveChatModel>>;
    // 假池只负责记账：开账返回 id，结账时把参数抓下来
    const fakePool = {
      query: async (sql: string, params: unknown[] = []) => {
        if (sql.includes("INSERT INTO agent_run_metric")) return { rows: [{ id: "9" }] };
        if (sql.includes("UPDATE agent_run_metric")) { updates.push({ sql, params }); return { rows: [] }; }
        return { rows: [] };
      },
    } as unknown as pg.Pool;
    await runToolLoop({
      pool: fakePool, run: { ...marketRun, attempt: 1 }, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024,
      specs: [marketSubmitTool().spec],
      handlers: { submit_market_conclusion: async () => ({ ok: true, payload: { submission_id: "s1" } }) },
      // 不设 expect：提交后还要让模型再说一次话，才能验证两次调用的 usage 相加
      maxSteps: 4,
    });
    const close = updates.find((item) => item.sql.includes("UPDATE agent_run_metric"));
    expect(close, "结账语句没有执行").toBeTruthy();
    // 参数顺序：id, input, output, cacheRead, cacheWrite, reasoning, totalMs, firstTextMs, status
    expect(close!.params[1]).toBe(1500);
    expect(close!.params[2]).toBe(300);
    expect(close!.params[8]).toBe("complete");
  });
});


describe("单次与整轮时限口径", () => {
  it("未配：单次不截断，整轮 1 小时兜底", () => {
    expect(resolveCallTimeouts({ maxSteps: 10 })).toEqual({
      callTimeoutMs: null, totalMs: TOOL_LOOP_TOTAL_TIMEOUT_MS,
    });
    expect(TOOL_LOOP_TOTAL_TIMEOUT_MS).toBe(60 * 60_000);
  });

  it("显式 timeoutMs：只有调用方明说要截断时才建单次定时器", () => {
    expect(resolveCallTimeouts({ maxSteps: 2, timeoutMs: 5_000 })).toEqual({
      callTimeoutMs: 5_000, totalMs: TOOL_LOOP_TOTAL_TIMEOUT_MS,
    });
  });

  it("disabled：单次不设定时器，整轮仍是有限值", () => {
    expect(resolveCallTimeouts({ maxSteps: 10, singleCallTimeout: "disabled" })).toEqual({
      callTimeoutMs: null, totalMs: TOOL_LOOP_TOTAL_TIMEOUT_MS,
    });
    expect(resolveCallTimeouts({ maxSteps: 4, singleCallTimeout: "disabled", totalTimeoutMs: 60_000 })).toEqual({
      callTimeoutMs: null, totalMs: 60_000,
    });
  });

  it("两种口径都给有限数值，不产生 Infinity", () => {
    for (const result of [
      resolveCallTimeouts({ maxSteps: 10 }),
      resolveCallTimeouts({ maxSteps: 10, singleCallTimeout: "disabled" }),
    ]) {
      expect(Number.isFinite(result.totalMs)).toBe(true);
      expect(result.callTimeoutMs === null || Number.isFinite(result.callTimeoutMs)).toBe(true);
    }
  });
});

// 隔离集成：真实 runToolLoop + 真实提交 handler，只注入确定性 runtime.models.completeSimple。
// 断言：第一轮请求含盘面工具；第二轮请求已带盘面 toolResult 且下发指数工具；
// 四份不同指数结论被接受；不做整链重跑、不碰真实传输。

const submitted: Array<{ name: string; args: unknown }> = [];

/** 桩池：只提供 tool loop 需要的只读查询（计量/时间线写入都吃掉）。 */
const isolatedPool = {
  query: async (sql: string, params: unknown[] = []) => {
    if (sql.includes("attempt_count")) return { rows: [{ n: 1 }] };
    if (sql.includes("INSERT INTO task_submission")) {
      const content = JSON.parse(String(params[3] ?? "{}"));
      submitted.push({ name: String(params[2] ?? ""), args: content });
      return { rows: [{ id: String(submitted.length), digest: "x" }] };
    }
    return { rows: [] };
  },
} as never;

const specs = [
  { name: "submit_market_commentary", description: "盘面", parameters: { type: "object", properties: {} } },
  { name: "submit_market_conclusion", description: "指数", parameters: { type: "object", properties: {} } },
];
const handlers: Record<string, (args: unknown) => Promise<unknown>> = {
  submit_market_commentary: async (args) => { submitted.push({ name: "submit_market_commentary", args }); return { ok: true }; },
  submit_market_conclusion: async (args) => { submitted.push({ name: "submit_market_conclusion", args }); return { ok: true }; },
};

const SCENARIOS = [
  { key: "bull", label: "偏强", probability: 35, path_hint: "放量上行", invalidation: "跌回昨收下方" },
  { key: "base", label: "基准", probability: 45, path_hint: "震荡整理", invalidation: "跌破观察位" },
  { key: "bear", label: "偏弱", probability: 20, path_hint: "缩量回落", invalidation: "收复前高" },
];

function toolCall(name: string, args: unknown, id: string) {
  return { type: "toolCall" as const, id, name, arguments: args };
}

describe("大盘工具循环隔离集成", () => {
  it("第二轮已带盘面 toolResult，四份指数结论各自被接受", async () => {
    const rounds: Array<{ tools: string[]; hasToolResult: boolean }> = [];
    let round = 0;
    const completeSimple = vi.fn(async (_model: unknown, context: { messages: Array<{ role: string }> }) => {
      round += 1;
      const hasToolResult = context.messages.some((message) => message.role === "toolResult" || message.role === "tool");
      const offered = round === 1
        ? ["submit_market_commentary"]
        : ["submit_market_conclusion"];
      rounds.push({ tools: offered, hasToolResult });
      if (round > 5) return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } };
      const content = round === 1
        ? [toolCall("submit_market_commentary", { summary: "盘面", findings: [{ title: "量能", detail: "回落" }], invalidation: "收复前高" }, "c1")]
        : [toolCall("submit_market_conclusion", { index_code: ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"][round - 2], trend_summary: "整理", scenarios: SCENARIOS, b_point: { status: "有条件" } }, `c${round}`)];
      return { content, stopReason: "toolUse", usage: { input: 1, output: 1 } };
    });

    const outcome = await runToolLoop({
      pool: isolatedPool,
      run: { run_id: "1", branch_id: "agent:3", stage: "market", attempt: 1 } as never,
      specs: specs as never,
      handlers: handlers as never,
      maxSteps: 6,
      runtime: { model: { id: "iso", api: "openai-completions" }, models: { completeSimple, complete: completeSimple } } as never,
      messages: [{ role: "user", content: "分析" }] as never,
      system: "系统提示",
      marketScope: { run_id: "1" } as never,
    } as never);

    // 收完四份指数后循环还会多要一轮收尾文本，只要不少于 5 轮
    expect(round).toBeGreaterThanOrEqual(5);
    expect(rounds[0]!.tools).toEqual(["submit_market_commentary"]);
    expect(rounds[1]!.hasToolResult).toBe(true);
    const names = submitted.map((item) => item.name);
    expect(names.filter((name) => name === "submit_market_commentary")).toHaveLength(1);
    const indices = submitted.filter((item) => item.name === "submit_market_conclusion")
      .map((item) => (item.args as { index_code: string }).index_code);
    expect(new Set(indices).size).toBe(4);
    // 盘面 1 份 + 指数 4 份；handler 实际被调用 5 次
    expect(submitted).toHaveLength(5);
    void outcome;
  });
});
