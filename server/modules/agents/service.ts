// 02 · Agent 身份与不可变版本：身份稳定（名称/启停），版本不可变（提示词版本/模型/工具权限）。
// 运行只引用 agent_version.id；编辑生成新版本，旧运行不受影响；停用只改 agent.status。
import crypto from "node:crypto";
import { COPYABLE_PROMPT_TEMPLATES } from "./prompt-templates.js";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";

/** 内置工具目录：按领域能力命名，不含任何角色枚举；新增工具在此登记。 */
export const AGENT_TOOL_CATALOG: Array<{ key: string; label: string; domain: string }> = [
  { key: "market", label: "行情与日线", domain: "market" },
  { key: "indicator", label: "指标与均线", domain: "market" },
  { key: "board", label: "板块与成分", domain: "board" },
  { key: "financial", label: "财报", domain: "fundamental" },
  { key: "valuation", label: "估值", domain: "fundamental" },
  { key: "memory", label: "全局记忆", domain: "memory" },
  { key: "web_search", label: "网页检索", domain: "web" },
  { key: "web_fetch", label: "网页正文抓取", domain: "web" },
  // 结论提交是阶段能力：只有对应任务阶段允许，且必须在该 Agent 版本里显式授权。
  { key: "submit_market_news", label: "提交盘前消息", domain: "submit" },
  { key: "submit_market_commentary", label: "提交盘面解读", domain: "submit" },
  { key: "submit_market_conclusion", label: "提交大盘结论", domain: "submit" },
  { key: "submit_sector_selection", label: "提交板块结论", domain: "submit" },
];

const TOOL_KEYS = new Set(AGENT_TOOL_CATALOG.map((item) => item.key));

/**
 * 子 Agent 参考身份模板。系统主 Agent 是固定预置身份，不作为可复制模板出现，
 * 避免用户拿它新建出一个同名子身份（那是另一个身份，不是主 Agent）。
 * 正文来自源码常量，不再扫描 docs 目录。
 */
export function listPromptTemplates(): Array<{ key: string; name: string; content: string }> {
  return COPYABLE_PROMPT_TEMPLATES.map((template) => ({
    key: template.key,
    name: template.key.split("-").at(-1) ?? template.key,
    content: template.content.trim(),
  }));
}

export interface ModelOption {
  id: string;
  provider_name: string;
  model_key: string;
  name: string;
  context_window: number;
  max_tokens: number;
}

export async function listEnabledModels(db: pg.Pool): Promise<ModelOption[]> {
  const { rows } = await db.query<ModelOption & { context_window: number; max_tokens: number }>(
    `SELECT m.id::text, p.name AS provider_name, m.model_key, m.name, m.context_window, m.max_tokens
       FROM llm_model m JOIN llm_provider p ON p.id = m.provider_id
      WHERE m.enabled AND p.enabled ORDER BY lower(p.name), lower(m.name)`,
  );
  return rows;
}

function slugCode(name: string): string {
  const base = name.toLowerCase().replace(/[^a-z0-9]+/gu, "_").replace(/^_+|_+$/gu, "");
  return `agent_${(base || "role").slice(0, 40)}`;
}

export interface AgentVersionView {
  id: string;
  version_no: number;
  prompt_revision_id: string | null;
  prompt_code: string | null;
  prompt_revision_no: number | null;
  prompt_content: string | null;
  model_snapshot: Record<string, unknown> | null;
  model_id: string | null;
  model_key: string | null;
  tools: string[];
  change_summary: string | null;
  created_at: string;
}

export interface AgentView {
  id: string;
  name: string;
  status: "enabled" | "disabled";
  is_main: boolean;
  /** 系统预置身份键（文件名）；手工身份为空。按它而不是显示名识别预置。 */
  preset_key: string | null;
  created_at: string;
  updated_at: string;
  current: AgentVersionView | null;
  versions: AgentVersionView[];
  /** 运行前必须齐：启用 + 模型 + 提示词 + 至少一个工具。 */
  run_ready: boolean;
  not_runnable_reasons: string[];
  affected_tasks?: number;
}

interface VersionRow {
  id: string;
  version_no: number;
  prompt_revision_id: string | null;
  prompt_code: string | null;
  prompt_revision_no: number | null;
  prompt_content: string | null;
  model_id: string | null;
  model_key: string | null;
  tools: unknown;
  change_summary: string | null;
  created_at: string;
  model_snapshot: Record<string, unknown> | null;
}

function toVersion(row: VersionRow): AgentVersionView {
  const tools = Array.isArray(row.tools) ? (row.tools as unknown[]).map(String) : [];
  return { ...row, tools, model_snapshot: row.model_snapshot ?? null };
}

