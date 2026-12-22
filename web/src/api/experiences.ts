// 经验管理接口：已生效经验库、待审核提案队列、经验提炼 Agent 投喂。
// 口径见 specs/经验管理与Agent进化闭环/评审说明.md §4：
// 新接口在 /api/ops/experiences/*，旧 /api/ops/memory/* 与 /api/memory/* 继续可用作单条经验读取与状态变更。
import { apiClient, type ApiResult } from "./client";

/** 经验分类：与 agent_memory_artifact.applies_to.kind 一致。 */
export type ExperienceDomain = "market_sector" | "stock";

export type ExperienceStatus = "active" | "review_required" | "superseded" | "deprecated";

export const DOMAIN_OPTIONS: { value: ExperienceDomain; label: string }[] = [
  { value: "market_sector", label: "大盘/板块" },
  { value: "stock", label: "个股" },
];

export const DOMAIN_LABEL: Record<string, string> = Object.fromEntries(
  DOMAIN_OPTIONS.map((item) => [item.value, item.label]),
);

/** 归一化经验分类，兼容存量旧值（market/sector -> market_sector，pool/watch -> stock）。 */
export function normalizeExperienceDomain(value?: string | null): ExperienceDomain {
  const text = (value ?? "").trim().toLowerCase();
  if (
    text === "stock" || text === "pool" || text === "watch" ||
    text.includes("stock") || text.includes("pool") || text.includes("watch") ||
    text.includes("个股") || text.includes("标的池") || text.includes("盯盘") || text.includes("自选")
  ) {
    return "stock";
  }
  return "market_sector";
}

export function experienceDomain(item: Pick<Experience, "applies_to" | "category" | "scope">): ExperienceDomain {
  const kind = item.applies_to?.kind;
  if (kind && kind.trim()) return normalizeExperienceDomain(kind);
  if (item.category && item.category.trim()) return normalizeExperienceDomain(item.category);
  if (item.scope && item.scope.trim()) return normalizeExperienceDomain(item.scope);
  return "market_sector";
}

export function domainLabel(value?: string | null): string {
  return DOMAIN_LABEL[normalizeExperienceDomain(value)] ?? "大盘/板块";
}

export const STATUS_OPTIONS: { value: ExperienceStatus; label: string }[] = [
  { value: "active", label: "已生效" },
  { value: "review_required", label: "待复核" },
  { value: "superseded", label: "已被替代" },
  { value: "deprecated", label: "已停用" },
];

export const STATUS_LABEL: Record<string, string> = Object.fromEntries(
  STATUS_OPTIONS.map((item) => [item.value, item.label]),
);

/** 一条已生效 / 已归档经验。字段与 memoryView 对齐，applies_to 里带 kind 与 symbols。 */
export interface Experience {
  id: string;
  title: string;
  category: string;
  summary: string;
  content: string;
  tags: string[];
  scope: string;
  source_session_id: string | number | null;
  source_run_type: string | null;
  source_run_id: number | null;
  source_type?: string | null;
  source_label?: string | null;
  domain?: string;
  review_ref: string | null;
  refuted_by_ref: string | null;
  refutation_conflict: string | null;
  refutation_pending_ref: string | null;
  invalidation: string | null;
  applies_to: { kind?: string; symbols?: string[]; indices?: string[] };
  memory_version: number;
  evidence: string;
  status: ExperienceStatus;
  supersedes_id: string | null;
  last_verified_at: string;
  created_at: string;
  updated_at: string;
}

export type ProposalAction = "create" | "merge" | "conflict" | "verify";
export type ProposalStatus = "pending" | "approved" | "rejected";
export type ProposalResolution = "keep_both" | "replace" | "mark_review";

/** 提案操作类型：胶囊文案与语义色一起给出，页面按它渲染，不各自写一份。 */
export const ACTION_META: Record<ProposalAction, { label: string; tone: "ok" | "warn" | "bad" | "info" }> = {
  create: { label: "新增", tone: "ok" },
  merge: { label: "相似合并", tone: "info" },
  conflict: { label: "对立冲突", tone: "bad" },
  verify: { label: "正例验证", tone: "warn" },
};

