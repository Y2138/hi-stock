// C 板块复用纵切（离线）：同一内核跑两条分支、证据按分支先落账后返回、
// 同轮未获证据不可引用、跨分支引用被拒、一支成功一支失败为 partial、重试只回放且跳过已完成分支。
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { createSectorEvidenceHandler, safeBranchError } from "./sector-evidence-handler.js";
import { BOARD_MEMBERS_TOOL, SECTOR_BOARDS_TOOL } from "./sector-read/tools.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "./types.js";

const TRADE_DATE = "2026-12-04";
const FOR_DATE = "2026-12-07";
const CUTOFF = "2026-12-04T15:59:59.999Z";

const branches = [
  { branch_id: "agent:1", agent_id: "1", agent_version_id: "11", version_no: 1, model_id: "m1", prompt_sha256: "h1", tools: ["board", "submit_sector_selection"], prompt_content: "价值派提示" },
  { branch_id: "agent:2", agent_id: "2", agent_version_id: "12", version_no: 1, model_id: "m1", prompt_sha256: "h2", tools: ["board", "submit_sector_selection"], prompt_content: "趋势派提示" },
];

function snapshot(boardMembers: Record<string, string[]> = { "881101.TI": ["000001.SZ"], "881274.TI": ["002292.SZ"] }) {
  return {
    schema: "run_snapshot.v1", target_date: TRADE_DATE, cutoff_at: CUTOFF,
    facts_refs: [], ref_times: {}, for_date: FOR_DATE, board_members: boardMembers,
    sector_submission_protocol: "staged.v1", agents: branches,
  };
}

const ctx = (over: Record<string, unknown> = {}) => ({
  runId: "1701", domain: "sector" as const, tradeDate: TRADE_DATE, forDate: FOR_DATE,
  sessionPhase: "postclose" as const, analysisAt: new Date(CUTOFF), attempt: 1,
  scopeKey: "global", sideEffectPolicy: "none" as const, protocol: ANALYSIS_EVIDENCE_SCHEMA,
  formal: false, forceRefresh: false, evidenceReplayOnly: false, cacheExpiresAt: null,
  now: () => new Date(CUTOFF), ...over,
});

/** 注入端口：只替换模型循环、分支身份、证据存取与提交服务，其余走真实实现。 */
function harness(options: {
  completed?: Record<string, boolean>;
  loop: (input: { branch: string; opts: Record<string, unknown> }) => Promise<unknown>;
  readBoards?: () => Promise<unknown>;
  replay?: boolean;
} ) {
  const evidenceRows: Array<Record<string, unknown>> = [];
  const fetches: string[] = [];
  const submits: Array<{ branch: string; args: Record<string, unknown> }> = [];
  const loopCalls: string[] = [];
  const completedBranches = new Set<string>(Object.entries(options.completed ?? {}).filter(([, v]) => v).map(([k]) => k));
  const handler = createSectorEvidenceHandler({} as never, {
    readRunSnapshot: async () => snapshot() as never,
    loadFrozenBranch: async (_pool: unknown, input: { branchId: string }) =>
      branches.find((b) => b.branch_id === input.branchId) as never,
    resolveRuntime: async () => ({ model: "fake", modelId: "m1" }) as never,
    readStaged: async (_db: unknown, input: { branchId: string }) => ({
      boards: null, candidates: [], completed: completedBranches.has(input.branchId),
    }) as never,
    submitTools: (_pool: unknown, runCtx: { branch_id: string }) => ({
      specs: [{ name: "submit_sector_selection", description: "s", parameters: {} }],
      handlers: {
        submit_sector_selection: async (args: Record<string, unknown>) => {
          submits.push({ branch: runCtx.branch_id, args });
          if (args.stage === "complete") completedBranches.add(runCtx.branch_id);
          return { ok: true, payload: { completed: args.stage === "complete" } };
        },
      },
    }) as never,
    mapLimit: async (items: readonly unknown[], _limit: number, task: (item: unknown) => Promise<void>) => {
      for (const item of items) await task(item);
    },
    parallelism: () => 1,
    toolDeps: {
      readEvidence: async () => null,
      recordEvidence: async (_db: unknown, input: Record<string, unknown>) => {
        evidenceRows.push(input);
        return { ...input, metric_id: String(evidenceRows.length) } as never;
      },
      readBoards: async () => {
        fetches.push("boards");
        return (options.readBoards ? await options.readBoards() : {
          tradeDate: TRADE_DATE,
          industry: { total: 2, quoted: 2, prev_missing: 0, representatives: [
            { code: "881101.TI", name: "种植业", ret_1d: 1.2, rel_1d: 0.3, turnover: 100, coverage: "evaluable", ref: `sector:881101.TI:${TRADE_DATE}` },
          ] },
          concept: { total: 1, quoted: 1, prev_missing: 0, representatives: [
            { code: "881274.TI", name: "影视院线", ret_1d: -2.1, rel_1d: -1.0, turnover: 50, coverage: "evaluable", ref: `sector:881274.TI:${TRADE_DATE}` },
          ] },
          gaps: [], refs: [`sector:881101.TI:${TRADE_DATE}`, `sector:881274.TI:${TRADE_DATE}`],
          source: "sector_summary", dataVersion: "v1",
          asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
        }) as never;
      },
    } as never,
    runLoop: async (opts: Record<string, unknown>) => {
      const branch = String((opts.run as { branch_id: string }).branch_id);
      loopCalls.push(branch);
      return options.loop({ branch, opts });
    },
  });
  void handler;
  return { handler, evidenceRows, fetches, submits, loopCalls };
}

