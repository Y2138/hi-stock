// 任务归属隔离：调度只领取任务目录里登记的任务，重启恢复也只收敛这些任务的残留运行。
// 新调度默认可领取的是 task-catalog 里的新 code；旧系统 code 一律不在默认白名单内。
// 用桩池记录 SQL，不连真实数据库，避免对运行库做测试。

import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import pg from "pg";
import { JobScheduler, inDispatchScope, readDispatchScope, drainMarkerPath, drainRequested } from "./service.js";
import { executeJobRun, recoverInterruptedJobRuns, type RunnerDeps } from "./runner.js";
import { isWorkbenchJob, PREMARKET_DEADLINE_JOB_CODES } from "./config.js";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

interface RecordedQuery {
  sql: string;
  params: unknown[];
}

interface RunRow {
  id: string;
  job_id: string;
  job_code: string;
  attempt_count: number;
  log: string;
  status: string;
  job_type?: string;
}

function runRow(id: string, code: string): RunRow {
  return {
    id,
    job_id: `job-${code}`,
    job_code: code,
    attempt_count: 1,
    log: "",
    status: "running",
  };
}

/** 桩池：记录所有 SQL；running/queued 查询返回预置行，UPDATE 立即成功。 */
function makePool(
  options: { running?: RunRow[]; queued?: Array<{ id: string }>; precheck?: Array<{ code: string; job_type: string }> } = {},
) {
  const recorded: RecordedQuery[] = [];
  const pool = {
    query: async (sql: string, params?: unknown[]) => {
      recorded.push({ sql, params: params ?? [] });
      // 恢复查询现在也带 d.job_type（按调度域隔离），所以先判 running 再判归属预检
      if (sql.includes("status = 'running'")) return { rows: options.running ?? [] };
      if (sql.includes("SELECT d.code, d.job_type")) return { rows: options.precheck ?? [] };
      if (sql.includes("status = 'queued'")) return { rows: options.queued ?? [] };
      if (/UPDATE job_run/u.test(sql)) return { rows: [{ id: (params?.[0] as string) ?? "" }] };
      return { rows: [] };
    },
  } as unknown as pg.Pool;
  return { pool, recorded };
}

function runnerDeps(pool: pg.Pool): RunnerDeps {
  return { pool, databaseUrl: "postgres://stub/none" };
}

const drainDir = fs.mkdtempSync(path.join(os.tmpdir(), "hi-stock-scheduler-"));

function setJobs(value: string | undefined): void {
  vi.stubEnv("WORKBENCH_JOB_CODES", value);
}

beforeEach(() => {
  vi.stubEnv("WORKBENCH_DRAIN_DIR", drainDir);
  vi.stubEnv("WORKBENCH_DISPATCH_SCOPE", undefined);
});

afterEach(() => {
  vi.unstubAllEnvs();
  for (const file of fs.readdirSync(drainDir)) fs.unlinkSync(path.join(drainDir, file));
});

afterAll(() => fs.rmdirSync(drainDir));

describe("重启恢复只处理工作台任务", () => {
  it("新旧 running 同时存在时，只收敛新任务，旧任务保持原样", async () => {
    setJobs(undefined);
    const { pool, recorded } = makePool({
      running: [runRow("1", "legacy_daily_report"), runRow("2", "workbench_collect_daily")],
    });

    const recovered = await recoverInterruptedJobRuns(runnerDeps(pool), new Date("2026-11-25T00:00:00Z"));

    expect(recovered).toBe(1);
    const selects = recorded.filter(
      (item) => item.sql.trimStart().startsWith("SELECT") && item.sql.includes("status = 'running'"),
    );
    expect(selects).toHaveLength(1);
    // 恢复扫描必须带任务定义，才能判断归属。
    expect(selects[0].sql).toContain("d.code AS job_code");
    const updates = recorded.filter((item) => /UPDATE job_run/u.test(item.sql));
    expect(updates).toHaveLength(1);
    expect(updates[0].params[0]).toBe("2");
  });

  it("旧系统 running 记录不被收敛", async () => {
    setJobs(undefined);
    const { pool, recorded } = makePool({
      running: [runRow("1", "legacy_daily_report"), runRow("2", "legacy_analysis"), runRow("3", "market_daily_update")],
    });

    const recovered = await recoverInterruptedJobRuns(runnerDeps(pool), new Date("2026-11-25T00:00:00Z"));

    expect(recovered).toBe(0);
    expect(recorded.filter((item) => /UPDATE job_run/u.test(item.sql))).toHaveLength(0);
  });

  it("启动恢复按调度域隔离，数据进程不会收敛分析域的在途运行", async () => {
    vi.stubEnv("WORKBENCH_DISPATCH_SCOPE", "data");
    setJobs(undefined);
    const { pool, recorded } = makePool({
      running: [
        { ...runRow("1", "workbench_collect_daily"), job_type: "datasource" },
        { ...runRow("2", "market_postclose_expectation"), job_type: "analysis" },
      ],
    });

    const recovered = await recoverInterruptedJobRuns(runnerDeps(pool), new Date("2026-11-25T00:00:00Z"));

    expect(recovered).toBe(1);
    const updates = recorded.filter((item) => /UPDATE job_run/u.test(item.sql));
    expect(updates.map((item) => item.params[0])).toEqual(["1"]);
  });
});

