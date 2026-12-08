// 04 多 Agent 子结果分槽：同一次业务运行放一条 job_run，artifacts 以 agent_version_id 为稳定子键。
// 每个分支独立尝试与状态；更新只改自己的槽，成功分支不因另一支重试被覆盖。
export type BranchStatus = "queued" | "running" | "success" | "failed" | "skipped";

export interface AgentBranchSlot {
  agent_id: string;
  agent_version_id: string;
  version_no: number;
  status: BranchStatus;
  attempts: number;
  output: unknown;
  error: string | null;
  /** 运行实际使用的模型快照（不含密钥），来自不可变版本。 */
  model?: Record<string, unknown> | null;
  /** 该分支实际用到的公开来源（服务端按工具真实返回写入，回放不写）。 */
  web_evidence?: import("../workbench/web-evidence.js").WebEvidence | null;
  updated_at: string;
}

export interface AgentBranchArtifact {
  kind: "agent_branches";
  business_key: string;
  slots: Record<string, AgentBranchSlot>;
}

const KIND = "agent_branches";

export function readBranchArtifact(artifacts: unknown, businessKey: string): AgentBranchArtifact {
  const list = Array.isArray(artifacts) ? artifacts : [];
  const found = list.find(
    (item): item is AgentBranchArtifact =>
      typeof item === "object" && item !== null
      && (item as { kind?: unknown }).kind === KIND
      && (item as { business_key?: unknown }).business_key === businessKey,
  );
  return found ?? { kind: KIND, business_key: businessKey, slots: {} };
}

/** 只替换目标 agent_version 的槽，其余槽原样保留。 */
export function upsertBranchSlot(
  artifact: AgentBranchArtifact,
  slot: AgentBranchSlot,
): AgentBranchArtifact {
  return { ...artifact, slots: { ...artifact.slots, [slot.agent_version_id]: slot } };
}

export function writeBranchArtifact(artifacts: unknown, artifact: AgentBranchArtifact): unknown[] {
  const list = Array.isArray(artifacts) ? [...artifacts] : [];
  const index = list.findIndex(
    (item) => typeof item === "object" && item !== null
      && (item as { kind?: unknown }).kind === KIND
      && (item as { business_key?: unknown }).business_key === artifact.business_key,
  );
  if (index >= 0) list[index] = artifact;
  else list.push(artifact);
  return list;
}

export interface BranchSummary {
  total: number;
  success: number;
  failed: number;
  pending: number;
  partial: boolean;
  all_success: boolean;
}

/** 部分成功不能包装成全成功：至少一支成功且存在失败/未完成即为 partial。 */
export function summarizeBranches(artifact: AgentBranchArtifact): BranchSummary {
  const slots = Object.values(artifact.slots);
  const success = slots.filter((slot) => slot.status === "success").length;
  const failed = slots.filter((slot) => slot.status === "failed").length;
  const pending = slots.filter((slot) => slot.status === "queued" || slot.status === "running" || slot.status === "skipped").length;
  return {
    total: slots.length,
    success,
    failed,
    pending,
    partial: success > 0 && (failed > 0 || pending > 0),
    all_success: slots.length > 0 && success === slots.length,
  };
}

/** 重试只挑失败分支，成功分支不参与重跑。 */
export function failedVersionIds(artifact: AgentBranchArtifact): string[] {
  return Object.values(artifact.slots)
    .filter((slot) => slot.status === "failed")
    .map((slot) => slot.agent_version_id);
}
