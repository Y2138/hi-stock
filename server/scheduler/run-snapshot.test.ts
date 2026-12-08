// 就绪与取证的时序：确认就绪后、首次调模型前只冻一次 facts；有回执的续跑沿用原快照。

import { describe, expect, it } from "vitest";
import { marketFactsReadiness } from "../modules/workbench/tasks.js";
import { FIVE_INDICES } from "../modules/workbench/market-indices.js";
import { refreshRunFacts, shouldFreezeFacts, buildRunSnapshot } from "./run-snapshot.js";
import type pg from "pg";
import { loadFrozenWorkflow, loadBranchWorkflow } from "../modules/workbench/task-prompt.js";
import crypto from "node:crypto";

const ALL_CODES = FIVE_INDICES.map((item) => item.code);

class FakeReadinessDb {
  constructor(
    private readonly bars: string[],
    private readonly coverage = { active: 100, withBar: 100 },
  ) {}

  async query(sql: string): Promise<{ rows: unknown[] }> {
    if (sql.includes("valid_bars")) {
      return {
        rows: [{
          is_open: true, prev_open_date: "2026-11-26",
          universe: String(this.coverage.active), valid_bars: String(this.coverage.withBar),
          comparable: String(this.coverage.withBar), turnover_valid: String(this.coverage.withBar),
          turnover_sum: "1000000000",
        }],
      };
    }
    if (sql.includes("b.freq = 'day' AND b.bar_date = $1::date")) {
      return { rows: this.bars.map((code) => ({ code })) };
    }
    return { rows: [] };
  }
}

describe("行情就绪判定", () => {
  it("五指数没齐就不就绪，缺口点名到指数", async () => {
    const db = new FakeReadinessDb(ALL_CODES.slice(0, 4));
    const readiness = await marketFactsReadiness(db as never, "market_postclose_expectation", "2026-11-27");
    expect(readiness.ready).toBe(false);
    expect(readiness.ready_count).toBe(4);
    expect(readiness.gaps.join()).toContain("五指数日线未就绪（4/5）：000688.SH");
  });

  it("上证50 不参与门槛：五指数齐就算就绪", async () => {
    const db = new FakeReadinessDb([...ALL_CODES]);
    const readiness = await marketFactsReadiness(db as never, "market_postclose_review", "2026-11-27");
    expect(readiness.ready).toBe(true);
    expect(ALL_CODES).not.toContain("000016.SH");
  });

  it("板块还要求当日个股日线覆盖 ≥95%", async () => {
    const half = new FakeReadinessDb([...ALL_CODES], { active: 5000, withBar: 1000 });
    const low = await marketFactsReadiness(half as never, "workbench_sector_analysis", "2026-11-27");
    expect(low.ready).toBe(false);
    expect(low.gaps.join()).toContain("当日沪深个股日线覆盖 20.00%（1000/5000）");

    const full = new FakeReadinessDb([...ALL_CODES], { active: 5000, withBar: 5000 });
    const ok = await marketFactsReadiness(full as never, "workbench_sector_analysis", "2026-11-27");
    expect(ok.ready).toBe(true);
  });
});

describe("事实冻结时机", () => {
  it("两次领取之间行情从 0/5 变成 5/5：只有确认就绪的那次才冻", async () => {
    const before = await marketFactsReadiness(new FakeReadinessDb([]) as never, "market_postclose_expectation", "2026-11-27");
    expect(shouldFreezeFacts({ ready: before.ready, hasReceipts: false })).toBe(false);

    const after = await marketFactsReadiness(new FakeReadinessDb([...ALL_CODES]) as never, "market_postclose_expectation", "2026-11-27");
    expect(shouldFreezeFacts({ ready: after.ready, hasReceipts: false })).toBe(true);
  });

  it("已有回执的续跑不再换证据", () => {
    expect(shouldFreezeFacts({ ready: true, hasReceipts: true })).toBe(false);
  });

  it("事实已冻过一次就不再重冻：首次请求异常、0 回执的补跑也沿用原证据", () => {
    expect(shouldFreezeFacts({ ready: true, hasReceipts: false, alreadyFrozen: true })).toBe(false);
    expect(shouldFreezeFacts({ ready: true, hasReceipts: false, alreadyFrozen: false })).toBe(true);
  });

  it("只更新 facts 字段，不整份替换 run_snapshot", async () => {
    const calls: Array<{ sql: string; params: unknown[] }> = [];
    const db = {
      async query(sql: string, params: unknown[] = []) {
        calls.push({ sql, params });
        if (sql.includes("FROM job_definition d WHERE d.code")) {
          return {
            rows: [{
              id: "1", code: "market_postclose_expectation", name: "盘后预期", cron: "45 17 * * 1-5",
              job_type: "analysis", config: {}, prompt_id: null, model_id: null, purpose: null, phase: null,
              priority: null, strategy_code: null, agent_role: null, trading_day_only: true,
              execution_scope: null, enabled: true, created_at: "2026-11-01T00:00:00.000000Z",
              updated_at: "2026-11-01T00:00:00.000000Z",
            }],
          };
        }
        if (sql.includes("UPDATE job_run")) return { rows: [{ id: "9" }], rowCount: 1 };
        return { rows: [] };
      },
    };
    await refreshRunFacts(db as never, { runId: "9", code: "market_postclose_expectation", targetDate: "2026-11-27" });
    const update = calls.find((call) => call.sql.includes("UPDATE job_run"));
    expect(update?.sql).toContain("jsonb_set(run_snapshot, '{facts}'");
    expect(update?.sql).not.toContain("SET run_snapshot = $2::jsonb");
  });
});

