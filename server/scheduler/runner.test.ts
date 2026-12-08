// 07/08 每日复核的领取语义：未就绪/失败不能落 success，窗口内自动再领取，窗口外收敛真实终态。
// 用桩池记录 SQL，不连真实数据库。

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import pg from "pg";
import {
  claimManualAnalysisRun, executeJobRun, MANUAL_RUN_JOB_CODES, planWaitingRetry,
  recoverInterruptedJobRuns, waitingCutoff, type RunnerDeps,
} from "./runner.js";
import type { JobRunRow } from "./types.js";
import { WORKBENCH_TASK_TYPES } from "../modules/workbench/registry.js";

interface RecordedQuery { sql: string; params: unknown[] }

interface FakeRun extends Partial<JobRunRow> {
  id: string; job_code: string; target_date: string; attempt_count: number; log: string;
}

function makeRun(overrides: Partial<FakeRun> = {}): FakeRun {
  return {
    id: "501", job_code: "workbench_pool_review", target_date: "2026-11-25",
    attempt_count: 1, log: "", status: "queued", ...overrides,
  } as FakeRun;
}

/** 桩池：按 SQL 片段决定返回；记录所有写库语句。 */
function makePool(run: FakeRun, options: { jobType?: string } = {}) {
  const recorded: RecordedQuery[] = [];
  const row = {
    id: run.id, job_id: "77", prompt_revision_id: null, session_id: null, account_id: null,
    strategy_change_seq: null, strategy_snapshot_hash: null, target_date: run.target_date,
    trigger_kind: "cron", scheduled_for: null, status: "running",
    attempt_count: run.attempt_count, next_retry_at: null, log: run.log,
    artifacts: run.artifacts ?? [], data_gaps: run.data_gaps ?? [], result_md: null,
    started_at: null, finished_at: null,
    created_at: "2026-11-25T00:00:00Z",
  };
  const pool = {
    // release 让 inServiceTransaction 把它当 PoolClient 直接复用，不再借连接。
    release: () => undefined,
    query: async (sql: string, params?: unknown[]) => {
      recorded.push({ sql, params: params ?? [] });
      if (sql.includes("current_database()")) {
        return {
          rows: [{
            database: "stock", database_oid: "16384",
            server_addr: "172.22.0.2", server_port: 5432, server_version: "16.15",
          }],
        };
      }
      if (sql.includes("SELECT d.code, d.job_type")) {
        return { rows: [{ code: run.job_code, job_type: options.jobType ?? "analysis" }] };
      }
      if (sql.includes("SET status = 'running', attempt_count") && /UPDATE job_run/u.test(sql)) {
        return { rows: [row] };
      }
      if (sql.includes("d.code AS job_code")) {
        return { rows: [{ ...row, job_code: run.job_code }] };
      }
      if (sql.includes("json_build_object('id', d.id::text, 'code', d.code")) {
        return {
          rows: [{
            ...row,
            job: {
              id: "77", code: run.job_code, name: run.job_code, cron: "0 18 * * *",
              job_type: options.jobType ?? "analysis", config: {}, prompt_id: null, model_id: null,
              trading_day_only: false, execution_scope: "global", enabled: true,
              created_at: "", updated_at: "",
            },
          }],
        };
      }
      if (sql.includes("INSERT INTO job_definition")) return { rows: [] };
      if (sql.includes("FROM job_definition WHERE code")) {
        const code = String(params?.[0]);
        return { rows: [{ id: "77", job_type: WORKBENCH_TASK_TYPES[code] ?? "analysis" }] };
      }
      if (sql.includes("artifacts->0->>'schema' = $3")) return { rows: [] };
      if (/UPDATE job_run/u.test(sql)) return { rows: [{ ...row, status: String(params?.[1] ?? "") }] };
      return { rows: [] };
    },
  } as unknown as pg.Pool;
  const writes = () => recorded.filter((item) => /UPDATE job_run/u.test(item.sql));
  return { pool, recorded, writes };
}

