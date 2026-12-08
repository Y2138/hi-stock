// 工作台 Runner：只执行数据采集类任务（datasource），不写业务产物。
// 阶段 0 约束：现有 job_run_output 没有「每业务键唯一正式产物」约束，也缺少新应用的
// source 枚举与冻结字段，因此本 Runner 不写 job_run_output；结果只留在 job_run.result_md。
// Agent 会话、旧策略、选股、持仓、通知与回测均不在依赖内。
import path from "node:path";
import type pg from "pg";
import { PROJECT_ROOT } from "../config.js";
import { dailyMarketUpdate, type DailyUpdateScope, type DailyUpdateSummary } from "../datasource/service.js";
import {
  syncAllBoardMemberships,
  syncMarketCatalog,
  type CatalogSyncSummary,
} from "../datasource/catalog-service.js";
import { MarketDatabaseBusyError, withMarketMutationLock } from "../datasource/mutation-lock.js";
import { datasourceWriteDomains } from "./write-domains.js";
import {
  isRegisteredTaskCode, registeredJobType, runWorkbenchTask,
  type CollectOutcome, type IndicatorOutcome, type WorkbenchTaskStatus,
} from "../modules/workbench/tasks.js";
import { syncDailyMarketStructure, type SpecialSyncSummary } from "../datasource/special-service.js";
import { exportVolume, type VolumeExportResult } from "../volume/export.js";
import { validateJobConfig } from "./config.js";
import { MARKET_FACT_INDICES } from "../modules/workbench/market-indices.js";
import { findJobRunById } from "./repo.js";
import { marketFactsReadiness } from "../modules/workbench/tasks.js";
import { factsFrozenAt, refreshRunFacts, shouldFreezeFacts } from "./run-snapshot.js";
import { syncCopperMacroFactors, type CopperMacroSyncResult } from "../datasource/copper-macro-service.js";
import {
  syncShfeCopperWeeklyInventory,
  syncShfeFuturesDaily,
  type ShfeDailySyncResult,
  type ShfeInventorySyncResult,
} from "../datasource/shfe-service.js";
import { dailyMarketGate, shanghaiDate, type DailyMarketMode } from "./time.js";
import { isWorkbenchJob } from "./config.js";
import { inDispatchScope, readDispatchScope } from "./service.js";
import { executeAnalysisPipeline } from "../modules/analysis/pipeline.js";
import { ANALYSIS_EVIDENCE_SCHEMA, ANALYSIS_PIPELINE_SCHEMA } from "../modules/analysis/types.js";
import {
  tryLockAnalysisRun, tryLockAnalysisRunOnClient, unlockSessionLock, wrapBorrowedClient,
  type SessionLock,
} from "../modules/analysis/run-lock.js";
import { domainOfJobCode, resolveAnalysisHandler } from "../modules/analysis/registry.js";
import type { DatasourceJobConfig, JobDefinitionRow, JobRunRow } from "./types.js";

const MAX_LOG_CHARS = 100_000;

export const DEFAULT_RETRY_DELAY_MS = 5 * 60_000;

export const CORE_MARKET_INDEX_CODES = [
  "000001.SH",
  "000016.SH",
  "000300.SH",
  "000688.SH",
  "000852.SH",
  "000905.SH",
  "399001.SZ",
  "399006.SZ",
] as const;

export interface JobExecutionResult {
  /** missed：截止窗内一直等不到数据；不能记成 success。 */
  status: "success" | "partial" | "failed" | "missed";
  log: string;
  artifacts?: unknown[];
  dataGaps?: unknown[];
  resultMd?: string | null;
}

export interface RunnerDeps {
  pool: pg.Pool;
  databaseUrl: string;
  now?: () => Date;
  retryDelayMs?: number;
  /** 单次任务的注入取数（采集/指标）：隔离环境下没注入就拒绝运行。 */
  workbenchTask?: {
    valueCandidate?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
    backup?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
    collect?: (date: string, runId?: string, now?: Date) => Promise<CollectOutcome>;
    indicators?: (date: string) => Promise<IndicatorOutcome>;
    /** 关注池每日复核：由责任 Agent 逐来源执行，参数是本次认领的目标交易日。 */
    poolReview?: (date: string) => Promise<unknown>;
    /** 自选研究每日复核：只跑已开启且数据就绪的标的。 */
    watchDue?: (date: string) => Promise<unknown>;
    /** 大盘三段：按业务产物解析正式版本，执行器由入口装配。 */
    marketReview?: (date: string, runId?: string) => Promise<unknown>;
    marketPostclose?: (date: string, runId?: string) => Promise<unknown>;
    marketPreopen?: (date: string, runId?: string) => Promise<unknown>;
    /** 盘前消息采集：按冻结身份检索来源并落库。 */
    marketNews?: (date: string, runId?: string) => Promise<unknown>;
    /** 板块分析：分支身份取本次运行快照，续跑只补未完成分支。 */
    sector?: (date: string, runId?: string) => Promise<unknown>;
  };
  /** 数据未就绪时的再领取延迟（默认 15 分钟）。 */
  waitingRetryDelayMs?: number;
  /** 目标日收盘后的宽限小时数，超过就停止再领取并收敛终态（默认 6 小时）。 */
  waitingGraceHours?: number;
  /** 再领取次数上限，防死循环（默认 8 次）。 */
  waitingMaxAttempts?: number;
  /** 单次运行的真实执行失败上限（默认 2 次）。 */
  failureMaxAttempts?: number;
  /** 日更是否覆盖全市场个股；缺省 true。 */
  dailyFullMarket?: boolean;
  dailyUpdate?: (scope: DailyUpdateScope, jobRunId: string) => Promise<DailyUpdateSummary>;
  catalogSync?: (jobRunId: string) => Promise<CatalogSyncSummary>;
  boardMembershipSync?: (
    effectiveDate: string,
    jobRunId: string,
  ) => Promise<{
    completed: Array<{ memberCount: number; opened: number; closed: number }>;
    gaps: Array<{ code: string; reason: string }>;
  }>;
  marketStructureSync?: (
    targetDate: string,
    jobRunId: string,
  ) => Promise<{ datasets: SpecialSyncSummary[]; gaps: unknown[] }>;
  commodityCopperSync?: (targetDate: string, jobRunId: string) => Promise<ShfeDailySyncResult>;
  commodityCopperInventorySync?: (targetDate: string, jobRunId: string) => Promise<ShfeInventorySyncResult>;
  commodityCopperMacroSync?: (targetDate: string, jobRunId: string) => Promise<CopperMacroSyncResult>;
  volumeExport?: () => Promise<VolumeExportResult>;
  /** 任务结论入队：只传运行 id，门禁与产物判定都在通知模块里做；缺省不推送。 */
  notifyConclusion?: (input: { run_id: string }) => Promise<unknown>;
  /** 失败/缺口告警入队：与结论是两个独立订阅事件。 */
  notifyAlert?: (input: { run_id: string }) => Promise<unknown>;
}

class NonRetryableJobError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "NonRetryableJobError";
  }
}

function trimLog(value: string): string {
  return value.length <= MAX_LOG_CHARS ? value : value.slice(value.length - MAX_LOG_CHARS);
}

function logLine(message: string, at = new Date()): string {
  return `[${at.toISOString()}] ${message}\n`;
}

/**
 * 日更范围：核心指数、已启用行业/概念/区域/特色板块、全部活跃股票。
 * 不再读取持仓、标的池、策略或旧结构候选。
 *
 * 基金（3 万余只，历史上从未落过日线）不进日更：它们不在快照端点支持的标的类型里，
 * 混进批次会触发逐只二分隔离，把一次日更拖成数小时。ETF 端点是单只慢接口、期货有独立任务，
 * 也都不在本次日更范围内；缺什么由缺口清单如实体现。
 */
export async function resolveDailyUpdateScope(
  pool: pg.Pool,
  targetDate: string,
  dayMode: DailyMarketMode = "snapshot",
  options: { fullMarket?: boolean } = {},
): Promise<DailyUpdateScope> {
  const stocks = await pool.query<{ code: string }>(
    `SELECT i.code FROM market_instrument i
      WHERE i.kind = 'stock' AND i.lifecycle_status = 'active'
      ORDER BY i.code`,
  );
  const boardCodes = await pool.query<{ code: string }>(
    `SELECT i.code FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE b.active ORDER BY i.code`,
  );
  // 分时覆盖大盘指数、当前关注标的以及开启每日复核的自选标的。
  const minute30 = await pool.query<{ code: string }>(
    `SELECT instrument_code AS code FROM workbench_pool_entry WHERE status = 'active'
      UNION
      SELECT instrument_code AS code FROM workbench_watch_item WHERE active AND daily_enabled
      UNION
      SELECT code FROM market_instrument WHERE code = ANY($1::text[])
      ORDER BY 1`,
    [[...MARKET_FACT_INDICES.map((item) => item.code)]],
  );
  const core = new Set<string>([...CORE_MARKET_INDEX_CODES]);
  const codes = new Set<string>([...stocks.rows, ...boardCodes.rows]
    .map((row) => row.code)
    .filter(Boolean));
  for (const code of core) codes.add(code);
  const all = [...codes].sort();
  const full = options.fullMarket === true && dayMode === "snapshot";
  return {
    codes: all,
    // 只有全量日更才逐标的回补历史；按需自补（fullMarket=false）只补当日快照，
    // 宽域标的历史缺口按缺口计数交给数据治理，否则 5000+ 标的 × 3 秒限流会把一次盘后分析拖成数小时。
    refetchCodes: full ? all : [...core],
    indicatorCodes: all,
    // 期货日线由独立任务同步，日更不再重复拉一遍。
    futures: [],
    minute30: minute30.rows.map((row) => row.code),
    date: targetDate,
    dayMode,
  } as DailyUpdateScope;
}

function batchStatus(gaps: unknown[], completed: number): "success" | "partial" {
  if (gaps.length === 0) return "success";
  return completed > 0 ? "partial" : "partial";
}

/**
 * 全市场周度指标重算入队：写现行 dirty 队列，由指标工作器按 generation 分批重算。
 * 旧 market_indicator 表已随旧系统下线，不能再往它写；入队数也不等于算完数。
 */
