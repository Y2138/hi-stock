// 补授「提交结论」能力：不修改已有不可变版本，只给现有身份追加一条带审计说明的新版本。
// 规则（最小权限）：系统主 Agent 只授 submit_market_conclusion；被板块任务绑定的子 Agent 只授
// submit_sector_selection；两池复核与自选研究照旧不授；其余身份只提示，不擅自授权。
//
// 用法：
//   DATABASE_URL=… npx tsx scripts/grant-submit-tools.ts           # 只检查并列出将要做什么
//   DATABASE_URL=… npx tsx scripts/grant-submit-tools.ts --apply   # 真的追加新版本
import pg from "pg";
import { updateAgent, resolveAgentVersion } from "../server/modules/agents/service.js";
import { SECTOR_TASK_CODE } from "../server/modules/workbench/task-codes.js";

// 盘后双段：主 Agent 要同时持有盘面解读和逐指数预期两把工具
const MAIN_TOOLS = ["submit_market_commentary", "submit_market_conclusion"] as const;
const MAIN_TOOL = "submit_market_conclusion";
const SECTOR_TOOL = "submit_sector_selection";

export interface GrantPlan {
  agent_id: string;
  name: string;
  is_main: boolean;
  version_no: number;
  current_tools: string[];
  add: string[];
  reason: string;
  /** 该身份当前最新版本冻结的模型参数与现库模型配置是否一致；不一致就不能借补授顺手改参数。 */
  model_snapshot_matches: boolean;
  model_snapshot_diff: string[];
  /** 会因追加新版本而转主 Agent 复核的活跃来源数（不改归属规则，只提前列出影响）。 */
  affected_sources: number;
}

/** 只比非密钥字段：模型与厂商标识、协议、上下文窗口、输出上限。 */
const MODEL_FIELDS = ["provider_key", "provider_name", "model_key", "model_name", "api_protocol", "context_window", "max_tokens"] as const;

async function modelSnapshotDiff(
  pool: pg.Pool,
  agentId: string,
): Promise<{ matches: boolean; diff: string[] }> {
  const row = (await pool.query<{
    model_id: string | null; model_snapshot: Record<string, unknown> | null;
  }>(`SELECT model_id::text, model_snapshot FROM agent_version
        WHERE agent_id = $1::bigint ORDER BY version_no DESC LIMIT 1`, [agentId])).rows[0];
  if (!row?.model_id) return { matches: true, diff: [] };
  const current = (await pool.query<Record<string, unknown>>(
    `SELECT p.provider_key, p.name AS provider_name, m.model_key, m.name AS model_name,
            p.api_protocol, m.context_window, m.max_tokens
       FROM llm_model m JOIN llm_provider p ON p.id = m.provider_id
      WHERE m.id = $1::bigint`, [row.model_id])).rows[0];
  if (!current) return { matches: false, diff: ["模型已不存在"] };
  const frozen = row.model_snapshot ?? {};
  const diff = MODEL_FIELDS
    .filter((field) => String(frozen[field] ?? "") !== String(current[field] ?? ""))
    .map((field) => `${field}: 冻结 ${String(frozen[field] ?? "—")} → 现库 ${String(current[field] ?? "—")}`);
  return { matches: diff.length === 0, diff };
}

/** 追加新版本会让仍活跃的来源转主 Agent：这里只统计影响，不改归属规则、不执行。 */
async function affectedSources(pool: pg.Pool, agentId: string): Promise<number> {
  const { rows } = await pool.query<{ n: string }>(
    `SELECT count(*)::text AS n FROM workbench_pool_entry e
      WHERE e.agent_id = $1::bigint AND e.status = 'active'
        AND (e.review_owner IS NULL OR e.review_owner = 'source_agent')`, [agentId]);
  return Number(rows[0]?.n ?? 0);
}

async function sectorBoundAgents(pool: pg.Pool): Promise<Set<string>> {
  const rows = await pool.query<{ config: Record<string, unknown> | null }>(
    "SELECT config FROM job_definition WHERE code = $1", [SECTOR_TASK_CODE]);
  const ids = new Set<string>();
  for (const row of rows.rows) {
    const agents = Array.isArray(row.config?.agents) ? (row.config!.agents as unknown[]).map(String) : [];
    for (const id of agents) if (id) ids.add(id);
  }
  return ids;
}