describe("调度只领取登记任务", () => {
  it("领取查询只带目录登记的 code，旧系统 code 不在内", async () => {
    setJobs(undefined);
    const { pool, recorded } = makePool({ queued: [{ id: "9" }] });
    const scheduler = new JobScheduler({
      ...runnerDeps(pool),
      tickMs: 3_600_000,
      now: () => new Date("2026-11-25T01:00:00Z"),
    });
    await scheduler.start();
    await scheduler.stop();

    const claimed = recorded.filter((item) => item.sql.includes("status = 'queued'"));
    expect(claimed.length).toBeGreaterThan(0);
    const codes = claimed[0]!.params[1] as string[];
    expect(codes).toContain("workbench_collect_daily");
    expect(codes).not.toContain("market_daily_update");
    expect(codes).not.toContain("legacy_daily_report");
  });

  it("领取查询带目录白名单，绑定参数与实际 SQL 一致", async () => {
    setJobs("market_daily_update");
    const { pool, recorded } = makePool();
    const now = new Date("2026-11-25T01:00:00Z");
    const scheduler = new JobScheduler({
      ...runnerDeps(pool),
      tickMs: 3_600_000,
      now: () => now,
    });
    await scheduler.start();
    await scheduler.stop();

    const claim = recorded.find((item) => item.sql.includes("d.code = ANY($2::text[])"));
    expect(claim).toBeDefined();
    expect(claim!.sql).toContain("($3::text IS NULL");
    const placeholders = new Set(Array.from(claim!.sql.matchAll(/\$(\d+)/g), ([, number]) => Number(number)));
    expect([...placeholders].sort((a, b) => a - b)).toEqual(claim!.params.map((_, index) => index + 1));
    expect(claim!.params).toEqual([
      now, expect.arrayContaining(["market_daily_update", "workbench_collect_daily"]),
      null, expect.any(Number), PREMARKET_DEADLINE_JOB_CODES,
    ]);
  });
});

describe("任务登记判定", () => {
  it("默认只认任务目录里的新 code，旧系统 code 一律不认", () => {
    setJobs(undefined);
    expect(isWorkbenchJob("legacy_daily_report")).toBe(false);
    expect(isWorkbenchJob("market_daily_update")).toBe(false);
    expect(isWorkbenchJob("daily_data_update")).toBe(false);
    expect(isWorkbenchJob("workbench_collect_daily")).toBe(true);
    expect(isWorkbenchJob("data_futures_daily")).toBe(true);
  });

  it("显式登记后才认领", () => {
    setJobs("market_daily_update, market_catalog_sync");
    expect(isWorkbenchJob("market_daily_update")).toBe(true);
    expect(isWorkbenchJob("market_catalog_sync")).toBe(true);
    expect(isWorkbenchJob("legacy_daily_report")).toBe(false);
  });
});

describe("认领前先验证归属与任务类型", () => {
  it("旧任务 code 不被认领，job_run 状态不改", async () => {
    setJobs("market_daily_update");
    const { pool, recorded } = makePool({
      precheck: [{ code: "legacy_daily_report", job_type: "datasource" }],
    });
    const result = await executeJobRun(runnerDeps(pool), "42");
    expect(result).toBeNull();
    expect(recorded.filter((item) => /UPDATE job_run/u.test(item.sql))).toHaveLength(0);
  });

  it("已登记 code 但非 datasource 类型也不认领", async () => {
    setJobs("market_daily_update");
    const { pool, recorded } = makePool({
      precheck: [{ code: "market_daily_update", job_type: "analysis" }],
    });
    const result = await executeJobRun(runnerDeps(pool), "42");
    expect(result).toBeNull();
    expect(recorded.filter((item) => /UPDATE job_run/u.test(item.sql))).toHaveLength(0);
  });
});

// 双调度：每个进程只给自己一侧入队和领取，单进程模式保持两侧都领。

