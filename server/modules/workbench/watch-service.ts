// 08 · 自选研究池：用户自选标的、手动/定时多 Agent 研究、按标的开启每日复核。
// 与系统关注池完全独立：不写 pool_attention_entry / workbench_pool_entry，也不自动入池。
import crypto from "node:crypto";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { resolveAgentVersion } from "../agents/service.js";
import { readBranchArtifact, summarizeBranches, upsertBranchSlot, writeBranchArtifact, type AgentBranchArtifact } from "../agents/branches.js";
import { writeBranchSlotLocked } from "../agents/task-service.js";
import { ensureWorkbenchTasks } from "./registry.js";
import { WATCH_TASK_CODE } from "./task-codes.js";
import { assertWorkbenchWriteAllowed, readGuardEnv } from "./write-guard.js";
import { createLlmWatchExecutor } from "./llm-agent-executor.js";
import { collectResearchIntraday, extractStructureLevels, readResearchBars, type ResearchBar } from "./market-structure-levels.js";
import { buildSectorSummary, type SectorSummaryRow, type SectorSummary } from "./sector-summary.js";
import { shanghaiDate, shanghaiMinuteOfDay } from "../../scheduler/time.js";

export const WATCH_SCHEMA = "workbench.watch_research.v1";
export type WatchTrigger = "manual" | "scheduled";

export interface WatchItem {
  id: string; instrument_code: string; note: string | null; active: boolean;
  /** 目录里的名称与类型：列表与搜索要能按名称认标的，不靠前端再查一次。 */
  instrument_name?: string | null; instrument_kind?: string | null;
  daily_enabled: boolean; daily_agent_ids: string[];
  added_at: string; removed_at: string | null; updated_at: string;
}

/** 自选列表行：在自选项之上补行情截至与所属行业，供首屏表格直接展示。 */
export interface WatchItemView extends WatchItem {
  /** 最近已存日线的收盘、行情截至日与当日涨跌幅（%）；库内没有日线时为 null。 */
  quote: { close: number; date: string; change_pct: number | null } | null;
  /** 近 60 个交易日涨跌幅（%）：最新收盘相对 60 个交易日前的收盘；不足 61 根日线时为 null，不补零。 */
  change_pct_60d: number | null;
  /** 当前仍有效的行业板块：881 开头的大行业在前，884 开头的细分行业在后。 */
  boards: Array<{ code: string; name: string }>;
}

const SELECT = `w.id::text, w.instrument_code, w.note, w.active, w.daily_enabled, w.daily_agent_ids,
  i.name AS instrument_name, i.kind AS instrument_kind,
  to_char(w.added_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS added_at,
  to_char(w.removed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS removed_at,
  to_char(w.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at`;
/** 自选列表与查询统一带目录：标的名称搜索与展示都要用。 */
const FROM = `workbench_watch_item w LEFT JOIN market_instrument i ON i.code = w.instrument_code`;

/** 添加自选：只认已存在的标的身份；重复添加返回已在池内，不新建。 */
export async function addWatchItem(
  db: pg.Pool,
  input: { instrument_code: string; note?: string | null },
): Promise<{ item: WatchItem; added: boolean }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const code = input.instrument_code.trim();
  if (!code) throw new ApiError(400, "BAD_REQUEST", "instrument_code 必须提供");
  const instrument = await db.query<{ code: string }>(
    "SELECT code FROM market_instrument WHERE code = $1", [code]);
  if (!instrument.rows[0]) throw new ApiError(404, "INSTRUMENT_NOT_FOUND", `标的 ${code} 不在本地目录`);
  return inServiceTransaction(db, async (client) => {
    const existing = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE lower(w.instrument_code) = lower($1) AND w.active FOR UPDATE OF w`, [code]);
    if (existing.rows[0]) return { item: existing.rows[0], added: false };
    // 之前移出过：复用原行（历史仍指向同一标的），重新置为有效。
    const removed = await client.query<{ id: string }>(
      "SELECT id::text FROM workbench_watch_item WHERE lower(instrument_code) = lower($1) AND NOT active ORDER BY id DESC LIMIT 1", [code]);
    if (removed.rows[0]) {
      // RETURNING 不能带 join 别名：先更新再按统一 SELECT 回读
      await client.query(
        `UPDATE workbench_watch_item
            SET active = true, removed_at = NULL, note = COALESCE($2, note), updated_at = now()
          WHERE id = $1::bigint`,
        [removed.rows[0].id, input.note ?? null]);
      const restored = await client.query<WatchItem>(
        `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint`, [removed.rows[0].id]);
      return { item: restored.rows[0]!, added: true };
    }
    const inserted = await client.query<{ id: string }>(
      "INSERT INTO workbench_watch_item (instrument_code, note) VALUES ($1, $2) RETURNING id::text",
      [code, input.note ?? null]);
    const created = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint`, [inserted.rows[0]!.id]);
    return { item: created.rows[0]!, added: true };
  });
}

/** 移出：只改自选自身状态；历史与系统关注池都不动。 */
export async function removeWatchItem(
  db: pg.Pool,
  input: { item_id: string; expected_updated_at?: string },
): Promise<WatchItem> {
  await assertWorkbenchWriteAllowed(db, "plan");
  return inServiceTransaction(db, async (client) => {
    const current = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint FOR UPDATE OF w`, [input.item_id]);
    const row = current.rows[0];
    if (!row) throw new ApiError(404, "WATCH_ITEM_NOT_FOUND", "自选标的不存在");
    if (!row.active) return row;
    if (input.expected_updated_at && row.updated_at !== input.expected_updated_at) {
      throw new ApiError(409, "REVISION_CONFLICT", "该自选已变化，请重新读取后再操作");
    }
    // RETURNING 不能带 join 别名：先更新，再按统一 SELECT 回读
    await client.query(
      `UPDATE workbench_watch_item
          SET active = false, daily_enabled = false, daily_agent_ids = '[]'::jsonb,
              removed_at = now(), updated_at = now()
        WHERE id = $1::bigint`, [input.item_id]);
    const updated = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint`, [input.item_id]);
    return updated.rows[0]!;
  });
}

