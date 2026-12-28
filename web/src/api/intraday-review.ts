import { apiClient } from './client';
import { quoteTime } from './manual-research';
import type { AnalysisTimePoint } from '../utils/analysis-format';

interface Level {
  kind:string; low:number; high:number; below_at?:string|null; recovered_at?:string|null;
  above_at?:string|null; fell_back_at?:string|null; same_bar_ambiguous:boolean;
}
export interface IntradayIndex {
  code:string; point_pct:number|null; low_pct:number|null; high_pct:number|null;
  anchor_price:number|null; actual_pct:number|null; close:number|null; direction_hit:boolean|null; interval_hit:boolean|null;
  observed_low:number|null; low_pct_from_anchor:number|null; expected_segments:number; observed_segments:number;
  status:string; gaps:string[]; levels:Level[];
}
export interface IntradayReview {
  shadow_run?:number;shadow_status?:string;shadow_enabled:boolean;
  ended_segments:number;next_segment_end:string|null;
  run_id:number; day:string; formal:boolean; observe_after:string; anchor_at:string; as_of:string;
  indices:IntradayIndex[]; gaps:string[];
}
export function segmentProgress(ended:number,observed:number,total:number,next:string|null){
  if(!total)return '发布后不足一个完整时段';
  if(!Number.isInteger(ended)||ended<observed||ended>total)return '时段覆盖暂不可核';
  const parts=[ended?`已核 ${observed} / ${ended} 个已结束时段`:'暂未结束首个完整时段'];
  if(ended>observed)parts.push(`${ended-observed} 段尚无可核行情`);
  if(next)parts.push(`下一段末 ${quoteTime(next).slice(11,16)}`);
  return parts.join(' · ');
}
export const review = (id:string)=>apiClient.get<IntradayReview>(`/api/workbench/analysis/market/runs/${encodeURIComponent(id)}/intraday-review`);
export function priorRun(items:AnalysisTimePoint[], id:string){
  const anchor=items.find(x=>x.run_id===id);
  if(!anchor)return '';
  return items.filter(x=>x.session_phase==='intraday' && ['success','partial'].includes(x.status) && Date.parse(x.analysis_at)<Date.parse(anchor.analysis_at))
    .sort((a,b)=>Date.parse(b.analysis_at)-Date.parse(a.analysis_at))[0]?.run_id||'';
}
export function movement(x:Level){
  const at=(iso:string)=>quoteTime(iso).slice(11,16);
  const changes:string[]=[];
  if(x.below_at)changes.push(`${at(x.below_at)} 段低于下沿${x.recovered_at?'，'+at(x.recovered_at)+' 收回':''}`);
  if(x.above_at)changes.push(`${at(x.above_at)} 段高于上沿${x.fell_back_at?'，'+at(x.fell_back_at)+' 回落':''}`);
  if(x.same_bar_ambiguous)changes.push('同段先后不明');
  return changes.join('；')||'已核段内未见明确穿越';
}
