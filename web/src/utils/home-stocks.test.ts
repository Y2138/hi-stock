import { describe, expect, it } from 'vitest';
import { dayQuotes, originalRatio, priceZoneStatus, rankedReview, sectorStocks, shortBranchName, stockRisk, type HomeSector } from './home-stocks';

const day = '2026-12-17';
const code = '600001.SH';
const quote = { code, price: 10, change_pct: -1, as_of: `${day}T02:10:00Z` };
const candidate = { instrument_code: code, name: '测试', entry: { target_date: day, stop_price: 10 } };
const branch = { branch_id: 'agent:1', completed: true, candidates: [candidate] };
const report: HomeSector = {
  run: { run_id: '1', status: 'partial', formal: false, target_date: '2026-12-16' },
  branches: [branch, { ...branch, branch_id: 'agent:2' }, { ...branch, completed: false }],
};

describe('首页个股', () => {
  const item = (code:string,rank:number) => ({code,rank,reason:'依据',risk:'主风险',condition:'主条件'});
  const next = '600002.SH';
  const review = {status:'complete' as const, shortfall:'只选两只', items:[item(code,2), item(next,1), item('600003.SH',0)]};
  it('按主 Agent 排名呈现，保留原始多派判断，不展示未选或无来源标的', () => {
    const extra = { ...branch, branch_id:'agent:3', candidates:[next,'600003.SH'].map(instrument_code=>({...candidate,instrument_code})) };
    const updated = {...report, branches:[...report.branches, extra],review};
    const rows=sectorStocks(updated,day,'1');
    expect(rows.map(r=>r.code)).toEqual([next,code]);
    expect(rows[1]?.views).toHaveLength(2);
    expect(rows[1]?.views[0]?.entry?.stop_price).toBe(10);
    expect(rows[1]?.selection).toEqual(item(code,2));
    expect(sectorStocks({...report,review},day,'1').map(r=>r.code)).toEqual([code]);
    expect(sectorStocks(updated,'2026-12-18','1')).toEqual([]);
    expect(sectorStocks(updated,day,'9')).toEqual([]);
  });
  it('各派自对比精选模式只展示入围标的并按派内排名排序', () => {
    const slReport: HomeSector = {
      run: { run_id: '9', status: 'success', formal: true, target_date: '2026-12-16' },
      for_date: day,
      branches: [
        {
          branch_id: 'agent:4', agent_name: '趋势交易派', completed: true,
          shortlist: { items: [item('600002.SH', 1), item('600001.SH', 2), item('600003.SH', 0)] },
          candidates: [
            { instrument_code: '600001.SH', name: '甲', shortlist_rank: 2, shortlist_item: { ...item('600001.SH', 2), plan: { entry_score: 68, low: 10, high: 11, stop: 9.5 } } },
            { instrument_code: '600002.SH', name: '乙', shortlist_rank: 1, shortlist_item: { ...item('600002.SH', 1), plan: { entry_score: 74, low: 20, high: 21, stop: 19 } } },
            { instrument_code: '600003.SH', name: '丙', shortlist_rank: 0, shortlist_item: item('600003.SH', 0) },
          ],
        },
      ],
    };
    const rows = sectorStocks(slReport, day, '9');
    expect(rows.map(r => r.code)).toEqual(['600002.SH', '600001.SH']);
    expect(rows[0]?.views[0]?.branchShort).toBe('趋势');
    expect(rows[0]?.views[0]?.plan?.low).toBe(20);
    expect(shortBranchName('筹码短线派')).toBe('筹码');
    expect(shortBranchName('热点接力派')).toBe('接力');
  });
  it('待复核、失败、全部未入选均不回退到全量候选',()=>{
    for (const status of ['failed','pending'] as const) {
      expect(sectorStocks({...report,review:{...review,status}},day,'1')).toEqual([]);
    }
    expect(sectorStocks({...report,review:{...review,items:[item(code,0)]}},day,'1')).toEqual([]);
    expect(sectorStocks({...report,review:{...review,items:[]}},day,'1')).toEqual([]);
  });
  it('带计划的盘后支持五席，旧报告仍为三席',()=>{
    const items=[1,2,3,4,5,6].map(n=>({...item(`60000${n}.SH`,n),plan:{entry_score:70}}));
    expect(rankedReview({...review,items})).toEqual(items.slice(0,5));
  });
  it('旧排名限制在 1–3 且不可重复，不改写输入',()=>{
    const items=[...review.items,item(next,3),item('600004.SH',2),item('600005.SH',4),item('600006.SH',1.5)];
    expect(rankedReview({...review,items})).toEqual([item(next,1),item(code,2)]);
    expect(items[0]?.rank).toBe(2);
  });
  it('过滤旧价、未来报价、缺价，按上海日期核对', () => {
    const rows = dayQuotes([quote, { ...quote, price: 0 }, { ...quote, as_of: '2026-12-16T01:00:00Z' },
      { ...quote, as_of: `${day}T02:11:00Z` }], day, Date.parse(quote.as_of));
    expect([...rows.values()]).toEqual([quote]);
  });
  it('仅展示指定运行和适用日，分支按标的合并，不展示未完成观点', () => {
    const rows = sectorStocks(report, day, '1');
    expect(rows).toHaveLength(1);
    expect(rows[0]?.views).toHaveLength(2);
    expect(rows[0]?.views[0]?.score).toBeUndefined();
    expect(sectorStocks(report, '2026-12-16', '1')).toHaveLength(1);
    expect(sectorStocks(report, '2026-12-15', '1')).toEqual([]);
    expect(sectorStocks(report, '2026-12-18', '1')).toEqual([]);
    expect(sectorStocks(report, day, '2')).toEqual([]);
  });
  it('计划未到期或无有效报价不报止损，缺技术依据不展示盈亏比', () => {
    const row = sectorStocks(report, day, '1')[0]!;
    expect(stockRisk(row, day, quote)).toContain('止损');
    expect(stockRisk(row, '2026-12-16', quote)).toBe('');
    expect(stockRisk(row, day)).toBe('');
    const entry = { stop_price: 10, target_price: 14, risk_reward: 3 };
    expect(originalRatio(entry)).toBe('');
    expect(originalRatio({ ...entry, target_evidence: '已确认前高' })).toBe('3.00');
  });
  it('确定性价格区间状态准确区分破止损、已入区间、越区不追与低于区间', () => {
    const plan = { low: 57.2, high: 58.0, stop: 56.0 };
    expect(priceZoneStatus({ ...quote, price: 56.0 }, plan)?.code).toBe('stop_hit');
    expect(priceZoneStatus({ ...quote, price: 57.5 }, plan)?.code).toBe('in_zone');
    expect(priceZoneStatus({ ...quote, price: 58.5 }, plan)?.code).toBe('above_zone');
    expect(priceZoneStatus({ ...quote, price: 56.8 }, plan)?.code).toBe('below_zone');
    expect(priceZoneStatus(undefined, plan)).toBeNull();
    expect(priceZoneStatus({ ...quote, price: 57.5 }, { entry_score: 70 })).toBeNull();
  });
});
