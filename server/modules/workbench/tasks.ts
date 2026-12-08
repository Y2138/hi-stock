// P3.3 接管前四项单次任务入口：行情采集、指标刷新、盘后正式预案、次日复盘。
// 统一业务服务：runner 与 CLI 调同一份执行体；只有这里精确注册的 code 才可被 runner 执行，
// 旧的 analysis / agent_flow 任务不在注册表里，依旧不领。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { ensureWorkbenchTasks } from "./registry.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { SECTOR_TASK_CODE } from "./task-codes.js";
import { FIVE_INDICES } from "./market-indices.js";
import { dateCoverage } from "./readiness.js";
import { publishDataReadiness, readDataReadiness, type ReadinessScope } from "./data-readiness.js";

export const TASK_RUN_SCHEMA = "workbench.task_run.v1";

export type WorkbenchTaskCode =
  | "workbench_collect_daily"
  | "workbench_indicators_refresh"
  | "data_value_candidate"
  | "ops_private_backup"
  | "workbench_memory_cleanup"
  | "workbench_pool_review"
  | "workbench_watch_daily"
  | "market_postclose_review"
  | "market_postclose_expectation"
  | "market_preopen_adjust"
  | "market_news_preopen"
  | "workbench_sector_analysis";

export interface TaskScopeWatermark {
  scope: "stock" | "index" | "futures";
  from: string | null;
  to: string | null;
  rows: number;
}

export interface CollectOutcome {
  watermarks: TaskScopeWatermark[];
  fetched: boolean;
  fetch_run_ids?: string[];
  /** 日线/期货等主口径缺口：非空即 partial，不能再用 success 掩盖。 */
  gaps?: string[];
  /** 30 分钟线缺口：只记录，不阻断依赖日线的下游任务。 */
  optional_gaps?: string[];
}

export interface IndicatorOutcome {
  watermarks: TaskScopeWatermark[];
  updated: number;
}

export interface TaskDeps {
  now?: Date;
  /** 本次认领的运行 id：执行器据此读冻结快照，不能按当前绑定重解析。 */
  runId?: string;
  /** 采集器：隔离/替身注入；没有注入就显式拒绝，不偷偷打真实供应商。 */
  collect?: (date: string, runId?: string, now?: Date) => Promise<CollectOutcome>;
  /** 指标刷新器：同样只允许注入实现。 */
  indicators?: (date: string) => Promise<IndicatorOutcome>;
  /** 价值候选数据：成分、行情、财报、估值与公司行动；需要 collect 能力。 */
  valueCandidate?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  /** 私有备份：按 backup 开关与权限导出；不恢复、不删除历史。 */
  backup?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  generator?: "baseline" | "model";
  /** 关注池复核执行器：runner 注入，参数是本次认领运行的目标交易日（不是服务器当天）。 */
  poolReview?: (date: string) => Promise<unknown>;
  /** 自选研究到期复核执行器：runner 注入，同样按认领交易日执行。 */
  watchDue?: (date: string) => Promise<unknown>;
  /** 大盘三段：复盘、盘后预期、盘前调整；执行器由入口按配置装配，未配置时显式失败。 */
  marketReview?: (date: string, runId?: string) => Promise<unknown>;
  marketPostclose?: (date: string, runId?: string) => Promise<unknown>;
  marketPreopen?: (date: string, runId?: string) => Promise<unknown>;
  /** 盘前消息采集：按本次运行冻结身份检索与落库，重试覆盖同一运行的快照。 */
  marketNews?: (date: string, runId?: string) => Promise<unknown>;
  /** 板块分析：按本次运行冻结的各分支执行，续跑只补未完成分支。 */
  sector?: (date: string, runId?: string) => Promise<unknown>;
  /** 由 runner 认领时传 false：不额外落一条任务行，产物交给 runner 的运行记录。 */
  persist?: boolean;
}

interface TaskSpec {
  code: WorkbenchTaskCode;
  jobType: "datasource" | "analysis" | "worker";
  label: string;
  /** 需不需要注入外部取数（采集/指标）才允许运行。 */
  requiresInjectedSource: boolean;
  /** 是否只允许在开市日运行；记忆清理与交易日无关。 */
  requiresOpenDay?: boolean;
}

