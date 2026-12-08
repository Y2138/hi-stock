// H1 首页「今日关注板块」：上一开市日盘后产出、适用今天的最新可读板块结论。
// 只读 job_run、analysis_run_index 与既有板块分支读法（旧链分支工件 / 新链运行详情）；
// 不重跑、不写库、不读冻结快照或后台证据，也不拿今天盘中或别的交易日的报告兜底。
import type pg from "pg";
import { SECTOR_TASK_CODE } from "./task-codes.js";
import type { AgentBranchArtifact } from "../agents/branches.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "../analysis/types.js";
import { analysisRunDetail } from "../analysis/api-service.js";
import type { HomeBusinessStatus, HomeDayFacts, HomeRunStateReason } from "./home-briefing-shared.js";

export interface HomeSectorBoard { board_code: string; name: string }

export interface HomeSectorToday {
  status: HomeBusinessStatus;
  /** 没有可读结论时的原因；有可读结论就是 null。 */
  reason: "calendar_unconfirmed" | "market_closed" | "unreadable" | HomeRunStateReason | null;
  /** 给页面直接展示的说明，不携带 SQL 或内部错误细节。 */
  message: string;
  /** 适用日：北京时间今天。 */
  target_date: string;
  /** 产出日：结论实际生成的交易日（上一开市日）。 */
  produced_date: string | null;
  run_id: string | null;
  run_status: string | null;
  /** 旧链运行没有记录正式标记，为 null，不替它判定。 */
  formal: boolean | null;
  trigger_kind: string | null;
  for_date: string | null;
  /** recorded=产物自己记了适用日；calendar=旧产物没记适用日，按冻结协议「适用下一开市日」由日历推出。 */
  for_date_source: "recorded" | "calendar" | null;
  /** legacy=旧链分支工件；pipeline/evidence=统一流水线的已发布结果。 */
  protocol: "legacy" | "pipeline" | "evidence" | null;
  branches_total: number | null;
  /** 已完成且正文可读的分支数。 */
  branches_done: number | null;
  /** 跨分支按标的代码去重的候选数；不是入池数。 */
  candidates: number | null;
  /** 沿报告顺序去重的前三个板块。 */
  boards: HomeSectorBoard[];
  /** 进入原批次：/sectors?date=产出日&run=原号；没有可读结论时指向该次运行的任务页。 */
  link: string | null;
  /** 比可读报告更晚、且本身失败的适用运行：只提示，不顶掉可读报告。 */
  later_failure: { run_id: string; status: string; finished_at: string | null; link: string } | null;
}

interface SectorRunRow {
  run_id: string; status: string; session_phase: string | null; trigger_kind: string;
  pipeline_protocol: string | null; formal: boolean | null; finished_at: string | null;
  index_for_date: string | null; facts_for_date: string | null; has_frozen_facts: boolean;
  published: boolean;
}

interface ApplicableRun { row: SectorRunRow; for_date: string; for_date_source: "recorded" | "calendar" }

interface BranchView {
  total: number;
  done: number;
  boards: HomeSectorBoard[];
  candidateCodes: Set<string>;
}

type Db = Pick<pg.Pool, "query">;

/** 与调度「在途」同一口径：这些状态下运行还没有终态。 */
const ACTIVE_STATUSES = new Set(["queued", "acquiring", "running", "committing"]);
const FINISHED_OK = new Set(["success", "partial"]);
const BOARD_PREVIEW = 3;
/** 一天内的板块运行不会很多；上限只防异常数据把首页拖慢。 */
const RUN_WINDOW = 30;

function isoOrNull(value: unknown): string | null {
  if (value instanceof Date) return Number.isFinite(value.getTime()) ? value.toISOString() : null;
  if (typeof value !== "string" || !value.trim()) return null;
  const at = new Date(value.trim().replace(/([+-]\d{2})$/u, "$1:00"));
  return Number.isFinite(at.getTime()) ? at.toISOString() : null;
}

