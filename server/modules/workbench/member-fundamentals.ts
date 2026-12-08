// 按需补采估值/财报/分红：先查原库 → 只补缺失项 → 领域服务落库 → 回读。
// 约束（见 08/06 PRD）：
// - 标的、授权、目标日都由服务端冻结，工具入参只给代码；
// - 单次最多 5 只，已有数据不出网；
// - 历史目标日不补采：今天从供应商拿到的快照不能当成过去某日的事实；
// - 同一数据集并发去重：拿不到 advisory lock 就等对方落库后回读，不重复请求。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { fetchFinancialAndStore, fetchFundamentalHistoryAndStore } from "../../datasource/service.js";

type Db = Pick<pg.Pool, "query">;

export const MEMBER_FACTS_LIMIT = 5;

export interface MemberFactsScope {
  /** board：只能用本次冻结成分；watch：只能用该自选标的。 */
  kind: "board" | "watch";
  /** 服务端冻结的研究日（不是模型给的）。 */
  date: string;
  /** 冻结的可得时点：created_at / fetched_at 都不能晚于它。 */
  cutoff: string;
  /** kind=board 时的冻结成分。 */
  boardCode?: string;
  boardMembers?: string[];
  /** kind=watch 时的标的。 */
  instrumentCode?: string;
  /** 当前实例是否有采集写能力；只读时只查不补。 */
  allowCollect: boolean;
  /** 本次分支被授权的可补模块：有 valuation 才补估值，有 financial 才补财报与分红。 */
  needs?: { valuation?: boolean; fundamental?: boolean; dividends?: boolean; freshValuation?: boolean; history?: boolean };
  jobRunId?: string | null;
  /**
   * 本次是不是"当前研究"：
   * - true：研究就发生在现在（含人工今天发起、行情回退到上一收盘日），缺项允许补采，
   *   事实按"现在"取最新可得，并逐条标明真实入库时点；
   * - false：历史目标日回放，按原截止封闭，不补采，晚入库的记录也不穿透。
   * 不给时按 date 是否早于今天推导，保持老调用方行为。
   */
  live?: boolean;
}

export interface MemberFactsItem {
  code: string;
  name: string | null;
  /** cached=库内已有；fetched=本次补采后回读；unavailable=仍未拿到。 */
  state: "cached" | "fetched" | "unavailable";
  /** 本次是否真的写过库（部分模块失败时仍为 true）：调用方据此放宽回读截止。 */
  collected?: boolean;
  valuation: Record<string, unknown> | null;
  fundamentals: Array<Record<string, unknown>>;
  dividends: Array<{ ex_date: string; dividend_per_share: number }>;
  as_of: { valuation: string | null; fundamental: string | null };
  /** 本次补采记录的真实可得时点（晚于冻结截止时只用于当前研究）。 */
  available_at?: { valuation: string | null; fundamental: string | null; dividends: string | null };
  gaps: string[];
}

function shanghaiToday(): string {
  return new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
}

function assertAllowed(scope: MemberFactsScope, code: string): void {
  if (scope.kind === "watch") {
    if (scope.instrumentCode !== code) {
      throw new ApiError(403, "INSTRUMENT_NOT_IN_FROZEN_SCOPE", `本次研究只允许查询 ${scope.instrumentCode}，收到 ${code}`);
    }
    return;
  }
  const members = scope.boardMembers ?? [];
  if (members.length === 0) {
    throw new ApiError(409, "NO_FROZEN_MEMBERS", "本次运行没有该板块的冻结成分，按缺项处理");
  }
  if (!members.includes(code)) {
    throw new ApiError(403, "INSTRUMENT_NOT_IN_FROZEN_SCOPE", `${code} 不在板块 ${scope.boardCode ?? ""} 的冻结成分里`);
  }
}

/**
 * 读"目标日可得"的记录：事实日期与真实入库时点双重约束。
 * cutoff 独立传入：冻结读用本次截止，补采后回读才放宽到"现在"。
 * factDate 是事实下界：回放按目标日，当前研究按今天（行情日可以更早，基本面取最新可得）。
 */