/** 按标的开启/关闭每日复核：开启时必须给至少一个可运行 Agent。 */
export async function updateWatchDaily(
  db: pg.Pool,
  input: { item_id: string; enabled: boolean; agent_ids?: string[]; expected_updated_at?: string },
): Promise<WatchItem> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const agentIds = [...new Set(input.agent_ids ?? [])];
  if (input.enabled && agentIds.length === 0) throw new ApiError(400, "BAD_REQUEST", "开启每日复核必须选择 Agent");
  if (agentIds.length > 6) throw new ApiError(400, "BAD_REQUEST", "单次最多指定 6 个 Agent");
  if (input.enabled) for (const agentId of agentIds) await resolveAgentVersion(db, agentId);
  return inServiceTransaction(db, async (client) => {
    const current = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint FOR UPDATE OF w`, [input.item_id]);
    const row = current.rows[0];
    if (!row) throw new ApiError(404, "WATCH_ITEM_NOT_FOUND", "自选标的不存在");
    if (!row.active) throw new ApiError(409, "WATCH_ITEM_REMOVED", "标的已移出自选，不能开启每日复核");
    if (input.expected_updated_at && row.updated_at !== input.expected_updated_at) {
      throw new ApiError(409, "REVISION_CONFLICT", "该自选已变化，请重新读取后再操作");
    }
    await client.query(
      `UPDATE workbench_watch_item
          SET daily_enabled = $2, daily_agent_ids = $3::jsonb, updated_at = now()
        WHERE id = $1::bigint`,
      [input.item_id, input.enabled, JSON.stringify(input.enabled ? agentIds : [])]);
    const updated = await client.query<WatchItem>(
      `SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint`, [input.item_id]);
    return updated.rows[0]!;
  });
}

export async function listWatchItems(
  db: pg.Pool,
  options: { activeOnly?: boolean; keyword?: string } = {},
): Promise<WatchItemView[]> {
  const params: unknown[] = [];
  const where: string[] = [];
  if (options.activeOnly !== false) where.push("w.active");
  if (options.keyword?.trim()) {
    // 代码和中文名都能搜：只匹配代码会让用户以为"搜索无效"
    params.push(options.keyword.trim());
    where.push(`(w.instrument_code ILIKE '%' || $${params.length} || '%'
              OR coalesce(i.name, '') ILIKE '%' || $${params.length} || '%')`);
  }
  const { rows } = await db.query<WatchItem>(
    `SELECT ${SELECT} FROM ${FROM} ${where.length ? `WHERE ${where.join(" AND ")}` : ""}
      ORDER BY w.active DESC, w.added_at DESC, w.id DESC`,
    params,
  );
  if (rows.length === 0) return [];
  // 行情与板块分两次补齐：自选项的写入路径继续只用原 SELECT，不带行情
  const codes = [...new Set(rows.map((row) => row.instrument_code))];
  const [quotes, boards] = await Promise.all([watchQuotes(db, codes), watchBoards(db, codes)]);
  const missing = { quote: null, change_pct_60d: null };
  return rows.map((row) => ({
    ...row, ...(quotes.get(row.instrument_code) ?? missing), boards: boards.get(row.instrument_code) ?? [],
  }));
}

const round2 = (value: number): number => Math.round(value * 100) / 100;

/** 最近 61 根日线里取最新收盘、前一根收盘与 60 个交易日前的收盘；不足 61 根就缺数，不用更早的日线凑。 */
async function watchQuotes(
  db: pg.Pool, codes: string[],
): Promise<Map<string, Pick<WatchItemView, "quote" | "change_pct_60d">>> {
  const { rows } = await db.query<{ instrument_code: string; date: string; close: number; prev_close: number | null; base_close: number | null; n: number }>(
    `WITH recent AS (
       SELECT i.code AS instrument_code, b.bar_date, b.close,
              row_number() OVER (PARTITION BY i.id ORDER BY b.bar_date DESC) AS rn
         FROM market_instrument i JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day'
        WHERE i.code = ANY($1::text[])
     ), last61 AS (SELECT * FROM recent WHERE rn <= 61)
    SELECT instrument_code, max(bar_date)::text AS date,
           (array_agg(close ORDER BY bar_date DESC))[1]::float8 AS close,
           (array_agg(close ORDER BY bar_date DESC))[2]::float8 AS prev_close,
           (array_agg(close ORDER BY bar_date ASC))[1]::float8 AS base_close,
           count(*)::int AS n
      FROM last61 GROUP BY instrument_code`, [codes]);
  return new Map(rows.map((row) => [row.instrument_code, {
    quote: {
      close: row.close, date: row.date,
      change_pct: row.prev_close && row.prev_close > 0 ? round2((row.close / row.prev_close - 1) * 100) : null,
    },
    change_pct_60d: row.n >= 61 && row.base_close && row.base_close > 0 ? round2((row.close / row.base_close - 1) * 100) : null,
  }]));
}

/** 当前仍有效的行业归属；同一标的可能同时属于大行业与细分行业，按代码排序后大行业在前。 */
async function watchBoards(db: pg.Pool, codes: string[]): Promise<Map<string, WatchItemView["boards"]>> {
  const { rows } = await db.query<{ instrument_code: string; code: string; name: string }>(
    `SELECT i.code AS instrument_code, board.code, board.name
       FROM market_instrument i
       JOIN market_board_membership m ON m.member_instrument_id = i.id
        AND m.effective_from <= current_date AND m.effective_to IS NULL
       JOIN market_board bd ON bd.instrument_id = m.board_instrument_id AND bd.board_type = 'industry' AND bd.active
       JOIN market_instrument board ON board.id = bd.instrument_id
      WHERE i.code = ANY($1::text[])
      ORDER BY i.code, board.code`, [codes]);
  const byCode = new Map<string, WatchItemView["boards"]>();
  for (const row of rows) {
    const list = byCode.get(row.instrument_code) ?? [];
    if (!list.some((item) => item.code === row.code)) list.push({ code: row.code, name: row.name });
    byCode.set(row.instrument_code, list);
  }
  return byCode;
}

/** 数据就绪：目标日与上一开市日都有标的日线才算可研究；否则按缺数显式返回。 */
export async function watchDataReadiness(
  db: pg.Pool,
  date: string,
  instrumentCode: string,
): Promise<{ ready: boolean; gaps: string[] }> {
  const now = new Date();
  const today = shanghaiDate(now);
  if (date > today || (date === today && shanghaiMinuteOfDay(now) < 15 * 60)) {
    return { ready: false, gaps: [`${date} 尚未收盘，等待正式日线`] };
  }
  const gaps: string[] = [];
  const bar = await db.query<{ n: string }>(
    `SELECT count(*)::text AS n FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
      WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date AND b.close > 0`, [instrumentCode, date]);
  if (Number(bar.rows[0]?.n ?? 0) === 0) gaps.push(`${instrumentCode} 缺少 ${date} 日线`);
  const prev = await db.query<{ date: string | null }>(
    "SELECT max(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date < $1::date", [date]);
  const prevDate = prev.rows[0]?.date ?? null;
  if (!prevDate) gaps.push("找不到上一开市日");
  else {
    const prevBar = await db.query<{ n: string }>(
      `SELECT count(*)::text AS n FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date = $2::date AND b.close > 0`, [instrumentCode, prevDate]);
    if (Number(prevBar.rows[0]?.n ?? 0) === 0) gaps.push(`${instrumentCode} 缺少 ${prevDate} 日线（前一开市日）`);
  }
  return { ready: gaps.length === 0, gaps };
}

export interface WatchResearchInput {
  date: string;
  /** 运行上下文：有了它才走联网查证工具循环，计量与时间线按 run/分支归集。 */
  run?: { run_id: string; branch_id: string; attempt: number | null };
  /** 本次是否为当前研究：回放不挂今天的网页证据，历史仍按原截止封闭。 */
  live?: boolean;
  item: WatchItem;
  question: string | null;
  agent: {
    id: string; version_id: string; version_no: number; model_id: string | null; tools: string[];
    /** 该版本冻结的提示词正文。 */
    prompt_content: string | null;
    model_snapshot?: Record<string, unknown> | null;
  };
  facts: Array<{ code: string; date: string; close: number; prev_close: number | null; return_pct: number | null }>;
  /** 目标日及之前的可核事实：估值、财报、量额、行业。缺的显式写缺，不补零。 */
  research?: WatchResearchFacts;
  read_refs?: string[];
}

export interface WatchResearchFacts {
  as_of: string;
  cutoff_at?: string;
  /** 基本面事实下界：当前研究取今天，回放等于研究日；与 as_of（行情日）分开记。 */
  fact_as_of?: string;
  industry: Array<{ board_code: string; name: string; board_type: string; latest?: ResearchBar | null; change_5d?: number | null; change_20d?: number | null;
    relative_and_breadth?: Pick<SectorSummaryRow, "rel_1d" | "rel_5d" | "rel_20d" | "members" | "comparable" | "advance_ratio" | "turnover_ratio" | "turnover_coverage" | "coverage" | "gaps"> | null }>;
  benchmark?: SectorSummary["benchmark"];
  valuation: {
    as_of_date: string; pe_ttm: number | null; pb: number | null; ps_ttm: number | null;
    dividend_yield: number | null; market_cap: number | null; source: string | null;
  } | null;
  /** 多期财报与累计同比：只给最新一期会把可用同比漏掉。 */
  fundamentals: Array<{
    report_period: string; as_of_date: string;
    revenue: number | null; net_profit: number | null; operating_cashflow: number | null;
    roe: number | null; gross_margin: number | null; debt_ratio: number | null;
    revenue_yoy_pct: number | null; net_profit_yoy_pct: number | null; source: string | null;
  }>;
  /** 已核现金分红（除权日与每股金额）：股息率缺数时的替代证据。 */
  dividends: Array<{ ex_date: string; dividend_per_share: number }>;
  bars: Array<{ date: string; close: number; volume: number | null; turnover: number | null } & Partial<ResearchBar>>;
  intraday?: ResearchBar[];
  structure?: ReturnType<typeof extractStructureLevels> | null;
  valuation_history?: unknown;
  profile?: unknown;
  profile_status?: string;
  news?: Array<{ ref: string; title: string; summary: string; facts: string; published_at: string; fetched_at: string; source: string; url: string; scope: string }>;
  dividend_yield_reference?: { cash_per_share: number; close: number; date: string; pct: number; basis: string; price_ref?: string } | null;
  /** 库内缺、过期、或当日不适用：逐条写清，不靠模型猜。 */
  gaps: string[];
}
export interface WatchResearchOutput {
  summary: string;
  /** 受控联网来源（服务端按工具真实返回写入，不是模型自填网址）。 */
  web_evidence?: import("./web-evidence.js").WebEvidence | null;
  points: string[];
  evidence: string[];
  counter_evidence: string[];
  invalidation: string;
  gaps: string[];
}
export type WatchResearchExecutor = ((input: WatchResearchInput) => Promise<WatchResearchOutput>) & {
  generator: "model" | "stub";
};

export function resolveWatchExecutor(pool?: pg.Pool): WatchResearchExecutor {
  const kind = (process.env.WORKBENCH_WATCH_EXECUTOR ?? "").trim();
  if (!kind) {
    throw new ApiError(409, "EXECUTOR_REQUIRED",
      "未配置自选研究执行器：需要 WORKBENCH_WATCH_EXECUTOR=llm，拒绝用硬编码结论充数");
  }
  if (kind === "stub") {
    // 已退役隔离走查：运行实例不再装配替身执行器
    throw new ApiError(409, "STUB_FORBIDDEN", "运行实例不提供自选研究替身执行器，请配置 llm");
  }
  if (kind === "llm") {
    if (!pool) throw new ApiError(409, "EXECUTOR_REQUIRED", "接入真实模型执行器需要数据库连接");
    return createLlmWatchExecutor(pool);
  }
  throw new ApiError(501, "EXECUTOR_NOT_CONFIGURED", `未接入的自选研究执行器：${kind}`);
}

export interface WatchRunView {
  run_id: string; date: string; item_id: string; instrument_code: string;
  trigger: WatchTrigger; status: string; reused: boolean;
  summary: { total: number; success: number; failed: number };
  branches: Array<{
    agent_id: string; version_no: number; status: string; output?: WatchResearchOutput | null; error: string | null;
    /** 该分支结论实际用到的公开来源，与行情日一起回查。 */
    web_evidence?: import("./web-evidence.js").WebEvidence | null;
  }>;
  /** 再领取时的缺项/重试失败说明：随任务记录可见，不吞成 success。 */
  gaps?: string[];
  /** 请求日没有当日日线时是否按最近已收盘日研究，以及原因。 */
  date_adjusted?: boolean;
  date_note?: string | null;
}

/** 重跑标记只认安全字符：它进入业务键，会被 LIKE 匹配，也会按冒号拆分。 */
function normalizeRerunToken(token: string | null | undefined): string | null {
  const value = token?.trim() ?? "";
  if (!value) return null;
  if (!/^[A-Za-z0-9_-]{8,64}$/u.test(value)) {
    throw new ApiError(400, "BAD_REQUEST", "rerun_token 只能是 8–64 位字母、数字、连字符或下划线");
  }
  return value;
}

/**
 * 研究业务键：日期 + 标的 + Agent 版本。同键命中即复用原运行，不重复调模型。
 * 手动重新复核带重跑标记时在键尾追加标记：同日同配置也追加一次新运行；同一标记重复提交仍命中同一条。
 */
export function watchKey(
  date: string, item: Pick<WatchItem, "id">, trigger: WatchTrigger, versionIds: string[], rerunToken?: string | null,
): string {
  const hash = crypto.createHash("sha256").update([...versionIds].sort().join(",")).digest("hex").slice(0, 12);
  const base = `${WATCH_TASK_CODE}:${trigger}:${date}:${item.id}:${hash}`;
  return rerunToken ? `${base}:${rerunToken}` : base;
}


/**
 * 自选研究的事实装配：复用市场研究的只读服务，按目标日取估值、财报、行业与量额。
 * 日期口径：行业与分红按"当日有效"（effective_from<=date 且 effective_to 为空或 >date）；
 * 行情按研究日（可能是上一收盘日），估值/财报按 factDate（当前研究=今天，回放=研究日）；
 * 两者都还要求真实入库时点不晚于本次冻结截止，晚到数据不穿透旧结论。
 * 缺什么写什么：库内缺、数据较旧、当日不适用分开写，不补零也不编。
 */
export async function loadWatchResearchFacts(
  db: pg.Pool,
  date: string,
  code: string,
  cutoff = `${date}T16:00:00Z`,
  factDate = date,
  options: { boardCode?: string | null; count?: number } = {},
): Promise<WatchResearchFacts> {
  const { queryStockResearch } = await import("../market/research.js");
  // 冻结可得时点：估值/财报表是 created_at，日线/分红是 fetched_at，不混用
  const research = await queryStockResearch(db, [code], factDate, { availableBefore: cutoff });
  const item = research.items.find((row) => row.code === code) as Record<string, unknown> | undefined;
  const gaps: string[] = [...((item?.gaps as string[] | undefined) ?? [])];

  const valuationRow = (item?.valuation ?? null) as Record<string, unknown> | null;
  const periods = (item?.fundamental_periods ?? []) as Array<Record<string, unknown>>;
  const latestPeriod = periods[0] ?? null;

  const bars = await readResearchBars(db, { code, date, cutoff, freq: "day", count: options.count ?? 250 });
  const intraday30 = await readResearchBars(db, { code, date, cutoff, freq: "30m", count: 60 });
  const intraday = intraday30.some((row) => row.date === date) ? intraday30 :
    await readResearchBars(db, { code, date, cutoff, freq: "60m", count: 60 }).then((rows) => rows.length ? rows : intraday30);
  // 当日有效的行业归属：历史日不能只看"当前仍有效"，否则拿今天新增的板块回填过去
  const industry = await db.query<{ board_code: string; name: string; board_type: string }>(
    `SELECT bi.code AS board_code, bi.name, bo.board_type
       FROM market_board_membership m
       JOIN market_instrument mi ON mi.id = m.member_instrument_id
       JOIN market_instrument bi ON bi.id = m.board_instrument_id
       LEFT JOIN market_board bo ON bo.instrument_id = m.board_instrument_id
      WHERE mi.code = $1 AND m.effective_from <= $2::date
        AND (m.effective_to IS NULL OR m.effective_to > $2::date)
        AND bo.board_type = 'industry'
      ORDER BY bi.code LIMIT 6`,
    [code, date],
  );
  if (options.boardCode && !industry.rows.some((row) => row.board_code === options.boardCode)) {
    const { rows } = await db.query<{ board_code: string; name: string; board_type: string }>(
      `SELECT i.code AS board_code, i.name, b.board_type FROM market_board b
        JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=$1`, [options.boardCode],
    );
    industry.rows.push(...rows);
  }
  const boardSummary = await buildSectorSummary(db, date, { cutoff, boardCodes: industry.rows.map((row) => row.board_code) });
  const boardContext = await Promise.all(industry.rows.map(async (row) => {
    const series = await readResearchBars(db, { code: row.board_code, date, cutoff, freq: "day", count: 21 });
    const latest = series.at(-1);
    const summary = boardSummary.rows.find((item) => item.board_code === row.board_code);
    return { ...row, latest: latest?.date === date ? latest : null, change_5d: summary?.ret_5d ?? null, change_20d: summary?.ret_20d ?? null,
      relative_and_breadth: summary ? { rel_1d: summary.rel_1d, rel_5d: summary.rel_5d, rel_20d: summary.rel_20d,
        coverage: summary.coverage, members: summary.members, comparable: summary.comparable, advance_ratio: summary.advance_ratio,
        turnover_ratio: summary.turnover_ratio, turnover_coverage: summary.turnover_coverage, gaps: summary.gaps } : null };
  }));
  // 已核现金分红：股息率为空时用它，而不是一句"缺股息率"了事
  const dividends = await db.query<{ ex_date: string; dividend_per_share: number }>(
    `SELECT a.ex_date::text AS ex_date, a.dividend_per_share::float8 AS dividend_per_share
       FROM market_corporate_action a JOIN market_instrument i ON i.id = a.instrument_id
      WHERE i.code = $1 AND a.ex_date <= $2::date AND a.fetched_at <= $3::timestamptz
        AND a.dividend_per_share > 0
      ORDER BY a.ex_date DESC LIMIT 20`,
    [code, factDate, cutoff],
  );
  const news = await db.query<NonNullable<WatchResearchFacts["news"]>[number]>(
    `SELECT 'news:' || n.id::text AS ref, n.title, n.summary, n.facts, n.published_at::text, n.fetched_at::text,
            n.source_name AS source, n.source_url AS url, n.scope
       FROM market_news_item n
      WHERE n.published_at BETWEEN $2::timestamptz - interval '72 hours' AND $2::timestamptz
        AND n.fetched_at <= $2::timestamptz AND n.source_level IN ('primary','professional')
        AND n.impact_level IN ('medium','high') AND btrim(n.source_url) <> '' AND btrim(n.source_name) <> ''
        AND (n.scope='market' OR EXISTS (SELECT 1 FROM market_news_item_instrument x JOIN market_instrument i ON i.id=x.instrument_id
                 WHERE x.item_id=n.id AND i.code=ANY($1::text[])))
      ORDER BY CASE WHEN n.scope='instrument' THEN 0 ELSE 1 END,n.published_at DESC LIMIT 12`,
    [[code, ...industry.rows.map((row) => row.board_code)], cutoff],
  );

  if (!bars.some((row) => row.date === date)) gaps.push(`${code} 缺 ${date} 目标日日线`);
  if (!intraday.some((row) => row.date === date)) gaps.push(`${code} 缺 ${date} 分时行情`);
  if (!valuationRow) gaps.push(`${code} 在 ${factDate} 及之前没有估值快照`);
  if (valuationRow && String(valuationRow.as_of_date ?? "") !== factDate) {
    const asOf = String(valuationRow.as_of_date ?? "");
    if (asOf < factDate) gaps.push(`最新估值快照日期 ${asOf}，早于资料截止日 ${factDate}`);
  }
  if (periods.length === 0) gaps.push(`${code} 在 ${factDate} 及之前没有财报快照`);
  if (industry.rows.length === 0) gaps.push(`${code} 在 ${date} 没有当日有效的行业/板块归属`);
  const last = bars.at(-1);
  const rawIntradayClose = intraday.find((bar) => bar.date === date && bar.adjustment === "none"
    && bar.freq === "30m" && bar.channel === "sina" && bar.time.endsWith(" 15:00"));
  const rawDailyClose = last?.date === date ? last.raw_close ?? (last.adjustment === "none" ? last.close : null) : null;
  const price = rawDailyClose ?? rawIntradayClose?.close ?? null;
  const yearAgo = new Date(Date.parse(`${date}T00:00:00Z`) - 365 * 86400_000).toISOString().slice(0,10);
  const paid = dividends.rows.filter((row) => row.ex_date > yearAgo && row.ex_date <= date);
  const cash = paid.reduce((sum, row) => sum + row.dividend_per_share, 0);
  // 仅按已核实已发生的现金分红与未复权收盘计算参考值，保留供应商股息率独立字段。
  const dividendReference = price && price > 0 && paid.length > 0 ? {
    cash_per_share: cash, close: price, date, pct: Math.round(cash / price * 10000) / 100,
    basis: `库内已核近365日现金分红合计÷目标日未复权收盘（${rawDailyClose ? "日线" : "收盘分时"}），分红覆盖见记录`,
    price_ref: rawDailyClose ? last!.ref : rawIntradayClose?.ref,
  } : null;
  if (valuationRow && valuationRow.dividend_yield == null && !dividendReference) gaps.push("股息率暂无可核快照或计算参考");

  const num = (value: unknown): number | null => (value === null || value === undefined ? null : Number(value));
  return {
    as_of: date,
    cutoff_at: cutoff,
    fact_as_of: factDate,
    industry: boardContext,
    benchmark: boardSummary.benchmark,
    valuation_history: item?.valuation_history ? (() => {
      const { observations, ...rest } = item.valuation_history as { observations?: Array<{ as_of_date: string; pe_ttm: number | null; pb: number | null }>; [key: string]: unknown };
      return { ...rest, first_date: observations?.[0]?.as_of_date ?? null, last_date: observations?.at(-1)?.as_of_date ?? null };
    })() : null,
    profile: item?.profile_status === "ready" ? item.profile : null,
    profile_status: String(item?.profile_status ?? "missing"),
    valuation: valuationRow ? {
      as_of_date: String(valuationRow.as_of_date ?? ""),
      pe_ttm: num(valuationRow.pe_ttm), pb: num(valuationRow.pb), ps_ttm: num(valuationRow.ps_ttm),
      dividend_yield: num(valuationRow.dividend_yield), market_cap: num(valuationRow.market_cap),
      source: valuationRow.source === null || valuationRow.source === undefined ? null : String(valuationRow.source),
    } : null,
    fundamentals: latestPeriod ? periods.slice(0, 8).map((period) => ({
      report_period: String(period.report_period ?? ""),
      as_of_date: String(period.as_of_date ?? ""),
      revenue: num(period.revenue), net_profit: num(period.net_profit),
      operating_cashflow: num(period.operating_cashflow), roe: num(period.roe),
      gross_margin: num(period.gross_margin), debt_ratio: num(period.debt_ratio),
      revenue_yoy_pct: num(period.revenue_yoy_pct), net_profit_yoy_pct: num(period.net_profit_yoy_pct),
      source: period.source === null || period.source === undefined ? null : String(period.source),
    })) : [],
    dividends: dividends.rows.map((row) => ({ ex_date: row.ex_date, dividend_per_share: row.dividend_per_share })),
    bars: bars.map((row) => ({ ...row, close: row.close! })),
    intraday,
    structure: bars.length > 0 ? extractStructureLevels(code, bars.at(-1)!.name, bars, intraday.at(-1)?.ma20 ?? null) : null,
    news: news.rows,
    dividend_yield_reference: dividendReference,
    gaps,
  };
}

function watchFacts(code: string, research: WatchResearchFacts): WatchResearchInput["facts"] {
  return research.bars.slice(-2).reverse().map((bar) => ({
    code, date: bar.date, close: bar.close, prev_close: bar.prev_close ?? null,
    return_pct: bar.return_pct ?? null,
  }));
}

/** 同标的同日同触发方式同 Agent 组合已有运行就复用，重复调度不重复执行。 */


/**
 * 研究目标日的最终判定（纯函数，便于回归）：
 * - 只有"人工发起且没指定日期"才允许退到最近可研究的已收盘日；
 * - 定时任务与显式指定日期一律按原目标日：当日日线没到就 waiting 等，不能用昨天顶替，
 *   否则会把旧报告复用成当日已完成。
 */
export function planWatchResearch(input: {
  /** 调用方是否显式指定了目标日（定时任务、手动指定历史日都为 true）。 */
  explicitDate: boolean;
  requestedDate: string;
  resolved: { date: string; adjusted: boolean; note: string | null } | null;
  readiness: { ready: boolean; gaps: string[] };
}): { waiting: boolean; date: string; adjusted: boolean; note: string | null; gaps: string[] } {
  if (!input.explicitDate && input.resolved) {
    if (!input.resolved.adjusted && input.resolved.note) {
      return { waiting: true, date: input.requestedDate, adjusted: false, note: input.resolved.note, gaps: [input.resolved.note] };
    }
    if (input.resolved.adjusted) {
      // 人工默认日期：退到最近已收盘日继续研究，原因随结果返回
      return {
        waiting: !input.readiness.ready,
        date: input.resolved.date, adjusted: true,
        note: input.resolved.note, gaps: input.readiness.gaps,
      };
    }
  }
  if (!input.readiness.ready) {
    const note = `${input.requestedDate} 的日线尚未就绪，按目标日等待，不用前一交易日替代`;
    return {
      waiting: true, date: input.requestedDate, adjusted: false,
      note, gaps: [...input.readiness.gaps, note],
    };
  }
  return { waiting: false, date: input.requestedDate, adjusted: false, note: null, gaps: [] };
}

/**
 * 自选研究的按需补采（服务端冻结口径，不走模型工具）：
 * - 只有"当前研究"（人工今天发起、或定时当天）才补；显式历史日/回放只读原库；
 * - 只补本次缺、且该分支有 valuation/financial 授权的模块，已有数据不出网；
 * - 真的补采了才放宽截止回读，并把真实入库时点写进缺项说明，历史运行不受影响。
 */
async function collectWatchFacts(
  db: pg.Pool,
  input: { runId: string; date: string; requestedDate: string; code: string; grantedTools: string[]; live?: boolean },
): Promise<{ cutoff: string; factDate: string; live: boolean; notes: string[] }> {
  const frozenCutoff = `${input.date}T16:00:00Z`;
  const today = new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
  // live 由调用方判定：人工今天发起（即使行情回退到上一收盘日）、或今天创建的运行重试；
  // 显式历史日与历史补跑都是回放，不补采、也不让晚入库记录穿透。
  const live = input.live ?? input.requestedDate >= today;
  const factDate = live ? today : input.date;
  if (!live) return { cutoff: frozenCutoff, factDate, live, notes: [] };
  // 当前研究的事实按"现在"可得：同一研究周期里已补到的记录直接复用，不重复出网
  const nowCutoff = new Date().toISOString();
  const guard = readGuardEnv();
  const allowCollect = guard.mode === "takeover" && guard.writeEnabled && guard.takeoverConfirmed
    && guard.capabilities.includes("collect");
  if (!allowCollect) {
    return { cutoff: nowCutoff, factDate, live, notes: ["当前实例没有采集写能力，本次缺项只记录不补采"] };
  }
  const marketNotes = input.grantedTools.includes("market")
    ? await collectResearchIntraday(db, { code: input.code, date: input.date, runId: input.runId }) : [];
  const needs = {
    valuation: input.grantedTools.includes("valuation") || input.grantedTools.includes("financial"),
    fundamental: input.grantedTools.includes("financial"),
    dividends: input.grantedTools.includes("financial"),
    freshValuation: true,
    history: true,
  };
  if (!needs.valuation && !needs.fundamental) {
    return { cutoff: new Date().toISOString(), factDate, live, notes: marketNotes };
  }
  try {
    const { ensureMemberFundamentals } = await import("./member-fundamentals.js");
    const [item] = await ensureMemberFundamentals(db, {
      kind: "watch", date: input.date, cutoff: frozenCutoff, instrumentCode: input.code,
      allowCollect: true, needs, jobRunId: input.runId, live: true,
    }, [input.code]);
    // 只要有模块真的写进库就放宽截止：新记录按其真实入库时点用于当前研究，
    // 部分模块失败（例如分红没有除权事件）不影响已落库的估值与财报被读到
    // 当前研究一律按"现在"回读；本次是否真补过由 item.collected 与缺项说明体现
    return { cutoff: new Date().toISOString(), factDate, live, notes: [...marketNotes, ...(item?.gaps ?? [])] };
  } catch (error) {
    // 补采失败不阻断研究本身：照实写进缺项，让结论按缺数呈现
    return { cutoff: new Date().toISOString(), factDate, live, notes: [...marketNotes, `按需补采失败：${(error as Error).message}`] };
  }
}

/** 自选研究的分支工件：在通用分槽之上多存一个研究问题，供重新复核预填。 */
type WatchBranchArtifact = AgentBranchArtifact & { question?: string | null; live?: boolean };

function watchOutputGaps(artifact: AgentBranchArtifact): string[] {
  return [...new Set(Object.values(artifact.slots).flatMap((slot) =>
    (slot.output as WatchResearchOutput | null)?.gaps ?? []))];
}

export async function runWatchResearch(
  db: pg.Pool,
  input: {
    date?: string | null; item_id: string; agent_ids: string[]; trigger: WatchTrigger; question?: string | null;
    executor?: WatchResearchExecutor;
    /** 手动重新复核的重跑标记：参与业务键，同日同配置也追加一次新运行；同一标记重复提交仍命中同一条。 */
    rerun_token?: string | null;
  },
): Promise<WatchRunView> {
  // 只有"人工发起且没指定日期"才允许回退到最近已收盘日；定时与显式日期都按原目标日
  const explicitDate = typeof input.date === "string" && input.date.trim() !== "";
  const requestedDate = explicitDate
    ? input.date!.trim()
    : new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(requestedDate)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  // 先判只读：只读实例的写请求直接报 WRITE_READONLY，不让参数/执行器错误盖住真实原因。
  await assertWorkbenchWriteAllowed(db, "plan");
  const executor = input.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置执行器");
  if (input.agent_ids.length === 0) throw new ApiError(400, "BAD_REQUEST", "至少选择一个 Agent");
  if (input.agent_ids.length > 6) throw new ApiError(400, "BAD_REQUEST", "单次最多选择 6 个 Agent");
  // 重跑标记只对手动发起生效：每日复核保持按日去重，重复调度不重复执行。
  const rerunToken = input.trigger === "manual" ? normalizeRerunToken(input.rerun_token) : null;
  const question = input.question?.trim() || null;

  const itemRow = await db.query<WatchItem>(`SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint AND w.active`, [input.item_id]);
  const item = itemRow.rows[0];
  if (!item) throw new ApiError(404, "WATCH_ITEM_NOT_FOUND", "自选标的已移出或不存在");

  // 人工默认日期：先看能不能退到最近已收盘日；定时/显式日期不看这个
  const resolved = explicitDate ? null : await resolveWatchResearchDate(db, item.instrument_code, requestedDate);
  const readinessDate = resolved?.date ?? requestedDate;
  const readiness = await watchDataReadiness(db, readinessDate, item.instrument_code);
  const plan = planWatchResearch({ explicitDate, requestedDate, resolved, readiness });
  if (plan.waiting) {
    return {
      run_id: "", date: plan.date, item_id: item.id, instrument_code: item.instrument_code,
      trigger: input.trigger, status: "waiting", reused: false,
      summary: { total: 0, success: 0, failed: 0 }, branches: [], gaps: plan.gaps,
      date_adjusted: plan.adjusted, date_note: plan.note,
    };
  }
  const researchDate = plan.date;
  const resolvedNote = plan.note;
  const live = !explicitDate || requestedDate === shanghaiDate(new Date());

  const resolvedAgents: Array<Awaited<ReturnType<typeof resolveAgentVersion>>> = [];
  for (const agentId of input.agent_ids) resolvedAgents.push(await resolveAgentVersion(db, agentId));
  const key = watchKey(researchDate, item, input.trigger, resolvedAgents.map((v) => v.agent_version_id), rerunToken);
  const tasks = await ensureWorkbenchTasks(db);
  const taskId = tasks[WATCH_TASK_CODE];
  if (!taskId) throw new ApiError(409, "TASK_NOT_REGISTERED", "自选研究任务未注册");

  const created = await inServiceTransaction(db, async (client) => {
    const existing = await client.query<{ id: string; status: string; artifacts: unknown[] }>(
      `SELECT id::text, status, artifacts FROM job_run
        WHERE job_id = $1::bigint AND target_date = $2::date AND artifacts @> $3::jsonb
        ORDER BY id DESC LIMIT 1`,
      [taskId, researchDate, JSON.stringify([{ kind: "agent_branches", business_key: key }])]);
    if (existing.rows[0]) return { reused: existing.rows[0], runId: null };
    // 研究问题随分支工件留存：历史回读与重新复核预填都用它，旧运行没有这一项就是 null。
    let artifact: WatchBranchArtifact = { kind: "agent_branches", business_key: key, slots: {}, question, live };
    for (const version of resolvedAgents) {
      artifact = upsertBranchSlot(artifact, {
        agent_id: version.agent_id, agent_version_id: version.agent_version_id, version_no: version.version_no,
        status: "queued", attempts: 0, output: null, error: null, model: version.model_snapshot ?? null,
        updated_at: new Date().toISOString(),
      });
    }
    const inserted = await client.query<{ id: string }>(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, created_at)
       VALUES ($1::bigint, $2::date, $3, 'running', 0, $4::jsonb, '[]'::jsonb, $5, now(), now()) RETURNING id::text`,
      [taskId, researchDate, input.trigger === "scheduled" ? "cron" : "manual",
        JSON.stringify(writeBranchArtifact([], artifact)),
        `自选研究 ${input.trigger}：${item.instrument_code} ${researchDate}`]);
    return { reused: null, runId: inserted.rows[0]!.id };
  });

  const buildView = (runId: string, artifact: AgentBranchArtifact, reused: boolean): WatchRunView => {
    const summary = summarizeBranches(artifact);
    return {
      run_id: runId, date: researchDate, item_id: item.id, instrument_code: item.instrument_code,
      trigger: input.trigger,
      status: summary.all_success ? "success" : summary.success > 0 ? "partial" : "failed",
      reused,
      summary: { total: summary.total, success: summary.success, failed: summary.failed },
      branches: Object.values(artifact.slots).map((slot) => ({
        agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
        output: (slot.output as WatchResearchOutput | null) ?? null, error: slot.error,
        web_evidence: slot.web_evidence ?? null,
      })),
      date_adjusted: plan.adjusted, date_note: resolvedNote,
      gaps: watchOutputGaps(artifact),
    };
  };

  if (created.reused) {
    const artifact = readBranchArtifact(created.reused.artifacts, key);
    return { ...buildView(created.reused.id, artifact, true) };
  }

  const runId = created.runId!;
  // 先查库、缺项按需补采落库，再按真实可得时点回读；回放/历史日不补采
  const context = await collectWatchFacts(db, {
    runId, date: researchDate, requestedDate, code: item.instrument_code,
    grantedTools: [...new Set(resolvedAgents.flatMap((version) => version.tools))],
    // 没显式指定日期就是当前研究；显式指定今天的也算当前研究
    live,
  });
  const researchFacts = await loadWatchResearchFacts(db, researchDate, item.instrument_code, context.cutoff, context.factDate);
  if (context.notes.length > 0) researchFacts.gaps.unshift(...context.notes);
  const facts = watchFacts(item.instrument_code, researchFacts);
  let artifact: AgentBranchArtifact = { kind: "agent_branches", business_key: key, slots: {} };
  for (const version of resolvedAgents) {
    const base = {
      agent_id: version.agent_id, agent_version_id: version.agent_version_id,
      version_no: version.version_no, model: version.model_snapshot ?? null,
    };
    try {
      const output = await executor({
        date: researchDate, item, question,
        research: researchFacts,
        // 运行上下文：联网查证与计量都按本次 run/分支归集
        run: { run_id: runId, branch_id: version.agent_version_id, attempt: 1 },
        live: context.live,
        agent: {
          id: version.agent_id, version_id: version.agent_version_id, version_no: version.version_no,
          model_id: version.model_id, tools: version.tools, prompt_content: version.prompt_content,
          model_snapshot: version.model_snapshot,
        },
        facts,
      });
      artifact = await writeBranchSlotLocked(db, {
        run_id: runId, business_key: key,
        slot: {
          ...base, status: "success", attempts: 1, output, error: null,
          web_evidence: output.web_evidence ?? null, updated_at: new Date().toISOString(),
        },
      });
    } catch (error) {
      artifact = await writeBranchSlotLocked(db, {
        run_id: runId, business_key: key,
        slot: {
          ...base, status: "failed", attempts: 1, output: null,
          error: `分支失败：${(error as Error).message}`, updated_at: new Date().toISOString(),
        },
      });
    }
  }
  const summary = summarizeBranches(artifact);
  const status = summary.all_success ? "success" : summary.success > 0 ? "partial" : "failed";
  await db.query("UPDATE job_run SET status = $2, data_gaps = $3::jsonb, finished_at = now() WHERE id = $1::bigint",
    [runId, status, JSON.stringify(watchOutputGaps(artifact))]);
  return buildView(runId, artifact, false);
}

