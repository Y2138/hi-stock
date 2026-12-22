import { apiClient } from './client';
import { shanghaiClock } from '../utils/analysis-format';

export type ManualKind = 'watch' | 'pool' | 'topic' | 'digest' | 'events';
export interface ManualScope { kind: ManualKind; subject: string }
export interface ManualPrice { code: string; price?: number | null; as_of?: string }
export interface ManualResult extends Partial<ManualPrice> {
  id: string; label: string; text: string; status: string; gaps?: string[];
}
export interface ManualReport extends ManualScope {
  run_id: string; day: string; phase: string; as_of?: string; status: string;
  results?: ManualResult[]; gaps?: string[];
}

const base = '/api/workbench/manual-research';
const detail = (id: string) => `${base}/${encodeURIComponent(id)}`;
export const manualResearch = {
  list: ({ kind, subject }: ManualScope) => apiClient.get<ManualReport[]>(`${base}?${new URLSearchParams({kind, subject})}`),
  read: (id: string) => apiClient.get<ManualReport>(detail(id)),
  retry: (id: string) => apiClient.post<{run_id: string; phase?: string}>(`${detail(id)}/retry`, {}),
  prices: (id: string) => apiClient.get<{items: ManualPrice[]}>(`${detail(id)}/prices`),
  start: ({ kind, subject }: ManualScope, force: boolean, question: string, agents: string[]) =>
    apiClient.post<{run_id: string; phase: string}>(base, {
      kind, subject,
      ...(force ? {force_refresh: true} : {}),
      ...(kind === 'watch' && subject !== 'all' ? {agent_ids: agents, question: question.trim()} : {}),
    }),
};

export function manualPhase(now: Date) {
  const { minutes, isWeekday } = shanghaiClock(now);
  if (!isWeekday || minutes < 570) return '';
  return minutes < 900 ? 'intraday' : 'postclose';
}

export function quoteSession(now: Date) {
  const { date, minutes } = shanghaiClock(now);
  if (manualPhase(now) !== 'intraday') return '';
  return `${date}-${minutes < 690 ? 'am' : minutes < 780 ? 'lunch' : 'pm'}`;
}

export const phaseLabel = (phase: string) => phase === 'intraday' ? '盘中' : phase === 'postclose' ? '盘后' : '仅回看';
export const isActive = (status: string) => ['queued','planned','acquiring','prechecking','running','pending','waiting','committing'].includes(status);
export function statusLabel(status: string) {
  const names: Record<string,string> = {queued:'已受理',planned:'排队中',acquiring:'获取资料中',prechecking:'检查资料中',running:'研究中',pending:'待执行',waiting:'等待数据',committing:'生成结论中',success:'已完成',complete:'已完成',partial:'部分完成',failed:'失败',cancelled:'已取消',skipped:'已跳过'};
  return names[status] ?? status;
}

const fmt = new Intl.DateTimeFormat('sv-SE', {timeZone:'Asia/Shanghai', year:'numeric', month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', hourCycle:'h23'});
export function quoteTime(iso?: string) {
  if (!iso || iso.startsWith('0001-') || !Number.isFinite(Date.parse(iso))) return '未记录';
  return fmt.format(new Date(iso));
}