function deps(pool: pg.Pool, extra: Partial<RunnerDeps> = {}): RunnerDeps {
  return { pool, databaseUrl: "postgres://stub/none", ...extra };
}

beforeEach(() => {
  vi.stubEnv("WORKBENCH_MODE", "takeover");
  vi.stubEnv("WORKBENCH_WRITE_ENABLED", "1");
  vi.stubEnv("WORKBENCH_TAKEOVER_DB", "stock");
  vi.stubEnv("WORKBENCH_TAKEOVER_DB_OID", "16384");
  vi.stubEnv("WORKBENCH_TAKEOVER_CONFIRM", "1");
  vi.stubEnv("WORKBENCH_WRITE_CAPABILITIES", "plan,collect");
  vi.stubEnv("WORKBENCH_JOB_CODES", "workbench_pool_review,workbench_watch_daily,workbench_collect_daily");
});
afterEach(() => { vi.unstubAllEnvs(); });

describe("截止窗按目标日计算", () => {
  it("目标日次日 00:00（+08）加宽限 6 小时", () => {
    expect(waitingCutoff("2026-11-25").toISOString()).toBe("2026-11-25T22:00:00.000Z");
    expect(waitingCutoff("2026-11-25", 0).toISOString()).toBe("2026-11-25T16:00:00.000Z");
  });

  it("等待次数记在产物里，不受 attempt_count 的 0..2 限制", () => {
    const run = makeRun({ attempt_count: 1 }) as unknown as JobRunRow;
    const now = new Date("2026-11-25T10:00:00Z");
    const withWaits = (n: number): JobRunRow => ({ ...run, artifacts: [{ waiting_attempts: n }] }) as unknown as JobRunRow;
    expect(planWaitingRetry(deps({} as pg.Pool), withWaits(7), "workbench_pool_review", now)).not.toBeNull();
    expect(planWaitingRetry(deps({} as pg.Pool), withWaits(8), "workbench_pool_review", now)).toBeNull();
  });

  it("到窗与跨日边界：窗内可领取，窗满或已过窗一律停止", () => {
    const run = makeRun({ attempt_count: 1 }) as unknown as JobRunRow;
    // 窗 = 目标日次日 06:00（+08）= 2026-11-25T22:00:00Z
    // 21:40Z 时下一次 21:55Z 仍在窗内
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review",
      new Date("2026-11-25T21:40:00Z"))).not.toBeNull();
    // 21:59Z 时下一次已越过 22:00Z，直接收敛，不再排一次落空的领取
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review",
      new Date("2026-11-25T21:59:00Z"))).toBeNull();
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review",
      new Date("2026-11-25T22:00:00Z"))).toBeNull();
    // 跨日后同一条运行也不能再用“重启当天”复活
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review",
      new Date("2026-11-26T02:00:00Z"))).toBeNull();
  });

  it("只有两类每日复核任务可再领取；其它任务返回 null", () => {
    const run = makeRun({ attempt_count: 1 }) as unknown as JobRunRow;
    const now = new Date("2026-11-25T10:00:00Z");
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review", now)).not.toBeNull();
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_watch_daily", now)).not.toBeNull();
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_collect_daily", now)).toBeNull();
    // 跨日：目标日已过宽限窗就不再领取，也不用服务器当天重算
    expect(planWaitingRetry(deps({} as pg.Pool), run, "workbench_pool_review", new Date("2026-11-25T23:00:00Z")))
      .toBeNull();
  });
});

