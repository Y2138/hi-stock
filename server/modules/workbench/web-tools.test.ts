// 网页工具接线：只有冻结版本授权了才给工具；输入校验显式失败；外部资料标注不可信。

import { describe, expect, it } from "vitest";
import type pg from "pg";
import { validateWebFetchInput, validateWebSearchInput, webToolsFor } from "./web-tools.js";
import type { WebFetchProvider } from "../../agent/web-fetch-provider.js";
import type { WebResearchProvider } from "../../agent/web-research-provider.js";
import { runWebAwareJsonTask } from "./llm-agent-executor.js";
import { WebSourceLedger, buildWebEvidence } from "./web-evidence.js";

const pool = {} as unknown as pg.Pool;

describe("网页工具授权", () => {
  it("没有授权就不给工具", () => {
    const tools = webToolsFor(pool, []);
    expect(tools.specs).toHaveLength(0);
    expect(Object.keys(tools.handlers)).toHaveLength(0);
  });

  it("授权 web_search/web_fetch 才挂两者，顺序不影响", () => {
    const tools = webToolsFor(pool, ["submit_sector_selection", "web_fetch", "web_search"]);
    expect(tools.specs.map((spec) => spec.name).sort()).toEqual(["web_fetch", "web_search"]);
    expect(typeof tools.handlers.web_fetch).toBe("function");
    expect(typeof tools.handlers.web_search).toBe("function");
  });

  it("只授权 web_fetch 时不给 web_search", () => {
    const tools = webToolsFor(pool, ["web_fetch"]);
    expect(tools.specs.map((spec) => spec.name)).toEqual(["web_fetch"]);
    expect(tools.handlers.web_search).toBeUndefined();
  });
});

describe("网页工具输入校验", () => {
  it("web_fetch 只接受 http/https 且不得内嵌凭据", () => {
    expect(validateWebFetchInput({ url: "https://example.com/a" })).toMatchObject({ url: "https://example.com/a" });
    expect(() => validateWebFetchInput({ url: "file:///etc/passwd" })).toThrow(/http\/https/u);
    expect(() => validateWebFetchInput({ url: "https://user:pw@example.com/" })).toThrow(/凭据/u);
    expect(() => validateWebFetchInput({ url: "example.com/a" })).toThrow(/合法地址/u);
    expect(() => validateWebFetchInput({ url: "https://example.com/", max_chars: 10 })).toThrow(/max_chars/u);
  });

  it("web_search 校验查询、域名与结果数", () => {
    expect(validateWebSearchInput({ query: "  PCB 供应 " })).toMatchObject({ query: "PCB 供应", max_results: 8 });
    expect(() => validateWebSearchInput({ query: "" })).toThrow(/query/u);
    expect(() => validateWebSearchInput({ query: "x", domains: ["a b.com"] })).toThrow(/主机名/u);
    expect(() => validateWebSearchInput({ query: "x", max_results: 99 })).toThrow(/max_results/u);
  });
});

describe("网页工具执行", () => {
  it("抓取结果标注外部不可信，并透传正文", async () => {
    const fetchProvider: WebFetchProvider = {
      async fetch() {
        return {
          url: "https://example.com/a", domain: "example.com", status: 200, contentType: "text/html",
          fetchedAt: "2026-11-26T00:00:00.000Z", title: "示例", text: "正文", truncated: false,
        };
      },
    };
    const tools = webToolsFor(pool, ["web_fetch"], { fetch: fetchProvider });
    const result = await tools.handlers.web_fetch({ url: "https://example.com/a" });
    expect(result.ok).toBe(true);
    expect(result.payload).toMatchObject({ external_untrusted: true, domain: "example.com", text: "正文" });
  });

  it("检索结果标注外部不可信，并带上来源", async () => {
    const research: WebResearchProvider = {
      async search() {
        return [{
          title: "示例", url: "https://example.com/a", domain: "example.com",
          publishedAt: null, fetchedAt: "2026-11-26T00:00:00.000Z", snippet: "摘要",
        }];
      },
    };
    const tools = webToolsFor(pool, ["web_search"], { research });
    const result = await tools.handlers.web_search({ query: "示例", max_results: 3 });
    expect(result.ok).toBe(true);
    expect((result.payload as { sources: unknown[] }).sources).toHaveLength(1);
    expect(result.payload).toMatchObject({ external_untrusted: true });
  });

  it("非法输入以 TOOL_INPUT_INVALID 显式失败", async () => {
    const tools = webToolsFor(pool, ["web_fetch"]);
    await expect(tools.handlers.web_fetch({ url: "ftp://example.com/a" }))
      .rejects.toMatchObject({ code: "TOOL_INPUT_INVALID" });
  });
});