/** 建版本时抄一份非敏感模型配置：provider/model 标识、适配协议、上下文与输出上限。 */
async function buildModelSnapshot(
  client: pg.Pool | pg.PoolClient,
  modelId: string,
): Promise<Record<string, unknown>> {
  const { rows } = await client.query<{
    provider_key: string; provider_name: string; model_key: string; model_name: string;
    api_protocol: string; context_window: number; max_tokens: number;
  }>(
    `SELECT p.provider_key, p.name AS provider_name, m.model_key, m.name AS model_name,
            p.api_protocol, m.context_window, m.max_tokens
       FROM llm_model m JOIN llm_provider p ON p.id = m.provider_id
      WHERE m.id = $1::bigint`,
    [modelId],
  );
  const row = rows[0];
  if (!row) throw new ApiError(400, "REFERENCE_NOT_FOUND", "模型不存在");
  return {
    provider_key: row.provider_key,
    provider_name: row.provider_name,
    model_key: row.model_key,
    model_name: row.model_name,
    api_protocol: row.api_protocol,
    context_window: row.context_window,
    max_tokens: row.max_tokens,
    captured_at: new Date().toISOString(),
  };
}

function assertTools(tools: string[]): string[] {
  if (!Array.isArray(tools)) throw new ApiError(400, "BAD_REQUEST", "tools 必须是字符串数组");
  const unique = [...new Set(tools.map((item) => String(item).trim()).filter(Boolean))];
  const unknown = unique.filter((key) => !TOOL_KEYS.has(key));
  if (unknown.length > 0) {
    throw new ApiError(400, "UNKNOWN_TOOL", `未登记的工具：${unknown.join(",")}`);
  }
  return unique;
}

function assertName(name: string): string {
  const text = name.trim();
  if (text.length < 1 || text.length > 60) throw new ApiError(400, "BAD_REQUEST", "名称长度必须 1–60 字");
  return text;
}

const VERSION_COLUMNS = `
  v.id::text AS id,
  v.version_no,
  v.prompt_revision_id::text AS prompt_revision_id,
  p.code AS prompt_code,
  r.revision_no AS prompt_revision_no,
  r.content AS prompt_content,
  v.model_snapshot,
  v.model_id::text AS model_id,
  m.model_key AS model_key,
  v.tools,
  v.change_summary,
  v.created_at::text AS created_at`;

async function latestVersion(client: pg.Pool | pg.PoolClient, agentId: string): Promise<VersionRow | null> {
  const { rows } = await client.query<VersionRow>(
    `SELECT ${VERSION_COLUMNS}
       FROM agent_version v
       LEFT JOIN job_prompt_revision r ON r.id = v.prompt_revision_id
       LEFT JOIN job_prompt p ON p.id = r.prompt_id
       LEFT JOIN llm_model m ON m.id = v.model_id
      WHERE v.agent_id = $1::bigint
      ORDER BY v.version_no DESC LIMIT 1`,
    [agentId],
  );
  return rows[0] ?? null;
}

function readiness(agent: { status: string }, version: VersionRow | null): { run_ready: boolean; not_runnable_reasons: string[] } {
  const reasons: string[] = [];
  if (agent.status !== "enabled") reasons.push("身份已停用");
  if (!version) reasons.push("没有版本");
  else {
    if (!version.model_id) reasons.push("未绑定模型");
    if (!version.prompt_revision_id) reasons.push("未绑定提示词");
    const tools = Array.isArray(version.tools) ? version.tools : [];
    if (tools.length === 0) reasons.push("没有工具权限");
  }
  return { run_ready: reasons.length === 0, not_runnable_reasons: reasons };
}

async function affectedTaskCount(client: pg.Pool | pg.PoolClient, agentId: string): Promise<number> {
  const { rows } = await client.query<{ n: string }>(
    `SELECT count(*)::text AS n FROM job_definition
      WHERE enabled AND config->'agents' IS NOT NULL AND config->'agents' @> $1::jsonb`,
    [JSON.stringify([agentId])],
  );
  return Number(rows[0]?.n ?? 0);
}

