// 阶段 1 公共骨架的确定性回归：时窗与午休钳制、并发在途只建一个运行、
// 冻结半写回滚、有快照重启不重采、必需数据缺项零模型调用、
// 盘中零副作用、committing 恢复不重新调模型、并发取数只外采一次。
// 全部走隔离假库，不连真实 PostgreSQL，不触发模型。
import { describe, expect, it, vi } from "vitest";
import type pg from "pg";
import {
  ANALYSIS_EVIDENCE_SCHEMA, ANALYSIS_PIPELINE_SCHEMA, enqueueAnalysisRun, executeAnalysisPipeline,
  recoverAnalysisPipelineRuns,
} from "./pipeline.js";
import { freezeSnapshot, readSnapshotForRun } from "./snapshot-service.js";
import { drainPendingActions } from "./actions.js";
import { DataAcquirer } from "./data-acquirer.js";
import { resolveIntradayWindow, resolveTrigger } from "./time-window.js";
import type {
  AcquiredData, AnalysisTaskHandler, CommitOutcome, ProcessedData, PromptAssembly,
  SnapshotPartInput,
} from "./types.js";

interface RunState {
  id: string;
  job_id: string;
  target_date: string;
  status: string;
  snapshot_id: string | null;
  session_phase: string | null;
  side_effect_policy: string;
  pipeline_protocol: string | null;
  formal: boolean;
  force_refresh: boolean;
  scope_key: string;
  analysis_at: string;
  started_at: string | null;
  finished_at: string | null;
  log: string;
  data_gaps: unknown[];
  trigger_kind: string;
  attempt_count: number;
  evidence_replay_only?: boolean;
  evidence_anchor_at?: string | null;
  scheduled_for?: string | null;
}

interface SnapshotState {
  id: string;
  run_id: string;
  domain: string;
  trade_date: string;
  for_date: string;
  session_phase: string;
  as_of: string;
  captured_at: string;
  complete: boolean;
  coverage_json: Record<string, unknown>;
  gaps_json: string[];
  digest_sha256: string;
}

interface PartState {
  id: string;
  snapshot_id: string;
  part_key: string;
  data_source: string;
  source_cache_id: string | null;
  as_of: string;
  row_count: number;
  payload_json: unknown;
  payload_sha256: string;
  algo_version: string;
}

interface CacheState {
  id: string;
  trade_date: string;
  dataset_key: string;
  scope_hash: string;
  as_of: string;
  expires_at: string;
  row_count: number;
  coverage_json: Record<string, unknown>;
  payload_json: unknown;
  payload_sha256: string;
}

interface DbState {
  runs: Map<string, RunState>;
  jobs: Map<string, { id: string; job_type: string }>;
  snapshots: Map<string, SnapshotState>;
  parts: PartState[];
  cache: CacheState[];
  index: Map<string, Record<string, unknown>>;
  result: Record<string, unknown> | null;
  actions: Array<{ id: number; run_id: string; kind: string; dedup_key: string; status: string; attempts: number; claimed_at: string | null }>;
  tradingDays: Set<string>;
  locks: Set<string>;
  ids: number;
}

function emptyState(): DbState {
  return {
    runs: new Map(), jobs: new Map(), snapshots: new Map(), parts: [],
    cache: [], index: new Map(), result: null, actions: [], tradingDays: new Set(["2026-12-02"]),
    locks: new Set(), ids: 0,
  };
}

/**
 * 隔离假池：实现本次骨架真正用到的语句，事务用状态快照做真实回滚。
 * 不模拟 PostgreSQL 的解析器，只保证被调用到的语义。
 */
class FakePool {
  state: DbState = emptyState();
  /** 人为注入：写入这个 part_key 时抛错，验证整笔回滚。 */
  failPartKey: string | null = null;
  /** 人为注入：发布事务写目录时抛错，验证正文与终态一起回滚。 */
  failIndex = false;
  private backup: DbState | null = null;
  private inTx = false;

  async query<T = Record<string, unknown>>(sql: string, params: unknown[] = []): Promise<{ rows: T[]; rowCount: number }> {
    return this.exec(sql, params);
  }

  async connect(): Promise<{ query: (sql: string, params?: unknown[]) => Promise<{ rows: unknown[]; rowCount: number }>; release: () => void }> {
    return { query: async (sql: string, params: unknown[] = []) => this.exec(sql, params), release: () => {} };
  }

  private nextId(): string {
    this.state.ids += 1;
    return String(this.state.ids);
  }