async function enqueueFullMarketIndicatorRefresh(pool: pg.Pool): Promise<number> {
  const queued = await pool.query(
    `INSERT INTO market_indicator_dirty (instrument_id, freq, earliest_date, generation, reason, updated_at)
     SELECT bar.instrument_id, 'day', min(bar.bar_date), 1, '全市场周度指标重算入队', now()
       FROM market_bar bar
      WHERE bar.freq = 'day'
      GROUP BY bar.instrument_id
     ON CONFLICT (instrument_id, freq) DO UPDATE SET
       earliest_date = LEAST(market_indicator_dirty.earliest_date, EXCLUDED.earliest_date),
       generation = market_indicator_dirty.generation + 1,
       reason = EXCLUDED.reason,
       updated_at = now()
     RETURNING 1`,
  );
  return queued.rowCount ?? 0;
}

/** 现存的待算水位：入队后回报真实积压，避免把"入队"说成"算完"。 */
async function pendingIndicatorBacklog(pool: pg.Pool): Promise<number> {
  const { rows } = await pool.query<{ n: string }>("SELECT count(*)::text AS n FROM market_indicator_dirty");
  return Number(rows[0]?.n ?? 0);
}

async function executeDatasource(
  deps: RunnerDeps,
  run: JobRunRow,
  config: DatasourceJobConfig,
  /** 等锁续领的派发校验：在域锁事务内、调用供应商之前执行，复用持锁连接只读确认。 */
  guard?: (client: pg.PoolClient) => Promise<"allowed" | "blocked">,
): Promise<JobExecutionResult> {
  let dailyMode: DailyMarketMode | null = null;
  if (config.pipeline === "daily_market_update") {
    const gate = await dailyMarketGate(deps.pool, run.target_date, deps.now?.() ?? new Date());
    if (gate.action === "skip") return { status: "success", log: `${gate.reason}，无需执行行情更新或数据卷导出。` };
    if (gate.action === "reject") throw new NonRetryableJobError(gate.reason);
    dailyMode = gate.mode;
  }
  // 只锁这条管道实际会改写的表组：跨域的两条数据任务可以真正并行，同域仍串行。
  return withMarketMutationLock(deps.pool, datasourceWriteDomains(config.pipeline), async (lockedClient) => {
    // 拿到 catalog 域锁后再正向确认派发权限：未获许可一律零供应商调用、零成分写入。
    if (guard && (await guard(lockedClient)) !== "allowed") {
      return {
        status: "failed",
        log: "等锁续领派发校验未通过：本次未调用供应商、未写成分。",
        dataGaps: [],
      };
    }
    const artifacts: unknown[] = [];
    let result: JobExecutionResult;
    if (config.pipeline === "daily_market_update") {
      const scope = await resolveDailyUpdateScope(deps.pool, run.target_date, dailyMode!, {
        fullMarket: deps.dailyFullMarket !== false,
      });
      const summary = deps.dailyUpdate
        ? await deps.dailyUpdate(scope, run.id)
        : await dailyMarketUpdate(deps.pool, scope, { jobRunId: run.id });
      const gaps = summary.gaps ?? [];
      result = {
        status: batchStatus(gaps, summary.snapshotRows + summary.futuresRows + summary.minute30Rows),
        log:
          `行情更新完成：日线/快照 ${summary.snapshotRows} 行，期货 ${summary.futuresRows} 行，` +
          `30分钟 ${summary.minute30Rows} 行，缺口 ${gaps.length} 项。`,
        dataGaps: gaps,
      };
    } else if (config.pipeline === "futures_daily_sync") {
      const { syncFuturesDaily } = await import("../datasource/futures-service.js");
      const summary = await syncFuturesDaily(deps.pool, run.target_date);
      if (summary.status === "failed") throw new Error("期货核心行情全部缺失或失败；详见逐品种覆盖清单，未标记成功");
      result = {
        status: summary.status === "success" ? "success" : "partial",
        log: `期货日更：${summary.products.length} 品种，覆盖状态 ${summary.status}；详见期货覆盖清单。`,
        dataGaps: summary.products.flatMap((row) => row.gaps),
      };
    } else if (config.pipeline === "commodity_copper_sync") {
      const summary = deps.commodityCopperSync
        ? await deps.commodityCopperSync(run.target_date, run.id)
        : await syncShfeFuturesDaily(deps.pool, run.target_date, "CU", { jobRunId: run.id });
      result = {
        status: summary.gaps.length > 0 ? "partial" : "success",
        log: `铜期货同步完成：真实合约 ${summary.contractCount} 个，主力 ${summary.mainContractCode ?? "无"}，缺口 ${summary.gaps.length}。`,
        artifacts: [{ kind: "market_fetch_run", id: summary.fetchRunId }],
        dataGaps: summary.gaps,
      };
    } else if (config.pipeline === "commodity_copper_inventory_sync") {
      const calendar = await deps.pool.query<{ report_date: string | null }>(
        `SELECT max(trade_date)::text AS report_date
           FROM market_trading_day
          WHERE is_open AND trade_date BETWEEN date_trunc('week', $1::date)::date AND $1::date`,
        [run.target_date],
      );
      const reportDate = calendar.rows[0]?.report_date ?? null;
      if (!reportDate) {
        result = { status: "success", log: `目标周 ${run.target_date} 无交易日，无需同步铜库存周报。` };
      } else {
        const summary = deps.commodityCopperInventorySync
          ? await deps.commodityCopperInventorySync(reportDate, run.id)
          : await syncShfeCopperWeeklyInventory(deps.pool, reportDate, { jobRunId: run.id });
        result = {
          status: summary.gaps.length > 0 ? "partial" : "success",
          log: `铜库存周报同步完成：报告日 ${summary.reportDate}，本周 ${summary.inventory} 吨，上周 ${summary.previousInventory} 吨，缺口 ${summary.gaps.length}。`,
          artifacts: [{ kind: "market_fetch_run", id: summary.fetchRunId }],
          dataGaps: summary.gaps,
        };
      }
    } else if (config.pipeline === "commodity_copper_macro_sync") {
      const summary = deps.commodityCopperMacroSync
        ? await deps.commodityCopperMacroSync(run.target_date, run.id)
        : await syncCopperMacroFactors(deps.pool, run.target_date, { jobRunId: run.id, now: deps.now?.() });
      const skipReasons = [...new Set(summary.skipped.map((item) => item.reason))];
      result = {
        status: summary.gaps.length > 0 ? "partial" : "success",
        log: `铜宏观因子同步完成：写入 ${summary.rowsWritten} 条，更新序列 ${summary.seriesUpdated.length} 个，上游最新期 ${summary.upstreamLatestPeriod ?? "无"}，跳过 ${summary.skipped.length} 期${skipReasons.length ? `（${skipReasons.join("；")}）` : ""}，缺口 ${summary.gaps.length}。`,
        artifacts: [{ kind: "market_fetch_run", id: summary.fetchRunId }],
        dataGaps: summary.gaps,
      };
    } else if (config.pipeline === "market_catalog_sync") {
      const summary = deps.catalogSync
        ? await deps.catalogSync(run.id)
        : await syncMarketCatalog(deps.pool, { jobRunId: run.id });
      const t = summary.timing;
      const timingText = t
        ? `阶段耗时：板块 ${t.boards.ms}ms/调用 ${t.boards.hithinkCalls}、标的 ${t.tickers.ms}ms/调用（页）${t.tickers.hithinkCalls}、` +
          `交易日 ${t.tradingDays.ms}ms/调用 ${t.tradingDays.hithinkCalls}、交易所日历 ${t.calendar.ms}ms、写库事务 ${t.write.ms}ms；` +
          `扶摇调用共 ${summary.hithinkCalls ?? 0} 次、退避 ${summary.backoffs ?? 0} 次。`
        : "";
      result = {
        status: summary.calendarGaps.length > 0 ? "partial" : "success",
        log:
          `市场目录同步完成：标的 ${summary.tickerCount}、板块 ${summary.boardCount}、交易日 ${summary.tradingDayCount}、交易所月度日历 ${summary.calendarMonthCount} 个月。` +
          timingText,
        artifacts: [
          ...summary.fetchRunIds.map((id) => ({ kind: "market_fetch_run", id })),
          ...(t ? [{ kind: "catalog_timing", stages: t,
            hithink_calls: summary.hithinkCalls ?? 0, backoffs: summary.backoffs ?? 0 }] : []),
        ],
        dataGaps: summary.calendarGaps,
      };
    } else if (config.pipeline === "board_membership_sync") {
      const summary = deps.boardMembershipSync
        ? await deps.boardMembershipSync(run.target_date, run.id)
        : await syncAllBoardMemberships(deps.pool, run.target_date, { jobRunId: run.id });
      const memberCount = summary.completed.reduce((sum, item) => sum + item.memberCount, 0);
      const opened = summary.completed.reduce((sum, item) => sum + item.opened, 0);
      const closed = summary.completed.reduce((sum, item) => sum + item.closed, 0);
      result = {
        status: batchStatus(summary.gaps, summary.completed.length),
        log: `板块成分同步完成：板块 ${summary.completed.length}、成分 ${memberCount}、新增 ${opened}、关闭 ${closed}、缺口 ${summary.gaps.length}。`,
        dataGaps: summary.gaps,
      };
    } else if (config.pipeline === "full_market_indicator_refresh") {
      const queued = await enqueueFullMarketIndicatorRefresh(deps.pool);
      const backlog = await pendingIndicatorBacklog(deps.pool);
      result = {
        status: "success",
        log: `全市场指标重算已入队：本次 ${queued} 只标的，当前待算队列 ${backlog} 条，由指标工作器分批重算；入队不等于算完。`,
        artifacts: [{ kind: "indicator_backlog", queued, pending: backlog }],
      };
    } else {
      const summary = deps.marketStructureSync
        ? await deps.marketStructureSync(run.target_date, run.id)
        : await syncDailyMarketStructure(deps.pool, run.target_date, { jobRunId: run.id });
      const rows = summary.datasets.reduce((sum, dataset) => sum + dataset.rows, 0);
      result = {
        status: summary.gaps.length > 0 ? "partial" : "success",
        log: `市场结构同步完成：数据集 ${summary.datasets.length}、记录 ${rows}、缺口 ${summary.gaps.length}。`,
        artifacts: summary.datasets.map((dataset) => ({
          kind: "market_special_sync_run",
          id: dataset.runId,
          dataset: dataset.dataset,
          status: dataset.status,
        })),
        dataGaps: summary.gaps,
      };
    }
    if (config.export_volume) {
      const volume = deps.volumeExport
        ? await deps.volumeExport()
        : await exportVolume(deps.pool, deps.databaseUrl, { kind: "scheduled" });
      artifacts.push({
        kind: "volume_snapshot",
        path: path.relative(PROJECT_ROOT, volume.dumpPath),
        manifest_path: path.relative(PROJECT_ROOT, volume.manifestPath),
      });
    }
    return {
      ...result,
      artifacts: [...(result.artifacts ?? []), ...artifacts],
    };
  });
}