export async function listAgents(db: pg.Pool): Promise<AgentView[]> {
  const { rows } = await db.query<{ id: string; name: string; status: "enabled" | "disabled"; is_main: boolean; preset_key: string | null; created_at: string; updated_at: string }>(
    `SELECT a.id::text, a.name, a.status, a.is_main, pr.preset_key, a.created_at::text, a.updated_at::text
       FROM agent a LEFT JOIN agent_preset pr ON pr.agent_id = a.id
      ORDER BY a.is_main DESC, lower(a.name)`,
  );
  const agents: AgentView[] = [];
  for (const row of rows) {
    const current = await latestVersion(db, row.id);
    agents.push({
      ...row,
      current: current ? toVersion(current) : null,
      versions: [],
      ...readiness(row, current),
      affected_tasks: await affectedTaskCount(db, row.id),
    });
  }
  return agents;
}

export async function getAgent(db: pg.Pool, agentId: string): Promise<AgentView> {
  const { rows } = await db.query<{ id: string; name: string; status: "enabled" | "disabled"; is_main: boolean; preset_key: string | null; created_at: string; updated_at: string }>(
    `SELECT a.id::text, a.name, a.status, a.is_main, pr.preset_key, a.created_at::text, a.updated_at::text
       FROM agent a LEFT JOIN agent_preset pr ON pr.agent_id = a.id
      WHERE a.id = $1::bigint`,
    [agentId],
  );
  const row = rows[0];
  if (!row) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
  const versions = await db.query<VersionRow>(
    `SELECT ${VERSION_COLUMNS}
       FROM agent_version v
       LEFT JOIN job_prompt_revision r ON r.id = v.prompt_revision_id
       LEFT JOIN job_prompt p ON p.id = r.prompt_id
       LEFT JOIN llm_model m ON m.id = v.model_id
      WHERE v.agent_id = $1::bigint
      ORDER BY v.version_no DESC`,
    [agentId],
  );
  const current = versions.rows[0] ?? null;
  return {
    ...row,
    current: current ? toVersion(current) : null,
    versions: versions.rows.map(toVersion),
    ...readiness(row, current),
    affected_tasks: await affectedTaskCount(db, row.id),
  };
}

/** 运行侧只认这个函数：固定到具体版本，停用身份不影响历史引用。 */
export async function resolveAgentVersion(
  db: pg.Pool,
  agentId: string,
): Promise<{
  agent_id: string; agent_version_id: string; version_no: number;
  model_id: string | null; prompt_revision_id: string | null; tools: string[];
  prompt_revision_no: number | null; prompt_content: string | null; model_snapshot: Record<string, unknown> | null;
}> {
  const agent = await db.query<{ id: string; status: string }>(
    "SELECT id::text, status FROM agent WHERE id = $1::bigint",
    [agentId],
  );
  const row = agent.rows[0];
  if (!row) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
  if (row.status !== "enabled") throw new ApiError(409, "AGENT_DISABLED", "Agent 已停用，不能参与新运行");
  const latest = await latestVersion(db, agentId);
  if (!latest) throw new ApiError(409, "AGENT_NO_VERSION", "Agent 没有可用版本");
  const tools = Array.isArray(latest.tools) ? (latest.tools as unknown[]).map(String) : [];
  const missing: string[] = [];
  if (!latest.model_id) missing.push("未绑定模型");
  if (!latest.prompt_revision_id) missing.push("未绑定提示词");
  if (tools.length === 0) missing.push("没有工具权限");
  // 草稿只能保存和查看：调度/执行入口在这里被拒，不静默用默认模型。
  if (missing.length > 0) {
    throw new ApiError(409, "AGENT_NOT_RUNNABLE", `该 Agent 未完整配置：${missing.join("、")}`);
  }
  return {
    agent_id: agentId,
    agent_version_id: latest.id,
    version_no: latest.version_no,
    model_id: latest.model_id,
    prompt_revision_id: latest.prompt_revision_id,
    tools,
    prompt_revision_no: latest.prompt_revision_no,
    prompt_content: latest.prompt_content ?? null,
    model_snapshot: latest.model_snapshot ?? null,
  };
}

/**
 * 提示词落库：正文非空时在 agent 自己的 job_prompt 上追加 revision（source='user'），
 * 与 Agent 版本同一事务；空正文时沿用请求里的 prompt_revision_id。
 */
