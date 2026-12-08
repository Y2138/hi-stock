// G1167：板块成分争用等待的三处终审阻断——中断不豁免失败额度、领取类型显式、
// 以及域锁内的正向派发校验。用状态化假池走 executeJobRun 的真实控制流；
// 假池拒绝 `AND AND` 并校验每条状态转换的条件、参数与 clock_timestamp()。
// 这是控制流测试，不等价于真实 PostgreSQL 行锁/域锁并发验证。
import { describe, expect, it } from "vitest";
import pg from "pg";
import { MarketDatabaseBusyError } from "../datasource/mutation-lock.js";
import {
  claimCatalogLockWaitTask, executeJobRun, failOrRetry, recoverInterruptedJobRuns,
  type RunnerDeps,
} from "./runner.js";
import type { JobRunRow } from "./types.js";

interface RunState {
  status: string;
  attempt_count: number;
  log: string;
  artifacts: unknown[];
  next_retry_at: Date | null;
  started_at: Date | null;
  finished_at: Date | null;
  data_gaps: unknown[];
  result_md: string | null;
  trigger_kind: string;
}

interface Recorded { sql: string; params: unknown[] }

const DEADLINE = "2026-12-07T00:30:00.000Z"; // 目标日北京 08:30

function assertSqlSane(sql: string): void {
  if (/AND\s+AND/iu.test(sql)) throw new Error(`SQL 拼接出现 AND AND：${sql}`);
  if (/\bWHERE\s+AND\b/iu.test(sql)) throw new Error(`SQL 的 WHERE 后直接跟 AND：${sql}`);
}

function requireFragments(sql: string, fragments: string[]): void {
  for (const fragment of fragments) {
    if (!sql.includes(fragment)) throw new Error(`SQL 缺少必要条件「${fragment}」：${sql}`);
  }
}

function stateRow(state: RunState): Record<string, unknown> {
  return {
    id: "1643", job_id: "77", prompt_revision_id: null, session_id: null, account_id: null,
    strategy_change_seq: null, strategy_snapshot_hash: null, target_date: "2026-12-07",
    trigger_kind: state.trigger_kind, scheduled_for: null, status: state.status,
    attempt_count: state.attempt_count, next_retry_at: state.next_retry_at,
    log: state.log, artifacts: state.artifacts, data_gaps: state.data_gaps,
    result_md: state.result_md, started_at: state.started_at, finished_at: state.finished_at,
    created_at: "2026-12-07T00:00:00.000Z",
  };
}

const head = (state: RunState) => (state.artifacts[0] ?? {}) as Record<string, unknown>;
const claimOf = (state: RunState) => Number(head(state).claim_seq ?? 0);
const activeOf = (state: RunState) => head(state).lock_wait_active === true;

/** 领取时原子 +1 并清掉「当前等待」标记（与 bumpClaimSeqSql 语义一致）。 */
function bump(state: RunState): void {
  const next = [...(state.artifacts.length > 0 ? state.artifacts : [{}])];
  const first = { ...(next[0] as Record<string, unknown>) };
  first.claim_seq = claimOf(state) + 1;
  first.lock_wait_active = false;
  next[0] = first;
  state.artifacts = next;
}

interface HarnessOptions {
  clock: () => Date;
  /** 数据库墙钟；默认跟随应用时钟。 */
  dbClock?: () => Date;
  lockAcquired?: () => boolean;
  sync?: (state: RunState) => Promise<unknown>;
  initial?: Partial<RunState>;
}