// 所有内置模型任务都按冻结授权下发 web_search / web_fetch：这里验请求里的工具定义与轮次衔接。


interface CapturedTool { name: string; description?: string; parameters?: unknown }
interface Captured { tools: CapturedTool[]; messages: Array<{ role: string; content?: unknown }> }

function runtimeWith(replies: Array<Array<{ type: string; [key: string]: unknown }>>, captured: Captured[]) {
  let index = 0;
  return {
    provider: "stub", providerName: "stub", modelId: "stub",
    model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 16_000 },
    models: {
      completeSimple: async (
        _model: unknown,
        context: { systemPrompt: string; messages: Array<{ role: string }>; tools?: CapturedTool[] },
      ) => {
        captured.push({ tools: (context.tools ?? []).map((tool) => ({ ...tool })), messages: [...context.messages] });
        const content = replies[Math.min(index, replies.length - 1)]!;
        index += 1;
        return { content };
      },
    },
  } as unknown as Awaited<ReturnType<typeof import("../../agent/ai/runtime.js").resolveActiveChatModel>>;
}

const run = { run_id: "9001", branch_id: "agent:6", attempt: 1 };

describe("联网工具下发口径", () => {
  it("授权了两个网页工具：请求里同时带名称、描述与参数 Schema", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([[{ type: "text", text: "{\"ok\":true}" }]], captured);
    await runWebAwareJsonTask(pool, {
      run, stage: "watch", tools: ["market", "financial", "web_search", "web_fetch"],
      modelId: null, modelSnapshot: null, systemPrompt: "系统", userPrompt: "用户", runtime,
    });
    const tools = captured[0]!.tools;
    expect(tools.map((tool) => tool.name).sort()).toEqual(["web_fetch", "web_search"]);
    for (const tool of tools) {
      expect(typeof tool.description).toBe("string");
      expect(tool.description!.length).toBeGreaterThan(0);
      expect(tool.parameters).toMatchObject({ type: "object" });
    }
    // 复盘/复核/自选这类任务不套大盘或板块的提交工具
    expect(tools.some((tool) => tool.name.startsWith("submit_"))).toBe(false);
  });

  it("只授权一个就只下发一个；没有授权一个都不下发", async () => {
    const onlySearch: Captured[] = [];
    await runWebAwareJsonTask(pool, {
      run, stage: "pool_review", tools: ["market", "web_search"],
      modelId: null, modelSnapshot: null, systemPrompt: "系统", userPrompt: "用户",
      runtime: runtimeWith([[{ type: "text", text: "{}" }]], onlySearch),
    });
    expect(onlySearch[0]!.tools.map((tool) => tool.name)).toEqual(["web_search"]);

    const none: Captured[] = [];
    await runWebAwareJsonTask(pool, {
      run, stage: "recap", tools: ["market", "submit_market_conclusion"],
      modelId: null, modelSnapshot: null, systemPrompt: "系统", userPrompt: "用户",
      runtime: runtimeWith([[{ type: "text", text: "{}" }]], none),
    });
    expect(none[0]!.tools).toEqual([]);
  });

  it("查证结果进入下一轮模型输入，正文可用于后续契约解析", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "c1", name: "web_search", arguments: { query: "公开新闻" } }],
      [{ type: "text", text: "{\"summary\":\"ok\"}" }],
    ], captured);
    // 用替身 provider 跑真实 handler：不联网也能验证"结果回喂 + 证据入账"
    const evidence = new Map<string, { fetched_at: string; has_body: boolean }>();
    const stub = webToolsFor(pool, ["web_search"], {
      evidence,
      research: {
        search: async () => [{
          title: "示例", url: "https://example.com/a", snippet: "摘要",
          fetchedAt: "2026-11-30T08:00:00.000Z",
        }],
      },
    });
    const outcome = await runToolLoop({
      pool, run: { ...run, stage: "watch", tools: ["web_search"] }, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: stub.specs, handlers: stub.handlers,
      expect: { kind: "text" }, maxSteps: 3, requireToolCall: false,
    });
    expect(outcome.text).toContain("summary");
    expect(outcome.toolCalls).toEqual(["web_search"]);
    expect(evidence.has("https://example.com/a")).toBe(true);
    // 第二次模型调用能看到工具结果
    expect(captured[1]!.messages.some((message) => message.role === "toolResult")).toBe(true);
  });

  it("检索收尾轮不再给工具：把最后一次调用留给正文结论", async () => {
    const { runToolLoop } = await import("./agent-tool-loop.js");
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "c1", name: "web_search", arguments: { query: "一" } }],
      [{ type: "toolCall", id: "c2", name: "web_search", arguments: { query: "二" } }],
      [{ type: "text", text: "{\"summary\":\"最终\"}" }],
    ], captured);
    const stub = webToolsFor(pool, ["web_search"], { research: { search: async () => [] } });
    const outcome = await runToolLoop({
      pool, run: { ...run, stage: "watch", tools: ["web_search"] }, runtime,
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 2048,
      specs: stub.specs, handlers: stub.handlers,
      expect: { kind: "text" }, maxSteps: 3, requireToolCall: false,
    });
    // 前两轮带着工具，最后一轮收窄成空列表，模型只能给正文
    expect(captured[0]!.tools.map((tool) => tool.name)).toEqual(["web_search"]);
    expect(captured[1]!.tools.map((tool) => tool.name)).toEqual(["web_search"]);
    expect(captured[2]!.tools).toEqual([]);
    expect(outcome.text).toContain("最终");
    expect(outcome.stopReason).toBe("done");
  });

  it("受控来源只来自工具返回：带发布时间、抓取时点与行情日", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "c1", name: "web_search", arguments: { query: "公开公告" } }],
      [{ type: "toolCall", id: "c2", name: "web_fetch", arguments: { url: "https://example.com/news/1" } }],
      [{ type: "text", text: "{\"ok\":1}" }],
    ], captured);
    const task = await runWebAwareJsonTask(pool, {
      run, stage: "watch", tools: ["web_search", "web_fetch"],
      modelId: null, modelSnapshot: null, systemPrompt: "系统", userPrompt: "用户", runtime,
      maxSteps: 3,
      webDeps: {
        research: {
          search: async () => [{
            title: "公告", url: "https://example.com/news/1", domain: "example.com",
            publishedAt: "2026-11-27T09:00:00.000Z", fetchedAt: "2026-11-30T09:10:00.000Z", snippet: "摘要",
          }],
        },
        fetch: {
          fetch: async () => ({
            url: "https://example.com/news/1", domain: "example.com", status: 200,
            contentType: "text/html", fetchedAt: "2026-11-30T09:11:00.000Z",
            title: "公告正文", text: "正文".repeat(200), truncated: false,
          }),
        },
      },
    });
    const [source] = task.ledger.list();
    expect(task.ledger.size).toBe(1);
    // 同一 URL 检索命中 + 抓正文合并成一条：保留发布时间与"有正文"
    expect(source!.published_at).toBe("2026-11-27T09:00:00.000Z");
    expect(source!.has_body).toBe(true);
    expect(source!.kind).toBe("fetched_body");

    const evidence = buildWebEvidence({
      marketDate: "2026-11-27", ledger: task.ledger, allow: true,
      now: () => new Date("2026-11-30T09:12:00.000Z"),
    });
    expect(evidence).toMatchObject({ market_date: "2026-11-27", checked_at: "2026-11-30T09:12:00.000Z" });
    expect(evidence!.sources).toHaveLength(1);

    // 回放不挂今天的网页：历史运行仍按原截止封闭
    expect(buildWebEvidence({ marketDate: "2026-11-27", ledger: task.ledger, allow: false })).toBeNull();
    expect(buildWebEvidence({ marketDate: "2026-11-27", ledger: new WebSourceLedger(), allow: true })).toBeNull();
  });
});
