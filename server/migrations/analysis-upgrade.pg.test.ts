// E0 迁移验证：用本机已有的私有备份做"只还原结构"的代表性旧库，
// 在一次性容器里向前应用 0231→0234，证明真实旧结构能升级。
// 只做 --schema-only 还原，不导入任何业务行、不连生产库、不删任何卷。
// ANALYSIS_E0_PG_TEST=1 npx vitest run server/migrations/analysis-upgrade.pg.test.ts
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import path from "node:path";
import pg from "pg";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";

const docker = (...args: string[]) => execFileSync("docker", args, { encoding: "utf8" }).trim();

/**
 * 结构基线必须由人显式指定：ANALYSIS_E0_BASELINE_DUMP=/abs/path/schema-only.dump
 * 不自动捡最新私有备份——常规测试不该随手把一个含业务数据的备份拉进容器。
 * 指定的样本应已按结构-only 导出（pg_dump --schema-only），本测试也只做 --schema-only 还原。
 */
const baseline = process.env.ANALYSIS_E0_BASELINE_DUMP?.trim() ?? "";
const dump = baseline && path.isAbsolute(baseline) ? baseline : "";
if (!dump) {
  console.warn("[E0 迁移] 未提供 ANALYSIS_E0_BASELINE_DUMP，本组用例跳过（不计通过）；"
    + "需要补验时请指定经结构-only 导出的本机样本绝对路径。");
}

