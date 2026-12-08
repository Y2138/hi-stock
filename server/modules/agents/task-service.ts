// 04 · Agent 任务：可选多个已启用 Agent，按交易日执行；每个分支独立结果与尝试。
// 执行写 job_run + artifacts(agent_branches)，状态如实反映全部成功/部分成功/失败。
// 执行器由调用方显式注入；没有真实执行器就拒绝执行，不落任何结论。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { inServiceTransaction } from "../../db/transaction.js";
import { assertWorkbenchWriteAllowed } from "../workbench/write-guard.js";
import { resolveAgentVersion } from "./service.js";
import {
  failedVersionIds,
  readBranchArtifact,
  summarizeBranches,
  upsertBranchSlot,
  writeBranchArtifact,
  type AgentBranchArtifact,
  type AgentBranchSlot,
} from "./branches.js";

export interface AgentTaskExecutorInput {
  task: { id: string; code: string; name: string };
  date: string;
  agent: { id: string; version_id: string; version_no: number; model_id: string | null; tools: string[] };
}

export type AgentTaskExecutor = (input: AgentTaskExecutorInput) => Promise<unknown>;

/** 只认显式注入的真实执行器：缺执行器直接拒绝，绝不把编排样例当结论写库。 */
function requireExecutor(executor?: AgentTaskExecutor): AgentTaskExecutor {
  if (!executor) {
    throw new ApiError(409, "EXECUTOR_NOT_CONFIGURED", "该任务没有接入真实执行器：拒绝执行，也不写任何结论");
  }
  return executor;
}

export interface AgentTaskView {
  id: string;
  code: string;
  name: string;
  cron: string;
  enabled: boolean;
  agents: string[];
  run_ready: boolean;
  not_runnable: Array<{ agent_id: string; reasons: string[] }>;
}

function parseAgents(config: unknown): string[] {
  const raw = (config as { agents?: unknown } | null)?.agents;
  return Array.isArray(raw) ? raw.map(String) : [];
}

export async function listAgentTasks(db: pg.Pool): Promise<AgentTaskView[]> {
  const { rows } = await db.query<{ id: string; code: string; name: string; cron: string; enabled: boolean; config: unknown }>(
    `SELECT id::text, code, name, cron, enabled, config FROM job_definition
      WHERE config->>'pipeline' = 'agent_branches' ORDER BY lower(name)`,
  );
  const tasks: AgentTaskView[] = [];
  for (const row of rows) {
    const agents = parseAgents(row.config);
    const notRunnable: Array<{ agent_id: string; reasons: string[] }> = [];
    for (const agentId of agents) {
      const agent = await db.query<{ id: string; status: string }>(
        "SELECT id::text, status FROM agent WHERE id = $1::bigint",
        [agentId],
      );
      if (!agent.rows[0]) { notRunnable.push({ agent_id: agentId, reasons: ["Agent 不存在"] }); continue; }
      try {
        await resolveAgentVersion(db, agentId);
      } catch (error) {
        notRunnable.push({ agent_id: agentId, reasons: [(error as Error).message] });
      }
    }
    tasks.push({
      id: row.id, code: row.code, name: row.name, cron: row.cron, enabled: row.enabled, agents,
      run_ready: agents.length > 0 && notRunnable.length === 0, not_runnable: notRunnable,
    });
  }
  return tasks;
}

