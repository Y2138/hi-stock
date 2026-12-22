import { apiClient, type ApiResult } from './client';
import { manualPhase, quoteSession } from './manual-research';
import { intradayAge, shanghaiClock } from '../utils/analysis-format';

const job = 'workbench_entry_check';
const base = `/api/jobs/${job}`;
export const decisions = { consider: '可考虑入场', wait: '等待', avoid: '暂不入场', blocked: '判断受阻', observe: '仅观察' };
export interface EntryRow {
  kind: 'entry_check'; code: string; name?: string; phase?: 'intraday' | 'postclose'; day?: string; quote_at?: string;
  price?: number; pct?: number; focused?: boolean; source_count?: number; decision?: keyof typeof decisions;
  score?: number; reason?: string; risk?: string; stop?: number; target?: number; target_basis?: string;
  reference_pressure?: number; reference_basis?: string; rr_note?: string;
  rr?: number; summary?: string; gaps?: string[]; sources?: { label: string; reason: string; source_ref: string }[];
}
const reviewLabels = { retire:'建议失效', renew:'更新计划', verify:'资料待核', keep:'继续关注' };
interface ReviewRow {
  kind:'entry_review'; entry_id:string; code:string; name?:string; label:string; day:string; quote_at?:string;
  price?:number; source_ref:string; plan_day?:string; decision?:keyof typeof reviewLabels;
  reason?:string; next_check?:string; gaps?:string[];
}
export interface EntryPlan {
  focus?: string;
  kind:'entry_plan'; entry_id:string; code:string; name:string; label:string; run_id:string; day:string; for_date:string;
  condition:string; invalidation:string; reason:string; gaps:string[]; decision:'ready' | 'verify';
  price:number; quote_at:string; source_ref:string; expired:boolean;
}
export interface EntryPlans { day:string; next_day:string; pending:number; expired:number; plans:EntryPlan[] }
export interface EntryRun { id: string; status: string; created_at: string; started_at?: string }
export interface EntryDetail extends EntryRun { job: { code: string }; artifacts: (EntryRow | ReviewRow | EntryPlan)[]; data_gaps?: string[] }

export function canRenew(plans:EntryPlans | undefined, now:Date) {
  return !!plans && plans.pending > 0 && manualPhase(now) === 'postclose' && plans.day === shanghaiClock(now).date;
}

// 原号产物冻结于生成日；跨日回看和页面停留到收盘时也要标记过期。
export function planExpired(plan:Pick<EntryPlan,'expired' | 'for_date'>, now:Date) {
  const {date, minutes} = shanghaiClock(now);
  return plan.expired || (!!plan.for_date && (plan.for_date < date || (plan.for_date === date && minutes >= 900)));
}

export function reviewGroups(artifacts: EntryDetail['artifacts']) {
  const rows = artifacts.filter(r => r.kind === 'entry_review');
  if (!rows.length) return [];
  const groups = Object.entries(reviewLabels).map(([decision, label]) => ({ decision, label, rows:rows.filter(r => r.decision === decision) }));
  const pending = rows.filter(r => !r.decision);
  if (pending.length) groups.push({ decision:'pending', label:'未完成', rows:pending });
  return groups;
}

export function entryLevels(row: EntryRow) {
  const { price, stop, reference_pressure, target, rr } = row;
  // 已确认的波段目标也会带同价的参考压力；仅凭参考压力不能推导目标。
  const reference = target !== reference_pressure ? reference_pressure : undefined;
  const perShareRisk = price && stop && stop > 0 && price > stop ? price - stop : undefined;
  const ratio = perShareRisk && price && target && target > price ? rr : undefined;
  return { reference, perShareRisk, ratio };
}

export const entryCheck = {
  plans: () => apiClient.get<EntryPlans>('/api/workbench/entry/plans'),
  list: () => apiClient.get<EntryRun[]>(`${base}/runs?limit=100`),
  async read(id: string): Promise<ApiResult<EntryDetail>> {
    if (!/^[1-9]\d{0,18}$/.test(id)) return { ok:false, code:'INVALID_ID', message:'运行号无效' };
    const res = await apiClient.get<EntryDetail>(`/api/job-runs/${id}`);
    if (!res.ok) return res;
    if (res.data?.job?.code !== job || res.data.id !== id) return { ok:false, code:'WRONG_RUN', message:'运行号与买点检查不匹配' };
    const artifacts = (res.data.artifacts ?? []).filter(row => row.kind === 'entry_check' || row.kind === 'entry_review' || row.kind === 'entry_plan');
    return { ok:true, data:{ ...res.data, artifacts } };
  },
  start: (code?: string) => apiClient.post<{run_id: string | number}>(`${base}/trigger`, code === undefined ? {} : { code }),
  review: () => apiClient.post<{run_id: string | number}>(`${base}/trigger`, { review:true }),
  renew: () => apiClient.post<{run_id: string | number}>(`${base}/trigger`, { renew:true }),
};

export function entryTiming(row: EntryRow, now: Date, latest: boolean) {
  if (row.phase === 'postclose') return '盘后 · 仅供次日观察';
  if (!latest || row.phase !== 'intraday') return '历史回看';
  const session = quoteSession(now);
  if (!session || session.endsWith('-lunch') || !row.day || !session.startsWith(row.day + '-') ||
      !row.quote_at || !(Date.parse(row.quote_at) <= now.getTime()) || quoteSession(new Date(row.quote_at)) !== session) return '非当前时段';
  const age = intradayAge(row.quote_at, now);
  return age.warn ? age.text : '';
}