/** 只读计划：谁能授什么、为什么；不写库。 */
export async function planGrants(pool: pg.Pool): Promise<GrantPlan[]> {
  const bound = await sectorBoundAgents(pool);
  const agents = await pool.query<{ id: string; name: string; is_main: boolean; status: string }>(
    "SELECT id::text, name, is_main, status FROM agent ORDER BY is_main DESC, id");
  const plans: GrantPlan[] = [];
  for (const agent of agents.rows) {
    if (agent.status !== "enabled") continue;
    const version = await resolveAgentVersion(pool, agent.id);
    const tools = version.tools ?? [];
    if (agent.is_main) {
      const missing = MAIN_TOOLS.filter((tool) => !tools.includes(tool));
      if (missing.length === 0) continue;
      const snapshot = await modelSnapshotDiff(pool, agent.id);
      plans.push({
        agent_id: agent.id, name: agent.name, is_main: true, version_no: version.version_no,
        current_tools: tools, add: missing, reason: "系统主 Agent 负责盘面解读与大盘结论",
        model_snapshot_matches: snapshot.matches, model_snapshot_diff: snapshot.diff,
        affected_sources: 0,
      });
      continue;
    }
    if (!bound.has(agent.id)) continue;
    if (tools.includes(SECTOR_TOOL)) continue;
    const snapshot = await modelSnapshotDiff(pool, agent.id);
    plans.push({
      agent_id: agent.id, name: agent.name, is_main: false, version_no: version.version_no,
      current_tools: tools, add: [SECTOR_TOOL], reason: "已被板块分析任务绑定",
      model_snapshot_matches: snapshot.matches, model_snapshot_diff: snapshot.diff,
      affected_sources: await affectedSources(pool, agent.id),
    });
  }
  return plans;
}

async function main(): Promise<void> {
  const apply = process.argv.includes("--apply");
  const url = process.env.DATABASE_URL;
  if (!url) {
    console.error("缺少 DATABASE_URL");
    process.exit(2);
  }
  const pool = new pg.Pool({ connectionString: url, max: 2 });
  try {
    const plans = await planGrants(pool);
    if (plans.length === 0) {
      console.log("[grant-submit-tools] 无需变更：需要授权的身份都已具备对应提交能力");
    }
    for (const plan of plans) {
      if (!plan.model_snapshot_matches) {
        console.log(`[grant-submit-tools] 跳过 ${plan.name}（v${plan.version_no}）：现库模型参数与冻结快照不一致，`
          + `补授会连带改变模型参数，需先明确意定更新：${plan.model_snapshot_diff.join("；")}`);
        continue;
      }
      console.log(`[grant-submit-tools] ${apply ? "追加新版本" : "待补授"} ${plan.name}（v${plan.version_no} → v${plan.version_no + 1}）`
        + ` +${plan.add.join(",")}，依据：${plan.reason}`
        + (plan.affected_sources > 0
          ? `；注意：该身份有 ${plan.affected_sources} 个活跃关注池来源，改版后按现有规则转主 Agent 复核（不改归属规则）`
          : ""));
      if (!apply) continue;
      // 追加新版本时沿用旧版本的提示词与模型，只放开提交能力；老版本原样保留。
      const latest = (await pool.query<{ prompt_revision_id: string | null; model_id: string | null }>(
        `SELECT prompt_revision_id::text, model_id::text FROM agent_version
          WHERE agent_id = $1::bigint ORDER BY version_no DESC LIMIT 1`, [plan.agent_id])).rows[0];
      await updateAgent(pool, {
        agent_id: plan.agent_id,
        expected_version_no: plan.version_no,
        version: {
          prompt_revision_id: latest?.prompt_revision_id ?? null,
          model_id: latest?.model_id ?? null,
          tools: [...plan.current_tools, ...plan.add],
          change_summary: `补授提交结论能力：${plan.add.join(",")}（${plan.reason}）；旧版本权限保持不变`,
        },
      });
    }
    if (!apply) console.log("[grant-submit-tools] 以上为检查结果；确认后加 --apply 生效（只追加新版本，不改历史版本）");
  } finally {
    await pool.end();
  }
}

if (process.argv[1]?.endsWith("grant-submit-tools.ts")) {
  main().catch((error) => {
    console.error(`[grant-submit-tools] 失败：${(error as Error).message}`);
    process.exit(1);
  });
}
