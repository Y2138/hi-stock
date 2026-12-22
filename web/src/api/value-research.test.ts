import { afterEach, describe, expect, it, vi } from 'vitest';
import { canAdopt, trackingRows, valueResearch, valueRows, valueRunMode, type ValueBranch, type ValueSource } from './value-research';

afterEach(() => vi.unstubAllGlobals());

describe('持续关注', () => {
  const source: ValueSource = {
    code:'A', name:'公司', preset:'甲', source_ref:'甲:A:1', run_id:'3', day:'2026-12-22', status:'opportunity',
    reason:'兑现', hypothesis:'回款', counterexample:'坏账', next_check:'季报', watch_reason:'回款改善',
    finished_at:'', quote_at:'', profit_comparison:'', formal:true, active:true, eligible:true, pooled:false,
    remaining:1, unavailable_reason:'', history:[],
    review_required:false, review_reasons:[], review_on:'',
  };
  it('需复核的公司和同股来源优先，仅阻止采纳对应来源，筛选后重新排序', () => {
    const other = { ...source, code:'B', source_ref:'甲:B:2' };
    const review = { ...other, preset:'乙', source_ref:'乙:B:3', status:'pending' as const,
      review_required:true, review_on:'2026-12-23', review_reasons:['新财报'] };
    const items = [source, other, review];
    expect(trackingRows(items, true, '').map(r => r.sources)).toEqual([[review, other], [source]]);
    expect(trackingRows(items, true, '甲').map(r => r.code)).toEqual(['A','B']);
    expect(canAdopt({...review, status:'opportunity'})).toBe(false);
    expect(canAdopt(other)).toBe(true);
  });
  it('正式与试跑分开，同股按来源筛选，已暂停的旧机会不回退到历史', () => {
    const trial = { ...source, formal:false, run_id:'4' };
    const second = { ...source, preset:'乙', source_ref:'乙:A:2' };
    const paused = { ...source, active:false, history:[{ ...source, role:'compare' }, { ...source, role:'watch', run_id:'1' }] };
    const items = [source, second, trial];
    expect(trackingRows(items, true, '').map(r => r.sources)).toEqual([[source, second]]);
    expect(trackingRows(items, true, '乙')[0]?.sources).toEqual([second]);
    expect(trackingRows(items, false, '')[0]?.sources).toEqual([trial]);
    expect(trackingRows([paused, trial], true, '')).toEqual([]);
    expect([trial, paused, {...source, eligible:false, remaining:0}, {...source, pooled:true}].some(canAdopt)).toBe(false);
    expect(canAdopt({...source, remaining:0})).toBe(true);
  });
  it('读取来源不写入，采纳只提交稳定来源与确认过的版本', async () => {
    const fetch = vi.fn().mockResolvedValueOnce(Response.json({sources:[source]})).mockResolvedValueOnce(Response.json({}));
    vi.stubGlobal('fetch', fetch);
    expect(await valueResearch.sources()).toEqual({ok:true,data:{sources:[source]}});
    expect(fetch).toHaveBeenCalledExactlyOnceWith('/api/workbench/value/sources', expect.objectContaining({method:'GET'}));
    expect(canAdopt(source)).toBe(true);
    await valueResearch.adopt(source);
    expect(fetch).toHaveBeenLastCalledWith('/api/workbench/value/adopt', expect.objectContaining({method:'POST', body:JSON.stringify({source_ref:'甲:A:1', run_id:'3', confirm:true})}));
  });
});

