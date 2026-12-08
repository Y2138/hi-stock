import fs from "node:fs";
import type pg from "pg";
import { cronOccurrences } from "./time.js";
import {
  insertScheduledJobRun,
  latestScheduledFor,
  listJobDefinitions,
} from "./repo.js";
import { executeJobRun, recoverInterruptedJobRuns, type RunnerDeps } from "./runner.js";
import { PREMARKET_DEADLINE_JOB_CODES, isWorkbenchJob, workbenchJobCodes } from "./config.js";
import { registeredJobType } from "../modules/workbench/tasks.js";
import { writeSchedulerHeartbeat } from "./worker-status.js";
import { recoverAnalysisPipelineRuns } from "../modules/analysis/pipeline.js";
import { drainPendingActions } from "../modules/analysis/actions.js";
import { promotePlannedRuns } from "../modules/analysis/planned.js";
import { scheduledAnalysisProtocol } from "../modules/analysis/switch.js";


/** 本进程的调度域：由 WORKBENCH_DISPATCH_SCOPE 声明；不声明就是原来的单进程模式。 */
export type DispatchScope = "data" | "agent";

export function readDispatchScope(env: NodeJS.ProcessEnv = process.env): DispatchScope | null {
  const raw = (env.WORKBENCH_DISPATCH_SCOPE ?? "").trim().toLowerCase();
  if (raw === "") return null;
  if (raw === "data" || raw === "agent") return raw;
  throw new Error(`WORKBENCH_DISPATCH_SCOPE 非法：${raw}（可选 data / agent）`);
}

/** 任务是否属于本调度域：analysis 归 Agent 侧，datasource/worker 归数据侧。 */
export function inDispatchScope(scope: DispatchScope | null, jobType: string): boolean {
  if (scope === null) return true;
  const isAgent = jobType === "analysis";
  return scope === "agent" ? isAgent : !isAgent;
}

export const DEFAULT_TICK_MS = 30_000;
// ponytail: 本机固定 3 个 worker；只有实测资源不足或长期空闲时再做可配置并发。
const MAX_PARALLEL_RUNS = 3;

const runtimes = new WeakMap<pg.Pool, JobScheduler>();

/** API/Agent 排队后唤醒同进程调度器；无运行时（测试/CLI）则保留 queued 等下次 tick。 */
export function wakeScheduler(pool: pg.Pool): void {
  runtimes.get(pool)?.wake();
}

export interface SchedulerDeps extends RunnerDeps {
  tickMs?: number;
}

/**
 * 停领标记：按调度域写文件，进程每 tick 检查一次。
 * 同机双进程共用 /tmp 足够；跨机部署再换成库内设置，这里不提前抽象。
 */
export function drainMarkerPath(scope: DispatchScope | null): string {
  const dir = process.env.WORKBENCH_DRAIN_DIR ?? "/tmp";
  return `${dir}/workbench-drain.${scope ?? "all"}`;
}

/** 停领是否生效：本域标记或全局标记存在即停。 */
export function drainRequested(scope: DispatchScope | null): boolean {
  try {
    return fs.existsSync(drainMarkerPath(scope)) || fs.existsSync(drainMarkerPath(null));
  } catch {
    // 读不到标记就按"不停领"处理：不能因为文件系统异常把调度卡死
    return false;
  }
}

export class JobScheduler {
  private timer: NodeJS.Timeout | null = null;
  private lastTickAt: Date | null = null;
  private activeTick: Promise<void> | null = null;
  private readonly workers = new Set<Promise<void>>();
  private stopping = false;
  private started = false;
  /** 停领期间启动：恢复/提升/消费/追补都推迟到第一次真正可领取的 tick。 */
  private deferredStartup = false;

  /** 本进程的调度域：data（数据）/ agent（分析）/ null（单进程兼容，两侧都领）。 */
  private readonly scope: DispatchScope | null;

  constructor(private readonly deps: SchedulerDeps) {
    this.scope = readDispatchScope();
  }

  /** 启动先把停机区间记为 missed，再执行已有 queued/retry；不会自动补跑 missed。 */
  async start(): Promise<void> {
    if (this.started) return;
    this.started = true;
    this.stopping = false;
    const now = this.deps.now?.() ?? new Date();
    // 停领标记还在：这个实例启动后必须是"惰性"的——不恢复、不提升计划、不消费动作意图、
    // 不追补 missed，也不开 worker；只记住起点并写 draining 心跳。
    // 否则重启就能在停领窗口里投递通知或改运行状态，停领契约形同虚设。
    if (drainRequested(this.scope)) {
      this.lastTickAt = now;
      this.deferredStartup = true;
      await this.writeHeartbeat("draining");
      this.timer = setInterval(() => this.wake(), this.deps.tickMs ?? DEFAULT_TICK_MS);
      this.timer.unref?.();
      return;
    }
    await recoverInterruptedJobRuns(this.deps, now);
    // 新协议的失主运行：执行者活着就持着运行锁，这里只收没人跑的活动行
    await recoverAnalysisPipelineRuns(this.deps.pool, {
      inScope: (jobType) => inDispatchScope(this.scope, jobType),
    });
    // 已发布但还留着动作意图的运行：接续投递（不重跑模型、不重新发布）
    await drainPendingActions(this.deps.pool, {
      inScope: (jobType) => inDispatchScope(this.scope, jobType),
    });
    // 重启后先把等着放行的正式计划接上（计划行本身一直在库里，不会丢）
    await promotePlannedRuns(this.deps.pool, {
      inScope: (jobType) => inDispatchScope(this.scope, jobType),
    });
    await this.recoverMissed(now);
    if (this.stopping) return;
    this.lastTickAt = new Date(now.getTime() - 1);
    runtimes.set(this.deps.pool, this);
    await this.runTick(now);
    if (this.stopping) return;
    this.timer = setInterval(() => this.wake(), this.deps.tickMs ?? DEFAULT_TICK_MS);
    this.timer.unref?.();
  }

