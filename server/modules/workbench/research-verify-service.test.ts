// 研究产物最小验证器：四种结果 + 晚到事实 + 缺数不判命中 + 旧版本不可验证。
import { describe, expect, it } from "vitest";
import { evaluateContractSpread, evaluatePeriodicReport } from "./research-verify-service.js";

const spreadSpec = {
  pinned_date: "2026-11-25",
  anchor_trigger_above: 92410,
  premium_trigger_above: 2640,
  anchor_invalid_below: 92350,
  premium_invalid_below: 2640,
};

describe("周期：两合约与价差", () => {
  it("同时满足触发条件 → triggered", () => {
    const result = evaluateContractSpread(spreadSpec, { anchor_close: 93000, near_close: 96000 });
    expect(result.status).toBe("triggered");
  });

  it("同时满足失效条件 → invalidated", () => {
    const result = evaluateContractSpread(spreadSpec, { anchor_close: 92000, near_close: 94000 });
    expect(result.status).toBe("invalidated");
  });

  it("都不满足 → not_triggered", () => {
    const result = evaluateContractSpread(spreadSpec, { anchor_close: 93000, near_close: 95000 });
    expect(result.status).toBe("not_triggered");
  });

  it("任一合约日线缺失 → pending，不因缺数判命中", () => {
    const result = evaluateContractSpread(spreadSpec, { anchor_close: 93000, near_close: null });
    expect(result.status).toBe("pending");
    expect(result.gaps.length).toBe(1);
  });

  it("晚到事实重核同一天即可得出结果", () => {
    const late = evaluateContractSpread(spreadSpec, { anchor_close: 93000, near_close: 94000 });
    expect(late.status).toBe("not_triggered");
  });
});

describe("成长：同口径报告与去年同期", () => {
  const facts = {
    revenue: 285011774242.68,
    net_profit: 14225221771.8,
    operating_cashflow: -6434382948.25,
    prev_revenue: 220914627539.37,
    prev_net_profit: 12728228875.81,
    prev_operating_cashflow: 3478039289.23,
  };

  it("营收净利正增长但现金流为负 → 不是触发", () => {
    const result = evaluatePeriodicReport(facts);
    expect(result.status).toBe("not_triggered");
  });

  it("营收增长、净利转负、现金流为负 → invalidated", () => {
    const result = evaluatePeriodicReport({ ...facts, net_profit: 100, operating_cashflow: -1 });
    expect(result.status).toBe("invalidated");
  });

  it("三项同向改善 → triggered", () => {
    const result = evaluatePeriodicReport({ ...facts, net_profit: 20000000000, operating_cashflow: 5000000000 });
    expect(result.status).toBe("triggered");
  });

  it("去年同期缺失 → pending", () => {
    const result = evaluatePeriodicReport({ ...facts, prev_revenue: null });
    expect(result.status).toBe("pending");
  });
});

describe("同口径核证", () => {
  const anchor = {
    source: "hithink", period: "quarterly", fiscal_period: "Q3", disclosure: "reported", scope: null as string | null,
  };

  it("来源、类型、披露口径都要一致；缺口径字段时给具体缺口而不是笼统不可核", async () => {
    const { reportBasisReasons } = await import("./research-verify-service.js");
    const only = reportBasisReasons(anchor, { ...anchor });
    expect(only.length).toBe(1);
    expect(only[0]).toContain("statement_scope");
    expect(only[0]).toContain("只提供合并口径");
    const wrongSource = reportBasisReasons(anchor, { ...anchor, source: "other" });
    expect(wrongSource.join("；")).toContain("来源");
    const wrongPeriod = reportBasisReasons(anchor, { ...anchor, period: "annual" });
    expect(wrongPeriod.join("；")).toContain("类型");
    const noDisclosure = reportBasisReasons(anchor, { ...anchor, disclosure: null });
    expect(noDisclosure.join("；")).toContain("披露口径");
  });

  it("两份报告都记录了合并口径 → 不再因口径 pending", async () => {
    const { reportBasisReasons } = await import("./research-verify-service.js");
    expect(reportBasisReasons({ ...anchor, scope: "consolidated" }, { ...anchor, scope: "consolidated" })).toEqual([]);
  });

  it("锚定合并、新报告母公司 → 口径不一致", async () => {
    const { reportBasisReasons } = await import("./research-verify-service.js");
    const reasons = reportBasisReasons({ ...anchor, scope: "consolidated" }, { ...anchor, scope: "parent" });
    expect(reasons.length).toBe(1);
    expect(reasons[0]).toContain("口径");
    expect(reasons[0]).toContain("母公司");
  });

  it("只有一侧记录口径 → 仍 pending 并指出缺哪一侧", async () => {
    const { reportBasisReasons } = await import("./research-verify-service.js");
    const reasons = reportBasisReasons({ ...anchor, scope: "consolidated" }, { ...anchor, scope: null });
    expect(reasons.length).toBe(1);
    expect(reasons[0]).toContain("新报告");
  });
});
