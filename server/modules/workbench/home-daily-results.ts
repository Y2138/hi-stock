// H2 首页「当日结果」：当天的复盘、全池关注池复核、自选研究各一行。
// 只聚合既有读面（大盘预期读取、关注池复核工件、自选研究分支工件）；不逐个标的翻历史、
// 不重跑、不写库，也不改两池的业务执行。三块各自读取：一块失败不遮住另外两块。
// 业务状态与读面状态分开；未知计数一律 null，不能显示成零。
import type pg from "pg";
import type { HomeBusinessStatus, HomeDayFacts, HomeRunStateReason } from "./home-briefing-shared.js";
import { POOL_REVIEW_TASK_CODE, WATCH_TASK_CODE } from "./task-codes.js";
import { expectationTaskCodeFor, listExpectations, type ArtifactClass } from "./market-expectation-service.js";

type Db = Pick<pg.Pool, "query">;

export type HomeDailyReason = "market_closed" | HomeRunStateReason | "no_artifact" | null;

export interface HomeDailyBase {
  status: HomeBusinessStatus;
  /** 没有可读产物时的原因；有可读产物就是 null。 */
  reason: HomeDailyReason;
  /** 给页面直接展示的一句说明，不截运行日志当结论。 */
  message: string;
  /** 目标日：北京时间今天。 */
  target_date: string;
  run_id: string | null;
  run_status: string | null;
  trigger_kind: string | null;
  /** 回到原报告或原任务详情；没有可定位的原号就是 null。 */
  link: string | null;
}

export interface HomeRecapResult extends HomeDailyBase {
  formal: boolean | null;
  artifact_class: ArtifactClass | null;
  /** 偏离对照的条数、对照的指数数、记录的缺项数；没有产物时为 null。 */
  deviations: number | null;
  facts: number | null;
  gaps: number | null;
  /** 原文首条偏离的短摘要；原文没有偏离时写明对照数或缺项数。 */
  summary: string | null;
}

export interface HomePoolReviewCounts {
  total: number; success: number; failed: number; pending: number; skipped: number;
  /** 成功来源里判定失效的条数。 */
  invalidated: number;
}

export interface HomePoolReviewResult extends HomeDailyBase {
  /** 全池工件按来源归总；没有全池工件时为 null。单来源手动复核不计入。 */
  counts: HomePoolReviewCounts | null;
}

export interface HomeWatchReportCounts { total: number; success: number; partial: number; failed: number; active: number }

export interface HomeWatchResearchResult extends HomeDailyBase {
  /** 当天按运行号去重的标的报告数；没有报告时为 null。 */
  reports: HomeWatchReportCounts | null;
  /** 最新可读报告对应的自选标的；定位不到为 null。 */
  item_id: string | null;
  instrument_code: string | null;
}

/** 与调度「在途」同一口径。 */
const ACTIVE_STATUSES = new Set(["queued", "acquiring", "running", "committing"]);
const RECAP_TASK_CODE = expectationTaskCodeFor("recap");
const WATCH_DAILY_TASK_CODE = "workbench_watch_daily";
/** 一天内的报告数有限；上限只防异常数据把首页拖慢。 */
const WATCH_RUN_WINDOW = 200;
const SUMMARY_CHARS = 72;

function empty(today: string): HomeDailyBase {
  return {
    status: "unpublished", reason: null, message: "", target_date: today,
    run_id: null, run_status: null, trigger_kind: null, link: null,
  };
}

function closedDay(today: string): HomeDailyBase {
  return {
    ...empty(today), reason: "market_closed",
    message: `${today} 休市，暂无当日复盘与复核。`,
  };
}

/** 只取第一句，过长截断；不把整段日志当摘要。 */
function firstSentence(text: string): string {
  const body = text.trim();
  const at = body.indexOf("。");
  const head = (at > 0 ? body.slice(0, at) : body).trim();
  return head.length > SUMMARY_CHARS ? `${head.slice(0, SUMMARY_CHARS)}…` : head;
}

interface RunRow { run_id: string; status: string; trigger_kind: string }