describe("调度域归属", () => {
  it("未声明域时保持原单进程行为：两侧都领", () => {
    expect(readDispatchScope({})).toBeNull();
    expect(inDispatchScope(null, "analysis")).toBe(true);
    expect(inDispatchScope(null, "datasource")).toBe(true);
  });

  it("数据侧只领 datasource/worker，Agent 侧只领 analysis", () => {
    expect(inDispatchScope("data", "datasource")).toBe(true);
    expect(inDispatchScope("data", "worker")).toBe(true);
    expect(inDispatchScope("data", "analysis")).toBe(false);
    expect(inDispatchScope("agent", "analysis")).toBe(true);
    expect(inDispatchScope("agent", "datasource")).toBe(false);
    expect(inDispatchScope("agent", "worker")).toBe(false);
  });

  it("每个域使用独立的心跳键", () => {
    const scopeOf = (value?: string) => {
      vi.stubEnv("WORKBENCH_DISPATCH_SCOPE", value);
      const scheduler = new JobScheduler({ pool: {} as never });
      return scheduler.heartbeatScope();
    };
    expect(scopeOf("data")).toBe("data");
    expect(scopeOf("agent")).toBe("agent");
    // 不声明域时是兼容模式，心跳单独一行，不冒充任一侧
    expect(scopeOf()).toBe("both");
  });

  it("Agent 侧进程不启动指标工作器，也不重复跑通知工作器", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("../index.ts", import.meta.url), "utf8");
    expect(source).toContain('if (scope !== "agent") indicatorWorker.start();');
    // 通知工作器只认显式开关，Agent 侧进程不设 WORKBENCH_NOTIFY_WORKER
    expect(source).toContain('process.env.WORKBENCH_NOTIFY_WORKER === "1"');
  });

  it("Compose 只启动一个本地工作台，接入既有数据库网络", async () => {
    const fs = await import("node:fs/promises");
    const raw = await fs.readFile(new URL("../../docker-compose.yml", import.meta.url), "utf8");
    expect(raw).toContain("127.0.0.1:8899:8899");
    expect(raw).toContain("external: true");
    expect(raw).toContain("WORKBENCH_CONTAINER_DATABASE_URL");
    expect(raw).toContain("WORKBENCH_SCHEDULER:-off");
    expect(raw).not.toMatch(/^  (postgres|scheduler-data|scheduler-agent):/m);
  });

  it("非法域直接报错，不静默退化成两侧都领", () => {
    expect(() => readDispatchScope({ WORKBENCH_DISPATCH_SCOPE: "all" })).toThrow(/非法/);
    expect(readDispatchScope({ WORKBENCH_DISPATCH_SCOPE: " AGENT " })).toBe("agent");
  });
});

// 调度器启动与每轮 tick 必须接上新协议的两条维护路径：
// 失主运行回收（按运行锁判活）与已发布运行的待投递动作消费。
// 桩池只记录 SQL，不连数据库。

function recordingPool() {
  const recorded: string[] = [];
  const pool = {
    query: async (sql: string) => {
      recorded.push(sql.replace(/\s+/g, " ").trim());
      return { rows: [], rowCount: 0 };
    },
    connect: async () => ({ query: async () => ({ rows: [], rowCount: 0 }), release: () => {} }),
  } as never;
  return { pool, recorded };
}

describe("调度器接上新协议维护路径", () => {
  it("启动时扫描失主运行并接续待投递动作", async () => {
    const { pool, recorded } = recordingPool();
    const scheduler = new JobScheduler({ pool, databaseUrl: "", tickMs: 60_000 });
    try {
      await scheduler.start();
    } finally {
      await scheduler.stop();
    }
    expect(recorded.some((sql) => sql.includes("pipeline_protocol = ANY($1::text[])") && sql.includes("status = ANY"))).toBe(true);
    expect(recorded.some((sql) => sql.includes("analysis_action_intent"))).toBe(true);
  });

  it("周期 tick 同样执行这两条扫描，不只是在启动时跑一次", async () => {
    const { pool, recorded } = recordingPool();
    const scheduler = new JobScheduler({ pool, databaseUrl: "", tickMs: 60_000 });
    try {
      await scheduler.start();
      recorded.length = 0;
      scheduler.wake();
      // wake 后 tick 是异步的：等到扫描再次出现
      for (let i = 0; i < 50 && recorded.length === 0; i += 1) await new Promise((r) => setTimeout(r, 5));
      for (let i = 0; i < 50; i += 1) {
        if (recorded.some((sql) => sql.includes("analysis_action_intent"))) break;
        await new Promise((r) => setTimeout(r, 5));
      }
    } finally {
      await scheduler.stop();
    }
    expect(recorded.some((sql) => sql.includes("pipeline_protocol = ANY($1::text[])") && sql.includes("status = ANY"))).toBe(true);
    expect(recorded.some((sql) => sql.includes("analysis_action_intent"))).toBe(true);
  });
});

describe("调度停领标记", () => {
  it("没有标记时正常领取", () => {
    expect(drainRequested("data")).toBe(false);
    expect(drainRequested("agent")).toBe(false);
  });

  it("按域停领：只停本域，另一侧照常", () => {
    fs.writeFileSync(drainMarkerPath("data"), "");
    expect(drainRequested("data")).toBe(true);
    expect(drainRequested("agent")).toBe(false);
  });

  it("全局标记两侧都停", () => {
    fs.writeFileSync(drainMarkerPath(null), "");
    expect(drainRequested("data")).toBe(true);
    expect(drainRequested("agent")).toBe(true);
  });
});