export const TASK_REGISTRY: Record<WorkbenchTaskCode, TaskSpec> = {
  workbench_collect_daily: {
    code: "workbench_collect_daily", jobType: "datasource", label: "行情采集", requiresInjectedSource: true,
  },
  workbench_indicators_refresh: {
    code: "workbench_indicators_refresh", jobType: "datasource", label: "指标刷新", requiresInjectedSource: true,
  },
  data_value_candidate: {
    code: "data_value_candidate", jobType: "datasource", label: "价值候选数据", requiresInjectedSource: true,
    // 周度任务，按最近真实开市日取数；周六/周日也要能跑
    requiresOpenDay: false,
  },
  ops_private_backup: {
    code: "ops_private_backup", jobType: "worker", label: "私有备份", requiresInjectedSource: false,
    requiresOpenDay: false,
  },
  workbench_memory_cleanup: {
    code: "workbench_memory_cleanup", jobType: "analysis", label: "记忆清理建议",
    requiresInjectedSource: false, requiresOpenDay: false,
  },
  workbench_pool_review: {
    code: "workbench_pool_review", jobType: "analysis", label: "关注池每日复核",
    requiresInjectedSource: false, requiresOpenDay: false,
  },
  workbench_watch_daily: {
    code: "workbench_watch_daily", jobType: "analysis", label: "自选研究每日复核",
    requiresInjectedSource: false, requiresOpenDay: false,
  },
  market_postclose_review: {
    code: "market_postclose_review", jobType: "analysis", label: "盘后复盘", requiresInjectedSource: false,
  },
  market_postclose_expectation: {
    code: "market_postclose_expectation", jobType: "analysis", label: "盘后大盘预期", requiresInjectedSource: false,
  },
  market_preopen_adjust: {
    code: "market_preopen_adjust", jobType: "analysis", label: "盘前预期调整", requiresInjectedSource: false,
  },
  workbench_sector_analysis: {
    code: "workbench_sector_analysis", jobType: "analysis", label: "板块分析", requiresInjectedSource: false,
  },
  market_news_preopen: {
    code: "market_news_preopen", jobType: "analysis", label: "盘前消息采集", requiresInjectedSource: false,
  },
};

export function isRegisteredTaskCode(code: string): code is WorkbenchTaskCode {
  return Object.prototype.hasOwnProperty.call(TASK_REGISTRY, code);
}

export function registeredJobType(code: string): "datasource" | "analysis" | "worker" | null {
  return isRegisteredTaskCode(code) ? TASK_REGISTRY[code].jobType : null;
}

const DATE_RE = /^\d{4}-\d{2}-\d{2}$/u;

async function assertOpenDay(db: pg.Pool, date: string): Promise<void> {
  const { rows } = await db.query<{ is_open: boolean }>(
    "SELECT is_open FROM market_trading_day WHERE trade_date = $1::date",
    [date],
  );
  if (rows.length === 0) throw new ApiError(409, "NO_CALENDAR", `${date} 不在交易日历里`);
  if (!rows[0]!.is_open) throw new ApiError(409, "MARKET_CLOSED", `${date} 休市，单次任务不运行`);
}

/** 水位按标的类型分别记录：股票、指数、期货各一条。 */
export async function scopeWatermarks(db: pg.Pool, scopes: Array<"stock" | "index" | "futures">): Promise<TaskScopeWatermark[]> {
  const out: TaskScopeWatermark[] = [];
  for (const scope of scopes) {
    const { rows } = await db.query<{ from: string | null; to: string | null; rows: string }>(
      `SELECT min(b.bar_date)::text AS from, max(b.bar_date)::text AS to, count(*)::text AS rows
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.kind = $1 AND b.freq = CASE WHEN i.kind = 'futures' THEN 'futures_day' ELSE 'day' END`,
      [scope],
    );
    out.push({
      scope,
      from: rows[0]?.from ?? null,
      to: rows[0]?.to ?? null,
      rows: Number(rows[0]?.rows ?? 0),
    });
  }
  return out;
}