function makeHarness(options: HarnessOptions) {
  const state: RunState = {
    status: "queued", attempt_count: 0, log: "", artifacts: [], next_retry_at: null,
    started_at: null, finished_at: null, data_gaps: [], result_md: null, trigger_kind: "cron",
    ...options.initial,
  };
  const calls: Recorded[] = [];
  const collected: string[] = [];
  const notified: string[] = [];
  const notifiedAt: number[] = [];
  const committedAt: number[] = [];
  const concluded: string[] = [];
  const dbNow = () => options.dbClock?.() ?? options.clock();

  const due = () => state.next_retry_at === null
    || new Date(state.next_retry_at).getTime() <= dbNow().getTime();
  const deadlineOf = () => {
    const value = head(state).lock_wait_deadline;
    return typeof value === "string" ? new Date(value) : null;
  };

  async function handle(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    calls.push({ sql, params });
    assertSqlSane(sql);
    const p = params;

    if (sql.includes("SELECT d.code, d.job_type")) {
      return { rows: [{ code: "data_board_membership", job_type: "datasource" }] };
    }
    if (sql.includes("SELECT pipeline_protocol FROM job_run")) return { rows: [{ pipeline_protocol: null }] };
    // 领取短事务：先锁行，同时取库内墙钟
    if (sql.includes("FOR UPDATE")) {
      return { rows: [{
        status: state.status, attempt_count: state.attempt_count, log: state.log,
        artifacts: state.artifacts, trigger_kind: state.trigger_kind,
        db_now: dbNow().toISOString(),
      }] };
    }
    // 派发校验：正向确认 status / claim_seq / 是否已过 DB 截止
    if (sql.includes("AS passed")) {
      const deadline = deadlineOf();
      return { rows: [{
        status: state.status, seq: claimOf(state),
        passed: deadline ? deadline.getTime() <= dbNow().getTime() : null,
      }] };
    }
    if (sql.includes("d.code AS job_code")) {
      return { rows: [{ ...stateRow(state), job_code: "data_board_membership", job_type: "datasource" }] };
    }
    if (sql.includes("json_build_object('id', d.id::text")) {
      return { rows: [{ ...stateRow(state), job: {
        id: "77", code: "data_board_membership", name: "板块成分", cron: "30 7 * * 1",
        job_type: "datasource", config: { pipeline: "board_membership_sync" }, prompt_id: null,
        model_id: null, trading_day_only: true, execution_scope: "global", enabled: true,
        created_at: "", updated_at: "",
      } }] };
    }

    // 领取：等锁续领（不递增 attempt_count）与普通领取
    if (sql.includes("SET status = 'running'")) {
      const resume = !sql.includes("attempt_count = attempt_count + 1");
      requireFragments(sql, ["clock_timestamp()", "claim_seq", "lock_wait_active", "attempt_count = $2::int"]);
      if (resume) requireFragments(sql, ["> clock_timestamp()"]);
      if (state.status !== "queued" || !due()) return { rows: [] };
      if (state.attempt_count !== Number(p[1]) || claimOf(state) !== Number(p[2])) return { rows: [] };
      if (resume) {
        if (!activeOf(state)) return { rows: [] };
        const deadline = deadlineOf();
        if (!deadline || !(deadline.getTime() > dbNow().getTime())) return { rows: [] };
      } else {
        if (activeOf(state)) return { rows: [] };
        if (state.attempt_count >= 2) return { rows: [] };
        state.attempt_count += 1;
        state.started_at = state.started_at ?? dbNow();
      }
      state.status = "running";
      state.next_retry_at = null;
      state.finished_at = null;
      bump(state);
      return { rows: [stateRow(state)] };
    }

    // 终态
    if (sql.includes("jsonb_agg(elem ORDER BY seq)")) {
      if (state.status !== "running" || claimOf(state) !== Number(p[7])) return { rows: [] };
      state.status = String(p[1]);
      state.log = String(p[2]);
      state.artifacts = JSON.parse(String(p[3]));
      state.data_gaps = JSON.parse(String(p[4]));
      state.result_md = p[5] === null ? null : String(p[5]);
      state.finished_at = new Date(String(p[6]));
      state.next_retry_at = null;
      return { rows: [stateRow(state)] };
    }

    // 等待超期收敛：DB 墙钟判截止，写回清 active
    if (sql.includes("SET status = 'failed', log = $2")) {
      requireFragments(sql, [
        "clock_timestamp()", "attempt_count = $3::int", "claim_seq",
        "'{0,lock_wait_active}', 'false'", "<= clock_timestamp()",
      ]);
      const expect = String(p[4]);
      if (state.status !== expect) return { rows: [] };
      if (state.attempt_count !== Number(p[2]) || claimOf(state) !== Number(p[3])) return { rows: [] };
      if (expect === "queued" && !activeOf(state)) return { rows: [] };
      const deadline = deadlineOf();
      if (!deadline || !(deadline.getTime() <= dbNow().getTime())) return { rows: [] };
      state.status = "failed";
      state.log = String(p[1]);
      state.finished_at = dbNow();
      state.next_retry_at = null;
      state.artifacts = [{ ...head(state), lock_wait_active: false }];
      return { rows: [stateRow(state)] };
    }

    // 普通真实失败
    if (sql.includes("attempt_count = CASE WHEN $7")) {
      if (state.status !== "running" || claimOf(state) !== Number(p[7])) return { rows: [] };
      state.status = String(p[1]);
      state.log = String(p[2]);
      state.next_retry_at = p[3] === null ? null : new Date(String(p[3]));
      state.artifacts = JSON.parse(String(p[5]));
      if (p[6]) state.attempt_count = 0;
      state.finished_at = state.status === "failed" ? new Date(String(p[4])) : null;
      return { rows: [stateRow(state)] };
    }

    // 中断恢复收敛：按身份 CAS，沿用原有失败收敛
    if (sql.includes("= $6::int")) {
      if (state.status !== "running" || claimOf(state) !== Number(p[5])) return { rows: [] };
      state.status = String(p[1]);
      state.log = String(p[2]);
      state.next_retry_at = p[3] === null ? null : new Date(String(p[3]));
      state.finished_at = state.status === "failed" ? new Date(String(p[4])) : null;
      return { rows: [stateRow(state)] };
    }

    // 争锁等待
    if (sql.includes("finished_at = CASE WHEN $2 = 'failed'")) {
      if (state.status !== "running" || state.attempt_count !== Number(p[6]) || claimOf(state) !== Number(p[7])) {
        return { rows: [] };
      }
      state.status = String(p[1]);
      state.log = String(p[2]);
      state.next_retry_at = p[3] === null ? null : new Date(String(p[3]));
      state.artifacts = JSON.parse(String(p[5]));
      state.finished_at = state.status === "failed" ? new Date(String(p[4])) : null;
      return { rows: [stateRow(state)] };
    }

    return { rows: [] };
  }

  let dispatch: (sql: string, params?: unknown[]) => Promise<{ rows: unknown[] }> = handle;

  const client = {
    query: async (sql: string, params: unknown[] = []) => {
      if (sql === "COMMIT") committedAt.push(calls.length);
      if (sql === "BEGIN" || sql === "COMMIT" || sql === "ROLLBACK") return { rows: [] };
      if (sql.includes("pg_try_advisory_xact_lock")) {
        return { rows: [{ acquired: options.lockAcquired ? options.lockAcquired() : true }] };
      }
      return dispatch(sql, params);
    },
    release: () => undefined,
  };

  const deps: RunnerDeps = {
    pool: {
      query: (sql: string, params?: unknown[]) => dispatch(sql, params),
      connect: async () => client,
    } as unknown as pg.Pool,
    databaseUrl: "postgres://stub/none",
    now: options.clock,
    boardMembershipSync: async (effectiveDate: string) => {
      collected.push(effectiveDate);
      if (!options.sync) return { completed: [{ memberCount: 3, opened: 0, closed: 0 }], gaps: [] };
      const summary = await options.sync(state);
      return summary as { completed: Array<{ memberCount: number; opened: number; closed: number }>; gaps: string[] };
    },
    notifyAlert: async ({ run_id }: { run_id: string }) => {
      notified.push(run_id);
      notifiedAt.push(calls.length);
    },
    notifyConclusion: async ({ run_id }: { run_id: string }) => { concluded.push(run_id); },
  };

  /** 在某条 SQL 执行前/后注入并发变化：只作用于假池，不代表真实 PostgreSQL 并发。 */
  function wrap(
    matcher: (sql: string) => boolean,
    effect: () => void,
    when: "before" | "after" = "before",
  ): void {
    const previous = dispatch;
    dispatch = async (sql: string, params?: unknown[]) => {
      if (when === "before" && matcher(sql)) effect();
      const result = await previous(sql, params);
      if (when === "after" && matcher(sql)) effect();
      return result;
    };
  }

  return { deps, state, calls, collected, notified, notifiedAt, committedAt, concluded, wrap };
}

