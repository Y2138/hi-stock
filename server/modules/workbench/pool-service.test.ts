// P1 关注池单来源复核：业务键、建议动作状态、确认阻塞条件、确认事务、发起复核的执行权竞争
// 与重启恢复的归属判断。用状态化假池验证事务与并发路径，不连真实数据库；模型用桩。

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";
import {
  AGENT_DAILY_NEW_LIMIT, confirmPoolEntryInvalidation, deriveEntryReviewAction,
  entryReviewConfirmBlocker, evidenceKey, listPool, MANUAL_REMOVED_REASON, poolEntryFactsFingerprint,
  poolEntryReviewBusinessKey, readPoolEntryReview, readPoolEntryReviewArtifact, readPoolReviewArtifact,
  remainingDailyQuota, removePoolInstrument, reviewPoolEntry, runPoolReview, sourceRefOf,
  type PoolEntryReviewArtifact,
} from "./pool-service.js";
import { recoverInterruptedJobRuns } from "../../scheduler/runner.js";

const FACTS = [
  { code: "300308.SZ", date: "2026-12-07", close: 116.85, prev_close: 118.4, return_pct: -1.31 },
  { code: "300308.SZ", date: "2026-12-04", close: 116.85, prev_close: 118.4, return_pct: -1.31 },
];
const FACTS_FINGERPRINT = poolEntryFactsFingerprint(FACTS);

const ENTRY = {
  id: "11", pool: "attention" as const, instrument_code: "300308.SZ", agent_id: "3",
  agent_version_id: "ver-3", source_run_id: "1622", source_ref: "sector:1622:3:ver-3:BK1:300308.SZ",
  entry_date: "2026-11-28", review_owner: "source_agent" as const, status: "active" as const,
  evidence: "板块报告 #1622 · 趋势交易派分支", invalidation: "收盘价跌破 60 日线 118.40",
  invalidated_by_ref: null, invalidated_reason: null, last_reviewed_at: null,
  reviewed_by_agent_id: null, review_baseline_version_id: null,
  updated_at: "2026-12-07T06:40:00.000Z",
};

function artifactOf(overrides: Partial<PoolEntryReviewArtifact> = {}): PoolEntryReviewArtifact {
  return {
    kind: "pool_entry_review",
    business_key: poolEntryReviewBusinessKey("2026-12-07", "11"),
    entry_id: "11",
    instrument_code: "300308.SZ",
    date: "2026-12-07",
    entry_version_id: "ver-3",
    entry_updated_at: "2026-12-07T06:40:00.000Z",
    attempt: 1,
    lock_protocol: "session-lock-v1",
    stage: "settled" as const,
    entry_invalidation: "收盘价跌破 60 日线 118.40",
    entry_evidence: "板块报告 #1622 · 趋势交易派分支",
    facts_dates: ["2026-12-07", "2026-12-04"],
    facts_fingerprint: FACTS_FINGERPRINT,
    facts_meta: [
      { code: "300308.SZ", date: "2026-12-07", channel: "hithink", bar_time: null },
      { code: "300308.SZ", date: "2026-12-04", channel: "hithink", bar_time: null },
    ],
    captured_at: "2026-12-07T03:00:00.000000Z",
    decision: {
      entry_id: "11", instrument_code: "300308.SZ", reviewer: "source_agent",
      reviewer_agent_id: "3", reviewer_version_id: "ver-3", reviewer_version_no: 3,
      review_baseline_version_id: "ver-3", review_baseline_version_no: 3,
      state: "success", takeover: false, verdict: "invalidated",
      reason: "收盘 116.85 跌破 60 日线 118.40", evidence: ["收盘 116.85 < 118.40"], error: null,
    },
    confirmation: null,
    ...overrides,
  };
}

describe("单来源复核业务键与工件", () => {
  it("业务键按来源与日期隔离，不复用全池键", () => {
    expect(poolEntryReviewBusinessKey("2026-12-07", "11")).toBe("pool_entry_review:2026-12-07:11");
    expect(poolEntryReviewBusinessKey("2026-12-07", "11")).not.toBe("pool_review:2026-12-07");
    expect(poolEntryReviewBusinessKey("2026-12-07", "12")).not.toBe(poolEntryReviewBusinessKey("2026-12-07", "11"));
  });

  it("只读回本来源的工件：别的来源/种类不会被误用", () => {
    const list = [
      { kind: "pool_review", business_key: "pool_review:2026-12-07", entries: {} },
      artifactOf({ entry_id: "12" }),
      artifactOf(),
    ];
    expect(readPoolEntryReviewArtifact(list, "11")?.entry_id).toBe("11");
    expect(readPoolEntryReviewArtifact(list, "13")).toBeNull();
    expect(readPoolEntryReviewArtifact([], "11")).toBeNull();
    expect(readPoolEntryReviewArtifact(null, "11")).toBeNull();
  });
});

describe("建议动作状态", () => {
  const entry = { status: "active" as const, updated_at: "2026-12-07T06:40:00.000Z", agent_version_id: "ver-3" };

  it("在途、已确认、定时已执行分别独立", () => {
    expect(deriveEntryReviewAction({ runStatus: "running", artifact: artifactOf(), entry })).toBe("in_flight");
    expect(deriveEntryReviewAction({ runStatus: "success", artifact: artifactOf({
      confirmation: { at: "x", run_id: "1661", entry_id: "11", entry_version_id: "ver-3", invalidated_by_ref: "review:1661:ver-3", reason: "r" },
    }), entry })).toBe("confirmed");
    expect(deriveEntryReviewAction({ runStatus: "success", artifact: artifactOf(), entry: { ...entry, status: "invalidated" } }))
      .toBe("invalidated_elsewhere");
    expect(deriveEntryReviewAction({
      runStatus: "success", artifact: artifactOf(), runId: "1661",
      entry: { ...entry, status: "invalidated", invalidated_by_ref: "review:1661:ver-3" },
    })).toBe("confirmed");
    // 已受理未结算（服务中断/执行权回收）没有可确认的建议
    expect(deriveEntryReviewAction({ runStatus: "failed", artifact: artifactOf({ stage: "running", decision: null }), entry }))
      .toBe("failed");
  });

  it("待确认、无动作、失败要按真实产物区分", () => {
    expect(deriveEntryReviewAction({ runStatus: "success", artifact: artifactOf(), entry })).toBe("pending_confirmation");
    const keep = artifactOf({ decision: { ...artifactOf().decision, verdict: "revalidated" } });
    expect(deriveEntryReviewAction({ runStatus: "success", artifact: keep, entry })).toBe("no_action");
    const pending = artifactOf({ decision: { ...artifactOf().decision, state: "pending", verdict: null } });
    expect(deriveEntryReviewAction({ runStatus: "success", artifact: pending, entry })).toBe("no_action");
    const failed = artifactOf({ decision: { ...artifactOf().decision, state: "failed", verdict: null } });
    expect(deriveEntryReviewAction({ runStatus: "failed", artifact: failed, entry })).toBe("failed");
    expect(deriveEntryReviewAction({ runStatus: null, artifact: null, entry })).toBe("none");
  });

  it("来源在建议之后被更新过就是陈旧，不能再确认", () => {
    expect(deriveEntryReviewAction({
      runStatus: "success", artifact: artifactOf(),
      entry: { ...entry, updated_at: "2026-12-07T09:00:00.000Z" },
    })).toBe("stale");
    expect(deriveEntryReviewAction({
      runStatus: "success", artifact: artifactOf(),
      entry: { ...entry, agent_version_id: "ver-4" },
    })).toBe("stale");
  });
});