  wake(): void {
    if (this.stopping) return;
    void this.runTick(this.deps.now?.() ?? new Date()).catch((error) => {
      console.error(`[scheduler] tick 失败：${(error as Error).message}`);
    });
  }

  private async runTick(now: Date): Promise<void> {
    if (this.activeTick) return this.activeTick;
    this.activeTick = (async () => {
      // 停领：发布前先写标记，调度不再入队、不再领新任务；在途任务自己跑完。
      // 这样重启不会打断正在跑的任务，也不需要手工 kill 进程。
      if (drainRequested(this.scope)) {
        this.lastTickAt = now;
        await this.writeHeartbeat("draining");
        return;
      }
      // 停领期间启动、现在标记已撤：补做当时跳过的启动恢复与追补（发生键按原唯一键落一条）
      if (this.deferredStartup) {
        this.deferredStartup = false;
        await recoverInterruptedJobRuns(this.deps, now);
        await this.recoverMissed(now);
        if (!this.stopping) runtimes.set(this.deps.pool, this);
      }
      const after = this.lastTickAt ?? new Date(now.getTime() - (this.deps.tickMs ?? DEFAULT_TICK_MS));
      const jobs = (await listJobDefinitions(this.deps.pool))
        .filter((job) => job.enabled
          && isWorkbenchJob(job.code)
          && (job.job_type === "datasource" || registeredJobType(job.code) === job.job_type))
        // 双调度：每个进程只给自己那一侧入队，避免同一时刻被两边各建一条运行
        .filter((job) => inDispatchScope(this.scope, job.job_type));
      for (const job of jobs) {
        // 计划与手工受理在落行前选同一协议：开着新协议的域，cron 也建新协议运行
        for (const occurrence of cronOccurrences(job.cron, after, now)) {
          const protocol = scheduledAnalysisProtocol(job.code, occurrence) ?? undefined;
          await insertScheduledJobRun(this.deps.pool, job.id, occurrence, "queued", protocol);
        }
      }
      // 失主的活动运行：每个 tick 探一次运行锁，活着的不动，没主的回可领队列
      await recoverAnalysisPipelineRuns(this.deps.pool, {
        inScope: (jobType) => inDispatchScope(this.scope, jobType),
      });
      // 已完成运行的待投递意图：每个 tick 接续一次，失败的留给人工/后续单元
      await drainPendingActions(this.deps.pool, {
        inScope: (jobType) => inDispatchScope(this.scope, jobType),
      });
      // 到点的正式计划：同范围有活动运行就继续等，下个 tick 再试，不并行也不丢
      await promotePlannedRuns(this.deps.pool, {
        inScope: (jobType) => inDispatchScope(this.scope, jobType),
      });
      this.lastTickAt = now;
      this.startWorkers();
      // 独立心跳：每个调度域写自己的行，重启与停领都能从库里看出来
      await this.writeHeartbeat().catch((error) => {
        console.error(`[scheduler] 心跳写入失败：${(error as Error).message}`);
      });
    })();
    try {
      await this.activeTick;
    } finally {
      this.activeTick = null;
    }
  }

  /** 本进程的心跳行 code：data / agent 各自一行，单进程兼容模式用 both。 */
  heartbeatScope(): "data" | "agent" | "both" {
    return this.scope ?? "both";
  }

  private async writeHeartbeat(status?: "draining"): Promise<void> {
    const { rows } = await this.deps.pool.query<{ queued: string; running: string }>(
      `SELECT count(*) FILTER (WHERE r.status = 'queued')::text AS queued,
              count(*) FILTER (WHERE r.status = 'running')::text AS running
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE ($1::text IS NULL OR ($1 = 'agent') = (d.job_type = 'analysis'))`,
      [this.scope],
    );
    const queued = Number(rows[0]?.queued ?? 0);
    const running = Number(rows[0]?.running ?? 0);
    await writeSchedulerHeartbeat(this.deps.pool, this.heartbeatScope(), {
      // 库内 status 只有 idle/running/success/failed：停领用 idle，靠 summary 标明 draining
      status: status === "draining" ? "idle" : (running > 0 ? "running" : "idle"),
      summary: `queued=${queued} running=${running} workers=${this.workers.size}${status === "draining" ? " draining=1" : ""}`,
    });
  }

