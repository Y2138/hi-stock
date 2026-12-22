// 控制面任务（定时任务 / 实时任务 / 执行记录）共用的状态与字段口径。
// 状态机按 specs/任务系统重构与调度升级/评审说明.md §四：Agent 任务 prechecking → running → success | partial | failed，
// 数据任务 running → success | partial | failed；queued 已移除，任何位置都不得再按「排队中」展示。
// 颜色只给语义名（ok / warn / bad / info），具体色值由 theme.css 的 --hs-* 令牌决定。

export interface TaskJobRef {
  code?: string;
  config?: { value_independent?: boolean } | null;
  task_group?: string | null;
  group?: string | null;
  category?: string | null;
  job_type?: string | null;
  executor?: string | null;
  executor_state?: string | null;
}

/** 后端 /api/jobs 的 task_group；旧实例没有该字段时按 group 回落。 */
export function taskGroupOf(job: TaskJobRef): string {
  if (job.task_group) return job.task_group;
  if (job.job_type === "datasource") return "data";
  if (job.group === "ops") return "ops";
  return "scheduled";
}

export const REALTIME_GROUP = "realtime";
// 试跑只从价值研究页发起；切换后的独立任务可管理排程和绑定。
export const VALUE_RESEARCH = "workbench_value_research";

/** 定时任务页只展示定时 Agent、数据与运维任务；实时任务单独一页。 */
export function isScheduledTask(job: TaskJobRef): boolean {
  if (job.code === VALUE_RESEARCH) return job.config?.value_independent === true;
  return taskGroupOf(job) !== REALTIME_GROUP;
}

export function isRealtimeTask(job: TaskJobRef): boolean {
  return job.code !== VALUE_RESEARCH && taskGroupOf(job) === REALTIME_GROUP;
}

/** 只约束配置候选，不改变历史记录的 Agent 名称和成员。 */
export function canBindAgent(agent: { id: string; status: string }, eligible?: string[]): boolean {
  return agent.status === "enabled" && (eligible === undefined || eligible.includes(agent.id));
}

const RUN_STATUS: Record<string, { text: string; tone: string }> = {
  prechecking: { text: "前置检查中", tone: "info" },
  running: { text: "运行中", tone: "info" },
  acquiring: { text: "取数中", tone: "info" },
  committing: { text: "提交中", tone: "info" },
  planned: { text: "待执行", tone: "" },
  success: { text: "成功", tone: "ok" },
  partial: { text: "部分成功", tone: "warn" },
  failed: { text: "失败", tone: "bad" },
  missed: { text: "错过窗口", tone: "bad" },
  cancelled: { text: "已取消", tone: "" },
  waiting: { text: "等待数据", tone: "warn" },
};

export function runStatusText(status: string): string {
  return RUN_STATUS[status]?.text ?? status;
}

export function runStatusTone(status: string): string {
  return RUN_STATUS[status]?.tone ?? "bad";
}

/** 在途状态：用于「正在执行，不要重复提交」之类的判断。 */
export const IN_FLIGHT_STATUSES = ["prechecking", "running", "acquiring", "committing", "planned", "waiting"] as const;

export function isInFlight(status: string | null | undefined): boolean {
  return typeof status === "string" && (IN_FLIGHT_STATUSES as readonly string[]).includes(status);
}

/**
 * 正在真正干活的在途状态（DESIGN.md §6.3「在途状态呼吸点」）：
 * prechecking / running / acquiring / committing 才显示呼吸点；
 * planned（待执行）与 waiting（等待数据）还没开始跑，不点灯，避免让人误以为已在执行。
 */
export const LIVE_STATUSES = ["prechecking", "running", "acquiring", "committing"] as const;

export function isLive(status: string | null | undefined): boolean {
  return typeof status === "string" && (LIVE_STATUSES as readonly string[]).includes(status);
}

/**
 * 执行器状态：注册 ≠ 可运行，成功过才算已验证。
 * 后端 executor=unwired 时 executor_state 也是 unwired；旧实例只给 executor 字段。
 */
export function executorText(job: TaskJobRef): string {
  const state = job.executor_state ?? (job.executor === "pending" ? "not_wired" : job.executor === "unwired" ? "unwired" : "wired");
  if (state === "unwired" || state === "not_wired") return "未接入";
  if (state === "wired_unverified") return "已接入，待验证";
  return "已接入";
}

export function executorTone(job: TaskJobRef): string {
  const state = job.executor_state ?? (job.executor === "pending" ? "not_wired" : job.executor === "unwired" ? "unwired" : "wired");
  if (state === "unwired" || state === "not_wired") return "bad";
  if (state === "wired_unverified") return "warn";
  return "ok";
}

export function triggerText(run: { backfill_of?: string | null; trigger_kind?: string | null }): string {
  if (run.backfill_of) return `补跑 #${run.backfill_of}`;
  if (run.trigger_kind === "cron") return "定时";
  if (run.trigger_kind === "manual") return "手动";
  return run.trigger_kind ?? "—";
}

const beijingClock = new Intl.DateTimeFormat("sv-SE", {
  timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
});

/** 北京时间的 yyyy-MM-dd HH:mm:ss；空值显示破折号，不补零。 */
export function clockText(value: string | null | undefined): string {
  if (!value) return "—";
  const at = new Date(value);
  return Number.isFinite(at.getTime()) ? beijingClock.format(at) : "—";
}