describe("确认阻塞条件", () => {
  it("只有同来源同版本、成功的失效建议才可确认", () => {
    expect(entryReviewConfirmBlocker(ENTRY, artifactOf())).toBe("ok");
    expect(entryReviewConfirmBlocker({ ...ENTRY, status: "invalidated" }, artifactOf())).toBe("already_invalidated");
    expect(entryReviewConfirmBlocker(ENTRY, artifactOf({
      decision: { ...artifactOf().decision, verdict: "revalidated" },
    }))).toBe("not_suggestion");
    expect(entryReviewConfirmBlocker(ENTRY, artifactOf({
      decision: { ...artifactOf().decision, state: "pending" },
    }))).toBe("not_suggestion");
    expect(entryReviewConfirmBlocker(ENTRY, artifactOf({ entry_version_id: "ver-2" }))).toBe("stale");
    expect(entryReviewConfirmBlocker({ ...ENTRY, updated_at: "2026-12-07T09:00:00.000Z" }, artifactOf())).toBe("stale");
  });
});

/* ---------- 确认事务：只改一条来源、重复确认回原回执 ---------- */

const savedEnv = new Map<string, string | undefined>();
function setEnv(key: string, value: string): void {
  if (!savedEnv.has(key)) savedEnv.set(key, process.env[key]);
  process.env[key] = value;
}
beforeEach(() => {
  setEnv("WORKBENCH_MODE", "takeover");
  setEnv("WORKBENCH_TAKEOVER_DB", "stock");
  setEnv("WORKBENCH_TAKEOVER_DB_OID", "16384");
  setEnv("WORKBENCH_TAKEOVER_CONFIRM", "1");
  setEnv("WORKBENCH_WRITE_ENABLED", "1");
  setEnv("WORKBENCH_WRITE_CAPABILITIES", "settings,plan,collect");
});
afterEach(() => {
  for (const [key, value] of savedEnv) {
    if (value === undefined) delete process.env[key]; else process.env[key] = value;
  }
  savedEnv.clear();
});

function makeConfirmPool(options: { entry?: Record<string, unknown>; artifacts: unknown[]; status?: string }) {
  const state = {
    entry: { ...ENTRY, ...(options.entry ?? {}) } as Record<string, unknown>,
    artifacts: structuredClone(options.artifacts),
    runStatus: options.status ?? "success",
    entryUpdates: 0,
  };
  const query = async (sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> => {
    if (sql === "BEGIN" || sql === "COMMIT" || sql === "ROLLBACK") return { rows: [] };
    if (sql.includes("current_database()")) {
      return { rows: [{ database: "stock", database_oid: "16384", server_addr: null, server_port: 5432, server_version: "16" }] };
    }
    if (/FROM workbench_pool_entry/u.test(sql) && sql.includes("FOR UPDATE")) {
      return { rows: [state.entry] };
    }
    if (sql.includes("FROM job_run WHERE id = $1::bigint")) {
      return { rows: [{ artifacts: state.artifacts, status: state.runStatus }] };
    }
    if (sql.includes("UPDATE workbench_pool_entry")) {
      if (state.entry.updated_at !== params[4]) return { rows: [] };
      state.entryUpdates += 1;
      state.entry = {
        ...state.entry, status: "invalidated", invalidated_reason: params[1],
        invalidated_by_ref: params[2], reviewed_by_agent_id: params[3],
        updated_at: "2026-12-07T10:00:00.000Z",
      };
      return { rows: [state.entry] };
    }
    if (sql.includes("UPDATE job_run SET artifacts")) {
      state.artifacts = JSON.parse(String(params[1]));
      return { rows: [] };
    }
    return { rows: [] };
  };
  const client = { query, release: () => undefined };
  return { pool: { query, connect: async () => client } as unknown as pg.Pool, state };
}

describe("确认失效只改所选来源", () => {
  it("成功确认：写入失效与回执；重复确认返回同一回执且不重复写", async () => {
    const { pool, state } = makeConfirmPool({ artifacts: [artifactOf()] });
    const first = await confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" });
    expect(first.idempotent).toBe(false);
    expect(first.confirmation.invalidated_by_ref).toBe("review:1661:ver-3");
    expect(first.entry.status).toBe("invalidated");
    expect(first.confirmation.reason).toContain("118.40");
    expect(state.entryUpdates).toBe(1);
    const stored = readPoolEntryReviewArtifact(state.artifacts, "11");
    expect(stored?.confirmation?.run_id).toBe("1661");

    const second = await confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" });
    expect(second.idempotent).toBe(true);
    expect(second.confirmation).toEqual(first.confirmation);
    expect(state.entryUpdates).toBe(1); // 没有第二次写
  });

  it("错用另一条来源的运行号会被拒绝", async () => {
    const { pool, state } = makeConfirmPool({ artifacts: [artifactOf({ entry_id: "12" })] });
    await expect(confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "RUN_SOURCE_MISMATCH" });
    expect(state.entryUpdates).toBe(0);
  });

  it("来源已被更新时拒绝旧建议，不覆盖新状态", async () => {
    const { pool, state } = makeConfirmPool({
      entry: { updated_at: "2026-12-07T09:30:00.000Z" },
      artifacts: [artifactOf()],
    });
    await expect(confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "REVISION_CONFLICT" });
    expect(state.entryUpdates).toBe(0);
    expect(state.entry.status).toBe("active");
  });

  it("建议还在跑或没结算成功时不能确认", async () => {
    const running = makeConfirmPool({ artifacts: [artifactOf()], status: "running" });
    await expect(confirmPoolEntryInvalidation(running.pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "RUN_NOT_SETTLED" });
    expect(running.state.entryUpdates).toBe(0);

    const unsettled = makeConfirmPool({ artifacts: [artifactOf({ stage: "running", decision: null })], status: "success" });
    await expect(confirmPoolEntryInvalidation(unsettled.pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "RUN_NOT_SETTLED" });
    expect(unsettled.state.entryUpdates).toBe(0);
  });

  it("不是失效建议（继续关注）时不能确认", async () => {
    const { pool, state } = makeConfirmPool({
      artifacts: [artifactOf({ decision: { ...artifactOf().decision, verdict: "revalidated" } })],
    });
    await expect(confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "NOT_INVALIDATION_SUGGESTION" });
    expect(state.entryUpdates).toBe(0);
  });
});