/** 某任务在目标日最近的一次运行：只用来判断在途/失败，不拿它当产物。 */
async function latestRun(db: Db, jobCode: string, date: string): Promise<RunRow | null> {
  return (await db.query<RunRow>(
    `SELECT r.id::text AS run_id, r.status, r.trigger_kind
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1 AND r.target_date = $2::date
      ORDER BY r.id DESC LIMIT 1`, [jobCode, date])).rows[0] ?? null;
}

/** 有运行却没有产物时的说法：三种任务共用一套口径，各任务只补「没有运行」和「已结束无工件」两句。 */
function missingMessage(label: string, missing: HomeDailyBase, pendingTail: string): string {
  const id = missing.run_id ?? "";
  switch (missing.reason) {
    case "in_flight": return `${label}进行中（运行 #${id}），${pendingTail}`;
    case "planned": return `${label}计划待执行（运行 #${id}）。`;
    case "run_failed": return `最近一次${label}失败（运行 #${id}）。`;
    case "missed": return `${missing.target_date} 的${label}错过计划时刻（运行 #${id}）。`;
    case "cancelled": return `最近一次${label}已取消（运行 #${id}）。`;
    default: return "";
  }
}

/**
 * 没有产物时按最近一次运行的真实状态说明；找不到运行就说未发布，不凭时钟猜「待产出」。
 * 错过计划时刻、已取消、计划待执行都不是「已结束」，各给各的原因，不并进失败或无工件。
 */
function withoutArtifact(base: HomeDailyBase, run: RunRow | null, jobLink: (runId: string) => string): HomeDailyBase {
  if (!run) return { ...base, reason: "no_run" };
  const shared = { ...base, run_id: run.run_id, run_status: run.status, trigger_kind: run.trigger_kind, link: jobLink(run.run_id) };
  if (ACTIVE_STATUSES.has(run.status)) return { ...shared, status: "pending", reason: "in_flight" };
  if (run.status === "planned") return { ...shared, status: "pending", reason: "planned" };
  if (run.status === "failed") return { ...shared, status: "failed", reason: "run_failed" };
  if (run.status === "missed") return { ...shared, status: "failed", reason: "missed" };
  if (run.status === "cancelled") return { ...shared, status: "failed", reason: "cancelled" };
  return { ...shared, reason: "no_artifact" };
}

// ---------------- 复盘 ----------------

export async function readRecapResult(db: Db, input: { today: string; day: HomeDayFacts | null }): Promise<HomeRecapResult> {
  const base = empty(input.today);
  const blank: HomeRecapResult = { ...base, formal: null, artifact_class: null, deviations: null, facts: null, gaps: null, summary: null };
  if (input.day?.is_open === false) return { ...closedDay(input.today), formal: null, artifact_class: null, deviations: null, facts: null, gaps: null, summary: null };
  // 复用大盘预期域的既有读取：与大盘页「复盘结果」同一份来源，深链按原号能打开。
  const versions = await listExpectations(db as pg.Pool, { kind: "recap", date: input.today, limit: 20 });
  const chosen = versions.find((item) => item.formal) ?? versions[0] ?? null;
  if (chosen) {
    const deviations = (Array.isArray(chosen.deviations) ? chosen.deviations : [])
      .map((item) => (typeof item === "string" ? item.trim() : "")).filter(Boolean);
    const gaps = Array.isArray(chosen.gaps) ? chosen.gaps.length : 0;
    const facts = Array.isArray(chosen.facts) ? chosen.facts.length : 0;
    return {
      ...base,
      status: "published",
      run_id: String(chosen.run_id),
      run_status: null,
      formal: chosen.formal === true,
      artifact_class: chosen.artifact_class ?? null,
      deviations: deviations.length,
      facts,
      gaps,
      summary: deviations.length
        ? `${firstSentence(deviations[0]!)}${deviations.length > 1 ? `（共 ${deviations.length} 条）` : ""}`
        : gaps > 0 ? `原文没有记录偏离；记录 ${gaps} 项缺项` : `原文没有记录偏离；对照 ${facts} 个指数`,
      link: `/expectation?date=${input.today}&run=${chosen.run_id}#recap`,
    };
  }
  const missing = withoutArtifact(base, await latestRun(db, RECAP_TASK_CODE, input.today),
    (runId) => `/tasks?code=${RECAP_TASK_CODE}&run=${runId}`);
  const message = missing.reason === "no_run" ? `${input.today} 暂无复盘产物。`
    : missing.reason === "no_artifact" ? "复盘任务已结束，但没有留下当日的复盘产物；历史复盘可进大盘结论页查看。"
      : missingMessage("复盘", missing, "尚未产出复盘结论。");
  return { ...blank, ...missing, message };
}