/** verify 提案里的 verdict 区分正例确认与反例预警。 */
export function actionLabel(action: string, verdict?: string): string {
  if (action === "verify") {
    if (verdict === "refuted") return "反例预警";
    if (verdict === "confirmed") return "正例验证";
    return "待定验证";
  }
  return ACTION_META[action as ProposalAction]?.label ?? action;
}

export function actionTone(action: string, verdict?: string): "ok" | "warn" | "bad" | "info" {
  if (action === "verify") return verdict === "refuted" ? "bad" : "warn";
  return ACTION_META[action as ProposalAction]?.tone ?? "info";
}

export const RESOLUTION_OPTIONS: { value: ProposalResolution; label: string }[] = [
  { value: "keep_both", label: "保留原经验并新增条件化经验" },
  { value: "replace", label: "用新经验替换原经验" },
  { value: "mark_review", label: "仅标记原经验待复核" },
];

/** 提案里携带的目标经验快照：用于合并前后对比与冲突分歧展示。 */
export interface ProposalTargetMemory {
  id: number;
  title: string;
  summary: string;
  content: string;
  invalidation: string;
  domain: string;
  memory_version: number;
  status: string;
  last_verified_at: string;
}

export interface ExperienceProposal {
  id: number;
  run_id: number | null;
  source_type: string;
  source_label: string;
  target_date: string;
  action: ProposalAction;
  target_memory_id: number | null;
  domain: string;
  title: string;
  summary: string;
  content: string;
  invalidation: string;
  tags: string[];
  rationale: string;
  evidence: unknown[];
  verdict: string;
  status: ProposalStatus;
  decision_note: string;
  applied_memory_id: number | null;
  created_at: string;
  decided_at: string | null;
  /** 后端可选返回，缺失时前端按 target_memory_id 提示「原经验未随队列返回」。 */
  target_memory?: ProposalTargetMemory | null;
}

export interface DistillPayload {
  target_date?: string;
  source_label: string;
  domain?: string;
  symbols?: string[];
  viewpoint: string;
}

export interface DistillResult {
  run_id: number;
  job_code: string;
}

export interface ApprovePayload {
  title?: string;
  summary?: string;
  content?: string;
  invalidation?: string;
  domain?: string;
  resolution?: ProposalResolution;
  decision_note?: string;
}

function query(params: Record<string, string | undefined>): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    const text = (value ?? "").trim();
    if (text) search.set(key, text);
  }
  const text = search.toString();
  return text ? `?${text}` : "";
}

/**
 * 路段兼容：评审说明 §4 的新接口挂在 /api/ops/experiences/*。
 * 后端尚未挂载时（404 / 405），经验库读只退回现行 /api/memory 路由，
 * 保证页面此时仍能读到真实经验，而不是整页空态。
 */
async function getWithFallback<T>(primary: string, legacy?: string): Promise<ApiResult<T>> {
  const result = await apiClient.get<T>(primary);
  if (result.ok || !legacy || (result.status !== 404 && result.status !== 405)) return result;
  return apiClient.get<T>(legacy);
}

export interface ExperienceListResult {
  items: Experience[];
  domain_counts: Record<ExperienceDomain, number>;
  pending_proposals?: number;
}