describe('价值研究试跑', () => {
  it('历史按运行自身标记区分试跑与正式，不按当前绑定或定时触发推断正式', () => {
    expect(valueRunMode({trigger_kind:'manual'})).toBe('手动试跑');
    expect(valueRunMode({trigger_kind:'cron'})).toBe('定时研究');
    expect(valueRunMode({trigger_kind:'cron', formal:true})).toBe('正式研究');
    expect(valueRunMode({})).toBe('单次研究');
  });
  it('只读今日计划，按计划试跑只发送 planned，不由前端指定分支', async () => {
    const plan = {independent:true, enabled:false, members:[{id:'1',preset:'甲',enabled:true,weekdays:'周二、周五'},
      {id:'2',preset:'乙',enabled:true,weekdays:'周三'}, {id:'3',preset:'丙',enabled:false,weekdays:'周五'}],
      day:'2026-12-22', time:'11:40', state:'due', presets:['甲'], next_day:'2026-12-23', next_presets:['乙'], note:'已到期', can_run:true};
    const fetch = vi.fn().mockResolvedValueOnce(Response.json(plan)).mockResolvedValueOnce(Response.json({run_id:24}));
    vi.stubGlobal('fetch', fetch);
    expect(await valueResearch.plan()).toEqual({ok:true,data:plan});
    expect(fetch).toHaveBeenCalledExactlyOnceWith('/api/workbench/value/plan', expect.objectContaining({method:'GET'}));
    await valueResearch.start(true);
    expect(fetch).toHaveBeenLastCalledWith('/api/jobs/workbench_value_research/trigger', expect.objectContaining({method:'POST',body:'{"planned":true}'}));
  });
  it('仅展示已完成且值得跟踪的来源，行情不使用资料截止时间补齐', () => {
    const company = { code: '000001.SZ', name: '样本' };
    const branches: ValueBranch[] = [
      { kind: 'value_branch', preset: '价值一-便宜与预期派', status: 'completed', cutoff_at: '2026-12-22T10:00:00+08:00', quote_at: '2026-12-22T09:59:00+08:00',
        conclusions: [{ ...company, status: 'blocked', reason: '缺资料', gap: '缺年报' }] },
      { kind: 'value_branch', preset: '价值二-企业质量派', status: 'completed', quote_at: '2026-12-22T09:55:00+08:00',
        conclusions: [{ ...company, status: 'pending', reason: '待兑现', hypothesis: '回款改善', next_check: '下季回款', quote_at: '2026-12-22T09:54:00+08:00' }] },
      { kind: 'value_branch', preset: 'A股-价值派', status: 'failed', issue: '读取失败',
        conclusions: [{ ...company, status: 'opportunity', reason: '未完成提交' }] },
    ];
    const rows = valueRows(branches, '');
    expect(rows).toHaveLength(1);
    expect(rows[0]?.sources).toMatchObject([
      { status: 'pending', next_check: '下季回款', quote_at: '2026-12-22T09:54:00+08:00' }]);
    expect(valueRows([{ ...branches[2]!, status: 'running' }], '')).toEqual([]);
    expect(valueRows(branches, branches[1]!.preset)[0]?.sources).toEqual(rows[0]?.sources);
    expect(valueRows(branches, branches[0]!.preset)).toEqual([]);
    expect(valueRows(branches, branches[2]!.preset)).toEqual([]);
  });

  it('机会在前，同股去重，排除单纯对照、非错杀及没有验证节点的记录', () => {
    const p = { code:'A', name:'样本', status:'pending' as const, reason:'毛利企稳', hypothesis:'利润修复', next_check:'下季度毛利' };
    const b: ValueBranch = {kind:'value_branch',preset:'甲',status:'completed',conclusions:[p,
      {...p,code:'B',reason:'作为对照项，价格合理'}, {...p,code:'C',reason:'不是被错杀'},
      {...p,code:'D',status:'no_opportunity'}, {...p,code:'E',next_check:''}, {...p,code:'F',status:'opportunity'}]};
    const rows = valueRows([b,{...b,preset:'乙',conclusions:[p]}],'');
    expect(rows.map(r=>r.code)).toEqual(['F','A']);
    expect(rows[1]?.sources).toHaveLength(2);
    expect(b.conclusions).toHaveLength(6);
  });

  it('新报告只按逐股用途展示，不凭正文猜测；没有关注理由不展示', () => {
    const p = {code:'A',name:'样本',reason:'同行作为对照项',status:'pending' as const,hypothesis:'回款',next_check:'季报'};
    const b: ValueBranch = {kind:'value_branch',preset:'甲',status:'completed',conclusions:[
      {...p,role:'watch',watch_reason:'现金流改善，看季报'}, {...p,code:'B',reason:'利润修复',role:'compare'},
      {...p,code:'C',reason:'低估',role:'exclude'}, {...p,code:'D',role:'watch'}]};
    expect(valueRows([b],'').map(r=>r.code)).toEqual(['A']);
  });

  it('历史与回看只读，拒绝其他任务和非法编号，仅手动试跑 POST 空对象', async () => {
    const branch = { kind: 'value_branch', preset: 'A股-价值派', status: 'running' };
    const fetch = vi.fn().mockResolvedValueOnce(Response.json([{ id: '22' }]))
      .mockResolvedValueOnce(Response.json({ id: '22', job: { code: 'workbench_value_research' }, artifacts: [{ kind: 'other' }, branch] }))
      .mockResolvedValueOnce(Response.json({ id: '21', job: { code: 'workbench_sector_analysis' } }))
      .mockResolvedValueOnce(Response.json({ run_id: 23 }));
    vi.stubGlobal('fetch', fetch);
    await valueResearch.list();
    expect(await valueResearch.read('22')).toMatchObject({ ok: true, data: { artifacts: [branch] } });
    expect((await valueResearch.read('21')).ok).toBe(false);
    expect((await valueResearch.read('../')).ok).toBe(false);
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/jobs/workbench_value_research/runs?limit=100', 'GET'], ['/api/job-runs/22', 'GET'], ['/api/job-runs/21', 'GET'],
    ]);
    await valueResearch.start();
    expect(fetch).toHaveBeenLastCalledWith('/api/jobs/workbench_value_research/trigger', expect.objectContaining({ method: 'POST', body: '{}' }));
  });
});