// ---------------- 关注池全池复核 ----------------

export async function readPoolReviewResult(db: Db, input: { today: string; day: HomeDayFacts | null }): Promise<HomePoolReviewResult> {
  const today = input.today;
  const blank: HomePoolReviewResult = { ...empty(today), counts: null };
  if (input.day?.is_open === false) return { ...closedDay(today), counts: null };
  // 只认全池工件：键是 pool_review:<目标日> 的 pool_review 工件。单来源手动复核（pool_entry_review、
  // scope=entry:<id>）另有一套键，不在这里归总。
  const rows = (await db.query<RunRow & { artifact: { entries?: unknown } | null }>(
    `SELECT r.id::text AS run_id, r.status, r.trigger_kind,
            (SELECT x.value
               FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.artifacts) = 'array' THEN r.artifacts ELSE '[]'::jsonb END) x
              WHERE x->>'kind' = 'pool_review' AND x->>'business_key' = $2
              LIMIT 1) AS artifact
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1 AND r.target_date = $3::date AND r.scope_key = 'global'
      ORDER BY r.id DESC
      LIMIT 10`, [POOL_REVIEW_TASK_CODE, `pool_review:${today}`, today])).rows;

  type Decision = { state?: unknown; verdict?: unknown };
  for (const row of rows) {
    const entries = row.artifact?.entries;
    // 解析器的默认空结构不算「无待复核」：必须真有这份工件才归总。
    if (!row.artifact || !entries || typeof entries !== "object") continue;
    const counts: HomePoolReviewCounts = { total: 0, success: 0, failed: 0, pending: 0, skipped: 0, invalidated: 0 };
    for (const value of Object.values(entries) as Decision[]) {
      if (!value || typeof value !== "object") continue;
      counts.total += 1;
      const state = value.state;
      if (state === "success") {
        counts.success += 1;
        if (value.verdict === "invalidated") counts.invalidated += 1;
      } else if (state === "failed") counts.failed += 1;
      else if (state === "skipped") counts.skipped += 1;
      else counts.pending += 1;
    }
    const done = counts.failed === 0 && counts.pending === 0 && counts.skipped === 0;
    const tally = `成功 ${counts.success}（失效 ${counts.invalidated}）· 失败 ${counts.failed} · 待复核 ${counts.pending}`
      + (counts.skipped > 0 ? ` · 来源已变化 ${counts.skipped}` : "");
    return {
      ...blank,
      status: counts.total === 0 ? "no_work" : done ? "published" : counts.failed === counts.total ? "failed" : "partial",
      reason: null,
      run_id: row.run_id, run_status: row.status, trigger_kind: row.trigger_kind,
      counts,
      message: counts.total === 0 ? "本次全池复核没有需要处理的来源。"
        : done ? `全池复核完成：${tally}。`
          : counts.failed === counts.total ? `全部 ${counts.total} 个来源复核失败，可到任务页重试。`
            : `复核未全部完成：${tally}；未完成的来源可到任务页重试。`,
      link: `/tasks?code=${POOL_REVIEW_TASK_CODE}&run=${row.run_id}`,
    };
  }

  // 没有全池工件：只看全池范围的最近一次运行，单来源手动运行不参与判断。
  const newest: RunRow | null = rows[0] ?? null;
  const missing = withoutArtifact(blank, newest, (runId) => `/tasks?code=${POOL_REVIEW_TASK_CODE}&run=${runId}`);
  return {
    ...missing, counts: null,
    message: missing.reason === "no_run" ? "今天还没有全池复核。"
      : missing.reason === "no_artifact" ? "全池复核已结束，但没有留下逐来源的复核工件，不能据此说「无待复核」。"
        : missingMessage("全池复核", missing, "尚未产出逐来源结论。"),
  };
}