/* ---------- 领取执行权与迟到回包：只执行一次模型、旧代不能覆写 ---------- */

const agentState = vi.hoisted(() => ({ onMain: null as null | (() => void) }));

vi.mock("./registry.js", () => ({
  ensureWorkbenchTasks: async () => ({ workbench_pool_review: "9" }),
}));
vi.mock("../agents/service.js", () => ({
  mainAgentStatus: async () => {
    agentState.onMain?.();
    return { agent: { id: "9" }, available: true, reasons: [] };
  },
  resolveAgentVersion: async (_db: unknown, agentId: string) => ({
    agent_id: agentId, agent_version_id: agentId === "9" ? "ver-9" : "ver-3", version_no: 3,
    model_id: "model", prompt_revision_id: "prompt", tools: [], prompt_revision_no: 1,
    prompt_content: "prompt", model_snapshot: null,
  }),
}));

const ACTIVE_STATUSES = ["queued", "acquiring", "running", "committing"];

/** 工件里的执行代次（与 job_run.attempt_count 无关）。 */
function entryReviewAttemptOf(artifacts: unknown[]): number | null {
  let value: number | null = null;
  for (const item of artifacts) {
    if (!item || typeof item !== "object") continue;
    const row = item as { kind?: unknown; attempt?: unknown };
    if (row.kind !== "pool_entry_review" || typeof row.attempt !== "number") continue;
    value = value === null ? row.attempt : Math.max(value, row.attempt);
  }
  return value;
}

interface FakeRun {
  id: string; job_id: string; target_date: string; scope_key: string; trigger_kind: string;
  status: string; attempt_count: number; artifacts: unknown[];
  started_at: string; finished_at: string | null; log: string;
}

function fakeRun(overrides: Partial<FakeRun> = {}): FakeRun {
  return {
    id: "1661", job_id: "9", target_date: "2026-12-07", scope_key: "entry:11", trigger_kind: "manual",
    status: "failed", attempt_count: 1, artifacts: [artifactOf()],
    started_at: "2026-12-07T03:00:00.000Z", finished_at: null, log: "",
    ...overrides,
  };
}