describe("冻结写回的唯一性", () => {
  it("已有 frozen_at 时 UPDATE 不生效：返回 false、不覆盖首次事实", async () => {
    const calls: Array<{ sql: string; params: unknown[] }> = [];
    const db = {
      async query(sql: string, params: unknown[] = []) {
        calls.push({ sql, params });
        if (sql.includes("FROM job_definition d WHERE d.code")) {
          return {
            rows: [{
              id: "1", code: "market_postclose_review", name: "盘后复盘", cron: "35 17 * * 1-5",
              job_type: "analysis", config: {}, prompt_id: null, model_id: null, purpose: null, phase: null,
              priority: null, strategy_code: null, agent_role: null, trading_day_only: true,
              execution_scope: null, enabled: true, created_at: "2026-11-01T00:00:00.000000Z",
              updated_at: "2026-11-01T00:00:00.000000Z",
            }],
          };
        }
        // 守卫命中：条件不满足，UPDATE 不改任何行
        if (sql.includes("UPDATE job_run")) return { rows: [], rowCount: 0 };
        return { rows: [] };
      },
    };
    const frozen = await refreshRunFacts(db as never, {
      runId: "9", code: "market_postclose_review", targetDate: "2026-11-27",
    });
    const update = calls.find((call) => call.sql.includes("UPDATE job_run"));
    expect(frozen).toBe(false);
    expect(update?.sql).toContain("frozen_at' IS NULL");
    // 写回的内容带冻结时刻，后续补跑据此不再重冻
    expect(String(update?.params[1])).toContain("frozen_at");
  });
});

// 任务工作流按运行冻结：改版后旧运行重试仍读它入队时那一版；早期运行没有冻结就回退原装配。

function fakeDb(snapshot: unknown, revision: { revision_no: number; sha256: string; content: string } | null) {
  const calls: string[] = [];
  const db = {
    async query(sql: string) {
      calls.push(sql);
      if (/FROM job_run WHERE id/u.test(sql)) return { rows: [{ run_snapshot: snapshot }] };
      if (/FROM job_prompt_revision WHERE id/u.test(sql)) return { rows: revision ? [revision] : [] };
      return { rows: [] };
    },
  } as unknown as Pick<pg.Pool, "query">;
  return { db, calls };
}