/**
 * 研究用的目标日：请求当天还没收盘/没有当日日线时，退到该标的最近可研究的已收盘开市日。
 * 缺当日日线是"数据还没到"，不是执行器失败；一天都没有才按缺数返回。
 */
export async function resolveWatchResearchDate(
  db: pg.Pool,
  instrumentCode: string,
  requested: string,
): Promise<{ date: string; adjusted: boolean; note: string | null }> {
  const now = new Date();
  const today = shanghaiDate(now);
  const beforeClose = requested >= today && shanghaiMinuteOfDay(now) < 15 * 60;
  const { rows } = await db.query<{ d: string | null }>(
    `SELECT max(b.bar_date)::text AS d
       FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
       JOIN market_trading_day d ON d.trade_date = b.bar_date AND d.is_open
      WHERE i.code = $1 AND b.freq = 'day' AND b.bar_date <= $2::date AND b.close > 0
        AND (NOT $3::boolean OR b.bar_date < $2::date)`,
    [instrumentCode, requested < today ? requested : today, beforeClose],
  );
  const latest = rows[0]?.d ?? null;
  if (latest === requested) return { date: requested, adjusted: false, note: null };
  if (!latest) {
    return { date: requested, adjusted: false, note: `${instrumentCode} 在 ${requested} 及之前没有任何日线，无法研究` };
  }
  return {
    date: latest, adjusted: true,
    note: `${requested} 还没有 ${instrumentCode} 的当日日线，按最近已收盘的 ${latest} 研究`,
  };
}