async function resolvePromptRevision(
  client: pg.PoolClient,
  agentId: string,
  agentName: string | null,
  version: AgentVersionInput,
): Promise<string | null> {
  const content = (version.prompt_content ?? "").trim();
  if (content === "") return version.prompt_revision_id ?? null;
  const name = agentName ?? (await client.query<{ name: string }>("SELECT name FROM agent WHERE id = $1::bigint", [agentId])).rows[0]?.name ?? "Agent";
  const code = slugCode(name);
  const prompt = await client.query<{ id: string }>(
    `INSERT INTO job_prompt (code, name, status) VALUES ($1, $2, 'active')
     ON CONFLICT (code) DO UPDATE SET updated_at = now() RETURNING id::text`,
    [code, `${name} 提示词`],
  );
  const promptId = prompt.rows[0]!.id;
  const max = await client.query<{ n: number | null }>(
    "SELECT max(revision_no) AS n FROM job_prompt_revision WHERE prompt_id = $1::bigint",
    [promptId],
  );
  const revisionNo = Number(max.rows[0]?.n ?? 0) + 1;
  const sha = crypto.createHash("sha256").update(content).digest("hex");
  const revision = await client.query<{ id: string }>(
    `INSERT INTO job_prompt_revision (prompt_id, revision_no, content, sha256, source, change_summary)
     VALUES ($1::bigint, $2, $3, $4, 'user', $5) RETURNING id::text`,
    [promptId, revisionNo, content, sha, version.change_summary ?? null],
  );
  const revisionId = revision.rows[0]!.id;
  await client.query("UPDATE job_prompt SET current_revision_id = $1::bigint, updated_at = now() WHERE id = $2::bigint", [revisionId, promptId]);
  return revisionId;
}

/** 版本引用必须真实存在：提示词版本走 job_prompt_revision，模型须存在且启用。 */
async function assertReferences(client: pg.Pool | pg.PoolClient, input: AgentVersionInput): Promise<void> {
  if (input.prompt_revision_id) {
    const rev = await client.query<{ id: string }>(
      "SELECT id::text FROM job_prompt_revision WHERE id = $1::bigint",
      [input.prompt_revision_id],
    );
    if (!rev.rows[0]) throw new ApiError(400, "REFERENCE_NOT_FOUND", "提示词版本不存在");
  }
  if (input.model_id) {
    const model = await client.query<{ enabled: boolean }>(
      "SELECT enabled FROM llm_model WHERE id = $1::bigint",
      [input.model_id],
    );
    if (!model.rows[0]) throw new ApiError(400, "REFERENCE_NOT_FOUND", "模型不存在");
    if (!model.rows[0].enabled) throw new ApiError(400, "MODEL_DISABLED", "模型已停用，不能绑定到新版本");
  }
}

export interface AgentVersionInput {
  prompt_revision_id?: string | null;
  /** 直接编辑提示词正文：与版本在同一事务里生成 job_prompt/revision。 */
  prompt_content?: string | null;
  prompt_name?: string | null;
  model_id?: string | null;
  tools: string[];
  change_summary?: string | null;
}

export async function createAgent(
  db: pg.Pool,
  input: { name: string; version: AgentVersionInput },
): Promise<AgentView> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const name = assertName(input.name);
  const tools = assertTools(input.version.tools);
  return inServiceTransaction(db, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6167656e, `agent:${name.toLowerCase()}`]);
    const inserted = await client.query<{ id: string }>(
      "INSERT INTO agent (name) VALUES ($1) RETURNING id::text",
      [name],
    );
    const agentId = inserted.rows[0]!.id;
    const promptRevisionId = await resolvePromptRevision(client, agentId, name, input.version);
    await assertReferences(client, { ...input.version, prompt_revision_id: promptRevisionId });
    const snapshot = input.version.model_id ? await buildModelSnapshot(client, input.version.model_id) : null;
    await client.query(
      `INSERT INTO agent_version (agent_id, version_no, prompt_revision_id, model_id, tools, change_summary, model_snapshot)
       VALUES ($1::bigint, 1, $2::bigint, $3::bigint, $4::jsonb, $5, $6::jsonb)`,
      [agentId, promptRevisionId, input.version.model_id ?? null,
        JSON.stringify(tools), input.version.change_summary ?? null, snapshot ? JSON.stringify(snapshot) : null],
    );
    return getAgent(client as unknown as pg.Pool, agentId);
  });
}

/**
 * 只同步系统预置身份的显示名（PRD 短名），不碰版本、模型和用户自建身份；
 * 调用方必须先确认该身份仍是系统预置版本，避免覆盖用户改过的名字。
 */
export async function renamePresetAgent(
  db: pg.Pool | pg.PoolClient,
  input: { agent_id: string; name: string },
): Promise<void> {
  const name = assertName(input.name);
  await db.query("UPDATE agent SET name = $2, updated_at = now() WHERE id = $1::bigint", [input.agent_id, name]);
}

