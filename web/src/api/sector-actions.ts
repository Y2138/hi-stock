import { apiClient } from "./client";

export interface FormalRerun { source_run_id: string; reason: string }

const rerunPath = "/api/workbench/sectors/formal-rerun";
export const getFormalRerun = () => apiClient.get<FormalRerun>(rerunPath);
export const startFormalRerun = (source_run_id: string) =>
  apiClient.post<{ run_id: number | string; status: string }>(rerunPath, { source_run_id, confirm: true });