const RUN_RETURNING = `id::text, job_id::text, prompt_revision_id::text,
  session_id::text, account_id::text, strategy_change_seq::text, strategy_snapshot_hash,
  target_date::text, trigger_kind, scheduled_for, status, attempt_count, next_retry_at,
  log, artifacts, data_gaps, result_md, started_at, finished_at, created_at`;

/** UPDATE ... FROM 里 job_run 与 job_definition 都有 id，RETURNING 必须带表别名。 */
const RUN_RETURNING_QUALIFIED = RUN_RETURNING
  .split(",")
  .map((column) => `r.${column.trim()}`)
  .join(", ");

/** 该运行是否由统一流水线接管；旧运行返回 null，仍走原链路。 */
async function pipelineProtocolOf(pool: pg.Pool, id: string): Promise<string | null> {
  const { rows } = await pool.query<{ pipeline_protocol: string | null }>(
    "SELECT pipeline_protocol FROM job_run WHERE id = $1::bigint", [id]);
  return rows[0]?.pipeline_protocol ?? null;
}

/**
 * 领取后交给统一流水线执行。域 Handler 未注册时不重试、不通知，直接如实失败，
 * 避免一条注定跑不动的运行反复占槽。
 */
async function executePipelineRun(deps: RunnerDeps, runId: string, started: Date): Promise<JobRunRow | null> {
  // 一个运行同时只有一个执行者：取不到运行锁就直接放弃这次领取，不改任何状态。
  // 锁随连接断开自动释放，恢复者据此判断失主；活但慢的运行仍持锁，不会被误收。
  const lock = await tryLockAnalysisRun(deps.pool, runId);
  if (!lock) return null;
  try {
    return await claimAndRunPipeline(deps, runId, started);
  } finally {
    await lock.release();
  }
}

async function claimAndRunPipeline(
  deps: RunnerDeps, runId: string, started: Date,
): Promise<JobRunRow | null> {
  const run = await claimRun(deps.pool, runId, started);
  if (!run) return null;
  return runClaimedPipeline(deps, run, started);
}

/** 已经原子领取之后的执行：常规调度与受控手工入口共用这一份，不另起第二套执行。 */
async function runClaimedPipeline(
  deps: RunnerDeps, run: JobRunRow, started: Date,
): Promise<JobRunRow | null> {
  const detail = await findJobRunById(deps.pool, run.id);
  if (!detail) return (await failOrRetry(deps, run, new Error("作业运行记录或定义不存在"), started)).run;
  const domain = domainOfJobCode(detail.job.code);
  // 执行/恢复都按运行入队时绑定的协议选 Handler，不以 snapshot_id 或当前配置猜。
  const protocol = await pipelineProtocolOf(deps.pool, run.id) ?? ANALYSIS_PIPELINE_SCHEMA;
  const handler = domain ? resolveAnalysisHandler(deps.pool, domain, protocol) : null;
  if (!handler) {
    await deps.pool.query(
      `UPDATE job_run SET status = 'failed', finished_at = $2::timestamptz,
              log = left($3, 100000) WHERE id = $1::bigint`,
      [run.id, started.toISOString(),
        `任务 ${detail.job.code} 未注册统一流水线 Handler（domain=${domain ?? "unknown"}），本次未执行`],
    );
    return (await findJobRunById(deps.pool, run.id)) ?? run;
  }
  await executeAnalysisPipeline(deps.pool, {
    handler, runId: run.id, attempt: Number(run.attempt_count), now: deps.now,
  });
  return (await findJobRunById(deps.pool, run.id)) ?? run;
}

/** 受控手工入口只放 M/S 两个分析任务；其它任务码一律不领取。 */
export const MANUAL_RUN_JOB_CODES = ["market_postclose_expectation", "workbench_sector_analysis"] as const;

export interface ManualRunClaimInput {
  runId: string;
  /** 调用方看到的尝试号：领取后必须正好是这个数加一，防止重复执行同一代次。 */
  expectedAttempt: number;
}

/**
 * 受控手工领取：把"只跑这一条获准运行"的条件放进同一条 UPDATE，
 * 任一条件不满足就不领取、零执行（模型与采集都不会被触发）。
 * 常规调度仍走 claimRun，这里的条件不参与定时领取。
 */
export async function claimManualAnalysisRun(
  pool: Pick<pg.Pool, "query">, input: ManualRunClaimInput, now: Date,
): Promise<JobRunRow | null> {
  const { rows } = await pool.query<JobRunRow>(
    `UPDATE job_run r
        SET status = 'running', attempt_count = r.attempt_count + 1,
            next_retry_at = NULL, started_at = COALESCE(r.started_at, $3), finished_at = NULL
       FROM job_definition d
      WHERE r.id = $1::bigint AND r.job_id = d.id
        AND r.status = 'queued'
        AND (r.next_retry_at IS NULL OR r.next_retry_at <= $3::timestamptz)
        AND r.attempt_count = $2::int
        AND r.pipeline_protocol = ANY($4::text[])
        AND r.trigger_kind = 'manual'
        AND r.side_effect_policy = 'none'
        AND r.formal = false
        AND r.scheduled_for IS NULL
        AND d.code = ANY($5::text[])
      RETURNING ${RUN_RETURNING_QUALIFIED}`,
    [input.runId, input.expectedAttempt, now.toISOString(),
      [ANALYSIS_PIPELINE_SCHEMA, ANALYSIS_EVIDENCE_SCHEMA], [...MANUAL_RUN_JOB_CODES]],
  );
  return rows[0] ?? null;
}

/**
 * 受控单次执行：锁这条运行 → 按授权条件原子领取 → 执行统一流水线。
 * 领取失败（已被别人领走、尝试号不符、不是获准的 manual/none/非正式运行）直接返回 null，
 * 调用方据此报"零执行"，不会退化成任何"先到先跑"。
 */
export async function executeManualAnalysisRun(
  deps: RunnerDeps, input: ManualRunClaimInput,
): Promise<{ status: JobRunRow["status"] | null; claimed: boolean }> {
  const started = deps.now?.() ?? new Date();
  if (!(await ownedRunnable(deps, input.runId))) return { status: null, claimed: false };
  const lock = await tryLockAnalysisRun(deps.pool, input.runId);
  if (!lock) return { status: null, claimed: false };
  try {
    const run = await claimManualAnalysisRun(deps.pool, input, started);
    if (!run) return { status: null, claimed: false };
    const result = await runClaimedPipeline(deps, run, started);
    return { status: (result?.status ?? null) as JobRunRow["status"] | null, claimed: true };
  } finally {
    await lock.release();
  }
}

/**
 * 本次实际取得执行权的身份：每次领取 +1，写回都带它做原子代次校验。
 * 中断恢复只是重新入队，下一次领取会再 +1，所以同一身份不会被复用。
 */
export function claimSeqOf(artifacts: unknown): number {
  const first = Array.isArray(artifacts) ? (artifacts[0] as Record<string, unknown> | null) : null;
  const value = Number(first?.claim_seq ?? 0);
  return Number.isFinite(value) ? value : 0;
}

/**
 * 领取时把 claim_seq 原子 +1，并清掉「当前等待」标记：
 * 取得执行权后就不再是排队等待；每次实际取得执行权都换新身份，旧回包写不进来。
 * artifacts 为空数组时先补一个槽位。
 */
function bumpClaimSeqSql(): string {
  return `jsonb_set(
    jsonb_set(
      CASE WHEN coalesce(artifacts, '[]'::jsonb) = '[]'::jsonb THEN '[{}]'::jsonb ELSE artifacts END,
      '{0,claim_seq}', to_jsonb(coalesce((artifacts -> 0 ->> 'claim_seq')::int, 0) + 1)),
    '{0,lock_wait_active}', 'false'::jsonb)`;
}

/**
 * 领取的原子代次校验条件（调用处自带 AND，这里不能重复带）。
 * 其它任务的运行没有 claim_seq，按 0 处理时条件恒真，行为与改动前一致。
 */
function sameClaimSql(param: number): string {
  return `coalesce((artifacts -> 0 ->> 'claim_seq')::int, 0) = $${param}::int`;
}



/** 当前是否「正在等待写域」；历史等待审计字段仍在，但 active 已清。 */
export function lockWaitActiveOf(artifacts: unknown): boolean {
  const first = Array.isArray(artifacts) ? (artifacts[0] as Record<string, unknown> | null) : null;
  return first?.lock_wait_active === true || first?.lock_wait_active === "true";
}

async function claimRun(pool: pg.Pool, id: string, now: Date): Promise<JobRunRow | null> {
  const result = await pool.query<JobRunRow>(
    `UPDATE job_run
        SET status = 'running', attempt_count = attempt_count + 1,
            next_retry_at = NULL, started_at = COALESCE(started_at, $2), finished_at = NULL
      WHERE id = $1 AND status = 'queued'
        AND (next_retry_at IS NULL OR next_retry_at <= $2)
        -- 普通领取不能绕到「当前正在等待写域」的行：那条只能走等待再领取。
        AND ${LOCK_WAIT_ACTIVE_SQL} <> 'true'
      RETURNING ${RUN_RETURNING}`,
    [id, now],
  );
  return result.rows[0] ?? null;
}

/**
 * 分支产物与单次任务 envelope 分开保存：续跑要读回已成功的分支槽，
 * 不能被本次 envelope 覆盖成只剩一条任务记录。
 * 必须按库里当前值合并：分支槽是执行器在本次运行中写进去的，认领时的快照里没有。
 */
function mergedArtifactsSql(nextParam: number): string {
  return `(
  SELECT coalesce(jsonb_agg(elem ORDER BY seq), '[]'::jsonb)
    FROM (
      -- 分支槽与板块证据账都是执行过程中写进去的，终态合并必须保留，不能只剩本次 envelope
      SELECT elem, 0 AS seq FROM jsonb_array_elements(artifacts) elem
       WHERE elem->>'kind' IN ('agent_branches', 'sector_evidence')
      UNION ALL
      SELECT elem, 1 AS seq FROM jsonb_array_elements($${nextParam}::jsonb) elem
       WHERE coalesce(elem->>'kind', '') NOT IN ('market_facts_pack', 'market_messages')
      UNION ALL
      SELECT elem, 2 AS seq FROM jsonb_array_elements(artifacts) elem
       WHERE elem->>'kind' IN ('market_facts_pack', 'market_messages')
    ) merged
)`;
}

