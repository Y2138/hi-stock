// 板块 Handler 的隔离回归：分支执行互不拖累、失败转 partial、提交回执落结果表。
// 执行器注入假实现，不调真实模型；数据库用桩池，不连生产库。
import { describe, expect, it } from "vitest";
import { createSectorAnalysisHandler } from "./sector-handler.js";
import type { PipelineRunContext } from "./types.js";
import type { SectorExecutor, SectorRunInput } from "../workbench/sector-analysis.js";

const ctx: PipelineRunContext = {
  runId: "501", domain: "sector", tradeDate: "2026-12-02", forDate: "2026-12-03",
  sessionPhase: "intraday", analysisAt: new Date("2026-12-02T02:05:00Z"),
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
      { branch_id: "agent:2", agent: { id: "2", version_id: "12", version_no: 1, model_id: null, tools: [], prompt_content: "" } },
    ],
    coverage: [], summary: null, members: {},
  },
};

/** 已存阶段回执：默认三分支只有 agent:1 有 sector_complete，agent:2 只交了 boards。 */
function stagedRows(branchStages: Record<string, string[]>) {
  const rows: Array<{ branch_id: string; stage: string; content: unknown }> = [];
  for (const [branchId, stages] of Object.entries(branchStages)) {
    for (const stage of stages) rows.push({ branch_id: branchId, stage, content: stage === "sector_complete" ? { empty_reason: null } : {} });
  }
  return rows;
}

function fakePool(rows: Record<string, unknown>[], options: { staged?: Record<string, string[]> } = {}) {
  const writes: Array<{ sql: string; params: unknown[] }> = [];
  const pool = {
    query: async (sql: string, params: unknown[] = []) => {
      if (sql.includes("INSERT INTO sector_analysis_result")) {
        writes.push({ sql, params });
        return { rows: [], rowCount: 1 };
      }
      if (sql.includes("SELECT DISTINCT ON (stage)")) {
        const branchId = String((params as unknown[])[1] ?? "");
        const stages = options.staged?.[branchId] ?? [];
        const found = stages.map((stage) => ({ stage, content: stage === "sector_complete" ? { empty_reason: null } : {} }));
        return { rows: found, rowCount: found.length };
      }
      if (/SELECT run_snapshot, target_date/.test(sql)) {
        return { rows: [{ run_snapshot: {
          schema: "run_snapshot.v1", sector_submission_protocol: "staged.v1",
          agents: [
            { branch_id: "agent:1", agent_id: "1", agent_version_id: "11", tools: [] },
            { branch_id: "agent:2", agent_id: "2", agent_version_id: "12", tools: [] },
          ],
        }, target_date: "2026-12-02" }], rowCount: 1 };
      }
      if (sql.includes("FROM task_submission")) return { rows, rowCount: rows.length };
      if (sql.includes("SELECT snapshot_id::text FROM job_run")) return { rows: [{ snapshot_id: "9" }], rowCount: 1 };
      if (sql.includes("FROM analysis_snapshot WHERE")) {
        return { rows: [{ id: "9", run_id: "501", domain: "sector", trade_date: "2026-12-02",
          for_date: "2026-12-03", session_phase: "intraday", as_of: "2026-12-02T02:05:00.000Z",
          captured_at: "2026-12-02T02:05:00.000Z", complete: true, coverage_json: {}, gaps_json: [],
          digest_sha256: "a".repeat(64) }], rowCount: 1 };
      }
      if (sql.includes("FROM analysis_snapshot_part")) return { rows: [], rowCount: 0 };
      return { rows: [], rowCount: 0 };
    },
  };
  return { pool: pool as never, writes };
}