  private exec(sql: string, params: unknown[]): { rows: any[]; rowCount: number } {
    const text = sql.replace(/\s+/g, " ").trim();
    if (text === "BEGIN") {
      this.inTx = true;
      this.backup = structuredClone(this.state);
      return { rows: [], rowCount: 0 };
    }
    if (text === "COMMIT") {
      this.inTx = false;
      this.backup = null;
      return { rows: [], rowCount: 0 };
    }
    if (text === "ROLLBACK") {
      if (this.backup) this.state = this.backup;
      this.inTx = false;
      this.backup = null;
      return { rows: [], rowCount: 0 };
    }
    if (text.startsWith("SELECT id::text, job_type FROM job_definition")) {
      const job = this.state.jobs.get(String(params[0]));
      return { rows: job ? [job] : [], rowCount: job ? 1 : 0 };
    }
    if (text.startsWith("SELECT is_open FROM market_trading_day")) {
      return { rows: [{ is_open: this.state.tradingDays.has(String(params[0])) }], rowCount: 1 };
    }
    if (text.includes("FROM job_run WHERE id = $1::bigint FOR UPDATE")) {
      const run = this.state.runs.get(String(params[0]));
      return {
        rows: run ? [{ snapshot_id: run.snapshot_id, attempt_count: String(run.attempt_count), status: run.status }] : [],
        rowCount: run ? 1 : 0,
      };
    }
    if (text.startsWith("SELECT id::text FROM job_run WHERE job_id = $1::bigint AND scope_key = $2")) {
      const active = [...this.state.runs.values()].filter((run) =>
        run.job_id === String(params[0]) && run.scope_key === String(params[1])
        && !run.scheduled_for
        && ["queued", "acquiring", "running", "committing"].includes(run.status));
      const last = active.sort((a, b) => Number(b.id) - Number(a.id))[0];
      return { rows: last ? [{ id: last.id }] : [], rowCount: last ? 1 : 0 };
    }
    if (text.startsWith("INSERT INTO job_run")) {
      const [jobId, targetDate, triggerKind, analysisAt, sessionPhase, scheduledFor,
        scopeKey, policy, protocol, forceRefresh, formal] = params as unknown[];
      const planned = scheduledFor !== null && scheduledFor !== undefined;
      // 计划重复 tick 由计划唯一键吞掉；在途防抖只挡"触发"，不挡计划行
      const duplicate = [...this.state.runs.values()].some((run) => planned
        ? run.job_id === String(jobId) && run.scheduled_for === String(scheduledFor)
        : run.job_id === String(jobId) && run.scope_key === String(scopeKey)
          && !run.scheduled_for && ["queued", "acquiring", "running", "committing"].includes(run.status));
      if (duplicate) {
        if (planned) return { rows: [], rowCount: 0 };
        const error = new Error("duplicate key value violates unique constraint") as Error & { code: string };
        error.code = "23505";
        throw error;
      }
      const run: RunState = {
        id: this.nextId(), job_id: String(jobId), target_date: String(targetDate),
        status: "queued", snapshot_id: null, session_phase: String(sessionPhase),
        side_effect_policy: String(policy), pipeline_protocol: String(protocol),
        formal: formal === true, force_refresh: forceRefresh === true, scope_key: String(scopeKey),
        analysis_at: String(analysisAt), started_at: null, finished_at: null,
        log: "", data_gaps: [], trigger_kind: String(triggerKind), attempt_count: 0,
        scheduled_for: planned ? String(scheduledFor) : null,
      };
      this.state.runs.set(run.id, run);
      return { rows: [run], rowCount: 1 };
    }
    if (text.startsWith("SELECT") && text.includes("FROM job_run WHERE id = $1::bigint") && !text.includes("evidence_anchor_at")) {
      const run = this.state.runs.get(String(params[0]));
      return { rows: run ? [run] : [], rowCount: run ? 1 : 0 };
    }
    if (text.startsWith("INSERT INTO analysis_snapshot ")) {
      const [runId, domain, tradeDate, forDate, sessionPhase, asOf, complete, coverage, gaps, digest] = params as unknown[];
      const snapshot: SnapshotState = {
        id: this.nextId(), run_id: String(runId), domain: String(domain),
        trade_date: String(tradeDate), for_date: String(forDate),
        session_phase: String(sessionPhase), as_of: String(asOf),
        captured_at: new Date().toISOString(), complete: complete === true,
        coverage_json: JSON.parse(String(coverage)), gaps_json: JSON.parse(String(gaps)),
        digest_sha256: String(digest),
      };
      this.state.snapshots.set(snapshot.id, snapshot);
      return { rows: [snapshot], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO analysis_snapshot_part")) {
      const [snapshotId, partKey, dataSource, cacheId, asOf, rowCount, payload, sha, algo] = params as unknown[];
      if (this.failPartKey !== null && partKey === this.failPartKey) throw new Error("段写入失败");
      const part: PartState = {
        id: this.nextId(), snapshot_id: String(snapshotId), part_key: String(partKey),
        data_source: String(dataSource), source_cache_id: cacheId === null ? null : String(cacheId),
        as_of: String(asOf), row_count: Number(rowCount),
        payload_json: JSON.parse(String(payload)), payload_sha256: String(sha),
        algo_version: String(algo ?? ""),
      };
      this.state.parts.push(part);
      return { rows: [part], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET snapshot_id")) {
      const run = this.state.runs.get(String(params[0]));
      if (run) {
        run.snapshot_id = String(params[1]);
        run.analysis_at = String(params[2]);
      }
      return { rows: [], rowCount: run ? 1 : 0 };
    }
    // 阶段推进：带 attempt 与允许的旧状态，失配就不改（=旧尝试已被接管）
    if (text.startsWith("UPDATE job_run SET status = $2") && text.includes("attempt_count = $4")) {
      const [id, status, startedAt, attempt, from] = params as unknown[];
      const run = this.state.runs.get(String(id));
      if (!run || Number(run.attempt_count) !== Number(attempt)
        || !(from as string[]).includes(run.status)) return { rows: [], rowCount: 0 };
      run.status = String(status);
      run.started_at = run.started_at ?? String(startedAt);
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET status = 'failed'")) {
      const [id, finishedAt, log, attempt, from, gaps] = params as unknown[];
      const run = this.state.runs.get(String(id));
      if (!run || Number(run.attempt_count) !== Number(attempt)
        || !(from as string[]).includes(run.status)) return { rows: [], rowCount: 0 };
      run.status = "failed";
      run.finished_at = String(finishedAt);
      run.log = String(log);
      run.data_gaps = gaps === undefined ? [] : JSON.parse(String(gaps));
      return { rows: [], rowCount: 1 };
    }
    // 终态：只写一次，代次不符就不写
    if (text.startsWith("UPDATE job_run SET status = $2") && text.includes("attempt_count = $6")) {
      const [id, status, finishedAt, log, gaps, attempt, from] = params as unknown[];
      const run = this.state.runs.get(String(id));
      if (!run || Number(run.attempt_count) !== Number(attempt)
        || !(from as string[]).includes(run.status)) return { rows: [], rowCount: 0 };
      run.status = String(status);
      run.finished_at = String(finishedAt);
      if (log) run.log = String(log);
      run.data_gaps = JSON.parse(String(gaps));
      return { rows: [], rowCount: 1 };
    }
    // 恢复：只收没人跑的活动行，一律回可领队列
    if (text.startsWith("UPDATE job_run SET status = 'queued', next_retry_at")) {
      const [id, protocols, from, attempt] = params as unknown[];
      const run = this.state.runs.get(String(id));
      if (!run || !(protocols as string[]).includes(String(run.pipeline_protocol))
        || !(from as string[]).includes(run.status)
        || Number(run.attempt_count) !== Number(attempt)) return { rows: [], rowCount: 0 };
      run.status = "queued";
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("SELECT id::text, run_id::text")) {
      const snapshot = this.state.snapshots.get(String(params[0]));
      return { rows: snapshot ? [snapshot] : [], rowCount: snapshot ? 1 : 0 };
    }
    if (text.includes("FROM analysis_snapshot_part WHERE snapshot_id")) {
      const rows = this.state.parts.filter((part) => part.snapshot_id === String(params[0]));
      return { rows, rowCount: rows.length };
    }
    // 恢复扫描：只挑新协议的活动行
    if (text.startsWith("SELECT r.id::text, d.job_type")) {
      const protocols = params[0] as string[];
      const states = params[1] as string[];
      const rows = [...this.state.runs.values()]
        .filter((run) => run.pipeline_protocol !== null && protocols.includes(run.pipeline_protocol) && states.includes(run.status))
        .sort((a, b) => Number(a.id) - Number(b.id))
        .map((run) => ({ id: run.id, job_type: "analysis", attempt_count: String(run.attempt_count) }));
      return { rows, rowCount: rows.length };
    }
    if (text.startsWith("SELECT evidence_anchor_at::text")) {
      const run = this.state.runs.get(String(params[0]));
      return { rows: run?.evidence_anchor_at ? [{ anchor_at: run.evidence_anchor_at }] : [], rowCount: 1 };
    }
    if (text.startsWith("SELECT snapshot_id::text FROM job_run")) {
      const run = this.state.runs.get(String(params[0]));
      return { rows: run ? [{ snapshot_id: run.snapshot_id }] : [], rowCount: run ? 1 : 0 };
    }
    if (text.startsWith("INSERT INTO analysis_run_index")) {
      if (this.failIndex) throw new Error("目录写入失败");
      const runId = String(params[0]);
      const run = this.state.runs.get(runId);
      if (!run || Number(run.attempt_count) !== Number(params[14])) return { rows: [], rowCount: 0 };
      if (!this.state.index.has(runId)) {
        this.state.index.set(runId, {
          run_id: runId, snapshot_id: params[10] === null ? null : String(params[10]),
          status: String(params[12]), trigger_kind: String(params[7]), analysis_at: String(params[5]),
          data_mode: String(params[15] ?? "snapshot"),
        });
      }
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO market_analysis_result")) {
      this.state.result = { run_id: String(params[0]), gaps_json: params[4] };
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO analysis_action_intent")) {
      const [runId, kind, dedupKey] = params as unknown[];
      if (this.state.actions.some((row) => row.run_id === String(runId) && row.dedup_key === String(dedupKey))) {
        return { rows: [], rowCount: 0 };
      }
      this.state.actions.push({
        id: this.state.actions.length + 1, run_id: String(runId), kind: String(kind),
        dedup_key: String(dedupKey), status: "pending", attempts: 0, claimed_at: null,
      });
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("UPDATE analysis_action_intent SET status = 'delivering'")) {
      const next = this.state.actions.find((row) => row.run_id === String(params[0]) && row.status === "pending");
      if (!next) return { rows: [], rowCount: 0 };
      next.status = "delivering";
      next.attempts += 1;
      next.claimed_at = new Date().toISOString();
      return {
        rows: [{
          id: String(next.id), action_kind: next.kind, dedup_key: next.dedup_key,
          payload_json: {}, attempt_count: String(next.attempts),
        }],
        rowCount: 1,
      };
    }
    if (text.startsWith("UPDATE analysis_action_intent SET status = 'delivered'")
      || text.startsWith("UPDATE analysis_action_intent SET status = 'failed'")
      || text.startsWith("UPDATE analysis_action_intent SET status = 'unknown', last_error = $2")) {
      const status = text.includes("'delivered'") ? "delivered" : text.includes("'failed'") ? "failed" : "unknown";
      const row = this.state.actions.find((item) => String(item.id) === String(params[0]) && item.status === "delivering");
      if (!row) return { rows: [], rowCount: 0 };
      row.status = status;
      return { rows: [], rowCount: 1 };
    }
    if (text.includes("analysis_action_intent") && text.includes("status = 'delivering' AND claimed_at")) {
      const stale = this.state.actions.filter((row) => row.status === "delivering");
      for (const row of stale) row.status = "unknown";
      return { rows: [], rowCount: stale.length };
    }
    if (text.startsWith("INSERT INTO intraday_fetch_cache")) {
      const [tradeDate, datasetKey, scopeHash, asOf, expiresAt, channel, rowCount, coverage, payload, sha] = params as unknown[];
      const row: CacheState = {
        id: this.nextId(), trade_date: String(tradeDate), dataset_key: String(datasetKey),
        scope_hash: String(scopeHash), as_of: String(asOf), expires_at: String(expiresAt),
        row_count: Number(rowCount), coverage_json: JSON.parse(String(coverage)),
        payload_json: JSON.parse(String(payload)), payload_sha256: String(sha),
      };
      this.state.cache.push(row);
      void channel;
      return { rows: [{ id: row.id }], rowCount: 1 };
    }
    if (text.startsWith("SELECT max(id)::text AS id FROM intraday_fetch_cache")) {
      const rows = this.state.cache
        .filter((row) => row.trade_date === String(params[0]) && row.dataset_key === String(params[1])
          && row.scope_hash === String(params[2]));
      const max = rows.reduce((value, row) => Math.max(value, Number(row.id)), 0);
      return { rows: [{ id: String(max) }], rowCount: 1 };
    }
    if (text.includes("FROM intraday_fetch_cache")) {
      const now = new Date(String(params[3])).getTime();
      const rows = this.state.cache
        .filter((row) => row.trade_date === String(params[0]) && row.dataset_key === String(params[1])
          && row.scope_hash === String(params[2]) && new Date(row.expires_at).getTime() > now)
        .sort((a, b) => Number(b.id) - Number(a.id));
      return { rows: rows.slice(0, 1), rowCount: Math.min(rows.length, 1) };
    }
    if (text.includes("pg_try_advisory_lock")) {
      const key = String(params[0]);
      if (this.state.locks.has(key)) return { rows: [{ ok: false }], rowCount: 1 };
      this.state.locks.add(key);
      return { rows: [{ ok: true }], rowCount: 1 };
    }
    if (text.includes("pg_advisory_unlock")) {
      this.state.locks.delete(String(params[0]));
      return { rows: [], rowCount: 1 };
    }
    return { rows: [], rowCount: 0 };
  }
}

function seedJob(pool: FakePool, code = "market_postclose_expectation"): string {
  const id = String(pool.state.jobs.size + 1);
  pool.state.jobs.set(code, { id, job_type: "analysis" });
  return id;
}

function part(partKey: string, payload: unknown = { k: partKey }): SnapshotPartInput {
  return { partKey, dataSource: "computed", asOf: new Date("2026-12-02T06:00:00Z"), payload };
}

function acquired(parts: SnapshotPartInput[], requiredGaps: string[] = []): AcquiredData {
  return {
    asOf: new Date("2026-12-02T06:00:00Z"), parts, gaps: [],
    requiredGaps, coverage: {}, complete: requiredGaps.length === 0,
  };
}

function handlerOf(overrides: Partial<AnalysisTaskHandler> & {
  acquired?: AcquiredData; committed?: CommitOutcome;
} = {}): AnalysisTaskHandler & { calls: Record<string, number> } {
  const calls: Record<string, number> = {
    acquire: 0, process: 0, assemble: 0, execute: 0, commit: 0, sideEffects: 0, resume: 0,
  };
  const base: AnalysisTaskHandler = {
    domain: "market",
    async acquire(): Promise<AcquiredData> {
      calls.acquire += 1;
      return overrides.acquired ?? acquired([part("indices"), part("intraday")]);
    },
    async process(input): Promise<ProcessedData> {
      calls.process += 1;
      return { ...input, requiredGaps: input.requiredGaps };
    },
    async assemble(): Promise<PromptAssembly> {
      calls.assemble += 1;
      return { promptRefs: ["market.postclose@v1"], payload: {} };
    },
    async execute(): Promise<unknown> {
      calls.execute += 1;
      return { ok: true };
    },
    async commit(): Promise<CommitOutcome> {
      calls.commit += 1;
      return overrides.committed ?? { outcome: "complete", headline: { headline: "示例" } };
    },
    async deliverAction(): Promise<void> {
      calls.sideEffects += 1;
    },
    async resumeCommit(): Promise<CommitOutcome> {
      calls.resume += 1;
      return { outcome: "complete" };
    },
  };
  return Object.assign({ ...base, ...overrides }, { calls });
}

function insertRun(pool: FakePool, jobId: string, overrides: Partial<RunState> = {}): RunState {
  const run: RunState = {
    id: String(++pool.state.ids), job_id: jobId, target_date: "2026-12-02",
    status: "queued", snapshot_id: null, session_phase: "postclose",
    side_effect_policy: "none", pipeline_protocol: ANALYSIS_PIPELINE_SCHEMA,
    formal: false, force_refresh: false, scope_key: "global",
    analysis_at: "2026-12-02T07:45:00Z", started_at: null, finished_at: null,
    log: "", data_gaps: [], trigger_kind: "manual", attempt_count: 1,
    ...overrides,
  };
  pool.state.runs.set(run.id, run);
  return run;
}

describe("时窗与午休钳制", () => {
  const pool = new FakePool();
  const db = pool as unknown as pg.Pool;

  it("11:45 触发把业务时点钳制到 11:30，缓存延到 13:00", async () => {
    const window = await resolveIntradayWindow(db, new Date("2026-12-02T11:45:00+08:00"));
    expect(window.ok).toBe(true);
    if (!window.ok) return;
    expect(window.analysisAt.toISOString()).toBe("2026-12-02T03:30:00.000Z");
    expect(window.cacheExpiresAt.toISOString()).toBe("2026-12-02T05:00:00.000Z");
    expect(window.lunchClamped).toBe(true);
  });

  it("上午 11:28 抓的数据不借有效期跨过 11:30", async () => {
    const window = await resolveIntradayWindow(db, new Date("2026-12-02T11:28:00+08:00"));
    expect(window.ok).toBe(true);
    if (!window.ok) return;
    expect(window.cacheExpiresAt.toISOString()).toBe("2026-12-02T03:30:00.000Z");
  });

  it("非交易日与 15:00 后按不同错误码拒绝", async () => {
    pool.state.tradingDays.delete("2026-12-02");
    const holiday = await resolveIntradayWindow(db, new Date("2026-12-02T10:00:00+08:00"));
    expect(holiday.ok).toBe(false);
    if (!holiday.ok) expect(holiday.code).toBe("NON_TRADING_DAY");
    pool.state.tradingDays.add("2026-12-02");
    const late = await resolveTrigger(db, { mode: "intraday", now: new Date("2026-12-02T15:05:00+08:00") });
    expect(late.ok).toBe(false);
    if (!late.ok) expect(late.code).toBe("OUTSIDE_INTRADAY_WINDOW");
    const rerun = await resolveTrigger(db, { mode: "postclose_rerun", now: new Date("2026-12-02T17:45:00+08:00") });
    expect(rerun.ok).toBe(true);
    if (rerun.ok) expect(rerun.sideEffectPolicy).toBe("none");
  });
});

describe("准入与并发防抖", () => {
  it("同任务同范围第二次触发返回 409 并给出在途运行号", async () => {
    const pool = new FakePool();
    seedJob(pool);
    const db = pool as unknown as pg.Pool;
    const now = new Date("2026-12-02T10:00:00+08:00");
    const first = await enqueueAnalysisRun(db, {
      jobCode: "market_postclose_expectation", domain: "market", mode: "intraday", now,
    });
    expect(first.status).toBe("queued");
    expect(first.sideEffectPolicy).toBe("none");
    await expect(enqueueAnalysisRun(db, {
      jobCode: "market_postclose_expectation", domain: "market", mode: "intraday", now,
    })).rejects.toMatchObject({ code: "RUN_IN_PROGRESS", extra: { active_run_id: first.runId } });
    // 完成后同日可再次发起
    // 明确给时钟：这条用例不依赖运行时真实时间
    await executeAnalysisPipeline(db, {
      handler: handlerOf(), runId: first.runId, now: () => new Date("2026-12-02T10:05:00+08:00"),
    });
    const again = await enqueueAnalysisRun(db, {
      jobCode: "market_postclose_expectation", domain: "market", mode: "intraday", now,
    });
    expect(again.runId).not.toBe(first.runId);
  });
});

describe("冻结与续跑", () => {
  it("分段半写失败整笔回滚，运行不绑定快照", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId);
    pool.failPartKey = "intraday";
    await expect(freezeSnapshot(pool as unknown as pg.Pool, {
      runId: run.id, domain: "market", tradeDate: "2026-12-02", forDate: "2026-12-02",
      sessionPhase: "postclose", asOf: new Date("2026-12-02T07:45:00Z"),
      parts: [part("indices"), part("intraday")], gaps: [],
    })).rejects.toThrow("段写入失败");
    expect(pool.state.runs.get(run.id)!.snapshot_id).toBeNull();
    expect(pool.state.snapshots.size).toBe(0);
    expect(pool.state.parts).toHaveLength(0);
  });

  it("有快照重启只从组装续跑，不再取数", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { status: "queued" });
    const handler = handlerOf();
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(handler.calls.acquire).toBe(1);
    const snapshotId = pool.state.runs.get(run.id)!.snapshot_id;
    expect(snapshotId).not.toBeNull();

    // 第二个运行直接已有快照：模拟重启后续跑
    const resumedRun = insertRun(pool, jobId, { status: "queued", snapshot_id: snapshotId });
    const resumedHandler = handlerOf();
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler: resumedHandler, runId: resumedRun.id });
    expect(resumedHandler.calls.acquire).toBe(0);
    expect(resumedHandler.calls.execute).toBe(1);
  });

  it("冻结时改写为实际分析时点，不沿用入队请求时刻", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { analysis_at: "2026-12-02T03:30:00Z" });
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler: handlerOf(), runId: run.id });
    expect(pool.state.runs.get(run.id)!.analysis_at).toBe("2026-12-02T06:00:00.000Z");
  });
});