/** 状态化假池：模拟来源行锁（BEGIN/COMMIT 串行）、活动范围唯一索引与执行标识 CAS。 */
function makeReviewPool(options: {
  entry?: Record<string, unknown>;
  runs?: FakeRun[];
  bars?: boolean;
  close?: number;
  /** 模拟仍被别的执行者持有的会话锁（运行锁或 P1 准入位）。 */
  heldLocks?: string[];
  /** 这些键的解锁语句返回失败，用来验证连接被销毁而不是还池。 */
  failUnlock?: string[];
  /** 命中即抛错：用真实语句失败验证会话被销毁、原始错误被保留。 */
  throwing?: Array<{ match: string; message: string }>;
  hooks?: { onEntryRead?: () => void; beforeInsert?: () => void };
} = {}) {
  const state = {
    entry: { ...ENTRY, ...(options.entry ?? {}) } as Record<string, unknown>,
    runs: (options.runs ?? []).map((row) => ({ ...row, artifacts: structuredClone(row.artifacts) })),
    nextId: 1700,
    modelCalls: 0,
    entryWrites: 0,
    bars: options.bars !== false,
    close: options.close ?? 116.85,
    locks: new Set<string>(options.heldLocks ?? []),
    failUnlock: new Set<string>(options.failUnlock ?? []),
    connects: 0,
    releases: 0,
    destroyed: 0,
  };
  let gate: Promise<void> | null = null;
  const acquire = async (): Promise<() => void> => {
    while (gate) await gate;
    let release!: () => void;
    gate = new Promise<void>((resolve) => { release = resolve; });
    return () => { gate = null; release(); };
  };
  let releaseTx: (() => void) | null = null;
  const reply = (rows: unknown[]) => ({ rows, rowCount: rows.length });
  const byScope = (jobId: string, scope: string) => state.runs
    .filter((row) => row.job_id === jobId && row.scope_key === scope)
    .sort((a, b) => Number(b.id) - Number(a.id));

  const query = async (sql: string, params: unknown[] = []) => {
    const t = sql.replace(/\s+/gu, " ").trim();
    const boom = options.throwing?.find((item) => t.includes(item.match));
    if (boom) throw new Error(boom.message);
    if (t === "BEGIN") { releaseTx = await acquire(); return reply([]); }
    if (t === "COMMIT" || t === "ROLLBACK") { releaseTx?.(); releaseTx = null; return reply([]); }
    if (t.includes("pg_try_advisory_lock")) {
      const runId = String(params[1] ?? "").replace("analysis_run:", "");
      if (state.locks.has(runId)) return reply([{ ok: false }]);
      state.locks.add(runId);
      return reply([{ ok: true }]);
    }
    if (t.includes("pg_advisory_unlock")) {
      const key = String(params[1] ?? "").replace("analysis_run:", "");
      if (state.failUnlock.has(key) || state.failUnlock.has(String(params[1] ?? ""))) {
        return reply([{ ok: false }]);
      }
      state.locks.delete(key);
      return reply([{ ok: true }]);
    }
    if (t.includes("current_database()")) {
      return reply([{ database: "stock", database_oid: "16384", server_addr: null, server_port: 5432, server_version: "16" }]);
    }
    if (t.includes("FROM workbench_pool_entry")) {
      const snapshot = { ...state.entry };
      options.hooks?.onEntryRead?.();
      return reply([snapshot]);
    }
    if (t.includes("FROM market_trading_day WHERE trade_date")) return reply([{ is_open: true }]);
    if (t.includes("max(trade_date)")) return reply([{ d: "2026-12-04" }]);
    if (t.includes("FROM agent_version WHERE id")) return reply([{ version_no: 3 }]);
    if (t.includes("FROM agent a WHERE a.id")) return reply([{ status: "enabled", latest_version_no: 3 }]);
    if (t.includes("FROM market_bar")) {
      if (!state.bars) return reply([]);
      const wanted = Array.isArray(params[1]) ? (params[1] as string[]) : ["2026-12-07", "2026-12-04"];
      return reply(wanted.map((date) => ({
        code: state.entry.instrument_code as string, date, close: state.close, prev_close: 118.4, return_pct: -1.31,
        bar_time: null, source_channel: "hithink", read_at: "2026-12-07T03:00:00.000000Z",
      })));
    }
    if (t.includes("SELECT name FROM market_instrument")) return reply([{ name: "中际旭创" }]);
    if (t.startsWith("INSERT INTO job_run")) {
      options.hooks?.beforeInsert?.();
      const entryInsert = t.includes("'manual'") && params.length === 4;
      const jobId = String(params[0]);
      const date = String(params[1]);
      const scope = entryInsert ? String(params[3]) : "global";
      if (entryInsert && byScope(jobId, scope).some((row) => ACTIVE_STATUSES.includes(row.status))) {
        throw Object.assign(new Error("duplicate key value violates unique constraint"), {
          code: "23505", constraint: "job_run_active_scope_unique",
        });
      }
      const id = String(state.nextId++);
      state.runs.push({
        id, job_id: jobId, target_date: date, scope_key: scope, trigger_kind: "manual",
        status: "running", attempt_count: 1,
        artifacts: entryInsert ? (JSON.parse(String(params[2])) as unknown[]) : [],
        started_at: "2026-12-07T03:00:01.000Z", finished_at: null, log: "",
      });
      return reply([{ id }]);
    }
    if (t.includes("SET status = 'running', started_at = now()")) {
      const [runId, jobId, scope, status] = params.map(String);
      const row = state.runs.find((item) => item.id === runId);
      if (!row || row.job_id !== jobId || row.scope_key !== scope || row.status !== status) return reply([]);
      row.status = "running";
      row.finished_at = null;
      return reply([{ id: row.id }]);
    }
    if (t.includes("UPDATE job_run SET status = $3, finished_at = now()")) {
      const [runId, generation, status, log] = params as [string, number, string, string];
      const row = state.runs.find((item) => item.id === runId);
      const stored = entryReviewAttemptOf(row?.artifacts ?? []);
      if (!row || row.status !== "running" || stored !== Number(generation)) return reply([]);
      row.status = status;
      row.log = log;
      row.finished_at = "2026-12-07T03:00:02.000Z";
      return reply([{ id: row.id }]);
    }
    if (t.includes("UPDATE job_run SET status = $2, log = $3")) {
      const row = state.runs.find((item) => item.id === String(params[0]));
      if (row) { row.status = String(params[1]); row.log = String(params[2]); }
      return reply([]);
    }
    if (t.includes("UPDATE job_run SET artifacts = $2::jsonb")) {
      const row = state.runs.find((item) => item.id === String(params[0]));
      if (row) row.artifacts = JSON.parse(String(params[1])) as unknown[];
      return reply([]);
    }
    if (t.includes("FROM job_run WHERE id = $1::bigint FOR UPDATE")) {
      const row = state.runs.find((item) => item.id === String(params[0]));
      return reply(row ? [{ artifacts: structuredClone(row.artifacts), status: row.status }] : []);
    }
    if (t.includes("SELECT artifacts FROM job_run WHERE id = $1::bigint")) {
      const row = state.runs.find((item) => item.id === String(params[0]));
      return reply(row ? [{ artifacts: structuredClone(row.artifacts), status: row.status }] : []);
    }
    if (t.includes("JOIN job_definition") && t.includes("WHERE r.id = $1::bigint")) {
      const row = state.runs.find((item) => item.id === String(params[0]));
      return reply(row ? [{
        run_id: row.id, status: row.status, artifacts: structuredClone(row.artifacts),
        trigger_kind: row.trigger_kind, scope_key: row.scope_key, job_code: "workbench_pool_review",
      }] : []);
    }
    if (t.startsWith("SELECT id::text AS run_id, status, artifacts FROM job_run")) {
      const [jobId, scope, date] = params.map(String);
      const row = byScope(jobId, scope).find((item) => item.target_date === date);
      return reply(row ? [{ run_id: row.id, status: row.status, artifacts: structuredClone(row.artifacts) }] : []);
    }
    if (t.startsWith("SELECT id::text AS run_id FROM job_run")) {
      const [jobId, scope] = params.map(String);
      const row = byScope(jobId, scope).find((item) => ACTIVE_STATUSES.includes(item.status));
      return reply(row ? [{ run_id: row.id }] : []);
    }
    if (t.includes("UPDATE workbench_pool_entry")) {
      state.entryWrites += 1;
      // 定时写回：$7=预期 updated_at、$8=预期状态
      if (t.includes("AND status = $8")) {
        if (state.entry.updated_at !== params[6] || state.entry.status !== params[7]) return reply([]);
        state.entry = { ...state.entry, status: params[1], updated_at: "2026-12-07T04:00:00.000Z" };
        return reply([{ id: state.entry.id }]);
      }
      // 确认写回：$5=预期 updated_at、$6=预期状态
      if (state.entry.updated_at !== params[4] || state.entry.status !== params[5]) return reply([]);
      state.entry = {
        ...state.entry, status: "invalidated", invalidated_reason: params[1],
        invalidated_by_ref: params[2], reviewed_by_agent_id: params[3],
        updated_at: "2026-12-07T10:00:00.000Z",
      };
      return reply([state.entry]);
    }
    return reply([]);
  };
  const client = {
    query,
    release: (destroy?: boolean | Error) => {
      if (destroy === true || destroy instanceof Error) state.destroyed += 1;
      else state.releases += 1;
    },
  };
  return {
    pool: {
      query,
      connect: async () => {
        state.connects += 1;
        return client;
      },
    } as unknown as pg.Pool,
    state,
  };
}

function modelStub(state: { modelCalls: number }) {
  return Object.assign(async () => {
    state.modelCalls += 1;
    await new Promise((resolve) => setTimeout(resolve, 5));
    return {
      verdict: "invalidated" as const,
      reason: "收盘 116.85 跌破 60 日线 118.40",
      evidence: ["收盘 116.85 < 118.40"],
    };
  }, { generator: "model" as const });
}

