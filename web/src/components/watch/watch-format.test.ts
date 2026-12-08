// 自选研究页纯展示逻辑的单测：涨跌双编码、板块主辅拆分与重新复核预填。
import { describe, expect, it } from 'vitest';
import { boardNames, changeCell, runPrefill } from './watch-format.js';

describe('changeCell', () => {
  it('正值带加号与上三角，红涨类', () => {
    expect(changeCell(1.98)).toEqual({ text: '+1.98% ▲', cls: 'hs-up' });
    expect(changeCell(0.004)).toEqual({ text: '+0.00% ▲', cls: 'hs-up' });
  });

  it('负值带减号与下三角，绿跌类，保留两位小数', () => {
    expect(changeCell(-0.69)).toEqual({ text: '-0.69% ▼', cls: 'hs-down' });
    expect(changeCell(-12.345)).toEqual({ text: '-12.35% ▼', cls: 'hs-down' });
  });

  it('恰为零显示 0.00% 中性类，不补符号', () => {
    expect(changeCell(0)).toEqual({ text: '0.00%', cls: 'hs-flat' });
    expect(changeCell(-0)).toEqual({ text: '0.00%', cls: 'hs-flat' });
  });

  it('缺数与非法数值显示 — 缺数类，不补零', () => {
    expect(changeCell(null)).toEqual({ text: '—', cls: 'hs-dash' });
    expect(changeCell(undefined)).toEqual({ text: '—', cls: 'hs-dash' });
    expect(changeCell(Number.NaN)).toEqual({ text: '—', cls: 'hs-dash' });
    expect(changeCell(Number.POSITIVE_INFINITY)).toEqual({ text: '—', cls: 'hs-dash' });
  });
});

describe('boardNames', () => {
  const drinks = { code: '881101', name: '饮料制造' };
  const soft = { code: '884009', name: '软饮料' };

  it('大行业作主文本、细分行业作辅行', () => {
    expect(boardNames([drinks, soft])).toEqual({ broad: '饮料制造', narrow: '软饮料' });
  });

  it('只有细分行业时它兜底成主文本', () => {
    expect(boardNames([soft])).toEqual({ broad: '软饮料', narrow: '' });
  });

  it('没有行业归属返回空串，页面显示 —', () => {
    expect(boardNames([])).toEqual({ broad: '', narrow: '' });
    expect(boardNames(null)).toEqual({ broad: '', narrow: '' });
    expect(boardNames(undefined)).toEqual({ broad: '', narrow: '' });
  });

  it('顺序异常时按代码前缀识别主辅，不按数组顺序', () => {
    expect(boardNames([soft, drinks])).toEqual({ broad: '饮料制造', narrow: '软饮料' });
  });

  it('两个非 881/884 前缀时按出现顺序取主辅', () => {
    expect(boardNames([{ code: '885001', name: '甲' }, { code: '886002', name: '乙' }]))
      .toEqual({ broad: '甲', narrow: '乙' });
  });
});

describe('runPrefill', () => {
  it('取最近一次运行的分支 Agent，去重且保持出现顺序', () => {
    const run = { branches: [{ agent_id: 'a' }, { agent_id: 'b' }, { agent_id: 'a' }] };
    expect(runPrefill(run, ['a', 'b', 'c'])).toEqual({ agentIds: ['a', 'b'], question: '' });
  });

  it('不在可用清单里的 Agent 丢弃', () => {
    const run = { branches: [{ agent_id: 'a' }, { agent_id: 'gone' }, { agent_id: 'b' }] };
    expect(runPrefill(run, ['a', 'b'])).toEqual({ agentIds: ['a', 'b'], question: '' });
  });

  it('研究问题取运行原值，null 与缺字段都落到空串', () => {
    expect(runPrefill({ branches: [], question: '为什么放量？' }, ['a']).question).toBe('为什么放量？');
    expect(runPrefill({ branches: [], question: null }, ['a']).question).toBe('');
    expect(runPrefill({ branches: [] }, ['a']).question).toBe('');
  });

  it('没有运行时空预填，问题不沿用旧值', () => {
    expect(runPrefill(null, ['a'])).toEqual({ agentIds: [], question: '' });
    expect(runPrefill(undefined, [])).toEqual({ agentIds: [], question: '' });
  });
});