describe("失败与副作用边界", () => {
  it("必需数据缺项：零模型调用、不冻结、运行失败", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId);
    const handler = handlerOf({ acquired: acquired([part("indices")], ["all_stocks_quote：上游超时"]) });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("failed");
    expect(result.stage).toBe("process");
    expect(handler.calls.execute).toBe(0);
    expect(pool.state.snapshots.size).toBe(0);
    expect(result.gaps.join()).toContain("REQUIRED_DATA_MISSING");
    expect((pool.state.runs.get(run.id)!.data_gaps as string[]).join()).not.toContain("all_stocks_quote");
  });

  it("none 不登记任何动作意图；full 登记一条且只投递一次", async () => {
    const withAction = { outcome: "complete" as const, actions: [{ kind: "pool_entry", dedupKey: "pool:600000.SH" }] };
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const intraday = insertRun(pool, jobId, { side_effect_policy: "none", session_phase: "intraday" });
    const reader = handlerOf({ committed: withAction });
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler: reader, runId: intraday.id });
    expect(reader.calls.sideEffects).toBe(0);
    expect(pool.state.actions).toHaveLength(0);

    const formalRun = insertRun(pool, jobId, { side_effect_policy: "full", scope_key: "cron" });
    const writer = handlerOf({ committed: withAction });
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler: writer, runId: formalRun.id });
    expect(writer.calls.sideEffects).toBe(1);
    expect(pool.state.actions).toHaveLength(1);
    expect(pool.state.actions[0]).toMatchObject({ status: "delivered", attempts: 1 });

    // 已投递的意图不会被重复领取：独立消费路径也找不到待投递项
    const drain = await drainPendingActions(pool as unknown as pg.Pool, {
      tryLock: async () => ({ release: async () => {} }),
      now: () => new Date(),
    });
    expect(drain.delivered).toBe(0);
  });

  it("committing 恢复只核对回执，不重新调模型", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { status: "committing" });
    const handler = handlerOf();
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("success");
    expect(handler.calls.execute).toBe(0);
    expect(handler.calls.resume).toBe(1);
  });

  it("工具证据协议：跳过预取数与冻结，按 executeEvidence 发布，目录标 tool_evidence 且无快照", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, {
      pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null,
      evidence_anchor_at: "2026-12-02T07:00:00.000Z", analysis_at: "2026-12-02T09:00:00.000Z",
    });
    let executed = 0;
    const handler = handlerOf({
      executeEvidence: async () => { executed += 1; return { generator: "model" }; },
      committed: { outcome: "complete", headline: { data_mode: "tool_evidence" } },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("success");
    expect(result.snapshotId).toBeNull();
    expect(executed).toBe(1);
    expect(handler.calls.acquire).toBe(0);
    expect(handler.calls.assemble).toBe(0);
    expect(handler.calls.execute).toBe(0);
    const index = pool.state.index.get(run.id)!;
    expect(index.data_mode).toBe("tool_evidence");
    expect(index.snapshot_id).toBeNull();
    // 目录分析时点取绑定的行情锚点（15:00），不是 17:00 受理时钟。
    expect(index.analysis_at).toBe("2026-12-02T07:00:00.000Z");
  });

  it("工具证据协议：证据不足执行失败时零发布、零目录", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null });
    const handler = handlerOf({
      executeEvidence: async () => { throw new Error("EVIDENCE_INCOMPLETE：没有已落库日线"); },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("failed");
    expect(handler.calls.commit).toBe(0);
    expect(pool.state.index.has(run.id)).toBe(false);
  });

  it("工具证据重试标记来自运行行：executeEvidence 收到 replayOnly=true", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, {
      pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null, evidence_replay_only: true,
    });
    let replayOnly: unknown = null;
    const handler = handlerOf({
      executeEvidence: async (ctx) => { replayOnly = ctx.evidenceReplayOnly; return {}; },
      committed: { outcome: "complete" },
    });
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(replayOnly).toBe(true);
  });

  it("工具证据失败：按 attempt 写稳定错误码与缺项，详情不再 gaps 为空", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null });
    const handler = handlerOf({
      executeEvidence: async () => {
        throw Object.assign(new Error("缺目标日 2026-12-03 的科创50证据"), {
          code: "EVIDENCE_INCOMPLETE",
          details: { missing_codes: ["000688.SH"], trade_date: "2026-12-03" },
        });
      },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("failed");
    expect(handler.calls.commit).toBe(0);
    expect(pool.state.index.has(run.id)).toBe(false);
    const gaps = pool.state.runs.get(run.id)!.data_gaps as string[];
    expect(gaps.join()).toContain("000688.SH");
    expect(gaps.join()).toContain("EVIDENCE_INCOMPLETE");
  });

  it("未知异常不把内部标记/连接串写入用户 gaps，日志也脱敏", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null });
    const marker = "SYNTHETIC_INTERNAL_MARKER";
    const handler = handlerOf({
      executeEvidence: async () => {
        throw new Error(`${marker} postgres://user:pass@127.0.0.1:5432/stock sk-abcdefgh12345678`);
      },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("failed");
    const stored = pool.state.runs.get(run.id)!;
    const gaps = JSON.stringify(stored.data_gaps);
    expect(gaps).toContain("AGENT_EXECUTION_FAILED");
    expect(gaps).not.toContain(marker);
    expect(gaps).not.toContain("postgres://");
    expect(String(stored.log)).not.toContain("postgres://");
    expect(String(stored.log)).not.toContain("sk-abcdefgh");
  });

  it("工具证据发布事务中途失败：正文与目录一起回滚，终态才失败", async () => {
    const pool = new FakePool();
    pool.failIndex = true;
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null });
    const handler = handlerOf({
      executeEvidence: async () => ({}),
      commit: async (client) => {
        await client.query(
          "INSERT INTO market_analysis_result (run_id, kind, commentary_json, indices_json, recap_json, gaps_json)",
          [run.id, "postclose", "{}", "[]", "{}", "[]"],
        );
        return { outcome: "complete" };
      },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    expect(result.status).toBe("failed");
    expect(pool.state.result).toBeNull();
    expect(pool.state.index.has(run.id)).toBe(false);
    expect(pool.state.runs.get(run.id)!.status).toBe("failed");
  });

  it("工具证据协议已完成后重复执行：直接拒绝，不产生第二次发布", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, snapshot_id: null });
    const handler = handlerOf({
      executeEvidence: async () => ({ generator: "model" }),
      committed: { outcome: "complete" },
    });
    await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id });
    const publishes = pool.state.index.size;
    await expect(executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id }))
      .rejects.toMatchObject({ code: "RUN_ALREADY_FINISHED" });
    expect(handler.calls.execute).toBe(0);
    expect(pool.state.index.size).toBe(publishes);
  });

  it("旧协议运行不接受统一流水线执行", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const run = insertRun(pool, jobId, { pipeline_protocol: null });
    await expect(executeAnalysisPipeline(pool as unknown as pg.Pool, {
      handler: handlerOf(), runId: run.id,
    })).rejects.toMatchObject({ code: "PROTOCOL_MISMATCH" });
  });

  it("重启收敛只收新协议的失主运行，一律回可领队列；旧协议与有人持锁的不动", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const unfrozen = insertRun(pool, jobId, { status: "acquiring", snapshot_id: null, scope_key: "a" });
    const frozen = insertRun(pool, jobId, { status: "acquiring", snapshot_id: "9", scope_key: "b" });
    const committing = insertRun(pool, jobId, { status: "committing", snapshot_id: "9", scope_key: "c" });
    const legacy = insertRun(pool, jobId, { status: "acquiring", pipeline_protocol: null, scope_key: "d" });
    // 活但慢：探活说有人持锁，就不许回收
    const live = insertRun(pool, jobId, { status: "running", snapshot_id: "9", scope_key: "e" });
    const recovered = await recoverAnalysisPipelineRuns(pool as unknown as pg.Pool, {
      tryLock: async (runId: string) => (runId === live.id ? null : { release: async () => {} }),
    });
    expect(recovered.requeued).toBe(3);
    expect(recovered.skippedLive).toBe(1);
    for (const run of [unfrozen, frozen, committing]) expect(run.status).toBe("queued");
    expect(live.status).toBe("running");
    expect(legacy.status).toBe("acquiring");
  });
});