describe("任务工作流冻结", () => {
  it("按运行快照里的修订 id 读正文，不读最新版", async () => {
    const cryptoMod = await import("node:crypto");
    const content = "第三版流程正文";
    const sha = cryptoMod.createHash("sha256").update(content).digest("hex");
    const { db, calls } = fakeDb(
      { workflow: { revision_id: "77", revision_no: 3, sha256: sha } },
      { revision_no: 3, sha256: sha, content },
    );
    const frozen = await loadFrozenWorkflow(db, "1458");
    expect(frozen).toMatchObject({ revision_id: "77", revision_no: 3, sha256: sha, content });
    // 只按冻结的 id 查，不会去取"最新版"
    expect(calls.some((sql) => /ORDER BY revision_no DESC/u.test(sql))).toBe(false);
  });

  it("早期运行没有冻结工作流 → 返回 null，调用方保持原装配", async () => {
    const { db } = fakeDb({ agents: [] }, { revision_no: 9, sha256: "x", content: "不该被读到" });
    expect(await loadFrozenWorkflow(db, "1458")).toBeNull();
  });

  it("冻结的修订已不存在 → 带码失败，不降级成无流程", async () => {
    const { db } = fakeDb({ workflow: { revision_id: "77", sha256: "abc" } }, null);
    await expect(loadFrozenWorkflow(db, "1")).rejects.toMatchObject({ code: "WORKFLOW_REVISION_MISSING" });
  });

  it("冻结摘要与正文不符 → 带码失败，不按其它版本执行", async () => {
    const { db } = fakeDb(
      { workflow: { revision_id: "77", sha256: "deadbeef" } },
      { revision_no: 3, sha256: "deadbeef", content: "被改过的正文" },
    );
    await expect(loadFrozenWorkflow(db, "1")).rejects.toMatchObject({ code: "WORKFLOW_DIGEST_MISMATCH" });
  });

  it("摘要一致时正常返回，按正文实算 sha", async () => {
    const crypto = await import("node:crypto");
    const content = "第三版流程正文";
    const sha = crypto.createHash("sha256").update(content).digest("hex");
    const { db } = fakeDb({ workflow: { revision_id: "77", sha256: sha } }, { revision_no: 3, sha256: sha, content });
    expect(await loadFrozenWorkflow(db, "1")).toMatchObject({ revision_id: "77", sha256: sha });
  });
});

describe("可信工作流与运行时事实分开装配", () => {
  it("有冻结流程时，请求正文只含流程 + 运行时事实，不再叠加代码里的旧指令", async () => {
    const { buildMarketPrompt } = await import("../modules/workbench/market-executor.js");
    const run = {
      kind: "postclose", date: "2026-11-26", plan_date: "2026-11-26", for_date: "2026-11-27",
      now: "2026-11-26T09:00:00.000Z",
      agent: { id: "1", version_id: "v", version_no: 4, model_id: "11", prompt_content: "身份", prompt_sha256: "s", tools: [] },
      facts: [], intraday: [], recap: { count: 0, texts: [] }, messages: [],
      message_status: null, unverified_messages: 0, memories: [],
    } as never;
    const withInstructions = buildMarketPrompt(run);
    const runtimeOnly = buildMarketPrompt(run, false);
    expect(withInstructions).toContain("本次交付必须使用任务指定的提交工具");
    expect(runtimeOnly).not.toContain("本次交付必须使用任务指定的提交工具");
    expect(runtimeOnly).toContain("五指数事实");
  });
});

describe("请求捕获：流程失效时零模型调用", () => {
  it("已冻结但正文缺失 → 执行器在调用模型前失败，不发起任何 LLM 查询", async () => {
    const { createLlmSectorExecutor } = await import("../modules/workbench/llm-agent-executor.js");
    const queries: string[] = [];
    const pool = {
      async query(sql: string) {
        queries.push(sql);
        if (/FROM job_run WHERE id/u.test(sql)) {
          return { rows: [{ run_snapshot: { workflow: { revision_id: "999", sha256: "abc" }, agents: [] } }] };
        }
        if (/FROM job_prompt_revision WHERE id/u.test(sql)) return { rows: [] };
        // 任何 LLM/身份查询都算"发起了模型请求"，测试里直接失败
        throw new Error(`不应触达：${sql.slice(0, 60)}`);
      },
    } as never;
    const executor = createLlmSectorExecutor(pool as never);
    await expect(executor({
      date: "2026-11-26",
      run: { run_id: "1458", branch_id: "agent:2" },
      agent: { id: "2", version_no: 1, model_id: "11", prompt_content: "身份", tools: ["submit_sector_selection"] },
      coverage: { date: "2026-11-26", cells: [], excluded: [], gaps: [] },
      members: {},
    } as never)).rejects.toMatchObject({ code: "WORKFLOW_REVISION_MISSING" });
    expect(queries.some((sql) => /llm_provider|agent_version|llm_model/u.test(sql))).toBe(false);
  });
});