/** 本轮是否已有提交回执：有回执说明模型已经引用过证据，facts 不能再换。 */
async function runHasReceipts(pool: pg.Pool, runId: string): Promise<boolean> {
  const { rows } = await pool.query<{ n: string }>(
    "SELECT count(*)::text AS n FROM task_submission WHERE run_id = $1::bigint", [runId]);
  return Number(rows[0]?.n ?? 0) > 0;
}

/**
 * 终态保留本次执行的审计：执行身份、真实失败次数、等待审计（次数/首次/截止）。
 * 等待标记只保留历史，不再标记为「当前等待」。
 */
function carryRunAudit(runArtifacts: unknown, next: unknown[]): unknown[] {
  const first = Array.isArray(runArtifacts) ? runArtifacts[0] as Record<string, unknown> | null : null;
  if (!first) return next;
  const keys = ["claim_seq", "failure_attempts", "lock_wait_domain", "lock_wait_attempts",
    "lock_wait_first_at", "lock_wait_deadline"] as const;
  const picked = keys.filter((key) => first[key] !== undefined);
  if (picked.length === 0) return next;
  const list = [...next];
  const head = (list[0] ?? {}) as Record<string, unknown>;
  const merged: Record<string, unknown> = { ...head };
  for (const key of picked) merged[key] = first[key];
  if ("lock_wait_deadline" in first) merged.lock_wait_active = false;
  list[0] = merged;
  return list;
}

async function finishRun(
  pool: pg.Pool,
  run: JobRunRow,
  result: JobExecutionResult,
  now: Date,
): Promise<JobRunRow | null> {
  const appended = trimLog(run.log + logLine(`第 ${run.attempt_count} 次尝试：${result.log}`, now));
  // 终态回写同样核执行身份：身份已变说明这条运行已被别人接手，不能再写终态。
  const artifacts = carryRunAudit(run.artifacts, result.artifacts ?? []);
  const updated = await pool.query<JobRunRow>(
    `UPDATE job_run SET status = $2, log = $3, artifacts = ${mergedArtifactsSql(4)}, data_gaps = $5,
            result_md = $6, finished_at = $7, next_retry_at = NULL
      WHERE id = $1 AND status = 'running' AND ${sameClaimSql(8)}
      RETURNING ${RUN_RETURNING}`,
    [
      run.id,
      result.status,
      appended,
      JSON.stringify(artifacts),
      JSON.stringify(result.dataGaps ?? []),
      result.resultMd ?? null,
      now,
      claimSeqOf(run.artifacts),
    ],
  );
  return updated.rows[0] ?? null;
}


/**
 * 数据侧发布就绪的统一出口：已注册工作台任务与通用数据管道落终态后都走这里。
 * 只在真的落了数据（success/partial）时发布；发布失败只记日志，不改任务终态。
 */
async function publishReadinessAfterRun(
  deps: RunnerDeps,
  code: string,
  run: JobRunRow,
  status: JobExecutionResult["status"],
): Promise<void> {
  if (status !== "success" && status !== "partial") return;
  try {
    const { publishMarketReadiness } = await import("../modules/workbench/tasks.js");
    await publishMarketReadiness(deps.pool, {
      date: run.target_date, sourceRunId: run.id, publishedBy: code,
    });
  } catch (error) {
    console.error(`[readiness] ${code} 就绪发布失败：${(error as Error).message}`);
  }
}

/** 历史目标日的手动补跑：宽限窗对它没有意义，按回放处理。 */
function isHistoricalManual(run: JobRunRow, now: Date): boolean {
  return run.trigger_kind === "manual" && run.target_date < shanghaiDate(now);
}

/** 只有“已排程的板块成分”等目录写域争用走等待：原运行号、目标日与代次都保留。 */
export const CATALOG_LOCK_WAIT_TASK_CODES = new Set(["data_board_membership"]);
/** 等待截止固定绑定原计划目标日：过了这个点就明确报阻塞超期，不随时钟顺延。 */
export const CATALOG_LOCK_WAIT_DEADLINE_CLOCK = "08:30";
export const CATALOG_LOCK_WAIT_INTERVAL_MS = 5 * 60_000;

export interface CatalogLockWaitPlan {
  domain: "catalog";
  attempt: number;
  firstWaitAt: string;
  deadline: string;
  nextRetry: Date | null;
  expired: boolean;
}

/**
 * 目录写域占用是否应转成“有截止的排队等待”。
 * 只认已排程的目录相关任务 + 明确的 MarketDatabaseBusyError(catalog)；
 * 供应商/数据库/校验错误一律走原失败策略，不在这里吞掉。
 */
export function planCatalogLockWait(
  run: Pick<JobRunRow, "target_date" | "trigger_kind" | "artifacts">,
  error: unknown,
  now: Date,
  code: string,
  retryDelayMs = CATALOG_LOCK_WAIT_INTERVAL_MS,
): CatalogLockWaitPlan | null {
  if (!CATALOG_LOCK_WAIT_TASK_CODES.has(code)) return null;
  if (run.trigger_kind !== "cron") return null;
  if (!(error instanceof MarketDatabaseBusyError) || error.domain !== "catalog") return null;
  const first = Array.isArray(run.artifacts) ? (run.artifacts[0] as Record<string, unknown> | null) : null;
  const previous = typeof first?.lock_wait_attempts === "number" ? first.lock_wait_attempts : 0;
  const firstWaitAt = typeof first?.lock_wait_first_at === "string" ? first.lock_wait_first_at : now.toISOString();
  const deadline = new Date(`${run.target_date}T${CATALOG_LOCK_WAIT_DEADLINE_CLOCK}:00+08:00`);
  const attempt = previous + 1;
  const base = { domain: "catalog" as const, attempt, firstWaitAt, deadline: deadline.toISOString() };
  // 真正到 08:30 才终止；窗内最后一次排队就排到截止点，不提前判超期。
  if (now.getTime() >= deadline.getTime()) return { ...base, nextRetry: null, expired: true };
  const next = new Date(Math.min(now.getTime() + retryDelayMs, deadline.getTime()));
  return { ...base, nextRetry: next, expired: false };
}

function withLockWaitMarker(artifacts: unknown, plan: CatalogLockWaitPlan): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const first = (list[0] ?? {}) as Record<string, unknown>;
  list[0] = {
    ...first,
    lock_wait_domain: plan.domain,
    lock_wait_attempts: plan.attempt,
    lock_wait_first_at: plan.firstWaitAt,
    lock_wait_deadline: plan.deadline,
    // 只有本次等待才是「当前等待」；领取、真实失败、终态都会把它清掉。
    lock_wait_active: !plan.expired,
  };
  return list;
}

/** 真实失败/终态：清掉「当前等待」标记，保留历史等待审计（次数、首次、截止）。 */
function withLockWaitCleared(artifacts: unknown): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const first = (list[0] ?? {}) as Record<string, unknown>;
  if (!("lock_wait_deadline" in first)) return list;
  list[0] = { ...first, lock_wait_active: false };
  return list;
}

/** 产物里的占锁等待次数：与真实执行失败分开计数，等待不占用 attempt_count 的失败额度。 */
export function lockWaitAttemptsOf(artifacts: unknown): number {
  const first = Array.isArray(artifacts) ? (artifacts[0] as Record<string, unknown> | null) : null;
  const value = first?.lock_wait_attempts;
  return typeof value === "number" && Number.isFinite(value) ? value : 0;
}

/** 当前等待的标记：只有它为 true 才算「正在等写域」，历史 deadline 只作审计。 */
const LOCK_WAIT_ACTIVE_SQL = "coalesce(artifacts -> 0 ->> 'lock_wait_active', 'false')";

export interface CatalogLockWaitState {
  /** 领取时的领取代次；等待期间不递增，也不允许回退。 */
  attempt: number;
  /** 本次取得执行权的身份，所有回写都要核它。 */
  claimSeq: number;
  /** 已记录的等待次数（审计用）。 */
  waits: number;
  firstWaitAt: string;
  deadline: Date;
  log: string;
}

function lockWaitStateFrom(
  row: { attempt_count: number; log: string | null; artifacts: unknown },
  deadline: Date,
): CatalogLockWaitState {
  const first = Array.isArray(row.artifacts) ? row.artifacts[0] as Record<string, unknown> | null : null;
  return {
    attempt: Number(row.attempt_count),
    claimSeq: claimSeqOf(row.artifacts),
    waits: lockWaitAttemptsOf(row.artifacts),
    firstWaitAt: typeof first?.lock_wait_first_at === "string" ? first.lock_wait_first_at : deadline.toISOString(),
    deadline,
    log: row.log ?? "",
  };
}

/** 已经实际取得执行权的等待行（取数前再核截止用）。 */
function lockWaitStateOfRun(run: JobRunRow): CatalogLockWaitState | null {
  const first = Array.isArray(run.artifacts) ? run.artifacts[0] as Record<string, unknown> | null : null;
  const deadline = typeof first?.lock_wait_deadline === "string" ? new Date(first.lock_wait_deadline) : null;
  if (!deadline || Number.isNaN(deadline.getTime())) return null;
  return lockWaitStateFrom(run, deadline);
}

export type CatalogLockWaitClaimKind = "normal" | "lock_wait_resume" | "expired" | "none";

export interface CatalogLockWaitClaim {
  run: JobRunRow | null;
  /** 本次领取的类型：普通领取 / 等锁续领 / 超期收敛 / 没领到。 */
  kind: CatalogLockWaitClaimKind;
}

/**
 * 目录等待类任务的唯一领取入口（短事务）：
 * 先锁目标行，再按库内实际墙钟决定「等锁续领」还是「超期收敛」，然后立即提交释放行锁；
 * 行锁绝不跨供应商调用或成分写入。
 * - 只有 cron 且当前处于等待的行才走续领（不递增 attempt_count，尊重迁移 0235 的 0..2）；
 * - 手工运行与普通排队行走普通领取，照常递增 attempt_count；
 * - 领取类型显式返回，不从保留的审计字段反推。
 */
