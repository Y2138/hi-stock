// 板块分批提交：累积、显式完成、续跑只补缺项，以及输出预算不再统一封顶。
// 全程用假模型与假数据库，不触发线上模型、不改业务表。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import {
  resolveOutputBudget, runToolLoop, type AgentToolSpec, type RunToolContext,
} from "./agent-tool-loop.js";
import { mergeCandidateBatch, selectionFromStaged } from "./submission-service.js";

const pool = {} as unknown as pg.Pool;

const candidate = (code: string, extra: Record<string, unknown> = {}) => ({
  code, board_code: "881121.TI", reason: "理由", evidence_refs: ["M1"],
  indicators: [{ name: "成交额", value: "12.3", unit: "亿元", observed_at: "2026-12-01", evidence_ref: "M1" }],
  entry: {
    target_date: "2026-12-02", status: "待触发" as const, price_zone: "9.8-10.2",
    condition: "放量站上前高", invalidation: "跌破区间",
  },
  ...extra,
});

describe("候选批次累积", () => {
  it("已收候选不可覆盖，同一标的跨板块保留独立来源", () => {
    const first = mergeCandidateBatch([], [candidate("A")]);
    expect(() => mergeCandidateBatch(first, [candidate("A", { reason: "改过的理由" })])).toThrow("已接收");
    expect(mergeCandidateBatch(first, [candidate("A", { board_code: "B2" })])).toHaveLength(2);
  });
});

describe("显式完成才算交完", () => {
  it("未完成：报错里写清已收多少、还差 stage=complete", () => {
    const result = selectionFromStaged({
      legacy: null, boards: [{ board_code: "881121.TI", reason: "入选", evidence_refs: ["S1"] }],
      candidates: [candidate("600000.SH")], completed: false,
    });
    expect(result.ok).toBe(false);
    if (!result.ok) {
      expect(result.reason).toContain("未显式完成");
      expect(result.reason).toContain("板块 1 个");
      expect(result.reason).toContain("候选 1 只");
      expect(result.reason).toContain("stage=complete");
    }
  });

  it("合法空名单也是有效结论：空 boards + 已显式完成", () => {
    const result = selectionFromStaged({ legacy: null, boards: [], candidates: [], completed: true });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.selection.boards).toEqual([]);
      expect(result.selection.candidates).toEqual([]);
    }
  });

  it("旧的一次性提交优先沿用，不受分批状态影响", () => {
    const legacy = { boards: [{ board_code: "B1", reason: "旧", evidence_refs: [] }], candidates: [] };
    const result = selectionFromStaged({ legacy, boards: null, candidates: [], completed: false });
    expect(result.ok).toBe(true);
    if (result.ok) expect(result.selection).toBe(legacy);
  });
});

interface Captured { tools: string[] }

function runtimeWith(replies: Array<Array<{ type: string; [key: string]: unknown }>>, captured: Captured[]) {
  let index = 0;
  return {
    provider: "stub", providerName: "stub", modelId: "stub",
    model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 128_000 },
    models: {
      completeSimple: async (
        _model: unknown,
        context: { systemPrompt: string; messages: Array<{ role: string }>; tools?: Array<{ name: string }> },
      ) => {
        captured.push({ tools: (context.tools ?? []).map((tool) => tool.name) });
        const content = replies[Math.min(index, replies.length - 1)]!;
        index += 1;
        return { content };
      },
    },
  } as unknown as Awaited<ReturnType<typeof import("../../agent/ai/runtime.js").resolveActiveChatModel>>;
}

const sectorRun: RunToolContext = { run_id: "1600", branch_id: "agent:1", stage: "sector" };
const SUBMIT: AgentToolSpec = {
  name: "submit_sector_selection", description: "分批提交", parameters: { type: "object", properties: {} },
};

/** 提交替身：按 stage 返回进度回执；stage=complete 才是完成回执。 */
function stagedSubmit() {
  let seq = 0;
  return async (args: Record<string, unknown>) => {
    seq += 1;
    const stage = typeof args.stage === "string" ? args.stage : "sector_selection";
    const completed = stage === "complete" || stage === "sector_selection";
    return {
      ok: true,
      payload: { submission_id: `sub-${seq}`, stage, completed, boards_count: args.boards ? 1 : undefined },
    };
  };
}

describe("分批提交的完成判定", () => {
  it("先交板块再显式完成：没有 complete 之前不收工", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "b1", name: "submit_sector_selection", arguments: { stage: "boards", boards: [] } }],
      [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: { stage: "candidates", candidates: [] } }],
      [{ type: "toolCall", id: "d1", name: "submit_sector_selection", arguments: { stage: "complete" } }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: sectorRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 4096,
      specs: [SUBMIT], handlers: { submit_sector_selection: stagedSubmit() },
      expect: { kind: "sector" }, maxSteps: 6, reserveSubmitSteps: 3, requireToolCall: false,
    });
    expect(outcome.submissions).toHaveLength(3);
    expect(outcome.stopReason).toBe("done");
    // 进度批次只算进度：前两轮即便已接受，仍然继续要求完成
    expect(outcome.toolCalls.filter((name) => name === "submit_sector_selection")).toHaveLength(3);
  });

  it("只交了板块就停：不算完成，缺项写明要显式完成", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "b1", name: "submit_sector_selection", arguments: { stage: "boards", boards: [{ board_code: "B1" }] } }],
      [{ type: "text", text: "我交完了" }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: sectorRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 4096,
      specs: [SUBMIT], handlers: { submit_sector_selection: stagedSubmit() },
      expect: { kind: "sector" }, maxSteps: 2, reserveSubmitSteps: 1, requireToolCall: false,
    });
    // 只收到进度、没收到完成：循环不报 done，执行器据此判失败
    expect(outcome.submissions).toHaveLength(1);
    expect(outcome.submissions[0]!.stage).toBe("boards");
    expect(outcome.submissions.some((receipt) => (receipt as { completed?: boolean }).completed)).toBe(false);
    expect(outcome.stopReason).toBe("max_steps");
  });

  it("旧的一次性提交仍然算完成", async () => {
    const captured: Captured[] = [];
    const runtime = runtimeWith([
      [{ type: "toolCall", id: "l1", name: "submit_sector_selection", arguments: { boards: [], candidates: [] } }],
    ], captured);
    const outcome = await runToolLoop({
      pool, run: sectorRun, runtime, systemPrompt: "系统", userPrompt: "用户", maxTokens: 4096,
      specs: [SUBMIT], handlers: { submit_sector_selection: stagedSubmit() },
      expect: { kind: "sector" }, maxSteps: 4, requireToolCall: false,
    });
    expect(outcome.submissions).toHaveLength(1);
    expect(outcome.stopReason).toBe("done");
  });
});

describe("输出预算按冻结配置给，不再统一封顶", () => {
  it("冻结 128k 就按 128k 申请，不再被切到 16384", () => {
    expect(resolveOutputBudget({ max_tokens: 128_000 }, 128_000)).toBe(128_000);
    expect(resolveOutputBudget({ max_tokens: 32_000 }, 128_000)).toBe(32_000);
  });
  it("冻结配置缺失时退回模型自身配置，两者都没有才用安全默认", () => {
    expect(resolveOutputBudget(null, 64_000)).toBe(64_000);
    expect(resolveOutputBudget(null, 0)).toBe(8_192);
  });
});
