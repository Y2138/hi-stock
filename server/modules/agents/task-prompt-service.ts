// 子 Agent 的任务流程：默认继承任务级工作流，可按 Agent 单独指定版本。
// 版本正文仍存 job_prompt_revision；本模块只负责「哪个 Agent 在哪个任务上用哪个 prompt」，
// 以及继承/覆盖的读写与并发校验。入队按分支冻结有效修订，编辑不影响历史与被冻结的运行。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import { ApiError } from "../../http/router.js";
import { findScheduledTask } from "../../scheduler/task-catalog.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";

export interface TaskPromptVersion {
  revision_id: string;
  revision_no: number;
  sha256: string;
  change_summary: string | null;
  created_at: string;
  content: string;
}

export interface AgentTaskPromptView {
  agent_id: string;
  agent_name: string;
  task_code: string;
  task_name: string;
  /** effective：页面直接渲染与编辑的那一版；inherit 表示沿用任务级工作流。 */
  effective: {
    source: "inherit" | "agent";
    /** 并发令牌：CAS 用它，不用修订号（继承基线与本 Agent 覆盖都可能是 1）。 */
    version_token: string;
    prompt_id: string;
    revision_id: string;
    revision_no: number;
    sha256: string;
    content: string;
    updated_at: string | null;
    inherited_from: { prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string } | null;
  };
  /** 本 Agent 自定义的历史版本（新→旧）；继承时为空数组。 */
  versions: TaskPromptVersion[];
  boundaries: { tools: "server"; evidence: "server"; note: string };
}

const TASK_CODE_RE = /^[a-z][a-z0-9_]{0,62}$/u;

function sha256(text: string): string {
  return crypto.createHash("sha256").update(text).digest("hex");
}

/** 并发令牌：来源 + 有效修订 id。继承和覆盖都可能是修订号 1，所以不能只比序号。 */
export function versionToken(source: "inherit" | "agent", revisionId: string): string {
  return `${source}:${revisionId}`;
}

async function assertAgent(db: Pick<pg.Pool, "query">, agentId: string): Promise<{ id: string; name: string }> {
  if (!/^\d+$/u.test(agentId)) throw new ApiError(400, "BAD_REQUEST", "agent id 必须是数字");
  const { rows } = await db.query<{ id: string; name: string }>(
    "SELECT id::text, name FROM agent WHERE id = $1::bigint", [agentId]);
  const row = rows[0];
  if (!row) throw new ApiError(404, "AGENT_NOT_FOUND", "Agent 不存在");
  return row;
}

/** 任务级工作流：job_definition.prompt_id 的当前修订，作为继承基线。 */
export async function taskWorkflow(
  db: Pick<pg.Pool, "query">,
  taskCode: string,
): Promise<{ prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string } | null> {
  const { rows } = await db.query<{
    prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string;
  }>(
    `SELECT p.id::text AS prompt_id, r.id::text AS revision_id, r.revision_no, r.sha256, r.content
       FROM job_definition d
       JOIN job_prompt p ON p.id = d.prompt_id
       JOIN job_prompt_revision r ON r.id = p.current_revision_id AND r.prompt_id = p.id
      WHERE d.code = $1`,
    [taskCode],
  );
  return rows[0] ?? null;
}