export async function getAgentTaskRun(db: pg.Pool, runId: string): Promise<{ run_id: string; status: string; date: string; artifacts: unknown }> {
  const { rows } = await db.query<{ run_id: string; status: string; date: string; artifacts: unknown }>(
    `SELECT id::text AS run_id, status, target_date::text AS date, artifacts FROM job_run WHERE id = $1::bigint`,
    [runId],
  );
  if (!rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
  return rows[0];
}

export async function createAgentTask(
  db: pg.Pool,
  input: { name: string; agents: string[]; cron?: string; enabled?: boolean },
): Promise<AgentTaskView> {
  await assertWorkbenchWriteAllowed(db, "settings");
  const name = input.name.trim();
  if (name.length < 1 || name.length > 60) throw new ApiError(400, "BAD_REQUEST", "任务名必须 1–60 字");
  const agents = [...new Set(input.agents.map(String))];
  if (agents.length === 0) throw new ApiError(400, "BAD_REQUEST", "至少选择一个 Agent");
  for (const agentId of agents) await resolveAgentVersion(db, agentId);
  const code = `agent_task_${Date.now().toString(36)}`;
  const inserted = await db.query<{ id: string }>(
    `INSERT INTO job_definition (code, name, cron, job_type, config, enabled, trading_day_only)
     VALUES ($1, $2, $3, 'analysis', $4::jsonb, $5, false) RETURNING id::text`,
    [code, name, input.cron?.trim() || "0 18 * * *", JSON.stringify({ pipeline: "agent_branches", agents }), input.enabled !== false],
  );
  const tasks = await listAgentTasks(db);
  const task = tasks.find((item) => item.id === inserted.rows[0]!.id);
  if (!task) throw new ApiError(500, "TASK_READ_FAILED", "任务创建后读取失败");
  return task;
}

export interface AgentTaskRunView {
  run_id: string;
  task_id: string;
  date: string;
  status: "queued" | "running" | "success" | "partial" | "failed";
  slots: AgentBranchSlot[];
  summary: ReturnType<typeof summarizeBranches>;
  reused: boolean;
}

async function insertRun(
  client: pg.PoolClient,
  taskId: string,
  date: string,
  artifacts: unknown[],
): Promise<string> {
  const inserted = await client.query<{ id: string }>(
    `INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, artifacts, data_gaps, log, started_at, created_at)
     VALUES ($1::bigint, $2::date, 'manual', 'running', 0, $3::jsonb, '[]'::jsonb, '', now(), now())
     RETURNING id::text`,
    [taskId, date, JSON.stringify(artifacts)],
  );
  return inserted.rows[0]!.id;
}

/**
 * 真实分槽写入：同一事务里 SELECT … FOR UPDATE 当前 run → 读 artifacts → 只替换本 Agent 槽 → 提交。
 * 两个分支并发完成时，后提交者会看到前者的槽，不会互相覆盖；同一 run 的其它 artifacts 原样保留。
 */
export async function writeBranchSlotLocked(
  db: pg.Pool,
  input: { run_id: string; business_key: string; slot: AgentBranchSlot },
): Promise<AgentBranchArtifact> {
  const client = await db.connect();
  try {
    await client.query("BEGIN");
    const current = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE",
      [input.run_id],
    );
    if (!current.rows[0]) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
    const artifact = readBranchArtifact(current.rows[0].artifacts, input.business_key);
    const next = upsertBranchSlot(artifact, input.slot);
    await client.query(
      "UPDATE job_run SET artifacts = $2::jsonb WHERE id = $1::bigint",
      [input.run_id, JSON.stringify(writeBranchArtifact(current.rows[0].artifacts, next))],
    );
    await client.query("COMMIT");
    return next;
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
}

function finalStatus(artifact: AgentBranchArtifact): "success" | "partial" | "failed" {
  const summary = summarizeBranches(artifact);
  if (summary.all_success) return "success";
  if (summary.success > 0) return "partial";
  return "failed";
}

/** 启动一次任务运行：同一任务同一交易日已有成功/运行中则复用（原子防重）。 */
export async function runAgentTask(
  db: pg.Pool,
  input: { task_id: string; date: string; executor?: AgentTaskExecutor; force?: boolean },
): Promise<AgentTaskRunView> {
  await assertWorkbenchWriteAllowed(db, "collect");
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(input.date)) throw new ApiError(400, "BAD_REQUEST", "date 必须是 YYYY-MM-DD");
  const executor = requireExecutor(input.executor);
  const taskRow = await db.query<{ id: string; code: string; name: string; config: unknown; enabled: boolean }>(
    "SELECT id::text, code, name, config, enabled FROM job_definition WHERE id = $1::bigint",
    [input.task_id],
  );
  const task = taskRow.rows[0];
  if (!task) throw new ApiError(404, "TASK_NOT_FOUND", "任务不存在");
  const agents = parseAgents(task.config);
  if (agents.length === 0) throw new ApiError(400, "BAD_REQUEST", "任务没有配置 Agent");
  // 运行前必须齐：任一 Agent 不可运行就整单拒绝，不静默换人。
  const resolved: Array<Awaited<ReturnType<typeof resolveAgentVersion>>> = [];
  for (const agentId of agents) {
    const version = await resolveAgentVersion(db, agentId);
    resolved.push(version);
  }

  const businessKey = `${task.code}:${input.date}`;

  // 第一步：原子防重 + 建运行（提交后再逐支写槽，避免长事务持有整条运行的锁）。
  const created = await inServiceTransaction(db, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6167686a, businessKey]);
    const existing = input.force ? null : await client.query<{ run_id: string; artifacts: unknown; status: string }>(
      `SELECT id::text AS run_id, artifacts, status FROM job_run
        WHERE job_id = $1::bigint AND target_date = $2::date AND status IN ('running','success','partial')
        ORDER BY id DESC LIMIT 1`,
      [task.id, input.date],
    );
    if (existing?.rows[0]) {
      const artifact = readBranchArtifact(existing.rows[0].artifacts, businessKey);
      return {
        reused: {
          run_id: existing.rows[0].run_id, task_id: task.id, date: input.date,
          status: existing.rows[0].status as AgentTaskRunView["status"],
          slots: Object.values(artifact.slots), summary: summarizeBranches(artifact), reused: true,
        },
      };
    }
    let artifact: AgentBranchArtifact = { kind: "agent_branches", business_key: businessKey, slots: {} };
    for (const version of resolved) {
      artifact = upsertBranchSlot(artifact, {
        agent_id: version.agent_id, agent_version_id: version.agent_version_id, version_no: version.version_no,
        status: "queued", attempts: 0, output: null, error: null,
        model: version.model_snapshot ?? null, updated_at: new Date().toISOString(),
      });
    }
    const runId = await insertRun(client, task.id, input.date, writeBranchArtifact([], artifact));
    return { reused: null, runId };
  });
  if (created.reused) return created.reused;

  // 第二步：逐支执行，每支完成都在自己的事务里锁行更新本槽。
  let artifact: AgentBranchArtifact = { kind: "agent_branches", business_key: businessKey, slots: {} };
  for (const version of resolved) {
    const started = Date.now();
    const base = {
      agent_id: version.agent_id, agent_version_id: version.agent_version_id,
      version_no: version.version_no, model: version.model_snapshot ?? null,
    };
    try {
      const output = await executor({
        task: { id: task.id, code: task.code, name: task.name },
        date: input.date,
        agent: {
          id: version.agent_id, version_id: version.agent_version_id, version_no: version.version_no,
          model_id: version.model_id, tools: version.tools,
        },
      });
      artifact = await writeBranchSlotLocked(db, {
        run_id: created.runId!,
        business_key: businessKey,
        slot: { ...base, status: "success", attempts: 1, output, error: null, updated_at: new Date().toISOString() },
      });
    } catch (error) {
      artifact = await writeBranchSlotLocked(db, {
        run_id: created.runId!,
        business_key: businessKey,
        slot: {
          ...base, status: "failed", attempts: 1, output: null,
          error: `分支失败：${(error as Error).message}（${Date.now() - started}ms）`,
          updated_at: new Date().toISOString(),
        },
      });
    }
  }

  const status = finalStatus(artifact);
  const summary = summarizeBranches(artifact);
  await db.query("UPDATE job_run SET status = $2, log = $3, finished_at = now() WHERE id = $1::bigint", [
    created.runId,
    status,
    `Agent 任务 ${task.name} ${input.date}：成功 ${summary.success}/${summary.total}，失败 ${summary.failed}`,
  ]);
  return {
    run_id: created.runId!, task_id: task.id, date: input.date, status,
    slots: Object.values(artifact.slots), summary, reused: false,
  };
}

