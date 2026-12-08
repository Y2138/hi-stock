// P2.2 研究产物最小验证器（只读）：只用冻结版本里的结构化判据求值。
// 没有 rule_spec 的旧版本明确不可验证；缺事实一律 pending，不用当前日期顺延，也不把缺数当命中。
import type pg from "pg";
import { readResearchVersion, type ResearchEnvelope } from "./research-service.js";

export type ResearchVerifyStatus = "triggered" | "invalidated" | "not_triggered" | "pending" | "unverifiable";

export interface ResearchVerifyCheck {
  key: string;
  label: string;
  expected: string;
  actual: string | null;
  pass: boolean | null;
}

export interface ResearchVerification {
  status: ResearchVerifyStatus;
  basis: string;
  pinned_date: string | null;
  checks: ResearchVerifyCheck[];
  gaps: string[];
  transmission: { status: string; note: string };
  version: { run_id: string; version_id: string };
}

/** 周期：两合约收盘与近月价差。 */
export function evaluateContractSpread(
  spec: {
    pinned_date: string;
    anchor_trigger_above: number;
    premium_trigger_above: number;
    anchor_invalid_below: number;
    premium_invalid_below: number;
  },
  facts: { anchor_close: number | null; near_close: number | null },
): { status: ResearchVerifyStatus; checks: ResearchVerifyCheck[]; gaps: string[] } {
  const premium = facts.anchor_close !== null && facts.near_close !== null ? facts.near_close - facts.anchor_close : null;
  const anchorText = facts.anchor_close === null ? null : String(facts.anchor_close);
  const premiumText = premium === null ? null : String(premium);
  const checks: ResearchVerifyCheck[] = [
    {
      key: "anchor_close",
      label: "锚定合约收盘",
      expected: `> ${spec.anchor_trigger_above}`,
      actual: anchorText,
      pass: facts.anchor_close === null ? null : facts.anchor_close > spec.anchor_trigger_above,
    },
    {
      key: "premium",
      label: "近月升水",
      expected: `> ${spec.premium_trigger_above}`,
      actual: premiumText,
      pass: premium === null ? null : premium > spec.premium_trigger_above,
    },
  ];
  const gaps: string[] = [];
  if (facts.anchor_close === null) gaps.push(`${spec.pinned_date} 锚定合约日线缺失`);
  if (facts.near_close === null) gaps.push(`${spec.pinned_date} 近月合约日线缺失`);
  if (gaps.length > 0) return { status: "pending", checks, gaps };

  const anchorAbove = facts.anchor_close! > spec.anchor_trigger_above;
  const premiumAbove = premium! > spec.premium_trigger_above;
  const anchorBelow = facts.anchor_close! < spec.anchor_invalid_below;
  const premiumBelow = premium! < spec.premium_invalid_below;
  if (anchorAbove && premiumAbove) return { status: "triggered", checks, gaps };
  if (anchorBelow && premiumBelow) return { status: "invalidated", checks, gaps };
  return { status: "not_triggered", checks, gaps };
}

export interface PeriodicReportFacts {
  revenue: number | null;
  net_profit: number | null;
  operating_cashflow: number | null;
  prev_revenue: number | null;
  prev_net_profit: number | null;
  prev_operating_cashflow: number | null;
}

