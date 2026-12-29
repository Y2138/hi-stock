import { readFileSync } from 'node:fs';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { apiClient } from './client';
import { isActive, manualPhase, manualResearch, quoteSession, quoteTime } from './manual-research';

afterEach(() => vi.restoreAllMocks());

describe('手动研究', () => {
  it('临时核价在午休、复市、收盘和跨日时失效', () => {
    const at = (time: string) => quoteSession(new Date(`2026-12-16T${time}:00+08:00`));
    expect(at('11:29')).not.toBe(at('11:30'));
    expect(at('11:30')).toBe(at('12:59'));
    expect(at('12:59')).not.toBe(at('13:00'));
    expect(at('14:59')).not.toBe(at('15:00'));
    expect(at('14:59')).not.toBe(quoteSession(new Date('2026-12-17T14:59:00+08:00')));
  });
  it('上海交易时段和回看入口不混用，午休保持盘中模式', () => {
    expect(['09:29','09:30','11:30','13:00','14:59','15:00'].map(t => manualPhase(new Date(`2026-12-16T${t}:00+08:00`))))
      .toEqual(['','intraday','intraday','intraday','intraday','postclose']);
    expect(manualPhase(new Date('2026-12-19T12:00:00Z'))).toBe('');
    expect(quoteTime('2026-12-16T05:15:07Z')).toBe('2026-12-16 13:15:07');
    expect(quoteTime('0001-01-01T00:00:00Z')).toBe('未记录');
    expect(isActive('acquiring')).toBe(true);
    expect(isActive('partial')).toBe(false);
  });
  it('单股限定问题和研究员；批量、汇总和事件不能继承或投递', async () => {
    const post = vi.spyOn(apiClient, 'post').mockResolvedValue({ok:true, data:{run_id:'9'}});
    const path = '/api/workbench/manual-research';
    await manualResearch.start({kind:'watch',subject:'5'},true,' 观察 ',['3']);
    expect(post).toHaveBeenLastCalledWith(path,{kind:'watch',subject:'5',question:'观察',agent_ids:['3'],force_refresh:true});
    for (const kind of ['watch','events','digest'] as const) {
      await manualResearch.start({kind,subject:'all'},false,'不可传递',['4']);
      expect(post).toHaveBeenLastCalledWith(path,{kind,subject:'all'});
    }
    await manualResearch.retry('9');
    expect(post).toHaveBeenLastCalledWith(`${path}/9/retry`,{});
  });
  it('查看与核价只读原号，切换对象按实际 scope 查询', async () => {
    const get = vi.spyOn(apiClient, 'get').mockResolvedValue({ok:true,data:[]});
    const path = '/api/workbench/manual-research';
    await manualResearch.list({kind:'topic',subject:'metal&steel'});
    expect(get).toHaveBeenLastCalledWith(`${path}?kind=topic&subject=metal%26steel`);
    await manualResearch.read('9');
    expect(get).toHaveBeenLastCalledWith(`${path}/9`);
    await manualResearch.prices('9');
    expect(get).toHaveBeenLastCalledWith(`${path}/9/prices`);
  });
  it('周期研究页已移除退役汇总邮件面板并接入硬算刷新与单周期运行', () => {
    const page = readFileSync(new URL('../views/TopicsView.vue',import.meta.url),'utf8');
    expect(page).not.toContain('kind="digest"');
    expect(page).toContain('/api/workbench/topics/metrics/refresh');
    expect(page).toContain('/api/workbench/topics/${encodeURIComponent(activeCode.value)}/run');
  });
});