const busyError = () => new MarketDatabaseBusyError("catalog");

describe("等待与真实失败的完整链路", () => {
  it("等待→真实失败→普通再领→第二次真实失败才停，attempt_count 单调且不超上限", async () => {
    let clock = new Date("2026-12-07T07:31:00+08:00");
    let mode: "busy" | "vendor" = "busy";
    const h = makeHarness({
      clock: () => clock,
      lockAcquired: () => mode !== "busy",
      sync: async () => { throw new Error("upstream 502"); },
    });

    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("queued");
    expect(h.state.attempt_count).toBe(1);
    expect(head(h.state).lock_wait_active).toBe(true);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(1);
    expect(h.notified).toHaveLength(0); // 争锁排队不告警

    clock = new Date("2026-12-07T07:36:00+08:00");
    await executeJobRun(h.deps, "1643");
    expect(h.state.attempt_count).toBe(1);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(2);
    expect(claimOf(h.state)).toBe(2);

    mode = "vendor";
    clock = new Date("2026-12-07T07:41:00+08:00");
    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("queued");
    expect(h.state.attempt_count).toBe(1);
    expect(head(h.state).lock_wait_active).toBe(false);
    expect(Number(head(h.state).failure_attempts)).toBe(1);
    expect(h.state.log).toContain("第 1 次执行失败：upstream 502");

    clock = new Date("2026-12-07T07:46:00+08:00");
    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("failed");
    expect(h.state.attempt_count).toBe(2);
    expect(Number(head(h.state).failure_attempts)).toBe(2);
    expect(h.state.log).toContain("第 2 次执行失败：upstream 502");
    expect(h.state.log).toContain("已达到重试上限");
    expect(claimOf(h.state)).toBe(4);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(2);
    expect(head(h.state).lock_wait_active).toBe(false);
  });

  it("成功终态保留执行身份与等待/失败审计", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 2, failure_attempts: 1, lock_wait_attempts: 1,
          lock_wait_active: false, lock_wait_deadline: DEADLINE,
          lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(result?.status).toBe("success");
    expect(Number(head(h.state).claim_seq)).toBe(3);
    expect(Number(head(h.state).failure_attempts)).toBe(1);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(1);
    expect(head(h.state).lock_wait_active).toBe(false);
  });

  it("首次真实失败→第二次尝试遇争锁→最终第二次真实失败才停", async () => {
    let clock = new Date("2026-12-07T07:20:00+08:00");
    let mode: "busy" | "vendor" = "vendor";
    const h = makeHarness({
      clock: () => clock,
      lockAcquired: () => mode !== "busy",
      sync: async () => { throw new Error("upstream 502"); },
    });

    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("queued");
    expect(h.state.attempt_count).toBe(1);

    mode = "busy";
    clock = new Date("2026-12-07T07:25:00+08:00");
    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("queued");
    expect(h.state.attempt_count).toBe(2);
    expect(head(h.state).lock_wait_active).toBe(true);

    mode = "vendor";
    clock = new Date("2026-12-07T07:30:00+08:00");
    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("failed");
    expect(h.state.attempt_count).toBe(2);
    expect(Number(head(h.state).failure_attempts)).toBe(2);
    expect(h.collected).toHaveLength(2); // 争锁那次没进采集桩
  });
});