/** 成长：锚定报告之后同口径报告 + 去年同期；缺必要值即 pending。 */
export function evaluatePeriodicReport(facts: PeriodicReportFacts): {
  status: ResearchVerifyStatus;
  checks: ResearchVerifyCheck[];
  gaps: string[];
} {
  const gaps: string[] = [];
  const values = [facts.revenue, facts.net_profit, facts.operating_cashflow, facts.prev_revenue, facts.prev_net_profit, facts.prev_operating_cashflow];
  if (values.some((value) => value === null)) {
    if (facts.revenue === null) gaps.push("新报告缺营收");
    if (facts.net_profit === null) gaps.push("新报告缺净利润");
    if (facts.operating_cashflow === null) gaps.push("新报告缺经营现金流");
    if (facts.prev_revenue === null) gaps.push("去年同期缺营收");
    if (facts.prev_net_profit === null) gaps.push("去年同期缺净利润");
    if (facts.prev_operating_cashflow === null) gaps.push("去年同期缺经营现金流");
    return { status: "pending", checks: [], gaps };
  }
  const revenueYoy = (facts.revenue! - facts.prev_revenue!) / Math.abs(facts.prev_revenue!);
  const profitYoy = (facts.net_profit! - facts.prev_net_profit!) / Math.abs(facts.prev_net_profit!);
  const cashImproved = facts.operating_cashflow! > facts.prev_operating_cashflow!;
  const cashPositive = facts.operating_cashflow! > 0;
  const checks: ResearchVerifyCheck[] = [
    { key: "revenue_yoy", label: "累计营收同比", expected: "> 0", actual: `${(revenueYoy * 100).toFixed(2)}%`, pass: revenueYoy > 0 },
    { key: "profit_yoy", label: "累计净利同比", expected: "> 0", actual: `${(profitYoy * 100).toFixed(2)}%`, pass: profitYoy > 0 },
    { key: "cash_improved", label: "经营现金流同比", expected: "改善", actual: cashImproved ? "改善" : "未改善", pass: cashImproved },
    { key: "cash_positive", label: "经营现金流为正", expected: "> 0", actual: String(facts.operating_cashflow), pass: cashPositive },
  ];
  if (revenueYoy > 0 && profitYoy > 0 && cashImproved && cashPositive) {
    return { status: "triggered", checks, gaps };
  }
  if (revenueYoy > 0 && profitYoy < 0 && !cashPositive) {
    return { status: "invalidated", checks, gaps };
  }
  return { status: "not_triggered", checks, gaps };
}

export interface ReportBasisMeta {
  source: string | null;
  period: string | null;
  fiscal_period: string | null;
  disclosure: string | null;
  /** 报表口径，只在 raw_summary.statement_scope 存在时可核（consolidated / parent）。 */
  scope: string | null;
}

const SCOPE_LABEL: Record<string, string> = { consolidated: "合并", parent: "母公司" };

function scopeLabel(value: string): string {
  return SCOPE_LABEL[value] ?? value;
}

/**
 * 同口径检查：来源、报告类型、可得时点、报表口径必须可核。
 * 口径只在两份报告都记录 statement_scope 时比对；缺字段时给具体接入缺口并保持 pending，
 * 既不猜口径，也不拿更晚报告期冒充同口径。
 */
export function reportBasisReasons(anchor: ReportBasisMeta, next: ReportBasisMeta): string[] {
  const reasons: string[] = [];
  if (!next.source || !anchor.source || next.source !== anchor.source) reasons.push("新报告来源与锚定报告不一致");
  if (!next.period || next.period !== anchor.period) reasons.push("新报告类型与锚定报告不一致");
  if (!next.disclosure) reasons.push("新报告缺少披露口径/可得时点");
  if (anchor.scope && next.scope) {
    if (anchor.scope !== next.scope) {
      reasons.push(`新报告口径（${scopeLabel(next.scope)}）与锚定报告（${scopeLabel(anchor.scope)}）不一致`);
    }
  } else {
    const missing = [!anchor.scope ? "锚定报告" : null, !next.scope ? "新报告" : null]
      .filter(Boolean)
      .join("与");
    reasons.push(
      `本库未记录报表口径：${missing}的 raw_summary 无 statement_scope，`
        + "上游扶摇三张财务报表只提供合并口径、不返回口径标识，无法核证同口径",
    );
  }
  return reasons;
}

