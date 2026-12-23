import { entryTiming, type EntryRow } from '../../api/entry-check';
import { quoteTime } from '../../api/manual-research';
import { shanghaiClock } from '../../utils/analysis-format';

interface Plan {
  for_date?: string; condition?: string; invalidation?: string; price_zone?: string | null;
  stop_price?: number; setup?: 'pullback'|'breakout'; window?: string;
}
export interface EvidenceDetail {
  reason: string | null; key_metrics: { name: string; value: string | number; unit: string; observed_at: string }[];
  entry: (Plan & { status: string }) | null;
  evidence_refs: string[]; missing: string[];
}
export interface Source {
  preparation?: Plan & { kind:'entry_review'|'entry_plan'|'sector_plan'; run_id:string; day?:string; decision?:string; next_check?:string; reason?:string; quote_at?:string; price?:number };
  check?: EntryRow & { eligible:boolean; run_id:string; plan_run_id?:string|null };
  review_owner?: string;
  board_name: string | null; board_code: string | null; evidence_detail: EvidenceDetail | null; evidence: string | string[]; invalidation: string | null;
  id: string; agent_id: string; agent_version_id: string; agent_version_no: number | null; source_run_id: string;
  source_ref: string; entry_date: string; status: string; invalidated_reason: string | null; updated_at: string;
}
export interface PoolItem {
  instrument_name: string | null;
  instrument_code: string; status: string; review_owner: string;
  sources: Source[]; updated_at: string;
}
export interface PoolRow { item: PoolItem; first: Source; groups: string[]; state: ReturnType<typeof preparation> }

/** 只比较明确的价格区间，不从“放量突破”等条件文字提取数字或方向。 */
export function preparation(s: Source, now:Date) {
  const p=s.preparation, check=s.check;
  const plan=p ?? s.evidence_detail?.entry;
  const date=plan?.for_date || '';
  const result=(label:string, priority=8, quote='')=>({label,priority,quote,date});
  if(s.status!=='active') return result('',9);
  if(p?.kind==='entry_review') {
    if(p.decision==='retire' && p.reason?.trim() && p.day) return result('逻辑失效待核',2);
    return result(p.decision==='renew'?'待更新计划':p.decision==='keep'?'继续关注':'资料待核',7);
  }
  if(!date || !plan?.condition?.trim() || !plan.invalidation?.trim() || (p?.kind==='entry_plan' && p.decision!=='ready')) return result('计划待核');
  const clock=shanghaiClock(now);
  if(date<clock.date || (date===clock.date && clock.minutes>=900)) return result('历史计划 · 待复核');
  const zone=plan.price_zone?.trim().match(/^(\d+(?:\.\d+)?)\s*-\s*(\d+(?:\.\d+)?)$/);
  const low=Number(zone?.[1]), high=Number(zone?.[2]);
  if(!(low>0 && high>=low && Number.isFinite(high))) return result('区间待核',6);
  if(date>clock.date || clock.minutes<570) return result('待开盘核价',4);
  if(plan.window==='早盘' && clock.minutes>=690) return result('早盘已过',7);
  if(plan.window==='午后' && clock.minutes<780) return result('待午后核价',4);
  if(!check?.eligible || (check.plan_run_id ?? undefined)!==p?.run_id || check.decision==='blocked' || !check.price || check.price<=0 || entryTiming(check,now,true)) return result('待核价',4);
  const price=check.price, quote=`${price.toFixed(2)} · ${quoteTime(check.quote_at).slice(11)}`;
  if(plan.stop_price && plan.stop_price<low && price<=plan.stop_price) return result('逻辑失效待核',2,quote);
  if(price>=low && price<=high) return result('进入买点区',0,quote);
  if(price>high && plan.setup==='breakout') return result('已错过买点',5,quote);
  if(price>=low*0.99 && price<=high*1.01) return result('接近买点',1,quote);
  if(price>high && plan.setup==='pullback') return result('等待回踩',3,quote);
  if(price<low && plan.setup==='breakout') return result('等待突破',3,quote);
  return result(price>high?'高于区间 · 待核':'低于区间 · 待核',6,quote);
}

/** 介入计划的适用日：冻结提交在 evidence_detail.entry 里。 */
export function day(s: Source): string { return s.evidence_detail?.entry?.for_date || ''; }
/** 来源排序：介入日晚的在前，同日按 id 数字序倒排。 */
export function sourceSort(a: Source, b: Source): number {
  return b.entry_date.localeCompare(a.entry_date) || b.id.localeCompare(a.id, 'en', { numeric: true });
}
/** 同股以最需看的有效来源展示，流派筛选后重选；同级沿用原排序。 */
export function buildRows(items: PoolItem[], status: string, group: string, query: string, now=new Date()): PoolRow[] {
  const term = query.trim().toLowerCase();
  return items.flatMap((item) => {
    if (term && ![item.instrument_code, item.instrument_name || ''].some((t) => t.toLowerCase().includes(term))) return [];
    // 流派为空串表示全部流派（默认视图）：首屏一眼看全当前状态下的在选标的，再按需收窄到某一流派
    const sources = item.sources.filter((s) => (!status || s.status === status) && (term || !group || s.agent_id === group)).sort(sourceSort);
    const best = sources.map(first=>({first,state:preparation(first,now)})).sort((a,b)=>a.state.priority-b.state.priority)[0];
    return best ? [{ item, ...best, groups: [...new Set(sources.map((s) => s.agent_id))] }] : [];
  }).sort((a, b) => a.state.priority-b.state.priority || b.state.date.localeCompare(a.state.date) || a.item.instrument_code.localeCompare(b.item.instrument_code));
}
/** 手动移除标的的固定原因与文案：后端按 manual:removed 落失效原因，历史保留，之后可重新入池。 */
export const REMOVE_REASON = '用户手动移除';
export function removeNotice(name: string, count: number): string {
  return `已移出${name}：${count} 个来源标为失效，历史可查`;
}
export function removeDescription(count: number): string {
  return `将把该标的的 ${count} 个未失效来源全部标为失效（原因：${REMOVE_REASON}），历史保留可查；之后板块分析再次选中时会重新入池。`;
}