describe("发起复核的执行权", () => {
  it("并发双击只执行一次模型，第二请求回同一原号", async () => {
    const { pool, state } = makeReviewPool();
    const executor = modelStub(state);
    const [a, b] = await Promise.all([
      reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", expected_updated_at: ENTRY.updated_at, executor }),
      reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", expected_updated_at: ENTRY.updated_at, executor }),
    ]);
    expect(state.modelCalls).toBe(1);
    expect(state.runs).toHaveLength(1);
    expect(a.run_id).toBe(b.run_id);
    expect([a.state, b.state].sort()).toEqual(["in_flight", "success"]);
    expect(state.runs[0].attempt_count).toBe(1);
    const artifact = readPoolEntryReviewArtifact(state.runs[0].artifacts, "11");
    expect(artifact?.stage).toBe("settled");
    expect(artifact?.facts_dates).toEqual(["2026-12-07", "2026-12-04"]);
    expect(artifact?.entry_invalidation).toBe(ENTRY.invalidation);
  });

  it("失败号的并发重试仍只执行一次模型，同一运行号 attempt+1", async () => {
    const failed = artifactOf({
      stage: "settled",
      decision: { ...artifactOf().decision, state: "failed", verdict: null, error: "timeout" },
    });
    const { pool, state } = makeReviewPool({ runs: [fakeRun({ status: "failed", artifacts: [failed] })] });
    const executor = modelStub(state);
    const [a, b] = await Promise.all([
      reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", executor }),
      reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", executor }),
    ]);
    expect(state.modelCalls).toBe(1);
    expect(state.runs).toHaveLength(1);
    expect(state.runs[0].id).toBe("1661");
    // 旧协议 attempt_count 保持原值，执行代次写在工件里
    expect(state.runs[0].attempt_count).toBe(1);
    expect(entryReviewAttemptOf(state.runs[0].artifacts)).toBe(2);
    expect(a.run_id).toBe("1661");
    expect(b.run_id).toBe("1661");
    expect([a.state, b.state].sort()).toEqual(["in_flight", "success"]);
  });

  it("同日成功但来源已变时不复用旧建议，另起一次并保留旧号", async () => {
    const stale = artifactOf({ entry_updated_at: "2026-12-07T05:00:00.000Z" });
    const { pool, state } = makeReviewPool({ runs: [fakeRun({ status: "success", artifacts: [stale] })] });
    const result = await reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", executor: modelStub(state) });
    expect(result.reused).toBe(false);
    expect(state.modelCalls).toBe(1);
    expect(state.runs).toHaveLength(2);
    expect(state.runs[1].id).not.toBe("1661");
  });

  it("同日成功且依据未变时直接复用，不再调用模型", async () => {
    const { pool, state } = makeReviewPool({
      runs: [fakeRun({ status: "success", artifacts: [artifactOf()] })],
    });
    const result = await reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", expected_updated_at: ENTRY.updated_at, executor: modelStub(state),
    });
    expect(result.reused).toBe(true);
    expect(result.run_id).toBe("1661");
    expect(state.modelCalls).toBe(0);
    expect(state.runs).toHaveLength(1);
  });

  it("新建时撞活动范围唯一索引：回实际占用号，不裸抛也不重复调模型", async () => {
    const { pool, state } = makeReviewPool({
      hooks: {
        beforeInsert: () => {
          // 模拟另一请求在我们查完在途之后、插入之前先建成运行
          state.runs.push({
            id: "1699", job_id: "9", target_date: "2026-12-07", scope_key: "entry:11",
            trigger_kind: "manual", status: "running", attempt_count: 1,
            artifacts: [{ kind: "pool_entry_review", entry_id: "11", attempt: 1 }],
            started_at: "2026-12-07T03:00:00.000Z", finished_at: null, log: "",
          });
        },
      },
    });
    const result = await reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    });
    expect(result.state).toBe("in_flight");
    expect(result.run_id).toBe("1699");
    expect(state.modelCalls).toBe(0);
    expect(state.runs).toHaveLength(1);
  });

  it("执行权被回收后结算不覆盖终态与工件", async () => {
    const { pool, state } = makeReviewPool();
    const stealing = Object.assign(async () => {
      state.modelCalls += 1;
      // 模拟服务重启：本运行先被如实收敛为失败，执行权不复存在
      state.runs[0].status = "failed";
      return { verdict: "invalidated" as const, reason: "r", evidence: [] };
    }, { generator: "model" as const });
    const result = await reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", executor: stealing });
    expect(result.state).toBe("failed");
    expect(result.decision?.error).toBe("EXECUTION_LOST");
    expect(state.runs[0].status).toBe("failed");
    const artifact = readPoolEntryReviewArtifact(state.runs[0].artifacts, "11");
    expect(artifact?.stage).toBe("running");
    expect(artifact?.decision).toBeNull();
  });
});

describe("定时写回的迟到回包", () => {
  it("缺行情晚回不把已确认失效的来源改回待复核，并记 skipped", async () => {
    const { pool, state } = makeReviewPool({
      bars: false,
      runs: [fakeRun({ status: "running", artifacts: [] })],
      hooks: {
        onEntryRead: () => {
          // 读完之后、写回之前，用户确认了失效
          state.entry = { ...state.entry, status: "invalidated", updated_at: "2026-12-07T10:00:00.000Z" };
        },
      },
    });
    const result = await runPoolReview(pool, {
      date: "2026-12-07", run_id: "1661", executor: modelStub(state),
    });
    expect(state.modelCalls).toBe(0);
    expect(state.entry.status).toBe("invalidated");
    expect(result.summary.skipped).toBe(1);
    expect(state.runs[0].status).toBe("partial");
    const artifact = readPoolReviewArtifact(state.runs[0].artifacts, "pool_review:2026-12-07");
    expect(artifact.entries["11"]?.state).toBe("skipped");
    expect(artifact.entries["11"]?.error).toBe("SOURCE_CHANGED");
  });
});

function recoveryPoolFor(
  rows: unknown[],
  held: string[],
  options: { failUpdate?: boolean; failUnlock?: boolean; failLockQuery?: boolean } = {},
) {
  const recorded: Array<{ sql: string; params: unknown[] }> = [];
  const locks = new Set(held);
  const counters = { connects: 0, releases: 0, destroyed: 0 };
  const clientQuery = async (sql: string, params: unknown[] = []) => {
    const runId = String(params[1] ?? "").replace("analysis_run:", "");
    if (sql.includes("pg_try_advisory_lock")) {
      if (options.failLockQuery) throw new Error("lock query boom");
      return { rows: [{ ok: !locks.has(runId) }] };
    }
    if (sql.includes("pg_advisory_unlock") && options.failUnlock) return { rows: [{ ok: false }] };
    if (/UPDATE job_run/u.test(sql) && options.failUpdate) throw new Error("recovery update boom");
    if (sql.includes("pg_advisory_unlock")) { locks.delete(runId); return { rows: [{ ok: true }] }; }
    recorded.push({ sql, params });
    if (/UPDATE job_run/u.test(sql)) return { rows: [{ id: String(params[0]) }] };
    return { rows: [] };
  };
  const pool = {
    query: async (sql: string, params: unknown[] = []) => {
      recorded.push({ sql, params });
      if (sql.includes("status = 'running'") && sql.includes("d.code AS job_code")) return { rows };
      return { rows: [] };
    },
    connect: async () => {
      counters.connects += 1;
      return {
        query: clientQuery,
        release: (destroy?: boolean | Error) => {
          if (destroy === true || destroy instanceof Error) counters.destroyed += 1;
          else counters.releases += 1;
        },
      };
    },
  } as unknown as pg.Pool;
  return { pool, recorded, counters };
}