/** 只重试失败分支：成功分支保持原产物与尝试次数不变。 */
export async function retryFailedBranches(
  db: pg.Pool,
  input: { run_id: string; executor?: AgentTaskExecutor },
): Promise<AgentTaskRunView> {
  await assertWorkbenchWriteAllowed(db, "collect");
  const executor = requireExecutor(input.executor);
  const run = await db.query<{ id: string; task_id: string; date: string; code: string; name: string; artifacts: unknown; status: string }>(
    `SELECT r.id::text, r.job_id::text AS task_id, r.target_date::text AS date,
            d.code, d.name, r.artifacts, r.status
       FROM job_run r JOIN job_definition d ON d.id = r.job_id
      WHERE r.id = $1::bigint`,
    [input.run_id],
  );
  const row = run.rows[0];
  if (!row) throw new ApiError(404, "RUN_NOT_FOUND", "运行不存在");
  const businessKey = `${row.code}:${row.date}`;
  const failed = failedVersionIds(readBranchArtifact(row.artifacts, businessKey));
  if (failed.length === 0) {
    const artifact = readBranchArtifact(row.artifacts, businessKey);
    return {
      run_id: row.id, task_id: row.task_id, date: row.date,
      status: row.status as AgentTaskRunView["status"],
      slots: Object.values(artifact.slots), summary: summarizeBranches(artifact), reused: true,
    };
  }
  return inServiceTransaction(db, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock($1::int, hashtext($2))", [0x6167686a, `retry:${row.id}`]);
    const fresh = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE", [row.id],
    );
    let artifact = readBranchArtifact(fresh.rows[0]!.artifacts, businessKey);
    for (const versionId of failedVersionIds(artifact)) {
      const slot = artifact.slots[versionId]!;
      const version = await resolveAgentVersion(client as unknown as pg.Pool, slot.agent_id);
      try {
        const output = await executor({
          task: { id: row.task_id, code: row.code, name: row.name }, date: row.date,
          agent: {
            id: version.agent_id, version_id: version.agent_version_id, version_no: version.version_no,
            model_id: version.model_id, tools: version.tools,
          },
        });
        artifact = upsertBranchSlot(artifact, {
          ...slot, status: "success", attempts: slot.attempts + 1, output, error: null,
          model: version.model_snapshot ?? slot.model ?? null,
          updated_at: new Date().toISOString(),
        });
      } catch (error) {
        artifact = upsertBranchSlot(artifact, {
          ...slot, status: "failed", attempts: slot.attempts + 1, output: null,
          error: `重试失败：${(error as Error).message}`, updated_at: new Date().toISOString(),
        });
      }
    }
    const status = finalStatus(artifact);
    const summary = summarizeBranches(artifact);
    // 保留同一 run 的其它 artifacts，只替换分成产物里的本 Agent 槽。
    await client.query("UPDATE job_run SET artifacts = $2::jsonb, status = $3, log = $4 WHERE id = $1::bigint", [
      row.id, JSON.stringify(writeBranchArtifact(fresh.rows[0]!.artifacts, artifact)), status,
      `重试失败分支后：成功 ${summary.success}/${summary.total}`,
    ]);
    return {
      run_id: row.id, task_id: row.task_id, date: row.date, status,
      slots: Object.values(artifact.slots), summary, reused: false,
    };
  });
}
