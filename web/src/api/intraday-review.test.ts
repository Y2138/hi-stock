import { it, expect } from 'vitest';
import { priorRun, movement, segmentProgress } from './intraday-review';
it('后续时段未结束不可算缺数，迟到行情单列',()=>{
 expect(segmentProgress(0,0,4,'2026-12-23T05:30:00Z')).toBe('暂未结束首个完整时段 · 下一段末 13:30');
 expect(segmentProgress(1,0,7,null)).toContain('1 段尚无可核行情');
 expect(segmentProgress(4,4,4,null)).toBe('已核 4 / 4 个已结束时段');
});
import { pairLabel } from './research';

it('未收盘、历史或当日重跑均不显示正式成绩',()=>{
 const pair={run_id:1,status:'pending',historical:false,first_for_day:true,eligible:false,original_pct:0,revised_pct:0,actual_pct:null,original_error_pp:null,revised_error_pp:null};
 expect(pairLabel(pair)).toContain('当前不计');
 expect(pairLabel({...pair,historical:true})).toContain('历史回看');
 expect(pairLabel({...pair,first_for_day:false})).toContain('非当日首次');
});

it('只比较同日时间线上更早的已完成盘中报告，不按效果选版',()=>{
 const item=(run_id:string,hour:number,status='success',session_phase='intraday')=>({run_id,analysis_at:`2026-12-23T${hour}:00:00+08:00`,status,session_phase,formal:false,published:true,awaiting_data:false});
 const items=[item('a',10),item('b',11),item('c',12,'failed'),item('d',13),item('e',14)];
 expect(priorRun(items,'d')).toBe('b');expect(priorRun(items,'a')).toBe('');expect(priorRun(items,'none')).toBe('');
});
it('明确同段歧义，分别记录破位与后续收回',()=>{
 const base={kind:'观察',low:1,high:1,same_bar_ambiguous:true};
 expect(movement(base)).toBe('同段先后不明');
 expect(movement({...base,below_at:'2026-12-23T05:30:00Z',recovered_at:'2026-12-23T06:00:00Z'})).toContain('13:30 段低于下沿，14:00 收回');
});
