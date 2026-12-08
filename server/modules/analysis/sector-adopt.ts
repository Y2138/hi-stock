// 盘中板块候选的手动采纳：只在用户显式确认时入池。
// 来源、理由、证据一律取自「本次运行冻结分支 + 该分支已接受的候选回执」，不信客户端文本；
// 额度按「一次板块运行」计，跨流派合计最多 2 只不同标的（同股跨分支返回原归属），
// 只写 entry_origin='intraday_confirmed'，不进入盘后定时自动入池的每 Agent 每日额度。
import type pg from "pg";
import { ApiError, apiErrors } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { readRunSnapshot } from "../../scheduler/frozen-identity.js";
import { readSnapshotForRun } from "./snapshot-service.js";
import { shanghaiDate } from "../../scheduler/time.js";
import { analysisNow } from "./clock.js";
import { ANALYSIS_PIPELINE_SCHEMA } from "./types.js";
import { SECTOR_TASK_CODE } from "../workbench/task-codes.js";
import { addPoolEntry, boardCodeOfSourceRef } from "../workbench/pool-service.js";
import { readSectorStagedSelection } from "../workbench/submission-service.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";

/** 单次板块运行的手动采纳上限（跨流派共享额度，按实际标的去重）。 */
export const INTRADAY_ADOPT_LIMIT = 2;

export interface AdoptInput {
  runId: string;
  /** 选中的冻结分支：来源 Agent 版本按它取，不取 agents[0]。 */
  branchId: string;
  /** 已在服务端接受过的候选回执行 id：候选身份与内容按它复核。 */
  submissionId: string;
  instrumentCode: string;
  boardCode: string;
}

export interface AdoptResult {
  created: boolean;
  instrument_code: string;
  /** 首次采纳时的板块；旧记录解析不出就是 null，不用本次请求补猜。 */
  board_code: string | null;
  entry_id: string | null;
  entry_origin: "intraday_confirmed";
  /** 来源运行/分支/回执与冻结身份：页面据此回显「采纳自哪一支」。 */
  source_run_id: string;
  /** 首次采纳的冻结分支；旧记录未落库时为 null（未知，不伪造）。 */
  branch_id: string | null;
  agent_id: string;
  agent_version_id: string;
  /** 首次采纳时被接受的候选回执；旧记录未落库时为 null（未知，不伪造）。 */
  submission_id: string | null;
  /** 分支与回执都有落库值才算完整首次证据。 */
  provenance_known: boolean;
  used: number;
  remaining: number;
  limit: number;
  reason?: string;
}

interface RunRow {
  id: string;
  target_date: string;
  session_phase: string | null;
  side_effect_policy: string;
  pipeline_protocol: string | null;
  snapshot_id: string | null;
  status: string;
  job_code: string;
}

interface CandidateRow {
  code?: string;
  board_code?: string;
  reason?: string;
  indicators?: Array<{ name?: string; value?: unknown; unit?: string | null }>;
  entry?: { condition?: string; invalidation?: string } | null;
}

/** 采纳证据只从已接受回执拼：用户自己填的说明不进池记录。 */
function evidenceOf(candidate: CandidateRow, provenance: string): string {
  const indicators = (candidate.indicators ?? [])
    .map((item) => `${item.name ?? ""} ${String(item.value ?? "")}${item.unit ? ` ${item.unit}` : ""}`.trim())
    .filter(Boolean)
    .join("；");
  const entry = candidate.entry
    ? `介入条件 ${candidate.entry.condition ?? "—"}｜失效 ${candidate.entry.invalidation ?? "—"}`
    : "";
  return [provenance, String(candidate.reason ?? ""), indicators, entry].filter(Boolean).join("；");
}

export interface AdoptEligibility { eligible: boolean; reason: string | null }

/**
 * 服务端判定"这条运行的候选现在能不能被手动采纳"：页面只展示，
 * 真正的门禁仍在 adoptIntradayCandidate 里按同一口径复核。
 */