async function readUsable(
  db: Db,
  code: string,
  cutoff: string,
  factDate: string,
): Promise<MemberFactsItem> {
  const gaps: string[] = [];
  const valuation = await db.query<Record<string, unknown>>(
    `SELECT v.as_of_date::text AS as_of_date, v.pe_ttm::float8 AS pe_ttm, v.pb::float8 AS pb,
            v.ps_ttm::float8 AS ps_ttm, v.dividend_yield::float8 AS dividend_yield,
            v.market_cap::float8 AS market_cap, v.source,
            to_char(v.created_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at
       FROM valuation_snapshot v JOIN market_instrument i ON i.id = v.instrument_id
      WHERE i.code = $1 AND v.as_of_date <= $2::date AND v.created_at <= $3::timestamptz
      ORDER BY v.as_of_date DESC, v.id DESC LIMIT 1`,
    [code, factDate, cutoff],
  );
  const periods = await db.query<Record<string, unknown>>(
    `SELECT DISTINCT ON (f.report_period) f.as_of_date::text AS as_of_date, f.report_period::text AS report_period,
            f.revenue::float8 AS revenue, f.net_profit::float8 AS net_profit,
            f.operating_cashflow::float8 AS operating_cashflow, f.roe::float8 AS roe,
            f.gross_margin::float8 AS gross_margin, f.debt_ratio::float8 AS debt_ratio, f.source,
            (f.raw_summary->>'disclosure_date_basis'='reported') AS disclosure_verified,
            to_char(f.created_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at
       FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
      WHERE i.code = $1 AND f.as_of_date <= $2::date AND f.report_period <= $2::date
        AND f.created_at <= $3::timestamptz
      ORDER BY f.report_period DESC, f.as_of_date DESC, f.id DESC LIMIT 8`,
    [code, factDate, cutoff],
  );
  const dividends = await db.query<{ ex_date: string; dividend_per_share: number }>(
    `SELECT a.ex_date::text AS ex_date, a.dividend_per_share::float8 AS dividend_per_share
       FROM market_corporate_action a JOIN market_instrument i ON i.id = a.instrument_id
      WHERE i.code = $1 AND a.ex_date <= $2::date AND a.fetched_at <= $3::timestamptz
        AND a.dividend_per_share > 0
      ORDER BY a.ex_date DESC LIMIT 4`,
    [code, factDate, cutoff],
  );
  const nameRow = await db.query<{ name: string }>("SELECT name FROM market_instrument WHERE code = $1", [code]);
  const valuationRow = valuation.rows[0] ?? null;
  // 缺项按事实下界写（当前研究=今天，回放=目标日），别把"今天补到"说成"目标日就有"
  if (!valuationRow) gaps.push(`${code} 在 ${factDate} 及之前没有估值快照`);
  if (periods.rows.length === 0) gaps.push(`${code} 在 ${factDate} 及之前没有财报快照`);
  // 只标"晚于当前口径"这一种异常；"比目标日旧"由调用方按行情日与事实日分开写，避免同一件事说两遍
  if (valuationRow && String(valuationRow.as_of_date) > factDate) {
    gaps.push(`估值快照日期 ${String(valuationRow.as_of_date)} 晚于当前口径 ${factDate}，按最新可得处理`);
  }
  const complete = valuationRow !== null && periods.rows.length > 0;
  return {
    code,
    name: nameRow.rows[0]?.name ?? null,
    state: complete ? "cached" : "unavailable",
    valuation: valuationRow,
    fundamentals: periods.rows,
    dividends: dividends.rows,
    as_of: {
      valuation: valuationRow ? String(valuationRow.as_of_date) : null,
      fundamental: periods.rows[0] ? String(periods.rows[0].as_of_date) : null,
    },
    gaps,
  };
}

/**
 * 补采一只标的：只补本次缺、且该分支被授权的模块。
 * 用会话级 advisory lock 做跨进程去重：拿不到锁说明别的进程在补，直接回读。
 */
