// 阶段 2 只读切片：行业与概念方向雷达预览。
// 只读既有行情/目录/事件数据，冻结目标日、目录口径与覆盖分子分母；不写任何产物。
// 行业成分取 market_board_membership 的在效行；概念成分取目标日截止前最近一次不可变成分快照，
// 没有快照的概念如实记为"缺成分"，不拿当前名单回填历史。
// 龙虎榜与涨跌停只作活跃度代理，不代表资金净流入。
import type pg from "pg";
import { cutoffForTradingDate } from "./data-cutoff.js";

export interface SectorRow {
  board_code: string;
  board_name: string;
  board_type: string;
  members: number;
  active_members: number;
  with_bar: number;
  with_turnover: number;
  price_ratio: number;
  turnover_ratio: number;
  limit_up: number;
  limit_down: number;
  dragon_tiger: number;
  gaps: string[];
}

export interface SectorRadar {
  date: string | null;
  prev_open: string | null;
  catalog: { total: number; by_type: Array<{ board_type: string; count: number }> };
  industries: SectorRow[];
  industry_summary: {
    boards: number;
    boards_with_members: number;
    boards_price_ge95: number;
    member_rows: number;
    with_bar: number;
    price_ratio: number;
    with_turnover: number;
    turnover_ratio: number;
  } | null;
  concepts: {
    catalog_count: number;
    boards_with_members: number;
    member_rows: number;
    catalog_only: boolean;
    /** 目标日截止前有可用成分快照的概念数。 */
    with_snapshot: number;
    /** 用到的成分快照截止时点（目标日北京时间 24:00）。 */
    snapshot_cutoff: string | null;
  };
  /** 概念逐板块覆盖：与行业同口径，成分来自不可变快照。 */
  concept_boards: SectorRow[];
  proxies: {
    date: string;
    limit_up: number;
    limit_down: number;
    dragon_tiger: number;
    note: string;
  } | null;
  gaps: string[];
  notes: string[];
}

const COVERAGE_THRESHOLD = 0.95;

function ratio(part: number, total: number): number {
  return total > 0 ? Math.round((part / total) * 10000) / 10000 : 0;
}

/** 目标日：指定优先；否则取最近一个有日线的开市日。 */
async function resolveDate(db: pg.Pool, requested?: string): Promise<string | null> {
  if (requested) return requested;
  const { rows } = await db.query<{ date: string | null }>(
    `SELECT max(b.bar_date)::text AS date
       FROM market_bar b JOIN market_trading_day d ON d.trade_date = b.bar_date AND d.is_open
      WHERE b.freq = 'day' AND b.close > 0`,
  );
  return rows[0]?.date ?? null;
}

