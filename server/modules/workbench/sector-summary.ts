// 板块首轮摘要：全量行业 + 概念板块，每板块一行，供六个 Agent 共用同一份冻结事实。
// 只给判断用的核心列（覆盖、当日与 5/20 日表现、相对沪深300、广度、成交活跃度、缺项），
// 成分明细不再随首轮下发，由 Agent 通过只读工具按需展开。
import crypto from "node:crypto";
import type pg from "pg";
import { coveredTurnover } from "./market-structure-levels.js";

export interface SectorSummaryRow {
  board_code: string;
  board_name: string;
  board_type: "industry" | "concept";
  /** 覆盖分档：可评估 / 部分覆盖 / 不可评估。 */
  coverage: "evaluable" | "partial" | "unevaluable";
  members: number;
  with_bar: number;
  price_ratio: number;
  /** 当日/近 5/近 20 开市日板块指数涨跌幅（%）；缺起止价时为 null。 */
  ret_1d: number | null;
  ret_5d: number | null;
  ret_20d: number | null;
  /** 同窗相对沪深300 的百分点差；基准缺失为 null。 */
  rel_1d: number | null;
  rel_5d: number | null;
  rel_20d: number | null;
  /** 当日上涨家数与可比成分数，及上涨占比。 */
  advancers: number;
  comparable: number;
  advance_ratio: number | null;
  /** 当日可核成分合计成交额相对前 5 个开市日均值的倍数。 */
  turnover_ratio: number | null;
  /** 已核金额覆盖及前五日可比样本数。旧运行的冻结摘要可能没有该列。 */
  turnover_coverage?: { known: number; expected: number; prior_days: number };
  /** 板块指数自身当日日线是否可用。 */
  board_bar: boolean;
  gaps: string[];
  /** 短证据号：本运行内唯一，由服务映射回具体数据，模型只引用这个号。 */
  evidence_no: string;
}

export interface SectorSummary {
  date: string;
  prev_open: string | null;
  /** 摘要版本：同一目标日只算一次，六分支共用。 */
  version: string;
  rows: SectorSummaryRow[];
  coverage_counts: {
    industry: { evaluable: number; partial: number; unevaluable: number };
    concept: { evaluable: number; partial: number; unevaluable: number };
  };
  benchmark: { code: string; ret_1d: number | null; ret_5d: number | null; ret_20d: number | null } | null;
  gaps: string[];
}

const BENCHMARK_CODE = "000300.SH";
const COVERAGE_THRESHOLD = 0.95;

function pct(from: number | null, to: number | null): number | null {
  if (from === null || to === null || from <= 0) return null;
  return Math.round(((to / from) - 1) * 10000) / 100;
}

function ratio(part: number, total: number): number {
  return total > 0 ? Math.round((part / total) * 10000) / 10000 : 0;
}

/** 目标日及之前若干开市日，按时间升序返回。 */
async function openDaysUntil(db: pg.Pool, date: string, count: number): Promise<string[]> {
  const { rows } = await db.query<{ d: string }>(
    `SELECT trade_date::text AS d FROM market_trading_day
      WHERE is_open AND trade_date <= $1::date
      ORDER BY trade_date DESC LIMIT $2`,
    [date, count],
  );
  return rows.map((row) => row.d).reverse();
}

function pctFromCloses(closes: Map<string, number>, days: string[], offset: number): number | null {
  const last = days[days.length - 1]!;
  const baseIndex = days.length - 1 - offset;
  if (baseIndex < 0) return null;
  return pct(closes.get(days[baseIndex]!) ?? null, closes.get(last) ?? null);
}

