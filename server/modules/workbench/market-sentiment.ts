// 近三日情绪：涨停/跌停/炸板、连板梯队与最高板，以及按相邻开市日逐标的核对的晋级率。
// 口径只做可复算的聚合：不把采集缺项当 0，不把 ladder 快照的 30 个日期项当 30 只连板，
// 分母是上一开市日「可核、可参与」的同口径涨停标的。
import type pg from "pg";

const LADDER_TIERS = ["two_board", "three_board", "four_board", "five_board", "six_board", "seven_over"] as const;

export interface LimitDayStat {
  date: string;
  limit_up: number | null;
  limit_down: number | null;
  limit_break: number | null;
  ladder: Record<string, number> | null;
  highest_board: number | null;
  /** 各数据集的采集回执状态：success 才算可核，其余是缺项。 */
  coverage: Record<string, string>;
  missing: string[];
}

export interface PromotionTier {
  tier: string;
  denominator: number;
  promoted: number;
  rate_pct: number;
}

export interface PromotionStat {
  from: string;
  to: string;
  denominator: number | null;
  promoted: number | null;
  rate_pct: number | null;
  by_tier: PromotionTier[] | null;
  note: string;
  missing: string[];
}

export interface SentimentTrend {
  days: LimitDayStat[];
  promotions: PromotionStat[];
  note: string;
}

interface UpRow { instrument_id: string; streak_count: number | null; is_st: boolean | null }

const tierOf = (streak: number | null): string => {
  if (streak === null || !Number.isFinite(streak)) return "未知";
  if (streak <= 1) return "首板";
  if (streak >= 5) return "5板及以上";
  return `${streak}板`;
};

/**
 * ladder 快照：item 是「日期项」数组（30 个交易日），不是 30 只连板。
 * 取 date 等于目标日的那一项，按 boards 各梯队统计只数与最高板。
 */
function ladderOf(raw: unknown, date: string): { ladder: Record<string, number>; highest: number | null } | null {
  const items = (raw as { item?: unknown[] } | null)?.item;
  if (!Array.isArray(items)) return null;
  const hit = items.find((entry) => (entry as { date?: string }).date === date) as
    | { boards?: Record<string, Array<{ board_num?: number }>> }
    | undefined;
  if (!hit?.boards || !LADDER_TIERS.some((tier) => Array.isArray(hit.boards?.[tier]))) return null;
  const ladder: Record<string, number> = {};
  let highest: number | null = null;
  for (const tier of LADDER_TIERS) {
    const rows = hit.boards[tier];
    if (!Array.isArray(rows)) continue;
    ladder[tier] = rows.length;
    for (const row of rows) {
      const num = typeof row.board_num === "number" ? row.board_num : null;
      if (num !== null && (highest === null || num > highest)) highest = num;
    }
  }
  return { ladder, highest };
}

/** 成功回执与现存名单相符才可核。后来的空失败回执不应该遮盖已采事实。 */
export async function readLimitDay(db: pg.Pool, date: string, cutoff?: string): Promise<LimitDayStat> {
  const { rows } = await db.query<{ dataset: string; status: string; n: number }>(
    `WITH facts AS (
       SELECT event_type, count(*)::int AS n, max(fetched_at) AS latest
         FROM market_limit_event WHERE trade_date = $1::date
          AND ($2::timestamptz IS NULL OR fetched_at <= $2::timestamptz)
        GROUP BY event_type
     ), datasets(dataset, event_type) AS (
       VALUES ('limit_up', 'up'), ('limit_down', 'down'), ('limit_break', 'break')
     )
     SELECT d.dataset, COALESCE(f.n, 0) AS n,
            CASE WHEN receipt.verified THEN 'success'
                 WHEN receipt.status = 'success' THEN 'inconsistent'
                 ELSE COALESCE(receipt.status, 'missing') END AS status
       FROM datasets d LEFT JOIN facts f ON f.event_type = d.event_type
       LEFT JOIN LATERAL (
         SELECT r.status, (r.status = 'success' AND r.finished_at IS NOT NULL
                  AND r.row_count = COALESCE(f.n, 0)
                  AND (f.latest IS NULL OR r.finished_at >= f.latest)) AS verified
           FROM market_special_sync_run r
          WHERE r.target_date = $1::date AND r.dataset = d.dataset
            AND ($2::timestamptz IS NULL OR (r.started_at <= $2::timestamptz
                 AND (r.finished_at IS NULL OR r.finished_at <= $2::timestamptz)))
          ORDER BY verified DESC NULLS LAST, r.id DESC LIMIT 1
       ) receipt ON true`, [date, cutoff ?? null],
  );
  const coverage: Record<string, string> = Object.fromEntries(rows.map((row) => [row.dataset, row.status]));
  const count = (key: string) => rows.find((row) => row.dataset === key && row.status === "success")?.n ?? null;
  // 连板接口返回多日窗口，按实际包含的交易日检索，仍受资料的可得时点限制。
  const { rows: ladderRows } = await db.query<{ ladder: unknown }>(
    `SELECT ladder FROM market_limit_ladder_snapshot
      WHERE coverage_start <= $1::date AND coverage_end >= $1::date
        AND ($2::timestamptz IS NULL OR fetched_at <= $2::timestamptz)
        AND ladder->'item' @> jsonb_build_array(jsonb_build_object('date', $1::date::text))
      ORDER BY (target_date = $1::date) DESC, fetched_at DESC, id DESC LIMIT 1`, [date, cutoff ?? null],
  );
  const ladder = ladderOf(ladderRows[0]?.ladder, date);
  coverage.limit_ladder = ladder ? "success" : "missing";
  const labels: Record<string, string> = { limit_up: "涨停名单", limit_down: "跌停名单", limit_break: "炸板名单", limit_ladder: "连板梯队" };
  return {
    date, coverage,
    limit_up: count("limit_up"), limit_down: count("limit_down"), limit_break: count("limit_break"),
    ladder: ladder?.ladder ?? null, highest_board: ladder?.highest ?? null,
    missing: Object.entries(labels).filter(([key]) => coverage[key] !== "success").map(([, label]) => label),
  };
}

