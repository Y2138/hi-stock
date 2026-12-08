// 关注池表格的纯函数：来源排序、按状态/流派/搜索聚合行，以及手动移除标的的固定文案。
// 行为与旧版 PoolView 完全一致，抽出来只为可单测。
export interface EvidenceDetail {
  reason: string | null; key_metrics: { name: string; value: string | number; unit: string; observed_at: string }[];
  entry: { for_date: string; status: string; price_zone: string | null; condition: string; invalidation: string } | null;
  evidence_refs: string[]; missing: string[];
}
export interface Source {
  review_owner?: string;
  board_name: string | null; board_code: string | null; evidence_detail: EvidenceDetail | null; evidence: string | string[]; invalidation: string | null;
  id: string; agent_id: string; agent_version_id: string; agent_version_no: number | null; source_run_id: string;
  source_ref: string; entry_date: string; status: string; invalidated_reason: string | null; updated_at: string;
}
export interface PoolItem {
  instrument_name: string | null;
  instrument_code: string; status: string; review_owner: string;
  sources: Source[]; updated_at: string;
}
export interface PoolRow { item: PoolItem; first: Source; groups: string[] }

/** 介入计划的适用日：冻结提交在 evidence_detail.entry 里。 */
export function day(s: Source): string { return s.evidence_detail?.entry?.for_date || ''; }
/** 来源排序：介入日晚的在前，同日按 id 数字序倒排。 */
export function sourceSort(a: Source, b: Source): number {
  return b.entry_date.localeCompare(a.entry_date) || b.id.localeCompare(a.id, 'en', { numeric: true });
}
/** 表格行：每标的一行，行内取首个 active 来源（没有则第一条）作展示口径；group 传空串即全部流派。 */
export function buildRows(items: PoolItem[], status: string, group: string, query: string): PoolRow[] {
  const term = query.trim().toLowerCase();
  return items.flatMap((item) => {
    if (term && ![item.instrument_code, item.instrument_name || ''].some((t) => t.toLowerCase().includes(term))) return [];
    // 流派为空串表示全部流派（默认视图）：首屏一眼看全当前状态下的在选标的，再按需收窄到某一流派
    const sources = item.sources.filter((s) => (!status || s.status === status) && (term || !group || s.agent_id === group)).sort(sourceSort);
    const first = sources.find((s) => s.status === 'active') || sources[0];
    return first ? [{ item, first, groups: [...new Set(sources.map((s) => s.agent_id))] }] : [];
  }).sort((a, b) => day(b.first).localeCompare(day(a.first)) || a.item.instrument_code.localeCompare(b.item.instrument_code));
}
/** 手动移除标的的固定原因与文案：后端按 manual:removed 落失效原因，历史保留，之后可重新入池。 */
export const REMOVE_REASON = '用户手动移除';
export function removeNotice(name: string, count: number): string {
  return `已移出${name}：${count} 个来源标为失效，历史可查`;
}
export function removeDescription(count: number): string {
  return `将把该标的的 ${count} 个未失效来源全部标为失效（原因：${REMOVE_REASON}），历史保留可查；之后板块分析再次选中时会重新入池。`;
}
