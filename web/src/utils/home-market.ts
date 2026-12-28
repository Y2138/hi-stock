import type { MarketReport } from './market-report';

export interface BoardMove {code:string; name:string; change_pct:number|null; up:number|null; total:number|null; limit_up:number|null}
export interface Pulse {
  board_basis?:string; limit_basis?:string; stock_coverage?:{covered:number;total:number};
  turnover_pace?:{time:string;previous_day:string;current:number;previous:number;estimate?:number;samples:number};
  index_amounts:Record<string,number>;previous_amounts:Record<string,number>;
  date:string; open:boolean|null; as_of:string; up:number|null; down:number|null; flat:number|null;
  turnover:number|null; previous_turnover:number|null; limit_up:number|null; limit_down:number|null;
  broken:number|null; streak:number|null; industries:BoardMove[]; concepts:BoardMove[]; gaps:string[];
}
export function homePhase(minutes:number, open:boolean|null|undefined, history:boolean) {
  if (open === false) return '休市';
  if (history) return '历史回看';
  if (minutes < 570) return '盘前计划';
  if (minutes < 690) return '早盘观察';
  if (minutes < 780) return '午间回顾';
  if (minutes < 900) return '午后跟踪';
  return minutes < 1065 ? '收盘对照' : '晚间复盘';
}

// Keep late replays available without using them to grade an earlier prediction.
export function forecasts(day:string, records:MarketReport[], next:boolean) {
  const valid = records.filter(r => r.kind !== 'recap' && r.indices?.length &&
    (r.for_date === day && r.target_date <= day || r.kind==='postclose' && r.target_date===day && r.for_date && r.for_date>day));
  const score = (r:MarketReport) => (r.formal ? 10 : 0) + (r.for_date!==day ? (next ? 5 : 0) : r.kind==='preopen' ? 4 : r.kind==='postclose' ? 3 : 2);
  return valid.sort((a,b)=>score(b)-score(a) || Number(b.run_id)-Number(a.run_id));
}
export function signedPct(n:number|null|undefined){return n==null||!Number.isFinite(n)?'—':`${n>0?'+':''}${n.toFixed(2)}%`}

export function forecastChange(active:MarketReport|undefined,versions:MarketReport[],code:string){
  const f=active?.forecast_freeze;
  if(!active?.formal||active.kind!=='preopen'||!f?.formal||f.kind!==active.kind||f.rule!=='index_close_v1'||f.replay!==false||!f.parent_run_id||String(f.run_id)!==active.run_id||f.for_date!==active.for_date)return null;
  const parent=versions.find(r=>r.run_id===String(f.parent_run_id)&&r.kind==='postclose'&&r.formal&&r.for_date===active.for_date&&r.target_date<active.target_date);
  const before=parent?.indices?.find(i=>i.index_code===code)?.close_forecast?.point_pct;
  const index=active.indices?.find(i=>i.index_code===code),after=index?.close_forecast?.point_pct;
  if(!parent||before==null||after==null||!Number.isFinite(before)||!Number.isFinite(after))return null;
  return {parent:parent.run_id,before,after,reason:index?.adjust_reason?.trim()||'',changed:before!==after};
}
export function boardLeaders(p:Pulse|null,tab:string){
  const rows=(tab==='热门概念'?p?.concepts:p?.industries)??[];
  const dir=tab==='领跌行业'?-1:1;
  return rows.filter(b=>b.change_pct!=null && b.change_pct*dir>0).sort((a,b)=>dir*(b.change_pct!-a.change_pct!)).slice(0,5);
}