function text(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function tasksLink(runId: string): string {
  return `/tasks?code=${SECTOR_TASK_CODE}&run=${runId}`;
}

function newView(): BranchView {
  return { total: 0, done: 0, boards: [], candidateCodes: new Set<string>() };
}

/** 同一板块只保留首次出现的位置（原报告顺序），名称缺失就显示原码。 */
function addBoard(view: BranchView, board: unknown): void {
  if (!board || typeof board !== "object") return;
  const item = board as { board_code?: unknown; board_name?: unknown; name?: unknown };
  const code = text(item.board_code);
  if (!code || view.boards.some((kept) => kept.board_code === code)) return;
  view.boards.push({ board_code: code, name: text(item.board_name) || text(item.name) || code });
}

function emptySectorToday(today: string): HomeSectorToday {
  return {
    status: "unpublished", reason: null, message: "", target_date: today, produced_date: null,
    run_id: null, run_status: null, formal: null, trigger_kind: null, for_date: null, for_date_source: null,
    protocol: null, branches_total: null, branches_done: null, candidates: null, boards: [],
    link: null, later_failure: null,
  };
}

/** 旧链：分支结论在 job_run.artifacts 的 agent_branches 工件里，与板块历史读取同一份来源。 */
async function readLegacyBranches(db: Db, runId: string): Promise<BranchView | null> {
  const row = (await db.query<{ artifact: unknown }>(
    `SELECT a.value AS artifact
       FROM job_run r, jsonb_array_elements(CASE WHEN jsonb_typeof(r.artifacts) = 'array' THEN r.artifacts ELSE '[]'::jsonb END) a
      WHERE r.id = $1::bigint AND a->>'kind' = 'agent_branches'
      LIMIT 1`, [runId])).rows[0];
  const slots = (row?.artifact as AgentBranchArtifact | undefined)?.slots;
  if (!slots || typeof slots !== "object") return null;
  const view = newView();
  for (const slot of Object.values(slots)) {
    view.total += 1;
    // 失败或未完成的分支不算结论；成功的分支也要真有产出才算可读。
    if (slot?.status !== "success" || !slot.output || typeof slot.output !== "object") continue;
    view.done += 1;
    const output = slot.output as { sectors?: unknown; instruments?: unknown };
    if (Array.isArray(output.sectors)) for (const board of output.sectors) addBoard(view, board);
    if (Array.isArray(output.instruments)) {
      for (const pick of output.instruments) {
        const code = text((pick as { code?: unknown } | null)?.code);
        if (code) view.candidateCodes.add(code);
      }
    }
  }
  return view;
}

/** 新链：按原号取已发布运行的分支读法，只认已完成且发布成功的分支。 */
async function readPipelineBranches(db: Db, runId: string): Promise<BranchView> {
  const detail = await analysisRunDetail(db as pg.Pool, "sector", runId) as {
    branches?: Array<{
      status: string; completed: boolean;
      boards: Array<{ board_code: string; name: string | null }>;
      candidates: Array<{ instrument_code: string }>;
    }>;
  };
  const view = newView();
  for (const branch of detail.branches ?? []) {
    view.total += 1;
    if (!branch.completed || (branch.status !== "success" && branch.status !== "complete")) continue;
    view.done += 1;
    for (const board of branch.boards ?? []) addBoard(view, board);
    for (const candidate of branch.candidates ?? []) {
      const code = text(candidate?.instrument_code);
      if (code) view.candidateCodes.add(code);
    }
  }
  return view;
}

/**
 * 适用性：产物自己记了适用日就按记录核对；没记适用日的旧产物，
 * 只有带冻结协议（协议定义结论面向目标日的下一开市日）时才能按日历推出，并标明来源。
 * 没有冻结快照的旧手工运行无法证明适用日，不选。
 */
function applicability(row: SectorRunRow, today: string): "recorded" | "calendar" | null {
  const recorded = row.index_for_date ?? row.facts_for_date ?? null;
  if (recorded) return recorded === today ? "recorded" : null;
  // 今天已由日历确认开市，产出日是它之前最近的开市日，所以协议里的「下一开市日」必然就是今天。
  return row.has_frozen_facts ? "calendar" : null;
}

export async function readSectorToday(
  db: Db,
  input: { today: string; day: HomeDayFacts | null },
): Promise<HomeSectorToday> {
  const base = emptySectorToday(input.today);
  // 日历读不到就不猜：按工作日推测会把周末或节后首日指向错误的批次。
  if (!input.day) throw new Error("CALENDAR_UNAVAILABLE");
  if (input.day.is_open === null || !input.day.prev_open) {
    return {
      ...base, reason: "calendar_unconfirmed",
      message: `交易日未确认：${input.today} 或其上一开市日的日历记录缺失，无法定位适用批次。`,
    };
  }
  if (!input.day.is_open) {
    return {
      ...base, reason: "market_closed",
      message: `${input.today} 休市，暂无当日适用的板块结论。`,
    };
  }
  const produced = input.day.prev_open;
  const rows = (await db.query<SectorRunRow>(
    `SELECT r.id::text AS run_id, r.status, r.session_phase, r.trigger_kind, r.pipeline_protocol, r.formal,
            r.finished_at::text AS finished_at,
            i.for_date::text AS index_for_date,
            r.run_snapshot->'facts'->>'for_date' AS facts_for_date,
            (r.run_snapshot->'facts' IS NOT NULL AND jsonb_typeof(r.run_snapshot->'facts') = 'object') AS has_frozen_facts,
            (i.run_id IS NOT NULL) AS published
       FROM job_run r
       JOIN job_definition d ON d.id = r.job_id
       LEFT JOIN analysis_run_index i ON i.run_id = r.id AND i.domain = 'sector'
      WHERE d.code = $1 AND r.target_date = $2::date
      ORDER BY COALESCE(i.published_at, r.finished_at, r.created_at) DESC NULLS LAST, r.id DESC
      LIMIT ${RUN_WINDOW}`, [SECTOR_TASK_CODE, produced])).rows;

  // 只要盘后产出：盘中、盘前、复盘等时段的结论不是「为今天准备」的那一批。旧链运行没有时段列，按盘后读。
  const applicable: ApplicableRun[] = [];
  for (const row of rows) {
    if (row.session_phase !== null && row.session_phase !== "postclose") continue;
    const source = applicability(row, input.today);
    if (!source) continue;
    applicable.push({ row, for_date: source === "recorded" ? (row.index_for_date ?? row.facts_for_date ?? input.today) : input.today, for_date_source: source });
  }

  // 从新到旧找第一条真有可读分支的运行；失败、未发布或空壳不挡住更早的可读报告。
  let chosenIndex = -1;
  let chosenView: BranchView | null = null;
  for (const [index, item] of applicable.entries()) {
    const { row } = item;
    if (!FINISHED_OK.has(row.status)) continue;
    // 新链以发布目录为准：没进目录的运行即使任务成功也还没有可读结论。
    if (row.pipeline_protocol && !row.published) continue;
    const view = row.pipeline_protocol
      ? await readPipelineBranches(db, row.run_id)
      : await readLegacyBranches(db, row.run_id);
    if (!view || view.done === 0) continue;
    chosenIndex = index;
    chosenView = view;
    break;
  }

  if (chosenView && chosenIndex >= 0) {
    const { row, for_date, for_date_source } = applicable[chosenIndex]!;
    const view = chosenView;
    const allDone = view.done === view.total;
    const candidates = view.candidateCodes.size;
    // 比可读报告更晚且失败的适用运行只作提示。
    const later = applicable.slice(0, chosenIndex).find((item) => item.row.status === "failed");
    return {
      ...base,
      status: !allDone ? "partial" : candidates > 0 ? "published" : "no_candidates",
      produced_date: produced,
      run_id: row.run_id,
      run_status: row.status,
      formal: row.pipeline_protocol ? row.formal === true : null,
      trigger_kind: row.trigger_kind,
      for_date,
      for_date_source,
      // 协议列只认两种已登记的取值；出现别的值也按统一流水线读，不冒充旧链。
      protocol: !row.pipeline_protocol ? "legacy"
        : row.pipeline_protocol === ANALYSIS_EVIDENCE_SCHEMA ? "evidence" : "pipeline",
      branches_total: view.total,
      branches_done: view.done,
      candidates,
      boards: view.boards.slice(0, BOARD_PREVIEW),
      link: `/sectors?date=${produced}&run=${row.run_id}`,
      message: !allDone
        ? `部分成功：${view.total - view.done} 个分支失败或未完成${candidates === 0 ? "；已完成的分支暂无候选，未完成分支可能还有结论" : ""}。`
        : candidates === 0 ? "各分支已完成，本次没有选出候选标的。" : "",
      later_failure: later ? {
        run_id: later.row.run_id, status: later.row.status,
        finished_at: isoOrNull(later.row.finished_at), link: tasksLink(later.row.run_id),
      } : null,
    };
  }

  // 没有可读报告：按最新一次适用运行的真实状态说明，不凭时钟猜。
  const newest = applicable[0] ?? null;
  if (!newest) {
    return {
      ...base, status: "unpublished", reason: "no_run", produced_date: produced,
      message: `上一开市日 ${produced} 暂无面向 ${input.today} 的板块结论。`,
    };
  }
  const { row, for_date } = newest;
  const shared = {
    ...base, produced_date: produced, run_id: row.run_id, run_status: row.status,
    trigger_kind: row.trigger_kind, for_date, for_date_source: newest.for_date_source, link: tasksLink(row.run_id),
  };
  if (ACTIVE_STATUSES.has(row.status)) {
    return {
      ...shared, status: "pending", reason: "in_flight",
      message: `上一开市日的板块分析仍在进行（运行 #${row.run_id}），尚未发布结论。`,
    };
  }
  if (row.status === "failed") {
    return {
      ...shared, status: "failed", reason: "run_failed",
      message: `最近一次适用的板块分析 #${row.run_id} 执行失败，暂无可读结论。`,
    };
  }
  // 错过计划时刻、已取消、计划待执行都不是「已结束」：各给各的原因，不并进失败或无工件。
  if (row.status === "missed") {
    return {
      ...shared, status: "failed", reason: "missed",
      message: `上一开市日的板块分析未执行（运行 #${row.run_id}，错过计划时刻，未自动补跑），没有当日适用的结论。`,
    };
  }
  if (row.status === "cancelled") {
    return {
      ...shared, status: "failed", reason: "cancelled",
      message: `最近一次适用的板块分析 #${row.run_id} 已取消，暂无可读结论。`,
    };
  }
  if (row.status === "planned") {
    return {
      ...shared, status: "pending", reason: "planned",
      message: `上一开市日的板块分析计划待执行（运行 #${row.run_id}），尚未发布结论。`,
    };
  }
  return {
    ...shared, status: "unpublished", reason: "unreadable",
    message: `运行 #${row.run_id} 已结束，但还没有已发布的可读分支结论。`,
  };
}