export async function claimCatalogLockWaitTask(pool: pg.Pool, runId: string): Promise<CatalogLockWaitClaim> {
  const client = await pool.connect();
  try {
    await client.query("BEGIN");
    // 先锁目标行；截止判定一律交给后面 UPDATE 里的 clock_timestamp()，
    // 不依赖这条 SELECT 的时钟求值顺序，也不把它的时间当作更新时刻。
    const { rows } = await client.query<{
      status: string; attempt_count: number; log: string | null; artifacts: unknown;
      trigger_kind: string;
    }>(
      `SELECT status, attempt_count, log, artifacts, trigger_kind
         FROM job_run WHERE id = $1::bigint FOR UPDATE`,
      [runId]);
    const row = rows[0];
    if (!row || row.status !== "queued") {
      await client.query("COMMIT");
      return { run: null, kind: "none" };
    }
    const first = Array.isArray(row.artifacts) ? row.artifacts[0] as Record<string, unknown> | null : null;
    const deadline = typeof first?.lock_wait_deadline === "string" ? new Date(first.lock_wait_deadline) : null;
    const attempt = Number(row.attempt_count);
    const claim = claimSeqOf(row.artifacts);
    const lockWaitResume = row.trigger_kind === "cron" && lockWaitActiveOf(row.artifacts);

    if (lockWaitResume) {
      // 续领 UPDATE 自带库内墙钟条件；读到 08:29:59、更新时已 08:30:00 也不会误领。
      const resumed = await client.query<JobRunRow>(
        `UPDATE job_run
            SET status = 'running', next_retry_at = NULL, finished_at = NULL,
                artifacts = ${bumpClaimSeqSql()}
          WHERE id = $1::bigint AND status = 'queued'
            AND attempt_count = $2::int AND ${sameClaimSql(3)}
            AND ${LOCK_WAIT_ACTIVE_SQL} = 'true'
            AND (next_retry_at IS NULL OR next_retry_at <= clock_timestamp())
            AND (artifacts -> 0 ->> 'lock_wait_deadline')::timestamptz > clock_timestamp()
          RETURNING ${RUN_RETURNING}`,
        [runId, attempt, claim],
      );
      if (resumed.rows[0]) {
        await client.query("COMMIT");
        return { run: resumed.rows[0], kind: "lock_wait_resume" };
      }
      // 零行：可能已到截止，也可能还没到 next_retry_at。同一事务、同一代次再走一次超期条件更新，
      // 真到截止才会写成；没到点仍是 none，不误报。
      const state = deadline && !Number.isNaN(deadline.getTime())
        ? lockWaitStateFrom(row, deadline)
        : null;
      const expired = state ? await expireCatalogLockWait(client, runId, state, "queued") : null;
      await client.query("COMMIT");
      return { run: expired, kind: expired ? "expired" : "none" };
    }

    // 旧协议 attempt_count 上限是 2：不在这里递增到 3，卡住的排队行留给失败收敛处理。
    if (attempt >= 2) {
      await client.query("COMMIT");
      return { run: null, kind: "none" };
    }
    const claimed = await client.query<JobRunRow>(
      `UPDATE job_run
          SET status = 'running', attempt_count = attempt_count + 1,
              next_retry_at = NULL, finished_at = NULL,
              started_at = COALESCE(started_at, clock_timestamp()),
              artifacts = ${bumpClaimSeqSql()}
        WHERE id = $1::bigint AND status = 'queued'
          AND (next_retry_at IS NULL OR next_retry_at <= clock_timestamp())
          AND attempt_count = $2::int AND ${sameClaimSql(3)}
          AND ${LOCK_WAIT_ACTIVE_SQL} <> 'true'
        RETURNING ${RUN_RETURNING}`,
      [runId, attempt, claim],
    );
    await client.query("COMMIT");
    return { run: claimed.rows[0] ?? null, kind: claimed.rows[0] ? "normal" : "none" };
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
}

/**
 * 等待超期收敛：只写「仍是这一身份」的行（排队或已取得执行权），零采集、不占失败额度。
 * 是否过截止由库内实际墙钟判定；写回清掉「当前等待」标记，历史审计保留。
 * 从排队行收敛时还必须保证它仍处于当前等待，避免把别人刚领走的行改掉。
 * 可传 pool（短连接）或已持有行锁的 client（同一事务内）。
 */
export async function expireCatalogLockWait(
  pool: Pick<pg.Pool, "query">,
  runId: string,
  state: CatalogLockWaitState,
  expect: "queued" | "running" = "queued",
): Promise<JobRunRow | null> {
  const deadline = state.deadline.toISOString();
  const message = `等待写域超期：catalog 自 ${state.firstWaitAt} 起被占用，共等待 ${state.waits} 次，截止 ${deadline}，本次未执行`;
  const appended = trimLog(state.log + logLine(message));
  const { rows } = await pool.query<JobRunRow>(
    `UPDATE job_run
        SET status = 'failed', log = $2, next_retry_at = NULL, finished_at = clock_timestamp(),
            artifacts = jsonb_set(artifacts, '{0,lock_wait_active}', 'false'::jsonb)
      WHERE id = $1::bigint AND status = $5::text
        AND attempt_count = $3::int AND ${sameClaimSql(4)}
        AND (artifacts -> 0 ->> 'lock_wait_deadline')::timestamptz <= clock_timestamp()
        ${expect === "queued" ? `AND ${LOCK_WAIT_ACTIVE_SQL} = 'true'` : ""}
      RETURNING ${RUN_RETURNING}`,
    [runId, appended, state.attempt, state.claimSeq, expect],
  );
  return rows[0] ?? null;
}

/**
 * 等锁续领的实际派发校验：必须在拿到 catalog 域锁之后、调用成分同步之前执行。
 * 只有「同一原号 + 仍在 running + 同一 claim_seq + 未过 DB 墙钟截止」才放行；
 * 无权限时零供应商调用、零成分写入。超期只收敛仍属本代的行。
 */
export async function confirmCatalogDispatch(
  pool: Pick<pg.Pool, "query">,
  run: JobRunRow,
): Promise<"allowed" | "expired" | "lost"> {
  const { rows } = await pool.query<{ status: string; seq: string | number; passed: boolean | null }>(
    `SELECT status, coalesce((artifacts -> 0 ->> 'claim_seq')::int, 0) AS seq,
            (artifacts -> 0 ->> 'lock_wait_deadline')::timestamptz <= clock_timestamp() AS passed
       FROM job_run WHERE id = $1::bigint`,
    [run.id]);
  const row = rows[0];
  const mine = claimSeqOf(run.artifacts);
  // 只有「同一原号 + 仍在 running」才谈派发；其它一律按失权处理。
  if (!row || row.status !== "running" || Number(row.seq) !== mine) return "lost";
  // 截止读不到（NULL）不能当成未到点：拒绝派发。
  if (row.passed !== true && row.passed !== false) return "lost";
  if (row.passed === false) return "allowed";
  // 已过截止：只有超期更新真的写成（RETURNING 有行）才算 expired，否则按失权。
  const state = lockWaitStateOfRun(run);
  if (!state) return "lost";
  const expired = await expireCatalogLockWait(pool, run.id, state, "running");
  return expired ? "expired" : "lost";
}

export interface FailOrRetryOutcome {
  /** 写入后的行；没写进去时是库里当前状态。 */
  run: JobRunRow | null;
  /** 本次是否真的把状态写进去了；false 时调用方不得冒发就绪或通知。 */
  applied: boolean;
  /** true = 只是争锁排队等待（queued），不是终态失败，不触发终态告警。 */
  lockWaitRequeued: boolean;
}

export async function failOrRetry(
  deps: RunnerDeps,
  run: JobRunRow,
  error: unknown,
  now: Date,
  code = "",
): Promise<FailOrRetryOutcome> {
  // 目录写域争用：有截止的排队等待，不占执行失败额度、不阻塞 worker、不动锁。
  const lockWait = planCatalogLockWait(run, error, now, code);
  if (lockWait) {
    const message = lockWait.expired
      ? `等待写域超期：catalog 自 ${lockWait.firstWaitAt} 起被占用，共等待 ${lockWait.attempt} 次，截止 ${lockWait.deadline}，本次未执行`
      : `第 ${lockWait.attempt} 次等待 catalog 写域：当前被其它市场数据作业占用，${lockWait.nextRetry!.toISOString()} 再领取，截止 ${lockWait.deadline}；未消耗执行失败额度`;
    const appended = trimLog(run.log + logLine(message, now));
    // 原子写只认「仍是本次取得执行权的那一代」：attempt_count 单调不变，身份用 claim_seq。
    // 这里一律不改 attempt_count：等待不占真实失败额度；迟到的旧回包写不进去，不覆盖新领取。
    const updated = await deps.pool.query<JobRunRow>(
      `UPDATE job_run SET status = $2, log = $3, next_retry_at = $4::timestamptz,
              finished_at = CASE WHEN $2 = 'failed' THEN $5::timestamptz ELSE NULL END,
              artifacts = $6::jsonb
        WHERE id = $1 AND status = 'running' AND attempt_count = $7::int
          AND ${sameClaimSql(8)}
        RETURNING ${RUN_RETURNING}`,
      [
        run.id, lockWait.expired ? "failed" : "queued", appended, lockWait.nextRetry, now,
        JSON.stringify(withLockWaitMarker(run.artifacts, lockWait)),
        run.attempt_count, claimSeqOf(run.artifacts),
      ],
    );
    if (updated.rows[0]) {
      return {
        run: updated.rows[0], applied: true,
        lockWaitRequeued: updated.rows[0].status === "queued",
      };
    }
    // 没写进去说明这条运行已被别人按新身份领走：回读库里当前行，不覆盖新领取。
    return { run: (await findJobRunById(deps.pool, run.id)) ?? run, applied: false, lockWaitRequeued: false };
  }

  const nonRetryable = error instanceof NonRetryableJobError;
  // 每日复核类任务：异常重试与正常再领取共用同一套窗口 + 额度判定，
  // 不再单独按 attempt_count<2 排 5 分钟队列（那条路会绕过截止窗和失败上限）。
  const waitingTask = isRegisteredTaskCode(code) && WAITING_TASK_CODES.has(code);
  const counters: WaitingCounters = {
    waiting: waitingAttemptsOf(run.artifacts) + 1,
    failures: failureAttemptsOf(run.artifacts) + 1,
  };
  const historicalManual = isHistoricalManual(run, now);
  const sharedRetry = waitingTask && !nonRetryable
    ? projectedRetryAt(deps, run.target_date, code, now, counters, { historicalManual })
    : null;
  const retry = waitingTask ? sharedRetry !== null : !nonRetryable && run.attempt_count < 2;
  const message = (error as Error).message || String(error);
  const failureSuffix = retry
    ? waitingTask
      ? historicalManual ? "；历史目标日补跑按失败额度再领取一次" : "；按目标日窗口与额度再领取一次"
      : "；5 分钟后自动重试一次"
    : nonRetryable ? "；该错误不可重试"
      : waitingTask ? "；已到窗口截止或额度上限" : "；已达到重试上限";
  const appended = trimLog(
    run.log + logLine(`第 ${counters.failures} 次执行失败：${message}${failureSuffix}`, now),
  );
  const nextRetry = waitingTask
    ? sharedRetry
    : retry ? new Date(now.getTime() + (deps.retryDelayMs ?? DEFAULT_RETRY_DELAY_MS)) : null;
  const catalogWaitTask = CATALOG_LOCK_WAIT_TASK_CODES.has(code);
  const updated = await deps.pool.query<JobRunRow>(
    `UPDATE job_run SET status = $2, log = $3, next_retry_at = $4::timestamptz,
            finished_at = CASE WHEN $2 = 'failed' THEN $5::timestamptz ELSE NULL END,
            artifacts = ($6::jsonb || coalesce((SELECT jsonb_agg(e) FROM jsonb_array_elements(artifacts) e
              WHERE e->>'kind' IN ('market_facts_pack', 'market_messages')
                AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements($6::jsonb) n WHERE n->>'kind' = e->>'kind')), '[]'::jsonb)),
            attempt_count = CASE WHEN $7::boolean THEN 0 ELSE attempt_count END
      WHERE id = $1 AND status = 'running' AND ${sameClaimSql(8)}
      RETURNING ${RUN_RETURNING}`,
    [
      run.id, retry ? "queued" : "failed", appended, nextRetry, now,
      JSON.stringify(
        waitingTask ? withCounters(run.artifacts, counters)
          // 目录等待类任务：真实失败也把次数记下来，并清掉「当前等待」标记（审计字段保留），
          // 下一次领取才能走普通领取、照常消耗真实失败额度。
          : catalogWaitTask ? withLockWaitCleared(withFailureCounter(run.artifacts, counters.failures))
            : (run.artifacts ?? []),
      ),
      // 下发重试时清零领取计数：上限由产物的计数决定，
      // 否则 attempt_count 已到 2（CHECK 上限）会让下一次领取直接撞约束卡死。
      waitingTask && retry,
      claimSeqOf(run.artifacts),
    ],
  );
  if (updated.rows[0]) return { run: updated.rows[0], applied: true, lockWaitRequeued: false };
  return { run: (await findJobRunById(deps.pool, run.id)) ?? run, applied: false, lockWaitRequeued: false };
}

const DEFAULT_WAITING_RETRY_MS = 15 * 60_000;
const DEFAULT_WAITING_GRACE_HOURS = 6;
const DEFAULT_WAITING_MAX_ATTEMPTS = 8;
const DEFAULT_FAILURE_MAX_ATTEMPTS = 2;
/** 每日复核类任务：数据晚到/来源失败时可以再领取，直到目标日收盘宽限窗结束。 */
// 板块分析按分支续跑：失败分支需要按等待窗口再领取，不能一次 partial 就收敛。
const WAITING_TASK_CODES = new Set([
  "workbench_pool_review", "workbench_watch_daily", "workbench_sector_analysis",
  // 盘后大盘任务同样等数据：行情没就绪就只等待，不在缺数时产出"已完成"的结论
  "market_postclose_review", "market_postclose_expectation",
]);

/** 需要"就绪后重新冻结证据"的任务：每次再领取都按当前库里的事实重建冻结快照。 */
const REFREEZE_ON_RETRY = new Set([
  "market_postclose_review", "market_postclose_expectation", "workbench_sector_analysis",
]);

const TASK_STATUS_LABEL: Record<WorkbenchTaskStatus, string> = {
  success: "完成", partial: "部分完成", failed: "失败", waiting: "等待数据",
};

/** 目标日（Asia/Shanghai）次日的宽限截止时刻；过点就不再自动再领取。 */
export function waitingCutoff(targetDate: string, graceHours = DEFAULT_WAITING_GRACE_HOURS): Date {
  const startOfNextDay = Date.parse(`${targetDate}T00:00:00+08:00`) + 24 * 3600_000;
  return new Date(startOfNextDay + graceHours * 3600_000);
}

/**
 * 等待再领取的次数记在产物里，不占用 attempt_count：
 * job_run.attempt_count 的 CHECK 是 0..2（旧任务级失败重试上限），再领取若累加会顶穿约束、
 * 让运行卡在 queued。这里 attempt_count 只数真正的失败，等待次数单独计数。
 */
export function waitingAttemptsOf(artifacts: unknown): number {
  const first = Array.isArray(artifacts) ? artifacts[0] : null;
  const value = (first as { waiting_attempts?: unknown } | null)?.waiting_attempts;
  return typeof value === "number" && Number.isFinite(value) ? value : 0;
}

/**
 * 未就绪/部分失败时的下一次领取时间：超窗或超次数返回 null（该收敛终态了）。
 * 认领交易日来自 run.target_date，跨午夜或补跑都按目标日算，不用服务器当天。
 */
/** 真正的执行失败次数，同样记在产物里：再领取清零 attempt_count 不会放宽失败上限。 */
export function failureAttemptsOf(artifacts: unknown): number {
  const first = Array.isArray(artifacts) ? artifacts[0] : null;
  const value = (first as { failure_attempts?: unknown } | null)?.failure_attempts;
  return typeof value === "number" && Number.isFinite(value) ? value : 0;
}

/** 只记真实执行失败次数：等待另有 lock_wait_attempts，两者互不覆盖。 */
function withFailureCounter(artifacts: unknown, failures: number): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const first = (list[0] ?? {}) as Record<string, unknown>;
  list[0] = { ...first, failure_attempts: failures };
  return list;
}

