// 服务端配置：读取 DATABASE_URL / PORT，只加载仓库根目录的 .env.local
import path from "node:path";
import { fileURLToPath } from "node:url";
import dotenv from "dotenv";

const here = path.dirname(fileURLToPath(import.meta.url));

/** 仓库根目录（server/ 的上一级） */
export const PROJECT_ROOT = path.resolve(here, "..");
// 运行连接串只放在 gitignored 的 .env.local；datasource/LLM 凭据统一存 PostgreSQL。
dotenv.config({ path: path.join(PROJECT_ROOT, ".env.local"), quiet: true });

export interface ServerConfig {
  databaseUrl: string;
  host: "127.0.0.1" | "0.0.0.0";
  port: number;
  /** 日更是否覆盖全市场个股（缺省开启）；关闭后只更新持仓、标的池、核心指数与行业板块。 */
  dailyFullMarket: boolean;
  /** 指标工作器两次领取之间的空闲等待毫秒；越小吞吐越高。 */
  indicatorIntervalMs: number;
  /** 只读模式：只提供读接口，业务写入一律拒绝。 */
  readOnly: boolean;
  /** 触发只读的来源（日志用，便于核对声明与生效是否一致）。 */
  readOnlySources: string[];
  /** 是否启动调度器与后台工作器：与只读解耦，允许「可写但不跑调度」。 */
  schedulerEnabled: boolean;
}

function booleanEnv(value: string | undefined, fallback: boolean): boolean {
  if (value === undefined || value.trim() === "") return fallback;
  return !["0", "false", "off", "no"].includes(value.trim().toLowerCase());
}

/** 读取运行配置；缺少 DATABASE_URL 时抛错，由入口打印检查提示 */
/**
 * 调度与只读语义：入口必须承认 WORKBENCH_MODE / WORKBENCH_SCHEDULER，
 * 否则直接入口声明「只读 + 关调度」时仍会起调度、仍会写设置。
 * 安全优先：任一来源要求只读就只读；相互矛盾则拒绝启动，不猜。
 */
// 调度开关只决定是否自动跑任务，不再等同于只读：
// 现场需要「页面可写、调度不跑」的联调形态，把两者拆开，写入仍由 write-guard 与能力位控制。
function resolveSchedulerPolicy(): { readOnly: boolean; sources: string[]; schedulerEnabled: boolean } {
  const mode = (process.env.WORKBENCH_MODE ?? "").trim().toLowerCase();
  if (mode && !["readonly", "takeover"].includes(mode)) {
    throw new Error(`WORKBENCH_MODE 非法：${mode}（只允许 readonly / takeover）`);
  }
  const scheduler = (process.env.WORKBENCH_SCHEDULER ?? "").trim().toLowerCase();
  if (scheduler && scheduler !== "on" && scheduler !== "off") {
    throw new Error(`WORKBENCH_SCHEDULER 非法：${scheduler}（只允许 on / off）`);
  }
  const readOnlyRaw = (process.env.WORKBENCH_READONLY ?? "").trim();
  const readOnlyDeclared = readOnlyRaw === "" ? null : booleanEnv(readOnlyRaw, false);

  const conflicts: string[] = [];
  if (mode === "readonly" && scheduler === "on") conflicts.push("WORKBENCH_MODE=readonly 与 WORKBENCH_SCHEDULER=on 冲突");
  if (mode === "readonly" && readOnlyDeclared === false) conflicts.push("WORKBENCH_MODE=readonly 与 WORKBENCH_READONLY=0 冲突");
  if (conflicts.length > 0) {
    throw new Error(`启动配置自相矛盾，拒绝启动：${conflicts.join("；")}`);
  }

  const sources: string[] = [];
  if (mode === "readonly") sources.push("WORKBENCH_MODE=readonly");
  if (readOnlyDeclared === true) sources.push("WORKBENCH_READONLY=1");
  return { readOnly: sources.length > 0, sources, schedulerEnabled: scheduler !== "off" && sources.length === 0 };
}

export function loadConfig(): ServerConfig {
  const databaseUrl = process.env.DATABASE_URL;
  if (!databaseUrl) {
    throw new Error(
      "缺少 DATABASE_URL：请复制 .env.local.example 为 .env.local 并填写本机连接串",
    );
  }
  const port = Number(process.env.PORT ?? "8899");
  if (!Number.isInteger(port) || port <= 0 || port > 65535) {
    throw new Error(`PORT 非法：${process.env.PORT}`);
  }
  const host = process.env.SERVER_HOST ?? "127.0.0.1";
  if (host !== "127.0.0.1" && host !== "0.0.0.0") {
    throw new Error(`SERVER_HOST 非法：${host}`);
  }
  const indicatorIntervalMs = Number(process.env.INDICATOR_WORKER_INTERVAL_MS ?? "50");
  if (!Number.isInteger(indicatorIntervalMs) || indicatorIntervalMs < 0 || indicatorIntervalMs > 60_000) {
    throw new Error(`INDICATOR_WORKER_INTERVAL_MS 非法：${process.env.INDICATOR_WORKER_INTERVAL_MS}`);
  }
  const policy = resolveSchedulerPolicy();
  return {
    databaseUrl,
    host,
    port,
    dailyFullMarket: booleanEnv(process.env.DAILY_UPDATE_FULL_MARKET, true),
    indicatorIntervalMs,
    readOnly: policy.readOnly,
    readOnlySources: policy.sources,
    schedulerEnabled: policy.schedulerEnabled,
  };
}

/**
 * 解析测试库连接串：优先 TEST_DATABASE_URL，缺省时由 DATABASE_URL 派生（库名加 _test 后缀）。
 * 无配置时返回 null，测试据此 skip。
 */
export function resolveTestDatabaseUrl(): string | null {
  if (process.env.TEST_DATABASE_URL) return process.env.TEST_DATABASE_URL;
  const base = process.env.DATABASE_URL;
  if (!base) return null;
  try {
    const url = new URL(base);
    const dbName = url.pathname.replace(/^\//, "");
    if (!dbName) return null;
    url.pathname = `/${dbName}_test`;
    return url.toString();
  } catch {
    return null;
  }
}
