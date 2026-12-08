// 工作台写入口守卫：HTTP、CLI、调度共用一套判断，默认只读。
//
// 两种运行模式，由 WORKBENCH_MODE 显式声明：
//   readonly  只提供读接口，任何写库都拒绝（默认）；
//   takeover  正式接管：只允许写 WORKBENCH_TAKEOVER_DB 声明的那个库，并要求用户显式确认
//             （WORKBENCH_TAKEOVER_CONFIRM=1）、库 oid 与写入能力白名单（WORKBENCH_WRITE_CAPABILITIES）。
//
// 不再有隔离库模式：联调与验收都直接连正式库，写入由模式、确认标记与能力位共同放行；
// 未显式声明模式一律按只读处理，不从写入开关反推可写。
import type pg from "pg";
import { ApiError } from "../../http/router.js";

export type WorkbenchMode = "readonly" | "takeover";

/** 已登记的写入能力：发布/复盘产物、行情采集、系统设置、模型拨测、备份导出、备份恢复。 */
export const WRITE_CAPABILITIES = ["plan", "collect", "settings", "export", "restore"] as const;
/** 备份动作单独成对能力，不与设置或采集混用。 */
export type BackupAction = "export" | "restore";
export type WriteCapability = (typeof WRITE_CAPABILITIES)[number];

/** 正式接管默认目标仅仅是“声明值”，不写入时不产生任何放行效果。 */
const DEFAULT_TAKEOVER_DB = "stock";

export interface GuardEnv {
  mode: WorkbenchMode;
  writeEnabled: boolean;
  takeoverDb: string | null;
  /** 正式接管实例的库 oid：用于区分同名库，空名新建库 oid 不同，无法冒充。 */
  takeoverDbOid: string | null;
  takeoverConfirmed: boolean;
  capabilities: readonly string[];
  /** 备份入口总开关：未显式开启时导出和恢复都拒绝，与运行模式无关。 */
  backupEnabled: boolean;
  /** 恢复只允许离线运维执行；运行实例接口始终拒绝恢复。 */
  restoreEnabled: boolean;
}

/** 连接身份：库名之外再取库 oid 与服务端地址端口，用于识别同名库。 */
export interface InstanceIdentity {
  database: string;
  database_oid: string | null;
  server_addr: string | null;
  server_port: number | null;
  server_version: string | null;
}

export interface WriteTarget {
  database: string;
  mode: WorkbenchMode;
  capability: string | null;
}

function trimmed(value: string | undefined): string | null {
  const text = value?.trim() ?? "";
  return text === "" ? null : text;
}

export function readGuardEnv(): GuardEnv {
  const rawMode = trimmed(process.env.WORKBENCH_MODE)?.toLowerCase() ?? "";
  const writeEnabled = process.env.WORKBENCH_WRITE_ENABLED === "1";
  const takeoverDb = trimmed(process.env.WORKBENCH_TAKEOVER_DB) ?? DEFAULT_TAKEOVER_DB;
  const takeoverDbOid = trimmed(process.env.WORKBENCH_TAKEOVER_DB_OID);
  const takeoverConfirmed = process.env.WORKBENCH_TAKEOVER_CONFIRM === "1";
  const capabilities = (process.env.WORKBENCH_WRITE_CAPABILITIES ?? "")
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);

  let mode: WorkbenchMode;
  if (rawMode === "readonly" || rawMode === "takeover") {
    mode = rawMode;
  } else if (rawMode === "") {
    // 未声明模式：只读。不从写入开关反推可写，避免误配成可写实例。
    mode = "readonly";
  } else {
    throw new ApiError(500, "MODE_INVALID", `WORKBENCH_MODE 非法：${rawMode}（可选 readonly/takeover）`);
  }

  return {
    mode,
    writeEnabled,
    takeoverDb,
    takeoverDbOid,
    takeoverConfirmed,
    capabilities,
    backupEnabled: process.env.WORKBENCH_BACKUP_ENABLED === "1",
    restoreEnabled: process.env.WORKBENCH_RESTORE_ENABLED === "1",
  };
}

function deny(code: string, message: string): ApiError {
  return new ApiError(403, code, message);
}

/**
 * 纯判断：给定运行配置与当前数据库，返回是否放行及放行到哪一步。
 * 不查库，便于单测覆盖全部模式；调用方负责先取 current_database()。
 */
export function decideWorkbenchWrite(
  env: GuardEnv,
  database: string,
  capability?: WriteCapability | string,
): WriteTarget {
  if (env.mode === "readonly") {
    throw deny("WRITE_READONLY", "工作台处于只读模式：只提供读接口，不写任何业务表");
  }
  if (!env.writeEnabled) {
    throw deny("WRITE_DISABLED", "工作台写入默认关闭；需显式设置 WORKBENCH_WRITE_ENABLED=1");
  }
  // takeover
  if (env.capabilities.length === 0) {
    throw deny("CAPABILITY_UNSPECIFIED", "正式接管模式必须声明写入能力白名单 WORKBENCH_WRITE_CAPABILITIES");
  }
  if (!capability) {
    throw deny("CAPABILITY_UNSPECIFIED", "正式接管写入必须声明本次写入能力");
  }
  if (!env.capabilities.includes(capability)) {
    throw deny("CAPABILITY_DENIED", `正式接管未授权写入能力 ${capability}`);
  }
  if (!env.takeoverConfirmed) {
    throw deny("TAKEOVER_UNCONFIRMED", "正式接管未确认：需用户明确确认后设置 WORKBENCH_TAKEOVER_CONFIRM=1");
  }
  if (database !== env.takeoverDb) {
    throw deny("TAKEOVER_MISMATCH", `当前数据库 ${database} 不是声明的正式接管库 ${env.takeoverDb}`);
  }
  return { database, mode: "takeover", capability };
}

