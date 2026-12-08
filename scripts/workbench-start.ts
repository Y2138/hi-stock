// 工作台统一启动入口：先预检，再启动服务。
//
//   npm run workbench:start                 # 预检通过后启动
//   npm run workbench:preflight             # 按本机正式配置预检
//
// 预检拒绝的情况：不在本工作树内、包名不符、未显式声明调度模式、缺前端构建、
// 实例身份与声明不符（含同名空库 oid 不一致）、只读模式却要开调度。
// 子进程固定用本工作树的 node 与 tsx，不使用 PATH 上的其他入口。
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import pg from "pg";
import { PROJECT_ROOT as projectRoot } from "../server/config.js";
import { checkPreflight, preflightSummary, type PreflightFacts } from "../server/preflight.js";
import { identifyInstance, readGuardEnv } from "../server/modules/workbench/write-guard.js";

const checkOnly = process.argv.includes("--check");
const webEntry = path.resolve(projectRoot, process.env.WEB_STATIC_DIR?.trim() || "server/public/app", "index.html");

function readPackage(): { name: string; version: string } {
  const raw = fs.readFileSync(path.join(projectRoot, "package.json"), "utf8");
  const parsed = JSON.parse(raw) as { name?: string; version?: string };
  return { name: parsed.name ?? "", version: parsed.version ?? "" };
}

function gitHead(): string {
  try {
    return execFileSync("git", ["rev-parse", "--short", "HEAD"], {
      cwd: projectRoot,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
  } catch {
    return "unknown";
  }
}

function webBuildAt(): string {
  return fs.existsSync(webEntry) ? fs.statSync(webEntry).mtime.toISOString() : "";
}

async function gatherFacts(): Promise<PreflightFacts> {
  const pkg = readPackage();
  const databaseUrl = process.env.DATABASE_URL?.trim();
  if (!databaseUrl) throw new Error("缺少 DATABASE_URL：不允许在未声明数据库时启动");
  const pool = new pg.Pool({ connectionString: databaseUrl, connectionTimeoutMillis: 5_000 });
  let identity;
  try {
    identity = await identifyInstance(pool);
  } finally {
    await pool.end();
  }
  const env = readGuardEnv();
  const schedulerRaw = process.env.WORKBENCH_SCHEDULER?.trim().toLowerCase();
  const scheduler: PreflightFacts["scheduler"] =
    schedulerRaw === "on" || schedulerRaw === "off" ? schedulerRaw : "unset";
  return {
    projectRoot,
    cwd: process.cwd(),
    packageName: pkg.name,
    database: identity.database,
    databaseOid: identity.database_oid,
    mode: env.mode,
    scheduler,
    takeoverDb: env.takeoverDb,
    takeoverDbOid: env.takeoverDbOid,
    takeoverConfirmed: env.takeoverConfirmed,
    webBuildPresent: fs.existsSync(webEntry),
  };
}

async function main(): Promise<void> {
  let facts: PreflightFacts;
  try {
    facts = await gatherFacts();
  } catch (error) {
    console.error(`[preflight] 失败：${(error as Error).message}`);
    process.exit(1);
  }

  const pkg = readPackage();
  console.log(`[preflight] worktree=${projectRoot}`);
  console.log(`[preflight] package=${pkg.name}@${pkg.version} git=${gitHead()} web_build=${webBuildAt() || "missing"}`);

  const violations = checkPreflight(facts);
  if (violations.length > 0) {
    for (const item of violations) console.error(`[preflight] 拒绝 ${item.code}：${item.message}`);
    console.error(`[preflight] 共 ${violations.length} 项阻塞，未启动服务。`);
    process.exit(1);
  }

  console.log(preflightSummary(facts));
  if (checkOnly) return;

  const tsxCli = path.join(projectRoot, "node_modules", "tsx", "dist", "cli.mjs");
  if (!fs.existsSync(tsxCli)) {
    console.error(`[preflight] 缺少本工作树的 tsx：${tsxCli}`);
    process.exit(1);
  }
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    // 调度关闭只表示不自动跑任务，不再顺带把实例降成只读：
    // 是否可写由 WORKBENCH_MODE / WORKBENCH_READONLY 与能力位决定，这里不覆盖用户声明。
    ...(process.env.WORKBENCH_READONLY === undefined
      ? { WORKBENCH_READONLY: facts.scheduler === "off" && facts.mode === "readonly" ? "1" : "0" }
      : {}),
  };
  console.log(`[preflight] 启动服务：scheduler=${facts.scheduler}，等 PID 输出确认。`);
  const child = spawn(process.execPath, [tsxCli, "server/index.ts"], {
    cwd: projectRoot,
    env,
    stdio: "inherit",
  });
  for (const signal of ["SIGINT", "SIGTERM"] as const) {
    process.once(signal, () => child.kill(signal));
  }
  child.once("exit", (code, signal) => {
    if (signal) process.exit(0);
    process.exit(code ?? 0);
  });
}

void main();