export async function retryWatchFailed(
  db: pg.Pool,
  input: { run_id: string; executor: WatchResearchExecutor },
): Promise<WatchRunView> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const { rows } = await db.query<{ artifacts: unknown[]; target_date: string; trigger_kind: string; created_at: string }>(
    "SELECT artifacts, target_date::text, trigger_kind, created_at FROM job_run WHERE id = $1::bigint", [input.run_id]);
  const row = rows[0];
  if (!row) throw new ApiError(404, "RUN_NOT_FOUND", "研究运行不存在");
  const artifact = (Array.isArray(row.artifacts) ? row.artifacts : [])
    .find((item) => (item as { kind?: string }).kind === "agent_branches") as WatchBranchArtifact | undefined;
  if (!artifact) throw new ApiError(404, "RUN_NOT_FOUND", "研究运行缺少分支工件");
  const parts = artifact.business_key.split(":");
  const itemId = parts[3] ?? "";
  const trigger = (parts[1] as WatchTrigger) ?? "manual";
  // 失败分支重试沿用发起时的问题：工件里没有留存（旧运行）才是 null
  const question = typeof artifact.question === "string" && artifact.question.trim() !== "" ? artifact.question : null;
  const failedVersionIds = Object.values(artifact.slots).filter((slot) => slot.status === "failed").map((slot) => slot.agent_version_id);
  if (failedVersionIds.length === 0) {
    const summary = summarizeBranches(artifact);
    return { run_id: input.run_id, date: row.target_date, item_id: itemId, instrument_code: "", trigger,
      status: "success", reused: true, summary: { total: summary.total, success: summary.success, failed: 0 },
      branches: Object.values(artifact.slots).map((slot) => ({
        agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status,
        output: (slot.output as WatchResearchOutput | null) ?? null, error: slot.error })) };
  }

  const item = (await db.query<WatchItem>(`SELECT ${SELECT} FROM ${FROM} WHERE w.id = $1::bigint`, [itemId])).rows[0];
  if (!item) throw new ApiError(404, "WATCH_ITEM_NOT_FOUND", "自选标的不存在");
  // 重试分支与首次同样的口径：当前研究才补采，回放不补；事实按真实可得时点回读
  const grantedTools = new Set<string>();
  for (const slot of Object.values(artifact.slots)) {
    for (const tool of (await resolveAgentVersion(db, slot.agent_id)).tools) grantedTools.add(tool);
  }
  const context = await collectWatchFacts(db, {
    runId: input.run_id, date: row.target_date, requestedDate: row.target_date,
    code: item.instrument_code, grantedTools: [...grantedTools],
    // 今天创建的运行属于当前研究：重试沿用同一条可得口径，不因目标日是上一收盘日就退回回放
    live: artifact.live !== false && new Date(row.created_at).toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" })
      >= new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" }),
  });
  const researchFacts = await loadWatchResearchFacts(
    db, row.target_date, item.instrument_code, context.cutoff, context.factDate);
  if (context.notes.length > 0) researchFacts.gaps.unshift(...context.notes);
  const facts = watchFacts(item.instrument_code, researchFacts);
  let current: AgentBranchArtifact = artifact;
  for (const versionId of failedVersionIds) {
    const slot = current.slots[versionId];
    if (!slot) continue;
    const version = await resolveAgentVersion(db, slot.agent_id);
    if (version.agent_version_id !== versionId) {
      throw new ApiError(409, "AGENT_VERSION_CHANGED", "Agent 已改版，不能沿用原分支重试；请重新发起研究");
    }
    try {
      const output = await input.executor({
        date: row.target_date, item, question,
        agent: { id: version.agent_id, version_id: versionId, version_no: version.version_no, model_id: version.model_id, tools: version.tools, prompt_content: version.prompt_content, model_snapshot: version.model_snapshot },
        facts,
        research: researchFacts,
        run: { run_id: input.run_id, branch_id: versionId, attempt: slot.attempts + 1 },
        live: context.live,
      });
      current = await writeBranchSlotLocked(db, {
        run_id: input.run_id, business_key: artifact.business_key,
        slot: { ...slot, status: "success", attempts: slot.attempts + 1, output, error: null, updated_at: new Date().toISOString() },
      });
    } catch (error) {
      current = await writeBranchSlotLocked(db, {
        run_id: input.run_id, business_key: artifact.business_key,
        slot: { ...slot, status: "failed", attempts: slot.attempts + 1, output: null, error: (error as Error).message, updated_at: new Date().toISOString() },
      });
    }
  }
  const summary = summarizeBranches(current);
  const status = summary.all_success ? "success" : summary.success > 0 ? "partial" : "failed";
  await db.query("UPDATE job_run SET status = $2, data_gaps = $3::jsonb, finished_at = now() WHERE id = $1::bigint",
    [input.run_id, status, JSON.stringify(watchOutputGaps(current))]);
  return {
    run_id: input.run_id, date: row.target_date, item_id: itemId, instrument_code: item.instrument_code,
    trigger, status, reused: false,
    summary: { total: summary.total, success: summary.success, failed: summary.failed },
    gaps: watchOutputGaps(current),
    branches: Object.values(current.slots).map((s) => ({
      agent_id: s.agent_id, version_no: s.version_no, status: s.status,
      output: (s.output as WatchResearchOutput | null) ?? null, error: s.error })),
  };
}

