// 板块盘后定时正式版的后置业务写。
// 只在"正式 + 盘后 + 分支全部完成"的运行上执行：按每 Agent 每交易日 2 只的自动入池额度，
// 用本次冻结分支的真实归属写 workbench_pool_entry（幂等，重试/重复计划不重入），
// 结论通知只登记动作意图，提交后交给既有订阅入队服务，不在事务里外送。
import type pg from "pg";
import type { TransactionDb } from "../../db/transaction.js";
import { addPoolEntry, AGENT_DAILY_NEW_LIMIT } from "../workbench/pool-service.js";
import { readSectorStagedSelection } from "../workbench/submission-service.js";

export interface FormalSectorPoolResult {
  /** 本次真实新增入池的标的（按 Agent 分别计）。 */
  added: string[];
  /** 已有同一来源、按幂等跳过。 */
  idempotent: string[];
  /** 当日额度不足被挡下（不静默丢弃）。 */
  rejected: Array<{ code: string; reason: string }>;
  /** 分支内重复或非法被丢弃。 */
  dropped: Array<{ code: string; reason: string }>;
}

export interface FormalSectorBranch {
  branch_id: string;
  agent_id: string;
  agent_version_id: string;
  status: string;
}

/**
 * 正式版自动入池：只认冻结分支身份与该分支最终回执里的候选，不读旧 artifacts。
 * 额度按 Agent+交易日+来源类型（postclose_auto）计算，盘中手动采纳不占这里。
 */
export async function writeFormalSectorPool(
  client: TransactionDb,
  pool: pg.Pool,
  input: { runId: string; tradeDate: string; branches: FormalSectorBranch[] },
): Promise<FormalSectorPoolResult> {
  const result: FormalSectorPoolResult = { added: [], idempotent: [], rejected: [], dropped: [] };
  for (const branch of input.branches) {
    if (branch.status !== "success") continue;
    const staged = await readSectorStagedSelection(client, {
      runId: input.runId, branchId: branch.branch_id,
    });
    if (!staged.completed && !staged.legacy) continue;
    const picks = staged.candidates ?? [];
    const seen = new Set<string>();
    for (const pick of picks) {
      const code = String(pick.code ?? "").trim();
      const boardCode = String(pick.board_code ?? "").trim();
      if (!code || !boardCode) {
        result.dropped.push({ code: code || "(空)", reason: "候选缺少标的或板块代码" });
        continue;
      }
      if (seen.has(code)) {
        result.dropped.push({ code, reason: "同一分支重复标的，只保留一条" });
        continue;
      }
      seen.add(code);
      const indicators = (pick.indicators ?? [])
        .map((item) => `${item.name} ${item.value}${item.unit ? ` ${item.unit}` : ""}`)
        .join("；");
      const entryNote = pick.entry
        ? `介入：${pick.entry.status}｜条件 ${pick.entry.condition}｜失效 ${pick.entry.invalidation}`
        : "";
      const evidence = [String(pick.reason ?? ""), indicators, entryNote].filter(Boolean).join("；");
      const outcome = await addPoolEntry(pool, {
        instrument_code: code,
        agent_id: branch.agent_id,
        agent_version_id: branch.agent_version_id,
        source_run_id: input.runId,
        board_code: boardCode,
        evidence,
        invalidation: pick.entry?.invalidation ?? "",
        entry_date: input.tradeDate,
        // 新协议靠本次冻结分支与最终回执判定来源，不再要求旧 artifacts 里有这一行
        require_in_artifact: false,
        entry_origin: "postclose_auto",
      }, { client });
      if (outcome.idempotent) result.idempotent.push(code);
      else if (outcome.rejected_reason) result.rejected.push({ code, reason: outcome.rejected_reason });
      else result.added.push(code);
    }
  }
  return result;
}

/** 发布时固定的渠道资格：只记布尔，之后才打开订阅也不补发这条历史结论。 */
export async function sectorConclusionEligibility(
  pool: pg.Pool,
  code: string,
): Promise<{ feishu: boolean; email: boolean }> {
  const { strategyConclusionSubscribed } = await import("../notifications/service.js");
  const { emailConclusionSubscribed } = await import("../notifications/email-service.js");
  return {
    feishu: await strategyConclusionSubscribed(pool, code).catch(() => false),
    email: await emailConclusionSubscribed(pool, code).catch(() => false),
  };
}

export { AGENT_DAILY_NEW_LIMIT };