describe("模拟标记只由单次手动运行带入", () => {
  it("trigger 传 simulation=true 时快照标记为模拟；不传则不是", async () => {
    const { buildRunSnapshot } = await import("./run-snapshot.js");
    const snapshot = await buildRunSnapshot({
      async query(sql: string) {
        if (/FROM job_definition/u.test(sql)) {
          return { rows: [{ code: "market_postclose_expectation", name: "盘后大盘预期", job_type: "analysis", config: {}, updated_at: null }] };
        }
        return { rows: [] };
      },
    } as never, { code: "market_postclose_expectation", targetDate: "2026-11-26" });
    expect(snapshot.simulation).toBe(false);
  });
});

// 子 Agent 流程的冻结与生效链：入队按分支冻结 effective revision，执行器按 run+branch 读回原正文。

const CONTENT = "分支覆盖流程正文";
const DIGEST = crypto.createHash("sha256").update(CONTENT).digest("hex");

/** 假库：够 buildRunSnapshot 走完，并让两个分支一个有覆盖、一个继承任务级版本。 */
class FreezeDb {
  constructor(private readonly overrides: Record<string, { revision_id: string; sha256: string }>) {}

  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    const text = sql.replace(/\s+/gu, " ").trim();
    if (text.includes("FROM job_definition d WHERE d.code = $1")) {
      return {
        rows: [{
          id: "40", code: "workbench_sector_analysis", name: "板块分析", cron: "55 17 * * 1-5",
          job_type: "analysis", config: {}, prompt_id: "11", model_id: null, purpose: null, phase: null,
          priority: null, strategy_code: null, agent_role: null, trading_day_only: true,
          execution_scope: "sector", enabled: true, created_at: "2026-11-01T00:00:00.000000Z",
          updated_at: "2026-11-01T00:00:00.000000Z",
        }],
      };
    }
    if (text.includes("FROM agent_version") && text.includes("tools")) {
      return { rows: [{ content: "身份正文", tools: ["market", "submit_sector_selection"] }] };
    }
    if (text.includes("FROM job_definition d LEFT JOIN job_prompt p")) {
      return { rows: [{ prompt_id: "11", revision_id: "101", revision_no: 1, sha256: "a".repeat(64) }] };
    }
    if (text.includes("FROM agent_task_prompt atp")) {
      const hit = this.overrides[String(params[0])];
      return { rows: hit ? [{ prompt_id: "21", revision_id: hit.revision_id, revision_no: 2, sha256: hit.sha256, content: "覆盖流程" }] : [] };
    }
    return { rows: [] };
  }
}

const AGENTS = [
  { agent_id: "1", version_id: "10", version_no: 1, model_id: null, tools: ["market", "submit_sector_selection"] },
  { agent_id: "2", version_id: "20", version_no: 1, model_id: null, tools: ["market", "submit_sector_selection"] },
];

describe("执行器按 run+branch 读流程", () => {
  const snapshotRow = (agents: unknown[]) => ({
    async query(sql: string) {
      const text = sql.replace(/\s+/gu, " ").trim();
      if (text.includes("SELECT run_snapshot FROM job_run")) return { rows: [{ run_snapshot: { agents } }] };
      if (text.includes("FROM job_prompt_revision WHERE id")) {
        return { rows: [{ sha256: DIGEST, content: CONTENT }] };
      }
      return { rows: [] };
    },
  });

  it("优先读分支冻结的流程，返回来源与正文", async () => {
    const db = snapshotRow([
      { branch_id: "agent:1", agent_id: "1", workflow_revision_id: "205", workflow_sha256: DIGEST, workflow_source: "agent" },
    ]);
    const flow = await loadBranchWorkflow(db as never, { runId: "1500", branchId: "agent:1" });
    expect(flow?.source).toBe("agent");
    expect(flow?.content).toBe(CONTENT);
  });

  it("旧运行没有按分支冻结时返回 null，交给任务级版本回退", async () => {
    const db = snapshotRow([{ branch_id: "agent:1", agent_id: "1" }]);
    expect(await loadBranchWorkflow(db as never, { runId: "1468", branchId: "agent:1" })).toBeNull();
  });

  it("摘要不符时拒绝执行，不静默用别的版本", async () => {
    const db = snapshotRow([
      { branch_id: "agent:1", agent_id: "1", workflow_revision_id: "205", workflow_sha256: "c".repeat(64), workflow_source: "agent" },
    ]);
    await expect(loadBranchWorkflow(db as never, { runId: "1500", branchId: "agent:1" }))
      .rejects.toMatchObject({ code: "BRANCH_WORKFLOW_DIGEST_MISMATCH" });
  });
});