describe("关注池复核：未就绪不再落 success", () => {
  it("有来源待复核时重新入队，缺口写进运行记录", async () => {
    const run = makeRun();
    const { pool, writes } = makePool(run);
    const now = new Date("2026-11-25T10:00:00Z");
    await executeJobRun(deps(pool, {
      now: () => now,
      waitingRetryDelayMs: 15 * 60_000,
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, pending: 1 } }) },
    }), run.id);

    const update = writes().at(-1)!;
    expect(update.sql).toContain("status = 'queued'");
    // attempt_count 的 CHECK 是 0..2：等待再领取必须清零，否则第 3 次领取会撞约束卡死
    expect(update.sql).toContain("attempt_count = 0");
    expect(String(update.params[1])).toContain("等待数据");
    const envelope = JSON.parse(String(update.params[2])) as Array<{ waiting_attempts?: number }>;
    expect(envelope[0]?.waiting_attempts).toBe(1);
    expect((update.params[4] as Date).toISOString()).toBe("2026-11-25T10:15:00.000Z");
    expect(JSON.parse(String(update.params[3]))).toEqual(expect.arrayContaining([
      expect.stringContaining("待复核"),
    ]));
  });

  it("来源失败标 partial 并再入队；补跑成功后落 success", async () => {
    const run = makeRun();
    const now = new Date("2026-11-25T10:00:00Z");
    const failing = makePool(run);
    await executeJobRun(deps(failing.pool, {
      now: () => now,
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, failed: 1 } }) },
    }), run.id);
    const requeued = failing.writes().at(-1)!;
    expect(requeued.sql).toContain("status = 'queued'");
    expect(String(requeued.params[1])).toContain("部分完成");
    expect(JSON.parse(String(requeued.params[3])))
      .toEqual(expect.arrayContaining([expect.stringContaining("1 条来源复核失败")]));

    const retried = makePool(run);
    const done = await executeJobRun(deps(retried.pool, {
      now: () => new Date("2026-11-25T10:15:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 2 } }) },
    }), run.id);
    const finalWrite = retried.writes().at(-1)!;
    expect(finalWrite.sql).toContain("next_retry_at = NULL");
    expect(finalWrite.params[1]).toBe("success");
    expect(done?.status).toBe("success");
  });

  it("窗口已过的排队运行领取后不执行，直接收敛 missed", async () => {
    const run = makeRun({ attempt_count: 0 });
    const { pool, writes } = makePool(run);
    let executed = 0;
    const result = await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T23:00:00Z"),
      workbenchTask: { poolReview: async () => { executed += 1; return { summary: { total: 2, success: 1, pending: 1 } }; } },
    }), run.id);

    expect(executed).toBe(0);
    expect(result?.status).toBe("missed");
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("missed");
    expect(String(update.params[2])).toContain("窗口已过");
  });

  it("没有注入执行器时显式失败，不冒充复核成功", async () => {
    // 失败次数独立于 attempt_count：产物里已记过一次失败，这次是第二次
    const run = makeRun({ attempt_count: 1, artifacts: [{ failure_attempts: 1 }] } as Partial<FakeRun>);
    const { pool, writes } = makePool(run);
    await executeJobRun(deps(pool, { now: () => new Date("2026-11-25T10:00:00Z") }), run.id);

    const update = writes().at(-1)!;
    // 执行器未注入走失败收敛：状态 failed，原因留在日志里，绝不写 success
    expect(update.params[1]).toBe("failed");
    expect(String(update.params[2])).toContain("未注入关注池复核执行器");
    expect(writes().some((item) => item.params[1] === "success")).toBe(false);
  });

  it("等待次数到上限就收敛终态，不会无限再领取", async () => {
    const run = makeRun({ artifacts: [{ waiting_attempts: 8 }] } as Partial<FakeRun>);
    const { pool, writes } = makePool(run);
    await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T10:00:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 1, success: 0, pending: 1 } }) },
    }), run.id);
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("missed");
    expect(JSON.parse(String(update.params[4]))).toEqual(expect.arrayContaining([expect.stringContaining("待复核")]));
  });

  it("等待清零后真正失败仍只有两次机会：第二次失败收敛，不回到队列", async () => {
    const first = makeRun({ attempt_count: 1, artifacts: [{ waiting_attempts: 2 }] } as Partial<FakeRun>);
    const pool1 = makePool(first);
    await executeJobRun(deps(pool1.pool, {
      now: () => new Date("2026-11-25T10:00:00Z"),
      workbenchTask: { poolReview: async () => { throw new Error("执行器报错"); } },
    }), first.id);
    const queued = pool1.writes().at(-1)!;
    // 第一次失败：仍给一次重试，并把失败次数写进产物
    expect(queued.params[1]).toBe("queued");
    expect(JSON.parse(String(queued.params[5]))).toEqual(
      expect.arrayContaining([expect.objectContaining({ failure_attempts: 1 })]),
    );

    const second = makeRun({
      attempt_count: 1, artifacts: [{ waiting_attempts: 2, failure_attempts: 1 }],
    } as Partial<FakeRun>);
    const pool2 = makePool(second);
    await executeJobRun(deps(pool2.pool, {
      now: () => new Date("2026-11-25T10:05:00Z"),
      workbenchTask: { poolReview: async () => { throw new Error("执行器报错"); } },
    }), second.id);
    expect(pool2.writes().at(-1)!.params[1]).toBe("failed");
  });

  it("自选研究：数据未就绪也再领取，不落 success", async () => {
    const run = makeRun({ job_code: "workbench_watch_daily" });
    const { pool, writes } = makePool(run);
    await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T10:00:00Z"),
      workbenchTask: {
        watchDue: async (date) => {
          expect(date).toBe("2026-11-25");
          return {
            ran: [],
            waiting: [{ instrument_code: "600101.SH", gaps: ["缺 2026-11-25 日线"] }],
            skipped: 0,
          };
        },
      },
    }), run.id);

    const update = writes().at(-1)!;
    expect(update.sql).toContain("status = 'queued'");
    expect(JSON.parse(String(update.params[3])))
      .toEqual(expect.arrayContaining([expect.stringContaining("600101.SH")]));
  });
});

