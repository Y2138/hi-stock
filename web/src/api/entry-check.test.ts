import { afterEach, expect, it, vi } from 'vitest';
import { canRenew, entryCheck, entryLevels, entryTiming, planExpired, reviewGroups, type EntryRow } from './entry-check';

afterEach(() => vi.unstubAllGlobals());

it('原号计划按适用交易日收盘过期，服务端标记不可逆', () => {
  const plan = {for_date:'2026-12-22',expired:false};
  const close = new Date('2026-12-22T15:00:00+08:00');
  expect(planExpired(plan,new Date(+close-1))).toBe(false);
  expect(planExpired({...plan,expired:true},new Date(+close-1))).toBe(true);
  expect(planExpired(plan,close)).toBe(true);
  expect(planExpired(plan,new Date(+close+86400000))).toBe(true);
});

it('观察计划仅当日盘后有待更新来源时可确认，读取与原号回看不触发更新', async () => {
  const day = '2026-12-22';
  const plans = ['ready','verify'].map((decision,i) => ({kind:'entry_plan',entry_id:String(i+1),code:'000001.SZ',day,run_id:'8',decision,expired:!i}));
  const current = {day,next_day:'2026-12-23',pending:1,expired:1,plans};
  const fetch = vi.fn().mockResolvedValueOnce(Response.json(current))
    .mockResolvedValueOnce(Response.json({id:'8',job:{code:'workbench_entry_check'},artifacts:plans,status:'partial'}))
    .mockResolvedValueOnce(Response.json({run_id:9}));
  vi.stubGlobal('fetch',fetch);
  const res = await entryCheck.plans();
  if (!res.ok) throw new Error(res.message);
  expect(res.data).toEqual(current);
  const close = new Date(`${day}T15:00:00+08:00`);
  expect(canRenew(res.data,close)).toBe(true);
  expect(canRenew(res.data,new Date(+close-1))).toBe(false);
  expect(canRenew(res.data,new Date(+close+86400000))).toBe(false);
  expect(canRenew({...res.data,pending:0},close)).toBe(false);
  expect(canRenew(undefined,close)).toBe(false);
  expect(await entryCheck.read('8')).toMatchObject({ok:true,data:{artifacts:plans,status:'partial'}});
  expect(await entryCheck.renew()).toMatchObject({ok:true,data:{run_id:9}});
  expect(fetch.mock.calls.map(([url,init]) => [url,init.method,init.body])).toEqual([
    ['/api/workbench/entry/plans','GET',undefined], ['/api/job-runs/8','GET',undefined],
    ['/api/jobs/workbench_entry_check/trigger','POST','{"renew":true}'],
  ]);
});

it('存量复核仅显式发起，回看保留同股各来源及未完成项', async () => {
  const row = {kind:'entry_review', code:'000001.SZ', day:'2026-12-22', label:'来源', source_ref:'pool:1'};
  const artifacts = ['retire','retire','keep','verify',undefined].map((decision,i) => ({...row, entry_id:String(i+1), decision}));
  const fetch = vi.fn().mockResolvedValueOnce(Response.json({run_id:7}))
    .mockResolvedValueOnce(Response.json({id:'7',job:{code:'workbench_entry_check'},artifacts,status:'running'}));
  vi.stubGlobal('fetch', fetch);
  expect(await entryCheck.review()).toMatchObject({ok:true,data:{run_id:7}});
  const res = await entryCheck.read('7');
  if (!res.ok) throw new Error(res.message);
  const groups = reviewGroups(res.data.artifacts);
  expect(groups.map(g => [g.label,g.rows.length])).toEqual([['建议失效',2],['更新计划',0],['资料待核',1],['继续关注',1],['未完成',1]]);
  expect(groups[0].rows.map(r => r.entry_id)).toEqual(['1','2']);
  expect(fetch.mock.calls.map(([url,init]) => [url,init.method,init.body])).toEqual([
    ['/api/jobs/workbench_entry_check/trigger','POST','{"review":true}'], ['/api/job-runs/7','GET',undefined],
  ]);
});

it('远端压力不作为波段目标，缺有效止损不展示理论盈亏比', () => {
  const row:EntryRow = {kind:'entry_check',code:'000001.SZ',price:10,stop:9,target:12,reference_pressure:12,rr:2,rr_note:'距强压力2元'};
  expect(entryLevels(row)).toEqual({reference:undefined,perShareRisk:1,ratio:2});
  expect(entryLevels({...row,target:undefined,reference_pressure:25})).toMatchObject({reference:25,ratio:undefined});
  for (const stop of [undefined,0,10,11]) expect(entryLevels({...row,stop}).ratio).toBeUndefined();
  expect(entryLevels({...row,stop:undefined,rr:200,rr_note:'止损过近'}).ratio).toBeUndefined();
});

it('只在最新一轮同日同交易时段且行情新鲜时展示当前判断', () => {
  const row: EntryRow = { kind:'entry_check', code:'000001.SZ', phase:'intraday', day:'2026-12-22', quote_at:'2026-12-22T11:29:30+08:00' };
  const at = (t: string) => new Date(`2026-12-22T${t}:00+08:00`);
  expect(entryTiming(row, at('11:29'), true)).toBeTruthy();
  const now = new Date('2026-12-22T03:29:55Z');
  expect(entryTiming(row, now, true)).toBe('');
  expect(entryTiming(row, now, false)).toContain('历史');
  expect(entryTiming({...row, quote_at:undefined}, now, true)).toBeTruthy();
  expect(entryTiming({...row, day:'2026-12-21'}, now, true)).toBeTruthy();
  expect(entryTiming({...row, quote_at:'2026-12-22T11:20:00+08:00'}, now, true)).toContain('行情');
  for (const t of ['11:30','12:30','13:00','15:00']) expect(entryTiming(row, at(t), true)).toBeTruthy();
  expect(entryTiming(row, new Date('2026-12-23T11:29:55+08:00'), true)).toBeTruthy();
  expect(entryTiming({...row, phase:'postclose'}, at('15:00'), true)).toContain('仅供次日观察');
});

it('列表和指定运行只读，拒绝错误运行，手动提交才发送全池或单股', async () => {
  const row = {kind:'entry_check', decision:'blocked', code:'000001.SZ'};
  const fetch = vi.fn().mockResolvedValueOnce(Response.json([]))
    .mockResolvedValueOnce(Response.json({id:'7',job:{code:'workbench_entry_check'},artifacts:[row,{kind:'other'}]}))
    .mockResolvedValueOnce(Response.json({id:'6',job:{code:'other'}}))
    .mockResolvedValueOnce(Response.json({run_id:8})).mockResolvedValueOnce(Response.json({run_id:9}));
  vi.stubGlobal('fetch', fetch);
  await entryCheck.list();
  expect(await entryCheck.read('7')).toMatchObject({ok:true,data:{artifacts:[row]}});
  expect((await entryCheck.read('6')).ok).toBe(false);
  expect((await entryCheck.read('../')).ok).toBe(false);
  expect(fetch.mock.calls.map(([url,init]) => [url,init.method])).toEqual([
    ['/api/jobs/workbench_entry_check/runs?limit=100','GET'], ['/api/job-runs/7','GET'], ['/api/job-runs/6','GET'],
  ]);
  await entryCheck.start();
  await entryCheck.start(row.code);
  expect(fetch.mock.calls.slice(3).map(([url,init]) => [url,init.method,JSON.parse(init.body)])).toEqual([
    ['/api/jobs/workbench_entry_check/trigger','POST',{}], ['/api/jobs/workbench_entry_check/trigger','POST',{code:row.code}],
  ]);
});
