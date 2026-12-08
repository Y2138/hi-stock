// 板块盘后终态自补：旧独立采集不运行时，板块分析在取数阶段自己补齐当日缺的收盘数据。
// 只补板块真正需要的三项终态：沪深300 日线（相对强弱基准）、板块指数日线、在效成分的成员日线；
// 先探水位，只补缺项，补后按实际覆盖重新探测；当天已齐时是 0 次外采。
// 复用大盘同一条领域日更服务（范围解析 + 日线写入/写锁），不新造采集实现。
import type pg from "pg";
import { resolveDailyUpdateScope } from "../../scheduler/runner.js";
import { dailyMarketUpdate, type ServiceDeps } from "../../datasource/service.js";

export const SECTOR_BENCHMARK_CODE = "000300.SH";

export interface SectorTerminalCoverage {
  /** 目标日沪深300 日线是否可用。 */
  benchmark: boolean;
  boardTotal: number;
  /** 目标日缺板块指数日线的板块代码。 */
  boardMissing: string[];
  memberTotal: number;
  /** 目标日缺日线的在效成分代码（去重）。 */
  memberMissing: string[];
  /** 目标日已落库数据的最晚入库时刻：冻结边界不得早于它。 */
  maxFetchedAt: string | null;
}

export interface SectorTerminalResult {
  filled: string[];
  gaps: string[];
  /** 本次缺项里仍然没有目标日终态的（按缺项本身逐条核，不随截点换集合）。 */
  stillMissing: { benchmark: boolean; boards: string[]; members: string[] };
  /** 缺项口径的分母（探测时点的在效板块/成分总数）。 */
  totals: { boardTotal: number; memberTotal: number };
  /** 冻结边界（不早于本次实际写入时刻）。 */
  boundary: string;
}

export interface EnsureSectorTerminalInput {
  tradeDate: string;
  jobRunId: string;
  /** 本次分析的起始时钟（ISO）：以此为探测水位，补缺后向前延到真实写入时刻。 */
  cutoff: string;
}

function cutoffOf(value: string | Date): string {
  return value instanceof Date ? value.toISOString() : value;
}

/** 目标日终态水位：基准指数、板块指数、在效成分日线各自的分子分母与缺项。 */
export async function probeSectorTerminalCoverage(
  db: Pick<pg.Pool, "query">,
  tradeDate: string,
  cutoff: string | Date,
): Promise<SectorTerminalCoverage> {
  const cut = cutoffOf(cutoff);
  const benchmark = await db.query<{ ok: boolean }>(
    `SELECT EXISTS (
       SELECT 1 FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date
          AND b.close > 0 AND b.fetched_at <= $3::timestamptz
     ) AS ok`,
    [SECTOR_BENCHMARK_CODE, tradeDate, cut],
  );
  // 板块指数日线：分子是已落库的，分母是当前在效板块；缺哪个板块就点名。
  const boards = await db.query<{ total: number; missing: string[] | null; max_fetched: string | null }>(
    `SELECT count(*)::int AS total,
            array_agg(i.code ORDER BY i.code) FILTER (WHERE bar.instrument_id IS NULL) AS missing,
            max(bar.fetched_at)::text AS max_fetched
       FROM market_board mb
       JOIN market_instrument i ON i.id = mb.instrument_id
       LEFT JOIN market_bar bar ON bar.instrument_id = mb.instrument_id AND bar.freq = 'day'
         AND bar.bar_date = $1::date AND bar.close > 0 AND bar.fetched_at <= $2::timestamptz
      WHERE mb.active`,
    [tradeDate, cut],
  );
  // 在效成分：行业按目标日有效的归属，概念按截止前最近一次不可变成分快照，与覆盖/摘要同一口径。
  const members = await db.query<{ total: number; missing: string[] | null; max_fetched: string | null }>(
    `WITH target AS (SELECT $1::date AS d, $2::timestamptz AS cut),
     industry AS (
       SELECT mem.member_instrument_id AS stock_id
         FROM market_board b
         JOIN market_board_membership mem ON mem.board_instrument_id = b.instrument_id
         CROSS JOIN target t
        WHERE b.active AND b.board_type = 'industry'
          AND mem.effective_from <= t.d AND (mem.effective_to IS NULL OR mem.effective_to > t.d)
     ),
     concept AS (
       SELECT mem.member_instrument_id AS stock_id
         FROM market_concept c CROSS JOIN target t
         JOIN LATERAL (
           SELECT s.id FROM market_concept_snapshot s
            WHERE s.concept_id = c.id AND s.available_at <= t.cut
              AND (s.effective_date IS NULL OR s.effective_date <= t.d)
            ORDER BY s.available_at DESC, s.id DESC LIMIT 1
         ) latest ON true
         JOIN market_concept_snapshot_member mem ON mem.snapshot_id = latest.id
        WHERE c.status = 'active'
     ),
     current_members AS (
       SELECT DISTINCT stock_id FROM industry UNION SELECT stock_id FROM concept
     )
     SELECT count(*)::int AS total,
            array_agg(i.code ORDER BY i.code) FILTER (WHERE bar.instrument_id IS NULL) AS missing,
            max(bar.fetched_at)::text AS max_fetched
       FROM current_members m
       JOIN market_instrument i ON i.id = m.stock_id
       LEFT JOIN market_bar bar ON bar.instrument_id = m.stock_id AND bar.freq = 'day'
         AND bar.bar_date = $1::date AND bar.close > 0 AND bar.fetched_at <= $2::timestamptz`,
    [tradeDate, cut],
  );
  const rowOf = (rows: Array<{ total: number; missing: string[] | null; max_fetched: string | null }>) => rows[0]
    ?? { total: 0, missing: [] as string[], max_fetched: null as string | null };
  const boardRow = rowOf(boards.rows);
  const memberRow = rowOf(members.rows);
  const stamps = [boardRow.max_fetched, memberRow.max_fetched].filter((item): item is string => Boolean(item));
  const maxFetchedAt = stamps.length === 0
    ? null
    : stamps.reduce((latest, item) => (Date.parse(item) > Date.parse(latest) ? item : latest));
  return {
    benchmark: benchmark.rows[0]?.ok === true,
    boardTotal: Number(boardRow.total ?? 0),
    boardMissing: (boardRow.missing ?? []).filter(Boolean),
    memberTotal: Number(memberRow.total ?? 0),
    memberMissing: (memberRow.missing ?? []).filter(Boolean),
    maxFetchedAt,
  };
}