/** 同日同 code 已有成功产物就复用，不重复写。 */
async function findExisting(
  db: pg.Pool,
  code: WorkbenchTaskCode,
  date: string,
): Promise<{ run_id: string; artifacts: Record<string, unknown> } | null> {
  const { rows } = await db.query<{ run_id: string; artifacts: Record<string, unknown> }>(
    `SELECT r.id::text AS run_id, r.artifacts->0 AS artifacts
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1 AND r.target_date = $2::date AND r.status = 'success'
        AND r.artifacts->0->>'schema' = $3
      ORDER BY r.id DESC LIMIT 1`,
    [code, date, TASK_RUN_SCHEMA],
  );
  return rows[0] ?? null;
}

async function saveTaskRun(
  db: pg.Pool,
  code: WorkbenchTaskCode,
  date: string,
  payload: Record<string, unknown>,
  now: Date,
  outcome: TaskOutcome,
): Promise<string> {
  const job = await db.query<{ id: string }>(
    "SELECT id::text FROM job_definition WHERE code = $1",
    [code],
  );
  const jobId = job.rows[0]?.id;
  if (!jobId) throw new ApiError(409, "TASK_NOT_REGISTERED", `${code} 未注册，请先初始化工作台任务`);
  const envelope = {
    schema: TASK_RUN_SCHEMA,
    namespace: "workbench",
    output_type: "task_run",
    task_code: code,
    target_date: date,
    ...payload,
    status: outcome.status,
    gaps: outcome.gaps,
    created_at: now.toISOString(),
  };
  const inserted = await db.query<{ id: string }>(
    `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count,
                          artifacts, data_gaps, log, started_at, finished_at, created_at)
     VALUES ($1, $2::date, 'manual', $3, 0, $4::jsonb, $5::jsonb, $6, $7, $7, $7)
     RETURNING id::text`,
    [
      jobId, date, persistedStatus(outcome.status), JSON.stringify([envelope]),
      JSON.stringify(outcome.gaps), `${TASK_REGISTRY[code].label}：${date}`, now,
    ],
  );
  return inserted.rows[0]!.id;
}

/** 单次任务的落库/落终态状态：waiting 表示数据未就绪，等数据到了再领取。 */
export type WorkbenchTaskStatus = "success" | "partial" | "failed" | "waiting";

export interface TaskOutcome {
  status: WorkbenchTaskStatus;
  /** 缺数或失败原因；必须随运行记录可见，不能被 success 吞掉。 */
  gaps: string[];
  retry?: false;
}

/** waiting 落到 job_run 用 queued：保持可再领取，终态由截止窗收敛（missed）。 */
function persistedStatus(status: WorkbenchTaskStatus): "success" | "partial" | "failed" | "queued" {
  return status === "waiting" ? "queued" : status;
}

export interface TaskRunResult extends TaskOutcome {
  code: WorkbenchTaskCode;
  date: string;
  /** persist=false 时为 null：产物由调用方（runner）写到自己的运行记录。 */
  run_id: string | null;
  reused: boolean;
  detail: Record<string, unknown>;
  envelope: Record<string, unknown>;
}

/** 关注池复核产物 -> 任务状态：失败/待复核不能算成功，必须能被再领取。 */
export function poolReviewOutcome(review: unknown): TaskOutcome {
  const summary = (review as { summary?: Record<string, number> } | null)?.summary ?? {};
  const success = summary.success ?? 0;
  const failed = summary.failed ?? 0;
  const pending = summary.pending ?? 0;
  const gaps = [
    ...(failed > 0 ? [`${failed} 条来源复核失败`] : []),
    ...(pending > 0 ? [`${pending} 条来源待复核（责任 Agent 不可用）`] : []),
  ];
  const status: WorkbenchTaskStatus = failed > 0
    ? (success > 0 ? "partial" : "failed")
    : pending > 0 ? "waiting" : "success";
  return { status, gaps };
}

interface WatchDuePayload {
  ran?: Array<{ instrument_code?: string; status?: string; summary?: { success?: number; failed?: number }; gaps?: string[] }>;
  waiting?: Array<{ instrument_code: string; gaps: string[] }>;
}