describe("08:30 截止只在真正到点时生效", () => {
  it("08:26 争锁只排到 08:30，不提前判超期、不发终态告警", async () => {
    const clock = new Date("2026-12-07T08:26:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      lockAcquired: () => false,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 2, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    await executeJobRun(h.deps, "1643");
    expect(h.state.status).toBe("queued");
    expect(h.state.next_retry_at?.toISOString()).toBe(DEADLINE); // min(08:26+5m, 08:30)
    expect(h.notified).toHaveLength(0);
    expect(h.collected).toHaveLength(0); // 域锁没拿到，回调没跑，零采集
  });

  it("08:30 同号超期、零采集", async () => {
    const clock = new Date("2026-12-07T08:30:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 3, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(result?.status).toBe("failed");
    expect(h.collected).toHaveLength(0);
    expect(h.state.log).toContain("等待写域超期");
    expect(h.state.attempt_count).toBe(1);
    expect(head(h.state).lock_wait_active).toBe(false);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(3);
    expect(h.notified).toHaveLength(1);
  });

  it("窗口内续领用显式 lock_wait_resume：不改 attempt_count、换身份并清 active", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      sync: async () => { throw new MarketDatabaseBusyError("catalog"); },
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 3, lock_wait_attempts: 2, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    await executeJobRun(h.deps, "1643");
    expect(h.state.attempt_count).toBe(1);
    expect(claimOf(h.state)).toBe(4);
    expect(Number(head(h.state).lock_wait_attempts)).toBe(3);
    const claimSql = h.calls.find((c) => c.sql.includes("SET status = 'running'")
      && !c.sql.includes("attempt_count = attempt_count + 1"))!.sql;
    expect(claimSql).toContain("lock_wait_active");
    // 只有等锁续领才做域锁内的正向派发校验
    expect(h.calls.some((c) => c.sql.includes("AS passed"))).toBe(true);
  });

  it("历史等待标记 + 普通再领不被当成等锁续领", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 2, failure_attempts: 1, lock_wait_attempts: 2,
          lock_wait_active: false, lock_wait_deadline: DEADLINE,
          lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(result?.status).toBe("success");
    expect(h.state.attempt_count).toBe(2); // 普通领取照常递增
    expect(h.collected).toHaveLength(1);
    expect(h.calls.some((c) => c.sql.includes("AS passed"))).toBe(false); // 不进入派发校验
  });

  it("手工运行不进入等锁特殊路径", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: { status: "queued", attempt_count: 0, trigger_kind: "manual" },
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(result?.status).toBe("success");
    expect(h.state.attempt_count).toBe(1);
    const claimSql = h.calls.find((c) => c.sql.includes("SET status = 'running'"))!.sql;
    expect(claimSql).toContain("attempt_count = attempt_count + 1");
    expect(h.calls.some((c) => c.sql.includes("AS passed"))).toBe(false);
  });
});

