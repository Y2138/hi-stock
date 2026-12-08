// 期货合约剔除：名单里的合约不再请求、也不再每天报缺口；名单外的行为不变。
import { describe, expect, it } from "vitest";
import { filterExcludedContracts } from "./futures-service.js";

const catalog = [
  { thscode: "SC2710.INE" },
  { thscode: "SC2711.INE" },
  { thscode: "SC2701.INE" },
  { thscode: "J2708.DCE" },
];

describe("期货合约剔除名单", () => {
  it("名单内的合约被过滤，名单外原样保留", () => {
    const excluded = new Set(["SC2710.INE", "J2708.DCE"]);
    const { kept, excludedCount } = filterExcludedContracts(catalog, excluded, (row) => row.thscode);
    expect(kept.map((row) => row.thscode)).toEqual(["SC2711.INE", "SC2701.INE"]);
    expect(excludedCount).toBe(2);
  });

  it("大小写与空白不影响匹配：名单统一按大写比对", () => {
    const { kept, excludedCount } = filterExcludedContracts(
      [{ thscode: " ta711.czc " }], new Set(["TA711.CZC"]), (row) => row.thscode,
    );
    expect(kept).toEqual([]);
    expect(excludedCount).toBe(1);
  });

  it("空名单不改变任何合约：默认行为与以前一致", () => {
    const { kept, excludedCount } = filterExcludedContracts(catalog, new Set(), (row) => row.thscode);
    expect(kept).toHaveLength(catalog.length);
    expect(excludedCount).toBe(0);
  });
});