describe("重启补跑按目标日窗口", () => {
  it("复核任务中断在窗口内会再领取，不受两次尝试限制，并记一次等待", async () => {
    const run = makeRun({ job_code: "workbench_watch_daily", attempt_count: 5, artifacts: [{ waiting_attempts: 2 }] });
    const { pool, writes } = makePool(run);
    const recovered = await recoverInterruptedJobRuns(
      deps(pool, { now: () => new Date("2026-11-25T20:00:00Z") }),
    );
    expect(recovered).toBe(1);
    const update = writes().at(-1)!;
    expect(update.sql).toContain("status = 'queued'");
    expect((update.params[2] as Date).toISOString()).toBe("2026-11-25T20:15:00.000Z");
    const envelope = JSON.parse(String(update.params[3]))[0] as { waiting_attempts: number };
    expect(envelope.waiting_attempts).toBe(3);
  });

  it("窗口已过的中断运行收敛 missed，不回落两次尝试重新拉起", async () => {
    const run = makeRun({ job_code: "workbench_pool_review", target_date: "2026-11-24", attempt_count: 1 });
    const { pool, writes } = makePool(run);
    await recoverInterruptedJobRuns(deps(pool, { now: () => new Date("2026-11-27T02:00:00Z") }));
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("missed");
    expect(String(update.params[2])).toContain("停止补跑");
  });

  it("重复真实重启消耗同一份等待额度，用完就不再重排", async () => {
    // 额度还剩 1 次：重启会再排队，并消耗掉最后一次
    const fresh = makeRun({
      job_code: "workbench_watch_daily", attempt_count: 1,
      artifacts: [{ waiting_attempts: 7, failure_attempts: 1 }],
    } as Partial<FakeRun>);
    const pool1 = makePool(fresh);
    await recoverInterruptedJobRuns(deps(pool1.pool, { now: () => new Date("2026-11-25T20:00:00Z") }));
    const first = pool1.writes().at(-1)!;
    expect(first.sql).toContain("status = 'queued'");
    const envelope = JSON.parse(String(first.params[3]))[0] as { waiting_attempts: number; failure_attempts: number };
    expect(envelope).toMatchObject({ waiting_attempts: 8, failure_attempts: 1 });

    // 额度用尽后再次重启：不再重排，如实收敛并保留已有缺口
    const spent = makeRun({
      job_code: "workbench_watch_daily", attempt_count: 1,
      artifacts: [{ waiting_attempts: 8, failure_attempts: 1, status: "partial", gaps: ["1 条来源复核失败"] }],
    } as Partial<FakeRun>);
    const pool2 = makePool(spent);
    await recoverInterruptedJobRuns(deps(pool2.pool, { now: () => new Date("2026-11-25T20:30:00Z") }));
    const settled = pool2.writes().at(-1)!;
    expect(settled.params[1]).toBe("partial");
    expect(String(settled.params[2])).toContain("停止补跑");
    const kept = JSON.parse(String(settled.params[4]))[0] as { status: string; gaps: string[] };
    expect(kept).toMatchObject({ status: "partial", gaps: ["1 条来源复核失败"] });
  });

  it("采集类任务仍按原两次上限收敛失败", async () => {
    const run = makeRun({ job_code: "workbench_collect_daily", attempt_count: 5 });
    const { pool, writes } = makePool(run, { jobType: "datasource" });
    await recoverInterruptedJobRuns(deps(pool, { now: () => new Date("2026-11-25T20:00:00Z") }));
    expect(writes().at(-1)!.params[1]).toBe("failed");
  });
});

