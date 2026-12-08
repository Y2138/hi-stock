// 数据卷导出：pg_dump -Fc → datavolume/stock_YYYY-MM-DD_HHmmss.dump + 同名 .manifest.json，
// 写 volume_snapshot 行，滚动保留最近 14 份（删最旧 dump+manifest+DB 行）。
// 使用主版本一致的本机 PostgreSQL 工具，或显式指定的数据库容器。
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";
import { PROJECT_ROOT } from "../config.js";
import type { Db } from "../datasource/service.js";
import { buildManifest, type VolumeManifest } from "./manifest.js";

/** 默认数据卷目录（datavolume/，已 gitignore） */
export const DEFAULT_VOLUME_DIR = path.join(PROJECT_ROOT, "datavolume");
/** 滚动保留份数 */
export const KEEP_SNAPSHOTS = 14;

export type PgTool =
  | { mode: "local"; version: string }
  | { mode: "docker"; version: string; container: string };

/**
 * 显式工具目标（可选）：WORKBENCH_PG_TOOL=local 或 docker:<容器名>。
 * 设置后只认这个目标；不可用/版本不符直接失败，绝不回落到其它容器或生产实例。
 */
export function parseToolTarget(raw: string | undefined): { mode: "local" } | { mode: "docker"; container: string } | { invalid: string } | null {
  const text = (raw ?? "").trim();
  if (text === "") return null;
  if (text === "local") return { mode: "local" };
  if (text.startsWith("docker:")) {
    const container = text.slice("docker:".length).trim();
    if (!/^[A-Za-z0-9][A-Za-z0-9_.-]*$/u.test(container)) return { invalid: `容器名非法：${container}` };
    return { mode: "docker", container };
  }
  return { invalid: `无法识别的工具目标：${text}（只支持 local 或 docker:<容器名>）` };
}

function parseMajor(versionText: string): number | null {
  const m = /(\d+)(?:\.\d+)?/.exec(versionText);
  return m ? Number(m[1]) : null;
}

type ExecVersion = (cmd: string, args: string[], opts: { encoding: "utf8"; cwd?: string }) => { error?: Error; status: number | null; stdout?: string | Buffer };

/** 解析显式目标；不可用就返回原因，不做任何回落。 */
export function resolveConfiguredTool(
  target: { mode: "local" } | { mode: "docker"; container: string } | { invalid: string },
  tool: "pg_dump" | "pg_restore",
  serverMajor: number,
  exec: ExecVersion = spawnSync as unknown as ExecVersion,
): { tool: PgTool } | { reason: string } {
  if ("invalid" in target) return { reason: target.invalid };
  if (target.mode === "local") {
    const local = exec(tool, ["--version"], { encoding: "utf8" });
    if (local.error || local.status !== 0) return { reason: `本机 ${tool} 不可用，且显式指定 local 不回落容器` };
    const version = String(local.stdout ?? "").trim();
    if (parseMajor(version) !== serverMajor) {
      return { reason: `本机 ${tool} 主版本 ${parseMajor(version) ?? "未知"} 与目标库 ${serverMajor} 不一致，拒绝使用` };
    }
    return { tool: { mode: "local", version } };
  }
  const probe = exec("docker", ["exec", target.container, tool, "--version"], { encoding: "utf8" });
  if (probe.error || probe.status !== 0) {
    return { reason: `显式工具容器 ${target.container} 不可用，拒绝回落其它容器` };
  }
  const version = String(probe.stdout ?? "").trim();
  if (parseMajor(version) !== serverMajor) {
    return { reason: `工具容器 ${target.container} 的 ${tool} 主版本 ${parseMajor(version) ?? "未知"} 与目标库 ${serverMajor} 不一致，拒绝使用` };
  }
  return { tool: { mode: "docker", version, container: target.container } };
}

export function findPgTool(tool: "pg_dump" | "pg_restore", serverMajor: number): PgTool | null {
  const configured = parseToolTarget(process.env.WORKBENCH_PG_TOOL);
  if (configured) {
    const resolved = resolveConfiguredTool(configured, tool, serverMajor);
    if ("tool" in resolved) return resolved.tool;
    throw new Error(`工具不可用：${resolved.reason}`);
  }
  const local = spawnSync(tool, ["--version"], { encoding: "utf8" });
  if (!local.error && local.status === 0) {
    const version = String(local.stdout).trim();
    if (parseMajor(version) === serverMajor) return { mode: "local", version };
  }
  return null;
}

/** 查询目标库主版本号 */
export async function serverMajorVersion(db: Db): Promise<number> {
  const r = await db.query<{ v: string }>("SELECT current_setting('server_version') AS v");
  const major = parseMajor(r.rows[0]!.v);
  if (major === null) throw new Error(`无法解析 server_version：${r.rows[0]!.v}`);
  return major;
}

interface DbCoords {
  user: string;
  database: string;
}