/** GET /api/ops/experiences：已生效经验库，支持状态、分类与关键词，并返回分组统计。 */
export async function listExperiences(
  params: { status?: string; domain?: string; q?: string } = {},
): Promise<ApiResult<ExperienceListResult>> {
  const primarySearch = query({ status: params.status, domain: params.domain, q: params.q });
  const legacySearch = query({ status: params.status, q: params.q });
  const res = await getWithFallback<
    Experience[] | { items?: Experience[]; domain_counts?: Record<string, number>; pending_proposals?: number }
  >(
    `/api/ops/experiences${primarySearch}`,
    `/api/memory${legacySearch}`,
  );
  if (!res.ok) return res;
  const items = Array.isArray(res.data) ? res.data : (res.data?.items ?? []);
  const rawCounts = Array.isArray(res.data) ? undefined : res.data?.domain_counts;
  const counts: Record<ExperienceDomain, number> = {
    market_sector: rawCounts?.market_sector ?? 0,
    stock: rawCounts?.stock ?? 0,
  };
  if (!rawCounts) {
    for (const item of items) {
      counts[experienceDomain(item)]++;
    }
  }
  const pending = Array.isArray(res.data) ? undefined : res.data?.pending_proposals;
  return { ...res, data: { items, domain_counts: counts, pending_proposals: pending } };
}

/** POST /api/ops/experiences/distill：投喂盘面观点并触发经验提炼 Agent。 */
export function distillExperience(payload: DistillPayload): Promise<ApiResult<DistillResult>> {
  return apiClient.post<DistillResult>("/api/ops/experiences/distill", payload);
}

/** GET /api/ops/experiences/proposals：提案队列，默认待审。 */
export async function listProposals(params: { status?: string } = {}): Promise<ApiResult<ExperienceProposal[]>> {
  const res = await apiClient.get<ExperienceProposal[] | { items?: ExperienceProposal[] }>(
    `/api/ops/experiences/proposals${query(params)}`,
  );
  if (!res.ok) return res;
  const items = Array.isArray(res.data) ? res.data : (res.data?.items ?? []);
  return { ...res, data: items };
}

/** POST /api/ops/experiences/proposals/:id/approve：采纳生效，可带前端微调后的字段。 */
export function approveProposal(id: number, payload: ApprovePayload = {}): Promise<ApiResult<ExperienceProposal>> {
  return apiClient.post<ExperienceProposal>(`/api/ops/experiences/proposals/${id}/approve`, payload);
}

/** POST /api/ops/experiences/proposals/:id/reject：驳回并记录原因。 */
export function rejectProposal(id: number, decision_note?: string): Promise<ApiResult<ExperienceProposal>> {
  return apiClient.post<ExperienceProposal>(`/api/ops/experiences/proposals/${id}/reject`, {
    decision_note: decision_note ?? "",
  });
}

/** GET /api/ops/memory/:id：单条经验详情（旧接口保留，读完整证据）。 */
export function getMemoryDetail(id: string): Promise<ApiResult<Experience>> {
  return getWithFallback<Experience>(`/api/ops/memory/${encodeURIComponent(id)}`, `/api/memory/${encodeURIComponent(id)}`);
}

/** 单条经验状态变更：停用（deprecated）或恢复（active）。旧接口保留。 */
export function setExperienceStatus(
  id: string,
  status: ExperienceStatus,
  expectedUpdatedAt?: string,
): Promise<ApiResult<Experience>> {
  const body = { status, ...(expectedUpdatedAt ? { expected_updated_at: expectedUpdatedAt } : {}) };
  return apiClient
    .post<Experience>(`/api/ops/memory/${encodeURIComponent(id)}/status`, body)
    .then((result) => (result.ok || result.status !== 404
      ? result
      : apiClient.post<Experience>(`/api/memory/${encodeURIComponent(id)}/status`, body)));
}

/** 单条经验编辑：标题、摘要、正文、失效条件与领域。旧接口保留。 */
export function updateExperience(
  id: string,
  payload: { title?: string; summary?: string; content?: string; invalidation?: string; domain?: string },
): Promise<ApiResult<Experience>> {
  return apiClient
    .patch<Experience>(`/api/ops/memory/${encodeURIComponent(id)}`, payload)
    .then((result) => (result.ok || result.status !== 404
      ? result
      : apiClient.patch<Experience>(`/api/memory/${encodeURIComponent(id)}`, payload)));
}