async function collectOne(
  db: pg.Pool,
  code: string,
  scope: MemberFactsScope,
  missing: { valuation: boolean; fundamental: boolean; dividends: boolean },
): Promise<{ fetched: boolean; modules: string[]; gaps: string[] }> {
  const needsValuation = missing.valuation && scope.needs?.valuation === true;
  const needsFundamental = missing.fundamental && scope.needs?.fundamental === true;
  const needsDividends = missing.dividends && scope.needs?.dividends === true;
  const modules: string[] = [];
  if (needsValuation || needsFundamental) modules.push("估值/财报");
  if (needsDividends) modules.push("分红");
  if (modules.length === 0) return { fetched: false, modules, gaps: [] };

  const client = await db.connect();
  const lockName = `member-fundamentals:${code}`;
  try {
    const locked = await client.query<{ ok: boolean }>(
      "SELECT pg_try_advisory_lock(hashtext(current_database()), hashtext($1)) AS ok", [lockName]);
    if (locked.rows[0]?.ok !== true) return { fetched: false, modules, gaps: ["另一进程正在补采该标的，本次只回读"] };
    const gaps: string[] = [];
    // 按模块分别记账：某一项失败不能把已经落库的其它项一起判成没补
    let wrote = false;
    const reason = (error: unknown): string => (error as Error).message;
    try {
      // 配额要根 Pool（写成用的是已借出的 client）；两个用途分开传，别让 helper 再去 connect
      const deps = { jobRunId: scope.jobRunId ?? undefined, hithinkDeps: { db } };
      // 只补本次缺且被授权的模块：仅缺分红时不再白跑估值与财报请求
      if (needsValuation || needsFundamental) {
        try {
          const outcome = await fetchFinancialAndStore(
            client as unknown as Db, { code }, deps,
            { valuation: needsValuation, fundamental: needsFundamental },
          );
          // 只有真写进库才算补过：调用成功但 0 行时保持"库内已有/仍缺"的真实状态
          wrote = wrote || outcome.rowsWritten > 0;
        } catch (error) {
          gaps.push(`估值/财报补采失败：${reason(error)}`);
        }
      }
      if (needsFundamental) {
        try {
          const history = await fetchFundamentalHistoryAndStore(client as unknown as Db, { code }, deps);
          wrote = wrote || history.rowsWritten > 0;
        } catch (error) {
          gaps.push(`财报历史补采失败：${reason(error)}`);
        }
      }
      if (needsDividends) {
        try {
          const { storeCorporateActions } = await import("../../datasource/service.js");
          const { fetchCorporateActions } = await import("../../datasource/hithink.js");
          const today = shanghaiToday();
          const fromDate = `${Number(today.slice(0, 4)) - 3}${today.slice(4)}`;
          // 分红独立缺失时也要能单独触发；配额同样用根 Pool
          const actions = await fetchCorporateActions(code, fromDate, today, { db });
          const stored = await storeCorporateActions(client as unknown as Db, code, actions);
          wrote = wrote || stored > 0;
        } catch (error) {
          gaps.push(`分红补采失败：${reason(error)}`);
        }
      }
      return { fetched: wrote, modules, gaps };
    } finally {
      await client.query("SELECT pg_advisory_unlock(hashtext(current_database()), hashtext($1))", [lockName]).catch(() => {});
    }
  } finally {
    client.release();
  }
}

/**
 * 按需补采入口：查库 → 只补缺项 → 回读。
 * 历史目标日一律不补采；只读实例只查不补。
 */
