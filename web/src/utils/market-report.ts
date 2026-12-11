import { parseGapItem } from './analysis-format';

// 大盘页的归一化读模型：v1 冻结快照详情与 2.0 工具证据 conclusion 都转成同一份 Report，
// 页面只用这一份渲染。这里不做任何行情回填：没有记录的数字就保持 null/缺项。

export interface ScenarioView {
  key: string;
  label?: string;
  probability: number;
  path_hint: string;
  invalidation: string;
  b_point?: { state: string; trigger?: string; missing?: string };
}

export interface IndexConclusionView {
  index_code: string;
  trend_summary: string;
  scenarios: ScenarioView[];
}

export interface CommentaryView {
  summary: string;
  findings: Array<{ title: string; detail: string; evidence_refs: string[]; counter?: string | null }>;
  invalidation: string;
  gaps: string[];
}

export interface MarketReport {
  run_id: string;
  kind: 'postclose' | 'preopen' | 'recap' | 'intraday';
  target_date: string;
  for_date: string | null;
  indices?: IndexConclusionView[];
  scenarios: ScenarioView[];
  formal: boolean;
  artifact_class: string;
  non_formal_reason: string | null;
  agent: { version_no: number; model_snapshot?: { model_key?: string } };
  recap_refs: unknown[];
  gaps: string[];
  evidence: string[];
  deviations: string[];
  memory_candidates: { title: string; status: string }[];
  facts: Array<{
    code: string; name: string; open: number | null; high: number | null; low: number | null;
    close: number | null; return_pct: number | null; prev_close?: number | null;
  }>;
  decision: string | null;
  adjust_diff: string | null;
  messages: unknown[];
  unverified_messages: number;
  commentary?: CommentaryView | null;
  /** 2.0 工具证据运行：行情截至；v1 由 snapshot.as_of 代替。 */
  as_of?: string | null;
}

export interface MarketRunDetail {
  /** 旧任务已发布的正文。 */
  report?: MarketReport | null;
  /** 2.0 失败时的稳定错误码；v1 没有。 */
  error_code?: string | null;
  /** 2.0 行情锚点；与 run.analysis_at（受理/分析时点）分开。 */
  market_as_of?: string | null;
  run: {
    run_id: string; status: string; target_date: string; session_phase: string | null;
    analysis_at: string; formal: boolean; gaps?: unknown[]; log?: string;
  };
  /** v1：预冻结快照摘要与事实。 */
  snapshot?: { as_of: string; captured_at: string; session_phase: string; complete: boolean; digest: string; gaps: string[] } | null;
  facts?: Array<Record<string, unknown>>;
  result?: null | {
    kind: 'intraday' | 'postclose';
    commentary_json: CommentaryView | null;
    indices_json: IndexConclusionView[];
    recap_json: { formal?: boolean; non_formal_reason?: string | null; for_date?: string | null } | null;
    gaps_json: string[];
  };
  /** 2.0 工具证据：页面白名单字段，无快照/原始载荷。 */
  conclusion?: {
    commentary: CommentaryView | null;
    indices: IndexConclusionView[];
    as_of: string | null;
    for_date: string | null;
    index_values: Array<{ code: string; name: string; close: number | null; prev_close: number | null; return_pct: number | null }>;
    gaps: string[];
  } | null;
}

function evidenceKind(sessionPhase: string | null): MarketReport['kind'] {
  if (sessionPhase === 'intraday') return 'intraday';
  if (sessionPhase === 'preopen') return 'preopen';
  if (sessionPhase === 'recap') return 'recap';
  return 'postclose';
}

/** v1 详情 → 页面报告；保留原结论、时点与事实数字，不拿当前行情补。 */
function reportFromSnapshot(detail: MarketRunDetail): MarketReport | null {
  if (!detail.result) return null;
  const result = detail.result;
  const indices = Array.isArray(result.indices_json) ? result.indices_json : [];
  const facts = (detail.facts ?? []).map((fact) => {
    const row = fact as { code?: unknown; name?: unknown; open?: number | null; high?: number | null;
      low?: number | null; close?: number | null; return_pct?: number | null; prev_close?: number | null };
    return {
      code: String(row.code ?? ''), name: String(row.name ?? row.code ?? ''),
      open: row.open ?? null, high: row.high ?? null, low: row.low ?? null,
      close: row.close ?? null, return_pct: row.return_pct ?? null, prev_close: row.prev_close ?? null,
    };
  });
  return {
    run_id: detail.run.run_id,
    kind: result.kind,
    target_date: detail.run.target_date,
    for_date: result.recap_json?.for_date ?? null,
    indices,
    scenarios: indices[0]?.scenarios ?? [],
    formal: result.recap_json?.formal === true,
    artifact_class: result.recap_json?.formal === true ? 'formal' : 'nonformal',
    non_formal_reason: result.recap_json?.non_formal_reason ?? null,
    agent: { version_no: 0 }, recap_refs: [], gaps: result.gaps_json ?? [],
    evidence: [], deviations: [], memory_candidates: [], facts,
    decision: null, adjust_diff: null, messages: [], unverified_messages: 0,
    commentary: result.commentary_json ?? null,
    as_of: detail.snapshot?.as_of ?? null,
  };
}