export async function buildSectorRadar(
  db: pg.Pool,
  requested?: string,
  options: { cutoff?: string } = {},
): Promise<SectorRadar> {
  const date = await resolveDate(db, requested);
  const notes: string[] = [
    "统计口径：按目标日有效的板块成分与当日日线计算，分子分母都随页面可查。",
    "龙虎榜与涨跌停只作交易活跃度代理，不等于资金净流入。",
    "分母为当前目录的成分，未核目标日历史成分；成分有效期有限，早期日期只能作近似。",
  ];
  const gaps: string[] = [];
  if (!date) {
    return {
      date: null, prev_open: null,
      catalog: { total: 0, by_type: [] },
      industries: [], industry_summary: null,
      concepts: {
        catalog_count: 0, boards_with_members: 0, member_rows: 0, catalog_only: true,
        with_snapshot: 0, snapshot_cutoff: null,
      },
      concept_boards: [],
      proxies: null,
      gaps: ["本地没有可用日线，无法确定目标日"],
      notes,
    };
  }

  const prevOpen = await db.query<{ date: string | null }>(
    "SELECT max(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date < $1::date",
    [date],
  );

  const catalog = await db.query<{ board_type: string; count: string }>(
    `SELECT board_type, count(*)::text AS count FROM market_board WHERE active GROUP BY board_type ORDER BY board_type`,
  );
  const catalogTotal = catalog.rows.reduce((sum, row) => sum + Number(row.count), 0);

  const industries = await db.query<{
    board_code: string; board_name: string;
    members: string; active_members: string; with_bar: string; with_turnover: string;
    limit_up: string; limit_down: string; dragon_tiger: string;
  }>(
    `WITH target AS (SELECT $1::date AS d),
     b AS (
       SELECT mb.instrument_id AS board_id, i.code AS board_code, i.name AS board_name
         FROM market_board mb JOIN market_instrument i ON i.id = mb.instrument_id
        WHERE mb.active AND mb.board_type = 'industry'
     ),
     m AS (
       SELECT b.board_id, b.board_code, b.board_name, mem.member_instrument_id AS stock_id
         FROM b JOIN market_board_membership mem ON mem.board_instrument_id = b.board_id
         CROSS JOIN target t
        WHERE mem.effective_from <= t.d AND (mem.effective_to IS NULL OR mem.effective_to > t.d)
     ),
     facts AS (
       SELECT m.board_id, m.board_code, m.board_name, m.stock_id,
              i.lifecycle_status, bar.close, bar.turnover,
              EXISTS (SELECT 1 FROM market_limit_event e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d AND e.event_type = 'up') AS is_up,
              EXISTS (SELECT 1 FROM market_limit_event e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d AND e.event_type = 'down') AS is_down,
              EXISTS (SELECT 1 FROM market_dragon_tiger_entry e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d) AS is_dt
         FROM m CROSS JOIN target t
         JOIN market_instrument i ON i.id = m.stock_id
         LEFT JOIN market_bar bar
                ON bar.instrument_id = m.stock_id AND bar.freq = 'day' AND bar.bar_date = t.d
     )
     SELECT board_code, board_name,
            count(*)::text AS members,
            count(*) FILTER (WHERE lifecycle_status = 'active')::text AS active_members,
            count(*) FILTER (WHERE close > 0)::text AS with_bar,
            count(*) FILTER (WHERE turnover IS NOT NULL)::text AS with_turnover,
            count(*) FILTER (WHERE is_up)::text AS limit_up,
            count(*) FILTER (WHERE is_down)::text AS limit_down,
            count(*) FILTER (WHERE is_dt)::text AS dragon_tiger
       FROM facts
      GROUP BY board_code, board_name
      ORDER BY count(*) DESC, board_code`,
    [date],
  );

  const rows: SectorRow[] = industries.rows.map((row) => {
    const members = Number(row.members);
    const withBar = Number(row.with_bar);
    const withTurnover = Number(row.with_turnover);
    const rowGaps: string[] = [];
    if (members === 0) rowGaps.push("无在效成分");
    if (members > 0 && withBar / members < COVERAGE_THRESHOLD) rowGaps.push(`价格覆盖 ${(withBar / members * 100).toFixed(2)}% 低于阈值`);
    if (members > 0 && withTurnover / members < COVERAGE_THRESHOLD) rowGaps.push(`成交额覆盖 ${(withTurnover / members * 100).toFixed(2)}% 低于阈值`);
    return {
      board_code: row.board_code,
      board_name: row.board_name,
      board_type: "industry",
      members,
      active_members: Number(row.active_members),
      with_bar: withBar,
      with_turnover: withTurnover,
      price_ratio: ratio(withBar, members),
      turnover_ratio: ratio(withTurnover, members),
      limit_up: Number(row.limit_up),
      limit_down: Number(row.limit_down),
      dragon_tiger: Number(row.dragon_tiger),
      gaps: rowGaps,
    };
  });

  const memberRows = rows.reduce((sum, row) => sum + row.members, 0);
  const withBar = rows.reduce((sum, row) => sum + row.with_bar, 0);
  const withTurnover = rows.reduce((sum, row) => sum + row.with_turnover, 0);
  const industrySummary = {
    boards: rows.length,
    boards_with_members: rows.filter((row) => row.members > 0).length,
    boards_price_ge95: rows.filter((row) => row.members > 0 && row.price_ratio >= COVERAGE_THRESHOLD).length,
    member_rows: memberRows,
    with_bar: withBar,
    price_ratio: ratio(withBar, memberRows),
    with_turnover: withTurnover,
    turnover_ratio: ratio(withTurnover, memberRows),
  };
  if (industrySummary.boards_price_ge95 < industrySummary.boards) {
    gaps.push(`${industrySummary.boards - industrySummary.boards_price_ge95} 个行业板块价格覆盖低于阈值`);
  }

  // 概念成分来自不可变快照：取目标日冻结截点前最近一次入库可得、且对目标日已生效的那一版；
  // 没有就如实缺成分，不拿晚到或未来生效的名单冒充。
  const conceptCutoff = options.cutoff ?? cutoffForTradingDate(date);
  const conceptRows = await db.query<{
    board_code: string; board_name: string;
    members: string; active_members: string; with_bar: string; with_turnover: string;
    limit_up: string; limit_down: string; dragon_tiger: string;
  }>(
    `WITH target AS (SELECT $1::date AS d, $2::timestamptz AS cut),
     cb AS (
       SELECT c.id AS concept_id, i.code AS board_code, i.name AS board_name
         FROM market_concept c JOIN market_instrument i ON i.id = c.instrument_id
        WHERE c.status = 'active' AND c.source = 'hithink'
     ),
     snap AS (
       SELECT cb.concept_id, cb.board_code, cb.board_name, latest.id AS snapshot_id
         FROM cb
         LEFT JOIN LATERAL (
           SELECT s.id FROM market_concept_snapshot s, target t
            WHERE s.concept_id = cb.concept_id AND s.available_at <= t.cut
              AND (s.effective_date IS NULL OR s.effective_date <= t.d)
            ORDER BY s.available_at DESC, s.id DESC LIMIT 1
         ) latest ON true
     ),
     m AS (
       SELECT snap.board_code, snap.board_name, mem.member_instrument_id AS stock_id
         FROM snap JOIN market_concept_snapshot_member mem ON mem.snapshot_id = snap.snapshot_id
     ),
     facts AS (
       SELECT m.board_code, m.board_name, m.stock_id,
              i.lifecycle_status, bar.close, bar.turnover,
              EXISTS (SELECT 1 FROM market_limit_event e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d AND e.event_type = 'up') AS is_up,
              EXISTS (SELECT 1 FROM market_limit_event e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d AND e.event_type = 'down') AS is_down,
              EXISTS (SELECT 1 FROM market_dragon_tiger_entry e
                       WHERE e.instrument_id = m.stock_id AND e.trade_date = t.d) AS is_dt
         FROM m CROSS JOIN target t
         JOIN market_instrument i ON i.id = m.stock_id
         LEFT JOIN market_bar bar
                ON bar.instrument_id = m.stock_id AND bar.freq = 'day' AND bar.bar_date = t.d
     )
     SELECT board_code, board_name,
            count(*)::text AS members,
            count(*) FILTER (WHERE lifecycle_status = 'active')::text AS active_members,
            count(*) FILTER (WHERE close > 0)::text AS with_bar,
            count(*) FILTER (WHERE turnover IS NOT NULL)::text AS with_turnover,
            count(*) FILTER (WHERE is_up)::text AS limit_up,
            count(*) FILTER (WHERE is_down)::text AS limit_down,
            count(*) FILTER (WHERE is_dt)::text AS dragon_tiger
       FROM facts
      GROUP BY board_code, board_name
      ORDER BY count(*) DESC, board_code`,
    [date, conceptCutoff],
  );

  const conceptBoardRows: SectorRow[] = conceptRows.rows.map((row) => {
    const members = Number(row.members);
    const withBarCount = Number(row.with_bar);
    const withTurnoverCount = Number(row.with_turnover);
    const rowGaps: string[] = [];
    if (members > 0 && withBarCount / members < COVERAGE_THRESHOLD) {
      rowGaps.push(`价格覆盖 ${(withBarCount / members * 100).toFixed(2)}% 低于阈值`);
    }
    if (members > 0 && withTurnoverCount / members < COVERAGE_THRESHOLD) {
      rowGaps.push(`成交额覆盖 ${(withTurnoverCount / members * 100).toFixed(2)}% 低于阈值`);
    }
    return {
      board_code: row.board_code,
      board_name: row.board_name,
      board_type: "concept",
      members,
      active_members: Number(row.active_members),
      with_bar: withBarCount,
      with_turnover: withTurnoverCount,
      price_ratio: ratio(withBarCount, members),
      turnover_ratio: ratio(withTurnoverCount, members),
      limit_up: Number(row.limit_up),
      limit_down: Number(row.limit_down),
      dragon_tiger: Number(row.dragon_tiger),
      gaps: rowGaps,
    };
  });

  const conceptSummary = await db.query<{ boards: string; with_snapshot: string }>(
    `WITH target AS (SELECT $1::date AS d, $2::timestamptz AS cut)
     SELECT count(*)::text AS boards,
            count(*) FILTER (WHERE EXISTS (
              SELECT 1 FROM market_concept_snapshot s
               WHERE s.concept_id = c.id AND s.available_at <= (SELECT cut FROM target)
                 AND (s.effective_date IS NULL OR s.effective_date <= (SELECT d FROM target))))::text AS with_snapshot
       FROM market_concept c
      WHERE c.status = 'active' AND c.source = 'hithink'`,
    [date, conceptCutoff],
  );
  const conceptCatalogCount = Number(conceptSummary.rows[0]?.boards ?? 0);
  const conceptMemberRows = conceptBoardRows.reduce((sum, row) => sum + row.members, 0);
  const conceptData = {
    catalog_count: conceptCatalogCount,
    boards_with_members: conceptBoardRows.filter((row) => row.members > 0).length,
    member_rows: conceptMemberRows,
    catalog_only: conceptBoardRows.length === 0,
    with_snapshot: Number(conceptSummary.rows[0]?.with_snapshot ?? 0),
    snapshot_cutoff: conceptCutoff,
  };
  if (conceptData.catalog_only) {
    gaps.push(`概念板块 ${conceptCatalogCount} 个在 ${date} 截止前没有可用成分快照，缺成分与板块日线，暂不可做普查`);
  } else if (conceptData.with_snapshot < conceptCatalogCount) {
    gaps.push(`概念板块 ${conceptCatalogCount} 个中 ${conceptData.with_snapshot} 个有 ${date} 可用的成分快照，其余按缺成分处理`);
  }

  const proxies = await db.query<{ up: string; down: string; dt: string }>(
    `SELECT (SELECT count(*) FROM market_limit_event WHERE trade_date = $1::date AND event_type = 'up')::text AS up,
            (SELECT count(*) FROM market_limit_event WHERE trade_date = $1::date AND event_type = 'down')::text AS down,
            (SELECT count(*) FROM market_dragon_tiger_entry WHERE trade_date = $1::date)::text AS dt`,
    [date],
  );

  return {
    date,
    prev_open: prevOpen.rows[0]?.date ?? null,
    catalog: {
      total: catalogTotal,
      by_type: catalog.rows.map((row) => ({ board_type: row.board_type, count: Number(row.count) })),
    },
    industries: rows,
    industry_summary: industrySummary,
    concepts: conceptData,
    concept_boards: conceptBoardRows,
    proxies: {
      date,
      limit_up: Number(proxies.rows[0]?.up ?? 0),
      limit_down: Number(proxies.rows[0]?.down ?? 0),
      dragon_tiger: Number(proxies.rows[0]?.dt ?? 0),
      note: "交易活跃度代理，不代表资金净流入",
    },
    gaps,
    notes,
  };
}

