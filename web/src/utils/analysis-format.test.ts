// 旧链运行识别（离线）：有的旧链运行带冻结身份、但没有发布的新协议分支结果，
// 页面拿到的是 unknown 占位分支，正文只能在旧工件里。只按这个可证特征识别，不按「有没有快照」猜。
import { describe, expect, it } from "vitest";
import { friendlyBranchError, intradayAge, isLegacyBranchPlaceholders, sessionOfClock, shanghaiClock } from "./analysis-format.js";

const RUN = { pipeline_protocol: "sector_evidence_v1" };

describe("板块盘中行情时效", () => {
  it('顶栏按上海时钟切换，不把午休当作收盘', () => {
    const labels = ['09:29', '09:30', '11:30', '12:59', '13:00', '15:00'].map(t =>
      sessionOfClock(shanghaiClock(new Date(`2026-12-16T${t}:00+08:00`))));
    expect(labels).toEqual(['盘前', '交易中', '午休', '午休', '交易中', '已收盘']);
    expect(sessionOfClock(shanghaiClock(new Date('2026-12-19T02:00:00Z')))).toBe('休市');
  });
  const at = "2026-12-14T03:28:30Z";
  const age = (time: string) => intradayAge(at, new Date(`2026-12-14T${time}+08:00`));
  it("扣除午休，按满 3/10/20 个交易分钟递进提醒", () => {
    expect(age("12:19:00").text).toContain("1 个交易分钟");
    expect(age("13:01:29").warn).toBe(false);
    expect(age("13:01:30").text).toContain("可能已变化");
    expect(age("13:08:30").text).toContain("待核价");
    expect(age("13:18:30").text).toContain("仅供参考");
  });
  it("收盘、跨日、未记录或未来时点不冒充当前行情", () => {
    expect(age("15:00:00").text).toContain("历史行情");
    expect(intradayAge(at, new Date("2026-12-15T02:00:00Z")).text).toContain("历史行情");
    expect(intradayAge(null, new Date()).warn).toBe(true);
    expect(age("11:27:59").text).toContain("待核实");
  });
});

describe("板块页 · 旧链识别", () => {
  it("新协议的占位分支（全部 unknown、未完成）按旧链读取正文", () => {
    const branches = Array.from({ length: 6 }, () => ({ status: "unknown", completed: false }));
    expect(isLegacyBranchPlaceholders(RUN, branches)).toBe(true);
  });

  it("有完成或有状态的分支是正常的发布视图，不按旧链读", () => {
    expect(isLegacyBranchPlaceholders(RUN, [
      { status: "unknown", completed: false },
      { status: "success", completed: true },
    ])).toBe(false);
    expect(isLegacyBranchPlaceholders(RUN, [{ status: "success", completed: false }])).toBe(false);
    expect(isLegacyBranchPlaceholders(RUN, [{ status: "failed", completed: false }])).toBe(false);
  });

  it("没有运行或没有分支时不由它判断；2.0 工具证据运行不读旧工件", () => {
    // 没有分支的情况由页面原有的「零分支」条件处理
    expect(isLegacyBranchPlaceholders(RUN, [])).toBe(false);
    expect(isLegacyBranchPlaceholders(null, [{ status: "unknown", completed: false }])).toBe(false);
    expect(isLegacyBranchPlaceholders(undefined, [{ status: "unknown", completed: false }])).toBe(false);
    expect(isLegacyBranchPlaceholders({ pipeline_protocol: null, data_mode: "tool_evidence" }, [{ status: "unknown", completed: false }])).toBe(false);
  });

  it("旧链的 data_mode 可能是 snapshot 也可能是空：占位分支照样按旧链读；2.0 工具证据不读", () => {
    const placeholders = [{ status: "unknown", completed: false }];
    expect(isLegacyBranchPlaceholders({ data_mode: "snapshot" }, placeholders)).toBe(true);
    expect(isLegacyBranchPlaceholders({ pipeline_protocol: null, data_mode: "" }, placeholders)).toBe(true);
    expect(isLegacyBranchPlaceholders({ pipeline_protocol: "x", data_mode: "tool_evidence" }, placeholders)).toBe(false);
  });
});

describe("板块分支报错文案", () => {
  it("EMPTY_COMPLETION_BLOCKED 和 BRANCH_TECH_BLOCKED 输出中文提示并保留技术原文", () => {
    for (const raw of [
      "EMPTY_COMPLETION_BLOCKED: 本分支工具已熔断（verify_research）",
      "BRANCH_TECH_BLOCKED: 上下文压缩导致无法核实成分",
    ]) {
      const info = friendlyBranchError(raw);
      expect(info?.headline).toContain("工具熔断");
      expect(info?.headline).toContain("重跑本派");
      expect(info?.technical).toBe(raw);
    }
  });
});