describe("重启恢复的单来源复核", () => {


  it("恢复查询读得到 scope_key，且只在执行方已释放运行锁时收敛", async () => {
    setEnv("WORKBENCH_JOB_CODES", "workbench_pool_review");
    const base = {
      job_code: "workbench_pool_review", job_type: "analysis", trigger_kind: "manual",
      attempt_count: 2, status: "running", log: "",
    };
    const rows = [
      // 执行方已退出（锁可获取）：按工件代次收敛
      { ...base, id: "1", scope_key: "entry:11", started_at: "2026-12-07T03:00:00.000Z",
        artifacts: [{ kind: "pool_entry_review", entry_id: "11", attempt: 2, lock_protocol: "session-lock-v1", stage: "running" }] },
      // 活着的 HTTP 执行者仍持锁：调度重启不能判死
      { ...base, id: "2", scope_key: "entry:11", started_at: "2026-12-07T03:00:00.000Z",
        artifacts: [{ kind: "pool_entry_review", entry_id: "11", attempt: 3, lock_protocol: "session-lock-v1", stage: "running" }] },
      // 没有持锁协议标记的旧行：只读，不判死也不入队
      { ...base, id: "3", scope_key: "entry:13", started_at: "2026-12-07T03:00:00.000Z",
        artifacts: [{ kind: "pool_entry_review", entry_id: "13", attempt: 1 }] },
    ];
    const { pool, recorded, counters } = recoveryPoolFor(rows, ["2"]);
    const recovered = await recoverInterruptedJobRuns(
      { pool, databaseUrl: "postgres://stub/none" }, new Date("2026-12-07T03:00:00Z"),
    );
    const scan = recorded.find((item) => item.sql.includes("status = 'running'") && item.sql.includes("d.code AS job_code"));
    expect(scan?.sql).toContain("r.scope_key");
    expect(recovered).toBe(1);
    const updates = recorded.filter((item) => /UPDATE job_run/u.test(item.sql));
    expect(updates).toHaveLength(1);
    expect(updates[0].params[0]).toBe("1");
    expect(updates[0].params[3]).toBe(2); // 按工件代次 CAS，不用 attempt_count
    // 取锁、写回、解锁都在同一条借来的连接上完成；无标记的旧行不借连接、不判死
    expect(counters.connects).toBe(2);
    expect(counters.releases).toBe(2);
    expect(counters.destroyed).toBe(0);
  });
});

describe("同日依据与在途跟踪", () => {
  it("第三次同号待核仍能受理：代次递增、attempt_count 不动、不调模型", async () => {
    const pending = artifactOf({
      attempt: 2, stage: "settled", facts_fingerprint: "",
      decision: { ...artifactOf().decision, state: "pending", verdict: "pending", reason: "缺行情" },
    });
    const { pool, state } = makeReviewPool({
      bars: false,
      runs: [fakeRun({ status: "partial", attempt_count: 2, artifacts: [pending] })],
    });
    const result = await reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    });
    expect(result.state).toBe("pending");
    expect(state.modelCalls).toBe(0);
    // 旧协议 attempt_count 上限仍是 2：这里不写第三次
    expect(state.runs[0].attempt_count).toBe(2);
    expect(state.runs[0].status).toBe("partial");
    const artifact = readPoolEntryReviewArtifact(state.runs[0].artifacts, "11");
    expect(artifact?.attempt).toBe(3);
    expect(artifact?.stage).toBe("settled");
  });

  it("同日行情被修订后不复用旧建议，按新依据重新受理", async () => {
    const { pool, state } = makeReviewPool({
      close: 117.2,
      runs: [fakeRun({ status: "success", artifacts: [artifactOf()] })],
    });
    const result = await reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    });
    expect(result.reused).toBe(false);
    expect(state.modelCalls).toBe(1);
    expect(state.runs).toHaveLength(2);
  });

  it("按原号从在途读到终态：在途不可确认，完成后才可确认", async () => {
    const { pool, state } = makeReviewPool({
      runs: [fakeRun({ status: "running", artifacts: [artifactOf({ stage: "running", decision: null, facts_fingerprint: "" })] })],
    });
    const inFlight = await readPoolEntryReview(pool, { entry_id: "11", run_id: "1661" });
    expect(inFlight.action).toBe("in_flight");
    expect(inFlight.decision).toBeNull();
    await expect(confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "RUN_NOT_SETTLED" });

    state.runs[0].status = "success";
    state.runs[0].artifacts = [artifactOf()];
    const done = await readPoolEntryReview(pool, { entry_id: "11", run_id: "1661" });
    expect(done.action).toBe("pending_confirmation");
    expect(done.decision?.state).toBe("success");
  });

  it("旧的无工件在途行按真实任务码与精确 scope 可读，但不能确认", async () => {
    const { pool } = makeReviewPool({ runs: [fakeRun({ status: "running", artifacts: [] })] });
    const view = await readPoolEntryReview(pool, { entry_id: "11", run_id: "1661" });
    expect(view.action).toBe("in_flight");
    expect(view.decision).toBeNull();
    await expect(confirmPoolEntryInvalidation(pool, { entry_id: "11", run_id: "1661" }))
      .rejects.toMatchObject({ code: "RUN_SOURCE_MISMATCH" });
  });
});

describe("连接占用与准入", () => {
  it("整条复核只在受理的那一条连接上完成，不另借连接", async () => {
    const { pool, state } = makeReviewPool();
    const result = await reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    });
    expect(result.state).toBe("success");
    expect(state.connects).toBe(1); // 受理、运行锁、结算共用同一条连接
    expect(state.releases).toBe(1);
    expect(state.destroyed).toBe(0);
    expect(state.locks.size).toBe(0); // 准入锁与运行锁都已释放
  });

  it("别的来源正在复核时明确报忙：不建运行、不调模型、连接归还", async () => {
    const { pool, state } = makeReviewPool({ heldLocks: ["workbench_pool_entry_review:slot"] });
    await expect(reviewPoolEntry(pool, {
      entry_id: "12", date: "2026-12-07", executor: modelStub(state),
    })).rejects.toMatchObject({ code: "REVIEW_BUSY" });
    expect(state.runs).toHaveLength(0);
    expect(state.modelCalls).toBe(0);
    expect(state.connects).toBe(1);
    expect(state.releases).toBe(1);
  });

  it("解锁失败时销毁连接，不把可能仍持锁的会话还池", async () => {
    const { pool, state } = makeReviewPool({ failUnlock: ["analysis_run:1700"] });
    await reviewPoolEntry(pool, { entry_id: "11", date: "2026-12-07", executor: modelStub(state) });
    expect(state.destroyed).toBe(1);
    expect(state.releases).toBe(0);
  });
});

