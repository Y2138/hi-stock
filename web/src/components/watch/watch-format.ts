// 自选研究页的纯展示逻辑：涨跌双编码、板块主辅拆分、重新复核预填。
// 不触 DOM 与网络，便于单测；页面侧只消费返回值。
export interface BoardRef {
  code: string;
  name: string;
}

export interface ChangeCell {
  /** 已带 +/- 与 ▲/▼ 双编码的文本；缺数为 —。 */
  text: string;
  /** 颜色类：hs-up / hs-down / hs-flat / hs-dash，红涨绿跌只由类决定。 */
  cls: string;
}

/** 涨跌幅单元格：两位小数，正 +x.xx% ▲、负 -x.xx% ▼、恰为零 0.00%、缺数 —。 */
export function changeCell(value: number | null | undefined): ChangeCell {
  if (value == null || !Number.isFinite(value)) return { text: '—', cls: 'hs-dash' };
  if (value === 0) return { text: '0.00%', cls: 'hs-flat' };
  return value > 0
    ? { text: `+${value.toFixed(2)}% ▲`, cls: 'hs-up' }
    : { text: `${value.toFixed(2)}% ▼`, cls: 'hs-down' };
}

export interface BoardNames {
  /** 大行业（881xxx）作主文本；没有行业归属时为空串，页面显示 —。 */
  broad: string;
  /** 细分行业（884xxx）作辅行；可能为空串。 */
  narrow: string;
}

/** 板块拆分：881 大行业主行、884 细分行业辅行；顺序异常时按出现顺序兜底。 */
export function boardNames(boards: BoardRef[] | null | undefined): BoardNames {
  const list = boards ?? [];
  const broad = list.find((b) => b.code.startsWith('881')) ?? list[0];
  const narrow = list.find((b) => b !== broad && b.code.startsWith('884')) ?? list.find((b) => b !== broad);
  return { broad: broad?.name ?? '', narrow: narrow?.name ?? '' };
}

export interface RunPrefill {
  /** 最近一次运行的 Agent 去重并过滤掉当前不可用的，保持出现顺序。 */
  agentIds: string[];
  /** 最近一次运行记录的研究问题；没记录就是空串。 */
  question: string;
}

/** 重新复核预填：取最近一次运行的分支 Agent 与研究问题，不在可用清单里的 Agent 丢弃。 */
export function runPrefill(
  run: { branches?: { agent_id: string }[] | null; question?: string | null } | null | undefined,
  availableIds: string[],
): RunPrefill {
  const usable = new Set(availableIds);
  const agentIds: string[] = [];
  for (const branch of run?.branches ?? []) {
    if (usable.has(branch.agent_id) && !agentIds.includes(branch.agent_id)) agentIds.push(branch.agent_id);
  }
  return { agentIds, question: typeof run?.question === 'string' ? run.question : '' };
}