function withCounters(artifacts: unknown, counters: WaitingCounters): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const first = (list[0] ?? {}) as Record<string, unknown>;
  list[0] = { ...first, waiting_attempts: counters.waiting, failure_attempts: counters.failures };
  return list;
}

/** 产物里上一次已产出的状态与缺口：过期收敛时保留，不误报成“从未跑过”。 */
function previousOutcome(artifacts: unknown): { status?: string; gaps?: string[] } {
  const first = Array.isArray(artifacts) ? artifacts[0] : null;
  if (!first || typeof first !== "object") return {};
  const row = first as { status?: unknown; gaps?: unknown };
  return {
    status: typeof row.status === "string" ? row.status : undefined,
    gaps: Array.isArray(row.gaps) ? row.gaps.map(String) : undefined,
  };
}

export interface WaitingCounters {
  /** 已发生的等待再领取次数（含本次）。 */
  waiting: number;
  /** 已发生的真实执行失败次数。 */
  failures: number;
}

/**
 * 下一次领取时间；超过窗口、等待次数或失败次数上限就返回 null。
 * 计数用「含本次」的投影值，避免多排一次注定落空的领取。
 */
export function projectedRetryAt(
  deps: RunnerDeps,
  targetDate: string,
  code: string,
  now: Date,
  counters: WaitingCounters,
  options: { historicalManual?: boolean } = {},
): Date | null {
  if (!isRegisteredTaskCode(code) || !WAITING_TASK_CODES.has(code)) return null;
  const cutoff = waitingCutoff(targetDate, deps.waitingGraceHours ?? DEFAULT_WAITING_GRACE_HOURS);
  if (counters.waiting > (deps.waitingMaxAttempts ?? DEFAULT_WAITING_MAX_ATTEMPTS)) return null;
  if (options.historicalManual) {
    // 历史目标日补跑：回调日期窗早已过去，再用它判断只会把补跑永远拦住；
    // 收敛条件改成同一套失败额度，次数用完就停。
    if (counters.failures >= (deps.failureMaxAttempts ?? DEFAULT_FAILURE_MAX_ATTEMPTS)) return null;
    return new Date(now.getTime() + (deps.waitingRetryDelayMs ?? DEFAULT_WAITING_RETRY_MS));
  }
  if (now.getTime() >= cutoff.getTime()) return null;
  // 失败额度耗尽就不再轮询：不是把已耗尽的失败分支再拨一遍。
  if (counters.failures >= (deps.failureMaxAttempts ?? DEFAULT_FAILURE_MAX_ATTEMPTS)) return null;
  const next = new Date(now.getTime() + (deps.waitingRetryDelayMs ?? DEFAULT_WAITING_RETRY_MS));
  return next.getTime() < cutoff.getTime() ? next : null;
}

/** 用运行里已记录的计数判断是否还能再领取（重启恢复用）。 */
export function planWaitingRetry(deps: RunnerDeps, run: JobRunRow, code: string, now: Date): Date | null {
  return projectedRetryAt(deps, run.target_date, code, now, {
    waiting: waitingAttemptsOf(run.artifacts) + 1,
    failures: failureAttemptsOf(run.artifacts),
  }, { historicalManual: isHistoricalManual(run, now) });
}

async function requeueRun(
  pool: pg.Pool,
  run: JobRunRow,
  content: { log: string; artifacts: unknown[]; dataGaps: string[] },
  nextRetry: Date,
  now: Date,
): Promise<JobRunRow | null> {
  const appended = trimLog(run.log + logLine(content.log, now));
  const updated = await pool.query<JobRunRow>(
    `UPDATE job_run SET status = 'queued', log = $2, artifacts = ${mergedArtifactsSql(3)}, data_gaps = $4,
            next_retry_at = $5::timestamptz, finished_at = NULL, attempt_count = 0
      WHERE id = $1 AND status = 'running' AND ${sameClaimSql(6)}
      RETURNING ${RUN_RETURNING}`,
    [run.id, appended, JSON.stringify(content.artifacts), JSON.stringify(content.dataGaps), nextRetry,
      claimSeqOf(run.artifacts)],
  );
  return updated.rows[0] ?? null;
}

/** 原子 claim 后执行一次；同一 run 被多个 tick 看见也只会有一个进入 Runner。 */
/**
 * 认领前的归属校验：不是本工作台登记的任务、或不是 datasource，直接返回 false。
 * 校验失败不改任何 job_run 状态，避免把旧任务先改成 running 再标失败。
 */
async function ownedRunInfo(
  deps: RunnerDeps, runId: string,
): Promise<{ code: string; jobType: string } | null> {
  const { rows } = await deps.pool.query<{ code: string; job_type: string }>(
    `SELECT d.code, d.job_type
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1`,
    [runId],
  );
  const row = rows[0];
  if (!row || !isWorkbenchJob(row.code)) return null;
  // datasource 沿用原有范围；analysis 只接受在注册表里精确登记的新工作台 code。
  if (row.job_type === "datasource") return { code: row.code, jobType: row.job_type };
  return registeredJobType(row.code) === row.job_type ? { code: row.code, jobType: row.job_type } : null;
}