describe("会话不可信时只销毁、不还池", () => {
  it("恢复写回抛错且解锁失败：销毁一次、不普通归还、保留原始错误", async () => {
    setEnv("WORKBENCH_JOB_CODES", "workbench_pool_review");
    const rows = [{
      job_code: "workbench_pool_review", job_type: "analysis", trigger_kind: "manual",
      attempt_count: 2, status: "running", log: "", id: "1", scope_key: "entry:11",
      started_at: "2026-12-07T03:00:00.000Z",
      artifacts: [{ kind: "pool_entry_review", entry_id: "11", attempt: 2, lock_protocol: "session-lock-v1", stage: "running" }],
    }];
    const { pool, counters } = recoveryPoolFor(rows, [], { failUpdate: true, failUnlock: true });
    await expect(recoverInterruptedJobRuns(
      { pool, databaseUrl: "postgres://stub/none" }, new Date("2026-12-07T03:00:00Z"),
    )).rejects.toThrow("recovery update boom");
    expect(counters.destroyed).toBe(1);
    expect(counters.releases).toBe(0);
  });

  it("混合/P1 工件不匹配时不判失主，也不借别条代次", async () => {
    setEnv("WORKBENCH_JOB_CODES", "workbench_pool_review");
    const base = {
      job_code: "workbench_pool_review", job_type: "analysis", trigger_kind: "manual",
      attempt_count: 2, status: "running", log: "", started_at: "2026-12-07T03:00:00.000Z",
    };
    const rows = [
      // 两份候选：分不清哪份在跑，不判死
      { ...base, id: "1", scope_key: "entry:11", artifacts: [
        { kind: "pool_entry_review", entry_id: "11", attempt: 1, lock_protocol: "session-lock-v1", stage: "running" },
        { kind: "pool_entry_review", entry_id: "11", attempt: 2, lock_protocol: "session-lock-v1", stage: "running" },
      ] },
      // entry 与 scope 不一致：来源对不上，不判死
      { ...base, id: "2", scope_key: "entry:11", artifacts: [
        { kind: "pool_entry_review", entry_id: "12", attempt: 1, lock_protocol: "session-lock-v1", stage: "running" },
      ] },
      // 已结算的工件：不是在途
      { ...base, id: "3", scope_key: "entry:13", artifacts: [
        { kind: "pool_entry_review", entry_id: "13", attempt: 1, lock_protocol: "session-lock-v1", stage: "settled" },
      ] },
    ];
    const { pool, recorded, counters } = recoveryPoolFor(rows, []);
    const recovered = await recoverInterruptedJobRuns(
      { pool, databaseUrl: "postgres://stub/none" }, new Date("2026-12-07T03:00:00Z"),
    );
    expect(recovered).toBe(0);
    expect(counters.connects).toBe(0);
    expect(recorded.filter((item) => /UPDATE job_run/u.test(item.sql))).toHaveLength(0);
  });
});

describe("受理异常路径的连接归宿", () => {
  it("取锁查询抛错：销毁会话、保留原始错误", async () => {
    const { pool, state } = makeReviewPool({
      throwing: [{ match: "pg_try_advisory_lock", message: "lock query boom" }],
    });
    await expect(reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    })).rejects.toThrow("lock query boom");
    expect(state.destroyed).toBe(1);
    expect(state.releases).toBe(0);
    expect(state.runs).toHaveLength(0);
  });

  it("回滚失败：销毁会话、不再在该连接上查赢家、保留原始错误", async () => {
    const { pool, state } = makeReviewPool({
      throwing: [
        { match: "INSERT INTO job_run", message: "insert boom" },
        { match: "ROLLBACK", message: "rollback boom" },
      ],
    });
    await expect(reviewPoolEntry(pool, {
      entry_id: "11", date: "2026-12-07", executor: modelStub(state),
    })).rejects.toThrow("insert boom");
    expect(state.destroyed).toBe(1);
    expect(state.releases).toBe(0);
    expect(state.modelCalls).toBe(0);
  });
});

// 07 关注池：稳定来源引用、每日额度计算、多来源聚合与状态汇总。

describe("稳定来源引用", () => {
  it("同一来源重试得到同一个 ref，不同板块/版本得到不同 ref", () => {
    const base = { runId: "12", agentId: "1", versionId: "v-1", boardCode: "BK9001", instrumentCode: "600101.SH" };
    expect(sourceRefOf(base)).toBe("sector:12:1:v-1:BK9001:600101.SH");
    expect(sourceRefOf(base)).toBe(sourceRefOf({ ...base }));
    expect(sourceRefOf({ ...base, boardCode: "BK9002" })).not.toBe(sourceRefOf(base));
    expect(sourceRefOf({ ...base, versionId: "v-2" })).not.toBe(sourceRefOf(base));
    // 同一运行、同板块、同标的由两个 Agent 产出时必须区分，不能互相覆盖
    expect(sourceRefOf({ ...base, agentId: "2" })).not.toBe(sourceRefOf(base));
  });
});

describe("同一运行的来源证据不得串用", () => {
  it("按 运行+Agent版本+板块+标的 建键：同运行多 Agent 各自独立", () => {
    const base = { runId: "1491", agentVersionId: "12", boardCode: "881129.TI", code: "300308.SZ" };
    expect(evidenceKey(base)).not.toBe(evidenceKey({ ...base, agentVersionId: "13" }));
    expect(evidenceKey(base)).not.toBe(evidenceKey({ ...base, agentVersionId: "15" }));
    expect(evidenceKey(base)).not.toBe(evidenceKey({ ...base, boardCode: "881121.TI" }));
    expect(evidenceKey(base)).toBe(evidenceKey({ ...base }));
    // 备用键只在唯一匹配时使用，绝不能和精确键相同
    expect(evidenceKey({ ...base, loose: true })).not.toBe(evidenceKey(base));
  });

  it("缺 Agent 版本时不与有版本的键相同：旧提交不会顶替新来源", () => {
    const base = { runId: "1491", agentVersionId: "12", boardCode: "881129.TI", code: "300308.SZ" };
    expect(evidenceKey({ ...base, agentVersionId: null })).not.toBe(evidenceKey(base));
  });
});

