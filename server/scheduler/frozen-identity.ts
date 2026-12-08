// 冻结身份读取：执行/重试一律按运行快照里的 agent_version_id 取版本、提示词与非密钥模型参数，
// 不再解析当前绑定；改绑、改提示词只影响之后的运行。
import type pg from "pg";
import crypto from "node:crypto";
import { ApiError } from "../http/router.js";

export interface FrozenBranchIdentity {
  branch_id: string;
  agent_id: string;
  agent_version_id: string;
  version_no: number;
  prompt_revision_id: string | null;
  prompt_content: string | null;
  /** 本分支冻结的任务流程正文：有覆盖就是覆盖版本，否则是任务级版本；旧快照为空时由调用方回退。 */
  workflow_content: string | null;
  workflow_sha256: string | null;
  workflow_source: "inherit" | "agent" | null;
  prompt_sha256: string | null;
  model_id: string | null;
  model_snapshot: Record<string, unknown> | null;
  /** 本分支冻结的工具（任务阶段允许 ∩ Agent 授权）。 */
  tools: string[];
}

interface SnapshotAgent {
  branch_id: string;
  agent_id: string;
  agent_version_id: string;
  version_no: number;
  model_id: string | null;
  prompt_sha256: string | null;
  /** 每分支冻结的任务流程修订；旧快照没有该字段时按任务级 workflow 回退。 */
  workflow_revision_id?: string | null;
  workflow_sha256?: string | null;
  workflow_source?: "inherit" | "agent" | null;
  tools: string[];
}

/** 读取某次运行的快照；没有快照说明是旧运行，拒绝按“当前配置”猜。 */
export async function readRunSnapshot(db: Pick<pg.Pool, "query">, runId: string): Promise<{
  schema: string;
  sector_submission_protocol?: string;
  /** 显式重跑：产物另存一版，不覆盖当天唯一正式版。 */
  rerun?: boolean;
  side_effect_policy?: "none" | "full";
  target_date: string;
  cutoff_at: string;
  facts_refs: string[];
  /** 证据 → 可得时点；成员校验用，不再按日期/编号上界放行。 */
  ref_times: Record<string, string>;
  /** 目标日的下一开市日：板块介入目标日按这个校验。 */
  for_date: string | null;
  /** 入队时冻结的板块成分归属。 */
  board_members: Record<string, string[]>;
  agents: SnapshotAgent[];
}> {
  const row = await db.query<{
    run_snapshot: Record<string, unknown>; target_date: string; side_effect_policy?: "none" | "full";
  }>(
    "SELECT run_snapshot, target_date::text AS target_date, side_effect_policy FROM job_run WHERE id = $1::bigint", [runId]);
  const snapshot = row.rows[0];
  if (!snapshot) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
  const data = snapshot.run_snapshot as {
    schema?: string;
    sector_submission_protocol?: string;
    rerun?: boolean;
    agents?: SnapshotAgent[];
    facts?: {
      target_date?: string; cutoff_at?: string; refs?: string[]; ref_times?: Record<string, string>;
      for_date?: string | null; bar_max_date?: string; news_max_id?: string | null;
      board_members?: Record<string, string[]>;
    };
  };
  if (!data?.schema || !Array.isArray(data.agents)) {
    throw new ApiError(409, "RUN_SNAPSHOT_MISSING", "本次运行没有冻结快照，拒绝按当前配置执行");
  }
  return {
    schema: data.schema,
    sector_submission_protocol: data.sector_submission_protocol,
    rerun: data.rerun,
    side_effect_policy: snapshot.side_effect_policy,
    target_date: data.facts?.target_date ?? snapshot.target_date,
    cutoff_at: data.facts?.cutoff_at ?? "",
    facts_refs: data.facts?.refs ?? [],
    ref_times: data.facts?.ref_times ?? {},
    for_date: data.facts?.for_date ?? null,
    board_members: data.facts?.board_members ?? {},
    agents: data.agents,
  };
}

/**
 * 按分支取冻结身份：读 agent_version 的提示词版本与非密钥模型参数，并核对摘要。
 * 摘要对不上说明快照被改写或提示词被替换，直接拒绝执行。
 */