interface WatchRunRow {
  run_id: string; date: string; trigger: string; status: string; created_at: string; branches: unknown[];
  /** 发起时填写的研究问题；旧运行没有留存时为 null。 */
  question: string | null;
}

/** 某标的的研究历史（手动与定时都保留，移出后仍可回查）。 */
export async function watchHistory(db: pg.Pool, itemId: string, limit = 20): Promise<WatchRunRow[]> {
  const item = await db.query<{ instrument_code: string }>(
    "SELECT instrument_code FROM workbench_watch_item WHERE id = $1::bigint", [itemId]);
  if (!item.rows[0]) throw new ApiError(404, "WATCH_ITEM_NOT_FOUND", "自选标的不存在");
  const { rows } = await db.query<{ run_id: string; date: string; trigger: string; status: string; created_at: string; artifacts: unknown[] }>(
    `SELECT r.id::text AS run_id, r.target_date::text AS date, r.trigger_kind AS trigger, r.status,
            to_char(r.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at, r.artifacts
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE d.code = $1 AND r.artifacts @> $2::jsonb
        AND EXISTS (
          SELECT 1 FROM jsonb_array_elements(r.artifacts) a
           WHERE a->>'kind' = 'agent_branches' AND a->>'business_key' LIKE $3
        )
      ORDER BY r.id DESC LIMIT $4`,
    [WATCH_TASK_CODE, JSON.stringify([{ kind: "agent_branches" }]), `%:${itemId}:%`, Math.min(Math.max(limit, 1), 100)]);
  return rows.map((r) => {
    const artifact = readBranchArtifact(r.artifacts, findKey(r.artifacts)) as WatchBranchArtifact;
    return {
      run_id: r.run_id, date: r.date, trigger: r.trigger === "cron" ? "scheduled" : "manual", status: r.status,
      created_at: r.created_at,
      question: typeof artifact.question === "string" && artifact.question.trim() !== "" ? artifact.question : null,
      branches: Object.values(artifact.slots).map((slot) => ({
        agent_id: slot.agent_id, version_no: slot.version_no, status: slot.status, output: slot.output ?? null, error: slot.error,
      })),
    };
  });
}

