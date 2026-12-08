// 启动预检：在真正拉起服务前核对工作树、构建产物、实例身份与显式调度模式。
// 纯判断函数，覆盖工作目录误选和同名数据库身份不符等情况。
import type { WorkbenchMode } from "./modules/workbench/write-guard.js";

export interface PreflightFacts {
  /** 本代码所在工作树根目录（由脚本自身位置推导） */
  projectRoot: string;
  /** 进程当前工作目录 */
  cwd: string;
  packageName: string;
  /** 当前连接到的数据库名与库 oid */
  database: string;
  databaseOid: string | null;
  mode: WorkbenchMode;
  /** 显式调度模式，未设置为 unset */
  scheduler: "on" | "off" | "unset";
  takeoverDb: string | null;
  takeoverDbOid: string | null;
  takeoverConfirmed: boolean;
  /** 本次使用的前端构建产物是否存在 */
  webBuildPresent: boolean;
}

export interface PreflightViolation {
  code: string;
  message: string;
}

const EXPECTED_PACKAGE = "hi-stock";

/**
 * 返回所有阻塞项；空数组表示可以启动。
 * 任何不满足都只报告，不尝试自动修正，避免把误接当成可恢复的小问题。
 */
export function checkPreflight(facts: PreflightFacts): PreflightViolation[] {
  const violations: PreflightViolation[] = [];
  const push = (code: string, message: string): void => {
    violations.push({ code, message });
  };

  const root = facts.projectRoot.replace(/\/+$/u, "");
  const cwd = facts.cwd.replace(/\/+$/u, "");
  if (cwd !== root && !cwd.startsWith(`${root}/`)) {
    push("CWD_OUTSIDE_PROJECT", `当前目录 ${facts.cwd} 不在工作树 ${facts.projectRoot} 内：不要从其他工作树启动`);
  }
  if (facts.packageName !== EXPECTED_PACKAGE) {
    push("WRONG_PACKAGE", `package.json 名称 ${facts.packageName} 不是 ${EXPECTED_PACKAGE}`);
  }
  if (facts.scheduler === "unset") {
    push("SCHEDULER_UNSPECIFIED", "必须显式设置 WORKBENCH_SCHEDULER=on|off，不再由缺省值推断");
  }
  if (!facts.webBuildPresent) {
    push("WEB_BUILD_MISSING", "缺少前端构建产物，请先 npm run web:build:prod");
  }

  if (facts.mode === "takeover") {
    if (!facts.takeoverDbOid) {
      push("IDENTITY_UNPINNED", "接管模式必须声明 WORKBENCH_TAKEOVER_DB_OID，否则区分不了同名空库");
    } else if (facts.databaseOid !== facts.takeoverDbOid) {
      push(
        "IDENTITY_MISMATCH",
        `当前库 ${facts.database} 的 oid ${facts.databaseOid ?? "未知"} 与声明的 ${facts.takeoverDbOid} 不一致`,
      );
    }
    if (facts.takeoverDb && facts.database !== facts.takeoverDb) {
      push("TAKEOVER_DB_MISMATCH", `当前库 ${facts.database} 不是声明的接管库 ${facts.takeoverDb}`);
    }
    if (!facts.takeoverConfirmed) {
      push("TAKEOVER_UNCONFIRMED", "接管模式必须先设置 WORKBENCH_TAKEOVER_CONFIRM=1");
    }
  }

  if (facts.scheduler === "on") {
    if (facts.mode === "readonly") {
      push("SCHEDULER_IN_READONLY", "只读模式不允许开启调度");
    }
    if (facts.takeoverDb && facts.database === facts.takeoverDb && facts.mode !== "takeover") {
      push("SCHEDULER_ON_TARGET_DB", `未进入接管模式却在正式库 ${facts.database} 上开调度`);
    }
  }

  return violations;
}

/** 预检通过后的启动摘要，写进日志便于事后审计。 */
export function preflightSummary(facts: PreflightFacts): string {
  return [
    `[preflight] ok`,
    `cwd=${facts.cwd}`,
    `database=${facts.database}`,
    `oid=${facts.databaseOid ?? "未知"}`,
    `mode=${facts.mode}`,
    `scheduler=${facts.scheduler}`,
    // 调度关闭不再等于只读：把写入能力与提醒一起打出来，避免误判实例形态。
    `write=${process.env.WORKBENCH_WRITE_ENABLED === "1"
      ? (process.env.WORKBENCH_WRITE_CAPABILITIES ?? "").trim() || "未声明能力"
      : "off"}${facts.scheduler === "off" ? "（调度关闭：只提供页面/接口，不自动领取任务）" : ""}`,
  ].join(" ");
}
