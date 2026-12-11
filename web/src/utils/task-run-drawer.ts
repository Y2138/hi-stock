// 全局「单任务执行详情」抽屉：任何页面只要有运行号，就能打开同一个只读抽屉。
// 与 market-drawer.ts 同一模式：页面只调 openTaskRunDrawer，宿主 TaskRunDrawerHost 负责挂载。
// 只读：不写库、不改变历史运行记录；业务页面不再各自实现一份运行详情抽屉。
import { reactive } from "vue";

export interface TaskRunDrawerTarget {
  /** 运行编号：Agent 运行在 job_run，数据拉取运行在 data_job_run，两张表各自编号。 */
  runId: string | number;
  /** 编号属于哪张运行表；省略时先按 Agent 运行读，读不到再按数据拉取运行读。 */
  kind?: "agent" | "data";
  /** 抬头标题（加载前的占位名；实际以运行详情里的任务名为准）。 */
  title?: string;
  /** 抬头副标（通常是任务代码）。 */
  subtitle?: string;
  /** Agent 分支编号到名称的映射，用于执行时间线的分支标签。 */
  agentNames?: Record<string, string>;
}

export const taskRunDrawer = reactive<{ open: boolean; target: TaskRunDrawerTarget | null }>({
  open: false,
  target: null,
});

/** 运行编号统一成去空白字符串；空编号不打开，避免宿主读到空 id 发无效请求。 */
export function normalizeRunId(runId: string | number | null | undefined): string {
  if (runId === null || runId === undefined) return "";
  return String(runId).trim();
}

export function openTaskRunDrawer(target: TaskRunDrawerTarget): boolean {
  const runId = normalizeRunId(target.runId);
  if (!runId) return false;
  taskRunDrawer.target = { ...target, runId };
  taskRunDrawer.open = true;
  return true;
}

export function closeTaskRunDrawer(): void {
  taskRunDrawer.open = false;
}

// ---------------------------------------------------------------------------
// 纯格式化助手：抽屉 UI 用它统一编号、耗时与日志口径，单测直接覆盖。
// ---------------------------------------------------------------------------

/** 运行编号展示：`#12`；空值给破折号，不补零。 */
export function runIdText(runId: string | number | null | undefined): string {
  const value = normalizeRunId(runId);
  return value ? `#${value}` : "—";
}

/**
 * 耗时（等宽数字）：已结束按起止差算 `12.4s` / `1m 24s` / `1h 6m`；
 * 在途显示「运行中」，未开始（缺开始或结束点）显示破折号。
 */
export function formatDuration(
  startedAt: string | null | undefined,
  finishedAt: string | null | undefined,
  options: { live?: boolean } = {},
): string {
  if (options.live) return "运行中";
  const start = parseInstant(startedAt);
  const end = parseInstant(finishedAt);
  if (start === null) return "—";
  // 在途运行还没结束：没有结束点就不是「耗时」，不能拿当前时钟去凑
  if (end === null) return "—";
  const seconds = (end - start) / 1000;
  if (!Number.isFinite(seconds) || seconds < 0) return "—";
  if (seconds < 60) return `${seconds.toFixed(1)}s`;
  if (seconds < 3600) {
    const minutes = Math.floor(seconds / 60);
    const rest = Math.round(seconds - minutes * 60);
    return rest ? `${minutes}m ${rest}s` : `${minutes}m`;
  }
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.round((seconds - hours * 3600) / 60);
  return minutes ? `${hours}h ${minutes}m` : `${hours}h`;
}

function parseInstant(value: string | null | undefined): number | null {
  if (!value) return null;
  const at = Date.parse(value);
  return Number.isFinite(at) ? at : null;
}

/** 日志行数与字符数提示：`共 128 行 · 12.3 KB`；空日志给空字符串（由 UI 显示空态）。 */
export function logStats(log: string): { lines: number; chars: number; sizeText: string; summary: string } {
  const chars = log.length;
  const lines = log ? log.split(/\r\n|\r|\n/u).length : 0;
  const sizeText = bytesText(new TextEncoder().encode(log).length);
  return { lines, chars, sizeText, summary: chars ? `共 ${lines.toLocaleString("zh-CN")} 行 · ${sizeText}` : "" };
}

function bytesText(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(2)} MB`;
}

/** 运行日志字段可能是字符串、`{ text }` 包装或空：统一取纯文本。 */
export function logTextOf(value: unknown): string {
  if (typeof value === "string") return value;
  if (value && typeof value === "object" && typeof (value as { text?: unknown }).text === "string") {
    return (value as { text: string }).text;
  }
  return "";
}