/** 摘要版本：内容摘要而不是行数，同日数据变动也能区分版本。 */
function summaryVersion(date: string, cutoff: string, rows: SectorSummaryRow[]): string {
  const payload = JSON.stringify({
    date,
    cutoff,
    rows: rows.map((row) => [row.board_code, row.coverage, row.members, row.with_bar,
      row.ret_1d, row.ret_5d, row.ret_20d, row.rel_1d, row.rel_5d, row.rel_20d,
      row.advancers, row.comparable, row.turnover_ratio, row.turnover_coverage]),
  });
  return `sha256:${crypto.createHash("sha256").update(payload).digest("hex").slice(0, 16)}`;
}

export async function buildSectorSummary(
  db: pg.Pool,
  date: string,
  options: { cutoff?: string; barCutoff?: string; boardCodes?: string[] } = {},
): Promise<SectorSummary> {
  // 统一截止时点：概念成分选快照、以及所有行情取值都受它约束，
  // 截止之后才补入库的 K 线不得穿透旧运行的事实。
  // 行情另给一个边界：盘后在取数阶段补写的目标日日线入库时刻晚于分析起始截点，
  // 它们属于本次冻结事实，不能反过来被自己的截点挡掉；成分/概念仍按分析截点选。
  const cutoff = options.cutoff ?? `${date}T16:00:00Z`;
  const barCutoff = options.barCutoff ?? cutoff;
  const days = await openDaysUntil(db, date, 21);
  const gaps: string[] = [];
  if (days.length < 21) gaps.push(`开市日不足 21 天（当前 ${days.length} 天），不足的收益窗口标缺`);
  const prevOpen = days.length >= 2 ? days[days.length - 2]! : null;

  // 板块指数自身的日线（收益与可用性）：一次取全部板块区间收盘。
  const boardBars = await db.query<{ code: string; name: string; board_type: string; d: string; close: number | null }>(
    `WITH catalog AS (
       SELECT i.id, i.code, i.name, b.board_type
         FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.active AND b.board_type IN ('industry', 'concept')
       UNION
       SELECT i.id, i.code, i.name, 'concept'::text
         FROM market_concept c JOIN market_instrument i ON i.id = c.instrument_id
        WHERE c.status = 'active'
       UNION
       SELECT id, code, name, 'benchmark'::text FROM market_instrument WHERE code = $3
     )
     SELECT i.code, i.name, i.board_type, bar.bar_date::text AS d, bar.close::float8 AS close
       FROM catalog i
       LEFT JOIN market_bar bar ON bar.instrument_id = i.id AND bar.freq = 'day'
        AND bar.bar_date = ANY($1::date[])
        AND bar.fetched_at <= $2::timestamptz AND bar.close > 0
      WHERE $4::text[] IS NULL OR i.code = $3 OR i.code = ANY($4::text[])`,
    [days, barCutoff, BENCHMARK_CODE, options.boardCodes ?? null],
  );
  const boardCloses = new Map<string, Map<string, number>>();
  const catalog = new Map<string, { type: string; name: string }>();
  for (const row of boardBars.rows) {
    catalog.set(row.code, { type: row.board_type, name: row.name });
    if (row.close === null) continue;
    const map = boardCloses.get(row.code) ?? new Map<string, number>();
    map.set(row.d, row.close);
    boardCloses.set(row.code, map);
  }

  // 基准：沪深300 同窗口收盘。
  const benchmarkCloses = boardCloses.get(BENCHMARK_CODE) ?? new Map<string, number>();
  const benchmark = {
    code: BENCHMARK_CODE,
    ret_1d: pctFromCloses(benchmarkCloses, days, 1),
    ret_5d: pctFromCloses(benchmarkCloses, days, 5),
    ret_20d: pctFromCloses(benchmarkCloses, days, 20),
  };
  if (benchmark.ret_5d === null) gaps.push("沪深300 近 5 开市日收盘不全，相对强弱标记为缺");

  const priceStats = (code: string) => {
    const closes = boardCloses.get(code) ?? new Map<string, number>();
    const ret1d = pctFromCloses(closes, days, 1);
    const ret5d = pctFromCloses(closes, days, 5);
    const ret20d = pctFromCloses(closes, days, 20);
    const relative = (ret: number | null, base: number | null) =>
      ret !== null && base !== null ? Math.round((ret - base) * 100) / 100 : null;
    return {
      ret_1d: ret1d, ret_5d: ret5d, ret_20d: ret20d,
      rel_1d: relative(ret1d, benchmark.ret_1d),
      rel_5d: relative(ret5d, benchmark.ret_5d),
      rel_20d: relative(ret20d, benchmark.ret_20d),
      board_bar: closes.has(date),
    };
  };

  const memberStats = await db.query<{
    board_code: string; board_type: string; board_name: string;
    members: string; with_bar: string; advancers: string; comparable: string;
    turnover_today: number | null; turnover_known: number;
  }>(
    `WITH target AS (SELECT $1::date AS d, $2::timestamptz AS cut, $3::date[] AS days),
     industry AS (
       SELECT i.code AS board_code, 'industry'::text AS board_type, i.name AS board_name,
              mem.member_instrument_id AS stock_id
         FROM market_board b
         JOIN market_instrument i ON i.id = b.instrument_id
         JOIN market_board_membership mem ON mem.board_instrument_id = b.instrument_id
        WHERE b.active AND b.board_type = 'industry'
          AND ($5::text[] IS NULL OR i.code = ANY($5::text[]))
          AND mem.effective_from <= (SELECT d FROM target)
          AND (mem.effective_to IS NULL OR mem.effective_to > (SELECT d FROM target))
     ),
     concept AS (
       SELECT i.code AS board_code, 'concept'::text AS board_type, i.name AS board_name,
              mem.member_instrument_id AS stock_id
         FROM market_concept c
         JOIN market_instrument i ON i.id = c.instrument_id
         JOIN LATERAL (
           SELECT s.id FROM market_concept_snapshot s, target t
            WHERE s.concept_id = c.id AND s.available_at <= t.cut
              AND (s.effective_date IS NULL OR s.effective_date <= t.d)
            ORDER BY s.available_at DESC, s.id DESC LIMIT 1
         ) latest ON true
         JOIN market_concept_snapshot_member mem ON mem.snapshot_id = latest.id
        WHERE c.status = 'active'
          AND ($5::text[] IS NULL OR i.code = ANY($5::text[]))
     ),
     all_members AS (SELECT * FROM industry UNION ALL SELECT * FROM concept),
     facts AS (
       SELECT m.board_code, m.board_type, m.board_name, m.stock_id,
              today.close AS today_close,
              today.turnover::float8 AS today_turnover,
              CASE WHEN today.prev_close > 0 AND today.close_raw > 0 THEN today.close_raw
                   WHEN today.prev_close > 0 AND today.adjustment = 'none' THEN today.close
                   WHEN today.adjustment = prev.adjustment THEN today.close END AS comparable_close,
              CASE WHEN today.prev_close > 0 AND (today.close_raw > 0 OR today.adjustment = 'none') THEN today.prev_close
                   WHEN today.adjustment = prev.adjustment THEN prev.close END AS base_close
         FROM all_members m
         CROSS JOIN target t
         LEFT JOIN market_bar today
                ON today.instrument_id = m.stock_id AND today.freq = 'day' AND today.bar_date = t.d
               AND today.fetched_at <= $4::timestamptz
         LEFT JOIN LATERAL (
           SELECT b.close::float8 AS close, b.adjustment FROM market_bar b
            WHERE b.instrument_id = m.stock_id AND b.freq = 'day'
              AND b.fetched_at <= $4::timestamptz
              AND b.bar_date = (SELECT max(trade_date) FROM market_trading_day
                                 WHERE is_open AND trade_date < t.d)
           LIMIT 1
         ) prev ON true
     )
     SELECT board_code, board_type, board_name,
            count(*)::text AS members,
            count(*) FILTER (WHERE today_close > 0)::text AS with_bar,
            count(*) FILTER (WHERE comparable_close > 0 AND base_close > 0 AND comparable_close > base_close)::text AS advancers,
            count(*) FILTER (WHERE comparable_close > 0 AND base_close > 0)::text AS comparable,
            count(*) FILTER (WHERE today_close > 0 AND today_turnover > 0)::int AS turnover_known,
            sum(today_turnover) FILTER (WHERE today_close > 0 AND today_turnover > 0)::float8 AS turnover_today
       FROM facts
      GROUP BY board_code, board_type, board_name`,
    [date, cutoff, days, barCutoff, options.boardCodes ?? null],
  );

  // 逐日成交额：按板块在最近开市日上汇总成分成交额，再取前 5 个开市日均值作活跃度分母。
  const priorDays = days.slice(0, Math.max(0, days.length - 1)).slice(-5);
  if (priorDays.length < 5) gaps.push(`前 5 个开市日不足（当前 ${priorDays.length} 天），成交额倍数标缺`);
  const turnoverByDay = new Map<string, Map<string, { sum: number | null; known: number }>>();
  if (priorDays.length > 0) {
    const turnover = await db.query<{ board_code: string; d: string; s: number | null; known: number }>(
      `WITH target AS (SELECT $1::date AS d, $2::timestamptz AS cut),
       industry AS (
         SELECT i.code AS board_code, mem.member_instrument_id AS stock_id
           FROM market_board b
           JOIN market_instrument i ON i.id = b.instrument_id
           JOIN market_board_membership mem ON mem.board_instrument_id = b.instrument_id
          WHERE b.active AND b.board_type = 'industry'
            AND ($5::text[] IS NULL OR i.code = ANY($5::text[]))
            AND mem.effective_from <= $1::date
            AND (mem.effective_to IS NULL OR mem.effective_to > $1::date)
       ),
       concept AS (
         SELECT i.code AS board_code, mem.member_instrument_id AS stock_id
           FROM market_concept c
           JOIN market_instrument i ON i.id = c.instrument_id
           JOIN LATERAL (
             SELECT s.id FROM market_concept_snapshot s, target t
              WHERE s.concept_id = c.id AND s.available_at <= t.cut
                AND (s.effective_date IS NULL OR s.effective_date <= t.d)
              ORDER BY s.available_at DESC, s.id DESC LIMIT 1
           ) latest ON true
           JOIN market_concept_snapshot_member mem ON mem.snapshot_id = latest.id
          WHERE c.status = 'active'
            AND ($5::text[] IS NULL OR i.code = ANY($5::text[]))
       ),
       all_members AS (SELECT * FROM industry UNION ALL SELECT * FROM concept)
       SELECT m.board_code, bar.bar_date::text AS d,
              sum(bar.turnover) FILTER (WHERE bar.close > 0 AND bar.turnover > 0)::float8 AS s,
              count(*) FILTER (WHERE bar.close > 0 AND bar.turnover > 0)::int AS known
         FROM all_members m
         JOIN market_bar bar ON bar.instrument_id = m.stock_id AND bar.freq = 'day'
        WHERE bar.bar_date = ANY($3::date[])
          AND bar.fetched_at <= $4::timestamptz
        GROUP BY 1, 2`,
      [date, cutoff, priorDays, barCutoff, options.boardCodes ?? null],
    );
    for (const row of turnover.rows) {
      const map = turnoverByDay.get(row.board_code) ?? new Map<string, { sum: number | null; known: number }>();
      map.set(row.d, { sum: row.s, known: row.known });
      turnoverByDay.set(row.board_code, map);
    }
  }

  const rows: SectorSummaryRow[] = memberStats.rows.map((row, index) => {
    const members = Number(row.members);
    const withBar = Number(row.with_bar);
    const comparable = Number(row.comparable);
    const advancers = Number(row.advancers);
    const prices = priceStats(row.board_code);
    const ratioValue = ratio(withBar, members);
    const rowGaps: string[] = [];
    if (members === 0) rowGaps.push("无可核成分");
    else if (withBar === 0) rowGaps.push("成分当日无日线");
    else if (ratioValue < COVERAGE_THRESHOLD) rowGaps.push(`成分日线覆盖 ${(ratioValue * 100).toFixed(2)}%`);
    if (!prices.board_bar) rowGaps.push(`板块指数缺 ${date} 日线`);
    if (prices.ret_5d === null) rowGaps.push("近5日收盘不全");
    // 当日没有板块日线就是部分覆盖：只有历史价不算当日可评估。
    const coverage = members === 0 || withBar === 0
      ? "unevaluable"
      : ratioValue >= COVERAGE_THRESHOLD && prices.board_bar ? "evaluable" : "partial";
    const turnoverToday = coveredTurnover(row.turnover_today, row.turnover_known, members);
    const prior = turnoverByDay.get(row.board_code);
    const priorValues = priorDays.map((day) => {
      const value = prior?.get(day);
      return value ? coveredTurnover(value.sum, value.known, members) : null;
    }).filter((value): value is number => value !== null);
    const turnoverPrev = priorValues.length === 5
      ? priorValues.reduce((sum, value) => sum + value, 0) / priorValues.length : null;
    if (turnoverToday === null) rowGaps.push(`成分成交额覆盖 ${row.turnover_known}/${members}`);
    if (turnoverPrev === null) rowGaps.push(`前五日可比成交额 ${priorValues.length}/5 日`);
    return {
      board_code: row.board_code,
      board_name: row.board_name,
      board_type: row.board_type === "concept" ? "concept" : "industry",
      coverage,
      members,
      with_bar: withBar,
      price_ratio: ratioValue,
      ...prices,
      advancers,
      comparable,
      advance_ratio: comparable > 0 ? ratio(advancers, comparable) : null,
      turnover_ratio: turnoverToday !== null && turnoverPrev !== null && turnoverPrev > 0
        ? Math.round((turnoverToday / turnoverPrev) * 100) / 100 : null,
      turnover_coverage: { known: row.turnover_known, expected: members, prior_days: priorValues.length },
      gaps: rowGaps,
      evidence_no: `S${index + 1}`,
    };
  });
  rows.sort((left, right) => (left.board_type === right.board_type
    ? left.board_code.localeCompare(right.board_code)
    : left.board_type === "industry" ? -1 : 1));

  // 目录里存在但当目标日没有可核成分/快照的板块也要留一行，按不可评估处理。
  const present = new Set(rows.map((row) => row.board_code));
  const catalogOnly: SectorSummaryRow[] = [];
  for (const [code, { type, name }] of catalog) {
    if (present.has(code) || (type !== "industry" && type !== "concept")) continue;
    catalogOnly.push({
      board_code: code, board_name: name, board_type: type,
      coverage: "unevaluable", members: 0, with_bar: 0, price_ratio: 0,
      ...priceStats(code),
      advancers: 0, comparable: 0, advance_ratio: null, turnover_ratio: null,
      gaps: ["目录可见但没有目标日可核成分"], evidence_no: "",
    });
  }
  const all = [...rows, ...catalogOnly].map((row, index) => ({ ...row, evidence_no: `S${index + 1}` }));

  const counts = {
    industry: { evaluable: 0, partial: 0, unevaluable: 0 },
    concept: { evaluable: 0, partial: 0, unevaluable: 0 },
  };
  for (const row of all) counts[row.board_type][row.coverage] += 1;
  if (catalogOnly.length > 0) gaps.push(`${catalogOnly.length} 个板块只有目录、没有目标日可核成分，按不可评估列出`);

  return {
    date,
    prev_open: prevOpen,
    // 版本号用内容摘要：同一目标日数据变动会产生不同版本，行数相同也能区分。
    version: summaryVersion(date, cutoff, all),
    rows: all,
    coverage_counts: counts,
    benchmark,
    gaps,
  };
}