describe.skipIf(process.env.ANALYSIS_E0_PG_TEST !== "1" || !dump)("E0 迁移：真实旧库结构 → 0231→0234", () => {
  let container = "";
  let pool: pg.Pool;
  const mountDir = dump ? path.dirname(dump) : "";
  const dumpName = dump ? path.basename(dump) : "";

  beforeAll(async () => {
    const password = randomUUID();
    container = docker("run", "--rm", "--pull=never", "-d", "--tmpfs", "/var/lib/postgresql/data",
      "-e", `POSTGRES_PASSWORD=${password}`, "-p", "127.0.0.1::5432",
      "-v", `${mountDir}:/backup:ro`, "postgres:16-alpine");
    const port = Number(docker("port", container, "5432/tcp").split(":").pop());
    pool = new pg.Pool({ host: "127.0.0.1", port, user: "postgres", password, database: "postgres", max: 4 });
    await vi.waitFor(async () => { await pool.query("SELECT 1"); }, { timeout: 30_000, interval: 200 });
    // 只还原结构：不导入任何业务行，容器用完即删
    const restored = docker("exec", container, "pg_restore", "-U", "postgres", "-d", "postgres",
      "--schema-only", "--no-owner", "--no-privileges", `/backup/${dumpName}`);
    void restored;
  }, 300_000);

  afterAll(async () => {
    await pool?.end().catch(() => {});
    if (container) execFileSync("docker", ["rm", "-f", container], { stdio: "ignore" });
  });

  it("有可用的代表性旧库（无 0231 结构）", async () => {
    const { rows } = await pool.query<{ n: number }>(
      `SELECT count(*)::int AS n FROM information_schema.tables
        WHERE table_schema = 'public'
          AND table_name IN ('analysis_snapshot','analysis_snapshot_part','analysis_run_index',
                             'intraday_fetch_cache','analysis_action_intent')`);
    expect(rows[0]!.n).toBe(0);
    const run = await pool.query<{ n: number }>(
      `SELECT count(*)::int AS n FROM information_schema.columns
        WHERE table_name = 'job_run' AND column_name IN ('pipeline_protocol','scope_key','snapshot_id')`);
    expect(run.rows[0]!.n).toBe(0);
  });

  it("0231→0234 在真实旧结构上向前应用成功，索引与状态口径正确", async () => {
    // 基线已是 0230：时间线、提交账本等 0225/0214 结构都已存在，只向前接 0231 之后
    for (const file of [
      "0231_analysis_pipeline_core.sql",
      "0232_snapshot_part_fetched_at.sql",
      "0233_analysis_run_plan_and_attempt_guard.sql",
      "0234_analysis_plan_serialize_and_action_intent.sql",
      "0235_analysis_attempt_limit_and_commit_resume.sql",
      "0236_pool_entry_adopt_provenance.sql",
      "0237_model_call_slot.sql",
      "0238_job_run_retry_priority.sql",
    ]) {
      await pool.query(readFileSync(`server/migrations/${file}`, "utf8"));
    }

    const index = await pool.query<{ indexdef: string }>(
      "SELECT indexdef FROM pg_indexes WHERE indexname = 'job_run_active_scope_unique'");
    expect(index.rows[0]?.indexdef).not.toContain("scheduled_for IS NULL");

    const intent = await pool.query<{ n: number }>(
      `SELECT count(*)::int AS n FROM information_schema.tables
        WHERE table_schema = 'public' AND table_name = 'analysis_action_intent'`);
    expect(intent.rows[0]!.n).toBe(1);

    // 0238：显式重试标记列落在旧库结构上（旧行为空，不伪造）
    const retryCol = await pool.query<{ n: number; nullable: string }>(
      `SELECT count(*)::int AS n, max(is_nullable) AS nullable FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'job_run'
          AND column_name = 'retry_requested_attempt'`);
    expect(retryCol.rows[0]).toEqual({ n: 1, nullable: "YES" });

    // 0237：模型调用配额表落在旧库结构上，初始 3 个空槽
    const slots = await pool.query<{ n: number; holders: number }>(
      `SELECT count(*)::int AS n, count(holder)::int AS holders FROM model_call_slot`);
    expect(slots.rows[0]).toEqual({ n: 3, holders: 0 });

    // 0236：首次采纳来源两列必须落在旧库结构上（旧行为空，不伪造）
    const provenance = await pool.query<{ column_name: string; is_nullable: string }>(
      `SELECT column_name, is_nullable FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'workbench_pool_entry'
          AND column_name IN ('adopted_branch_id','adopted_submission_id') ORDER BY column_name`);
    expect(provenance.rows).toEqual([
      { column_name: "adopted_branch_id", is_nullable: "YES" },
      { column_name: "adopted_submission_id", is_nullable: "YES" },
    ]);

    // 用合成任务定义验状态口径，不依赖备份里有没有业务行
    // 真实库的 id 是自增列，不能手写
    const def = await pool.query<{ id: string }>(
      `INSERT INTO job_definition (code, name, cron, job_type, trading_day_only)
       VALUES ('e0_migration_probe', 'E0 迁移探针', '0 0 * * *', 'analysis', true) RETURNING id::text`);
    const probeJobId = def.rows[0]!.id;
    const inserted = await pool.query(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status, scheduled_for)
       VALUES ($1::bigint, current_date, 'cron', 'planned', now()) RETURNING id::text`, [probeJobId]);
    expect(inserted.rows).toHaveLength(1);
    // 0235 放开新协议的领取代次上限，旧协议仍守 0..2
    const constraint = await pool.query<{ def: string }>(
      "SELECT pg_get_constraintdef(oid) AS def FROM pg_constraint WHERE conname = 'job_run_attempt_count_check'");
    expect(constraint.rows[0]?.def).toContain("pipeline_protocol IS NOT NULL");
    // 0234 只放宽了状态枚举，原约束照旧生效：未声明的状态仍被拒
    await expect(pool.query(
      `INSERT INTO job_run (job_id, target_date, trigger_kind, status)
       VALUES ($1::bigint, current_date, 'cron', 'bogus_status')`, [probeJobId]))
      .rejects.toMatchObject({ code: "23514" });
    await pool.query("DELETE FROM job_run WHERE job_id = $1::bigint", [probeJobId]);
    await pool.query("DELETE FROM job_definition WHERE id = $1::bigint", [probeJobId]);
  });
});