/** 自选研究到期复核产物 -> 任务状态：未就绪算 waiting，失败分支算 partial/failed。 */
export function watchDueOutcome(due: unknown): TaskOutcome {
  const value = (due ?? {}) as WatchDuePayload;
  const ran = value.ran ?? [];
  const waiting = value.waiting ?? [];
  let ok = 0;
  let failed = 0;
  for (const item of ran) {
    ok += item.summary?.success ?? 0;
    failed += item.summary?.failed ?? 0;
  }
  const gaps = [
    ...waiting.map((item) => `${item.instrument_code} 数据未就绪：${(item.gaps ?? []).join("、") || "缺项未知"}`),
    ...ran.flatMap((item) => (item.gaps ?? []).map((gap) => `${item.instrument_code ?? "未知标的"} ${gap}`)),
    ...(failed > 0 ? [`${failed} 个研究分支失败`] : []),
  ];
  const status: WorkbenchTaskStatus = failed > 0
    ? (ok > 0 ? "partial" : "failed")
    : waiting.length > 0 ? "waiting" : "success";
  return { status, gaps };
}

const SUCCESS: TaskOutcome = { status: "success", gaps: [] };

/** 大盘产物回执形状：正式性与缺口决定整次运行算不算完成。 */
interface MarketArtifactLike {
  formal?: boolean;
  non_formal_reason?: string | null;
  postclose_baseline_missing?: boolean;
  gaps?: string[];
  submissions?: { complete: boolean };
  snapshot?: { complete: boolean };
}

/**
 * 大盘产物状态映射：非正式或带缺口一律 partial，不能把「存盘了」当「完成了」。
 * 3/4 指数的产物按 partial 落库并保留重试，4/4 且正式才是 success。
 */
function artifactOutcome(result: MarketArtifactLike): TaskOutcome {
  const gaps = [...(result.gaps ?? [])];
  if (result.formal !== true) gaps.push(`非正式产物：${result.non_formal_reason ?? "未标记正式"}`);
  // 已交齐且使用完整底板的报告只保留缺项，不因可选资料缺失而反复领取同一冻结事实。
  return gaps.length > 0 ? { status: "partial", gaps,
    ...(result.submissions?.complete && result.snapshot?.complete ? { retry: false as const } : {}) }
    : { status: "success", gaps: [] };
}

/** 盘后事实底板：PRD 五指数（上证50 只作辅助，不进等待门槛）。 */
const FACT_INDEX_CODES = FIVE_INDICES.map((item) => item.code);

/** 板块分析另外要求当日个股日线覆盖达到 95%，否则只是半截行情上的分档。 */
const SECTOR_STOCK_COVERAGE = 0.95;

export interface MarketFactsReadiness {
  ready: boolean;
  ready_count: number;
  missing: string[];
  gaps: string[];
  /** persisted=数据侧发布过的就绪记录；live=现场核算。排障要能分清结论从哪来。 */
  source?: "persisted" | "live";
}

/**
 * 当日行情就绪判定：五指数当日收盘日线齐全才算就绪；板块分析再要求个股日线覆盖 ≥95%。
 * 不就绪时盘后任务只等待，不冻结证据、不调用模型，避免拿半截行情产出"看起来完成"的结论。
 */
/** 现场核算就绪：五指数当日日线 + 板块分析所需的沪深覆盖。 */
export async function computeMarketFactsReadiness(
  db: Pick<pg.Pool, "query">,
  code: string,
  date: string,
): Promise<MarketFactsReadiness> {
  const { rows } = await db.query<{ code: string }>(
    `SELECT i.code FROM market_instrument i
       JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = $1::date
      WHERE i.code = ANY($2::text[]) AND b.close > 0 AND b.fetched_at IS NOT NULL`,
    [date, FACT_INDEX_CODES],
  );
  const have = new Set(rows.map((row) => row.code));
  const missing = FACT_INDEX_CODES.filter((item) => !have.has(item));
  const gaps: string[] = [];
  if (missing.length > 0) {
    gaps.push(`五指数日线未就绪（${have.size}/${FACT_INDEX_CODES.length}）：${missing.join("、")}`);
  }
  if (code === SECTOR_TASK_CODE) {
    // 复用既有 readiness 的沪深口径（排除北交所），不另写一份分母。
    const coverage = await dateCoverage(db, date);
    if (coverage.universe > 0 && coverage.valid_ratio < SECTOR_STOCK_COVERAGE) {
      gaps.push(`当日沪深个股日线覆盖 ${(coverage.valid_ratio * 100).toFixed(2)}%（${coverage.valid_bars}/${coverage.universe}），低于 ${SECTOR_STOCK_COVERAGE * 100}%`);
    }
  }
  return { ready: gaps.length === 0, ready_count: have.size, missing, gaps, source: "live" };
}