describe("异常重试与正常再领取共用窗口+额度", () => {
  it("等待额度用尽后异常不再排队，窗口开着也收敛 failed", async () => {
    const run = makeRun({ artifacts: [{ waiting_attempts: 8 }] } as Partial<FakeRun>);
    const { pool, writes } = makePool(run);
    await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T10:00:00Z"), // 窗口仍开着
      workbenchTask: { poolReview: async () => { throw new Error("执行器报错"); } },
    }), run.id);
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("failed");
    expect(update.params[3]).toBeNull();
    expect(String(update.params[2])).toContain("额度上限");
  });

  it("异常重试与再领取用同一延迟（15 分钟），不再另排 5 分钟", async () => {
    const run = makeRun({ artifacts: [{ waiting_attempts: 1 }] } as Partial<FakeRun>);
    const { pool, writes } = makePool(run);
    await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T10:00:00Z"),
      workbenchTask: { poolReview: async () => { throw new Error("执行器报错"); } },
    }), run.id);
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("queued");
    expect((update.params[3] as Date).toISOString()).toBe("2026-11-25T10:15:00.000Z");
  });

  it("已部分成功的过期任务保留 partial 与原缺口，不误报从未跑过", async () => {
    const run = makeRun({
      artifacts: [{ status: "partial", gaps: ["1 条来源复核失败"], waiting_attempts: 3, failure_attempts: 1 }],
    } as Partial<FakeRun>);
    const { pool, writes } = makePool(run);
    const result = await executeJobRun(deps(pool, {
      now: () => new Date("2026-11-25T23:00:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 2 } }) },
    }), run.id);
    expect(result?.status).toBe("partial");
    const update = writes().at(-1)!;
    expect(update.params[1]).toBe("partial");
    expect(String(update.params[2])).toContain("保留上次部分结果");
    expect(JSON.parse(String(update.params[4]))).toEqual(["1 条来源复核失败"]);
  });
});