describe("板块 Handler", () => {
  it("单分支失败不拖累其它分支，结果记 partial", async () => {
    const seen: string[] = [];
    const executor: SectorExecutor = Object.assign(
      async (input: SectorRunInput) => {
        seen.push(input.run!.branch_id);
        if (input.run!.branch_id === "agent:2") throw new Error("分支超时");
        return { boards: [], candidates: [], gaps: [] } as never;
      },
      { generator: "stub" as const },
    );
    const { pool } = fakePool([]);
    const handler = createSectorAnalysisHandler(pool, { executor });
    const result = await handler.execute(assembly, ctx);
    const branches = (result as { branches: Array<{ branch_id: string; status: string }> }).branches;
    expect(seen).toEqual(["agent:1", "agent:2"]);
    expect(branches).toEqual([
      { branch_id: "agent:1", status: "success" },
      { branch_id: "agent:2", status: "failed", error: "分支超时" },
    ]);
  });

  it("完成与否只看最终回执：缺 sector_complete 的分支标失败，结果仍 partial", async () => {
    const { pool, writes } = fakePool([{ id: "1" }, { id: "2" }], {
      staged: { "agent:1": ["sector_boards", "sector_candidates", "sector_complete"], "agent:2": ["sector_boards"] },
    });
    const handler = createSectorAnalysisHandler(pool, { executor: Object.assign(async () => ({}), { generator: "stub" as const }) });
    const outcome = await handler.commit(pool as never, { branches: [] }, ctx);
    expect(outcome.outcome).toBe("partial");
    expect(outcome.gaps.join()).toContain("agent:2");
    expect(outcome.gaps.join()).toContain("sector_complete");
    expect(writes).toHaveLength(1);
    const stored = JSON.parse(String(writes[0]!.params[1]));
    expect(stored.branches).toEqual([
      { branch_id: "agent:1", status: "success" },
      { branch_id: "agent:2", status: "failed", error: "该分支没有最终完成回执（sector_complete）" },
    ]);
  });

  it("全部分支都有最终回执才是 complete，空候选也要有完成回执", async () => {
    const { pool } = fakePool([{ id: "1" }], {
      staged: { "agent:1": ["sector_boards", "sector_candidates", "sector_complete"], "agent:2": ["sector_boards", "sector_candidates", "sector_complete"] },
    });
    const handler = createSectorAnalysisHandler(pool, { executor: Object.assign(async () => ({}), { generator: "stub" as const }) });
    const outcome = await handler.commit(pool as never, { branches: [] }, ctx);
    expect(outcome.outcome).toBe("complete");
    expect(outcome.gaps).toEqual([]);
  });

  it("没有冻结快照时拒绝落结论，不写半份结果", async () => {
    const pool = { query: async (sql: string) => {
      if (sql.includes("SELECT snapshot_id::text FROM job_run")) return { rows: [{ snapshot_id: null }], rowCount: 1 };
      return { rows: [], rowCount: 0 };
    } } as never;
    const handler = createSectorAnalysisHandler(pool, { executor: Object.assign(async () => ({}), { generator: "stub" as const }) });
    await expect(handler.commit(pool as never, { branches: [] }, ctx)).rejects.toMatchObject({ code: "SNAPSHOT_MISSING" });
  });
});

describe("板块盘中口径", () => {
  it("盘中按时段开闸；实时口径由函数从同一快照报价派生", async () => {
    const { pool } = fakePool([]);
    const handler = createSectorAnalysisHandler(pool);
    expect(handler.supportsPhase?.("intraday")).toBe(true);
    expect(handler.supportsPhase?.("postclose")).toBe(true);
  });

  it("板块实时报价派生相对沪深300强弱，只认行业与概念，缺前收降档", async () => {
    const { intradaySectorFacts } = await import("./sector-handler.js");
    const facts = intradaySectorFacts([
      { code: "881155.TI", name: "银行", board_type: "industry", close: 100, prev_close: 99, turnover: 1, ret_1d: 1.01, as_of: "2026-12-02T02:00:00.000Z" },
      { code: "885921.TI", name: "概念A", board_type: "concept", close: 50, prev_close: null, turnover: 2, ret_1d: null, as_of: "2026-12-02T02:00:00.000Z" },
      { code: "881001.TI", name: "地域", board_type: "region", close: 1, prev_close: 1, turnover: 0, ret_1d: 0, as_of: "2026-12-02T02:00:00.000Z" },
    ], 0.5, "2026-12-02", "2026-12-02T02:00:00.000Z", {
      stockQuotes: new Map([
        ["600000.SH", { close: 11, prev_close: 10, ret_1d: 10 }],
        ["000001.SZ", { close: 9, prev_close: 10, ret_1d: -10 }],
      ]),
      membership: { "881155.TI": ["600000.SH", "000001.SZ"] },
    });
    expect(facts.summary.rows).toHaveLength(2);
    expect(facts.summary.rows[0]).toMatchObject({
      board_code: "881155.TI", coverage: "evaluable", rel_1d: 0.51,
      members: 2, advancers: 1, comparable: 2, advance_ratio: 0.5,
    });
    // 没有点时成分就降档为不可评估，不按“请求成功”假设齐备
    expect(facts.summary.rows[1]).toMatchObject({ board_code: "885921.TI", coverage: "unevaluable", rel_1d: null });
    expect(facts.summary.benchmark).toMatchObject({ code: "000300.SH", ret_1d: 0.5 });
    expect(facts.summary.rows[0]!.gaps.join()).toContain("盘中口径");
    expect(facts.summary.rows[0]!.board_bar).toBe(false);
    expect(facts.membersByBoard["881155.TI"]).toEqual(["600000.SH", "000001.SZ"]);
  });

  it("空板块快照明确报缺，不发空摘要冒充覆盖", async () => {
    const { intradaySectorFacts } = await import("./sector-handler.js");
    const facts = intradaySectorFacts([], null, "2026-12-02", "2026-12-02T02:00:00.000Z");
    expect(facts.summary.rows).toHaveLength(0);
    expect(facts.gaps.join()).toContain("板块实时快照为空");
  });
});
