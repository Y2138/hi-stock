import {expect,it} from 'vitest';
import {summarizeSector,referencePrice,type SectorSource} from './sector-overview';

function branch(id:string,code:string,stock:string,done=true):SectorSource {
  return {branch_id:id,agent_id:id,agent_name:id,completed:done,
    boards:[{board_code:code,name:'同名板块',reason:'方向'+id}],
    candidates:[{instrument_code:stock,name:'标的',board_code:code,entry:{condition:'条件'+id},reason:null,counter_evidence:[],invalidation:null,indicators:[{name:'最新价',value:'3.45'}]}]};
}
it('区分同名方向，保留同股多来源，隐藏未完成分支',()=>{
  const data=summarizeSector([branch('a','01','A'),branch('b','02','B'),branch('c','02','A'),branch('d','03','C',false)]);
  expect(data.completed).toBe(3);
  expect(data.boards.map(b=>[b.code,b.views.size])).toEqual([['02',2],['01',1]]);
  expect(data.stocks.map(s=>s.code)).toEqual(['A','B']);
  expect(data.stocks[0]?.views.map(v=>v.pick.entry?.condition)).toEqual(['条件a','条件c']);
});
it('重复来源不抬高派别数，没有行情时不显示零价',()=>{
  const b=branch('a','01','A');const c=b.candidates[0]!;
  expect(referencePrice(c)).toBe('3.45');expect(referencePrice({...c,indicators:[]})).toBe('');
  const data=summarizeSector([b,{...b,branch_id:'b',candidates:[]}]);
  expect(data.boards[0]?.stocks.size).toBe(1);expect(data.stocks[0]?.branches.size).toBe(1);
});
it('只有明确反对与其他派提名并存才算分歧，未完成和非候选不混入',()=>{
  const view = branch('b','02','B');
  const opinion = {code:'A',board_code:'02',reason:'量价尚未确认',evidence_ref:'bar:A'};
  view.opinions = [{...opinion,decision:'insufficient'}];
  const pick = branch('a','01','A');
  const pending = {...view,branch_id:'p',completed:false,opinions:[{...opinion,decision:'oppose' as const}]};
  expect(summarizeSector([pending,view,pick]).stocks.find(s=>s.code==='A')?.disputed).toBe(false);
  view.opinions = [{...opinion,decision:'oppose'},{...opinion,code:'C',decision:'oppose'}];
  const result = summarizeSector([view,pick]);
  expect(result.stocks.map(s=>s.code)).not.toContain('C');
  expect(result.stocks.filter(s=>s.disputed).map(s=>s.code)).toEqual(['A']);
});