describe("等待与失败计数分开累加", () => {
  it("mixed pending/failed：pending 不占失败额度，失败累计到 2 次就停止轮询", async () => {
    const base = { attempt_count: 0 } as Partial<FakeRun>;
    // 第 1 次：1 成功 1 待复核 -> 只加等待
    const r1 = makeRun({ ...base, artifacts: [] });
    const p1 = makePool(r1);
    await executeJobRun(deps(p1.pool, {
      now: () => new Date("2026-11-25T10:00:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, pending: 1 } }) },
    }), r1.id);
    const w1 = p1.writes().at(-1)!;
    const e1 = JSON.parse(String(w1.params[2]))[0] as { waiting_attempts: number; failure_attempts: number };
    expect([e1.waiting_attempts, e1.failure_attempts]).toEqual([1, 0]);

    // 第 2 次：出现真实失败 -> 等待 2、失败 1
    const r2 = makeRun({ ...base, artifacts: [e1] });
    const p2 = makePool(r2);
    await executeJobRun(deps(p2.pool, {
      now: () => new Date("2026-11-25T10:15:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 0, failed: 1, pending: 1 } }) },
    }), r2.id);
    const e2 = JSON.parse(String(p2.writes().at(-1)!.params[2]))[0] as { waiting_attempts: number; failure_attempts: number };
    expect([e2.waiting_attempts, e2.failure_attempts]).toEqual([2, 1]);

    // 第 3 次：再失败 -> 失败到 2，停止再领取，落 partial
    const r3 = makeRun({ ...base, artifacts: [e2] });
    const p3 = makePool(r3);
    await executeJobRun(deps(p3.pool, {
      now: () => new Date("2026-11-25T10:30:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, failed: 1 } }) },
    }), r3.id);
    const last = p3.writes().at(-1)!;
    expect(last.sql).toContain("next_retry_at = NULL");
    expect(last.params[1]).toBe("partial");
  });

  it("失败→缺数→再失败：等待不冲掉失败数，也不重跑已成功来源", async () => {
    const e1 = { waiting_attempts: 1, failure_attempts: 1 };
    const r = makeRun({ attempt_count: 0, artifacts: [e1] } as Partial<FakeRun>);
    const p = makePool(r);
    await executeJobRun(deps(p.pool, {
      now: () => new Date("2026-11-25T10:15:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, pending: 1 } }) },
    }), r.id);
    const w = p.writes().at(-1)!;
    const e2 = JSON.parse(String(w.params[2]))[0] as { waiting_attempts: number; failure_attempts: number };
    // 缺数只加等待，失败额度保持在 1
    expect([e2.waiting_attempts, e2.failure_attempts]).toEqual([2, 1]);

    const r2 = makeRun({ attempt_count: 0, artifacts: [e2] } as Partial<FakeRun>);
    const p2 = makePool(r2);
    await executeJobRun(deps(p2.pool, {
      now: () => new Date("2026-11-25T10:30:00Z"),
      workbenchTask: { poolReview: async () => ({ summary: { total: 2, success: 1, failed: 1 } }) },
    }), r2.id);
    // 失败到 2 -> 收敛，不再排下一次
    expect(p2.writes().at(-1)!.params[1]).toBe("partial");
  });

  it("历史目标日的手动补跑不被宽限判死，且不发订阅", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("./runner.ts", import.meta.url), "utf8");
    // 宽限判死仍对定时与当日运行生效，只对"手动 + 历史目标日"放行
    // 判定收在一个helper里：手动 + 历史目标日
    expect(source).toContain('run.trigger_kind === "manual" && run.target_date < shanghaiDate(now)');
    expect(source).toContain("const historicalManual = isHistoricalManual(run, started);");
    expect(source).toContain("&& !historicalManual");
    // 补跑按回放处理：结论与告警都不重发
    expect(source).toContain("[replay]");
    expect(source).toContain("为历史目标日补跑，不发送结论与告警通知");
  });

  it("历史补跑不进当前关注池：板块运行按回放处理", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("../modules/workbench/sector-analysis.ts", import.meta.url), "utf8");
    expect(source).toContain("const replayRun = snapshot.target_date < shanghaiDate(new Date());");
    expect(source).toContain('purpose === "normal" && !replayRun && snapshot.side_effect_policy !== "none"');
    expect(source).toContain("不新增当前关注池");
  });

  it("历史目标日补跑：宽限窗不参与，只按失败额度收敛", async () => {
    const { projectedRetryAt } = await import("./runner.js");
    const now = new Date("2026-11-30T01:50:00Z");
    const deps = {} as never;
    // 当日运行：窗口已过 → 不再领取
    expect(projectedRetryAt(deps, "2026-11-27", "market_postclose_review", now, { waiting: 1, failures: 1 })).toBeNull();
    // 历史补跑：同一日期、同一计数，按失败额度仍可再领取一次
    const retry = projectedRetryAt(deps, "2026-11-27", "market_postclose_review", now, { waiting: 1, failures: 1 }, { historicalManual: true });
    expect(retry).toBeInstanceOf(Date);
    expect(retry!.getTime()).toBeGreaterThan(now.getTime());
    // 失败额度用完就停，不无限重试
    expect(projectedRetryAt(deps, "2026-11-27", "market_postclose_review", now, { waiting: 1, failures: 2 }, { historicalManual: true })).toBeNull();
  });

  it("出错路径与重启恢复都按历史补跑透传", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("./runner.ts", import.meta.url), "utf8");
    // failOrRetry 用同一判定，而不是只看 target_date
    expect(source).toContain("const historicalManual = isHistoricalManual(run, now);");
    expect(source).toContain("counters, { historicalManual })");
    // 重启恢复（planWaitingRetry）也透传
    expect(source).toContain("}, { historicalManual: isHistoricalManual(run, now) });");
    expect(source).toContain("历史目标日补跑按失败额度再领取一次");
  });
});