/** 编辑 = 追加新版本；必须带当前版本号，旧版本提交冲突，不改历史版本。 */export async function updateAgent(
  db: pg.Pool,
  input: { agent_id: string; expected_version_no: number; version: AgentVersionInput },
): Promise<AgentView> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const tools = assertTools(input.version.tools);
  return inServiceTransaction(db, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6167656e, `agent:${input.agent_id}`]);
    const exists = await client.query<{ id: string }>("SELECT id::text FROM agent WHERE id = $1::bigint", [input.agent_id]);
    if (!exists.rows[0]) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
    const latest = await latestVersion(client, input.agent_id);
    if (!latest) throw new ApiError(409, "AGENT_NO_VERSION", "Agent 没有可用版本");
    if (latest.version_no !== input.expected_version_no) {
      throw new ApiError(409, "REVISION_CONFLICT", `当前版本 v${latest.version_no}，与提交的 v${input.expected_version_no} 不一致`);
    }
    const promptRevisionId = await resolvePromptRevision(client, input.agent_id, null, input.version);
    await assertReferences(client, { ...input.version, prompt_revision_id: promptRevisionId });
    const snapshot = input.version.model_id ? await buildModelSnapshot(client, input.version.model_id) : null;
    await client.query(
      `INSERT INTO agent_version (agent_id, version_no, prompt_revision_id, model_id, tools, change_summary, model_snapshot)
       VALUES ($1::bigint, $2, $3::bigint, $4::bigint, $5::jsonb, $6, $7::jsonb)`,
      [input.agent_id, latest.version_no + 1, promptRevisionId,
        input.version.model_id ?? null, JSON.stringify(tools), input.version.change_summary ?? null,
        snapshot ? JSON.stringify(snapshot) : null],
    );
    await client.query("UPDATE agent SET updated_at = now() WHERE id = $1::bigint", [input.agent_id]);
    return getAgent(client as unknown as pg.Pool, input.agent_id);
  });
}

/**
 * 指派全局主 Agent：全库只能有一个，事务内清旧设新。
 * 只要求已启用且有版本：系统主 Agent 允许「模型待配置」，
 * 此时 mainAgentStatus.available=false、原因写明，下游标待复核而不是静默换人或借默认模型。
 */
export async function setMainAgent(db: pg.Pool, input: { agent_id: string; is_main: boolean }): Promise<AgentView> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const exists = await db.query<{ id: string; status: string }>(
    "SELECT id::text, status FROM agent WHERE id = $1::bigint", [input.agent_id]);
  if (!exists.rows[0]) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
  if (input.is_main) {
    if (exists.rows[0].status !== "enabled") throw new ApiError(409, "AGENT_DISABLED", "Agent 已停用，不能设为主 Agent");
    if (!(await latestVersion(db, input.agent_id))) throw new ApiError(409, "AGENT_NO_VERSION", "Agent 没有可用版本");
  }
  return inServiceTransaction(db, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6167656e, "agent:main"]);
    if (input.is_main) {
      // 部分唯一索引保证只会有一个主 Agent；先清再设，避免瞬时冲突。
      await client.query("UPDATE agent SET is_main = false, updated_at = now() WHERE is_main");
    }
    await client.query("UPDATE agent SET is_main = $2, updated_at = now() WHERE id = $1::bigint", [
      input.agent_id, input.is_main,
    ]);
    return getAgent(client as unknown as pg.Pool, input.agent_id);
  });
}

/** 主 Agent 当前状态：不可用时返回原因，关注复核应标「待复核」而不是换人。 */
export async function mainAgentStatus(db: pg.Pool): Promise<{
  agent: AgentView | null;
  available: boolean;
  reasons: string[];
}> {
  const { rows } = await db.query<{ id: string }>("SELECT id::text FROM agent WHERE is_main LIMIT 1");
  const id = rows[0]?.id;
  if (!id) return { agent: null, available: false, reasons: ["未指定全局主 Agent"] };
  const agent = await getAgent(db, id);
  const reasons = [...agent.not_runnable_reasons];
  return { agent, available: reasons.length === 0, reasons };
}

export async function setAgentStatus(
  db: pg.Pool,
  input: { agent_id: string; status: "enabled" | "disabled" },
): Promise<AgentView> {
  await assertWorkbenchWriteAllowed(db, "settings");
  if (input.status !== "enabled" && input.status !== "disabled") {
    throw new ApiError(400, "BAD_REQUEST", "status 必须是 enabled/disabled");
  }
  const updated = await db.query<{ id: string }>(
    "UPDATE agent SET status = $2, updated_at = now() WHERE id = $1::bigint RETURNING id::text",
    [input.agent_id, input.status],
  );
  if (!updated.rows[0]) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
  return getAgent(db, input.agent_id);
}