export function adoptEligibility(input: {
  pipeline_protocol: string | null; session_phase: string | null; side_effect_policy: string;
  status: string; target_date: string; has_snapshot: boolean;
}, today: string): AdoptEligibility {
  if (input.pipeline_protocol !== ANALYSIS_PIPELINE_SCHEMA) {
    return { eligible: false, reason: "旧协议运行没有冻结分支与候选回执，只能查阅" };
  }
  if (!input.has_snapshot) return { eligible: false, reason: "本次运行没有冻结快照，无法核对候选" };
  if (input.session_phase !== "intraday") return { eligible: false, reason: "仅盘中运行的候选可手动采纳" };
  if (input.side_effect_policy !== "none") return { eligible: false, reason: "本次运行不是零自动副作用口径" };
  if (!["success", "partial"].includes(input.status)) {
    return { eligible: false, reason: `运行状态 ${input.status}，尚未发布结论` };
  }
  if (input.target_date !== today) {
    return { eligible: false, reason: `运行属于 ${input.target_date}，不是今天，不能采纳` };
  }
  return { eligible: true, reason: null };
}

export async function adoptIntradayCandidate(pool: pg.Pool, input: AdoptInput): Promise<AdoptResult> {
  const code = input.instrumentCode.trim().toUpperCase();
  const boardCode = input.boardCode.trim();
  const branchId = input.branchId.trim();
  const submissionId = input.submissionId.trim();
  if (!/^[0-9]{6}\.(SH|SZ|BJ)$/u.test(code)) {
    throw apiErrors.badRequest("instrument_code 必须是 6 位代码加 .SH/.SZ/.BJ");
  }
  if (!boardCode) throw apiErrors.badRequest("board_code 必须提供");
  if (!branchId) throw apiErrors.badRequest("branch_id 必须提供（采纳归属到冻结分支）");
  if (!/^\d+$/u.test(submissionId)) {
    throw apiErrors.badRequest("submission_id 必须提供（候选回执行 id）");
  }
  // 只读实例在进入业务判断前就拒绝，不让执行失败盖住真实原因
  await assertWorkbenchWriteAllowed(pool, "plan");
  const today = shanghaiDate(analysisNow());

  return inServiceTransaction(pool, async (client) => {
    // 同一运行的采纳按运行行加锁：两个会话争同一只/同一额度时串行判定
    const run = (await client.query<RunRow>(
      `SELECT r.id::text, r.target_date::text, r.session_phase, r.side_effect_policy,
              r.pipeline_protocol, r.snapshot_id::text, r.status, d.code AS job_code
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE r.id = $1::bigint FOR UPDATE`, [input.runId])).rows[0];
    if (!run) throw apiErrors.notFound(`运行 ${input.runId} 不存在`);
    if (run.job_code !== SECTOR_TASK_CODE) {
      throw apiErrors.badRequest(`运行 ${input.runId} 不是板块分析运行`);
    }
    if (run.pipeline_protocol !== ANALYSIS_PIPELINE_SCHEMA) {
      throw new ApiError(409, "ADOPT_LEGACY_RUN", "旧协议运行没有冻结分支与回执，不能手动采纳");
    }
    if (run.session_phase !== "intraday") {
      throw new ApiError(409, "ADOPT_INTRADAY_ONLY", "手动采纳只用于盘中板块运行；盘后按自动入池额度执行");
    }
    if (run.side_effect_policy !== "none") {
      throw new ApiError(409, "ADOPT_POLICY_MISMATCH", "本次运行不是零自动副作用口径，拒绝手动采纳");
    }
    if (!["success", "partial"].includes(run.status)) {
      throw new ApiError(409, "ADOPT_RUN_NOT_PUBLISHED", `运行状态 ${run.status}，尚未发布结论`);
    }
    if (run.target_date !== today) {
      throw new ApiError(409, "ADOPT_RUN_EXPIRED", `盘中运行 ${run.id} 的目标日 ${run.target_date} 不是今天（${today}）`);
    }
    const snapshot = await readSnapshotForRun(client, run.id);
    if (!snapshot) throw new ApiError(409, "ADOPT_SNAPSHOT_MISSING", "本次运行没有冻结快照，无法核对候选来源");
    if (snapshot.sessionPhase !== "intraday" || snapshot.tradeDate !== run.target_date) {
      throw new ApiError(409, "ADOPT_SNAPSHOT_MISMATCH", "冻结快照与运行的目标日/时段不一致，拒绝采纳");
    }
    // 冻结身份：分支必须真实存在，来源 Agent/版本按它取
    const runSnapshot = await readRunSnapshot(client, run.id);
    const branch = runSnapshot.agents.find((item) => item.branch_id === branchId);
    if (!branch) {
      throw new ApiError(409, "ADOPT_BRANCH_NOT_FROZEN", `分支 ${branchId} 不在本次运行的冻结身份里`);
    }
    // 分支必须已完成：只有最终回执里的候选才能采纳
    const staged = await readSectorStagedSelection(client, { runId: run.id, branchId });
    if (!staged.completed) {
      throw new ApiError(409, "ADOPT_BRANCH_INCOMPLETE", `分支 ${branchId} 还没有最终完成回执（sector_complete）`);
    }
    // 回执身份：客户端点名的这一行必须是该运行该分支已接受的候选回执，且确实含该标的
    const receipt = (await client.query<{ content: { candidates?: CandidateRow[] } | null }>(
      `SELECT content FROM task_submission
        WHERE id = $1::bigint AND run_id = $2::bigint AND branch_id = $3 AND stage = 'sector_candidates'`,
      [submissionId, run.id, branchId],
    )).rows[0];
    if (!receipt) {
      throw new ApiError(409, "ADOPT_RECEIPT_MISMATCH", "候选回执不属于该运行该分支，拒绝采纳");
    }
    const inReceipt = (receipt.content?.candidates ?? []).some((item) =>
      String(item.code ?? "").toUpperCase() === code && String(item.board_code ?? "") === boardCode);
    if (!inReceipt) {
      throw new ApiError(400, "CANDIDATE_NOT_IN_RECEIPT", `${code}（${boardCode}）不在该回执里`);
    }
    // 最终候选集合以分支累计结果为准：只认最后一版接受结果里的这一只
    const final = (staged.candidates ?? []).find((item) =>
      String(item.code ?? "").toUpperCase() === code && String(item.board_code ?? "") === boardCode);
    if (!final) {
      throw new ApiError(400, "CANDIDATE_NOT_IN_RUN", `${code}（${boardCode}）不在该分支最终接受的候选里`);
    }
    const provenance = `采纳来源：run ${run.id}｜分支 ${branchId}｜回执 ${submissionId}`;
    const evidence = evidenceOf(final, provenance);

    const quota = async (): Promise<string[]> => (await client.query<{ instrument_code: string }>(
      `SELECT DISTINCT instrument_code FROM workbench_pool_entry
        WHERE adopted_from_run_id = $1::bigint AND entry_origin = 'intraday_confirmed'
        ORDER BY instrument_code`, [run.id],
    )).rows.map((row) => row.instrument_code);
    const usedCodes = await quota();
    // 同一运行同一标的（可能来自另一分支）：整条回读首次采纳记录，不扣额、不重复写。
    // 原 run/board/分支/回执/Agent 版本一律取库里那一行，绝不用本次请求的值拼答案。
    const existing = (await client.query<{
      id: string; instrument_code: string; agent_id: string; agent_version_id: string;
      source_ref: string; adopted_from_run_id: string; entry_origin: string;
      adopted_branch_id: string | null; adopted_submission_id: string | null;
    }>(
      `SELECT id::text, instrument_code, agent_id::text, agent_version_id::text, source_ref,
              adopted_from_run_id::text, entry_origin, adopted_branch_id,
              adopted_submission_id::text
         FROM workbench_pool_entry
        WHERE adopted_from_run_id = $1::bigint AND entry_origin = 'intraday_confirmed'
          AND instrument_code = $2 ORDER BY id LIMIT 1`, [run.id, code],
    )).rows[0];
    if (existing) {
      const known = existing.adopted_branch_id !== null && existing.adopted_submission_id !== null;
      return {
        created: false,
        instrument_code: existing.instrument_code,
        board_code: boardCodeOfSourceRef(existing.source_ref),
        entry_id: existing.id,
        entry_origin: "intraday_confirmed",
        source_run_id: existing.adopted_from_run_id,
        branch_id: existing.adopted_branch_id,
        agent_id: existing.agent_id,
        agent_version_id: existing.agent_version_id,
        submission_id: existing.adopted_submission_id,
        provenance_known: known,
        used: usedCodes.length, remaining: Math.max(0, INTRADAY_ADOPT_LIMIT - usedCodes.length),
        limit: INTRADAY_ADOPT_LIMIT,
        reason: known
          ? "本次运行已采纳过该标的，返回原采纳归属"
          : "本次运行已采纳过该标的；首次采纳的分支与回执未落库（旧记录），来源未知",
      };
    }
    if (usedCodes.length >= INTRADAY_ADOPT_LIMIT) {
      throw new ApiError(
        409, "RUN_ADOPT_QUOTA_EXHAUSTED",
        `本次运行已手动采纳 ${usedCodes.length} 只，达到每次 ${INTRADAY_ADOPT_LIMIT} 只上限`,
        { used: usedCodes.length, limit: INTRADAY_ADOPT_LIMIT },
      );
    }
    // 通过关注池领域 service 在本次事务里写入：来源/额度/唯一键都由它维护
    const written = await addPoolEntry(pool, {
      instrument_code: code,
      agent_id: branch.agent_id,
      agent_version_id: branch.agent_version_id,
      source_run_id: run.id,
      board_code: boardCode,
      evidence,
      invalidation: final.entry?.invalidation ?? "",
      entry_date: run.target_date,
      require_in_artifact: false,
      entry_origin: "intraday_confirmed",
      adopted_from_run_id: run.id,
      // 首次来源与写入同事务落库：重复确认时只回读这一行
      adopted_branch_id: branchId,
      adopted_submission_id: submissionId,
      // 手动采纳按"每次运行"限额，不受每 Agent 每日新增额度约束
      enforce_daily_limit: false,
    }, { client });
    const nextUsed = usedCodes.length + (written.idempotent ? 0 : 1);
    return {
      created: !written.idempotent,
      instrument_code: code,
      board_code: boardCode,
      entry_id: written.id || null,
      entry_origin: "intraday_confirmed",
      source_run_id: run.id,
      branch_id: branchId,
      agent_id: branch.agent_id,
      agent_version_id: branch.agent_version_id,
      submission_id: submissionId,
      provenance_known: true,
      used: nextUsed,
      remaining: Math.max(0, INTRADAY_ADOPT_LIMIT - nextUsed),
      limit: INTRADAY_ADOPT_LIMIT,
      ...(written.idempotent ? { reason: "本次运行已采纳过该标的" } : {}),
    };
  });
}

/** 本次运行的手动采纳额度使用情况，供页面展示剩余额度。 */
export async function adoptQuotaOf(
  db: Pick<pg.Pool, "query">,
  runId: string,
): Promise<{ used: number; remaining: number; limit: number; codes: string[] }> {
  const { rows } = await db.query<{ instrument_code: string }>(
    `SELECT DISTINCT instrument_code FROM workbench_pool_entry
      WHERE adopted_from_run_id = $1::bigint AND entry_origin = 'intraday_confirmed'
      ORDER BY instrument_code`,
    [runId],
  );
  const codes = rows.map((row) => row.instrument_code);
  return { used: codes.length, remaining: Math.max(0, INTRADAY_ADOPT_LIMIT - codes.length), limit: INTRADAY_ADOPT_LIMIT, codes };
}