/**
 * 当日行情就绪判定：先读数据侧发布过的就绪记录。
 * - 记录说"就绪"：直接采信，不再现算（数据侧发布时已经核过一遍）。
 * - 记录说"未就绪"：仍然现算——晚到的 K 线可能已经补齐，不能让 Agent 白等；
 *   现算发现已就绪就顺手把记录更新过来，下一次读就不用再算。
 * - 没有任何记录（历史日期 / 数据侧还没发布）：现算，行为与改造前一致。
 */
export async function marketFactsReadiness(
  db: pg.Pool,
  code: string,
  date: string,
): Promise<MarketFactsReadiness> {
  const wanted: ReadinessScope[] = code === SECTOR_TASK_CODE
    ? ["facts", "sector_coverage"]
    : ["facts"];
  let stored: Awaited<ReturnType<typeof readDataReadiness>> = [];
  try {
    stored = await readDataReadiness(db, { date, scopes: wanted });
  } catch {
    // 就绪表读不到不影响判断：退回现算，不让调度因为读记录失败而卡住
    stored = [];
  }
  if (stored.length === wanted.length && stored.every((item) => item.ready)) {
    const facts = stored.find((item) => item.scope === "facts");
    return {
      ready: true,
      ready_count: facts?.ready_count ?? 0,
      missing: facts?.missing ?? [],
      gaps: [],
      source: "persisted",
    };
  }
  const live = await computeMarketFactsReadiness(db, code, date);
  if (live.ready && stored.length > 0) {
    // 晚到数据已补齐：把结论发布回去，避免下次再做一遍现算
    try {
      await publishMarketReadiness(db, { date, publishedBy: `promote:${code}` });
    } catch {
      // 发布失败只影响下一次是否复算，不改变本次结论
    }
  }
  return live;
}

/**
 * 数据侧发布就绪：把五指数与沪深覆盖两项口径都算一遍写进记录。
 * 由数据任务落终态后调用，Agent 侧等待时直接读这份记录。
 */
export async function publishMarketReadiness(
  db: pg.Pool,
  input: { date: string; sourceRunId?: string | null; publishedBy?: string | null },
): Promise<{ facts: boolean; sector_coverage: boolean }> {
  const facts = await computeMarketFactsReadiness(db, "facts_only", input.date);
  await publishDataReadiness(db, {
    date: input.date,
    scope: "facts",
    ready: facts.ready,
    readyCount: facts.ready_count,
    missing: facts.missing,
    gaps: facts.gaps,
    sourceRunId: input.sourceRunId ?? null,
    publishedBy: input.publishedBy ?? null,
  });
  const coverage = await dateCoverage(db, input.date);
  const coverageOk = coverage.universe === 0 || coverage.valid_ratio >= SECTOR_STOCK_COVERAGE;
  const gaps: string[] = [];
  if (!coverageOk) {
    gaps.push(`当日沪深个股日线覆盖 ${(coverage.valid_ratio * 100).toFixed(2)}%（${coverage.valid_bars}/${coverage.universe}），低于 ${SECTOR_STOCK_COVERAGE * 100}%`);
  }
  await publishDataReadiness(db, {
    date: input.date,
    scope: "sector_coverage",
    ready: coverageOk,
    readyCount: coverage.valid_bars,
    missing: [],
    gaps,
    sourceRunId: input.sourceRunId ?? null,
    publishedBy: input.publishedBy ?? null,
  });
  return { facts: facts.ready, sector_coverage: coverageOk };
}

async function emit(
  db: pg.Pool,
  code: WorkbenchTaskCode,
  date: string,
  payload: Record<string, unknown>,
  now: Date,
  persist: boolean,
  outcome: TaskOutcome = SUCCESS,
): Promise<TaskRunResult> {
  const envelope = {
    schema: TASK_RUN_SCHEMA,
    namespace: "workbench",
    output_type: "task_run",
    task_code: code,
    target_date: date,
    ...payload,
    status: outcome.status,
    gaps: outcome.gaps,
    created_at: now.toISOString(),
  };
  if (!persist) {
    return { ...outcome, code, date, run_id: null, reused: false, detail: payload, envelope };
  }
  const runId = await saveTaskRun(db, code, date, payload, now, outcome);
  return { ...outcome, code, date, run_id: runId, reused: false, detail: payload, envelope };
}

