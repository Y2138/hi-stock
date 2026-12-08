// 启动守护：防止重构服务在正式库上意外启用调度，并在启动日志里写清身份。
// 只做启动期判断，不改变运行时的三模式写守卫。
import type { WorkbenchMode } from "./modules/workbench/write-guard.js";

export interface StartupFacts {
  database: string;
  readOnly: boolean;
  mode: WorkbenchMode;
  takeoverConfirmed: boolean;
  log: (message: string) => void;
}

/**
 * 正式库 stock 上不允许在没有接管确认的情况下启动调度：
 * 只读服务必须显式 WORKBENCH_READONLY=1，正式接管必须走 takeover 且已确认。
 */
export function assertStartupSafe(facts: StartupFacts): void {
  if (facts.database !== "stock") return;
  if (facts.mode === "takeover") {
    if (!facts.takeoverConfirmed) {
      throw new Error("接管模式未确认：正式库启动调度前需用户确认并设置 WORKBENCH_TAKEOVER_CONFIRM=1");
    }
    return;
  }
  if (!facts.readOnly) {
    throw new Error(
      "拒绝在正式库 stock 上启动调度：只读服务请设置 WORKBENCH_READONLY=1，正式接管请使用 WORKBENCH_MODE=takeover",
    );
  }
  facts.log("启动检查：连接正式库 stock，仅只读服务，不启动调度与指标工作器。");
}