async function ownedRunnable(deps: RunnerDeps, runId: string): Promise<boolean> {
  return (await ownedRunInfo(deps, runId)) !== null;
}

/** 等待写域超期：与真实失败不同的收敛，同样让订阅者知道今天没同步，但不占失败额度。 */
async function notifyLockWaitExpired(deps: RunnerDeps, runId: string): Promise<void> {
  try {
    await deps.notifyAlert?.({ run_id: runId });
  } catch {
    console.error("[notify] 等待写域超期告警入队失败（不影响终态）");
  }
}

export async function executeJobRun(deps: RunnerDeps, runId: string): Promise<JobRunRow | null> {
  const started = deps.now?.() ?? new Date();
  const owned = await ownedRunInfo(deps, runId);
  if (!owned) return null;
  // 统一流水线协议运行走新骨架：同一领取循环，不另起第二套调度。
  if (await pipelineProtocolOf(deps.pool, runId)) return executePipelineRun(deps, runId, started);

  let run: JobRunRow | null;
  let lockWaitResume = false;
  if (CATALOG_LOCK_WAIT_TASK_CODES.has(owned.code)) {
    // 目录等待类任务只有一个领取入口：等待行按同一身份续领、过截止当场收敛，绝不派发采集。
    const claimed = await claimCatalogLockWaitTask(deps.pool, runId);
    if (claimed.kind === "expired") {
      if (claimed.run) await notifyLockWaitExpired(deps, runId);
      return claimed.run;
    }
    run = claimed.run;
    lockWaitResume = claimed.kind === "lock_wait_resume";
  } else {
    run = await claimRun(deps.pool, runId, started);
  }
  if (!run) return null;
  const dispatched = run;
  const detail = await findJobRunById(deps.pool, run.id);
  if (!detail) return (await failOrRetry(deps, run, new Error("作业运行记录或定义不存在"), started)).run;
  try {
    const definition: JobDefinitionRow = detail.job;
    if (!isWorkbenchJob(definition.code)) {
      throw new NonRetryableJobError(`任务 ${definition.code} 未登记为工作台任务，拒绝执行`);
    }
    if (registeredJobType(definition.code) === definition.job_type && definition.code !== undefined) {
      // 停机跨过目标日窗口后恢复：这条已排队的运行不再执行（执行器 0 次），直接收敛，免得拖住下一条。
      // 例外：用户从正常入口手动指定历史目标日（补跑/回放）时，宽限不适用——
      // 否则 11-27 这类补跑会在调用前就被判 missed，永远跑不到执行器。
      const cutoff = waitingCutoff(run.target_date, deps.waitingGraceHours ?? DEFAULT_WAITING_GRACE_HOURS);
      const historicalManual = isHistoricalManual(run, started);
      if (isRegisteredTaskCode(definition.code) && WAITING_TASK_CODES.has(definition.code)
        && started.getTime() >= cutoff.getTime() && !historicalManual) {
        // 之前跑过一部分的，保留 partial 与原缺口；只有从没跑成才记 missed。
        const previous = previousOutcome(run.artifacts);
        const hadPartial = previous.status === "partial" || previous.status === "failed";
        const expired: JobExecutionResult = {
          status: hadPartial ? "partial" : "missed",
          log: `${definition.code} ${run.target_date} 目标日窗口已过（截止 ${cutoff.toISOString()}），${
            hadPartial ? "保留上次部分结果，不再执行" : "本次未执行"}`,
          artifacts: run.artifacts ?? [],
          dataGaps: hadPartial
            ? (previous.gaps ?? [`目标日 ${run.target_date} 的复核窗口已过`])
            : [`目标日 ${run.target_date} 的复核窗口已过，未执行`],
        };
        return await finishRun(deps.pool, run, expired, started);
      }
      // 行情就绪后、首次调用模型前，只重冻 facts 一次；已有回执的续跑沿用原快照，不换证据。
      if (REFREEZE_ON_RETRY.has(definition.code)) {
        const readiness = await marketFactsReadiness(deps.pool, definition.code, run.target_date);
        const hasReceipts = await runHasReceipts(deps.pool, run.id);
        const alreadyFrozen = (await factsFrozenAt(deps.pool, run.id)) !== null;
        if (shouldFreezeFacts({ ready: readiness.ready, hasReceipts, alreadyFrozen })) {
          try {
            const frozen = await refreshRunFacts(deps.pool, {
              runId: run.id, code: definition.code, targetDate: run.target_date,
            });
            if (!frozen) throw new Error("运行已不在可冻结状态");
          } catch (error) {
            // 冻结失败就不调模型：宁可按等待收口，也不让模型引用没有冻结的事实。
            throw new Error(`冻结当日事实失败，暂不调用模型：${(error as Error).message}`);
          }
        }
      }
      // 新工作台单次任务：走统一业务服务，产物写回本次认领的运行记录。
      const task = await runWorkbenchTask(deps.pool, definition.code, run.target_date, {
        now: deps.now?.(),
        runId: run.id,
        persist: false,
        collect: deps.workbenchTask?.collect,
        indicators: deps.workbenchTask?.indicators,
        valueCandidate: deps.workbenchTask?.valueCandidate,
        backup: deps.workbenchTask?.backup,
        poolReview: deps.workbenchTask?.poolReview,
        watchDue: deps.workbenchTask?.watchDue,
        marketReview: deps.workbenchTask?.marketReview,
        marketPostclose: deps.workbenchTask?.marketPostclose,
        marketPreopen: deps.workbenchTask?.marketPreopen,
        marketNews: deps.workbenchTask?.marketNews,
        sector: deps.workbenchTask?.sector,
      });
      const at = deps.now?.() ?? new Date();
      const label = `（${task.reused ? "复用已有产物" : "本次生成"}）`;
      // 计数用“含本次”的投影值：等待次数与真实失败次数分开累加，互不清零。
      const businessFailure = task.status === "partial" || task.status === "failed";
      const counters: WaitingCounters = {
        waiting: waitingAttemptsOf(run.artifacts) + 1,
        failures: failureAttemptsOf(run.artifacts) + (businessFailure ? 1 : 0),
      };
      const envelope = {
        ...task.envelope,
        waiting_attempts: counters.waiting,
        failure_attempts: counters.failures,
      };
      // 未就绪/失败来源不能落 success：窗口内重新入队，窗口外或额度用尽收敛为真实终态。
      const nextRetry = task.status === "success" || task.retry === false ? null
        : projectedRetryAt(deps, run.target_date, task.code, at, counters, { historicalManual });
      if (nextRetry) {
        const minutes = Math.max(1, Math.round((nextRetry.getTime() - at.getTime()) / 60_000));
        return await requeueRun(deps.pool, run, {
          log: `${task.code} ${task.date} ${TASK_STATUS_LABEL[task.status]}${label}：${task.gaps.join("；") || "等待数据就绪"}；等待第 ${counters.waiting} 次、失败第 ${counters.failures} 次；${minutes} 分钟后自动再领取`,
          artifacts: [envelope],
          dataGaps: task.gaps,
        }, nextRetry, at);
      }
      const result: JobExecutionResult = {
        status: task.status === "waiting" ? "missed" : task.status,
        log: `${task.code} ${task.date} ${TASK_STATUS_LABEL[task.status]}${label}：${task.gaps.join("；") || "无缺数"}`,
        artifacts: [envelope],
        dataGaps: task.gaps,
      };
      const finished = await finishRun(deps.pool, run, result, at);
      // 终态没写进去说明身份已被别人接走：不冒发就绪与通知。
      if (!finished) return null;
      // 17:15 日更等已注册数据任务也在这里落终态，就绪必须由它发布：
      // 只接通用数据管道的话，主行情写齐也不会留下来源 run。
      if (definition.job_type === "datasource") await publishReadinessAfterRun(deps, definition.code, run, result.status);
      // 通知只在终态落库之后：结论与告警是两个独立事件，门禁都读实际产物与缺口
      try {
        // 历史目标日的补跑按回放处理：只留结果与缺口，不重发订阅、不占正式结论
        if (historicalManual) {
          console.log(`[replay] ${definition.code} ${run.target_date} 为历史目标日补跑，不发送结论与告警通知`);
        } else if (detail.side_effect_policy !== "none") {
          if (task.status === "success" || task.status === "partial") {
            await deps.notifyConclusion?.({ run_id: run.id });
          }
          if (task.status !== "success") await deps.notifyAlert?.({ run_id: run.id });
        }
      } catch {
        // 通知失败只记日志，不改任务终态
        console.error(`[notify] ${definition.code} ${run.target_date} 通知入队失败（任务结果不受影响）`);
      }
      return finished;
    }
    if (definition.job_type !== "datasource") {
      throw new NonRetryableJobError(`任务类型 ${definition.job_type} 不在工作台运行范围（未登记 handler）`);
    }
    const config = validateJobConfig(definition.job_type, definition.config) as DatasourceJobConfig;
    // 仅本次等锁续领需要域锁内的正向派发校验；普通领取不经过它。
    // 校验用持域锁的连接只读确认，不跨供应商调用持 job_run 行锁。
    let dispatchVerdict: "allowed" | "expired" | "lost" = "allowed";
    const guard = lockWaitResume
      ? async (client: pg.PoolClient): Promise<"allowed" | "blocked"> => {
        dispatchVerdict = await confirmCatalogDispatch(client, dispatched);
        return dispatchVerdict === "allowed" ? "allowed" : "blocked";
      }
      : undefined;
    const result = await executeDatasource(deps, run, config, guard);
    // 未获派发许可：不写终态、不发布就绪（不走普通 finishRun）。
    // 只有超期更新确实写成、且域锁事务已提交，才发这一条告警。
    if (dispatchVerdict !== "allowed") {
      if (dispatchVerdict === "expired") await notifyLockWaitExpired(deps, runId);
      return null;
    }
    const datasourceDone = await finishRun(deps.pool, run, result, deps.now?.() ?? new Date());
    // 终态没写进去说明身份已被别人接走：不冒发就绪与通知。
    if (!datasourceDone) return null;
    await publishReadinessAfterRun(deps, definition.code, run, result.status);
    // 数据任务同样要能被订阅者感知：只在已落终态、且有缺口/失败时发告警，不发结论
    if (result.status === "partial" || result.status === "failed") {
      try {
        if (run.trigger_kind === "manual" && run.target_date < shanghaiDate(deps.now?.() ?? new Date())) {
          console.log(`[replay] ${definition.code} ${run.target_date} 为历史目标日补跑，不发送告警通知`);
        } else {
          await deps.notifyAlert?.({ run_id: run.id });
        }
      } catch {
        console.error(`[notify] ${definition.code} 数据任务告警入队失败（不影响终态）`);
      }
    }
    return datasourceDone;
  } catch (error) {
    const at = deps.now?.() ?? new Date();
    const outcome = await failOrRetry(deps, run, error, at, detail.job.code);
    // 真实失败也要能被订阅者感知：只发告警，不发结论。
    // 没写进去（身份已变）或只是争锁排队等待时不发终态告警。
    if (outcome.applied && !outcome.lockWaitRequeued && detail.side_effect_policy !== "none" && !isHistoricalManual(run, at)) {
      try {
        await deps.notifyAlert?.({ run_id: run.id });
      } catch {
        console.error(`[notify] ${detail.job.code} 失败告警入队失败（不影响失败终态）`);
      }
    }
    return outcome.run;
  }
}

