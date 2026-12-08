// 真实模型请求参数：用请求替身断言硬输出上限、零自动重试、且请求里不带密钥。
// 不发起任何网络请求，也不读数据库设置。
import { beforeEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";
import type { MarketAgentRun } from "./market-expectation-service.js";

interface RecordedCall {
  options: Record<string, unknown> | undefined;
  systemPrompt: string;
  userText: string;
}

const calls: RecordedCall[] = [];
const reply = { text: "" };

vi.mock("../../agent/ai/runtime.js", () => ({
  resolveActiveChatModel: async () => ({
    provider: { provider_key: "stub-provider", api_protocol: "openai-completions", base_url: "http://127.0.0.1:1/v1" },
    model: { id: "stub-model", modelId: "stub-model", contextWindow: 1_000_000, maxTokens: 384_000 },
    models: {
      completeSimple: async (
        _model: unknown,
        context: { systemPrompt: string; messages: Array<{ content: Array<{ text: string }> }> },
        options: Record<string, unknown>,
      ) => {
        calls.push({
          options,
          systemPrompt: context.systemPrompt,
          userText: context.messages[0]!.content[0]!.text,
        });
        return { content: [{ type: "text", text: reply.text }] };
      },
    },
  }),
}));

const query = async (sql: string) => ({ rows: sql.startsWith("SELECT run_snapshot FROM job_run")
  ? [{ run_snapshot: {} }] : [] });
const pool = { query, connect: async () => ({ query, release: () => undefined }) } as unknown as pg.Pool;

function marketRun(): MarketAgentRun {
  return {
    kind: "postclose",
    date: "2026-11-25",
    plan_date: "2026-11-24",
    for_date: "2026-11-26",
    now: "2026-11-25T15:10:00+08:00",
    agent: {
      id: "1", version_id: "1", version_no: 1, model_id: "2",
      prompt_content: "你是大盘主分析师。", prompt_sha256: "0".repeat(64), tools: ["market_query"],
      model_key: "stub-model",
      // 冻结上限故意给小值，确认请求用的是冻结值而不是代码里的默认
      model_snapshot: { context_window: 1_000_000, max_tokens: 4096 },
    },
    facts: [{
      code: "000300.SH", name: "沪深300", kind: "index", date: "2026-11-25", open: 4015, high: 4045,
      low: 4010, close: 4040, prev_close: 4015, return_pct: 0.62, turnover: 1, channel: "seed",
      fetched_at: null, gaps: [],
    } as unknown as MarketAgentRun["facts"][number]],
    intraday: [],
    recap: { count: 0, texts: [] },
    messages: [],
    message_status: "none",
    unverified_messages: 0,
    memories: [],
  };
}

const MARKET_REPLY = JSON.stringify({
  scenarios: [
    { key: "bull", probability: 30, path_hint: "高开高走", invalidation: "跌破 3990" },
    { key: "base", probability: 50, path_hint: "震荡", invalidation: "跌破 3990" },
    { key: "bear", probability: 20, path_hint: "回落", invalidation: "跌破 3990" },
  ],
  rationale: "替身回复",
});

beforeEach(() => {
  calls.length = 0;
  reply.text = MARKET_REPLY;
});

describe("大盘执行器请求参数", () => {
  it("硬输出上限取版本冻结值，并真的发给供应商；零自动重试", async () => {
    const { createLlmMarketExecutor } = await import("./market-executor.js");
    const output = await createLlmMarketExecutor(pool)(marketRun());
    expect(output.generator).toBe("model");
    expect(calls).toHaveLength(1);
    expect(calls[0]!.options?.maxTokens).toBe(4096);
    expect(calls[0]!.options?.maxRetries).toBe(0);
    // 密钥不进入请求参数或提示词
    expect(JSON.stringify(calls[0]!.options)).not.toMatch(/sk-|api[_-]?key/iu);
    expect(calls[0]!.systemPrompt + calls[0]!.userText).not.toMatch(/sk-/u);
  });

  it("冻结上限高于 8k 时按冻结配置申请，不再统一收口到 8192", async () => {
    const { createLlmMarketExecutor } = await import("./market-executor.js");
    const run = marketRun();
    run.agent.model_snapshot = { context_window: 1_000_000, max_tokens: 128_000 };
    await createLlmMarketExecutor(pool)(run);
    expect(calls[0]!.options?.maxTokens).toBe(128_000);
  });
});

describe("关注池/自选执行器请求参数", () => {
  it.each([[true, 512], [false, 64_000]] as const)("自选研究有运行=%s 时按冻结上限 %i 下发", async (withRun, limit) => {
    const { createLlmWatchExecutor } = await import("./llm-agent-executor.js");
    const code = "600101.SH", date = "2026-11-25";
    reply.text = JSON.stringify({ points: ["判断"], evidence: [`market_bar:${code}:${date}`] });
    await createLlmWatchExecutor(pool)({
      date, question: "研究", item: { instrument_code: code }, facts: [{ code, date }],
      agent: { model_id: "2", prompt_content: "冻结正文", tools: [], model_snapshot: { max_tokens: limit } },
      ...(withRun ? { run: { run_id: "9", branch_id: "watch" } } : {}),
    } as never);
    expect(calls.map(call => call.options?.maxTokens)).toEqual([limit]);
  });

  it("复核执行器同样带硬输出上限与零重试", async () => {
    reply.text = JSON.stringify({ verdict: "revalidated", reason: "仍成立", evidence: ["pool_entry:1"] });
    const { createLlmPoolReviewExecutor } = await import("./llm-agent-executor.js");
    const executor = createLlmPoolReviewExecutor(pool);
    const output = await executor({
      date: "2026-11-25",
      entry: {
        id: "1", pool: "attention", instrument_code: "600101.SH", agent_id: "1", agent_version_id: "1",
        source_run_id: "1", source_ref: "sector:1:1:BK9001:600101.SH", entry_date: "2026-11-25",
        review_owner: "main_agent", status: "active", evidence: "证据甲", invalidation: "",
        invalidated_by_ref: null, invalidated_reason: null, last_reviewed_at: null,
        reviewed_by_agent_id: null, review_baseline_version_id: null, created_at: "", updated_at: "",
      } as never,
      reviewer: {
        agent_id: "1", version_id: "1", version_no: 1, tools: ["market_query"],
        model_snapshot: { context_window: 128_000, max_tokens: 2048 },
        prompt_content: "你是关注池复核 Agent（版本冻结正文）。",
      },
      facts: [
        { code: "600101.SH", date: "2026-11-26", close: 10.4, prev_close: 10.3, return_pct: 0.97 },
        { code: "600101.SH", date: "2026-11-25", close: 10.3, prev_close: 10.0, return_pct: 3 },
      ],
    });
    expect(output.verdict).toBe("revalidated");
    expect(calls[0]!.options?.maxTokens).toBe(2048);
    expect(calls[0]!.options?.maxRetries).toBe(0);
    // 系统提示词来自版本冻结正文，不是内置硬编码
    expect(calls[0]!.systemPrompt).toContain("版本冻结正文");
  });

  it("没有冻结提示词时显式失败，不拿内置文案顶替", async () => {
    const { createLlmPoolReviewExecutor } = await import("./llm-agent-executor.js");
    const executor = createLlmPoolReviewExecutor(pool);
    await expect(executor({
      date: "2026-11-26",
      entry: { id: "1", instrument_code: "600101.SH", evidence: "证据甲", source_ref: "sector:1:1:BK9001:600101.SH" } as never,
      reviewer: {
        agent_id: "1", version_id: "1", version_no: 1, tools: ["market_query"],
        model_snapshot: null, prompt_content: null,
      },
      facts: [{ code: "600101.SH", date: "2026-11-26", close: 10.4, prev_close: 10.3, return_pct: 0.97 }],
    })).rejects.toMatchObject({ code: "PROMPT_MISSING" });
  });
});