export async function getAgentTaskPrompt(
  db: Pick<pg.Pool, "query">,
  input: { agentId: string; taskCode: string },
): Promise<AgentTaskPromptView> {
  const taskCode = input.taskCode.trim();
  if (!TASK_CODE_RE.test(taskCode)) throw new ApiError(400, "BAD_REQUEST", "taskCode 非法");
  const spec = findScheduledTask(taskCode);
  const agent = await assertAgent(db, input.agentId);
  const base = await taskWorkflow(db, taskCode);
  const override = await db.query<{ prompt_id: string }>(
    "SELECT prompt_id::text FROM agent_task_prompt WHERE agent_id = $1::bigint AND task_code = $2",
    [agent.id, taskCode],
  );
  const promptId = override.rows[0]?.prompt_id;

  const versions: TaskPromptVersion[] = promptId
    ? (await db.query<TaskPromptVersion>(
      `SELECT r.id::text AS revision_id, r.revision_no, r.sha256,
              r.change_summary, r.created_at::text, r.content
         FROM job_prompt_revision r
        WHERE r.prompt_id = $1::bigint
        ORDER BY r.revision_no DESC`,
      [promptId],
    )).rows
    : [];

  if (!promptId || versions.length === 0) {
    if (!base) throw new ApiError(409, "TASK_WORKFLOW_MISSING", `任务 ${taskCode} 没有可继承的工作流版本`);
    return {
      agent_id: agent.id,
      agent_name: agent.name,
      task_code: taskCode,
      task_name: spec?.name ?? taskCode,
      effective: {
        source: "inherit", version_token: versionToken("inherit", base.revision_id),
        prompt_id: base.prompt_id, revision_id: base.revision_id,
        revision_no: base.revision_no, sha256: base.sha256, content: base.content,
        updated_at: null,
        inherited_from: base,
      },
      versions: [],
      boundaries: {
        tools: "server", evidence: "server",
        note: "工具授权与证据校验在服务端，流程正文不能放宽；保存只影响该 Agent 后续入队的运行。",
      },
    };
  }

  const current = versions[0]!;
  return {
    agent_id: agent.id,
    agent_name: agent.name,
    task_code: taskCode,
    task_name: spec?.name ?? taskCode,
    effective: {
      source: "agent", version_token: versionToken("agent", current.revision_id),
      prompt_id: promptId, revision_id: current.revision_id,
      revision_no: current.revision_no, sha256: current.sha256, content: current.content,
      updated_at: current.created_at, inherited_from: base,
    },
    versions,
    boundaries: {
      tools: "server", evidence: "server",
      note: "工具授权与证据校验在服务端，流程正文不能放宽；保存只影响该 Agent 后续入队的运行。",
    },
  };
}

export interface SetAgentTaskPromptInput {
  agentId: string;
  taskCode: string;
  mode: "custom" | "reset_inherit";
  /** 客户端看到的有效版本 id：继承与覆盖都可能是修订号 1，所以并发用 id 而不是序号。 */
  expected_revision_id: string;
  content?: string;
  change_summary?: string;
}

