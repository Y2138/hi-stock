// 工作台类型：与 backend/internal/api/workbench 的响应契约保持一致。
export type ReadinessStatus = "ready" | "partial" | "blocked" | "closed";

export interface IndexCoverage {
  code: string;
  name: string | null;
  required: boolean;
  has_bar: boolean;
  close: number | null;
  turnover: number | null;
}

export interface DateCoverage {
  target_date: string;
  prev_open_date: string | null;
  is_open: boolean;
  universe: number;
  valid_bars: number;
  comparable: number;
  turnover_valid: number;
  valid_ratio: number;
  comparable_ratio: number;
  turnover_ratio: number;
  turnover_sum: number | null;
}

export interface ReadinessReport {
  status: ReadinessStatus;
  blocked_at: "target_date" | "prev_open_date" | "indices" | null;
  coverage_applicable: boolean;
  checked_at: string;
  target_date: string | null;
  prev_open_date: string | null;
  coverage: DateCoverage | null;
  indices: IndexCoverage[];
  threshold: number;
  gaps: string[];
  notes: string[];
}

export interface NewsSnapshot {
  target_date: string;
  status: string;
  captured_at: string;
  summary: string;
}

export interface OverviewResponse {
  readiness: ReadinessReport;
  indices: IndexCoverage[];
  aux_indices: IndexCoverage[];
  news: NewsSnapshot | null;
}

export interface CoverageResponse {
  threshold: number;
  items: DateCoverage[];
}

export interface LlmModel {
  id: string;
  provider_id: string;
  model_key: string;
  name: string;
  input_modalities: string[];
  reasoning: boolean;
  context_window: number;
  max_tokens: number;
  enabled: boolean;
}

export interface LlmProvider {
  id: string;
  provider_key: string;
  name: string;
  api_protocol: string;
  base_url: string;
  api_key_configured: boolean;
  enabled: boolean;
  models: LlmModel[];
}

export interface LlmConfigResponse {
  providers: LlmProvider[];
  active_model_id: string | null;
  protocols: string[];
}

export interface InstanceInfo {
  database: string;
  /** 连接身份：库 oid 与服务端地址端口，用于识别同名库。 */
  database_oid?: string | null;
  server_addr?: string | null;
  server_port?: number | null;
  server_version?: string | null;
  identity_pinned?: string | null;
  /** 运行模式：readonly 只读 / takeover 正式接管。 */
  mode?: "readonly" | "takeover";
  takeover_declared?: string | null;
  takeover_confirmed?: boolean;
  write_enabled: boolean;
  can_write: boolean;
  write_code?: string | null;
  write_reason?: string | null;
  write_capabilities?: string[];
  read_only: boolean;
}

export interface SectorRow {
  board_code: string;
  board_name: string;
  board_type: string;
  members: number;
  active_members: number;
  with_bar: number;
  with_turnover: number;
  price_ratio: number;
  turnover_ratio: number;
  limit_up: number;
  limit_down: number;
  dragon_tiger: number;
  gaps: string[];
}

export interface SectorRadar {
  date: string | null;
  prev_open: string | null;
  catalog: { total: number; by_type: Array<{ board_type: string; count: number }> };
  industries: SectorRow[];
  industry_summary: {
    boards: number;
    boards_with_members: number;
    boards_price_ge95: number;
    member_rows: number;
    with_bar: number;
    price_ratio: number;
    with_turnover: number;
    turnover_ratio: number;
  } | null;
  concepts: { catalog_count: number; boards_with_members: number; member_rows: number; catalog_only: boolean };
  proxies: { date: string; limit_up: number; limit_down: number; dragon_tiger: number; note: string } | null;
  gaps: string[];
  notes: string[];
}

export interface BoardConstituents {
  code: string;
  as_of: string;
  status?: string;
  first_available_date?: string;
  constituents: Array<{ code: string; name: string; kind: string; effective_from: string; effective_to: string | null }>;
}

export interface SectorMemberEvidence {
  code: string;
  name: string;
  kind: string;
  effective_from: string;
  effective_to: string | null;
  has_bar: boolean;
  close: number | null;
  turnover: number | null;
  channel: string | null;
  fetched_at: string | null;
  shared_with_boards: number;
  shared_boards: Array<{ code: string; name: string }>;
}

export interface SectorMembersResult {
  board_code: string;
  board_name: string;
  board_type: string;
  date: string;
  status: "ok" | "catalog_only" | "unknown";
  members: SectorMemberEvidence[];
  summary: { total: number; with_bar: number; with_turnover: number; missing: number };
  gaps: string[];
  notes: string[];
}

export interface LatestPlan {
  plan: {
    target_date: string;
    variant: "baseline" | "formal";
    run_id: string;
    version_id: string;
    version_no: number;
    formal: boolean;
  } | null;
}
