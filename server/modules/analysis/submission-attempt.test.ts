// 分支回执的代次绑定：真实工具处理器把"本次领取代次"交给受理服务，
// 被回收的旧尝试既写不进回执，也不能靠重放回执冒充成功。
// 只替身模型与受理服务；Handler→执行器→工具循环的接线是真实代码。
import { describe, expect, it, vi } from "vitest";
import type pg from "pg";
import { createSectorAnalysisHandler } from "./sector-handler.js";
import type { PipelineRunContext } from "./types.js";
import type { SectorExecutor, SectorRunInput } from "../workbench/sector-analysis.js";

const seen: Array<Record<string, unknown>> = [];

vi.mock("../workbench/submission-service.js", () => ({
  submitSectorSelection: async (_pool: unknown, input: Record<string, unknown>) => {
    seen.push(input);
    return { submission_id: "s1", branch_id: input.branch_id, reused: false, completed: false };
  },
  submitMarketConclusion: async (_pool: unknown, input: Record<string, unknown>) => {
    seen.push(input);
    return { submission_id: "s2", branch_id: input.branch_id, reused: false };
  },
  readSectorStagedSelection: async () => ({ legacy: null, boards: null, candidates: [], completed: false }),
  SECTOR_STAGE: { boards: "sector_boards", candidates: "sector_candidates", complete: "sector_complete", legacy: "sector_selection" },
}));

const { runToolLoop } = await import("../workbench/agent-tool-loop.js");

function runtimeWith(replies: Array<Array<{ type: string; [key: string]: unknown }>>) {
  let index = 0;
  return {
    provider: "stub", providerName: "stub", modelId: "stub",
    model: { id: "stub", modelId: "stub", contextWindow: 200_000, maxTokens: 8_000 },
    models: {
      completeSimple: async () => {
        const content = replies[Math.min(index, replies.length - 1)]!;
        index += 1;
        return { content };
      },
    },
  } as never;
}

const toolCall = [{ type: "toolCall", id: "c1", name: "submit_sector_selection", arguments: { boards: [], candidates: [] } }];
const finished = [{ type: "text", text: "完成" }];

describe("回执按领取代次绑定（真实工具处理器）", () => {
  it("循环没给代次时按 job_run.attempt_count 解析出真实代次，交给受理服务", async () => {
    seen.length = 0;
    // 空库替身：工具循环按运行号读回第 4 次尝试；模型配额表为空（未配置）时不占槽
    const pool = { query: async (sql: string) => (sql.includes("model_call_slot")
      ? { rows: [], rowCount: 0 } : { rows: [{ n: 4 }], rowCount: 1 }) } as unknown as pg.Pool;
    await runToolLoop({
      pool,
      run: { run_id: "777", branch_id: "agent:1", stage: "sector" },
      runtime: runtimeWith([toolCall, finished]),
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024,
    });
    expect(seen).toHaveLength(1);
    expect(seen[0]).toMatchObject({ run_id: "777", branch_id: "agent:1", attempt: 4 });
  });

  it("运行器已给出代次时原样透传，不被库内值覆盖", async () => {
    seen.length = 0;
    const pool = { query: async (sql: string) => (sql.includes("model_call_slot")
      ? { rows: [], rowCount: 0 } : { rows: [{ n: 99 }], rowCount: 1 }) } as unknown as pg.Pool;
    await runToolLoop({
      pool,
      run: { run_id: "777", branch_id: "agent:1", stage: "sector", attempt: 3 },
      runtime: runtimeWith([toolCall, finished]),
      systemPrompt: "系统", userPrompt: "用户", maxTokens: 1024,
    });
    expect(seen[0]).toMatchObject({ attempt: 3 });
  });
});

const ctx: PipelineRunContext = {
  runId: "501", domain: "sector", tradeDate: "2026-12-02", forDate: "2026-12-03",
  sessionPhase: "intraday", analysisAt: new Date("2026-12-02T02:05:00Z"), attempt: 2,
  scopeKey: "global", sideEffectPolicy: "none", protocol: "analysis_pipeline.v1",
  formal: false, forceRefresh: false, cacheExpiresAt: new Date("2026-12-02T02:09:00Z"),
  now: () => new Date("2026-12-02T02:05:00Z"),
};

const assembly = {
  promptRefs: [],
  payload: {
    run_id: "501", date: "2026-12-02", for_date: "2026-12-03",
    cutoff: "2026-12-02T02:05:00.000Z",
    branches: [
      { branch_id: "agent:1", agent: { id: "1", version_id: "11", version_no: 1, model_id: null, tools: [], prompt_content: "" } },
    ],
    coverage: [], summary: null, members: {},
  },
};

describe("Handler 把代次交给执行器", () => {
  it("执行器收到的 run.attempt 是本次领取的代次", async () => {
    const received: Array<number | null | undefined> = [];
    const executor: SectorExecutor = Object.assign(
      async (input: SectorRunInput) => {
        received.push(input.run?.attempt);
        return { boards: [], candidates: [], gaps: [] } as never;
      },
      { generator: "stub" as const },
    );
    const pool = { query: async () => ({ rows: [], rowCount: 0 }) } as unknown as pg.Pool;
    const handler = createSectorAnalysisHandler(pool, { executor });
    await handler.execute(assembly as never, ctx);
    expect(received).toEqual([2]);
  });
});