/** 保存本 Agent 的任务流程：custom 追加新版本；reset_inherit 删除覆盖回到任务级工作流。 */
export async function setAgentTaskPrompt(
  db: pg.Pool,
  input: SetAgentTaskPromptInput,
): Promise<AgentTaskPromptView> {
  const taskCode = input.taskCode.trim();
  if (!TASK_CODE_RE.test(taskCode)) throw new ApiError(400, "BAD_REQUEST", "taskCode 非法");
  if (!/^(?:inherit|agent):\d+$/u.test(input.expected_revision_id ?? "")) {
    throw new ApiError(400, "BAD_REQUEST", "expected_revision_id 必须是 inherit:<id> 或 agent:<id> 形式的版本令牌");
  }
  const agent = await assertAgent(db, input.agentId);
  // 改流程属于设置类写入：只读实例直接拒绝，和角色说明/版本编辑同一道门。
  await assertWorkbenchWriteAllowed(db, "settings");
  await inServiceTransaction(db, async (client) => {
    // 同一 Agent 同一任务的保存串行化：并发首次保存不能各自建一版 v1。
    await client.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [`agent_task_prompt:${agent.id}:${taskCode}`]);
    const override = await client.query<{ prompt_id: string }>(
      "SELECT prompt_id::text FROM agent_task_prompt WHERE agent_id = $1::bigint AND task_code = $2",
      [agent.id, taskCode],
    );
    const promptId = override.rows[0]?.prompt_id;

    if (input.mode === "reset_inherit") {
      const base = await taskWorkflow(client as unknown as Pick<pg.Pool, "query">, taskCode);
      const currentId = promptId
        ? ((await client.query<{ id: string; revision_no: number }>(
          `SELECT r.id::text, r.revision_no FROM job_prompt_revision r
            WHERE r.prompt_id = $1::bigint ORDER BY r.revision_no DESC LIMIT 1`, [promptId])).rows[0])
        : undefined;
      const currentToken = currentId ? versionToken("agent", currentId.id) : versionToken("inherit", base?.revision_id ?? "");
      if (currentToken !== input.expected_revision_id) {
        throw new ApiError(409, "AGENT_PROMPT_CONFLICT", "版本已被改动，请刷新后再保存", {
          current_revision_id: currentId ? versionToken("agent", currentId.id) : versionToken("inherit", base?.revision_id ?? ""),
          current_revision_no: currentId?.revision_no ?? base?.revision_no ?? 0,
          current_source: currentId ? "agent" : "inherit",
        } as never);
      }
      await client.query(
        "DELETE FROM agent_task_prompt WHERE agent_id = $1::bigint AND task_code = $2",
        [agent.id, taskCode],
      );
      return;
    }

    const content = (input.content ?? "").trim();
    if (content === "") throw new ApiError(400, "BAD_REQUEST", "流程正文不能为空");
    if (content.length > 40_000) throw new ApiError(400, "BAD_REQUEST", "流程正文过长");
    const base = await taskWorkflow(client as unknown as Pick<pg.Pool, "query">, taskCode);
    const currentRow = promptId
      ? ((await client.query<{ id: string; revision_no: number }>(
        `SELECT r.id::text, r.revision_no FROM job_prompt_revision r
          WHERE r.prompt_id = $1::bigint ORDER BY r.revision_no DESC LIMIT 1`, [promptId])).rows[0])
      : undefined;
    // 首次覆盖要与继承基线的"这一版"对齐；已有覆盖要与自己的当前版本对齐。
    // 只用修订号会误判（继承与覆盖都可能是 1），所以比的是有效 revision id。
    const currentToken = currentRow ? versionToken("agent", currentRow.id) : versionToken("inherit", base?.revision_id ?? "");
    if (currentToken !== input.expected_revision_id) {
      throw new ApiError(409, "AGENT_PROMPT_CONFLICT", "版本已被改动，请刷新后再保存", {
        current_revision_id: currentToken,
        current_revision_no: currentRow?.revision_no ?? base?.revision_no ?? 0,
        current_source: currentRow ? "agent" : "inherit",
      } as never);
    }

    const promptCode = `agent_${agent.id}_${taskCode}`.slice(0, 60);
    let targetPromptId = promptId;
    if (!targetPromptId) {
      // reset_inherit 只删关联、不删历史：同一 code 的 prompt 还在，
      // 重新自定义必须复用它并从它的最大修订号续编，否则会拿 v1 撞唯一约束。
      const created = await client.query<{ id: string }>(
        `INSERT INTO job_prompt (code, name, status)
         VALUES ($1, $2, 'active')
         ON CONFLICT (code) DO UPDATE SET updated_at = now()
         RETURNING id::text`,
        [promptCode, `${agent.name} · ${taskCode}`],
      );
      targetPromptId = created.rows[0]!.id;
      await client.query(
        `INSERT INTO agent_task_prompt (agent_id, task_code, prompt_id)
         VALUES ($1::bigint, $2, $3::bigint)
         ON CONFLICT (agent_id, task_code) DO UPDATE SET prompt_id = EXCLUDED.prompt_id, updated_at = now()`,
        [agent.id, taskCode, targetPromptId],
      );
    }
    const revisionNo = Number((await client.query<{ n: number }>(
      "SELECT max(revision_no) AS n FROM job_prompt_revision WHERE prompt_id = $1::bigint", [targetPromptId])).rows[0]?.n ?? 0) + 1;
    const revision = await client.query<{ id: string }>(
      `INSERT INTO job_prompt_revision (prompt_id, revision_no, content, sha256, source, change_summary)
       VALUES ($1::bigint, $2, $3, $4, 'user', $5)
       RETURNING id::text`,
      [targetPromptId, revisionNo, content, sha256(content), input.change_summary?.trim() || null],
    );
    await client.query(
      "UPDATE job_prompt SET current_revision_id = $1::bigint, updated_at = now() WHERE id = $2::bigint",
      [revision.rows[0]!.id, targetPromptId],
    );
  });
  return getAgentTaskPrompt(db, { agentId: agent.id, taskCode });
}

/** 入队时用的有效流程修订：本 Agent 有覆盖就用覆盖的当前版本，否则返回 null 表示继承任务级。 */
export async function effectiveTaskPromptRevision(
  db: Pick<pg.Pool, "query">,
  input: { agentId: string; taskCode: string },
): Promise<{ prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string } | null> {
  const { rows } = await db.query<{
    prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string;
  }>(
    `SELECT p.id::text AS prompt_id, r.id::text AS revision_id, r.revision_no, r.sha256, r.content
       FROM agent_task_prompt atp
       JOIN job_prompt p ON p.id = atp.prompt_id
       JOIN job_prompt_revision r ON r.id = p.current_revision_id
      WHERE atp.agent_id = $1::bigint AND atp.task_code = $2`,
    [input.agentId, input.taskCode],
  );
  return rows[0] ?? null;
}
