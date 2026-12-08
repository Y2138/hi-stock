// 展示格式化：比率、金额与状态文案。
import type { ReadinessStatus } from "../api/types";

export const STATUS_TEXT: Record<ReadinessStatus, string> = {
  ready: "数据就绪",
  partial: "部分就绪",
  blocked: "阻塞",
  closed: "休市/非交易日",
};

export function pct(value: number): string {
  return `${(value * 100).toFixed(2)}%`;
}

/** 成交额按元汇总后展示为亿元。 */
export function yi(value: number | null): string {
  if (value === null) return "缺项";
  return `${(value / 1e8).toFixed(2)} 亿`;
}

export function num(value: number | null): string {
  if (value === null) return "缺项";
  return value.toLocaleString("zh-CN");
}

/** 检查时间统一按北京时间展示。 */
export function beijingTime(iso: string | null): string {
  if (!iso) return "缺项";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "缺项";
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai",
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hour12: false,
  }).format(date);
}

export const BIAS_TEXT: Record<string, string> = {
  bullish: "偏多",
  neutral: "震荡",
  bearish: "偏空",
};

export const SCENARIO_TEXT: Record<string, string> = {
  bull: "偏强",
  base: "基准",
  bear: "偏弱",
};

export const RESULT_TEXT: Record<string, string> = {
  hit: "命中",
  miss: "未命中",
  not_triggered: "未触发",
  missing_facts: "缺事实",
};

export const BLOCKED_TEXT: Record<string, string> = {
  target_date: "目标日缺数",
  prev_open_date: "前一开市日缺数",
  indices: "核心指数缺数",
};

export function price(value: number | null): string {
  if (value === null) return "缺项";
  return value.toFixed(2);
}
