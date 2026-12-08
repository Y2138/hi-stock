// 首页扩展块（今日关注板块、当日结果）共用的口径：业务状态与日历事实。
// 这些块只读已经落库的运行、产物和日历；不重跑、不写库，也不读冻结快照或后台证据。
// 「今天」是北京时间的自然日；上一开市日只认 market_trading_day 的显式记录，不按工作日推测，
// 不用减一天，也不拿盘中报告或别的交易日兜底。
import type pg from "pg";

/**
 * 业务状态与读面状态分开：blocks.*.state 只说这一块读没读成（ok/empty/error），
 * status 说业务上到底有没有结论。未知计数一律 null，不能显示成零。
 */
export type HomeBusinessStatus =
  /** 全部分支完成且有候选。 */
  | "published"
  /** 部分分支完成、其余失败或未完成。 */
  | "partial"
  /** 全部分支完成且没有候选（合法的空名单）。 */
  | "no_candidates"
  /** 真实产物明确为空，没有需要处理的对象。 */
  | "no_work"
  /** 运行在途或计划待执行，尚未产出。 */
  | "pending"
  /** 最近一次运行失败、未执行或已取消，没有可读结论；具体是哪种见 reason。 */
  | "failed"
  /** 还没有可读产物（含日历未确认、休市、未发布）。 */
  | "unpublished";

/**
 * 有运行却没有可读产物时的原因，各区块共用同一套口径：
 * 错过计划时刻、已取消、计划待执行都不是「失败」也不是「已结束」，各给各的原因。
 */
export type HomeRunStateReason =
  | "no_run"
  | "in_flight"
  /** 正式计划已排但尚未放行。 */
  | "planned"
  | "run_failed"
  /** 服务停机期间错过计划时刻，未自动补跑。 */
  | "missed"
  | "cancelled";

export interface HomeDayFacts {
  /** 今天在日历里的开市标记；日历没有这一行就是 null（交易日未确认）。 */
  is_open: boolean | null;
  /** 今天之前最近的一个开市日；日历里没有就是 null。 */
  prev_open: string | null;
}

export async function readHomeDayFacts(db: Pick<pg.Pool, "query">, today: string): Promise<HomeDayFacts> {
  const row = (await db.query<{ is_open: boolean | null; prev_open: string | null }>(
    `SELECT (SELECT is_open FROM market_trading_day WHERE trade_date = $1::date) AS is_open,
            (SELECT max(trade_date)::text FROM market_trading_day WHERE is_open AND trade_date < $1::date) AS prev_open`,
    [today])).rows[0];
  return { is_open: row?.is_open ?? null, prev_open: row?.prev_open ?? null };
}

/**
 * 一次首页请求内只读一次日历，几个扩展块共用同一份口径。
 * 读失败返回 null：需要日历的块按读取失败处理，不强塞默认值。
 */
export function homeDayFactsReader(db: Pick<pg.Pool, "query">, today: string): () => Promise<HomeDayFacts | null> {
  let pending: Promise<HomeDayFacts | null> | null = null;
  return () => {
    if (!pending) pending = readHomeDayFacts(db, today).catch(() => null);
    return pending;
  };
}
