// 06 · 板块分析：当日可用板块覆盖 + 多 Agent 独立分支结论。
// 首期不做资金流；分支互不合并成共识排名；每 Agent 每交易日最多新增 2 只标的，全池不设上限。
import crypto from "node:crypto";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { resolveAgentVersion } from "../agents/service.js";
import {
  readBranchArtifact, summarizeBranches, writeBranchArtifact, upsertBranchSlot,
  type AgentBranchArtifact,
} from "../agents/branches.js";
import { writeBranchSlotLocked } from "../agents/task-service.js";
import { buildSectorMembers, buildSectorRadar, type SectorRadar } from "./sector-radar.js";
import { buildSectorSummary, type SectorSummary } from "./sector-summary.js";
import { ensureWorkbenchTasks } from "./registry.js";
import { addPoolEntry } from "./pool-service.js";
import { SECTOR_TASK_CODE } from "./task-codes.js";
import { createLlmSectorExecutor } from "./llm-agent-executor.js";
import { freezeSectorSummary } from "./sector-evidence.js";

export const SECTOR_SCHEMA = "workbench.sector_analysis.v1";
/** 每个 Agent 每交易日最多新增的标的数；全池不设上限。 */
export const AGENT_DAILY_NEW_LIMIT = 2;

export type SectorCellStatus = "evaluable" | "partial" | "unevaluable";

export interface SectorCell {
  board_code: string;
  board_name: string;
  board_type: string;
  members: number;
  with_bar: number;
  price_ratio: number;
  status: SectorCellStatus;
  gaps: string[];
}

export interface SectorCoverage {
  date: string | null;
  prev_open: string | null;
  cells: SectorCell[];
  summary: { total: number; evaluable: number; partial: number; unevaluable: number };
  gaps: string[];
  /** 首期明确不取资金流，避免把它当筛选条件。 */
  excluded: string[];
}

/** 按成分与日线覆盖把板块分成可评估/部分覆盖/不可评估，不预排榜、不只扫几个热门板块。 */
export function classifySectorCells(radar: SectorRadar): SectorCell[] {
  return [...(radar.industries ?? []), ...(radar.concept_boards ?? [])].map((row) => {
    const gaps: string[] = [...(row.gaps ?? [])];
    let status: SectorCellStatus;
    if (row.members === 0) {
      status = "unevaluable";
      gaps.push("目录有板块但没有成分");
    } else if (row.with_bar === 0) {
      status = "unevaluable";
      gaps.push("成分没有当日日线");
    } else if (row.price_ratio >= 0.95) {
      status = "evaluable";
    } else {
      status = "partial";
      gaps.push(`成分日线覆盖 ${(row.price_ratio * 100).toFixed(2)}%，低于 95%`);
    }
    return {
      board_code: row.board_code, board_name: row.board_name, board_type: row.board_type,
      members: row.members, with_bar: row.with_bar, price_ratio: row.price_ratio, status, gaps,
    };
  });
}

export async function buildSectorCoverage(
  db: pg.Pool,
  requested?: string,
  options: { cutoff?: string } = {},
): Promise<SectorCoverage> {
  // 概念成分与行情都按调用方给的冻结截点取；不给才回落到目标日 24:00 的默认口径。
  const radar = await buildSectorRadar(db, requested, options);
  const cells = classifySectorCells(radar);
  const summary = {
    total: cells.length,
    evaluable: cells.filter((cell) => cell.status === "evaluable").length,
    partial: cells.filter((cell) => cell.status === "partial").length,
    unevaluable: cells.filter((cell) => cell.status === "unevaluable").length,
  };
  // 概念缺快照的口径由雷达逐条给出，这里只补一句总量，避免同一件事报两遍。
  const gaps = [...radar.gaps];
  if (radar.concepts.catalog_only) gaps.push("概念板块没有目标日可用的成分快照，本期只有行业参与评估");
  return {
    date: radar.date, prev_open: radar.prev_open, cells, summary, gaps,
    excluded: ["资金流：首期不取数、不展示，也不作为筛选或入池条件"],
  };
}

export interface SectorCandidate {
  board_code: string;
  board_name: string;
  reason: string;
  evidence: string[];
  counter_evidence: string[];
  invalidation: string;
}

export interface InstrumentPick {
  code: string;
  name: string;
  sector_code: string;
  reason: string;
  evidence: string[];
  invalidation: string;
  close: number | null;
}

