// 数据卷 HTTP 路由：快照列表与手动导出（复用 export.ts）；恢复入口在运行实例上一律拒绝，属离线运维。
// 设计契约：docs/product/Stock_策略演进系统_产品方案_v2.0.md §九、§十
// 恢复为破坏性操作：这里强制参数校验（路径必须落在仓库根目录内且文件存在），
// 二次确认与警告文案在 web 侧（数据与同步页）。
import fs from "node:fs/promises";
import path from "node:path";
import type pg from "pg";
import { loadConfig, PROJECT_ROOT } from "../config.js";
import { ApiError, apiErrors } from "../http/router.js";
import { assertBackupAllowed } from "../modules/workbench/write-guard.js";
import { exportVolume } from "./export.js";
import type { VolumeManifest } from "./manifest.js";
import { restoreVolume } from "./restore.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

export interface VolumeSnapshotRow {
  id: string;
  path: string;
  created_at: string;
  kind: "scheduled" | "manual";
  /** manifest 摘要：表数与行情覆盖，避免把整份 manifest 推给列表页 */
  manifest: {
    exported_at: string;
    database: string;
    table_count: number;
    market_bar_coverage: VolumeManifest["market_bar_coverage"];
  };
}

/** 校验 body 内的路径参数：必须落在 PROJECT_ROOT 内且以 .dump 结尾；返回绝对路径 */
async function parseDumpPath(value: unknown): Promise<string> {
  if (typeof value !== "string" || value.trim() === "") {
    throw apiErrors.badRequest("缺少 path（快照 .dump 文件路径）");
  }
  const raw = value.trim();
  if (!raw.endsWith(".dump")) {
    throw apiErrors.badRequest(`path 必须是 .dump 文件：${raw}`);
  }
  const abs = path.resolve(PROJECT_ROOT, raw);
  if (abs !== PROJECT_ROOT && !abs.startsWith(PROJECT_ROOT + path.sep)) {
    throw apiErrors.badRequest(`path 必须位于仓库根目录内：${raw}`);
  }
  const stat = await fs.stat(abs).catch(() => null);
  if (!stat || !stat.isFile()) {
    throw apiErrors.badRequest(`快照文件不存在：${raw}`);
  }
  return abs;
}

/** 导出/恢复失败的统一包装：保留底层 message（pg_dump 缺失、校验差异清单等） */
function wrapVolumeError(err: unknown, code: string): never {
  if (err instanceof ApiError) throw err;
  throw new ApiError(500, code, (err as Error).message);
}

export const volumeRoutes = {
  /** GET /api/volume/snapshots：快照列表（新→旧），manifest 只带摘要 */
  async listSnapshots({ pool }: Ctx) {
    const r = await pool.query<{
      id: string;
      path: string;
      created_at: string;
      kind: "scheduled" | "manual";
      manifest: VolumeManifest;
    }>("SELECT id::text, path, created_at, kind, manifest FROM volume_snapshot ORDER BY created_at DESC, id DESC");
    const rows: VolumeSnapshotRow[] = r.rows.map((row) => ({
      id: row.id,
      path: row.path,
      created_at: row.created_at,
      kind: row.kind,
      manifest: {
        exported_at: row.manifest.exported_at,
        database: row.manifest.database,
        table_count: Object.keys(row.manifest.tables ?? {}).length,
        market_bar_coverage: row.manifest.market_bar_coverage ?? {},
      },
    }));
    return { data: rows };
  },

  /**
   * POST /api/volume/export {}：立即导出（kind='manual'），滚动保留由 exportVolume 负责。
   * body 可选 out_dir（须位于仓库根目录内，缺省 datavolume/），主要供测试隔离。
   */
  async exportNow({ pool, body }: Ctx) {
    // 守卫必须先于任何备份命令：只读实例、未开备份总开关或未授权能力时直接 403。
    await assertBackupAllowed(pool, "export");
    const b = (body ?? {}) as Record<string, unknown>;
    let outDir: string | undefined;
    if (b.out_dir !== undefined && b.out_dir !== null) {
      if (typeof b.out_dir !== "string" || b.out_dir.trim() === "") {
        throw apiErrors.badRequest("out_dir 必须是非空字符串");
      }
      const abs = path.resolve(PROJECT_ROOT, b.out_dir.trim());
      if (abs !== PROJECT_ROOT && !abs.startsWith(PROJECT_ROOT + path.sep)) {
        throw apiErrors.badRequest(`out_dir 必须位于仓库根目录内：${b.out_dir}`);
      }
      outDir = abs;
    }
    try {
      const { databaseUrl } = loadConfig();
      const result = await exportVolume(pool, databaseUrl, { outDir, kind: "manual" });
      return {
        status: 201,
        data: {
          path: path.relative(PROJECT_ROOT, result.dumpPath),
          manifest_path: path.relative(PROJECT_ROOT, result.manifestPath),
          tool: result.tool,
          pruned: result.pruned,
          exported_at: result.manifest.exported_at,
        },
      };
    } catch (err) {
      wrapVolumeError(err, "VOLUME_EXPORT_FAILED");
    }
  },

  /**
   * POST /api/volume/restore {path, data_only?}：恢复快照并强制 manifest 校验。
   * 目标固定为本进程连接的库，不接受请求体传连接串。
   * 运行实例一律拒绝（RESTORE_FORBIDDEN）：恢复要停服务、留备份与回退制品，走离线运维。
   */
  async restore({ pool, body }: Ctx) {
    // 守卫先于参数解析与任何文件/命令操作；正式接管库在这里就被拒绝。
    await assertBackupAllowed(pool, "restore");
    const b = (body ?? {}) as Record<string, unknown>;
    if (b.target !== undefined && b.target !== null) {
      throw apiErrors.badRequest("恢复目标由服务端连接决定，不接受请求体传入连接串");
    }
    const dumpPath = await parseDumpPath(b.path);
    // 目标只能是本进程连接的那个库：库身份已由守卫按当前连接核对过。
    const targetUrl = loadConfig().databaseUrl;
    if (b.data_only !== undefined && typeof b.data_only !== "boolean") {
      throw apiErrors.badRequest("data_only 必须是布尔值");
    }
    const dataOnly = b.data_only ?? true;
    try {
      const result = await restoreVolume({ dumpPath, targetUrl, dataOnly });
      return {
        data: {
          path: result.dumpPath,
          target: result.targetUrl.replace(/\/\/[^@]*@/, "//***@"),
          tool: result.tool,
          data_only: dataOnly,
          diffs: result.diffs,
          verified: result.diffs.length === 0,
        },
      };
    } catch (err) {
      wrapVolumeError(err, "VOLUME_RESTORE_FAILED");
    }
  },
};
