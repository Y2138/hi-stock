import { apiClient, type ApiResult } from './client';
import { VALUE_RESEARCH } from '../utils/task-status';

export const judgments = {
  blocked: '研究受阻', pending: '待验证', opportunity: '发现机会', no_opportunity: '暂无机会',
};
type Judgment = keyof typeof judgments;
export interface ValuePlan {
  independent: boolean; enabled: boolean; effective_day?: string;
  members: { id: string; preset: string; enabled: boolean; weekdays: string }[];
  day: string; time: '11:40'; state: 'due' | 'upcoming' | 'closed' | 'idle' | 'unknown' | 'done';
  presets: string[]; next_day: string; next_presets: string[]; note: string; can_run: boolean;
}
interface Conclusion {
  role?: 'watch' | 'compare' | 'exclude'; watch_reason?: string; review_on?: string;
  profit_comparison?: string;
  code: string; name: string; status: Judgment; reason: string; quote_at?: string;
  hypothesis?: string; counterexample?: string; next_check?: string; gap?: string; evidence_refs?: string[];
}
export interface ValueBranch {
  kind: 'value_branch'; preset: string; status: 'running' | 'completed' | 'failed';
  issue?: string; cutoff_at?: string; finished_at?: string; quote_at?: string; quote_count?: number; summary?: string;
  coverage?: { catalog_count: number; displayed_count: number };
  counts?: Record<Judgment, number>; checked_count?: number; verified_count?: number;
  conclusions?: Conclusion[];
}
export interface ValueRun {
  trigger_kind?: string; formal?: boolean;
  id: string; status: string; created_at: string; started_at?: string; finished_at?: string;
}
export function valueRunMode(run: Pick<ValueRun, 'trigger_kind' | 'formal'>) {
  if (run.trigger_kind === 'manual') return '手动试跑';
  if (run.trigger_kind === 'cron') return run.formal === true ? '正式研究' : '定时研究';
  return '单次研究';
}
export interface ValueDetail extends ValueRun {
  trigger_kind: string; side_effect_policy: string;
  job: { code: string }; artifacts: ValueBranch[]; data_gaps?: string[];
}

interface Revision {
  run_id: string; day: string; status: 'opportunity' | 'pending'; finished_at: string;
  reason: string; hypothesis: string; counterexample: string; next_check: string; watch_reason: string;
}
export interface ValueSource extends Revision {
  source_ref: string; code: string; name: string; preset: string; quote_at: string; profit_comparison: string;
  formal: boolean; active: boolean; eligible: boolean; pooled: boolean; remaining: number; unavailable_reason: string;
  review_required: boolean; review_reasons: string[]; review_on: string; review_gap?: string;
  gap?: string; history: (Omit<Revision, 'status'> & { role: string; status: Judgment })[];
}
export function canAdopt(s: ValueSource) {
  // 已计入今日名额的同股可补挂来源，是否占新额度由服务端判定。
  return s.formal && s.active && s.eligible && !s.pooled && !s.review_required;
}

const base = `/api/jobs/${VALUE_RESEARCH}`;
export const valueResearch = {
  plan: () => apiClient.get<ValuePlan>('/api/workbench/value/plan'),
  sources: () => apiClient.get<{ sources: ValueSource[] }>('/api/workbench/value/sources'),
  adopt: ({ source_ref, run_id }: ValueSource) => apiClient.post('/api/workbench/value/adopt', { source_ref, run_id, confirm: true }),
  list: () => apiClient.get<ValueRun[]>(`${base}/runs?limit=100`),
  start: (planned = false) => apiClient.post<{ run_id: number | string }>(`${base}/trigger`, planned ? { planned: true } : {}),
  async read(id: string): Promise<ApiResult<ValueDetail>> {
    if (!/^[1-9]\d{0,18}$/.test(id)) return { ok: false, code: 'INVALID_ID', message: '运行号无效' };
    const result = await apiClient.get<ValueDetail>(`/api/job-runs/${id}`);
    if (!result.ok) return result;
    if (result.data?.job?.code !== VALUE_RESEARCH || result.data.id !== id) {
      return { ok: false, code: 'WRONG_RUN', message: '运行号与价值研究不匹配' };
    }
    const artifacts = (result.data.artifacts ?? []).filter(a => a.kind === 'value_branch');
    return { ok: true, data: { ...result.data, artifacts } };
  },
};

// A pending comparison is not necessarily a watch idea. Old receipts have no separate role field.
function worthWatching(item: Conclusion) {
  if (item.role !== undefined) {
    return item.role === 'watch' && !!item.watch_reason?.trim() && !!item.next_check?.trim() &&
      (item.status === 'opportunity' || (item.status === 'pending' && !!item.hypothesis?.trim()));
  }
  if (item.status === 'opportunity') return true;
  if (item.status !== 'pending' || !item.hypothesis?.trim() || !item.next_check?.trim()) return false;
  return !/(?:仅作|仅为|只作|只作为|作为)对照(?:项|组|样本|对象)|(?:不是|并非|不属[于]?|非)被?错杀|明确放弃|不值得跟踪/.test(item.reason);
}

type Source = (Conclusion & Pick<ValueBranch, 'preset' | 'finished_at'>) | ValueSource;
function groupRows(items: Source[], preset: string) {
  const rows = new Map<string, { code: string; name: string; sources: Source[] }>();
  for (const item of items) {
    if (preset && item.preset !== preset) continue;
    const { code, name } = item;
    if (!rows.has(code)) rows.set(code, { code, name, sources: [] });
    rows.get(code)!.sources.push(item);
  }
  const priority = (row: { sources: Source[] }) => row.sources.some(s => 'review_required' in s && s.review_required)
    ? 2 : Number(row.sources.some(s => s.status === 'opportunity'));
  return [...rows.values()].sort((a,b) => priority(b) - priority(a));
}

export function valueRows(branches: ValueBranch[], preset: string) {
  return groupRows(branches.filter(b => b.status === 'completed').flatMap(b =>
    (b.conclusions ?? []).filter(worthWatching).map(item => ({ ...item, preset: b.preset, finished_at: b.finished_at }))), preset);
}

export function trackingRows(sources: ValueSource[], formal: boolean, preset: string) {
  return groupRows(sources.filter(s => s.active && s.formal === formal)
    .sort((a,b) => Number(!!b.review_required) - Number(!!a.review_required)), preset);
}