export interface SectorBranchOutput {
  sectors: SectorCandidate[];
  instruments: InstrumentPick[];
  /** 空名单是有效结论，不当作失败。 */
  empty_list: boolean;
  empty_reason?: string | null;
  gaps: string[];
  /** 因每 Agent 每日新增上限被挡下的标的。 */
  dropped: Array<{ code: string; reason: string }>;
  /** 入池结果：是否真入池、是否幂等、未入池原因。未入池不得在页面上报成功。 */
  pool_results: PoolResult[];
  no_fund_flow: true;
}

export interface PoolResult {
  code: string;
  pooled: boolean;
  idempotent: boolean;
  reason: string | null;
}

export interface SectorRunInput {
  date: string;
  /** 本次运行冻结的下一开市日：介入结论按它落；缺失时由提交契约报缺，不猜日期。 */
  for_date?: string | null;
  /** 运行器绑定的身份：模型不能自己指定，提交工具据此落 run/branch。 */
  run?: { run_id: string; branch_id: string; stage: "sector"; attempt?: number | null };
  /** 本次冻结的大盘背景（run id/文字/时点）；没有就是不引用，不作门禁。 */
  market_context?: Record<string, unknown> | null;
  /** 新协议：本次运行绑定的不可变快照 id，展开工具只读它。 */
  snapshot_id?: string | null;
  /** prompt_content：该版本冻结的提示词正文（真实执行器据此调用模型，不用硬编码）。 */
  agent: { id: string; version_id: string; version_no: number; model_id: string | null; tools: string[]; prompt_content: string | null };
  coverage: SectorCoverage;
  /** 全量板块首轮摘要：六分支共用同一份冻结版本，成分明细由只读工具按需展开。 */
  summary?: SectorSummary;
  /** 本次运行冻结的板块成分归属：只读工具据此校验标的是否属于该板块。 */
  sector_submission_protocol?: string;
  snapshotMembers?: Record<string, string[]>;
  /** 本次运行的事件截止时点：摘要与工具都按它取值。 */
  cutoff?: string;
  members: Record<string, Awaited<ReturnType<typeof buildSectorMembers>>>;
}

export type SectorExecutor = ((input: SectorRunInput) => Promise<Omit<SectorBranchOutput, "dropped" | "pool_results">>) & {
  generator: "model" | "stub";
};

/** 执行器装配：替身已退役，只装配真实模型执行器；未配置就拒绝。 */
export function resolveSectorExecutor(pool?: pg.Pool): SectorExecutor | undefined {
  const kind = (process.env.WORKBENCH_SECTOR_EXECUTOR ?? "").trim();
  if (kind === "") return undefined;
  if (kind === "stub") {
    // 已退役隔离走查：运行实例不再装配替身执行器
    throw new ApiError(409, "STUB_FORBIDDEN", "运行实例不提供板块替身执行器，请配置 llm");
  }
  if (kind === "llm") {
    if (!pool) throw new ApiError(409, "EXECUTOR_REQUIRED", "接入真实模型执行器需要数据库连接");
    return createLlmSectorExecutor(pool);
  }
  throw new ApiError(501, "EXECUTOR_NOT_CONFIGURED", `未接入的板块执行器：${kind}`);
}

/** 每 Agent 当日已新增的标的数：从同日同任务的已完成分支统计，重试不重复计数。 */
export async function usedDailySlots(
  db: pg.Pool,
  date: string,
  agentId: string,
): Promise<{ used: number; codes: string[] }> {
  const { rows } = await db.query<{ artifacts: unknown[] }>(
    `SELECT artifacts FROM job_run
      WHERE target_date = $1::date AND artifacts @> $2::jsonb`,
    [date, JSON.stringify([{ kind: "agent_branches" }])],
  );
  const codes = new Set<string>();
  for (const row of rows) {
    for (const item of Array.isArray(row.artifacts) ? row.artifacts : []) {
      const branch = item as AgentBranchArtifact;
      if (branch?.kind !== "agent_branches" || !branch.business_key?.startsWith(`${SECTOR_TASK_CODE}:`)) continue;
      for (const slot of Object.values(branch.slots ?? {})) {
        if (slot.agent_id !== agentId || slot.status !== "success") continue;
        const output = slot.output as { instruments?: Array<{ code?: string }> } | null;
        for (const pick of output?.instruments ?? []) if (pick.code) codes.add(pick.code);
      }
    }
  }
  return { used: codes.size, codes: [...codes] };
}

