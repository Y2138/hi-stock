// PRD05 边界：09:20 只是留裕度、硬边界 09:30；上一正式产物按 target_date 取（跨长休市有效）；
// 首日缺历史不阻断也不编造；消息空结果不阻断盘前；可选同日产物缺失只记缺口。
import { describe, expect, it } from "vitest";
import { evaluateDependency, SCHEDULED_TASKS, type UpstreamSuccess } from "./task-catalog.js";

const target = "2026-11-26";

function upstream(partial: Partial<UpstreamSuccess>): UpstreamSuccess {
  return {
    enabled: true,
    last_success_date: null,
    success_on_target: false,
    previous_success_date: null,
    ...partial,
  };
}

const taskOf = (code: string) => {
  const task = SCHEDULED_TASKS.find((item) => item.code === code);
  if (!task) throw new Error(`目录缺少任务 ${code}`);
  return task;
};

describe("盘前时间边界", () => {
  it("盘前调整的硬边界是 09:30，09:20 只是期望完成点", () => {
    const preopen = taskOf("market_preopen_adjust");
    expect(preopen.deadline).toBe("09:30");
    expect(preopen.expected_by).toBe("09:20");
  });

  it("消息采集只声明期望完成点，不把它写成失败截止", () => {
    const news = taskOf("market_news_preopen");
    expect(news.expected_by).toBe("09:20");
    expect(news.deadline).toBeUndefined();
  });
});

describe("依赖口径", () => {
  it("消息采集正常空结果（当日已成功、无可核消息）不阻断盘前", () => {
    const dep = taskOf("market_preopen_adjust").depends_on.find((item) => item.code === "market_news_preopen")!;
    const result = evaluateDependency(dep, upstream({ success_on_target: true }), target);
    expect(result.ready).toBe(true);
    expect(result.blocking).toBe(false);
  });

  it("消息源故障时记缺口但不阻断盘前", () => {
    const dep = taskOf("market_preopen_adjust").depends_on.find((item) => item.code === "market_news_preopen")!;
    const result = evaluateDependency(dep, upstream({ last_success_date: "2026-11-25" }), target);
    expect(result.ready).toBe(false);
    expect(result.blocking).toBe(false);
    expect(result.reason).toContain("目标日");
  });

  it("上一正式产物取严格更早的目标日，跨长休市仍有效", () => {
    const dep = taskOf("market_postclose_review").depends_on
      .find((item) => item.code === "market_postclose_expectation")!;
    // 目标日之前最近一次成功是节前 10 月 8 日，节后第一天照样可用
    const result = evaluateDependency(
      dep,
      upstream({ last_success_date: "2026-10-08", previous_success_date: "2026-10-08" }),
      target,
    );
    expect(result.ready).toBe(true);
    expect(result.reason).toContain("2026-10-08");
  });

  it("首日没有上一正式产物时不阻断复盘，但明确标缺项且不编造", () => {
    const dep = taskOf("market_postclose_review").depends_on
      .find((item) => item.code === "market_postclose_expectation")!;
    const result = evaluateDependency(dep, upstream({}), target);
    expect(result.ready).toBe(false);
    expect(result.blocking).toBe(false);
    expect(result.reason).toContain("不编造历史");
  });

  it("当日盘前版缺失只算缺口，不借用其他日子的盘前版", () => {
    const dep = taskOf("market_postclose_review").depends_on
      .find((item) => item.code === "market_preopen_adjust")!;
    expect(dep.mode).toBe("same_target_optional");
    const result = evaluateDependency(
      dep,
      upstream({ last_success_date: "2026-11-25", previous_success_date: "2026-11-25" }),
      target,
    );
    expect(result.ready).toBe(false);
    expect(result.blocking).toBe(false);
    expect(result.reason).toContain("不阻断");
  });

  it("复盘缺失不阻断盘后预期，避免没复盘→不出预期的闭环", () => {
    const dep = taskOf("market_postclose_expectation").depends_on
      .find((item) => item.code === "market_postclose_review")!;
    const result = evaluateDependency(dep, upstream({}), target);
    expect(result.blocking).toBe(false);
    // 行情依赖仍必须当日就绪，这条不能放宽
    const quotes = taskOf("market_postclose_expectation").depends_on
      .find((item) => item.code === "workbench_collect_daily")!;
    expect(evaluateDependency(quotes, upstream({}), target).blocking).toBe(true);
  });

  it("周更快照按有效期内判就绪，不要求同日成功", () => {
    const dep = taskOf("data_board_membership").depends_on[0]!;
    expect(dep.mode).toBe("latest");
    const result = evaluateDependency(dep, upstream({ last_success_date: "2026-11-23" }), target);
    expect(result.ready).toBe(true);
  });

  it("上游未启用一律不就绪，不论历史成功记录", () => {
    const dep = taskOf("workbench_sector_analysis").depends_on[0]!;
    const result = evaluateDependency(
      dep,
      upstream({ enabled: false, success_on_target: true, last_success_date: target }),
      target,
    );
    expect(result.ready).toBe(false);
  });
});

describe("任务目录结构", () => {
  it("大盘四段各有独立条目与执行时机", () => {
    const codes = ["market_news_preopen", "market_preopen_adjust", "market_postclose_review", "market_postclose_expectation"];
    for (const code of codes) expect(taskOf(code).category).toBe("market");
    expect(new Set(codes.map((code) => taskOf(code).cron)).size).toBe(4);
  });

  it("运维类包含私有备份与记忆清理建议", () => {
    const ops = SCHEDULED_TASKS.filter((task) => task.category === "ops").map((task) => task.code);
    expect(ops).toContain("ops_private_backup");
    expect(ops).toContain("workbench_memory_cleanup");
  });

  it("市场结构不挂日更依赖，17:10 早于 17:15 的排程冲突有说明", () => {
    const structure = taskOf("data_market_structure");
    expect(structure.depends_on).toHaveLength(0);
    expect(structure.congestion_note).toContain("17:15");
  });
});
