export interface Pick {
  study?: import('./market-report').StudyNote | null;
  case_impact?: import('./market-report').CaseImpact | null;
  recomputed?:string[];
  instrument_code:string; name:string|null; board_code:string|null; reason:string|null;
  counter_evidence:string[]; invalidation:string|null;
  indicators:{name?:string; value?:unknown; unit?:string|null}[];
  entry:{condition?:string;invalidation?:string;status?:string;target_evidence?:string;target_price?:number;stop_price?:number;risk_reward?:number}|null;
}
export interface SectorOpinion {
  code:string; board_code:string; decision:'oppose'|'insufficient'; reason:string; evidence_ref:string;
}
export interface SectorSource {
  opinions?: SectorOpinion[];
  branch_id:string; agent_name:string|null;agent_id:string;completed:boolean;
  boards:{board_code:string;name:string|null;reason:string}[]; candidates:Pick[];
}
interface Source { id:string; name:string }
interface Direction { code:string;name:string;views:Map<string,Source & {reason:string}>; stocks:Set<string> }
interface Stock {code:string;name:string;views:(Source & {pick:Pick;board:string})[];branches:Set<string>;opinions:Map<string, Source & SectorOpinion>;disputed:boolean}

// The same company may be selected for different boards with different entry conditions.
export function summarizeSector(branches:SectorSource[]) {
  const directions=new Map<string,Direction>(), stocks=new Map<string,Stock>();
  const done=branches.filter(b=>b.completed);
  for(const b of done){
    const source={id:b.branch_id,name:b.agent_name||`Agent #${b.agent_id}`};
    for(const board of b.boards??[]){
      const code=board.board_code;
      if(!code)continue;
      const row:Direction=directions.get(code)??{code,name:board.name||code,views:new Map(),stocks:new Set()};
      row.views.set(source.id,{...source,reason:board.reason});
      directions.set(code,row);
    }
    for(const pick of b.candidates??[]){
      const code=pick.instrument_code;
      if(!code)continue;
      const board=directions.get(pick.board_code??'');
      const row:Stock=stocks.get(code)??{code,name:pick.name||code,views:[],branches:new Set(),opinions:new Map(),disputed:false};
      row.branches.add(source.id);
      row.views.push({...source,pick,board:board?.name||pick.board_code||'板块未记录'});
      board?.stocks.add(code);
      stocks.set(code,row);
    }
  }
  // Join after collecting every nomination, independent of branch order.
  for (const b of done) {
    for (const opinion of b.opinions ?? []) {
      const stock = stocks.get(opinion.code);
      if (!stock || stock.branches.has(b.branch_id) || stock.opinions.has(b.branch_id)) continue;
      if (!opinion.reason?.trim() || !opinion.evidence_ref || !['oppose','insufficient'].includes(opinion.decision)) continue;
      stock.opinions.set(b.branch_id, {...opinion, id:b.branch_id, name:b.agent_name||`Agent #${b.agent_id}`});
      if (opinion.decision === 'oppose') stock.disputed = true;
    }
  }
  return {
    completed:done.length,
    boards:[...directions.values()].sort((a,b)=>b.views.size-a.views.size||b.stocks.size-a.stocks.size),
    stocks:[...stocks.values()].sort((a,b)=>b.branches.size-a.branches.size),
  };
}
export function referencePrice(p:Pick){
  const price=p.indicators?.find(i=>['最新价','收盘价'].includes(i.name??'')&&Number(i.value)>0);
  return price?Number(price.value).toFixed(2):'';
}