/**
 * 备份动作判断：导出与恢复各自独立能力，且默认全关。
 * 顺序固定为「模式 → 备份总开关 → 恢复限制 → 库身份与能力」，保证任何备份命令都在判断之后。
 */
export function decideBackupAction(
  env: GuardEnv,
  database: string,
  action: BackupAction,
): WriteTarget {
  if (env.mode === "readonly") {
    throw deny("BACKUP_READONLY", "只读实例不允许导出或恢复备份");
  }
  if (!env.backupEnabled) {
    throw deny("BACKUP_DISABLED", "备份入口默认关闭：需显式设置 WORKBENCH_BACKUP_ENABLED=1");
  }
  if (action === "restore") {
    // 运行实例不再提供恢复入口：恢复属于离线运维动作，先停服务、留备份与回退制品再执行。
    throw deny("RESTORE_FORBIDDEN", "运行实例不提供恢复入口：恢复须离线运维执行，避免覆盖在线业务数据");
  }
  return decideWorkbenchWrite(env, database, action);
}

/** 供实例状态接口使用：不抛错，只描述当前数据库的可写判断。 */
export function describeWriteAccess(
  env: GuardEnv,
  database: string,
  identity?: InstanceIdentity,
): {
  can_write: boolean;
  mode: WorkbenchMode;
  code: string | null;
  reason: string | null;
  capabilities: readonly string[];
  takeover_declared: string | null;
  takeover_confirmed: boolean;
} {
  const base = {
    mode: env.mode,
    capabilities: env.capabilities,
    takeover_declared: env.takeoverDb,
    takeover_confirmed: env.takeoverConfirmed,
  };
  try {
    // 只看“模式是否放行这个库”，不含具体能力；接管模式还要核对库 oid。
    decideWorkbenchWrite(env, database, env.mode === "takeover" ? env.capabilities[0] : undefined);
    if (env.mode === "takeover" && identity) checkTakeoverIdentity(env, identity);
    return { ...base, can_write: true, code: null, reason: null };
  } catch (error) {
    const api = error as ApiError;
    return {
      ...base,
      can_write: false,
      code: api.code ?? "WRITE_DISABLED",
      reason: api.message ?? "写入未授权",
    };
  }
}

export async function identifyInstance(db: Pick<pg.Pool, "query">): Promise<InstanceIdentity> {
  const { rows } = await db.query<InstanceIdentity>(
    `SELECT current_database() AS database,
            (SELECT oid::text FROM pg_database WHERE datname = current_database()) AS database_oid,
            host(inet_server_addr()) AS server_addr,
            inet_server_port() AS server_port,
            current_setting('server_version') AS server_version`,
  );
  const row = rows[0];
  return {
    database: row?.database ?? "",
    database_oid: row?.database_oid ?? null,
    server_addr: row?.server_addr ?? null,
    server_port: row?.server_port ?? null,
    server_version: row?.server_version ?? null,
  };
}

/** 正式接管必须核对库 oid：同名但重新创建的库 oid 不同，直接拒绝。 */
export function checkTakeoverIdentity(env: GuardEnv, identity: InstanceIdentity): void {
  if (!env.takeoverDbOid) {
    throw deny("TAKEOVER_IDENTITY_MISSING", "正式接管必须声明 WORKBENCH_TAKEOVER_DB_OID，避免同名新库被误接");
  }
  if (identity.database_oid !== env.takeoverDbOid) {
    throw deny(
      "TAKEOVER_IDENTITY_MISMATCH",
      `当前库 ${identity.database} 的 oid ${identity.database_oid ?? "未知"} 与声明的接管实例 ${env.takeoverDbOid} 不一致`,
    );
  }
}

export async function assertWorkbenchWriteAllowed(
  db: Pick<pg.Pool, "query">,
  capability?: WriteCapability | string,
): Promise<WriteTarget> {
  const env = readGuardEnv();
  const identity = await identifyInstance(db);
  const target = decideWorkbenchWrite(env, identity.database, capability);
  if (target.mode === "takeover") checkTakeoverIdentity(env, identity);
  return target;
}

/** 备份导出/恢复入口的守卫：与业务写入同一套模式判断，但能力与开关独立。 */
export async function assertBackupAllowed(
  db: Pick<pg.Pool, "query">,
  action: BackupAction,
): Promise<WriteTarget> {
  const env = readGuardEnv();
  const identity = await identifyInstance(db);
  const target = decideBackupAction(env, identity.database, action);
  if (target.mode === "takeover") checkTakeoverIdentity(env, identity);
  return target;
}