/** 应用每 Agent 每日新增上限：超出的标的记 dropped，不静默丢弃。 */
export function applyDailyLimit(
  output: Omit<SectorBranchOutput, "dropped" | "pool_results">,
  used: number,
  limit = AGENT_DAILY_NEW_LIMIT,
): SectorBranchOutput {
  const allowed = Math.max(0, limit - used);
  const kept: InstrumentPick[] = [];
  const dropped: Array<{ code: string; reason: string }> = [];
  const seen = new Set<string>();
  for (const pick of output.instruments) {
    if (seen.has(pick.code)) {
      dropped.push({ code: pick.code, reason: "同一分支重复标的，只保留一条" });
      continue;
    }
    seen.add(pick.code);
    if (kept.length >= allowed) {
      dropped.push({ code: pick.code, reason: `该 Agent 今日已达新增上限 ${limit} 只（已用 ${used} 只）` });
      continue;
    }
    kept.push(pick);
  }
  return { ...output, instruments: kept, dropped, pool_results: [] };
}

export interface SectorRunView {
  run_id: string;
  date: string;
  status: "success" | "partial" | "failed" | "running";
  summary: { total: number; success: number; failed: number };
  branches: Array<{
    agent_id: string; version_no: number; status: string;
    output?: SectorBranchOutput | null; error: string | null;
  }>;
  gaps: string[];
  reused: boolean;
}

function businessKeyFor(date: string, versionIds: string[]): string {
  return `${SECTOR_TASK_CODE}:${date}:${crypto.createHash("sha256").update([...versionIds].sort().join(",")).digest("hex").slice(0, 12)}`;
}

/** 同任务同日同 Agent 组合已有运行就复用，重跑不重复新增。 */
export type PoolWriter = typeof addPoolEntry;

