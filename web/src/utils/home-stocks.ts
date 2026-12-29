import { quoteTime } from '../api/manual-research';
import type { SectorReview } from '../components/SectorShortlist.vue';

export interface StockQuote { code:string; price:number; change_pct:number|null; as_of:string }
export interface PlanZone {
  quality?:number; entry_score?:number; comparison?:string; window?:string;
  low?:number; high?:number; stop?:number; setup?:string;
}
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
  source:string; branchShort?:string; rank?:number; date:string; applies?:string;
  entry?:Entry|null; plan?:PlanZone|null; reason?:string; risk?:string|null; condition?:string;
  score?:number; counter?:string[]; link?:string;
}
export interface HomeStock {
  selection?: SectorReview['items'][number];
  code:string; name:string; board?:string; views:StockView[];
  watchId?:string; daily?:boolean; note?:string|null; change60?:number|null;
}
export interface PriceZoneStatus {
  code: 'stop_hit' | 'in_zone' | 'above_zone' | 'below_zone';
  label: string;
  tone: 'danger' | 'ok' | 'warn' | 'muted';
  detail: string;
}

export function shortBranchName(name?:string): string {
  const raw = (name ?? '').trim();
  if (!raw) return '';
  if (raw.includes('趋势')) return '趋势';
  if (raw.includes('筹码')) return '筹码';
  if (raw.includes('接力') || raw.includes('热点')) return '接力';
  return raw.replace(/派$/, '');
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
    const branchCandidates = [...(branch.candidates ?? [])];
    if (hasBranchShortlist) {
      branchCandidates.sort((a, b) => (a.shortlist_rank ?? 99) - (b.shortlist_rank ?? 99));
    }
    for (const c of branchCandidates) {
      if (hasBranchShortlist && !(c.shortlist_rank && c.shortlist_rank > 0)) continue;
      const applies = c.entry?.target_date || c.entry?.for_date || report.for_date;
      if (applies!==day && !(run.target_date===day && applies && applies>day)) continue;
      const code=c.instrument_code;
      const row:HomeStock=grouped.get(code) ?? {code,name:c.name || code,board:branch.boards?.find(b=>b.board_code===c.board_code)?.name,views:[]};
      const sl=c.shortlist_item;
      const score=Number(sl?.plan?.entry_score ?? c.recommendation_score ?? c.indicators?.find(i=>['推荐度','进场推荐度'].includes(i.name))?.value);
      const rank = c.shortlist_rank && c.shortlist_rank > 0 ? c.shortlist_rank : undefined;
      row.views.push({
        source:(branch.agent_name || branch.branch_id)+(rank ? ` 精选#${rank}` : ''),
        branchShort:shortBranchName(branch.agent_name || branch.branch_id),
        rank,
        date:run.target_date,
        applies,
        entry:c.entry,
        plan:sl?.plan ?? null,
        condition:sl?.condition || c.entry?.condition,
        reason:sl?.reason || c.reason,
        risk:sl?.risk || c.entry?.invalidation || c.invalidation,
        counter:c.counter_evidence,
        score:Number.isFinite(score) && score>=1 && score<=100 ? score : undefined,
        link:`/sectors?date=${run.target_date}&run=${id}&branch=${encodeURIComponent(branch.branch_id)}`,
      });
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

export function dayQuotes(items:StockQuote[], day:string, now=Date.now()) {
  return new Map(items.filter(q=>Number.isFinite(q.price) && q.price>0 && Date.parse(q.as_of)<=now &&
    quoteTime(q.as_of).slice(0,10)===day).map(q=>[q.code,q]));
}

export function originalRatio(entry?:Entry|null) {
  const value=entry?.risk_reward;
  return entry?.target_evidence?.trim() && (entry.target_price ?? 0)>(entry.stop_price ?? 0) &&
    (entry.stop_price ?? 0)>0 && typeof value==='number' && Number.isFinite(value) && value>0 ? value.toFixed(2) : '';
}

export function priceZoneStatus(quote?:StockQuote, plan?:PlanZone|null, stopFallback?:number|null): PriceZoneStatus | null {
  if (!quote || !Number.isFinite(quote.price) || quote.price <= 0) return null;
  const stop = (plan?.stop && plan.stop > 0) ? plan.stop : (stopFallback && stopFallback > 0 ? stopFallback : 0);
  if (stop > 0 && quote.price <= stop) {
    return {
      code: 'stop_hit',
      label: '破止损位',
      tone: 'danger',
      detail: `现价 ${quote.price.toFixed(2)} ≤ 止损 ${stop.toFixed(2)}`,
    };
  }
  const low = plan?.low ?? 0;
  const high = plan?.high ?? 0;
  if (low > 0 && high >= low) {
    if (quote.price >= low && quote.price <= high) {
      return {
        code: 'in_zone',
        label: '已入区间',
        tone: 'ok',
        detail: `位于 ${low.toFixed(2)}–${high.toFixed(2)}`,
      };
    }
    if (quote.price > high) {
      const pct = ((quote.price / high - 1) * 100).toFixed(1);
      return {
        code: 'above_zone',
        label: '越区不追',
        tone: 'warn',
        detail: `高于区间 +${pct}%`,
      };
    }
    const pct = ((1 - quote.price / low) * 100).toFixed(1);
    return {
      code: 'below_zone',
      label: '低于区间',
      tone: 'muted',
      detail: `低于区间 -${pct}%`,
    };
  }
  return null;
}

export function stockRisk(row:HomeStock, day:string, quote?:StockQuote) {
  if (!quote || row.code !== quote.code) return '';
  const hit = row.views.some(v => {
    if (v.applies !== day) return false;
    const stop = (v.plan?.stop && v.plan.stop > 0) ? v.plan.stop : (v.entry?.stop_price ?? 0);
    return stop > 0 && quote.price <= stop;
  });
  if (hit) {
    return `${row.name} ${quoteTime(quote.as_of).slice(11)} 报 ${quote.price.toFixed(2)} 元，已到或低于止损位`;
  }
  return '';
}
