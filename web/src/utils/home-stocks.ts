import { sourceSort, type PoolItem } from '../components/pool/pool-table';
import { quoteTime } from '../api/manual-research';
import type { SectorReview } from '../components/SectorShortlist.vue';

export interface StockQuote { code:string; price:number; change_pct:number|null; as_of:string }
interface Entry {
  target_date?:string; for_date?:string; condition?:string; status?:string; invalidation?:string;
  stop_price?:number; target_price?:number; target_evidence?:string; risk_reward?:number;
}
interface Candidate {
  instrument_code:string; name?:string; board_code?:string; entry?:Entry|null; reason?:string;
  invalidation?:string; counter_evidence?:string[]; recommendation_score?:number;
  shortlist_rank?:number|null; shortlist_item?:SectorReview['items'][number]|null;
  indicators?:{name:string;value:unknown}[];
}
export interface HomeSector {
  review?: SectorReview|null;
  run:{run_id:string;target_date:string;formal:boolean;status:string}; for_date?:string;
  branches:{branch_id:string;agent_name?:string;completed:boolean;shortlist?:{items:SectorReview['items'];shortfall?:string}|null;boards?:{board_code:string;name:string}[];candidates?:Candidate[]}[];
}
export interface StockView {
  source:string; date:string; applies?:string; entry?:Entry|null; reason?:string; risk?:string|null;
  score?:number; counter?:string[]; link?:string;
}
export interface HomeStock {
  selection?: SectorReview['items'][number];
  code:string; name:string; board?:string; views:StockView[]; review?:boolean;
  watchId?:string; daily?:boolean; note?:string|null; change60?:number|null;
}

export function rankedReview(review:SectorReview) {
  if (review.status!=='complete') return [];
  const codes=new Set<string>(), ranks=new Set<number>();
  return (review.items??[]).filter(({code,rank,plan})=>{
    if (!code || !Number.isInteger(rank) || rank<1 || rank>(plan?5:3) || codes.has(code) || ranks.has(rank)) return false;
    codes.add(code); ranks.add(rank);
    return true;
  }).sort((a,b)=>a.rank-b.rank);
}

export function sectorStocks(report:HomeSector, day:string, id:string):HomeStock[] {
  const {run}=report;
  if (run.run_id!==id || !run.target_date || run.target_date>day || !['success','partial'].includes(run.status)) return [];
  const grouped = new Map<string,HomeStock>();
  const hasBranchShortlist = !report.review && (report.branches ?? []).some(b => b.completed && Boolean(b.shortlist));
  for (const branch of report.branches ?? []) {
    if (!branch.completed) continue;
    for (const c of branch.candidates ?? []) {
      if (hasBranchShortlist && !(c.shortlist_rank && c.shortlist_rank > 0)) continue;
      const applies = c.entry?.target_date || c.entry?.for_date || report.for_date;
      if (applies!==day && !(run.target_date===day && applies && applies>day)) continue;
      const code=c.instrument_code;
      const row:HomeStock=grouped.get(code) ?? {code,name:c.name || code,board:branch.boards?.find(b=>b.board_code===c.board_code)?.name,views:[]};
      const sl=c.shortlist_item;
      const score=Number(sl?.plan?.entry_score ?? c.recommendation_score ?? c.indicators?.find(i=>['推荐度','进场推荐度'].includes(i.name))?.value);
      row.views.push({source:(branch.agent_name || branch.branch_id)+(c.shortlist_rank && c.shortlist_rank>0 ? ` 精选#${c.shortlist_rank}` : ''), date:run.target_date, applies,
        entry:c.entry,reason:sl?.reason || c.reason,risk:sl?.risk || c.entry?.invalidation || c.invalidation,counter:c.counter_evidence,
        score:Number.isFinite(score) && score>=1 && score<=100 ? score : undefined,
        link:`/sectors?date=${run.target_date}&run=${id}&branch=${encodeURIComponent(branch.branch_id)}`});
      if (hasBranchShortlist && sl && (!row.selection || sl.rank < row.selection.rank)) {
        row.selection = sl;
      }
      grouped.set(code,row);
    }
  }
  if (!report.review) return [...grouped.values()];
  return rankedReview(report.review).flatMap(selection=>{
    const stock=grouped.get(selection.code);
    return stock ? [{...stock,selection}] : [];
  });
}

export function poolStocks(items:PoolItem[], day:string):HomeStock[] {
  return items.flatMap(item=>{
    const sources=item.sources.filter(s=>['active','review_required'].includes(s.status) && s.entry_date<=day).sort(sourceSort);
    if (!sources.length) return [];
    const views=sources.map(s=>({source:`Agent #${s.agent_id} · 来源 #${s.source_run_id}`,date:s.entry_date,
      entry:s.evidence_detail?.entry,applies:s.evidence_detail?.entry?.for_date,
      risk:s.evidence_detail?.entry?.invalidation || s.invalidation,
      reason:s.evidence_detail?.reason || (Array.isArray(s.evidence)?s.evidence.join(' · '):s.evidence),
      link:s.source_ref?.startsWith('sector:') ? `/sectors?date=${s.entry_date}&run=${s.source_run_id}` : '/pool'}));
    return [{code:item.instrument_code,name:item.instrument_name || item.instrument_code,board:sources[0]?.board_name || '',views,
      review:sources.some(s=>s.status==='review_required')}];
  });
}

export function dayQuotes(items:StockQuote[], day:string, now=Date.now()) {
  return new Map(items.filter(q=>Number.isFinite(q.price) && q.price>0 && Date.parse(q.as_of)<=now &&
    quoteTime(q.as_of).slice(0,10)===day).map(q=>[q.code,q]));
}

export function originalRatio(entry?:Entry|null) {
  const value=entry?.risk_reward;
  return entry?.target_evidence?.trim() && (entry.target_price ?? 0)>(entry.stop_price ?? 0) &&
    (entry.stop_price ?? 0)>0 && typeof value==='number' && Number.isFinite(value) && value>0 ? value.toFixed(2) : '';
}

export function stockRisk(row:HomeStock,day:string,quote?:StockQuote) {
  if (quote && row.code===quote.code && row.views.some(v=>v.applies===day && (v.entry?.stop_price ?? 0)>=quote.price))
    return `${row.name} ${quoteTime(quote.as_of).slice(11)} 报 ${quote.price.toFixed(2)} 元，已到或低于原止损位`;
  return row.review ? `${row.name} 有关注来源待复核` : '';
}