/**
 * 补当日缺的板块终态。只补缺项：已齐不调用任何采集服务；
 * 缺项先按现有日更范围解析（不越界补采），再用既有日更服务写库，最后按实际覆盖复探。
 */
export async function ensureSectorTerminalSelf(
  pool: pg.Pool,
  input: EnsureSectorTerminalInput,
  deps: ServiceDeps = {},
): Promise<SectorTerminalResult> {
  const before = await probeSectorTerminalCoverage(pool, input.tradeDate, input.cutoff);
  const missing = [...new Set([
    ...(before.benchmark ? [] : [SECTOR_BENCHMARK_CODE]),
    ...before.boardMissing,
    ...before.memberMissing,
  ])];
  if (missing.length === 0) {
    return {
      filled: [], gaps: [],
      stillMissing: { benchmark: false, boards: [], members: [] },
      totals: { boardTotal: before.boardTotal, memberTotal: before.memberTotal },
      boundary: input.cutoff,
    };
  }
  const scope = await resolveDailyUpdateScope(pool, input.tradeDate, "snapshot", { fullMarket: false });
  const allowed = new Set(scope.codes);
  const targets = missing.filter((code) => allowed.has(code)).sort();
  const outside = missing.filter((code) => !allowed.has(code));
  const gaps: string[] = [];
  if (outside.length > 0) {
    gaps.push(`不在日更范围的缺项不补采：${outside.slice(0, 8).join("、")}${outside.length > 8 ? ` 等 ${outside.length} 个` : ""}`);
  }
  if (targets.length > 0) {
    try {
      const summary = await dailyMarketUpdate(pool, {
        ...scope,
        // 只补缺的标的；分时/期货/指标都不在这次补缺范围内
        codes: targets,
        refetchCodes: targets,
        indicatorCodes: [],
        minute30: [],
        futures: [],
      }, { ...deps, jobRunId: input.jobRunId });
      for (const gap of summary.gaps ?? []) {
        gaps.push(typeof gap === "string" ? gap : `补采缺项：${JSON.stringify(gap)}`);
      }
    } catch (error) {
      gaps.push(`终态自补失败：${(error as Error).message}`);
    }
  }
  // 补缺写入用的是库内 now()：复探边界必须不早于它，否则刚补的终态会被自身截点挡掉。
  const boundary = new Date(Math.max(Date.parse(input.cutoff), Date.now())).toISOString();
  // 逐条核缺项本身是否已有目标日终态：不能拿"补后截点变了、成分集合也变了"当补齐证据。
  const present = new Set<string>();
  for (let index = 0; index < missing.length; index += 200) {
    const batch = missing.slice(index, index + 200);
    const { rows } = await pool.query<{ code: string }>(
      `SELECT DISTINCT i.code FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = ANY($1::text[]) AND b.freq = 'day' AND b.bar_date = $2::date
          AND b.close > 0 AND b.fetched_at <= $3::timestamptz`,
      [batch, input.tradeDate, boundary],
    );
    for (const row of rows) present.add(row.code);
  }
  const still = missing.filter((code) => !present.has(code));
  const filled = missing.filter((code) => present.has(code)).map((code) =>
    code === SECTOR_BENCHMARK_CODE ? `benchmark:${code}`
      : before.boardMissing.includes(code) ? `board:${code}` : `member:${code}`);
  const stillBenchmark = still.includes(SECTOR_BENCHMARK_CODE);
  const stillBoards = still.filter((code) => before.boardMissing.includes(code));
  const stillMembers = still.filter((code) => before.memberMissing.includes(code));
  if (stillBenchmark) gaps.push("沪深300 目标日日线仍未就绪");
  if (stillBoards.length > 0) {
    gaps.push(`板块指数日线仍缺 ${stillBoards.length}/${before.boardTotal} 个：${stillBoards.slice(0, 5).join("、")}`);
  }
  if (stillMembers.length > 0) {
    gaps.push(`成分日线仍缺 ${stillMembers.length}/${before.memberTotal} 个：${stillMembers.slice(0, 5).join("、")}`);
  }
  return {
    filled, gaps,
    stillMissing: { benchmark: stillBenchmark, boards: stillBoards, members: stillMembers },
    totals: { boardTotal: before.boardTotal, memberTotal: before.memberTotal },
    boundary,
  };
}