/** 单次执行体：runner 与 CLI 共用；相同 code+日期成功过就直接复用，不重复写。 */
export async function runWorkbenchTask(
  db: pg.Pool,
  code: string,
  date: string,
  deps: TaskDeps = {},
): Promise<TaskRunResult> {
  if (!isRegisteredTaskCode(code)) {
    throw new ApiError(400, "TASK_NOT_SUPPORTED", `${code} 不在工作台单次任务注册表里`);
  }
  if (!DATE_RE.test(date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  await assertWorkbenchWriteAllowed(db, TASK_REGISTRY[code].requiresInjectedSource ? "collect" : "plan");
  await ensureWorkbenchTasks(db);
  const now = deps.now ?? new Date();

  const persist = deps.persist !== false;
  const existing = persist ? await findExisting(db, code, date) : null;
  if (existing) {
    return {
      code, date, run_id: existing.run_id, reused: true, status: "success", gaps: [],
      detail: existing.artifacts, envelope: existing.artifacts,
    };
  }

  if (TASK_REGISTRY[code].requiresOpenDay !== false) await assertOpenDay(db, date);

  // 盘后大盘与板块：先等当日行情就绪，再冻结取证并调用模型；不就绪只报 waiting，由调度器按窗口再领取。
  if (code === "market_postclose_review" || code === "market_postclose_expectation" || code === SECTOR_TASK_CODE) {
    const readiness = await marketFactsReadiness(db, code, date);
    if (!readiness.ready) {
      return emit(db, code, date, {
        readiness,
        note: "当日行情未就绪：先等待，不冻结证据、不调用模型",
      }, now, persist, { status: "waiting", gaps: readiness.gaps });
    }
  }

  if (code === "workbench_pool_review") {
    if (!deps.poolReview) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入关注池复核执行器，拒绝把归属结算当成复核交付");
    const review = await deps.poolReview(date);
    return emit(db, code, date, { review, note: "由责任 Agent 逐来源复核，失败只重试该来源" }, now, persist, poolReviewOutcome(review));
  }

  if (code === "workbench_watch_daily") {
    if (!deps.watchDue) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入自选研究执行器");
    const due = await deps.watchDue(date);
    return emit(db, code, date, { due, note: "只跑已开启每日复核且数据就绪的标的" }, now, persist, watchDueOutcome(due));
  }

  if (code === "market_news_preopen") {
    if (!deps.marketNews) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入盘前消息采集执行器，拒绝生成空结论");
    const news = await deps.marketNews(date, deps.runId);
    return emit(db, code, date, { news, note: "来源与抓取时刻由本次运行的网页工具记录，旧闻与过期消息不落库" }, now, persist);
  }

  if (code === "market_postclose_review") {
    if (!deps.marketReview) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入大盘复盘执行器，拒绝生成复盘");
    const result = await deps.marketReview(date, deps.runId) as MarketArtifactLike;
    const outcome = artifactOutcome(result);
    if (result.postclose_baseline_missing || result.snapshot?.complete) outcome.retry = false;
    return emit(db, code, date, { review: result }, now, persist, outcome);
  }

  if (code === "market_postclose_expectation") {
    if (!deps.marketPostclose) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入大盘盘后预期执行器");
    const result = await deps.marketPostclose(date, deps.runId) as MarketArtifactLike;
    return emit(db, code, date, { expectation: result, note: "行情齐备即产出下一开市日预期，复盘缺失只标缺口" },
      now, persist, artifactOutcome(result));
  }

  if (code === "market_preopen_adjust") {
    if (!deps.marketPreopen) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入大盘盘前调整执行器");
    const result = await deps.marketPreopen(date, deps.runId);
    return emit(db, code, date, { preopen: result, note: "只以正式盘后版为基线；开盘后产出一律非正式" }, now, persist);
  }

  if (code === SECTOR_TASK_CODE) {
    if (!deps.sector) throw new ApiError(409, "EXECUTOR_REQUIRED", "未注入板块分析执行器");
    if (!deps.runId) throw new ApiError(409, "RUN_REQUIRED", "板块分析必须按本次运行快照执行，不接受无运行的调用");
    const result = await deps.sector(date, deps.runId) as {
      status?: string; summary?: { total: number; success: number; failed: number };
      branches?: Array<{ agent_id: string; status: string; error: string | null }>; gaps?: string[];
    };
    // 分支失败不能包装成整次成功：非成功分支的原因进 gaps，runner 据此再领取。
    const failed = (result.branches ?? []).filter((branch) => branch.status !== "success");
    const outcome: TaskOutcome = result.status === "success"
      ? { status: "success", gaps: result.gaps ?? [] }
      : {
        status: result.status === "failed" ? "failed" : "partial",
        gaps: [
          ...(result.gaps ?? []),
          ...failed.map((branch) => `分支 ${branch.agent_id} 未完成：${branch.error ?? branch.status}`),
        ],
      };
    return emit(db, code, date, { sector: result, note: "各 Agent 分支独立出结论；续跑只补未完成分支，不重复占额度" }, now, persist, outcome);
  }

  if (code === "workbench_memory_cleanup") {
    // 只生成归档建议：不写记忆状态、不替用户归档。
    const { listArchiveCandidates, listReverifyDue, readMemoryPolicy } = await import("../memory/service.js");
    const [policy, candidates, reverify] = await Promise.all([
      readMemoryPolicy(db), listArchiveCandidates(db, { now }), listReverifyDue(db, { now }),
    ]);
    return emit(db, code, date, {
      policy,
      suggestions: candidates,
      // 复验提醒与归档建议分开：提醒不停止引用，也不计入归档清单。
      reverify,
      auto_archived: 0,
      note: "本任务只生成归档建议与复验提醒，归档需用户确认",
    }, now, persist);
  }

  if (code === "workbench_collect_daily") {
    if (!deps.collect) throw new ApiError(409, "SOURCE_NOT_INJECTED", "隔离模式下采集器未注入，拒绝访问真实供应商");
    const outcome = await deps.collect(date, deps.runId, now);
    const gaps = outcome.gaps ?? [];
    const optionalGaps = outcome.optional_gaps ?? [];
    return emit(db, code, date, {
      watermarks: outcome.watermarks,
      fetched: outcome.fetched,
      fetch_run_ids: outcome.fetch_run_ids ?? [],
      optional_gaps: optionalGaps,
      note: "水位按股票/指数/期货分别记录；当日已完成则复用，不重复写；30分钟线缺口只记录不阻断",
    }, now, persist, gaps.length > 0 ? { status: "partial", gaps } : SUCCESS);
  }

  if (code === "data_value_candidate") {
    if (!deps.valueCandidate) {
      throw new ApiError(409, "SOURCE_NOT_INJECTED", "价值候选同步需要 collect 能力；当前未装配真实采集");
    }
    const outcome = await deps.valueCandidate(date);
    const gaps = outcome.gaps ?? [];
    return emit(db, code, date, {
      summary: outcome.summary,
      note: "只同步成分、行情、财报、估值与公司行动；不生成旧排名与策略打分",
    }, now, persist, gaps.length > 0 ? { status: "partial", gaps } : SUCCESS);
  }

  if (code === "ops_private_backup") {
    if (!deps.backup) {
      throw new ApiError(409, "BACKUP_NOT_INJECTED", "私有备份未装配：需要备份开关与 backup 权限");
    }
    const outcome = await deps.backup(date);
    const gaps = outcome.gaps ?? [];
    return emit(db, code, date, {
      summary: outcome.summary,
      note: "只导出并校验；不恢复、不删除历史备份、不分发",
    }, now, persist, gaps.length > 0 ? { status: "partial", gaps } : SUCCESS);
  }

  if (code === "workbench_indicators_refresh") {
    if (!deps.indicators) throw new ApiError(409, "SOURCE_NOT_INJECTED", "隔离模式下指标刷新器未注入，拒绝跑真实计算");
    const outcome = await deps.indicators(date);
    return emit(db, code, date, {
      updated: outcome.updated,
      watermarks: outcome.watermarks,
      note: "指标刷新只覆盖信号相关范围；同日重复执行复用上一次结果",
    }, now, persist);
  }

  throw new ApiError(400, "TASK_NOT_SUPPORTED", `${code} 不在工作台单次任务注册表里`);
}