describe("共享取数", () => {
  const options = {
    tradeDate: "2026-12-02",
    asOf: new Date("2026-12-02T10:00:00+08:00"),
    expiresAt: new Date("2026-12-02T10:04:00+08:00"),
    phase: "intraday" as const,
  };

  it("并发冷拉同一数据集只外采一次", async () => {
    const pool = new FakePool();
    const fetchSpy = vi.fn(async () => ({ payload: { rows: 1 }, rowCount: 1, sourceChannel: "hithink" as const }));
    const acquirer = new DataAcquirer(pool as unknown as pg.Pool, {
      fetchers: { core_indices_quote: fetchSpy },
    });
    const [a, b] = await Promise.all([
      acquirer.acquire({ required: ["core_indices_quote"] }, options),
      acquirer.acquire({ required: ["core_indices_quote"] }, options),
    ]);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(a.parts[0]!.dataSource).toBe("live_fetch");
    expect(b.parts[0]!.dataSource).toBe("live_fetch");
  });

  it("另一进程已持锁时等它的缓存，不重复外采", async () => {
    const pool = new FakePool();
    const fetchSpy = vi.fn(async () => ({ payload: { rows: 1 }, rowCount: 1, sourceChannel: "hithink" as const }));
    const clock = () => new Date("2026-12-02T10:00:30+08:00");
    const holder = new DataAcquirer(pool as unknown as pg.Pool, {
      fetchers: { core_indices_quote: fetchSpy }, leaseWaitMs: 500, now: clock,
    });
    const first = await holder.acquire({ required: ["core_indices_quote"] }, options);
    expect(first.parts[0]!.dataSource).toBe("live_fetch");
    const second = new DataAcquirer(pool as unknown as pg.Pool, {
      fetchers: { core_indices_quote: fetchSpy }, leaseWaitMs: 500, now: clock,
    });
    const hit = await second.acquire({ required: ["core_indices_quote"] }, options);
    expect(hit.parts[0]!.dataSource).toBe("cache_reuse");
    expect(fetchSpy).toHaveBeenCalledTimes(1);
  });

  it("过期缓存不复用；强刷跳缓存外采并写新缓存", async () => {
    const pool = new FakePool();
    const fetchSpy = vi.fn(async () => ({ payload: { rows: 2 }, rowCount: 2, sourceChannel: "sina" as const }));
    const acquirer = new DataAcquirer(pool as unknown as pg.Pool, {
      fetchers: { core_indices_30m: fetchSpy }, now: () => new Date("2026-12-02T10:00:30+08:00"),
    });
    await acquirer.acquire({ required: ["core_indices_30m"] }, options);
    const later = new DataAcquirer(pool as unknown as pg.Pool, {
      fetchers: { core_indices_30m: fetchSpy }, now: () => new Date("2026-12-02T10:10:30+08:00"),
    });
    const expired = { ...options, asOf: new Date("2026-12-02T10:10:00+08:00"),
      expiresAt: new Date("2026-12-02T10:14:00+08:00") };
    const refetched = await later.acquire({ required: ["core_indices_30m"] }, expired);
    expect(refetched.parts[0]!.dataSource).toBe("live_fetch");
    const forced = await acquirer.acquire({ required: ["core_indices_30m"] },
      { ...options, forceRefresh: true });
    expect(forced.parts[0]!.dataSource).toBe("live_fetch");
    expect(fetchSpy).toHaveBeenCalledTimes(3);
  });

  it("必需数据集缺取数器记 requiredGaps，可选集只记 gaps", async () => {
    const pool = new FakePool();
    const acquirer = new DataAcquirer(pool as unknown as pg.Pool, { fetchers: {} });
    const result = await acquirer.acquire({ required: ["all_stocks_quote"], optional: ["limit_pools"] }, options);
    expect(result.requiredGaps.join()).toContain("all_stocks_quote");
    expect(result.gaps.join()).toContain("limit_pools");
    expect(result.requiredGaps.join()).not.toContain("limit_pools");
  });

  it("快照指纹：同内容同摘要，换一段内容摘要就变", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool);
    const base = {
      domain: "market" as const, tradeDate: "2026-12-02", forDate: "2026-12-02",
      sessionPhase: "postclose" as const, asOf: new Date("2026-12-02T07:45:00Z"), gaps: [],
    };
    const a = insertRun(pool, jobId, { scope_key: "s1" });
    const b = insertRun(pool, jobId, { scope_key: "s2" });
    const first = await freezeSnapshot(pool as unknown as pg.Pool, {
      runId: a.id, parts: [part("indices", { close: 1 })], ...base,
    });
    const same = await freezeSnapshot(pool as unknown as pg.Pool, {
      runId: b.id, parts: [part("indices", { close: 1 })], ...base,
    });
    expect(same.digest).toBe(first.digest);
    const c = insertRun(pool, jobId, { scope_key: "s3" });
    const changed = await freezeSnapshot(pool as unknown as pg.Pool, {
      runId: c.id, parts: [part("indices", { close: 2 })], ...base,
    });
    expect(changed.digest).not.toBe(first.digest);
    expect((await readSnapshotForRun(pool as unknown as pg.Pool, a.id))!.digest).toBe(first.digest);
  });
});