export interface SectorMemberEvidence {
  code: string;
  name: string;
  kind: string;
  effective_from: string;
  effective_to: string | null;
  has_bar: boolean;
  close: number | null;
  turnover: number | null;
  channel: string | null;
  fetched_at: string | null;
  /** 同一目标日还属于其它行业板块的数量，用于提示重叠、禁止重复加总。 */
  shared_with_boards: number;
  shared_boards: Array<{ code: string; name: string }>;
}

export interface SectorMembersResult {
  board_code: string;
  board_name: string;
  board_type: string;
  date: string;
  status: "ok" | "catalog_only" | "unknown";
  members: SectorMemberEvidence[];
  summary: { total: number; with_bar: number; with_turnover: number; missing: number };
  gaps: string[];
  notes: string[];
}

/** 板块成分逐行证据：目标日收盘/成交额是否可得、来源通道与抓取时点。 */
export async function buildSectorMembers(
  db: pg.Pool,
  boardCode: string,
  requestedDate?: string,
  options: { cutoff?: string } = {},
): Promise<SectorMembersResult> {
  const date = await resolveDate(db, requestedDate);
  if (!date) throw new Error("没有可用日线，无法确定目标日");
  // 概念走独立目录与不可变成分快照；行业/区域/特色仍读 market_board_membership。
  const concept = await db.query<{ concept_id: string; board_name: string }>(
    `SELECT c.id::text AS concept_id, i.name AS board_name
       FROM market_concept c JOIN market_instrument i ON i.id = c.instrument_id
      WHERE i.code = $1 AND c.status = 'active'`,
    [boardCode],
  );
  if (concept.rows[0]) {
    return await buildConceptMembers(db, boardCode, concept.rows[0].concept_id, concept.rows[0].board_name, date, options);
  }
  const board = await db.query<{ board_id: string; board_name: string; board_type: string }>(
    `SELECT b.instrument_id::text AS board_id, i.name AS board_name, b.board_type
       FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $1 AND b.active`,
    [boardCode],
  );
  const row = board.rows[0];
  if (!row) {
    return {
      board_code: boardCode, board_name: boardCode, board_type: "unknown", date,
      status: "unknown", members: [], summary: { total: 0, with_bar: 0, with_turnover: 0, missing: 0 },
      gaps: ["未知板块或未启用"], notes: [],
    };
  }

  const members = await db.query<{
    code: string; name: string; kind: string;
    effective_from: string; effective_to: string | null;
    close: string | null; turnover: string | null; channel: string | null; fetched_at: string | null;
    shared_with_boards: string;
  }>(
    `SELECT m.code, m.name, m.kind, mem.effective_from::text, mem.effective_to::text,
            bar.close::text AS close, bar.turnover::text AS turnover,
            bar.channel, bar.fetched_at::text AS fetched_at,
            (SELECT count(DISTINCT other.board_instrument_id)
               FROM market_board_membership other
               JOIN market_board ob ON ob.instrument_id = other.board_instrument_id
                                     AND ob.active AND ob.board_type = 'industry'
              WHERE other.member_instrument_id = mem.member_instrument_id
                AND other.board_instrument_id <> mem.board_instrument_id
                AND other.effective_from <= $2::date
                AND (other.effective_to IS NULL OR other.effective_to > $2::date))::text AS shared_with_boards
       FROM market_board_membership mem
       JOIN market_instrument m ON m.id = mem.member_instrument_id
       LEFT JOIN market_bar bar
              ON bar.instrument_id = mem.member_instrument_id AND bar.freq = 'day' AND bar.bar_date = $2::date
      WHERE mem.board_instrument_id = $1::bigint
        AND mem.effective_from <= $2::date
        AND (mem.effective_to IS NULL OR mem.effective_to > $2::date)
      ORDER BY m.code`,
    [row.board_id, date],
  );

  if (members.rows.length === 0) {
    return {
      board_code: boardCode, board_name: row.board_name, board_type: row.board_type, date,
      status: "catalog_only", members: [],
      summary: { total: 0, with_bar: 0, with_turnover: 0, missing: 0 },
      gaps: ["目录可见，但目标日没有在效成分"], notes: ["不复用其它日期的成分，避免把当前目录当成历史成分"],
    };
  }

  // 重叠板块名：只用于提示，不做加总。
  const sharedNames = new Map<string, { code: string; name: string }>();
  const shared = await db.query<{ code: string; name: string }>(
    `SELECT DISTINCT i.code, i.name
       FROM market_board_membership other
       JOIN market_board ob ON ob.instrument_id = other.board_instrument_id AND ob.active AND ob.board_type = 'industry'
       JOIN market_instrument i ON i.id = ob.instrument_id
      WHERE other.board_instrument_id <> $1::bigint
        AND other.member_instrument_id IN (
          SELECT member_instrument_id FROM market_board_membership
           WHERE board_instrument_id = $1::bigint AND effective_from <= $2::date
             AND (effective_to IS NULL OR effective_to > $2::date))
        AND other.effective_from <= $2::date
        AND (other.effective_to IS NULL OR other.effective_to > $2::date)`,
    [row.board_id, date],
  );
  for (const item of shared.rows) sharedNames.set(item.code, { code: item.code, name: item.name });

  const list: SectorMemberEvidence[] = members.rows.map((item) => ({
    code: item.code,
    name: item.name,
    kind: item.kind,
    effective_from: item.effective_from,
    effective_to: item.effective_to,
    has_bar: item.close !== null && Number(item.close) > 0,
    close: item.close === null ? null : Number(item.close),
    turnover: item.turnover === null ? null : Number(item.turnover),
    channel: item.channel,
    fetched_at: item.fetched_at,
    shared_with_boards: Number(item.shared_with_boards),
    shared_boards: [...sharedNames.values()],
  }));

  const withBar = list.filter((item) => item.has_bar).length;
  const withTurnover = list.filter((item) => item.turnover !== null).length;
  const missing = list.length - withBar;
  const gaps: string[] = [];
  if (missing > 0) gaps.push(`${missing} 只成分缺少 ${date} 日线`);
  const ratio = withBar / list.length;
  if (ratio < COVERAGE_THRESHOLD) gaps.push(`价格覆盖 ${(ratio * 100).toFixed(2)}% 低于阈值`);

  return {
    board_code: boardCode,
    board_name: row.board_name,
    board_type: row.board_type,
    date,
    status: "ok",
    members: list,
    summary: { total: list.length, with_bar: withBar, with_turnover: withTurnover, missing },
    gaps,
    notes: [
      "成分按目标日有效期筛选；分母是当前目录下的有效成分，不是目标日历史成分快照。",
      "来源通道与抓取时点是本地入库证据，不能证明厂商首次可得时点。",
      "shared_with_boards 表示同一目标日还属于其它行业板块的数量；展示时按板块分别统计，不合并加总。",
    ],
  };
}

