// 盘前消息采集：检索收束、时间窗口兜底、提交被拒的有限纠正、空结果与失败分类（模型替身，不发付费请求）。
import { describe, expect, it, vi } from "vitest";
import type pg from "pg";
import { runToolLoop, type AgentToolSpec, type RunToolContext } from "./agent-tool-loop.js";
import { ApiError } from "../../http/router.js";
import { newsFailureMessage } from "./news-service.js";
import { webToolsFor } from "./web-tools.js";

const pool = {} as unknown as pg.Pool;

interface Captured { tools: string[] }

function runtimeWith(
  replies: Array<Array<{ type: string; [key: string]: unknown }>>,
  captured: Captured[],
  afterReply?: () => void,
) {
  let index = 0;
  return {
    provider: "stub", providerName: "stub", modelId: "stub",
    model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 16_000 },
    models: {
      completeSimple: async (
        _model: unknown,
        context: { systemPrompt: string; messages: Array<{ role: string }>; tools?: Array<{ name: string }> },
      ) => {
        captured.push({ tools: (context.tools ?? []).map((tool) => tool.name) });
        const content = replies[Math.min(index, replies.length - 1)]!;
        index += 1;
        afterReply?.();
        return { content };
      },
    },
  } as unknown as Awaited<ReturnType<typeof import("../../agent/ai/runtime.js").resolveActiveChatModel>>;
}

const newsRun: RunToolContext = { run_id: "1511", branch_id: "agent:1", stage: "news" };

const SUBMIT: AgentToolSpec = {
  name: "submit_market_news",
  description: "提交盘前消息",
  parameters: { type: "object", properties: {} },
};

const SEARCH = (id: string) => ({ type: "toolCall", id, name: "web_search", arguments: { query: "公告" } });
const SUBMIT_CALL = (id: string, items: unknown[] = [{}]) =>
  ({ type: "toolCall", id, name: "submit_market_news", arguments: { items } });

/** 提交工具替身：第一次按给定错误码拒绝，之后接受并返回回执。 */
function submitHandler(options: { rejectFirst?: string; items?: number } = {}) {
  let calls = 0;
  return async (args: Record<string, unknown>) => {
    calls += 1;
    if (options.rejectFirst && calls === 1) {
      // 真实提交服务用 ApiError 抛出具体拒绝码，循环按码回喂给模型
      throw new ApiError(400, options.rejectFirst, "target_date 必须是 YYYY-MM-DD");
    }
    const items = Array.isArray(args.items) ? args.items.length : (options.items ?? 0);
    return { ok: true, payload: { submission_id: `snap-${calls}`, item_count: items, gaps: [] } };
  };
}

function search(results: Array<Array<{ url: string }>>) {
  let index = 0;
  return webToolsFor(pool, ["web_search"], {
    research: {
      search: async () => {
        const page = results[Math.min(index, results.length - 1)]!;
        index += 1;
        return page.map((item, at) => ({
          title: `结果${at}`, url: item.url, domain: "example.com",
          publishedAt: null, fetchedAt: new Date().toISOString(), snippet: "摘要",
        }));
      },
    },
  });
}

