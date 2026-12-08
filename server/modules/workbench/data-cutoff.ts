// 数据截止点与广度覆盖：只保留仍被预检脚本使用的只读计算。
// 证据时点：引用要求 fetched_at 不晚于声明的数据截止点（目标交易日北京时间 24:00）。
// 正式预案与次日复盘产品已退役，相关生成/发布逻辑随 plan-service 一并删除。
import type pg from "pg";

export const BASELINE_MODEL = "deterministic-baseline-v1";
/** 首期主判断区间：高于 +0.5% 偏多，低于 −0.5% 偏空，其余震荡。 */
export const BIAS_THRESHOLD_PCT = 0.5;

/** 目标交易日北京时间 24:00 对应的 UTC 时刻；作为证据截止点，不是抓取时刻。 */
export function cutoffForTradingDate(date: string): string {
  return `${date}T16:00:00Z`;
}

export async function breadthAtCutoff(
  db: pg.Pool,
  targetDate: string,
  prevDate: string,
  cutoff: string,
): Promise<{ universe: number; comparable: number; ratio: number; usable: boolean }> {
  const { rows } = await db.query<{
    universe: string;
    comparable: string;
  }>(
    `WITH universe AS (
       SELECT i.id FROM market_instrument i
        WHERE i.kind = 'stock' AND i.code NOT LIKE '%.BJ' AND i.lifecycle_status = 'active'
     )
     SELECT (SELECT count(*) FROM universe)::text AS universe,
            (SELECT count(*) FROM universe u
              WHERE EXISTS (SELECT 1 FROM market_bar b
                             WHERE b.instrument_id = u.id AND b.freq = 'day' AND b.bar_date = $1::date
                               AND b.close > 0 AND b.fetched_at IS NOT NULL AND b.fetched_at <= $3::timestamptz)
                AND EXISTS (SELECT 1 FROM market_bar b
                             WHERE b.instrument_id = u.id AND b.freq = 'day' AND b.bar_date = $2::date
                               AND b.close > 0 AND b.fetched_at IS NOT NULL AND b.fetched_at <= $3::timestamptz))::text AS comparable`,
    [targetDate, prevDate, cutoff],
  );
  const universe = Number(rows[0]?.universe ?? 0);
  const comparable = Number(rows[0]?.comparable ?? 0);
  const ratio = universe > 0 ? comparable / universe : 0;
  return { universe, comparable, ratio, usable: universe > 0 && ratio >= 0.95 };
}