export async function runSectorAnalysis(
  db: pg.Pool,
  input: { date: string; agent_ids: string[]; executor?: SectorExecutor; poolWriter?: PoolWriter },
): Promise<SectorRunView> {
  const poolWriter: PoolWriter = input.poolWriter ?? addPoolEntry;
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(input.date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  if (input.agent_ids.length === 0) throw new ApiError(400, "BAD_REQUEST", "至少选择一个 Agent");
  // 先判只读：只读实例的写请求直接报 WRITE_READONLY，不让执行器错误盖住真实原因。
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = input.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置板块执行器，拒绝生成（不会用硬编码榜单充数）");
  if (input.agent_ids.length > 6) throw new ApiError(400, "BAD_REQUEST", "单次最多选 6 个 Agent");

  const resolved: Array<Awaited<ReturnType<typeof resolveAgentVersion>>> = [];
  for (const agentId of input.agent_ids) resolved.push(await resolveAgentVersion(db, agentId));
  const key = businessKeyFor(input.date, resolved.map((item) => item.agent_version_id));

  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks[SECTOR_TASK_CODE];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "板块分析任务未注册");

  const coverage = await buildSectorCoverage(db, input.date);
  if (!coverage.date) throw new ApiError(409, "NO_MARKET_DATA", "没有可用日线，无法确定板块分析目标日");
  const members: SectorRunInput["members"] = {};
  for (const cell of coverage.cells.filter((item) => item.status !== "unevaluable")) {
    members[cell.board_code] = await buildSectorMembers(db, cell.board_code, coverage.date);
  }

  const created = await inServiceTransaction(db, async (client) => {
    const existing = await client.query<{ id: string; status: string; artifacts: unknown[] }>(
      `SELECT id::text, status, artifacts FROM job_run
        WHERE job_id = $1::bigint AND target_date = $2::date
          AND artifacts @> $3::jsonb
        ORDER BY id DESC LIMIT 1`,
      [taskId, coverage.date, JSON.stringify([{ kind: "agent_branches", business_key: key }])],
    );
    const found = existing.rows[0];
    if (found) {
      const artifact = readBranchArtifact(found.artifacts, key);
      return { reused: { runId: found.id, artifact, status: found.status }, runId: null };
    }
    let artifact: AgentBranchArtifact = { kind: "agent_branches", business_key: key, slots: {} };
    for (const version of resolved) {
      artifact = upsertBranchSlot(artifact, {
        agent_id: version.agent_id, agent_version_id: version.agent_version_id, version_no: version.version_no,
        status: "queued", attempts: 0, output: null, error: null,
        model: version.model_snapshot ?? null, updated_at: new Date().toISOString(),
      });
    }
    const inserted = await client.query<{ id: string }>(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, created_at)
       VALUES ($1::bigint, $2::date, 'manual', 'running', 0, $3::jsonb, '[]'::jsonb, '', now(), now())
       RETURNING id::text`,
      [taskId, coverage.date, JSON.stringify(writeBranchArtifact([], artifact))],
    );
    return { reused: null, runId: inserted.rows[0]!.id };
  });

  if (created.reused) {
    // 复用运行前先补齐未落盘的 pool_results：中途失败不会漏记，也不需要重新生成结论。
    await backfillBranchPoolResults(db, created.reused.runId);
    const refreshed = await db.query<{ artifacts: unknown[] }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint", [created.reused.runId]);
    const artifact = readBranchArtifact(refreshed.rows[0]?.artifacts ?? created.reused.artifact, key);
    const summary = summarizeBranches(artifact);
    return {
      run_id: created.reused.runId, date: coverage.date, reused: true,
      status: created.reused.status === "success" ? "success" : created.reused.status === "partial" ? "partial" : created.reused.status === "failed" ? "failed" : "running",
      summary: { total: summary.total, success: summary.success, failed: summary.failed },
      branches: Object.values(artifact.slots).map((slot) => ({
        agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
        output: (slot.output as SectorBranchOutput | null) ?? null, error: slot.error,
      })),
      gaps: coverage.gaps,
    };
  }

  const runId = created.runId!;
  let artifact: AgentBranchArtifact = { kind: "agent_branches", business_key: key, slots: {} };
  for (const version of resolved) {
    const base = {
      agent_id: version.agent_id, agent_version_id: version.agent_version_id,
      version_no: version.version_no, model: version.model_snapshot ?? null,
    };
    try {
      const raw = await executor({
        date: coverage.date,
        agent: {
          id: version.agent_id, version_id: version.agent_version_id, version_no: version.version_no,
          model_id: version.model_id, tools: version.tools, prompt_content: version.prompt_content,
        },
        coverage, members,
      });
      const { used } = await usedDailySlots(db, coverage.date, version.agent_id);
      const output = applyDailyLimit(raw, used);
      // 先冻结候选：即使随后入池途中失败，也能从冻结产出补齐，无需重新生成结论。
      artifact = await writeBranchSlotLocked(db, {
        run_id: runId, business_key: key,
        slot: { ...base, status: "running", attempts: 1, output, error: null, updated_at: new Date().toISOString() },
      });
      const poolResults: PoolResult[] = [];
      for (const pick of output.instruments) {
        const added = await poolWriter(db, {
          instrument_code: pick.code,
          agent_id: version.agent_id,
          agent_version_id: version.agent_version_id,
          source_run_id: runId,
          board_code: pick.sector_code,
          entry_date: coverage.date,
          evidence: pick.evidence.join(" · "),
          invalidation: pick.invalidation,
          // 这里的标的来自本分支刚产出的输出，来源核对已在分槽时完成；
          // 按 source_ref 幂等，分支重试不会重复入池。
          require_in_artifact: false,
        });
        poolResults.push({
          code: pick.code, pooled: added.id !== "",
          idempotent: added.idempotent, reason: added.rejected_reason,
        });
      }
      output.pool_results = poolResults;
      artifact = await writeBranchSlotLocked(db, {
        run_id: runId, business_key: key,
        slot: { ...base, status: "success", attempts: 1, output, error: null, updated_at: new Date().toISOString() },
      });
    } catch (error) {
      // 已经冻结候选的分支：保留冻结产出，只标失败，供续跑从冻结候选补齐入池。
      const retained = artifact.slots[base.agent_version_id]?.output ?? null;
      artifact = await writeBranchSlotLocked(db, {
        run_id: runId, business_key: key,
        slot: {
          ...base, status: "failed", attempts: 1, output: retained,
          error: `分支失败：${(error as Error).message}`, updated_at: new Date().toISOString(),
        },
      });
    }
  }

  const branchTotals = summarizeBranches(artifact);
  const status = branchTotals.all_success ? "success" : branchTotals.success > 0 ? "partial" : "failed";
  await db.query("UPDATE job_run SET status = $2, log = $3, finished_at = now() WHERE id = $1::bigint", [
    runId, status,
    `板块分析 ${coverage.date}：成功 ${branchTotals.success}/${branchTotals.total}，失败 ${branchTotals.failed}；每 Agent 每日最多新增 ${AGENT_DAILY_NEW_LIMIT} 只`,
  ]);
  return {
    run_id: runId, date: coverage.date, status, reused: false,
    summary: { total: branchTotals.total, success: branchTotals.success, failed: branchTotals.failed },
    branches: Object.values(artifact.slots).map((slot) => ({
      agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
      output: (slot.output as SectorBranchOutput | null) ?? null, error: slot.error,
    })),
    gaps: coverage.gaps,
  };
}

export interface PoolBackfillEntry {
  agent_version_id: string; code: string; pooled: boolean; idempotent: boolean; reason: string | null;
}

/**
 * 从冻结的分支产出补齐 pool_results：
 * 入池和分支槽是两次提交，若中途失败，这里按 slot 里已冻结的 instruments 重新走幂等入池，
 * 只补 pool_results，不重新生成结论、不改历史结论、不重复扣额度。
 */
export async function backfillBranchPoolResults(
  db: pg.Pool,
  runId: string,
): Promise<{ patched_slots: number; entries: PoolBackfillEntry[] }> {
  const run = await db.query<{ artifacts: unknown[]; target_date: string; side_effect_policy: string }>(
    "SELECT artifacts, target_date::text, side_effect_policy FROM job_run WHERE id = $1::bigint", [runId]);
  const row = run.rows[0];
  if (!row) throw new ApiError(404, "RUN_NOT_FOUND", "板块运行不存在");
  if (row.side_effect_policy === "none") return { patched_slots: 0, entries: [] };
  const entries: PoolBackfillEntry[] = [];
  let patched = 0;
  for (const artifact of Array.isArray(row.artifacts) ? row.artifacts : []) {
    const branch = artifact as AgentBranchArtifact;
    if (branch.kind !== "agent_branches") continue;
    for (const slot of Object.values(branch.slots ?? {})) {
      // success 但没写 pool_results（两次提交中断）；或已冻结候选但停在 running（入池前崩溃）。
      // 入池中途失败的分支可能是 running（入池前崩溃）或 failed（入池时抛错，冻结产出已保留）。
      if (!slot.output) continue;
      if (slot.status !== "success" && slot.status !== "running" && slot.status !== "failed") continue;
      const output = slot.output as SectorBranchOutput;
      const picks = output.instruments ?? [];
      if (picks.length === 0) continue;
      const known = new Map((output.pool_results ?? []).map((item) => [item.code, item]));
      const missing = picks.filter((pick) => !known.has(pick.code));
      if (missing.length === 0) continue;
      const added: PoolResult[] = [];
      for (const pick of missing) {
        const result = await addPoolEntry(db, {
          instrument_code: pick.code,
          agent_id: slot.agent_id,
          agent_version_id: slot.agent_version_id,
          source_run_id: runId,
          board_code: pick.sector_code,
          entry_date: row.target_date,
          evidence: pick.evidence.join(" · "),
          invalidation: pick.invalidation,
          require_in_artifact: false,
        });
        const item: PoolResult = {
          code: pick.code, pooled: result.id !== "", idempotent: result.idempotent, reason: result.rejected_reason,
        };
        added.push(item);
        entries.push({ agent_version_id: slot.agent_version_id, ...item });
      }
      const merged = { ...output, pool_results: [...(output.pool_results ?? []), ...added] };
      await writeBranchSlotLocked(db, {
        run_id: runId, business_key: branch.business_key,
        slot: { ...slot, status: "success", output: merged, updated_at: new Date().toISOString() },
      });
      patched += 1;
    }
  }
  return { patched_slots: patched, entries };
}

/**
 * 调度器认领的板块运行：分支身份一律取本次运行快照，不按当前绑定重解析。
 * 续跑只补没成功的分支：已冻结产出的分支不再调模型，只按冻结候选补齐入池回执。
 */

/** 有界并发：保持结果与错误语义，但同时在跑的分支不超过 limit。 */
/** 板块分支并发上限：默认 2（评审口径「单任务最多并行两支」），可配 1–6。 */
export function sectorBranchParallelism(): number {
  return Math.min(Math.max(Number(process.env.WORKBENCH_SECTOR_BRANCH_PARALLEL ?? 2) || 2, 1), 6);
}

export async function mapWithLimit<T>(items: readonly T[], limit: number, task: (item: T) => Promise<void>): Promise<void> {
  let cursor = 0;
  const workers = Array.from({ length: Math.min(Math.max(limit, 1), items.length || 1) }, async () => {
    for (;;) {
      const index = cursor;
      cursor += 1;
      if (index >= items.length) return;
      await task(items[index]!);
    }
  });
  await Promise.all(workers);
}

export async function runFrozenSectorAnalysis(
  db: pg.Pool,
  input: { runId: string; date: string; executor?: SectorExecutor; poolWriter?: PoolWriter },
): Promise<SectorRunView> {
  const poolWriter: PoolWriter = input.poolWriter ?? addPoolEntry;
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = input.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置板块执行器，拒绝生成（不会用硬编码榜单充数）");
  const { readRunSnapshot, loadFrozenBranch } = await import("../../scheduler/frozen-identity.js");
  const snapshot = await readRunSnapshot(db, input.runId);
  if (snapshot.agents.length === 0) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结分支，拒绝按当前绑定执行");

  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks[SECTOR_TASK_CODE];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "板块分析任务未注册");
  const date = snapshot.target_date || input.date;
  // 用途来自运行快照：只有 normal 才允许新增入池记录；模拟/未知保留回执与预览
  const purpose = await (await import("./market-expectation-service.js")).runPurposeOf(db, input.runId);
  // 历史目标日的补跑按回放处理：结论留在本次运行里，不新增当前活跃关注
  const { shanghaiDate } = await import("../../scheduler/time.js");
  const replayRun = snapshot.target_date < shanghaiDate(new Date());
  const effectiveWriter: PoolWriter = purpose === "normal" && !replayRun && snapshot.side_effect_policy !== "none" ? poolWriter : async (_db, pick) => ({
    id: "", instrument_code: pick.instrument_code, status: "review_required", idempotent: false,
    rejected_reason: replayRun
      ? `历史目标日 ${snapshot.target_date} 的补跑按回放处理，不新增当前关注池`
      : snapshot.side_effect_policy === "none" ? "本次手动运行仅发布结论"
        : purpose === "simulation" ? "模拟运行不入池" : "运行用途未知，拒绝新增入池记录",
  });
  const coverage = await buildSectorCoverage(db, date);
  if (!coverage.date) throw new ApiError(409, "NO_MARKET_DATA", "没有可用日线，无法确定板块分析目标日");
  // 并发分支在闭包里拿不到 coverage.date 的收窄结果，先固定成本地常量
  const analysisDate: string = coverage.date;
  // 首轮摘要按本次运行冻结的截止时点计算一次，六个分支读同一版本。
  const summary = await buildSectorSummary(db, coverage.date, { cutoff: snapshot.cutoff_at });
  // 版本随运行冻结：重试若算出不同版本，说明截止之后数据变了，显式失败而不是混用两份事实。
  await freezeSectorSummary(db, {
    runId: input.runId, date: coverage.date, cutoff: snapshot.cutoff_at, version: summary.version,
  });
  // 冻结的下一开市日：介入结论按它落。缺失时不编日期，交给提交契约报缺。
  const forDate = snapshot.for_date ?? null;
  const members: SectorRunInput["members"] = {};
  for (const cell of coverage.cells.filter((item) => item.status !== "unevaluable")) {
    members[cell.board_code] = await buildSectorMembers(db, cell.board_code, coverage.date);
  }

  const key = businessKeyFor(coverage.date, snapshot.agents.map((agent) => agent.agent_version_id));
  const existing = await db.query<{ artifacts: unknown[] }>(
    "SELECT artifacts FROM job_run WHERE id = $1::bigint", [input.runId]);
  let artifact = readBranchArtifact(existing.rows[0]?.artifacts ?? [], key);
  // 首次执行先把冻结分支登记为 queued，重试时读到的就是原分支集合，不再看当前绑定。
  if (Object.keys(artifact.slots ?? {}).length === 0) {
    for (const branch of snapshot.agents) {
      artifact = await writeBranchSlotLocked(db, {
        run_id: input.runId, business_key: key,
        slot: {
          agent_id: branch.agent_id, agent_version_id: branch.agent_version_id, version_no: branch.version_no,
          status: "queued", attempts: 0, output: null, error: null, model: null,
          updated_at: new Date().toISOString(),
        },
      });
    }
  }

  // 同一次运行的各分支互不依赖：并行跑，并发限在 forkLimit，且只补缺项（已成功的直接跳过）。
  // 每个分支只写自己的槽（writeBranchSlotLocked 行锁合并），并发不会互相覆盖。
  type BranchBrief = (typeof snapshot.agents)[number];
  const runBranch = async (branch: BranchBrief): Promise<void> => {
    const slot = Object.values(artifact.slots ?? {}).find((item) => item.agent_version_id === branch.agent_version_id);
    if (slot?.status === "success" && (slot.output as SectorBranchOutput | null)) return;
    const identity = await loadFrozenBranch(db, { runId: input.runId, branchId: branch.branch_id });
    const base = {
      agent_id: identity.agent_id, agent_version_id: identity.agent_version_id,
      version_no: identity.version_no, model: identity.model_snapshot ?? null,
    };
    const attempts = (slot?.attempts ?? 0) + 1;
    // 已完成提交的分支：不重新请求模型，直接按已接受的提交补齐入池回执。
    // 分批提交的分支以"显式完成"为准；旧的一次性提交仍按原 stage 读。
    const { readSectorStagedSelection, selectionFromStaged } = await import("./submission-service.js");
    let staged = await readSectorStagedSelection(db, { runId: input.runId, branchId: branch.branch_id });
    if (!staged.legacy && !staged.completed) {
      try {
        await executor({
          date: analysisDate,
          // 介入目标日必须来自本次运行冻结的事实：缺了就显式报缺，不能让分支自己猜或空着。
          for_date: forDate ?? undefined,
          run: { run_id: input.runId, branch_id: branch.branch_id, stage: "sector", attempt: attempts },
          agent: {
            id: identity.agent_id, version_id: identity.agent_version_id, version_no: identity.version_no,
            model_id: identity.model_id, tools: identity.tools,
            prompt_content: identity.prompt_content,
          },
          coverage, summary, members,
          sector_submission_protocol: snapshot.sector_submission_protocol,
          snapshotMembers: snapshot.board_members,
          cutoff: snapshot.cutoff_at,
        });
      } catch (error) {
        await writeBranchSlotLocked(db, {
          run_id: input.runId, business_key: key,
          slot: {
            ...base, status: "failed", attempts,
            output: artifact.slots[base.agent_version_id]?.output ?? null,
            error: `分支失败：${(error as Error).message}`, updated_at: new Date().toISOString(),
          },
        });
        return;
      }
      // 完成与否只看持久化回执，不看模型结束语。
      staged = await readSectorStagedSelection(db, { runId: input.runId, branchId: branch.branch_id });
    }
    // 分批分支：只有显式完成才算交完；没完成时把已收批次留在槽里，状态标失败并可回读
    if (!staged.legacy && !staged.completed) {
      await writeBranchSlotLocked(db, {
        run_id: input.runId, business_key: key,
        slot: {
          ...base, status: "failed", attempts,
          output: {
            sectors: (staged.boards ?? []).map((board) => ({
              board_code: board.board_code, board_name: board.board_code,
              reason: board.reason, evidence: board.evidence_refs ?? [],
              counter_evidence: [], invalidation: "",
            })),
            instruments: [], empty_list: false, gaps: [], dropped: [], pool_results: [], no_fund_flow: true,
            received_batches: {
              boards: staged.boards?.length ?? 0,
              candidates: staged.candidates.length,
              candidate_codes: staged.candidates.map((item) => item.code),
              completed: false,
            },
          },
          error: `分支未显式完成：已收板块 ${staged.boards?.length ?? 0} 个、候选 ${staged.candidates.length} 只，`
            + "还差 stage=complete（或一次性提交）；完成以已接受的提交为准",
          updated_at: new Date().toISOString(),
        },
      });
      return;
    }
    const chosen = selectionFromStaged(staged);
    if (!chosen.ok) {
      await writeBranchSlotLocked(db, {
        run_id: input.runId, business_key: key,
        slot: {
          ...base, status: "failed", attempts,
          output: artifact.slots[base.agent_version_id]?.output ?? null,
          error: `分支失败：${chosen.reason}`, updated_at: new Date().toISOString(),
        },
      });
      return;
    }
    const content = chosen.selection as {
      empty_reason?: string | null;
      boards: Array<{ board_code: string; reason: string; evidence_refs: string[] }>;
      candidates: Array<{
        code: string; board_code: string; reason: string; evidence_refs: string[];
        indicators: Array<{ name: string; value: string; unit: string | null; observed_at: string; evidence_ref: string }>;
        entry: { target_date: string; status: "到位" | "待触发"; price_zone: string | null; condition: string; invalidation: string };
      }>;
    };
    const boardNames = new Map(coverage.cells.map((cell) => [cell.board_code, cell.board_name]));
    const memberClose = new Map(Object.values(members)
      .flatMap((detail) => detail.members)
      .map((row) => [row.code, row.close ?? null]));
    const output: SectorBranchOutput = {
      sectors: content.boards.map((board) => ({
        board_code: board.board_code,
        board_name: boardNames.get(board.board_code) ?? board.board_code,
        reason: board.reason,
        evidence: board.evidence_refs ?? [],
        counter_evidence: [],
        invalidation: "",
      })),
      instruments: content.candidates.map((pick) => ({
        code: pick.code,
        name: pick.code,
        sector_code: pick.board_code,
        reason: pick.reason,
        evidence: pick.evidence_refs ?? [],
        invalidation: pick.entry.invalidation,
        close: memberClose.get(pick.code) ?? null,
        indicators: pick.indicators, entry: pick.entry,
      })),
      empty_list: content.candidates.length === 0,
      ...(content.empty_reason ? { empty_reason: content.empty_reason } : {}),
      gaps: coverage.gaps,
      dropped: [],
      pool_results: [],
      no_fund_flow: true,
    };
    const branchAgentId = String(identity.agent_id ?? "");
    const branchVersionId = String(identity.agent_version_id ?? "");
    const { used } = await usedDailySlots(db, analysisDate, branchAgentId);
    const limited = applyDailyLimit({ ...output, instruments: output.instruments }, used);
    await writeBranchSlotLocked(db, {
      run_id: input.runId, business_key: key,
      slot: {
        ...base, status: "running", attempts,
        output: { ...output, instruments: limited.instruments, dropped: limited.dropped },
        error: null, updated_at: new Date().toISOString(),
      },
    });
    const poolResults: PoolResult[] = [];
    for (const pick of limited.instruments) {
      const added = await effectiveWriter(db, {
        instrument_code: pick.code,
        agent_id: branchAgentId,
        agent_version_id: branchVersionId,
        source_run_id: input.runId,
        board_code: pick.sector_code,
        entry_date: analysisDate,
        evidence: pick.evidence.join(" · "),
        invalidation: pick.invalidation,
        require_in_artifact: false,
      });
      poolResults.push({ code: pick.code, pooled: added.id !== "", idempotent: added.idempotent, reason: added.rejected_reason });
    }
    await writeBranchSlotLocked(db, {
      run_id: input.runId, business_key: key,
      slot: {
        ...base, status: "success", attempts,
        output: { ...output, instruments: limited.instruments, dropped: limited.dropped, pool_results: poolResults },
        error: null, updated_at: new Date().toISOString(),
      },
    });
    };

  const forkLimit = Math.min(sectorBranchParallelism(), snapshot.agents.length || 1);
  await mapWithLimit(snapshot.agents, forkLimit, runBranch);
  // 冻结候选已全部落盘后再补入池回执：首笔已入池就中断的运行在这里收敛，不重复占额度。
  await backfillBranchPoolResults(db, input.runId);
  const refreshed = await db.query<{ artifacts: unknown[]; status: string }>(
    "SELECT artifacts, status FROM job_run WHERE id = $1::bigint", [input.runId]);
  artifact = readBranchArtifact(refreshed.rows[0]?.artifacts ?? [], key);
  // 运行状态由调度器收敛：这里只写分支槽，避免和 runner 的 requeue/finish 抢同一条记录。
  const branchTotals = summarizeBranches(artifact);
  const status = branchTotals.all_success ? "success" : branchTotals.success > 0 ? "partial" : "failed";
  return {
    run_id: input.runId, date: coverage.date, reused: false, status,
    summary: { total: branchTotals.total, success: branchTotals.success, failed: branchTotals.failed },
    branches: Object.values(artifact.slots).map((slot) => ({
      agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
      output: (slot.output as SectorBranchOutput | null) ?? null, error: slot.error,
    })),
    gaps: coverage.gaps,
  };
}

/**
 * 某交易日的板块分析运行记录：供页面回读，不重跑。
 * for_date 是运行入队时冻结的「结论适用日」（= nextOpen(分析日)）：首页要拿面向今天的那批批次，
 * 只能按 for_date 过滤，不能拿分析日当场交易日的口径凑。
 */
export async function listSectorRuns(
  db: pg.Pool,
  options: { date?: string; forDate?: string; limit?: number } = {},
): Promise<Array<{ run_id: string; date: string; for_date: string | null; status: string; created_at: string; branches: unknown[] }>> {
  const params: unknown[] = [SECTOR_TASK_CODE];
  let filter = "";
  if (options.date) { params.push(options.date); filter += ` AND r.target_date = $${params.length}::date`; }
  // 先过滤再分页：否则 limit 之后才筛，会把该日其它批次挤掉
  if (options.forDate) { params.push(options.forDate); filter += ` AND r.run_snapshot->'facts'->>'for_date' = $${params.length}`; }
  params.push(Math.min(Math.max(options.limit ?? 10, 1), 50));
  const { rows } = await db.query<{
    run_id: string; date: string; for_date: string | null; status: string; created_at: string; artifacts: unknown[];
  }>(
    `SELECT r.id::text AS run_id, r.target_date::text AS date, r.run_snapshot->'facts'->>'for_date' AS for_date,
            r.status, to_char(r.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at, r.artifacts
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1${filter}
      ORDER BY r.id DESC LIMIT $${params.length}`,
    params,
  );
  return rows.map((row) => {
    const artifact = (Array.isArray(row.artifacts) ? row.artifacts : [])
      .find((item) => (item as { kind?: string }).kind === "agent_branches") as AgentBranchArtifact | undefined;
    return {
      run_id: row.run_id, date: row.date, for_date: row.for_date, status: row.status, created_at: row.created_at,
      branches: Object.values(artifact?.slots ?? {}).map((slot) => ({
        agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
        output: slot.output ?? null, error: slot.error, model: slot.model ?? null,
      })),
    };
  });
}
