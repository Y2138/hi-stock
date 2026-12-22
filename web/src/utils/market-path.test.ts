import {expect, it} from 'vitest';
import {chartDay,marketPath,referenceLevels} from './market-path';

it('盘后先展示基准日实盘，适用日开盘起对照实盘，盘前不借用昨收',()=>{
  const report={kind:'postclose',target_date:'2026-12-17',for_date:'2026-12-18'};
  expect(chartDay(report,{date:'2026-12-17',minutes:1080})).toBe('2026-12-17');
  expect(chartDay(report,{date:'2026-12-18',minutes:569})).toBe('2026-12-17');
  expect(chartDay(report,{date:'2026-12-18',minutes:570})).toBe('2026-12-18');
  expect(chartDay(report,{date:'2026-12-21',minutes:530})).toBe('2026-12-18');
  expect(chartDay({...report,kind:'preopen'},{date:'2026-12-18',minutes:560})).toBeNull();
});

it('远端关键位不压缩默认走势，全部模式保留原区间', () => {
  const points = [[{at:'09:30',price:3628},{at:'15:00',price:3616}]];
  const levels = [{kind:'支撑',low:3578,high:3600},{kind:'确认',low:3622,high:3622},{kind:'压力',low:3648,high:3652}];
  const chart = marketPath(points,levels)!;
  expect(chart.points[1].y-chart.points[0].y).toBeGreaterThan(75);
  expect(chart.bands.map(b=>b.kind)).toEqual(['确认']);
  expect(chart.above).toEqual([levels[2]]);
  expect(chart.below).toEqual([levels[0]]);
  const full = marketPath(points,levels,true)!;
  expect(full.bands).toHaveLength(3);
  expect([...full.above,...full.below]).toEqual([]);
});

it('只用报告基准行情作参考，缺失不补，不推定支撑压力',()=>{
  expect(referenceLevels({high:4013.08,low:null,close:3995.2})).toEqual([
    {kind:'基准高点',low:4013.08,high:4013.08},{kind:'基准收盘',low:3995.2,high:3995.2},
  ]);
  expect(referenceLevels({high:0,low:null,close:20},true).map(l=>l.kind)).toEqual(['当时价']);
  expect(referenceLevels()).toEqual([]);
});

it('午休压缩，缺段断开，单点及平盘可读', () => {
  const points = ['09:30','11:30','13:00','13:30','15:00'].map(at=>({at,price:10}));
  const chart = marketPath([points.slice(0,2),points.slice(2,4),points.slice(4)])!;
  expect(chart.points.map(p=>p.x)).toEqual([0,120,120,150,240]);
  expect(chart.lines).toHaveLength(2);
  expect(chart.points[4].y).toBeCloseTo(50);
  expect(marketPath([])).toBeUndefined();
});