// ---------------- 自选研究 ----------------

interface WatchRunRow extends RunRow { business_key: string | null; report: unknown }

/** 自选研究键：workbench_watch_research:<触发>:<日期>:<标的ID>:<版本摘要>；解析不出标的就返回 null。 */
function watchItemId(businessKey: string | null): string | null {
  const parts = (businessKey ?? "").split(":");
  const id = parts.length >= 5 ? parts[3]! : "";
  return parts[0] === WATCH_TASK_CODE && /^\d+$/u.test(id) ? id : null;
}

/**
 * 分支是否真有正文：输出里有非空文本（理由、判断、正文等）或非空清单（标的、板块等）。
 * 只看模型真的写了一句话或一条结果，不看运行状态：状态是成功而分支没有正文时，不能说「已发布」。
 */
function hasReportBody(output: unknown): boolean {
  if (!output || typeof output !== "object") return false;
  return Object.values(output as Record<string, unknown>).some((value) => {
    if (Array.isArray(value)) return value.length > 0;
    return typeof value === "string" && value.trim() !== "";
  });
}

/** 带 agent_branches 工件且至少一个分支有正文的运行才算一份可读报告。 */
function readableReport(report: unknown): boolean {
  // SQL 取出的是一条工件对象；也兼容传入整个 artifacts 数组（与旧链读取同一形态）。
  const list = Array.isArray(report) ? report : report ? [report] : [];
  const artifact = list.find((item) => (item as { kind?: unknown } | null)?.kind === "agent_branches");
  const slots = (artifact as { slots?: Record<string, { status?: string; output?: unknown }> } | null)?.slots;
  if (!slots || typeof slots !== "object") return false;
  return Object.values(slots).some((slot) => slot && slot.status !== "failed" && hasReportBody(slot.output));
}

