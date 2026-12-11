// 全局执行详情抽屉（离线）：运行编号归一、空号不打开、开合状态、耗时与日志口径。
import { beforeEach, describe, expect, it } from "vitest";
import {
  closeTaskRunDrawer,
  formatDuration,
  logStats,
  logTextOf,
  normalizeRunId,
  openTaskRunDrawer,
  runIdText,
  taskRunDrawer,
} from "./task-run-drawer.js";

describe("运行编号", () => {
  it("统一成去空白字符串，空号给破折号", () => {
    expect(normalizeRunId(12)).toBe("12");
    expect(normalizeRunId(" 42 ")).toBe("42");
    expect(normalizeRunId("")).toBe("");
    expect(normalizeRunId(null)).toBe("");
    expect(normalizeRunId(undefined)).toBe("");
    expect(runIdText(12)).toBe("#12");
    expect(runIdText(" ")).toBe("—");
  });

  it("空编号不打开抽屉，也不改已有目标", () => {
    closeTaskRunDrawer();
    taskRunDrawer.target = null;
    expect(openTaskRunDrawer({ runId: "  " })).toBe(false);
    expect(taskRunDrawer.open).toBe(false);
    expect(taskRunDrawer.target).toBeNull();
  });
});

describe("打开与关闭", () => {
  beforeEach(() => closeTaskRunDrawer());

  it("打开后记录目标并把编号归一成字符串", () => {
    const ok = openTaskRunDrawer({ runId: 7, kind: "agent", title: "大盘", agentNames: { "1": "A" } });
    expect(ok).toBe(true);
    expect(taskRunDrawer.open).toBe(true);
    expect(taskRunDrawer.target?.runId).toBe("7");
    expect(taskRunDrawer.target?.kind).toBe("agent");
    expect(taskRunDrawer.target?.title).toBe("大盘");
  });

  it("连续打开不同运行号时后一次覆盖前一次", () => {
    openTaskRunDrawer({ runId: "1" });
    openTaskRunDrawer({ runId: "2" });
    expect(taskRunDrawer.target?.runId).toBe("2");
    expect(taskRunDrawer.open).toBe(true);
  });

  it("关闭只置 open，保留最后一次目标供宿主卸载", () => {
    openTaskRunDrawer({ runId: "9" });
    closeTaskRunDrawer();
    expect(taskRunDrawer.open).toBe(false);
    expect(taskRunDrawer.target?.runId).toBe("9");
  });
});

describe("耗时格式", () => {
  it("不足一分钟保留一位小数", () => {
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T02:00:12.4Z")).toBe("12.4s");
  });

  it("分钟与小时按便于读的量级进位", () => {
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T02:01:24Z")).toBe("1m 24s");
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T02:02:00Z")).toBe("2m");
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T03:06:00Z")).toBe("1h 6m");
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T03:00:00Z")).toBe("1h");
  });

  it("在途显示运行中，未开始或缺结束点显示破折号，不拿当前时钟凑数", () => {
    expect(formatDuration("2026-12-10T02:00:00Z", null, { live: true })).toBe("运行中");
    expect(formatDuration(null, null)).toBe("—");
    expect(formatDuration("2026-12-10T02:00:00Z", null)).toBe("—");
    expect(formatDuration("2026-12-10T02:00:00Z", "2026-12-10T01:59:00Z")).toBe("—");
    expect(formatDuration("不是时间", "2026-12-10T01:59:00Z")).toBe("—");
  });
});

describe("日志统计与取值", () => {
  it("空日志不给行数与大小提示", () => {
    expect(logStats("").summary).toBe("");
    expect(logStats("").lines).toBe(0);
  });

  it("按换行统计行数并给出可读大小", () => {
    const stats = logStats("第一行\n第二行\n第三行");
    expect(stats.lines).toBe(3);
    expect(stats.summary).toContain("共 3 行");
    expect(stats.summary).toMatch(/\d+(\.\d+)? (B|KB|MB)$/u);
    expect(logStats("a\r\nb").lines).toBe(2);
  });

  it("日志字段兼容字符串、{ text } 包装与空值", () => {
    expect(logTextOf("原文")).toBe("原文");
    expect(logTextOf({ text: "包装" })).toBe("包装");
    expect(logTextOf(null)).toBe("");
    expect(logTextOf({})).toBe("");
  });
});