/** 读取版本并求值；旧版本没有 rule_spec 直接 unverifiable。 */
export async function verifyResearchVersion(
  db: pg.Pool,
  runId: string,
  versionId: string,
): Promise<ResearchVerification> {
  const envelope: ResearchEnvelope = await readResearchVersion(db, runId, versionId);
  const spec = envelope.verification?.rule_spec ?? null;
  const base = {
    basis: envelope.verification?.basis ?? "unclassified",
    pinned_date: envelope.verification?.pinned_date ?? null,
    transmission: envelope.transmission ?? { status: "pending", note: "未声明传导状态" },
    version: { run_id: runId, version_id: versionId },
  };
  if (!spec) {
    return {
      ...base,
      status: "unverifiable",
      checks: [],
      gaps: ["该版本没有结构化判据，历史自然语言条件不可机器求值；请用带 rule_spec 的新版本重放"],
    };
  }

  if (spec.kind === "contract_spread") {
    // 固定日必须等于服务端按日历推算的下一开市日；旧历史冲突不可验证，不静默改写。
    const expected = await db.query<{ date: string | null }>(
      "SELECT min(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date > $1::date",
      [(envelope as unknown as { target_date: string }).target_date],
    );
    const expectedDate = expected.rows[0]?.date ?? null;
    if (expectedDate !== spec.pinned_date) {
      return {
        ...base,
        status: "unverifiable",
        checks: [],
        gaps: [`该版本固定日 ${spec.pinned_date} 与目标日日历推算 ${expectedDate ?? "无"} 不一致，旧历史不可验证`],
      };
    }
    const { rows } = await db.query<{ code: string; close: number }>(
      `SELECT i.code, b.close::float8 AS close
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE i.code = ANY($1::text[])
          AND b.freq = 'futures_day' AND b.bar_date = $2::date`,
      [[spec.anchor_contract, spec.near_contract], spec.pinned_date],
    );
    const byCode = new Map(rows.map((row) => [row.code, row.close]));
    const result = evaluateContractSpread(spec, {
      anchor_close: byCode.get(spec.anchor_contract) ?? null,
      near_close: byCode.get(spec.near_contract) ?? null,
    });
    return { ...base, pinned_date: spec.pinned_date, ...result };
  }

  const anchorPeriod = spec.anchor_report_period;
  const code = (envelope as unknown as { code: string }).code;
  const metaCols = `f.source,
            f.raw_summary->>'period' AS period,
            f.raw_summary->>'fiscal_period' AS fiscal_period,
            f.raw_summary->>'disclosure_date_basis' AS disclosure,
            f.raw_summary->>'statement_scope' AS scope`;
  const anchorMeta = await db.query<ReportBasisMeta>(
    `SELECT ${metaCols}
       FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
      WHERE i.code = $1 AND f.report_period::text = $2
      ORDER BY f.as_of_date DESC LIMIT 1`,
    [code, anchorPeriod],
  );
  const nextRows = await db.query<{
    report_period: string;
    revenue: number | null; net_profit: number | null; operating_cashflow: number | null;
    source: string | null; period: string | null; fiscal_period: string | null; disclosure: string | null;
    scope: string | null;
    as_of_date: string;
  }>(
    `SELECT f.report_period::text, f.revenue::float8, f.net_profit::float8, f.operating_cashflow::float8,
            ${metaCols}, f.as_of_date::text
       FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
      WHERE i.code = $1 AND f.report_period::text > $2
      ORDER BY f.report_period, f.as_of_date LIMIT 1`,
    [code, anchorPeriod],
  );
  const next = nextRows.rows[0] ?? null;
  if (!next) {
    return { ...base, status: "pending", checks: [], gaps: [`锚定报告 ${anchorPeriod} 之后没有新的可核报告`] };
  }
  // 同口径/时点必须先核证；缺口径字段时保持 pending，不拿更晚报告期冒充。
  const basisReasons = reportBasisReasons(
    {
      source: anchorMeta.rows[0]?.source ?? null,
      period: anchorMeta.rows[0]?.period ?? null,
      fiscal_period: anchorMeta.rows[0]?.fiscal_period ?? null,
      disclosure: anchorMeta.rows[0]?.disclosure ?? null,
      scope: anchorMeta.rows[0]?.scope ?? null,
    },
    {
      source: next.source,
      period: next.period,
      fiscal_period: next.fiscal_period,
      disclosure: next.disclosure,
      scope: next.scope,
    },
  );
  if (basisReasons.length > 0) return { ...base, status: "pending", checks: [], gaps: basisReasons };

  const prevPeriod = `${Number(next.report_period.slice(0, 4)) - 1}${next.report_period.slice(4)}`;
  const prev = await db.query<{
    revenue: number | null; net_profit: number | null; operating_cashflow: number | null;
  }>(
    `SELECT f.revenue::float8, f.net_profit::float8, f.operating_cashflow::float8
       FROM fundamental_snapshot f JOIN market_instrument i ON i.id = f.instrument_id
      WHERE i.code = $1 AND f.report_period::text = $2
      ORDER BY f.as_of_date DESC LIMIT 1`,
    [code, prevPeriod],
  );
  const prevRow = prev.rows[0] ?? null;
  const result = evaluatePeriodicReport({
    revenue: next.revenue,
    net_profit: next.net_profit,
    operating_cashflow: next.operating_cashflow,
    prev_revenue: prevRow?.revenue ?? null,
    prev_net_profit: prevRow?.net_profit ?? null,
    prev_operating_cashflow: prevRow?.operating_cashflow ?? null,
  });
  return { ...base, ...result };
}