/**
 * 服务重启时，上一进程遗留的 running 不可能仍在执行：按一次失败收敛到 retry/failed。
 */
/** 单来源手动复核挂在哪个任务下（与 pool-service 的 POOL_ENTRY_REVIEW_TASK 一致）。 */
const POOL_ENTRY_REVIEW_JOB = "workbench_pool_review";
/** 单来源复核工件种类：代次写在工件里，与 job_run.attempt_count 无关。 */
const POOL_ENTRY_REVIEW_KIND = "pool_entry_review";
/** 持锁协议标记（与 pool-service 的 POOL_ENTRY_REVIEW_LOCK_PROTOCOL 一致）。 */
const POOL_ENTRY_REVIEW_LOCK_PROTOCOL = "session-lock-v1";

/**
 * 从工件里认出「正在执行的那一份」：必须同时是 P1 工件、新协议标记、stage=running、带代次，
 * 且只有唯一一份候选。混合工件或没有标记的旧行一律返回 null：不能借别条的代次判失主。
 */
function entryReviewLockTargetOf(artifacts: unknown): { entryId: string; generation: number } | null {
  const list = Array.isArray(artifacts) ? artifacts : [];
  const found: { entryId: string; generation: number }[] = [];
  for (const item of list) {
    if (!item || typeof item !== "object") continue;
    const row = item as {
      kind?: unknown; entry_id?: unknown; attempt?: unknown;
      lock_protocol?: unknown; stage?: unknown;
    };
    if (row.kind !== POOL_ENTRY_REVIEW_KIND) continue;
    if (row.lock_protocol !== POOL_ENTRY_REVIEW_LOCK_PROTOCOL) continue;
    if (row.stage !== "running") continue;
    if (typeof row.entry_id !== "string" || row.entry_id === "") continue;
    if (typeof row.attempt !== "number" || !Number.isFinite(row.attempt)) continue;
    found.push({ entryId: row.entry_id, generation: row.attempt });
  }
  return found.length === 1 ? found[0]! : null;
}

export async function recoverInterruptedJobRuns(
  deps: RunnerDeps,
  at = deps.now?.() ?? new Date(),
): Promise<number> {
  // 归属条件与领取一致：只收敛本工作台任务的残留 running，旧任务状态与行数保持原样。
  // 外层的 scope_key / trigger_kind 必须显式投影：内层 run.* 不会自动出现在结果里。
  const result = await deps.pool.query<
    JobRunRow & { job_code: string; job_type?: string; scope_key?: string | null }
  >(
    `SELECT ${RUN_RETURNING}, r.job_code, r.job_type, r.scope_key, r.trigger_kind
       FROM (
         SELECT run.*, d.code AS job_code, d.job_type
           FROM job_run run JOIN job_definition d ON d.id = run.job_id
          WHERE run.status = 'running' AND run.pipeline_protocol IS NULL
       ) r
      ORDER BY r.id`,
  );
  let recovered = 0;
  for (const run of result.rows) {
    if (!isWorkbenchJob(run.job_code)) continue;
    // 双调度：只收敛本进程负责的那一侧，另一侧在途运行不能被判成中断
    if (!inDispatchScope(readDispatchScope(), run.job_type ?? "analysis")) continue;
    // 单来源手动复核运行（scope_key=entry:）不属于调度器，也绝不由 HTTP 之外的进程判死：
    // 执行方在运行对外可见前就持有该 run 的会话锁，只有取锁成功（原执行者已退出）才收敛，
    // 并按工件代次 CAS；没有代次标记的旧行不判死也不入队。
    if (run.job_code === POOL_ENTRY_REVIEW_JOB && run.trigger_kind === "manual"
      && String(run.scope_key ?? "").startsWith("entry:")) {
      // 来源必须与精确 scope 对应：entry_id 与 scope_key 不一致、混合工件、无标记旧行都不判失主。
      const scopeKey = String(run.scope_key ?? "");
      const target = entryReviewLockTargetOf(run.artifacts);
      if (!target || scopeKey !== `entry:${target.entryId}`) continue;
      // 取锁、写回、解锁都用同一条刚借到的连接；唯一出口决定归还还是销毁。
      const session = wrapBorrowedClient(await deps.pool.connect());
      try {
        let lock: SessionLock | null;
        try {
          lock = await tryLockAnalysisRunOnClient(session.client, run.id);
        } catch (error) {
          // 取锁结果未知：销毁会话，保留原始错误。
          session.distrust();
          throw error;
        }
        if (!lock) continue;
        try {
          const settled = await session.client.query<JobRunRow>(
            `UPDATE job_run SET status = 'failed', finished_at = $2::timestamptz, next_retry_at = NULL,
                    log = left(coalesce(log, '') || $3, 100000)
              WHERE id = $1::bigint AND status = 'running' AND scope_key = $7
                AND EXISTS (
                  SELECT 1 FROM jsonb_array_elements(artifacts) item
                   WHERE item->>'kind' = $5 AND item->>'entry_id' = $6
                     AND item->>'lock_protocol' = $8 AND item->>'stage' = 'running'
                     AND (item->>'attempt')::int = $4::int
                )
              RETURNING ${RUN_RETURNING}`,
            [
              run.id, at,
              `\n${new Date(at).toISOString()} 执行方已释放运行锁：单来源复核中断，不在调度器恢复范围`,
              target.generation, POOL_ENTRY_REVIEW_KIND, target.entryId, scopeKey,
              POOL_ENTRY_REVIEW_LOCK_PROTOCOL,
            ],
          );
          if (settled.rows[0]) recovered += 1;
        } catch (error) {
          // 写回结果未知：这条会话不再复用，保留原始错误。
          session.distrust();
          throw error;
        } finally {
          await unlockSessionLock(lock, session);
        }
      } finally {
        session.dispose();
      }
      continue;
    }
    // 每日复核类任务：重启再排队也走同一套窗口 + 额度判定，不回落 attempt_count<2。
    if (isRegisteredTaskCode(run.job_code) && WAITING_TASK_CODES.has(run.job_code)) {
      const counters: WaitingCounters = {
        waiting: waitingAttemptsOf(run.artifacts) + 1,
        failures: failureAttemptsOf(run.artifacts),
      };
      const slot = projectedRetryAt(deps, run.target_date, run.job_code, at, counters, { historicalManual: isHistoricalManual(run, at) });
      if (!slot) {
        // 额度用尽或窗口关闭：如实收敛，跑过一部分的保留 partial 与原缺口。
        const previous = previousOutcome(run.artifacts);
        const hadPartial = previous.status === "partial" || previous.status === "failed";
        const settledStatus = hadPartial ? "partial" : "missed";
        const settled = await deps.pool.query<JobRunRow>(
          `UPDATE job_run SET status = $2, log = $3, next_retry_at = NULL, finished_at = $4::timestamptz,
                  artifacts = $5::jsonb
            WHERE id = $1 AND status = 'running'
            RETURNING ${RUN_RETURNING}`,
          [
            run.id, settledStatus,
            trimLog(run.log + logLine(
              `服务重启：目标日 ${run.target_date} 已过截止或额度用尽，停止补跑（保留${hadPartial ? "上次部分结果" : "未执行记录"}）`, at)),
            at, JSON.stringify(withCounters(run.artifacts, { waiting: counters.waiting - 1, failures: counters.failures })),
          ],
        );
        if (settled.rows[0]) recovered += 1;
        continue;
      }
      const queued = await deps.pool.query<JobRunRow>(
        `UPDATE job_run SET status = 'queued', log = $2, next_retry_at = $3::timestamptz,
                finished_at = NULL, attempt_count = 0, artifacts = $4::jsonb
          WHERE id = $1 AND status = 'running'
          RETURNING ${RUN_RETURNING}`,
        [
          run.id,
          trimLog(run.log + logLine(
            `服务重启：上一进程中的运行已中断；等待第 ${counters.waiting} 次、失败第 ${counters.failures} 次，按窗口再领取`, at)),
          slot, JSON.stringify(withCounters(run.artifacts, counters)),
        ],
      );
      if (queued.rows[0]) recovered += 1;
      continue;
    }
    const error = new Error("服务重启：上一进程中的运行已中断");
    // 进程中断不是争锁：沿用原来的失败收敛（最多两次真实尝试），不给免额度续领。
    const retry = run.attempt_count < 2;
    const nextRetry = retry
      ? new Date(at.getTime() + (deps.retryDelayMs ?? DEFAULT_RETRY_DELAY_MS))
      : null;
    const appended = trimLog(
      run.log + logLine(
        `第 ${run.attempt_count} 次尝试失败：${error.message}${retry ? "；稍后自动重试一次" : "；已达到重试上限"}`,
        at,
      ),
    );
    // 中断恢复只收敛仍持有本次执行身份的行；身份已换说明已被别人接手，不能改。
    const claimed = await deps.pool.query<JobRunRow>(
      `UPDATE job_run SET status = $2, log = $3, next_retry_at = $4::timestamptz,
              finished_at = CASE WHEN $2 = 'failed' THEN $5::timestamptz ELSE NULL END
        WHERE id = $1 AND status = 'running' AND ${sameClaimSql(6)}
        RETURNING ${RUN_RETURNING}`,
      [run.id, retry ? "queued" : "failed", appended, nextRetry, at, claimSeqOf(run.artifacts)],
    );
    if (!claimed.rows[0]) continue;
    recovered += 1;
  }
  return recovered;
}
