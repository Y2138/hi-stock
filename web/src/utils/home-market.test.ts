import {it,expect} from 'vitest';
import {homePhase, forecasts, forecastChange, boardLeaders, type Pulse} from './home-market';
import type {MarketReport} from './market-report';
it('首页变化只认同适用日的正式冻结父号，不拿最新同类报告替代',()=>{
 const prev={kind:'postclose',formal:true,run_id:'1',target_date:'2026-12-23',for_date:'2026-12-24',indices:[{index_code:'X',close_forecast:{point_pct:-0.12}}]} as MarketReport;
 const now={...prev,kind:'preopen',target_date:prev.for_date,run_id:'2',forecast_freeze:{parent_run_id:1,run_id:2,kind:'preopen',formal:true,replay:false,for_date:prev.for_date,rule:'index_close_v1'},indices:[{index_code:'X',close_forecast:{point_pct:0},adjust_reason:'原因'}]} as MarketReport;
 expect(forecastChange(now,[{...prev,run_id:'3'},prev],'X')).toEqual({parent:'1',before:-0.12,after:0,changed:true,reason:'原因'});
 for(const bad of [{...prev,formal:false},{...prev,for_date:'2026-12-25'},{...prev,run_id:'3'}])expect(forecastChange(now,[bad],'X')).toBeNull();
});
it('按上海时钟切换，历史和休市优先',()=>{
  expect([569,570,690,780,900,1065].map(t=>homePhase(t,true,false))).toEqual(['盘前计划','早盘观察','午间回顾','午后跟踪','收盘对照','晚间复盘']);
  expect(homePhase(600,false,false)).toBe('休市');expect(homePhase(600,true,true)).toBe('历史回看');
});
it('盘前回放不替代正式基线，盘后计划不作为当日预测',()=>{
  const rows=[['16','17','postclose',true],['17','17','preopen',false],['17','18','postclose',true],['16','16','intraday',false]].map(([target_date,for_date,kind,formal],i)=>({run_id:String(i),target_date,for_date,kind,formal,indices:[{}]})) as MarketReport[];
  expect(forecasts('17',rows,false).map(r=>r.run_id)).toEqual(['0','2','1']);
  expect(forecasts('17',rows,true)[0].run_id).toBe('2');
});
it('领跌榜不混入上涨或缺数板块',()=>{
  const data={industries:[1,null,-1,-3,0].map(change_pct=>({change_pct}))} as Pulse;
  expect(boardLeaders(data,'领跌行业').map(r=>r.change_pct)).toEqual([-3,-1]);
});
