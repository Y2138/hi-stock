// 受控单次执行入口：只执行指定的、获批的统一流水线运行，不启调度器、不领取其它运行。
// 用途：手工触发受理后，在调度关闭的实例上跑完这一条（例如正式联调）。
// 授权条件不含在脚本判断里，而是与实际领取放在同一条 SQL：状态 queued、预期尝试号、
// 统一流水线协议、M/S 任务码、manual、side_effect_policy=none、formal=false、scheduled_for 为空。
// 任一条件不满足就零执行（模型与采集都不会发出）。
// 用法：
//   DATABASE_URL=… WORKBENCH_MODE=takeover WORKBENCH_TAKEOVER_DB=stock \
//   WORKBENCH_TAKEOVER_DB_OID=… WORKBENCH_TAKEOVER_CONFIRM=1 WORKBENCH_WRITE_ENABLED=1 \
//   WORKBENCH_WRITE_CAPABILITIES=plan WORKBENCH_MARKET_EXECUTOR=llm WORKBENCH_SECTOR_EXECUTOR=llm \
//   npx tsx scripts/run-analysis-run.ts --run <run_id> [--attempt <n>]
import pg from "pg";
import { executeManualAnalysisRun, type RunnerDeps } from "../server/scheduler/runner.js";
import { registerAnalysisHandlers } from "../server/modules/analysis/bootstrap.js";
import { assertWorkbenchWriteAllowed } from "../server/modules/workbench/write-guard.js";

function arg(name: string): string | undefined {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 ? process.argv[index + 1] : undefined;
}

async function main(): Promise<void> {
  const runId = arg("run");
  if (!runId || !/^\d+$/u.test(runId)) {
    console.error("用法：run-analysis-run.ts --run <run_id> [--attempt <n>]");
    process.exit(2);
  }
  const url = process.env.DATABASE_URL?.trim();
  if (!url) {
    console.error("缺少 DATABASE_URL。");
    process.exit(2);
  }
  const pool = new pg.Pool({ connectionString: url, max: 2 });
  try {
    // 与在线入口同一套写守卫：没接管身份或没 plan 能力就拒绝执行。
    await assertWorkbenchWriteAllowed(pool, "plan");
    const row = (await pool.query<{
      code: string; status: string; attempt_count: number; pipeline_protocol: string | null;
      trigger_kind: string; side_effect_policy: string; formal: boolean; scheduled_for: string | null;
    }>(
      `SELECT d.code, r.status, r.attempt_count, r.pipeline_protocol, r.trigger_kind,
              r.side_effect_policy, r.formal, r.scheduled_for::text
         FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE r.id = $1::bigint`, [runId])).rows[0];
    if (!row) throw new Error(`运行 ${runId} 不存在`);
    // 预先说明拒绝理由只为好读；真正拦住在领取语句里。
    const reasons: string[] = [];
    if (!row.pipeline_protocol) reasons.push("不是统一流水线运行");
    if (row.status !== "queued") reasons.push(`当前状态 ${row.status}`);
    if (row.trigger_kind !== "manual") reasons.push(`触发来源 ${row.trigger_kind}（只放手工）`);
    if (row.side_effect_policy !== "none") reasons.push(`副作用口径 ${row.side_effect_policy}（只放 none）`);
    if (row.formal) reasons.push("正式版运行（只放非正式）");
    if (row.scheduled_for !== null) reasons.push("由计划放行的运行（只放手工入队）");
    if (reasons.length > 0) {
      console.error(`拒绝执行：${reasons.join("；")}`);
      process.exit(4);
    }
    const expected = arg("attempt") === undefined ? row.attempt_count : Number(arg("attempt"));
    if (!Number.isInteger(expected) || expected < 0) {
      console.error("--attempt 必须是非负整数");
      process.exit(2);
    }

    registerAnalysisHandlers(pool);
    const deps: RunnerDeps = { pool, databaseUrl: url };
    const result = await executeManualAnalysisRun(deps, { runId, expectedAttempt: expected });
    if (!result.claimed) {
      console.error(`未领取运行 ${runId}：授权条件不满足或已被其它执行者领走，本次零执行。`);
      process.exit(4);
    }
    console.log(JSON.stringify({ run_id: runId, code: row.code, attempt: expected + 1, status: result.status }, null, 1));
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`[run-analysis-run] ${(error as Error).message}`);
  process.exit(1);
});