/** 从连接串解析 user/db（docker 模式在容器内按此连接本机实例） */
export function dbCoords(databaseUrl: string): DbCoords {
  const url = new URL(databaseUrl);
  return {
    user: decodeURIComponent(url.username),
    database: url.pathname.replace(/^\//, ""),
  };
}

function run(cmd: string, args: string[], opts: { stdoutToFile?: string; stdinFromFile?: string } = {}): Promise<void> {
  return new Promise((resolve, reject) => {
    const child = spawn(cmd, args, {
      cwd: PROJECT_ROOT,
      stdio: [
        opts.stdinFromFile ? "pipe" : "ignore",
        opts.stdoutToFile ? "pipe" : "inherit",
        "pipe",
      ],
    });
    let stderr = "";
    child.stderr!.on("data", (d: Buffer) => {
      stderr += d.toString();
    });
    if (opts.stdoutToFile) {
      const out = fs.createWriteStream(opts.stdoutToFile);
      out.on("error", reject);
      child.stdout!.on("error", () => {
        // EPIPE：子进程提前退出，真实错误由 close 分支报告。
      });
      child.stdout!.pipe(out);
    }
    if (opts.stdinFromFile) {
      const input = fs.createReadStream(opts.stdinFromFile);
      input.on("error", reject);
      // 子进程提前关闭 stdin 时 node 会抛 EPIPE；吞掉它，由 close 退出码给出真实原因。
      child.stdin!.on("error", () => {});
      input.pipe(child.stdin!);
    }
    child.on("error", reject);
    child.on("close", (code) => {
      if (code === 0) resolve();
      else reject(new Error(`${cmd} 退出码 ${code}：${stderr.trim().slice(0, 2000)}`));
    });
  });
}

/** 执行 pg_dump -Fc 到指定文件 */
export async function runPgDump(
  tool: PgTool,
  databaseUrl: string,
  dumpPath: string,
): Promise<void> {
  if (tool.mode === "local") {
    await run("pg_dump", ["-Fc", "-f", dumpPath, `--dbname=${databaseUrl}`]);
  } else {
    const { user, database } = dbCoords(databaseUrl);
    await run("docker", [
      "exec", tool.container,
      "pg_dump", "-U", user, "-d", database, "-Fc",
    ], {
      stdoutToFile: dumpPath,
    });
  }
}

/** 执行 pg_restore（full 或 --data-only）；docker 模式经 stdin 读入 dump */
export async function runPgRestore(
  tool: PgTool,
  targetUrl: string,
  dumpPath: string,
  opts: { dataOnly: boolean },
): Promise<void> {
  const flags = opts.dataOnly ? ["--data-only", "--disable-triggers"] : [];
  if (tool.mode === "local") {
    await run("pg_restore", ["-d", targetUrl, ...flags, dumpPath]);
  } else {
    const { user, database } = dbCoords(targetUrl);
    await run(
      "docker",
      // docker exec 必须带 -i 才能把 dump 从 stdin 送进容器。
      ["exec", "-i", tool.container, "pg_restore", "-U", user, "-d", database, ...flags],
      { stdinFromFile: dumpPath },
    );
  }
}

function timestampName(d: Date): string {
  const p = (n: number) => String(n).padStart(2, "0");
  return (
    `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}` +
    `_${p(d.getHours())}${p(d.getMinutes())}${p(d.getSeconds())}`
  );
}

export interface VolumeExportResult {
  dumpPath: string;
  manifestPath: string;
  manifest: VolumeManifest;
  tool: PgTool;
  pruned: number;
}

/**
 * 导出数据卷：pg_dump → manifest → volume_snapshot 登记 → 滚动保留 keep 份。
 */
export async function exportVolume(
  db: Db,
  databaseUrl: string,
  opts: { outDir?: string; keep?: number; kind?: "scheduled" | "manual" } = {},
): Promise<VolumeExportResult> {
  const outDir = opts.outDir ?? DEFAULT_VOLUME_DIR;
  const keep = opts.keep ?? KEEP_SNAPSHOTS;
  const kind = opts.kind ?? "manual";
  await fsp.mkdir(outDir, { recursive: true });

  const major = await serverMajorVersion(db);
  const tool = findPgTool("pg_dump", major);
  if (!tool) {
    throw new Error(
      `pg_dump 不可用：请安装 PostgreSQL ${major} 的本机工具或显式设置 WORKBENCH_PG_TOOL=docker:<容器名>`,
    );
  }

  const base = `stock_${timestampName(new Date())}`;
  const dumpPath = path.join(outDir, `${base}.dump`);
  const manifestPath = path.join(outDir, `${base}.manifest.json`);

  await runPgDump(tool, databaseUrl, dumpPath);
  const { database } = dbCoords(databaseUrl);
  const manifest = await buildManifest(db, database);
  await fsp.writeFile(manifestPath, JSON.stringify(manifest, null, 2) + "\n", "utf8");

  const rel = path.relative(PROJECT_ROOT, dumpPath);
  await db.query(
    "INSERT INTO volume_snapshot (path, manifest, kind) VALUES ($1, $2, $3)",
    [rel, JSON.stringify(manifest), kind],
  );

  // 滚动保留：删除最旧 dump+manifest+DB 行
  const all = await db.query<{ id: string; path: string }>(
    "SELECT id, path FROM volume_snapshot ORDER BY created_at DESC, id DESC",
  );
  let pruned = 0;
  for (const row of all.rows.slice(keep)) {
    const abs = path.isAbsolute(row.path) ? row.path : path.join(PROJECT_ROOT, row.path);
    await fsp.rm(abs, { force: true });
    await fsp.rm(abs.replace(/\.dump$/, ".manifest.json"), { force: true });
    await db.query("DELETE FROM volume_snapshot WHERE id = $1", [row.id]);
    pruned += 1;
  }

  return { dumpPath, manifestPath, manifest, tool, pruned };
}
