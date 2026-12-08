// 行情时点门禁：未知/过期/偏差过大/午休错配一律拒绝，抓取时间不能兜底；不与时钟比早晚。
import { describe, expect, it } from "vitest";
import { resolveDataAsOf } from "./data-asof.js";

const now = new Date("2026-12-02T10:05:00+08:00");
const analysisAt = new Date("2026-12-02T10:00:00+08:00");

describe("行情时点校验", () => {
  it("取供应商时点而不是当前时刻，抓取时刻只留痕", () => {
    const result = resolveDataAsOf({ analysisAt, now, requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-02T09:58:00+08:00", fetchedAt: now.toISOString() }] });
    expect(result.asOf.toISOString()).toBe("2026-12-02T01:58:00.000Z");
  });

  it("时点未知时拒绝，不拿抓取时间当行情时点", () => {
    expect(() => resolveDataAsOf({ analysisAt, now, requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: null, fetchedAt: now.toISOString() }] }))
      .toThrowError(/没有可核的行情时点/);
  });

  it("时点晚于取数开始的时刻不拒绝：取数完成后按数据自带的时点走", () => {
    const result = resolveDataAsOf({ analysisAt, now, requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-02T10:30:00+08:00", fetchedAt: now.toISOString() }] });
    expect(result.asOf.toISOString()).toBe("2026-12-02T02:30:00.000Z");
  });

  it("跨数据集时点偏差过大被拒", () => {
    expect(() => resolveDataAsOf({ analysisAt, now, requiredDatasets: ["quote_a"],
      stamps: [
        { dataset: "quote_a", asOf: "2026-12-02T09:50:00+08:00", fetchedAt: now.toISOString() },
        { dataset: "quote_b", asOf: "2026-12-02T10:00:00+08:00", fetchedAt: now.toISOString() },
      ] })).toThrowError(/超过允许/);
  });

  it("11:25/11:29 的报价都不能冒充 11:30，逐个必需数据集核对", () => {
    const lunch = new Date("2026-12-02T11:30:00+08:00");
    for (const early of ["2026-12-02T11:25:00+08:00", "2026-12-02T11:29:00+08:00"]) {
      expect(() => resolveDataAsOf({ analysisAt: lunch, now: new Date("2026-12-02T11:45:00+08:00"),
        requiredDatasets: ["quote"],
        stamps: [{ dataset: "quote", asOf: early, fetchedAt: lunch.toISOString() }] }))
        .toThrowError(/午休只接受可核的 11:30/);
    }
    // 必需数据集里有一条不是 11:30，就整体拒绝（聚合时间不能掩盖更早数据）
    expect(() => resolveDataAsOf({ analysisAt: lunch, now: new Date("2026-12-02T11:45:00+08:00"),
      requiredDatasets: ["quote", "bars"],
      stamps: [
        { dataset: "quote", asOf: "2026-12-02T11:30:00+08:00", fetchedAt: lunch.toISOString() },
        { dataset: "bars", asOf: "2026-12-02T11:28:00+08:00", fetchedAt: lunch.toISOString() },
      ] })).toThrowError(/bars 的行情时点是 11:28/);
  });

  it("午休只接受 11:30 附近，下午/昨收被拒", () => {
    const lunch = new Date("2026-12-02T11:30:00+08:00");
    // 午休期间出现的下午数据：不是可核的 11:30 上午收盘快照，拒绝
    expect(() => resolveDataAsOf({ analysisAt: lunch, now: new Date("2026-12-02T11:45:00+08:00"),
      requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-02T13:05:00+08:00", fetchedAt: lunch.toISOString() }] }))
      .toThrowError(/午休只接受可核的 11:30/);
    const ok = resolveDataAsOf({ analysisAt: lunch, now: new Date("2026-12-02T11:45:00+08:00"),
      requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-02T11:30:00+08:00", fetchedAt: lunch.toISOString() }] });
    expect(ok.asOf.toISOString()).toBe("2026-12-02T03:30:00.000Z");
  });
});

describe("多批与交易日", () => {
  it("多批里取最新合法时点，旧的由新鲜度判定而不是被首条掩盖", () => {
    const now = new Date("2026-12-02T10:05:00+08:00");
    const result = resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: new Date("2026-12-02T10:00:00+08:00"),
      now, requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-02T10:03:30+08:00", fetchedAt: now.toISOString() }] });
    expect(result.asOf.toISOString()).toBe("2026-12-02T02:03:30.000Z");
  });

  it("昨天 11:30 不能冒充今天", () => {
    const lunch = new Date("2026-12-02T11:30:00+08:00");
    expect(() => resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: lunch,
      now: new Date("2026-12-02T11:45:00+08:00"), requiredDatasets: ["quote"],
      stamps: [{ dataset: "quote", asOf: "2026-12-01T11:30:00+08:00", fetchedAt: lunch.toISOString() }] }))
      .toThrowError(/不是目标交易日/);
  });

  it("过期报价被拒", () => {
    expect(() => resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: new Date("2026-12-02T10:00:00+08:00"),
      now: new Date("2026-12-02T10:59:00+08:00"), requiredDatasets: ["quote"], maxAgeMs: 5 * 60_000,
      stamps: [{ dataset: "quote", asOf: "2026-12-02T10:00:00+08:00", fetchedAt: "2026-12-02T10:00:00+08:00" }] }))
      .toThrowError(/已过期/);
  });

  it("30m 只核最新一根：10:50 取到 10:30 收线可通过，不与即时报价强行同分钟", () => {
    const at = new Date("2026-12-02T10:50:14+08:00");
    const result = resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: at, now: at,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"],
      stamps: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T10:50:00+08:00", fetchedAt: at.toISOString() },
        { dataset: "core_indices_30m", asOf: "2026-12-02T10:30:00+08:00", fetchedAt: at.toISOString() },
      ] });
    expect(result.asOf.toISOString()).toBe("2026-12-02T02:50:00.000Z");
  });

  it("30m 序列停更被拒：最新一根之后缺了已走完的区间", () => {
    const at = new Date("2026-12-02T14:30:05+08:00");
    expect(() => resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: at, now: at,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"],
      stamps: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T14:30:00+08:00", fetchedAt: at.toISOString() },
        { dataset: "core_indices_30m", asOf: "2026-12-02T10:30:00+08:00", fetchedAt: at.toISOString() },
      ] })).toThrowError(/30m 区间停在 10:30/);
  });

  it("下午刚开盘时上午最后一根 11:30 不算停更，13:31 仍停在 11:30 才拒", () => {
    const stamps = (at: Date) => [
      { dataset: "core_indices_quote", asOf: "2026-12-02T13:10:00+08:00", fetchedAt: at.toISOString() },
      { dataset: "core_indices_30m", asOf: "2026-12-02T11:30:00+08:00", fetchedAt: at.toISOString() },
    ];
    const early = new Date("2026-12-02T13:10:05+08:00");
    expect(resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: early, now: early,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"], stamps: stamps(early) }).asOf.toISOString())
      .toBe("2026-12-02T05:10:00.000Z");
    const late = new Date("2026-12-02T13:31:00+08:00");
    expect(() => resolveDataAsOf({ tradeDate: "2026-12-02", analysisAt: late, now: late,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"], stamps: stamps(late) }))
      .toThrowError(/30m 区间停在 11:30/);
  });

  it("30m 是否停更按选出这些区间的取数时点判：取数之后才收线的不算缺", () => {
    // 13:29:52 取数时 13:30 那根还没收线，序列停在 11:30 是正常的；全市场快照拉完已是 13:31:10
    const late = new Date("2026-12-02T13:31:10+08:00");
    const input = (selectedAsOf: string) => ({ tradeDate: "2026-12-02",
      analysisAt: new Date("2026-12-02T13:29:50+08:00"), now: late,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"],
      stamps: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T13:29:52+08:00", fetchedAt: "" },
        { dataset: "core_indices_30m", asOf: "2026-12-02T11:30:00+08:00", fetchedAt: "", selectedAsOf },
      ] });
    expect(resolveDataAsOf(input("2026-12-02T13:29:52+08:00")).asOf.toISOString())
      .toBe("2026-12-02T05:29:52.000Z");
    // 取数时点已过 13:31 还停在 11:30，才是真的缺了已走完的区间
    expect(() => resolveDataAsOf(input("2026-12-02T13:31:30+08:00"))).toThrowError(/30m 区间停在 11:30/);
  });
});

describe("逐批校验（Handler 级同款输入）", () => {
  const now = new Date("2026-12-02T10:05:00+08:00");
  const analysisAt = new Date("2026-12-02T10:00:00+08:00");

  it("新报价里夹一条旧批次：必需来源整批拒绝", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    expect(() => validateEveryStamp({ tradeDate: "2026-12-02", analysisAt, now,
      requiredDatasets: ["core_indices_quote"],
      entries: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T10:03:00+08:00" },
        { dataset: "core_indices_quote", asOf: "2026-12-01T10:03:00+08:00" },
      ] })).toThrowError(/不合格批次|非目标交易日/);
  });

  it("未知时点混入必需来源同样拒绝", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    expect(() => validateEveryStamp({ tradeDate: "2026-12-02", analysisAt, now,
      requiredDatasets: ["core_indices_quote"],
      entries: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T10:03:00+08:00" },
        { dataset: "core_indices_quote", asOf: null },
      ] })).toThrowError(/未知时点/);
  });

  it("可选来源坏批次被剔除并记缺，不参与后续推导", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    const result = validateEveryStamp({ tradeDate: "2026-12-02", analysisAt, now,
      requiredDatasets: ["core_indices_quote"],
      entries: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T10:03:00+08:00" },
        { dataset: "all_stocks_quote", asOf: "2026-11-28T09:00:00+08:00" },
      ] });
    expect(result.dropped).toHaveLength(1);
    expect(result.dropped[0]!.dataset).toBe("all_stocks_quote");
  });

  it("午休 12:15 的 11:30 快照可通过逐批校验", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    const result = validateEveryStamp({ tradeDate: "2026-12-02",
      analysisAt: new Date("2026-12-02T11:30:00+08:00"), now: new Date("2026-12-02T12:15:00+08:00"),
      requiredDatasets: ["core_indices_quote"],
      entries: [{ dataset: "core_indices_quote", asOf: "2026-12-02T11:30:00+08:00" }] });
    expect(result.dropped).toHaveLength(0);
  });

  it("30m 当日多根已完成的 K 线不按报价新鲜度逐根判", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    // 10:50 校验：10:00 那根已过去 50 分钟，但它是当日正常走完的区间
    const at = new Date("2026-12-02T10:50:14+08:00");
    const result = validateEveryStamp({ tradeDate: "2026-12-02", analysisAt: at, now: at,
      requiredDatasets: ["core_indices_quote", "core_indices_30m"],
      entries: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T10:50:00+08:00" },
        { dataset: "core_indices_30m", asOf: "2026-12-02T10:00:00+08:00" },
        { dataset: "core_indices_30m", asOf: "2026-12-02T10:30:00+08:00" },
      ] });
    expect(result.dropped).toHaveLength(0);
  });

  it("30m 跨日 K 线仍被拒；结束时刻晚于取数时点的那根由取数器丢弃，门禁不按未来时点判", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    const at = new Date("2026-12-02T10:50:14+08:00");
    const base = { tradeDate: "2026-12-02", analysisAt: at, now: at, requiredDatasets: ["core_indices_30m"] } as const;
    expect(validateEveryStamp({ ...base, entries: [{ dataset: "core_indices_30m", asOf: "2026-12-02T11:00:00+08:00" }] }).dropped)
      .toEqual([]);
    expect(() => validateEveryStamp({ ...base, entries: [{ dataset: "core_indices_30m", asOf: "2026-12-01T10:30:00+08:00" }] }))
      .toThrowError(/非目标交易日/);
  });

  it("午休只要求报价是 11:30，当日已走完的 30m 不必每根都是 11:30", async () => {
    const { validateEveryStamp } = await import("./data-asof.js");
    const result = validateEveryStamp({ tradeDate: "2026-12-02",
      analysisAt: new Date("2026-12-02T11:30:00+08:00"), now: new Date("2026-12-02T12:15:00+08:00"),
      requiredDatasets: ["core_indices_quote", "core_indices_30m"],
      entries: [
        { dataset: "core_indices_quote", asOf: "2026-12-02T11:30:00+08:00" },
        { dataset: "core_indices_30m", asOf: "2026-12-02T10:00:00+08:00" },
        { dataset: "core_indices_30m", asOf: "2026-12-02T11:30:00+08:00" },
      ] });
    expect(result.dropped).toHaveLength(0);
  });
});
