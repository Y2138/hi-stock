// 把 job_definition.cron 翻成可读的执行时机。只翻译确定认识的形式，其余原样给 cron，不猜。
const WEEKDAY_LABEL: Record<string, string> = {
  "1-5": "工作日",
  "1-7": "每天",
  "*": "每天",
  "1": "每周一",
  "2": "每周二",
  "3": "每周三",
  "4": "每周四",
  "5": "每周五",
  "6": "每周六",
  "7": "每周日",
  "0": "每周日",
};

export interface ScheduleText {
  /** 人类可读的执行时机；无法识别时为 null（前端回落到 cron 原文）。 */
  text: string | null;
}

function two(value: string): string {
  return value.padStart(2, "0");
}

// 单个数字才当成固定小时；通配、步长和列表一律不翻译。
function isFixedHour(value: string): boolean {
  return /^\d{1,2}$/u.test(value);
}

export function describeCron(cron: string, tradingDayOnly: boolean): ScheduleText {
  const parts = cron.trim().split(/\s+/u);
  if (parts.length !== 5) return { text: null };
  const [minute, hour, dom, month, dow] = parts as [string, string, string, string, string];
  if (dom !== "*" || month !== "*") return { text: null };

  const dayLabel = WEEKDAY_LABEL[dow];
  if (!dayLabel) return { text: null };
  const prefix = dayLabel === "工作日" && tradingDayOnly ? "开市日" : dayLabel;

  if (minute === "*" && hour === "*") return { text: `${prefix}每分钟` };
  if (/^\*\/\d+$/u.test(minute) && hour === "*") return { text: `${prefix}每 ${minute.slice(2)} 分钟` };

  if (!/^\d{1,2}$/u.test(minute)) return { text: null };
  const hours = hour.split(",");
  if (hours.length === 0 || hours.some((item) => !isFixedHour(item))) return { text: null };
  const clocks = hours.map((item) => `${two(item)}:${two(minute)}`);
  return { text: `${prefix} ${clocks.join("、")}` };
}