/** 2.0 conclusion → 页面报告；gaps/as_of/for_date/index_values 全部按后端投影。 */
function reportFromConclusion(detail: MarketRunDetail): MarketReport | null {
  const conclusion = detail.conclusion;
  if (!conclusion) return null;
  const indices = Array.isArray(conclusion.indices) ? conclusion.indices : [];
  // 只有状态没有正文/指数数值的 conclusion 不算报告（在途或失败）；失败块只显示该号状态。
  const hasReport = Boolean(conclusion.commentary)
    || indices.length > 0 || (conclusion.index_values?.length ?? 0) > 0;
  if (!hasReport) return null;
  const facts = (conclusion.index_values ?? []).map((row) => ({
    code: row.code, name: row.name, open: null, high: null, low: null,
    close: row.close, prev_close: row.prev_close, return_pct: row.return_pct,
  }));
  return {
    run_id: detail.run.run_id,
    kind: evidenceKind(detail.run.session_phase),
    target_date: detail.run.target_date,
    for_date: conclusion.for_date ?? null,
    indices,
    scenarios: indices[0]?.scenarios ?? [],
    formal: false,
    artifact_class: 'nonformal',
    non_formal_reason: null,
    agent: { version_no: 0 }, recap_refs: [], gaps: conclusion.gaps ?? [],
    evidence: [], deviations: [], memory_candidates: [], facts,
    decision: null, adjust_diff: null, messages: [], unverified_messages: 0,
    commentary: conclusion.commentary ?? null,
    as_of: conclusion.as_of ?? null,
  };
}

/** 同页统一入口：v1 或 2.0 都转成同一份 Report；失败/无报告返回 null。 */
export function reportOfDetail(detail: MarketRunDetail | null | undefined): MarketReport | null {
  if (!detail) return null;
  if (detail.report) return detail.report;
  if (detail.conclusion) return reportFromConclusion(detail);
  return reportFromSnapshot(detail);
}

/** 行情截至：2.0 用 conclusion.as_of，v1 用快照 as_of；没有就是 null。 */
export function marketAsOf(detail: MarketRunDetail | null | undefined): string | null {
  return detail?.conclusion?.as_of ?? detail?.market_as_of ?? detail?.snapshot?.as_of ?? null;
}

/** 该运行自己的指数数值；没有记录就返回 undefined，绝不回落到今天行情。 */
export function factOfDetail(
  detail: MarketRunDetail | null | undefined, code: string,
): { close?: number | null; prev_close?: number | null; return_pct?: number | null } | undefined {
  const fromSnapshot = (detail?.facts ?? []).find((fact) => String((fact as { code?: unknown }).code) === code);
  if (fromSnapshot) {
    const row = fromSnapshot as { close?: number | null; prev_close?: number | null; return_pct?: number | null };
    return { close: row.close, prev_close: row.prev_close, return_pct: row.return_pct };
  }
  return detail?.conclusion?.index_values?.find((row) => row.code === code);
}

/** 失败/取消/失约是终态失败；prechecking/running 等属于在途，没有报告时单独显示。 */
export function isTerminalFailure(status: string): boolean {
  return ['failed', 'cancelled', 'missed'].includes(status);
}

export function isInProgress(status: string): boolean {
  return ['prechecking', 'acquiring', 'running', 'committing'].includes(status);
}

/** partial 有报告，必须展示内容并标部分成功，不能当失败隐藏，也不能当完整完成。 */
export function viewingFailed(status: string, hasReport: boolean): boolean {
  if (isTerminalFailure(status)) return true;
  // partial 没有可展示报告时也只能显示该号状态，不能当成完成或空白。
  return !hasReport && (isInProgress(status) || status === 'partial');
}

/** 关键缺项：报告 gaps + 盘面 gaps，按可读摘要去重；页面默认可见。 */
export function materialGapsOf(report: MarketReport | null | undefined): string[] {
  const raw = [
    ...(report?.gaps ?? []),
    ...(report?.commentary?.gaps ?? []),
  ];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const gap of raw) {
    const text = parseGapItem(String(gap)).summary;
    if (!text || seen.has(text)) continue;
    seen.add(text);
    out.push(text);
  }
  return out;
}

/** 大盘页禁止任何快照分段请求：showSnapshot=false 时返回 null，调用方不得发请求。 */
export function snapshotPartRequest(
  showSnapshot: boolean, snapshotId: number | null | undefined, partKey: string,
): string | null {
  if (!showSnapshot || !snapshotId) return null;
  return `/api/workbench/analysis/snapshots/${snapshotId}?part=${encodeURIComponent(partKey)}`;
}