describe("盘前消息采集的检索收束与提交纠正", () => {
  it("第一轮就提交：不再多余检索", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([[{ type: "toolCall", id: "c1", name: "submit_market_news", arguments: { items: [{}, {}] } }]], captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...search([[{ url: "https://example.com/a" }]]).specs],
      handlers: { submit_market_news: submitHandler(), ...search([[{ url: "https://example.com/a" }]]).handlers },
      expect: { kind: "single" }, reserveSubmitSteps: 2,
      searchPolicy: { maxSearches: 6, staleRoundsToStop: 2 },
      maxSteps: 12, requireToolCall: false,
    });
    expect(outcome.submissions).toHaveLength(1);
    expect(outcome.search_closed).toBe(false);
    expect(outcome.steps).toBe(1);
  });

  it("连续检索不到新增来源：收束成只给提交工具，然后提交空结果并写明已核查", async () => {
    const captured: Captured[] = [];
    const web = search([[{ url: "https://example.com/a" }]]);
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "s1", name: "web_search", arguments: { query: "一" } }],
      [{ type: "toolCall", id: "s2", name: "web_search", arguments: { query: "二" } }],
      [{ type: "toolCall", id: "s3", name: "web_search", arguments: { query: "三" } }],
      [{ type: "toolCall", id: "sub", name: "submit_market_news", arguments: { items: [], gaps: ["已核查无可核消息"] } }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...web.specs],
      handlers: { ...web.handlers, submit_market_news: submitHandler() },
      expect: { kind: "single" }, reserveSubmitSteps: 2,
      searchPolicy: { maxSearches: 6, staleRoundsToStop: 2 },
      maxSteps: 12, requireToolCall: false,
    });
    // 第 2、3 轮都没有新增来源：收束后第 4 次调用只开放提交工具
    expect(captured[3]!.tools).toEqual(["submit_market_news"]);
    expect(outcome.search_closed).toBe(true);
    expect(outcome.submissions).toHaveLength(1);
    // 空结果也算提交：不把"没查到"伪装成有消息
    expect(outcome.toolCalls).toContain("submit_market_news");
  });

  it("显式设了轮数上限才按轮数收束，不会把 12 步全花在搜索上", async () => {
    const captured: Captured[] = [];
    const pages = Array.from({ length: 8 }, (_, index) => [{ url: `https://example.com/p${index}` }]);
    const web = search(pages);
    const replies = Array.from({ length: 8 }, (_, index) => [
      { type: "toolCall", id: `s${index}`, name: "web_search", arguments: { query: `q${index}` } },
    ]);
    replies.push([{ type: "toolCall", id: "sub", name: "submit_market_news", arguments: { items: [{}] } }]);
    const runtime = runtimeWith(replies, captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...web.specs],
      handlers: { ...web.handlers, submit_market_news: submitHandler() },
      expect: { kind: "single" }, reserveSubmitSteps: 2,
      searchPolicy: { maxSearches: 3, staleRoundsToStop: 2 },
      maxSteps: 12, requireToolCall: false,
    });
    expect(outcome.search_closed).toBe(true);
    // 第 4 次模型调用已经拿不到 web_search
    expect(captured[3]!.tools).toEqual(["submit_market_news"]);
    expect(outcome.submissions).toHaveLength(1);
  });

  it("提交被拒：记下具体码，只让模型改同一条提交，不重新检索", async () => {
    const captured: Captured[] = [];
    const web = search([[{ url: "https://example.com/a" }]]);
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "sub1", name: "submit_market_news", arguments: { items: [{}] } }],
      [{ type: "toolCall", id: "sub2", name: "submit_market_news", arguments: { items: [{}] } }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...web.specs],
      handlers: { ...web.handlers, submit_market_news: submitHandler({ rejectFirst: "BAD_REQUEST" }) },
      expect: { kind: "single" }, reserveSubmitSteps: 2,
      searchPolicy: { maxSearches: 6, staleRoundsToStop: 2 },
      maxSteps: 12, requireToolCall: false,
    });
    expect(outcome.rejections).toEqual([{ tool: "submit_market_news", code: "BAD_REQUEST" }]);
    expect(outcome.submissions).toHaveLength(1);
    // 被拒之后的下一轮只剩提交工具：不允许重开检索
    expect(captured[1]!.tools).toEqual(["submit_market_news"]);
  });

  it("失败分类：被拒 / 已收束未提交 / 其它原因分开报", () => {
    expect(newsFailureMessage({ rejections: [{ tool: "submit_market_news", code: "EVIDENCE_MISSING" }], search_closed: true, stopReason: "max_steps" }))
      .toContain("提交被拒 1 次，最后拒绝码 EVIDENCE_MISSING");
    expect(newsFailureMessage({ rejections: [], search_closed: true, stopReason: "max_steps" }))
      .toContain("检索已按策略收束");
    expect(newsFailureMessage({ rejections: [], search_closed: false, stopReason: "done" }))
      .toContain("模型没有调用 submit_market_news");
  });
});

// 盘前消息的实际参数：不设步数、不设轮数，结束只靠模型自己提交、「连续无新来源」和时间窗口。
describe("盘前消息采集：不设步数与轮数上限", () => {
  const unbounded = { maxSteps: Number.POSITIVE_INFINITY, expect: { kind: "single" as const }, requireToolCall: false };

  it("一直有新来源就一直检索，不会被轮数收束；模型提交后结束", async () => {
    const captured: Captured[] = [];
    const web = search(Array.from({ length: 8 }, (_, index) => [{ url: `https://example.com/p${index}` }]));
    const replies = Array.from({ length: 8 }, (_, index) => [SEARCH(`s${index}`)]);
    replies.push([SUBMIT_CALL("sub")]);
    const runtime = runtimeWith(replies, captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...web.specs], handlers: { ...web.handlers, submit_market_news: submitHandler() },
      searchPolicy: { staleRoundsToStop: 2 }, totalTimeoutMs: 10 * 60_000,
      ...unbounded,
    });
    expect(outcome.search_closed).toBe(false);
    expect(outcome.steps).toBe(9);
    expect(outcome.submissions).toHaveLength(1);
  });

  it("距整轮时限不足预留量：只留提交工具，提交后结束", async () => {
    const captured: Captured[] = [];
    const web = search([[{ url: "https://example.com/a" }]]);
    const runtime = runtimeWith([[SUBMIT_CALL("sub", [])]], captured);
    const outcome = await runToolLoop({
      pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: [SUBMIT, ...web.specs], handlers: { ...web.handlers, submit_market_news: submitHandler() },
      searchPolicy: { staleRoundsToStop: 2 },
      // 预留量大于整轮时限：第一步起就在收尾
      totalTimeoutMs: 60_000, closeReserveMs: 120_000,
      ...unbounded,
    });
    expect(captured[0]!.tools).toEqual(["submit_market_news"]);
    expect(outcome.steps).toBe(1);
    expect(outcome.submissions).toHaveLength(1);
  });

  it("时间窗口用尽仍未提交：按超时失败", async () => {
    vi.useFakeTimers();
    try {
      const captured: Captured[] = [];
      const web = search([[{ url: "https://example.com/a" }]]);
      const runtime = runtimeWith([[SEARCH("s1")]], captured, () => vi.setSystemTime(Date.now() + 61_000));
      await expect(runToolLoop({
        pool, run: newsRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
        specs: [SUBMIT, ...web.specs], handlers: { ...web.handlers, submit_market_news: submitHandler() },
        searchPolicy: { staleRoundsToStop: 2 }, totalTimeoutMs: 60_000, closeReserveMs: 10_000,
        ...unbounded,
      })).rejects.toMatchObject({ code: "AGENT_TIMEOUT" });
    } finally {
      vi.useRealTimers();
    }
  });
});
