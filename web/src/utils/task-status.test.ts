// 控制面状态口径（离线）：prechecking 在途、queued 已移除、unwired 显示「未接入」。
import { describe, expect, it } from "vitest";
import {
  canBindAgent, executorText, executorTone, isInFlight, isRealtimeTask, isScheduledTask, runStatusText, runStatusTone, taskGroupOf, triggerText,
} from "./task-status.js";
import { STATUS_LABELS } from "./analysis-format.js";

describe("任务状态映射", () => {
  it("前置检查中是「前置检查中」，排队中已移除", () => {
    expect(runStatusText("prechecking")).toBe("前置检查中");
    expect(runStatusTone("prechecking")).toBe("info");
    expect(runStatusText("queued")).toBe("queued");
    expect(STATUS_LABELS.queued).toBeUndefined();
    expect(STATUS_LABELS.prechecking).toBe("前置检查中");
  });

  it("成功、部分成功、失败各自有语义色", () => {
    expect(runStatusTone("success")).toBe("ok");
    expect(runStatusTone("partial")).toBe("warn");
    expect(runStatusTone("failed")).toBe("bad");
  });

  it("prechecking 与 running 都算在途", () => {
    expect(isInFlight("prechecking")).toBe(true);
    expect(isInFlight("running")).toBe(true);
    expect(isInFlight("success")).toBe(false);
    expect(isInFlight(null)).toBe(false);
  });
});

describe("执行器状态", () => {
  it("unwired 显示为「未接入」", () => {
    expect(executorText({ executor: "unwired", executor_state: "unwired" })).toBe("未接入");
    expect(executorTone({ executor: "unwired", executor_state: "unwired" })).toBe("bad");
    expect(executorText({ executor: "pending" })).toBe("未接入");
  });

  it("已接入与待验证分开", () => {
    expect(executorText({ executor: "ready", executor_state: "wired" })).toBe("已接入");
    expect(executorText({ executor: "ready", executor_state: "wired_unverified" })).toBe("已接入，待验证");
    expect(executorTone({ executor_state: "wired_unverified" })).toBe("warn");
    // 旧实例只给 executor 字段
    expect(executorText({ executor: "ready" })).toBe("已接入");
  });
});

describe("任务分组", () => {
  it("价值研究只在正式切换后进入定时页，与任务启停无关", () => {
    for (const task_group of ["realtime", "scheduled", undefined]) {
      const job = { code: "workbench_value_research", task_group };
      expect(isScheduledTask(job)).toBe(false);
      expect(isScheduledTask({ ...job, config: { value_independent: false } })).toBe(false);
      const independent = { ...job, config: { value_independent: true }, enabled: false };
      expect(isScheduledTask(independent)).toBe(true);
      expect(isRealtimeTask(independent)).toBe(false);
      expect(isRealtimeTask(job)).toBe(false);
    }
  });

  it("板块和价值任务分别按服务端可选 ID 限制绑定，空列表不回退到全部", () => {
    const agent = { id: "7", status: "enabled" };
    expect(canBindAgent(agent, ["8"])).toBe(false);
    expect(canBindAgent(agent, [])).toBe(false);
    expect(canBindAgent(agent, ["7"])).toBe(true);
    expect(canBindAgent({ ...agent, status: "disabled" }, ["7"])).toBe(false);
    expect(canBindAgent(agent)).toBe(true);
  });

  it("实时任务进实时页，定时、数据与运维进定时页", () => {
    expect(isRealtimeTask({ task_group: "realtime" })).toBe(true);
    expect(isRealtimeTask({ task_group: "scheduled" })).toBe(false);
    expect(isScheduledTask({ task_group: "scheduled", job_type: "analysis" })).toBe(true);
    expect(isScheduledTask({ task_group: "ops", job_type: "worker" })).toBe(true);
    expect(isScheduledTask({ task_group: "data", job_type: "datasource" })).toBe(true);
    expect(isScheduledTask({ task_group: "realtime", job_type: "analysis" })).toBe(false);
  });

  it("没有 task_group 的旧实例按 job_type 与 group 回落", () => {
    expect(taskGroupOf({ job_type: "datasource" })).toBe("data");
    expect(taskGroupOf({ group: "ops" })).toBe("ops");
    expect(taskGroupOf({ group: "agent" })).toBe("scheduled");
  });

  it("触发方式优先显示补跑来源", () => {
    expect(triggerText({ trigger_kind: "cron" })).toBe("定时");
    expect(triggerText({ trigger_kind: "manual" })).toBe("手动");
    expect(triggerText({ trigger_kind: "manual", backfill_of: "12" })).toBe("补跑 #12");
  });
});