export async function readWatchResearchResult(
  db: Db,
  input: { today: string; day: HomeDayFacts | null },
): Promise<HomeWatchResearchResult> {
  const today = input.today;
  const blank: HomeWatchResearchResult = { ...empty(today), reports: null, item_id: null, instrument_code: null };
  if (input.day?.is_open === false) return { ...closedDay(today), reports: null, item_id: null, instrument_code: null };
  // 与自选研究历史同一识别方式：带 agent_branches 工件的运行才是一份标的报告；
  // 定时父任务（workbench_watch_daily）不在这批里，不会被当成一份报告。
  // 工件一并取出，按分支是否真有正文判定这份报告是否可读。
  const rows = (await db.query<WatchRunRow>(
    `SELECT r.id::text AS run_id, r.status, r.trigger_kind,
            (SELECT x->>'business_key'
               FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.artifacts) = 'array' THEN r.artifacts ELSE '[]'::jsonb END) x
              WHERE x->>'kind' = 'agent_branches'
              LIMIT 1) AS business_key,
            (SELECT x
               FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.artifacts) = 'array' THEN r.artifacts ELSE '[]'::jsonb END) x
              WHERE x->>'kind' = 'agent_branches'
              LIMIT 1) AS report
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1 AND r.target_date = $2::date AND r.artifacts @> $3::jsonb
      ORDER BY r.id DESC
      LIMIT ${WATCH_RUN_WINDOW}`, [WATCH_TASK_CODE, today, JSON.stringify([{ kind: "agent_branches" }])])).rows;

  if (rows.length === 0) {
    // 没有报告时看定时父任务（只看旧链的全量运行，新协议的标的运行不算父任务）。
    const parent = (await db.query<RunRow>(
      `SELECT r.id::text AS run_id, r.status, r.trigger_kind
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE d.code = $1 AND r.target_date = $2::date AND r.pipeline_protocol IS NULL AND r.scope_key = 'global'
        ORDER BY r.id DESC LIMIT 1`, [WATCH_DAILY_TASK_CODE, today])).rows[0] ?? null;
    const missing = withoutArtifact(blank, parent, (runId) => `/tasks?code=${WATCH_DAILY_TASK_CODE}&run=${runId}`);
    return {
      ...missing, reports: null, item_id: null, instrument_code: null,
      message: missing.reason === "no_run" ? "今天还没有自选研究报告。"
        : missing.reason === "no_artifact" ? "每日自选研究已执行，但没有生成标的报告（可能没有启用每日复核的标的，或数据未就绪）。"
          : missingMessage("每日自选研究", missing, "尚未产出标的报告。"),
    };
  }

  // 状态只说这次运行跑没跑成，可读性看分支有没有正文：成功但正文为空的不算可读，不能据此说「已发布」。
  const reports: HomeWatchReportCounts = { total: rows.length, success: 0, partial: 0, failed: 0, active: 0 };
  let readableCount = 0;
  let emptyCount = 0;
  let latestReadable: WatchRunRow | null = null;
  let latestEmpty: WatchRunRow | null = null;
  for (const row of rows) {
    if (row.status === "success") reports.success += 1;
    else if (row.status === "partial") reports.partial += 1;
    else if (row.status === "failed") reports.failed += 1;
    else if (row.status !== "missed" && row.status !== "cancelled") reports.active += 1;
    if (readableReport(row.report)) {
      readableCount += 1;
      latestReadable ??= row;
    } else if (row.status === "success" || row.status === "partial") {
      emptyCount += 1;
      latestEmpty ??= row;
    }
  }
  // 一份正文都没有时按最近一次的真实结果说：正文为空 ≠ 全部失败，也不等于还在执行。
  if (readableCount === 0) {
    const activeOnly = reports.active > 0;
    return {
      ...blank,
      status: latestEmpty && !activeOnly ? "unpublished" : activeOnly ? "pending" : "failed",
      reason: latestEmpty && !activeOnly && emptyCount > 0 ? "no_artifact" : activeOnly ? "in_flight" : "run_failed",
      run_id: (latestEmpty ?? rows[0])?.run_id ?? null,
      run_status: (latestEmpty ?? rows[0])?.status ?? null,
      trigger_kind: (latestEmpty ?? rows[0])?.trigger_kind ?? null,
      reports,
      item_id: null, instrument_code: null, link: null,
      message: activeOnly
        ? `${reports.total} 份标的报告仍在执行，尚未产出结论。`
        : emptyCount > 0
          ? `${emptyCount} 份标的报告运行结束但分支没有正文，不算可读结论；可到自选研究页按原报告查看或重试。`
          : `${reports.total} 份标的报告全部失败，可到自选研究页重试。`,
    };
  }
  const itemId = watchItemId(latestReadable?.business_key ?? null) ?? null;
  const instrument = itemId
    ? (await db.query<{ instrument_code: string }>(
      "SELECT instrument_code FROM workbench_watch_item WHERE id = $1::bigint", [itemId])).rows[0]?.instrument_code ?? null
    : null;
  const unfinished = reports.failed > 0 || reports.active > 0 || emptyCount > 0
    || rows.some((row) => row.status === "missed" || row.status === "cancelled");
  // 有正文的只有成功报告、其余仍在执行：这是进行中，不并成「部分成功」。
  const pendingOnly = reports.active > 0 && reports.partial === 0 && reports.failed === 0 && emptyCount === 0
    && rows.every((row) => row.status === "success" || ACTIVE_STATUSES.has(row.status));
  return {
    ...blank,
    // 有可读正文、其余失败、没有正文或未执行时只是部分可用，不冒充完整发布
    status: pendingOnly ? "pending" : unfinished ? "partial" : "published",
    reason: pendingOnly ? "in_flight" : null,
    run_id: latestReadable?.run_id ?? null,
    run_status: latestReadable?.status ?? null,
    trigger_kind: latestReadable?.trigger_kind ?? null,
    reports,
    item_id: itemId,
    instrument_code: instrument,
    message: `${reports.total} 份标的报告：有正文 ${readableCount}`
      + (reports.partial > 0 ? `（其中部分成功 ${reports.partial}）` : "")
      + (emptyCount > 0 ? ` · 正文为空 ${emptyCount}` : "")
      + (reports.failed > 0 ? ` · 失败 ${reports.failed}` : "")
      + (reports.active > 0 ? ` · 进行中 ${reports.active}` : ""),
    link: latestReadable && itemId ? `/watch?item=${itemId}&date=${today}&run=${latestReadable.run_id}` : null,
  };
}
