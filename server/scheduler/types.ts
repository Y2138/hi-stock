import type pg from "pg";

export type Db = Pick<pg.Pool, "query">;
/** 数据库 CHECK 允许的四种任务类型；工作台首期只执行 datasource。 */
export type JobType = "datasource" | "agent_flow" | "analysis" | "worker";
export type JobStatus =
  | "planned"
  | "queued"
  | "acquiring"
  | "running"
  | "committing"
  | "success"
  | "failed"
  | "partial"
  | "missed"
  | "cancelled";
export type JobTriggerKind = "cron" | "manual";

export interface JobDefinitionRow {
  id: string;
  code: string;
  name: string;
  cron: string;
  job_type: JobType;
  config: Record<string, unknown>;
  prompt_id: string | null;
  model_id: string | null;
  purpose: string | null;
  phase: JobPhase | null;
  priority: number | null;
  strategy_code: string | null;
  agent_role: string | null;
  trading_day_only: boolean;
  execution_scope: "global" | "account";
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export const JOB_PHASES = ["盘前", "盘中", "盘后", "夜间", "周末"] as const;
export type JobPhase = (typeof JOB_PHASES)[number];

export interface JobRunRow {
  /** 分域编号：data / agent 各一条序列，旧运行不回填。 */
  dispatch_scope?: "data" | "agent" | null;
  dispatch_no?: string | number | null;
  backfill_of?: string | null;
  side_effect_policy?: "none" | "full";
  id: string;
  job_id: string;
  prompt_revision_id: string | null;
  session_id: string | null;
  account_id: string | null;
  strategy_change_seq: string | null;
  strategy_snapshot_hash: string | null;
  target_date: string;
  trigger_kind: JobTriggerKind;
  scheduled_for: string | null;
  status: JobStatus;
  attempt_count: number;
  next_retry_at: string | null;
  log: string;
  artifacts: unknown[];
  data_gaps: unknown[];
  result_md: string | null;
  started_at: string | null;
  finished_at: string | null;
  created_at: string;
}

export interface JobRunOutputRow {
  account_id: string | null;
  id: string;
  job_id: string;
  run_id: string | null;
  session_id: string | null;
  output_type: string;
  target_date: string;
  markdown: string;
  sha256: string;
  status: "generated" | "approved" | "rejected" | "superseded";
  source: "agent_flow" | "historical_import" | "user_edit";
  supersedes_output_id: string | null;
  strategy_change_seq: string | null;
  strategy_snapshot_hash: string | null;
  created_at: string;
}

export interface JobDefinitionWithLatest extends JobDefinitionRow {
  latest_run: Partial<JobRunRow> | null;
  next_run: string | null;
  /** 可读执行时机（schedule-text 翻译 cron）；无法翻译时为 null。 */
  schedule_text?: string | null;
  /** 未来三次计划执行时间（含 next_run），只给页面展示。 */
  upcoming?: string[];
  /** 页面分组：数据任务 / Agent 任务 / 运维任务。 */
  group?: "data" | "agent" | "ops";
  /** 新调度是否能认领这条定义；旧系统历史任务为 false。 */
  unsupported: boolean;
}

export type DatasourcePipeline =
  | "futures_daily_sync"
  | "daily_market_update"
  | "market_catalog_sync"
  | "board_membership_sync"
  | "daily_market_structure"
  | "full_market_indicator_refresh"
  | "commodity_copper_sync"
  | "commodity_copper_inventory_sync"
  | "commodity_copper_macro_sync";

export interface DatasourceJobConfig {
  pipeline: DatasourcePipeline;
  export_volume: boolean;
}

export type ValidatedJobConfig = DatasourceJobConfig;