export async function loadFrozenBranch(
  db: Pick<pg.Pool, "query">,
  input: { runId: string; branchId: string },
): Promise<FrozenBranchIdentity> {
  const snapshot = await readRunSnapshot(db, input.runId);
  const branch = snapshot.agents.find((agent) => agent.branch_id === input.branchId)
    ?? snapshot.agents.find((agent) => agent.agent_id === input.branchId);
  if (!branch) throw new ApiError(404, "BRANCH_NOT_FROZEN", `本次运行没有分支 ${input.branchId} 的冻结身份`);

  const version = await db.query<{
    prompt_revision_id: string | null; content: string | null; model_id: string | null;
    model_snapshot: Record<string, unknown> | null; tools: unknown;
  }>(
    `SELECT v.prompt_revision_id::text AS prompt_revision_id, r.content, v.model_id::text AS model_id,
            v.model_snapshot, v.tools
       FROM agent_version v LEFT JOIN job_prompt_revision r ON r.id = v.prompt_revision_id
      WHERE v.id = $1::bigint`,
    [branch.agent_version_id],
  );
  const row = version.rows[0];
  if (!row) throw new ApiError(409, "FROZEN_VERSION_MISSING", `冻结的 Agent 版本 ${branch.agent_version_id} 已不存在`);
  const content = row.content ?? null;
  const digest = content === null ? null : crypto.createHash("sha256").update(content).digest("hex");
  if (branch.prompt_sha256 && digest && branch.prompt_sha256 !== digest) {
    throw new ApiError(409, "FROZEN_PROMPT_MISMATCH", "冻结提示词摘要与版本内容不一致，拒绝执行");
  }
  const versionTools = Array.isArray(row.tools) ? (row.tools as unknown[]).map(String) : [];
  // 按快照里该分支冻结的流程修订回读正文；旧快照没有这个字段就返回空，由执行器回退到任务级版本。
  let workflowContent: string | null = null;
  if (branch.workflow_revision_id) {
    const revision = await db.query<{ content: string; sha256: string }>(
      "SELECT content, sha256 FROM job_prompt_revision WHERE id = $1::bigint",
      [branch.workflow_revision_id],
    );
    const flow = revision.rows[0];
    if (!flow) throw new ApiError(409, "FROZEN_WORKFLOW_MISSING", `冻结的流程版本 ${branch.workflow_revision_id} 已不存在`);
    if (branch.workflow_sha256 && flow.sha256 !== branch.workflow_sha256) {
      throw new ApiError(409, "FROZEN_WORKFLOW_MISMATCH", "冻结流程摘要与版本内容不一致，拒绝执行");
    }
    workflowContent = flow.content;
  }
  return {
    branch_id: branch.branch_id,
    agent_id: branch.agent_id,
    agent_version_id: branch.agent_version_id,
    version_no: branch.version_no,
    prompt_revision_id: row.prompt_revision_id,
    prompt_content: content,
    prompt_sha256: digest,
    workflow_content: workflowContent,
    workflow_sha256: branch.workflow_sha256 ?? null,
    workflow_source: branch.workflow_source ?? null,
    model_id: row.model_id,
    model_snapshot: row.model_snapshot ?? null,
    // 授权取「快照里冻结的工具 ∩ 版本当前工具」，任一侧收紧都会生效
    tools: branch.tools.filter((tool) => versionTools.includes(tool)),
  };
}

/** 分支授权：当前阶段允许的工具 ∩ 该分支冻结的工具；借用别的分支一律拒绝。 */
export function assertBranchTool(identity: FrozenBranchIdentity, tool: string, stageTools: readonly string[]): void {
  if (!stageTools.includes(tool)) {
    throw new ApiError(403, "TOOL_NOT_ALLOWED_IN_STAGE", `阶段不允许调用 ${tool}`);
  }
  if (!identity.tools.includes(tool)) {
    throw new ApiError(403, "TOOL_NOT_GRANTED_FOR_BRANCH", `分支 ${identity.branch_id} 没有 ${tool} 的授权`);
  }
}