describe("关注池回读可读的入池依据", () => {
  const candidate = {
    code: "603919.SH", board_code: "881273.TI", reason: "白酒弹性龙头：两连板",
    indicators: [{ name: "收盘价", unit: "元", value: "18.92", observed_at: "2026-12-07", evidence_ref: "market_bar:603919.SH:2026-12-07" }],
    entry: {
      status: "待触发", condition: "板块上涨家数不低于 2/3", price_zone: "18.92-20.81",
      target_date: "2026-12-08", invalidation: "收盘跌破 17.50 元",
    },
    evidence_refs: ["market_bar:603919.SH:2026-12-07"],
  };
  const entry = {
    ...ENTRY, id: "52", instrument_code: "603919.SH", agent_version_id: "15", source_run_id: "1660",
    source_ref: "sector:1660:7:15:881273.TI:603919.SH", entry_date: "2026-12-07",
    evidence: "market_bar:603919.SH:2026-12-07 · sector:881273.TI:2026-12-07",
    invalidation: "收盘跌破 17.50 元", agent_version_no: 2,
  };

  function listPoolOf(content: unknown) {
    const submissionSql: string[] = [];
    const query = async (sql: string): Promise<{ rows: unknown[] }> => {
      if (/count\(DISTINCT instrument_code\)/u.test(sql)) return { rows: [{ total: "1" }] };
      if (sql.includes("AS agent_version_no")) return { rows: [entry] };
      if (sql.includes("FROM market_instrument")) {
        return { rows: [{ code: "603919.SH", name: "金徽酒" }, { code: "881273.TI", name: "白酒" }] };
      }
      if (sql.includes("FROM task_submission")) {
        submissionSql.push(sql);
        return { rows: [{ run_id: "1660", agent_version_id: "15", content }] };
      }
      return { rows: [] };
    };
    return { pool: { query } as unknown as pg.Pool, submissionSql };
  }

  it("分阶段协议的冻结提交落在 sector_candidates：读取同时覆盖两个阶段，理由、指标与介入计划都能回读", async () => {
    const { pool, submissionSql } = listPoolOf({ candidates: [candidate] });
    const { items } = await listPool(pool, {});
    // 只查旧阶段名时新入池的来源一条都读不到，页面只能显示“当次未记录理由”
    expect(submissionSql).toHaveLength(1);
    expect(submissionSql[0]).toContain("'sector_selection'");
    expect(submissionSql[0]).toContain("'sector_candidates'");
    const detail = items[0]!.sources[0]!.evidence_detail;
    expect(detail).toMatchObject({
      reason: "白酒弹性龙头：两连板",
      key_metrics: [{ name: "收盘价", value: "18.92", unit: "元", observed_at: "2026-12-07" }],
      entry: { for_date: "2026-12-08", status: "待触发", price_zone: "18.92-20.81", invalidation: "收盘跌破 17.50 元" },
    });
    expect(detail!.missing).toEqual([]);
    expect(items[0]).toMatchObject({ instrument_name: "金徽酒", status: "active" });
    expect(items[0]!.sources[0]).toMatchObject({ board_code: "881273.TI", board_name: "白酒" });
  });

  it("冻结提交确实缺字段时明示缺什么，不拿入池行上的证据锚点冒充理由", async () => {
    const { pool } = listPoolOf({ candidates: [{ code: "603919.SH", board_code: "881273.TI", evidence_refs: ["market_bar:603919.SH:2026-12-07"] }] });
    const { items } = await listPool(pool, {});
    expect(items[0]!.sources[0]!.evidence_detail).toEqual({
      reason: "", key_metrics: [], entry: null, evidence_refs: ["market_bar:603919.SH:2026-12-07"],
      missing: ["reason", "indicators", "entry"],
    });
  });
});

describe("标的级手动移除", () => {
  const identity = { database: "stock", database_oid: "16384", server_addr: null, server_port: 5432, server_version: "16" };
  function poolOf(rows: Array<Record<string, unknown>>) {
    const sqls: string[] = [];
    const updated: unknown[] = [];
    const query = async (sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> => {
      if (sql === "BEGIN" || sql === "COMMIT" || sql === "ROLLBACK") return { rows: [] };
      if (sql.includes("current_database()")) return { rows: [identity] };
      sqls.push(sql);
      if (sql.includes("UPDATE workbench_pool_entry")) {
        const live = rows.filter((row) => row.instrument_code === params[0] && row.status !== "invalidated");
        for (const row of live) row.status = "invalidated";
        const result = live.map((row) => ({ ...row, invalidated_reason: params[1] }));
        updated.push(...result);
        return { rows: result };
      }
      return { rows: [] };
    };
    const client = { query, release: () => undefined };
    return { pool: { query, connect: async () => client } as unknown as pg.Pool, sqls, rows, updated };
  }

  it("把该标的全部未失效来源一并标失效：原因与标记写明手动移除，已失效的来源不动", async () => {
    const { pool, sqls, rows } = poolOf([
      { id: "40", instrument_code: "000568.SZ", status: "active" },
      { id: "77", instrument_code: "000568.SZ", status: "review_required" },
      { id: "80", instrument_code: "000568.SZ", status: "invalidated" },
      { id: "41", instrument_code: "600060.SH", status: "active" },
    ]);
    const result = await removePoolInstrument(pool, { instrument_code: "000568.SZ" });
    expect(result.entries.map((row) => row.id)).toEqual(["40", "77"]);
    expect(result.entries.every((row) => row.invalidated_reason === MANUAL_REMOVED_REASON)).toBe(true);
    // 先按固定顺序锁行再更新，更新只碰未失效来源，不影响同池其他标的
    expect(sqls[0]).toContain("FOR UPDATE");
    expect(sqls[1]).toContain("'manual:removed'");
    expect(sqls[1]).toContain("status <> 'invalidated'");
    expect(rows.map((row) => row.status)).toEqual(["invalidated", "invalidated", "invalidated", "active"]);
  });

  it("该标的不在池里或来源已全部失效：明确报不存在，不改任何一行", async () => {
    const { pool, updated, rows } = poolOf([{ id: "80", instrument_code: "000568.SZ", status: "invalidated" }]);
    await expect(removePoolInstrument(pool, { instrument_code: "000568.SZ" })).rejects.toMatchObject({ httpStatus: 404, code: "POOL_ENTRY_NOT_FOUND" });
    expect(updated).toEqual([]);
    expect(rows[0]).toMatchObject({ id: "80", status: "invalidated" });
  });

  it("自填的移除原因会保留；空白原因回落到默认文案", async () => {
    const { pool } = poolOf([{ id: "40", instrument_code: "000568.SZ", status: "active" }]);
    const result = await removePoolInstrument(pool, { instrument_code: "000568.SZ", reason: "  已不再跟踪这只票  " });
    expect(result.entries[0]!.invalidated_reason).toBe("已不再跟踪这只票");
  });
});

describe("每 Agent 每交易日新增额度", () => {
  it("上限 2 只；已用多少扣多少，不为负", () => {
    expect(AGENT_DAILY_NEW_LIMIT).toBe(2);
    expect(remainingDailyQuota(0)).toBe(2);
    expect(remainingDailyQuota(1)).toBe(1);
    expect(remainingDailyQuota(2)).toBe(0);
    expect(remainingDailyQuota(5)).toBe(0);
  });

  it("同一标的当天重复来源只算一次，不重复吃额度", () => {
    const sameDayCodes = ["600101.SH", "600101.SH", "600201.SH"];
    const distinct = new Set(sameDayCodes).size;
    expect(distinct).toBe(2);
    expect(remainingDailyQuota(distinct)).toBe(0);
  });
});
