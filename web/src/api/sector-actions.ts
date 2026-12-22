import { apiClient } from "./client";

export interface SectorAdoptionItem {
  branch_id: string;
  instrument_code: string;
  board_code: string;
  pooled: boolean;
  eligible: boolean;
  reason: string;
  remaining: number;
  consumes_quota?: boolean;
  latest_price?: number;
  quote_at?: string;
  zone_position?: string;
  risk_reward?: number;
  risk_reward_note?: string;
}
export interface SectorAdoption { historical: boolean; verified_date?: string; items: SectorAdoptionItem[] }
export interface FormalRerun { source_run_id: string; reason: string }

const rerunPath = "/api/workbench/sectors/formal-rerun";
const adoptionPath = (id: string) => `/api/workbench/sectors/${id}/adoption`;
export const getFormalRerun = () => apiClient.get<FormalRerun>(rerunPath);
export const startFormalRerun = (source_run_id: string) =>
  apiClient.post<{ run_id: number | string; status: string }>(rerunPath, { source_run_id, confirm: true });
export const getSectorAdoption = (id: string) => apiClient.get<SectorAdoption>(adoptionPath(id));

export function selectable(item: SectorAdoptionItem) {
  return !item.pooled && item.eligible && (item.remaining > 0 || item.consumes_quota === false);
}

export function canSelect(checked: SectorAdoptionItem[], item: SectorAdoptionItem) {
  return selectable(item) && !checked.some(other => other.instrument_code === item.instrument_code)
    && (item.consumes_quota === false || checked.filter(other => other.consumes_quota !== false).length < item.remaining);
}

// 旧批次可能超额或跨板块重复推荐；两种情况都让用户自己选，不默认取前两只。
export function initialSelection(items: SectorAdoptionItem[]) {
  const options = items.filter(selectable);
  return options.every((item, i) => canSelect(options.slice(0, i), item)) ? options : [];
}

export async function adoptSectorItems(id: string, items: SectorAdoptionItem[]) {
  const results = [];
  for (const { branch_id, instrument_code, board_code } of items) {
    const res = await apiClient.post<{ created: boolean; instrument_code: string }>(adoptionPath(id), {
      branch_id, instrument_code, board_code, confirm: true,
    });
    results.push({ instrument_code, ok: res.ok, message: res.ok ? (res.data.created ? "已加入关注池" : "已在关注池") : res.message });
  }
  return results;
}
