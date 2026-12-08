// 旧链运行识别（离线）：有的旧链运行带冻结身份、但没有发布的新协议分支结果，
// 页面拿到的是 unknown 占位分支，正文只能在旧工件里。只按这个可证特征识别，不按「有没有快照」猜。
import { describe, expect, it } from "vitest";
import { isLegacyBranchPlaceholders } from "./analysis-format.js";

const RUN = { pipeline_protocol: "sector_evidence_v1" };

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