// 受控手工领取的原子条件：只跑一条获准运行，条件不满足就零执行。

function fakePool(rows: Array<Record<string, unknown>>) {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  return {
    calls,
    query: async (sql: string, params?: unknown[]) => {
      calls.push({ sql, params: params ?? [] });
      return { rows };
    },
  };
}

const claimedRow = {
  id: "1603", job_id: "1", status: "running", attempt_count: 2, trigger_kind: "manual",
};

describe("claimManualAnalysisRun", () => {
  it("把授权条件放进同一条领取语句，参数按预期顺序传入", async () => {
    const pool = fakePool([claimedRow]);
    const now = new Date("2026-12-03T08:35:46.000Z");
    const row = await claimManualAnalysisRun(pool as never, { runId: "1603", expectedAttempt: 1 }, now);

    expect(row?.id).toBe("1603");
    expect(pool.calls).toHaveLength(1);
    const { sql, params } = pool.calls[0]!;
    // 状态、尝试号、协议、手工来源、副作用、非正式、计划行排除、任务码白名单：一条都不能少
    for (const condition of [
      "r.status = 'queued'",
      "r.attempt_count = $2::int",
      "r.pipeline_protocol = ANY($4::text[])",
      "r.trigger_kind = 'manual'",
      "r.side_effect_policy = 'none'",
      "r.formal = false",
      "r.scheduled_for IS NULL",
      "d.code = ANY($5::text[])",
    ]) {
      expect(sql).toContain(condition);
    }
    expect(params[0]).toBe("1603");
    expect(params[1]).toBe(1);
    expect(params[2]).toBe(now.toISOString());
    expect(params[3]).toEqual(["analysis_pipeline.v1", "analysis_pipeline.tool_evidence.v1"]);
    expect(params[4]).toEqual([...MANUAL_RUN_JOB_CODES]);
    // 白名单只放 M/S，不允许把其它任务借这个入口跑
    expect([...MANUAL_RUN_JOB_CODES].sort()).toEqual(["market_postclose_expectation", "workbench_sector_analysis"]);
  });

  it("条件不满足（尝试号不符/已被领走/正式计划行）时不返回任何运行", async () => {
    const pool = fakePool([]);
    const row = await claimManualAnalysisRun(pool as never, { runId: "1604", expectedAttempt: 2 }, new Date());
    expect(row).toBeNull();
  });

  it("不改常规调度的领取：手工领取只更新这一条，不批量推进别的运行", async () => {
    const pool = fakePool([claimedRow]);
    await claimManualAnalysisRun(pool as never, { runId: "1603", expectedAttempt: 1 }, new Date());
    expect(pool.calls[0]!.sql).toContain("WHERE r.id = $1::bigint");
  });
});