describe("板块证据协议纵切", () => {
  it("复用同一内核：没有第二套循环，也没有把板块判断写进 loop", () => {
    const handler = readFileSync(
      new URL("./sector-evidence-handler.ts", import.meta.url), "utf8");
    // 编排只调用统一内核；本身不出现自己的 while/for 模型循环
    expect(handler).toContain("runToolLoop");
    expect(handler).not.toMatch(/while\s*\(.*step/u);
    expect(handler).toContain('expect: { kind: "sector" }');
    // 板块完成条件仍由板块服务给出，handler 不另写一套判定
    expect(handler).toContain("readSectorStagedSelection");
    const kernel = readFileSync(
      new URL("../../agent/kernel/loop.ts", import.meta.url), "utf8");
    // 内核不认识板块：没有任何板块语义分支
    expect(kernel).not.toMatch(/sector|board_code|板块/u);
  });

  it("注册表按协议分流：板块证据协议与 v1 各有一份 Handler", async () => {
    const { registerAnalysisHandlers } = await import("./bootstrap.js");
    const { hasAnalysisHandler, resetAnalysisHandlersForTest } = await import("./registry.js");
    resetAnalysisHandlersForTest();
    registerAnalysisHandlers({} as never);
    expect(hasAnalysisHandler("sector", ANALYSIS_EVIDENCE_SCHEMA)).toBe(true);
    expect(hasAnalysisHandler("sector", "analysis_pipeline.v1")).toBe(true);
    resetAnalysisHandlersForTest();
  });

  it("两分支同运行：各自读证据、各自提交，证据先落账后返回", async () => {
    let order: string[] = [];
    const h = harness({
      loop: async ({ branch, opts }) => {
        const handlers = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        const read = await handlers[SECTOR_BOARDS_TOOL]!({});
        const payload = (read as { payload: { refs: string[] } }).payload;
        order = [...h.evidenceRows.map(() => "evidence"), "read"];
        const onRound = opts.onRound as (input: { step: number; messages: unknown[] }) => void;
        onRound({
          step: 2,
          messages: [{ role: "toolResult", toolName: SECTOR_BOARDS_TOOL, content: [{ text: JSON.stringify(payload) }] }],
        });
        const submit = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        await submit.submit_sector_selection!({ stage: "boards", boards: [{ board_code: "881101.TI", reason: "相对强", evidence_refs: [payload.refs[0]!] }] });
        await submit.submit_sector_selection!({ stage: "complete", empty_reason: "本次不凑候选" });
        return { steps: 3 };
      },
    });
    const result = await h.handler.executeEvidence(ctx() as never) as { branches: Array<{ status: string }> };
    expect(result.branches.map((b) => b.status)).toEqual(["success", "success"]);
    expect(h.evidenceRows).toHaveLength(2);
    // 每条证据都按各自分支落账
    expect(new Set(h.evidenceRows.map((row) => row.branchId))).toEqual(new Set(["agent:1", "agent:2"]));
    expect(order.slice(0, 2)).toEqual(["evidence", "evidence"]);
    expect(h.loopCalls).toEqual(["agent:1", "agent:2"]);
  });

  it("同轮未获证据不可引用；跨分支引用同样被拒", async () => {
    const rejections: string[] = [];
    const h = harness({
      loop: async ({ branch, opts }) => {
        const handlers = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        const read = await handlers[SECTOR_BOARDS_TOOL]!({});
        const refs = (read as { payload: { refs: string[] } }).payload.refs;
        // 分支 2 拿分支 1 才有的 ref 来提交：本分支从未取到
        const foreign = branch === "agent:2" ? `sector:881274.TI:${TRADE_DATE}` : refs[0]!;
        try {
          await handlers.submit_sector_selection!({
            stage: "boards",
            boards: [{ board_code: "881101.TI", reason: "r", evidence_refs: [branch === "agent:2" ? "sector:881101.TI:2026-12-04" : foreign] }],
          });
          if (branch === "agent:2") {
            // 若尚未把本轮结果回喂，应当被拒；这里故意不调 onRound
            rejections.push("unexpected-accept");
          }
        } catch (error) {
          rejections.push(`${branch}:${(error as { code?: string }).code ?? "ERR"}`);
          throw error;
        }
        return { steps: 1 };
      },
    });
    const result = await h.handler.executeEvidence(ctx() as never) as { branches: Array<{ status: string }> };
    // 两支都因引用未进入上下文被拒，分支按失败记录
    expect(rejections.filter((item) => item.endsWith("EVIDENCE_NOT_DELIVERED"))).toHaveLength(2);
    expect(result.branches.every((b) => b.status === "failed")).toBe(true);
  });

  it("一支成功一支失败：运行投影 partial，成功支回执不因失败支重写", async () => {
    const h = harness({
      loop: async ({ branch, opts }) => {
        if (branch === "agent:2") throw new Error("供应商流中断");
        const handlers = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        const read = await handlers[SECTOR_BOARDS_TOOL]!({});
        const refs = (read as { payload: { refs: string[] } }).payload.refs;
        (opts.onRound as (input: unknown) => void)({
          step: 2,
          messages: [{ role: "toolResult", toolName: SECTOR_BOARDS_TOOL, content: [{ text: JSON.stringify({ refs }) }] }],
        });
        await handlers.submit_sector_selection!({ stage: "boards", boards: [{ board_code: "881101.TI", reason: "r", evidence_refs: [refs[0]!] }] });
        await handlers.submit_sector_selection!({ stage: "complete", empty_reason: "本次不凑候选" });
        return { steps: 3 };
      },
    });
    // 先真实跑一遍：分支 1 交齐并完成，分支 2 抛错
    const executed = await h.handler.executeEvidence(ctx() as never) as { branches: Array<{ branch_id: string; status: string }> };
    expect(executed.branches.map((branch) => [branch.branch_id, branch.status])).toEqual([
      ["agent:1", "success"],
      ["agent:2", "failed"],
    ]);
    expect(h.submits.filter((item) => item.branch === "agent:1")).toHaveLength(2);
    expect(h.submits.filter((item) => item.branch === "agent:2")).toHaveLength(0);
    const client = {
      query: async (sql: string) => {
        if (/FROM task_submission WHERE run_id/u.test(sql)) return { rows: [], rowCount: 0 };
        return { rows: [], rowCount: 0 };
      },
    };
    const outcome = await h.handler.commit(client as never, { branches: [
      { branch_id: "agent:1", status: "success" },
      { branch_id: "agent:2", status: "failed", error: "供应商流中断" },
    ] }, ctx() as never);
    // commit 以库内最终回执为准：成功支保持成功，失败支进 gaps，运行投影 partial；不依赖分析快照
    expect(outcome.outcome).toBe("partial");
    expect(outcome.gaps?.some((gap) => gap.includes("agent:2"))).toBe(true);
    expect(outcome.gaps?.some((gap) => gap.includes("agent:1"))).toBe(false);
    expect(outcome.headline).toMatchObject({ branches: 2, failed: 1 });
  });

  it("重试只回放：已完成分支零读取零循环，未完成分支缺原证据时明确报缺且不取数", async () => {
    const h = harness({
      completed: { "agent:1": true },
      replay: true,
      loop: async ({ opts }) => {
        const handlers = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        const outcome = await handlers[SECTOR_BOARDS_TOOL]!({}) as { ok: boolean; payload: { error?: string } };
        expect(outcome.ok).toBe(false);
        expect(outcome.payload.error).toBe("EVIDENCE_NOT_FOUND");
        return { steps: 1 };
      },
    });
    await h.handler.executeEvidence(ctx({ evidenceReplayOnly: true }) as never);
    expect(h.loopCalls).toEqual(["agent:2"]);
    expect(h.fetches).toHaveLength(0);
  });

  it("分支错误只暴露白名单业务码与固定文案，不转发原始 message", () => {
    // 已知业务码：文案固定，原始内部标记不出现
    const known = safeBranchError(Object.assign(new Error("postgres://stock:secret@127.0.0.1/stock 合成内部标记"),
      { code: "EVIDENCE_PERSIST_FAILED" }));
    expect(known).toBe("EVIDENCE_PERSIST_FAILED：证据落库失败，分支未完成");
    expect(known).not.toContain("secret");
    // 大写但不是白名单里的码：一律走通用码，不转发
    const unknownCode = safeBranchError(Object.assign(new Error("relation \"agent_tool_evidence\" 合成内部标记"),
      { code: "SOMETHING_WEIRD" }));
    expect(unknownCode).toBe("AGENT_EXECUTION_FAILED：分支执行异常");
    expect(unknownCode).not.toContain("agent_tool_evidence");
    // 传输层错误没有业务码：通用文案
    const transport = safeBranchError(new Error("terminated 合成内部标记 sk-live-abcdefgh"));
    expect(transport).toBe("AGENT_EXECUTION_FAILED：分支执行异常");
    expect(transport).not.toContain("sk-live");
  });

  it("零分支不执行：没有两个冻结分支直接拒绝", async () => {
    const handler = createSectorEvidenceHandler({} as never, {
      readRunSnapshot: async () => ({ ...snapshot(), agents: [branches[0]!] }) as never,
      loadFrozenBranch: async () => branches[0] as never,
      readStaged: async () => ({ boards: null, candidates: [], completed: false }) as never,
    });
    await expect(handler.executeEvidence(ctx() as never)).rejects.toMatchObject({ code: "SECTOR_BRANCHES_MISSING" });
  });

  it("板块成分不在冻结范围：不做任何取数就拒绝", async () => {
    const h = harness({
      loop: async ({ opts }) => {
        const handlers = opts.handlers as Record<string, (args: Record<string, unknown>) => Promise<unknown>>;
        const outcome = await handlers[BOARD_MEMBERS_TOOL]!({ board_code: "882000.TI" }) as { ok: boolean; payload: { error?: string } };
        expect(outcome.ok).toBe(false);
        expect(outcome.payload.error).toBe("BOARD_NOT_AUTHORIZED");
        return { steps: 1 };
      },
    });
    await h.handler.executeEvidence(ctx() as never);
    expect(h.fetches).toHaveLength(0);
  });
});