describe("盘中时窗门禁", () => {
  it("14:59 排队跨过收盘：无快照的盘中运行拒绝开工，零模型调用", async () => {
    const pool = new FakePool();
    pool.state.tradingDays.add("2026-12-02");
    const jobId = seedJob(pool, "workbench_sector_analysis");
    const run = insertRun(pool, jobId, { session_phase: "intraday", snapshot_id: null });
    const handler = handlerOf();
    // 时钟已过 15:00
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, {
      handler, runId: run.id, now: () => new Date("2026-12-02T15:05:00+08:00"),
    });
    expect(result.status).toBe("failed");
    expect(handler.calls.acquire).toBe(0);
    expect(result.error).toContain("盘中运行");
  });

  it("已有有效快照的盘中运行允许收盘后续跑", async () => {
    const pool = new FakePool();
    const jobId = seedJob(pool, "workbench_sector_analysis");
    const run = insertRun(pool, jobId, { session_phase: "intraday", snapshot_id: "9" });
    pool.state.snapshots.set("9", { id: "9", run_id: run.id, domain: "sector", trade_date: "2026-12-02",
      for_date: "2026-12-02", session_phase: "intraday", as_of: "2026-12-02T03:30:00.000Z",
      captured_at: "2026-12-02T03:30:00.000Z", complete: true, coverage_json: {}, gaps_json: [],
      digest_sha256: "a".repeat(64) } as never);
    const handler = handlerOf();
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, {
      handler, runId: run.id, now: () => new Date("2026-12-02T15:30:00+08:00"),
    });
    expect(result.status).toBe("success");
    expect(handler.calls.acquire).toBe(0);
    expect(handler.calls.execute).toBe(1);
  });
});

describe("取数跨收盘", () => {
  it("14:59 开始、取数到 15:00 仍未冻结：冻结前拦下，零模型调用", async () => {
    const pool = new FakePool();
    pool.state.tradingDays.add("2026-12-02");
    const jobId = seedJob(pool, "workbench_sector_analysis");
    const run = insertRun(pool, jobId, { session_phase: "intraday", snapshot_id: null });
    // 领取时 14:59；取数结束（acquire 返回）后时钟进入 15:01，冻结前必须被拦下
    let afterAcquire = false;
    const now = () => afterAcquire
      ? new Date("2026-12-02T15:01:00+08:00")
      : new Date("2026-12-02T14:59:00+08:00");
    const handler = handlerOf({
      async acquire(): Promise<AcquiredData> {
        const result = acquired([part("indices"), part("members")]);
        afterAcquire = true;
        return result;
      },
    });
    const result = await executeAnalysisPipeline(pool as unknown as pg.Pool, { handler, runId: run.id, now });
    expect(result.status).toBe("failed");
    expect(result.stage).toBe("freeze");
    expect(handler.calls.execute).toBe(0);
    expect(pool.state.snapshots.size).toBe(0);
  });
});