export async function ensureMemberFundamentals(
  db: pg.Pool,
  scope: MemberFactsScope,
  codes: string[],
): Promise<MemberFactsItem[]> {
  const unique = [...new Set(codes.map((code) => code.trim()).filter(Boolean))];
  if (unique.length === 0) throw new ApiError(400, "BAD_REQUEST", "codes 不能为空");
  if (unique.length > MEMBER_FACTS_LIMIT) {
    throw new ApiError(400, "TOOL_LIMIT_EXCEEDED", `每次最多查 ${MEMBER_FACTS_LIMIT} 只标的，请拆分查询`);
  }
  for (const code of unique) assertAllowed(scope, code);

  const today = shanghaiToday();
  // 当前研究（含行情回退到上一收盘日）按"现在"取事实并允许补采；历史回放按原截止封闭
  const live = scope.live ?? scope.date >= today;
  const factDate = live ? today : scope.date;
  const cutoffMs = new Date(scope.cutoff).getTime();
  const lateThan = (value: unknown): boolean => {
    const at = typeof value === "string" ? new Date(value).getTime() : Number.NaN;
    return Number.isFinite(at) && at > cutoffMs;
  };
  // 当前研究按"现在"读：同一研究周期内已经补到的记录直接复用，不重复出网；
  // 历史回放仍按本次冻结截止，晚入库的记录不穿透旧运行。
  const readCutoff = live ? new Date().toISOString() : scope.cutoff;
  const results: MemberFactsItem[] = [];
  for (const code of unique) {
    let item = await readUsable(db, code, readCutoff, factDate);
    const staleValuation = live && scope.needs?.freshValuation === true && item.as_of.valuation !== factDate;
    const historyMissing = scope.needs?.history === true && item.fundamentals.filter((row) => row.disclosure_verified === true).length < 8;
    // 同一日同一标的的补采已有回执时复用，不因供应商缺字段重复请求。
    const attempts = live && (!item.valuation || staleValuation || item.fundamentals.length === 0 || historyMissing) ? (await db.query<{ valuation: boolean; history: boolean }>(
      `SELECT EXISTS (SELECT 1 FROM market_fetch_run WHERE started_at >= $2::date::timestamp AT TIME ZONE 'Asia/Shanghai'
                       AND scope->'instruments' @> $1::jsonb AND scope->>'op'='financial_snapshots'
                       AND (scope->>'valuation')::boolean IS TRUE) AS valuation,
              EXISTS (SELECT 1 FROM market_fetch_run WHERE started_at >= $2::date::timestamp AT TIME ZONE 'Asia/Shanghai'
                       AND scope->'instruments' @> $1::jsonb AND scope->>'op'='fundamental_history') AS history`,
      [JSON.stringify([code]), factDate],
    )).rows[0] : undefined;
    const missing = {
      valuation: scope.needs?.valuation === true && (item.valuation === null || staleValuation) && !attempts?.valuation,
      fundamental: scope.needs?.fundamental === true && (item.fundamentals.length === 0 || historyMissing) && !attempts?.history,
      dividends: scope.needs?.dividends === true && item.dividends.length === 0,
    };
    // 分红独立缺失也要能单独触发，不被"估值财报齐全"挡住
    const wantsCollect = missing.valuation || missing.fundamental
      || missing.dividends;

    if (wantsCollect && !live) {
      results.push({ ...item, gaps: [...item.gaps, `目标日 ${scope.date} 是历史日期，不补采：今天拿到的快照不能当作当日事实`] });
      continue;
    }
    if (wantsCollect && !scope.allowCollect) {
      results.push({ ...item, gaps: [...item.gaps, "当前实例没有采集写能力，本次未补采"] });
      continue;
    }
    let collectedFetched = false;
    let collectGaps: string[] = [];
    if (wantsCollect) {
      const collected = await collectOne(db, code, scope, missing);
      collectedFetched = collected.fetched;
      collectGaps = collected.gaps;
      // 补采后按"现在"回读：只放宽截止，不放宽事实日期，口径仍是同一条
      item = await readUsable(db, code, new Date().toISOString(), factDate);
    }
    const merged = item.valuation !== null && item.fundamentals.length > 0;
    const late = lateThan(item.valuation?.created_at) || lateThan(item.fundamentals[0]?.created_at);
    // 当前研究补到的记录本来就晚于冻结截止：明确写成"只用于当前研究"，历史仍封闭
    results.push({
      ...item,
      // fetched 只代表"本次真的补采了"；晚于截止但早已在库里的记录仍算 cached
      state: merged ? (collectedFetched ? "fetched" : "cached") : "unavailable",
      collected: collectedFetched,
      available_at: {
        valuation: item.valuation?.created_at ? String(item.valuation.created_at) : null,
        fundamental: item.fundamentals[0]?.created_at ? String(item.fundamentals[0].created_at) : null,
        dividends: null,
      },
      gaps: [
        ...item.gaps,
        ...(live || !late ? [] : ["晚于本次冻结截止入库的记录不参与本次回放，历史运行按原截止封闭"]),
        ...collectGaps,
      ],
    });
  }
  return results;
}