function findKey(artifacts: unknown[]): string {
  const found = (Array.isArray(artifacts) ? artifacts : [])
    .find((item) => (item as { kind?: string }).kind === "agent_branches") as { business_key?: string } | undefined;
  return found?.business_key ?? "";
}

/** 每日到期复核：只跑 active + daily_enabled 的标的；未就绪返回 waiting，可稍后续跑。 */
export async function runDueWatchResearch(
  db: pg.Pool,
  input: { date: string; executor: WatchResearchExecutor },
): Promise<{ date: string; ran: WatchRunView[]; waiting: Array<{ item_id: string; instrument_code: string; gaps: string[] }>; skipped: number }> {
  const items = (await db.query<WatchItem>(
    `SELECT ${SELECT} FROM ${FROM} WHERE w.active AND w.daily_enabled ORDER BY w.id`)).rows;
  const ran: WatchRunView[] = [];
  const waiting: Array<{ item_id: string; instrument_code: string; gaps: string[] }> = [];
  for (const item of items) {
    const agentIds = Array.isArray(item.daily_agent_ids) ? item.daily_agent_ids.map(String) : [];
    if (agentIds.length === 0) continue;
    const result = await runWatchResearch(db, {
      date: input.date, item_id: item.id, agent_ids: agentIds, trigger: "scheduled", executor: input.executor,
    });
    if (result.status === "waiting") {
      waiting.push({ item_id: item.id, instrument_code: item.instrument_code, gaps: (result as WatchRunView & { gaps?: string[] }).gaps ?? [] });
      continue;
    }
    ran.push(result);
  }
  const total = (await db.query<{ n: string }>("SELECT count(*)::text AS n FROM workbench_watch_item WHERE active")).rows[0];
  return { date: input.date, ran, waiting, skipped: Math.max(0, Number(total?.n ?? 0) - items.length) };
}

/**
 * 调度器再领取：未就绪的标的留到下次；已跑过但仍有失败分支的只重试失败分支，
 * 成功分支不重跑、不改写。重试本身出错照实记账，不把任务标成成功。
 */
export async function resumeWatchDue(
  db: pg.Pool,
  input: { date: string; executor: WatchResearchExecutor },
): Promise<Awaited<ReturnType<typeof runDueWatchResearch>>> {
  const due = await runDueWatchResearch(db, input);
  const ran: WatchRunView[] = [];
  for (const view of due.ran) {
    if (view.status === "success" || view.status === "waiting") { ran.push(view); continue; }
    try {
      ran.push(await retryWatchFailed(db, { run_id: view.run_id, executor: input.executor }));
    } catch (error) {
      ran.push({ ...view, gaps: [...(view.gaps ?? []), `失败分支重试失败：${(error as Error).message}`] });
    }
  }
  return { ...due, ran };
}
