// 02 迁移的显式执行入口：应用启动不跑 DDL，只有人工执行本脚本才落结构。
// 用法：npx tsx scripts/apply-agent-migration.ts --check | --apply
// 幂等：schema_migrations 已登记同版本同 sha 时直接通过；sha 不一致时拒绝。
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import pg from "pg";

const MIGRATIONS = [
  { version: 202, name: "Agent身份与不可变版本", file: "0202_agent_identity_and_versions.sql" },
  { version: 203, name: "Agent版本冻结模型配置", file: "0203_agent_version_model_snapshot.sql" },
  { version: 204, name: "全局主Agent指派", file: "0204_agent_main_designation.sql" },
  { version: 205, name: "全局记忆来源与适用范围", file: "0205_memory_precise_source.sql" },
  { version: 206, name: "全局记忆参数与反例标记", file: "0206_memory_policy_and_refutation.sql" },
  { version: 207, name: "全局记忆反例核实与待归档", file: "0207_memory_refutation_review.sql" },
  { version: 208, name: "关注池入池与每日复核", file: "0208_pool_entry_and_review.sql" },
  { version: 209, name: "关注池复核基线", file: "0209_pool_review_baseline.sql" },
  { version: 210, name: "自选研究池", file: "0210_watch_research_pool.sql" },
  { version: 211, name: "概念板块目录与成分快照", file: "0211_concept_catalog_and_snapshots.sql" },
  { version: 212, name: "预置身份稳定键", file: "0212_agent_preset_key.sql" },
  { version: 213, name: "运行快照冻结执行身份", file: "0213_job_run_snapshot.sql" },
  { version: 214, name: "结论提交与幂等", file: "0214_task_submission.sql" },
  { version: 215, name: "邮件投递按事件去重", file: "0215_email_delivery_event_key.sql" },
  { version: 216, name: "失败与缺口告警独立订阅", file: "0216_notification_alert_subscriptions.sql" },
  { version: 217, name: "投递事件种类约束", file: "0217_notification_event_kinds.sql" },
  { version: 218, name: "旧任务下线保留业务历史来源", file: "0218_legacy_task_provenance.sql" },
  { version: 219, name: "旧任务输出被引用时置空", file: "0219_legacy_output_refs.sql" },
  { version: 220, name: "旧表代理主键与来源留痕", file: "0220_legacy_pk_provenance.sql" },
  { version: 221, name: "旧输出编号留痕", file: "0221_legacy_output_ref.sql" },
  { version: 222, name: "子 Agent 任务流程覆盖", file: "0222_agent_task_prompt.sql" },
  { version: 223, name: "运行调度域与域内编号", file: "0223_job_run_dispatch_scope.sql" },
  { version: 224, name: "双调度独立心跳", file: "0224_scheduler_heartbeat.sql" },
  { version: 225, name: "运行详情时间线", file: "0225_run_timeline_event.sql" },
  { version: 226, name: "数据就绪持久交接", file: "0226_data_readiness.sql" },
  { version: 227, name: "跨进程供应商配额", file: "0227_vendor_rate_slot.sql" },
  { version: 228, name: "期货合约剔除名单", file: "0228_futures_contract_exclusion.sql" },
  { version: 229, name: "板块分批提交阶段", file: "0229_sector_submission_stages.sql" },
  { version: 230, name: "盘后盘面解读阶段", file: "0230_market_commentary_stage.sql" },
  { version: 231, name: "统一分析流水线公共骨架", file: "0231_analysis_pipeline_core.sql" },
  { version: 232, name: "快照分段抓取时刻留痕", file: "0232_snapshot_part_fetched_at.sql" },
];

async function main(): Promise<void> {
  const mode = process.argv.includes("--apply") ? "apply" : "check";
  const pool = new pg.Pool({ connectionString: process.env.DATABASE_URL, max: 2 });
  try {
    const client = await pool.connect();
    try {
      for (const migration of MIGRATIONS) {
        const sql = fs.readFileSync(path.join(process.cwd(), "server/migrations", migration.file), "utf8");
        const sha = crypto.createHash("sha256").update(sql).digest("hex");
        const exists = await client.query<{ version: number; sha256: string }>(
          "SELECT version, sha256 FROM schema_migrations WHERE version = $1",
          [migration.version],
        );
        const applied = exists.rows[0];
        if (applied) {
          if (applied.sha256 !== sha) {
            throw new Error(`版本 ${migration.version} 已登记但 sha 不一致，拒绝继续（文件被改过？）`);
          }
          console.log(`[agent-migration] 已应用 version=${migration.version} name=${migration.name}`);
          continue;
        }
        if (mode === "check") {
          console.log(`[agent-migration] 待应用 version=${migration.version} name=${migration.name}（执行 --apply 生效）`);
          continue;
        }
        await client.query("BEGIN");
        try {
          await client.query(sql);
          await client.query(
            "INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES ($1, $2, $3, now())",
            [migration.version, migration.name, sha],
          );
          await client.query("COMMIT");
        } catch (error) {
          await client.query("ROLLBACK");
          throw error;
        }
        console.log(`[agent-migration] 已应用 version=${migration.version} name=${migration.name}`);
      }
    } finally {
      client.release();
    }
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`[agent-migration] 失败：${(error as Error).message}`);
  process.exit(1);
});