  private startWorkers(): void {
    const slots = this.scope === "data"
      ? Number(process.env.WORKBENCH_DATA_SLOTS ?? 2) || 2
      : this.scope === "agent"
        ? Number(process.env.WORKBENCH_AGENT_SLOTS ?? 2) || 2
        : MAX_PARALLEL_RUNS;
    while (!this.stopping && this.workers.size < slots) {
      const worker = this.drainWorker().catch((error) => {
        console.error(`[scheduler] worker 失败：${(error as Error).message}`);
      });
      this.workers.add(worker);
      void worker.finally(() => this.workers.delete(worker));
    }
  }

  private async drainWorker(): Promise<void> {
    // 归属条件：只领取已登记的工作台任务，且只领本调度域的任务（双调度互不抢）。
    const owned = [...workbenchJobCodes()];
    if (owned.length === 0) return;
    // 数据侧并行槽：独立数据集可同时跑，同写入范围仍由领域锁串行。
    const dataSlots = Number(process.env.WORKBENCH_DATA_SLOTS ?? 2) || 2;
    for (let batch = 0; batch < 100 && !this.stopping; batch += 1) {
      // 停领期间不再从队列里领新任务：在途的跑完即可，重启就不会打断任何任务
      if (drainRequested(this.scope)) return;
      const now = this.deps.now?.() ?? new Date();
      const queued = await this.deps.pool.query<{ id: string }>(
        `SELECT r.id::text
           FROM job_run r JOIN job_definition d ON d.id = r.job_id
          WHERE r.status = 'queued' AND d.code = ANY($2::text[])
            -- 单来源手动复核（scope_key=entry:）只由用户动作驱动，调度器不得当成全池批次领取。
            AND coalesce(r.scope_key, '') NOT LIKE 'entry:%'
            AND ($3::text IS NULL OR ($3 = 'agent') = (d.job_type = 'analysis'))
            AND (r.next_retry_at IS NULL OR r.next_retry_at <= $1)
            AND (d.job_type <> 'datasource' OR (
              SELECT count(*) FROM job_run active
              JOIN job_definition active_definition ON active_definition.id = active.job_id
               WHERE active.status = 'running' AND active_definition.job_type = 'datasource'
            ) < $4::int)
          -- 真实队列优先级：P0 盘前硬截止、P1 盘中手动、P2 盘后计划/手工、P3 用户显式分支重试；
          -- 同级仍按原到队时刻（next_retry_at/created_at）先进先领。
          -- 可领窗口、调度域、数据侧槽位等门禁都在 WHERE 里，排序不改变谁能被领。
          ORDER BY
            CASE
              WHEN r.retry_requested_attempt IS NOT NULL
               AND r.retry_requested_attempt = r.attempt_count THEN 3
              WHEN d.code = ANY($5::text[]) THEN 0
              WHEN r.session_phase = 'intraday' AND r.trigger_kind = 'manual' THEN 1
              ELSE 2
            END,
            COALESCE(r.next_retry_at, r.created_at), r.id
          LIMIT 1`,
        [now, owned, this.scope, dataSlots, [...PREMARKET_DEADLINE_JOB_CODES]],
      );
      const id = queued.rows[0]?.id;
      if (!id) break;
      await executeJobRun(this.deps, id);
    }
  }

  async recoverMissed(now: Date): Promise<number> {
    const through = new Date(now.getTime() - 1);
    const jobs = (await listJobDefinitions(this.deps.pool))
      .filter((job) => job.enabled
        && isWorkbenchJob(job.code)
        && (job.job_type === "datasource" || registeredJobType(job.code) === job.job_type))
      .filter((job) => inDispatchScope(this.scope, job.job_type));
    let inserted = 0;
    for (const job of jobs) {
      const latest = await latestScheduledFor(this.deps.pool, job.id);
      // 作业被编辑/重新启用前的停用区间不追记；初次迁移不会倒扫历史。
      const definitionBoundary = new Date(job.updated_at ?? job.created_at);
      const after = latest && latest > definitionBoundary ? latest : definitionBoundary;
      for (const occurrence of cronOccurrences(job.cron, after, through)) {
        const protocol = scheduledAnalysisProtocol(job.code, occurrence) ?? undefined;
        if (await insertScheduledJobRun(this.deps.pool, job.id, occurrence, "missed", protocol)) inserted += 1;
      }
    }
    return inserted;
  }

  /** 停止新 tick，并等待当前 Runner 安全落终态/重试态后返回。 */
  async stop(): Promise<void> {
    this.stopping = true;
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
    if (runtimes.get(this.deps.pool) === this) runtimes.delete(this.deps.pool);
    await this.activeTick;
    await Promise.all([...this.workers]);
    this.started = false;
  }
}