describe("域锁内的正向派发校验", () => {
  it("拿到域锁后已跨过 08:30：零采集，超期只落本代行", async () => {
    const before = new Date("2026-12-07T08:29:50+08:00");
    const after = new Date("2026-12-07T08:31:00+08:00");
    let crossed = false;
    const h = makeHarness({
      clock: () => before,
      dbClock: () => (crossed ? after : before),
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    // 域锁已拿到、第一次派发校验时，库内墙钟进入 08:31
    h.wrap((sql) => sql.includes("AS passed"), () => { crossed = true; });

    const result = await executeJobRun(h.deps, "1643");
    expect(h.collected).toHaveLength(0);
    expect(result).toBeNull();
    expect(h.state.status).toBe("failed");
    expect(h.state.log).toContain("等待写域超期");
    expect(h.notified).toHaveLength(1);
    // 告警只能在域锁事务提交之后发
    expect(h.notifiedAt[0]).toBeGreaterThanOrEqual(h.committedAt[h.committedAt.length - 1]!);
  });

  it("拿到域锁后已换代：零采集、零写入、不发通知", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    h.wrap((sql) => sql.includes("AS passed"), () => {
      // 另一个执行者取得执行权
      h.state.artifacts = [{ ...head(h.state), claim_seq: 99 }];
    });

    const result = await executeJobRun(h.deps, "1643");
    expect(h.collected).toHaveLength(0);
    expect(result).toBeNull();
    expect(h.state.status).toBe("running"); // 换代后的行不被本代改写
    expect(claimOf(h.state)).toBe(99);
    expect(h.concluded).toHaveLength(0);
    expect(h.notified).toHaveLength(0);
  });
});


describe("派发许可必须明确", () => {
  it("派发校验读不到截止（NULL）时拒绝采集、不写终态", async () => {
    const clock = new Date("2026-12-07T07:36:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    // 派发校验读到之前截止字段丢失：passed 为 SQL NULL，不能当作“未到点”
    h.wrap((sql) => sql.includes("AS passed"), () => {
      h.state.artifacts = [{ ...head(h.state), lock_wait_deadline: undefined }];
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(h.collected).toHaveLength(0);
    expect(result).toBeNull();
    expect(h.notified).toHaveLength(0);
    expect(h.concluded).toHaveLength(0);
    expect(h.state.status).toBe("running"); // 未获许可不走普通 finishRun，不写终态
    expect(h.state.log).not.toContain("次尝试：");
  });

  it("超期更新前被换代：零采集、零就绪、零告警", async () => {
    const before = new Date("2026-12-07T08:29:59+08:00");
    const after = new Date("2026-12-07T08:31:00+08:00");
    let past = false;
    const h = makeHarness({
      clock: () => before,
      dbClock: () => (past ? after : before),
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    // 校验读到已超期，随后真正写超期之前被另一个执行者换代
    h.wrap((sql) => sql.includes("AS passed"), () => { past = true; });
    h.wrap((sql) => sql.includes("SET status = 'failed', log = $2"), () => {
      h.state.artifacts = [{ ...head(h.state), claim_seq: 99 }];
    });
    const result = await executeJobRun(h.deps, "1643");
    expect(h.collected).toHaveLength(0);
    expect(h.concluded).toHaveLength(0);
    expect(h.notified).toHaveLength(0); // 超期没写成，就不能发告警
    expect(result).toBeNull();
    expect(h.state.status).toBe("running");
    expect(claimOf(h.state)).toBe(99);
  });
});

describe("SELECT 到 UPDATE 跨 08:30 同轮收敛", () => {
  it("行锁住的 SELECT 在 08:29:59、续领 UPDATE 已到 08:30：同轮超期、零采集", async () => {
    const before = new Date("2026-12-07T08:29:59+08:00");
    const after = new Date("2026-12-07T08:30:01+08:00");
    let locked = false;
    const h = makeHarness({
      clock: () => before,
      dbClock: () => (locked ? after : before),
      initial: {
        status: "queued", attempt_count: 1,
        artifacts: [{ claim_seq: 1, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    // 行锁 SELECT 返回后墙钟跨过 08:30；续领 UPDATE 自带 clock_timestamp() 条件，应零行
    h.wrap((sql) => sql.includes("FOR UPDATE"), () => { locked = true; }, "after");

    const result = await executeJobRun(h.deps, "1643");
    expect(h.collected).toHaveLength(0);
    expect(result?.status).toBe("failed");
    expect(h.state.log).toContain("等待写域超期");
    expect(h.state.attempt_count).toBe(1);
    expect(h.notified).toHaveLength(1);
  });
});

describe("中断恢复沿用原有失败收敛", () => {
  it("首次中断→第二次领取→再次中断即终态，不产生第三次", async () => {
    let clock = new Date("2026-12-07T07:40:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "running", attempt_count: 1, started_at: clock,
        artifacts: [{ claim_seq: 3, lock_wait_attempts: 1,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });

    // 第一次中断：按一次失败收敛到 queued
    expect(await recoverInterruptedJobRuns(h.deps, clock)).toBe(1);
    expect(h.state.status).toBe("queued");
    expect(h.state.log).toContain("第 1 次尝试失败");
    expect(head(h.state).resume_claim).toBeUndefined();

    // 第二次领取：普通领取，attempt 2；进程在取得执行权后中断（还没写终态）
    clock = new Date("2026-12-07T07:45:00+08:00");
    const claimed = await claimCatalogLockWaitTask(h.deps.pool, "1643");
    expect(claimed.kind).toBe("normal");
    expect(h.state.attempt_count).toBe(2);
    expect(h.state.status).toBe("running");

    // 再次中断：到上限直接终态，不会有第三次
    clock = new Date("2026-12-07T07:50:00+08:00");
    expect(await recoverInterruptedJobRuns(h.deps, clock)).toBe(1);
    expect(h.state.status).toBe("failed");
    expect(h.state.log).toContain("已达到重试上限");

    clock = new Date("2026-12-07T07:55:00+08:00");
    const collectedBefore = h.collected.length;
    expect(await executeJobRun(h.deps, "1643")).toBeNull();
    expect(h.collected).toHaveLength(collectedBefore);
    expect(h.state.attempt_count).toBe(2);
  });

  it("身份已被换掉的运行不会被恢复逻辑改写", async () => {
    const clock = new Date("2026-12-07T07:40:00+08:00");
    const h = makeHarness({
      clock: () => clock,
      initial: {
        status: "running", attempt_count: 1,
        artifacts: [{ claim_seq: 3, lock_wait_attempts: 1,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    h.wrap((sql) => sql.includes("d.code AS job_code"), () => {
      h.state.artifacts = [{ ...head(h.state), claim_seq: 4 }];
    }, "after");
    expect(await recoverInterruptedJobRuns(h.deps, clock)).toBe(0);
    expect(h.state.status).toBe("running");
  });
});

describe("旧代回写不生效", () => {
  it("争锁、普通失败、终态三种回写都按执行身份校验", async () => {
    const now = new Date("2026-12-07T07:36:00+08:00");
    const staleRun = (artifacts: unknown[]) => ({
      id: "1643", target_date: "2026-12-07", trigger_kind: "cron", attempt_count: 1,
      log: "", artifacts, status: "running",
    }) as unknown as JobRunRow;

    const h1 = makeHarness({
      clock: () => now,
      initial: {
        status: "running", attempt_count: 1,
        artifacts: [{ claim_seq: 2, lock_wait_attempts: 1, lock_wait_active: true,
          lock_wait_deadline: DEADLINE, lock_wait_first_at: "2026-12-07T07:31:00.000Z" }],
      },
    });
    const waitOutcome = await failOrRetry(h1.deps, staleRun([{ claim_seq: 1 }]), busyError(), now, "data_board_membership");
    expect(waitOutcome.applied).toBe(false);
    expect(h1.state.status).toBe("running");
    expect(claimOf(h1.state)).toBe(2);

    const h2 = makeHarness({
      clock: () => now,
      initial: { status: "running", attempt_count: 1, artifacts: [{ claim_seq: 2 }] },
    });
    const failOutcome = await failOrRetry(h2.deps, staleRun([{ claim_seq: 1 }]), new Error("upstream 502"), now, "data_board_membership");
    expect(failOutcome.applied).toBe(false);
    expect(h2.state.status).toBe("running");

    const h3 = makeHarness({
      clock: () => now,
      sync: async (state) => {
        state.artifacts = [{ ...(state.artifacts[0] as Record<string, unknown>), claim_seq: 99 }];
        return { completed: [{ memberCount: 3, opened: 0, closed: 0 }], gaps: [] };
      },
    });
    const result = await executeJobRun(h3.deps, "1643");
    expect(result).toBeNull();
    expect(h3.state.status).toBe("running");
    expect(h3.concluded).toHaveLength(0);
    expect(h3.notified).toHaveLength(0);
  });
});

describe("假池的 SQL 反例防线", () => {
  it("拒绝 AND AND 与 WHERE 后直接跟 AND，正常 SQL 放行", () => {
    expect(() => assertSqlSane("UPDATE job_run SET a = 1 WHERE id = $1 AND AND b = 2")).toThrow(/AND AND/u);
    expect(() => assertSqlSane("UPDATE job_run SET a = 1 WHERE AND b = 2")).toThrow(/WHERE/u);
    expect(() => assertSqlSane("UPDATE job_run SET a = 1 WHERE id = $1 AND b = 2")).not.toThrow();
  });
});
