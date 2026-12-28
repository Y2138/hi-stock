import { afterEach, expect, it, vi } from 'vitest';
import { apiClient } from './client';
it('原时点案例只查服务器锁定的知识截止',async()=>{
 const get=vi.spyOn(apiClient,'get').mockResolvedValue({ok:true,data:{}});
 await desk.cases('foo:1?at=now');expect(get).toHaveBeenCalledWith('/api/ops/research/cases/foo%3A1%3Fat%3Dnow?original=1');
});
import { claimTitle, desk, filingResult, pct, verdict, changeSummary,openingNote,linkState } from './research';
it('修订或缺失引用不显示仍为当前版本',()=>{
 const x={run_id:1,claim_id:'c',revision:1,latest_revision:2,decision:'reject' as const,state:'revised',cutoff:'t'};
 expect(linkState(x)).toContain('已修订至第 2 版');
 expect(linkState({...x,state:'current'})).toContain('不可核');
 expect(linkState()).toContain('无法核实');
});

it('旧版不补开盘结论，全天单价不直接判涨停',()=>{
 const v={open:3.85,reason:'above_zone'};
 expect(openingNote(v)).toBe('');
 expect(openingNote({...v,opening:'cross_above',single_price:'unverified'})).toContain('涨跌停状态不可核');
 expect(openingNote({...v,opening:'cross_above',single_price:'up'})).toContain('跳过整个观察区 · 一字涨停');
});

it('区间覆盖不等于点误差或概率更好',()=>{
 const x={day:'2026-01-01',code:'X',parent_run_id:1,run_id:2,state:'compared',error_gain_pp:-0.1,brier_gain:0.000001,width_change_pp:1,prior_covered:false,covered:true};
 expect(changeSummary(x)).toBe('绝对误差增加 0.100 个百分点 · 概率误差持平 · 区间宽度增加 1.000 个百分点 · 未覆盖 → 覆盖');
 expect(changeSummary({...x,state:'pending'})).toContain('待收盘');
 expect(changeSummary({...x,brier_gain:null})).toContain('缺少');
});

afterEach(()=>vi.restoreAllMocks());
it('披露观察与经营验证分离',()=>{
 expect(claimTitle({domain:'disclosure_shadow',claim_id:'x',run_id:1,revisions:[],claim:{code:'600001.SH',published_at:'2026-12-23',report_period:'2026-12-31',for_date:'2027-04-30'}})).toContain('不验证经营结论');
 expect(filingResult('correction_without_original')).toContain('仅见更正');
 expect(filingResult('no_verified_directory_evidence')).toContain('不能确定');
});
it('历史回看不调用模型，提交不带正式发布参数',async()=>{
 const get=vi.spyOn(apiClient,'get').mockResolvedValue({ok:true,data:{}});
 const post=vi.spyOn(apiClient,'post').mockResolvedValue({ok:true,data:{run_id:'10'}});
 await desk.read('9&force=true');await desk.outcomes();expect(get).toHaveBeenCalledWith('/api/ops/research/desk?run_id=9%26force%3Dtrue');expect(post).not.toHaveBeenCalled();
 await desk.start('market_shadow',' 测试 ');expect(post).toHaveBeenCalledWith('/api/workbench/analysis/market/trigger',{mode:'market_shadow',question:'测试'});
 for(const mode of ['chip_shadow','relay_shadow'] as const){await desk.start(mode,'比较');expect(post).toHaveBeenLastCalledWith('/api/workbench/analysis/sector/trigger',{mode,question:'比较'})}
 await desk.start('trend_shadow','问题');expect(post).toHaveBeenCalledWith('/api/workbench/analysis/sector/trigger',{mode:'trend_shadow',question:'问题'});
});
it('不把缺失当零或未触发当失败',()=>{
 expect([null,0,-1.26,2].map(pct)).toEqual(['—','0.00%','▼ −1.26%','▲ +2.00%']);
 expect(['pending','not_triggered','unknown','refuted'].map(verdict)).toEqual(['待核验','未触发','不可核','被反驳']);
});