/** 某开市日的涨停名单（逐标的），供晋级率按个体核对。 */
async function upRows(db: pg.Pool, date: string, cutoff?: string): Promise<UpRow[]> {
  const { rows } = await db.query<UpRow>(
    `SELECT instrument_id::text, streak_count, is_st
       FROM market_limit_event
      WHERE trade_date = $1::date AND event_type = 'up'
        ${cutoff ? "AND fetched_at <= $2::timestamptz" : ""}`,
    cutoff ? [date, cutoff] : [date],
  );
  return rows;
}

/** 晋级：次日仍涨停且连续天数恰好 +1（同一供应商、同一范围、同一口径）。 */
export function promotionBetween(
  prev: UpRow[], cur: UpRow[], from: string, to: string, prevCoverage: string, curCoverage: string,
): PromotionStat {
  const missing: string[] = [];
  if (prevCoverage !== "success") {
    return {
      from, to, denominator: null, promoted: null, rate_pct: null, by_tier: null,
      note: `上一开市日 ${from} 的涨停名单未成功采集（${prevCoverage}），晋级率缺项，不按 0 计`,
      missing: [`${from} 涨停名单`],
    };
  }
  if (curCoverage !== "success") {
    return {
      from, to, denominator: prev.length, promoted: null, rate_pct: null, by_tier: null,
      note: `${to} 的涨停名单未成功采集（${curCoverage}），晋级率缺项，不按 0 计`,
      missing: [`${to} 涨停名单`],
    };
  }
  if (prev.length === 0) {
    return {
      from, to, denominator: 0, promoted: 0, rate_pct: null, by_tier: [],
      note: `${from} 采集成功且确无涨停标的，分母为 0，晋级率无意义（不是缺项）`,
      missing,
    };
  }
  const curById = new Map(cur.map((row) => [row.instrument_id, row]));
  const tiers = new Map<string, { denominator: number; promoted: number }>();
  let promoted = 0;
  for (const row of prev) {
    const tier = tierOf(row.streak_count);
    const bucket = tiers.get(tier) ?? { denominator: 0, promoted: 0 };
    bucket.denominator += 1;
    const next = curById.get(row.instrument_id);
    // 次日仍在涨停名单，且连板高度恰好加一，才算晋级；只是"还在名单里"不算
    if (next && row.streak_count !== null && next.streak_count === row.streak_count + 1) {
      bucket.promoted += 1;
      promoted += 1;
    }
    tiers.set(tier, bucket);
  }
  return {
    from, to,
    denominator: prev.length,
    promoted,
    rate_pct: Math.round((promoted / prev.length) * 10000) / 100,
    by_tier: [...tiers.entries()].map(([tier, value]) => ({
      tier, denominator: value.denominator, promoted: value.promoted,
      rate_pct: value.denominator > 0 ? Math.round((value.promoted / value.denominator) * 10000) / 100 : 0,
    })),
    note: `分母=${from} 采集成功且可参与的同口径涨停标的；晋级=次日仍涨停且连续天数恰好 +1`,
    missing,
  };
}

/**
 * 近 N 个开市日情绪：逐日计数与梯队，以及相邻两日的晋级率。
 * 严格用 cutoff 取数；缺前一日样本时明确标缺，不拿聚合快照或采集缺项当 0。
 */
export async function sentimentTrend(
  db: pg.Pool, dateValue: string, days = 3, cutoff?: string,
): Promise<SentimentTrend> {
  // 多取一天：窗口首日的晋级率需要前一日名单，缺就明确标缺，而不是整条不出现
  const { rows: dayRows } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day
      WHERE is_open AND trade_date <= $1::date ORDER BY trade_date DESC LIMIT $2`,
    [dateValue, days + 1],
  );
  const all = dayRows.map((row) => row.d).reverse();
  const ordered = all.slice(-days);
  const stats: LimitDayStat[] = [];
  const upByDay = new Map<string, UpRow[]>();
  for (const date of ordered) {
    const stat = await readLimitDay(db, date, cutoff);
    stats.push(stat);
    upByDay.set(date, stat.coverage.limit_up === "success" ? await upRows(db, date, cutoff) : []);
  }
  const promotions: PromotionStat[] = [];
  // 用多取的那一天做窗口首日的前置：算不出就按缺项写出来
  const baseline = all.length > ordered.length ? all[0]! : null;
  if (baseline) {
    const before = await readLimitDay(db, baseline, cutoff);
    promotions.push(promotionBetween(
      await upRows(db, baseline, cutoff), upByDay.get(ordered[0]!) ?? [],
      baseline, ordered[0]!, before.coverage.limit_up!, stats[0]!.coverage.limit_up!,
    ));
  }
  for (let i = 1; i < ordered.length; i += 1) {
    const prevDate = ordered[i - 1]!, curDate = ordered[i]!;
    promotions.push(promotionBetween(
      upByDay.get(prevDate) ?? [], upByDay.get(curDate) ?? [],
      prevDate, curDate, stats[i - 1]!.coverage.limit_up!, stats[i]!.coverage.limit_up!,
    ));
  }
  return {
    days: stats,
    promotions,
    note: "连板梯队按快照内实际日期取值；两日名单均可核才计算晋级率，覆盖缺口保留为空",
  };
}