/** 概念成分逐行证据：取目标日截止前最近一次入库可得的成分快照，不拿当前名单回填历史。 */
async function buildConceptMembers(
  db: pg.Pool,
  boardCode: string,
  conceptId: string,
  boardName: string,
  date: string,
  options: { cutoff?: string } = {},
): Promise<SectorMembersResult> {
  const cutoff = options.cutoff ?? cutoffForTradingDate(date);
  const snapshot = await db.query<{ id: string; available_at: string; observed_at: string; member_count: number }>(
    `SELECT id::text, available_at::text, observed_at::text, member_count
       FROM market_concept_snapshot
      WHERE concept_id = $1::bigint AND available_at <= $2::timestamptz
        AND (effective_date IS NULL OR effective_date <= $3::date)
      ORDER BY available_at DESC, id DESC LIMIT 1`,
    [conceptId, cutoff, date],
  );
  const snap = snapshot.rows[0];
  if (!snap) {
    return {
      board_code: boardCode, board_name: boardName, board_type: "concept", date,
      status: "catalog_only", members: [],
      summary: { total: 0, with_bar: 0, with_turnover: 0, missing: 0 },
      gaps: [`${date} 截止前没有该概念的成分快照，按缺成分处理`],
      notes: ["概念成分按入库可得时点选快照；没有快照就报缺，不回退当前成分。"],
    };
  }
  const members = await db.query<{
    code: string; name: string; kind: string;
    close: string | null; turnover: string | null; channel: string | null; fetched_at: string | null;
    shared_with_boards: string;
  }>(
    `SELECT m.code, m.name, m.kind,
            bar.close::text AS close, bar.turnover::text AS turnover,
            bar.channel, bar.fetched_at::text AS fetched_at,
            (SELECT count(DISTINCT other.board_instrument_id)
               FROM market_board_membership other
               JOIN market_board ob ON ob.instrument_id = other.board_instrument_id
                                     AND ob.active AND ob.board_type = 'industry'
              WHERE other.member_instrument_id = mem.member_instrument_id
                AND other.effective_from <= $2::date
                AND (other.effective_to IS NULL OR other.effective_to > $2::date))::text AS shared_with_boards
       FROM market_concept_snapshot_member mem
       JOIN market_instrument m ON m.id = mem.member_instrument_id
       LEFT JOIN market_bar bar
              ON bar.instrument_id = mem.member_instrument_id AND bar.freq = 'day' AND bar.bar_date = $2::date
      WHERE mem.snapshot_id = $1::bigint
      ORDER BY m.code`,
    [snap.id, date],
  );
  const availableDate = snap.available_at.slice(0, 10);
  const sharedNames: Array<{ code: string; name: string }> = [];
  const list: SectorMemberEvidence[] = members.rows.map((item) => ({
    code: item.code,
    name: item.name,
    kind: item.kind,
    effective_from: availableDate,
    effective_to: null,
    has_bar: item.close !== null && Number(item.close) > 0,
    close: item.close === null ? null : Number(item.close),
    turnover: item.turnover === null ? null : Number(item.turnover),
    channel: item.channel,
    fetched_at: item.fetched_at,
    shared_with_boards: Number(item.shared_with_boards),
    shared_boards: sharedNames,
  }));
  const withBar = list.filter((item) => item.has_bar).length;
  const withTurnover = list.filter((item) => item.turnover !== null).length;
  const missing = list.length - withBar;
  const gaps: string[] = [];
  if (missing > 0) gaps.push(`${missing} 只成分缺少 ${date} 日线`);
  if (list.length > 0 && withBar / list.length < COVERAGE_THRESHOLD) {
    gaps.push(`价格覆盖 ${(withBar / list.length * 100).toFixed(2)}% 低于阈值`);
  }
  return {
    board_code: boardCode,
    board_name: boardName,
    board_type: "concept",
    date,
    status: "ok",
    members: list,
    summary: { total: list.length, with_bar: withBar, with_turnover: withTurnover, missing },
    gaps,
    notes: [
      `成分来自 ${snap.available_at} 入库的不可变快照（观测时点 ${snap.observed_at}，${snap.member_count} 只），不是当前名单。`,
      "来源通道与抓取时点是本地入库证据，不能证明厂商首次可得时点。",
      "shared_with_boards 表示同一标的还属于多少个行业板块；概念与行业分别统计，不合并加总。",
    ],
  };
}
