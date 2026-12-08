// 盘中取数器：只做快照标准化，不写日线；目录为空或缺数据集都显式失败，不拿昨收冒充。
import { describe, expect, it, vi } from "vitest";

vi.mock("../../datasource/akshare.js", () => ({
  // 30m 走新浪：测试只验标准化与当日过滤，不连外网
  fetchSina30m: vi.fn(async (req: { code: string; start: string }) => ([
    { date: req.start, time: `${req.start}T10:00:00+08:00`, open: 1, high: 2, low: 0.5, close: 1.5, volume: 10, turnover: 100 },
    { date: "2026-11-28", time: `${req.start}T10:00:00+08:00`, open: 1, high: 2, low: 0.5, close: 1.5, volume: 10, turnover: 100 },
  ])),
}));

vi.mock("../../datasource/hithink.js", () => ({
  fetchSnapshot: vi.fn(async (codes: string[]) => codes.map((code, index) => ({
    code, timestampMs: Date.parse("2026-12-02T02:00:00Z"),
    open: 10 + index, high: 11 + index, low: 9 + index, close: 10.5 + index,
    volume: 1000, turnover: 10000, prevClose: 10,
  }))),
  fetchKline: vi.fn(async (req: { code: string }) => ([
    { date: `${req.code}:10:00`, open: 1, high: 2, low: 0.5, close: 1.5, volume: 10, turnover: 100 },
  ])),
}));

const { createMarketDatasetFetchers } = await import("./market-datasets.js");
const { fetchSina30m } = await import("../../datasource/akshare.js");

const db = (codes: string[]) => ({
  query: async () => ({ rows: codes.map((code) => ({ code })) }),
}) as never;

describe("盘中取数器", () => {
  it("指数快照标准化后带 as_of 与覆盖，不写日线", async () => {
    const fetchers = createMarketDatasetFetchers(db(["000001.SH", "000300.SH"]));
    const result = await fetchers.core_indices_quote({ tradeDate: "2026-12-02", asOf: new Date(), scopeHash: "default", forceRefresh: true });
    const payload = result.payload as Array<{ code: string; as_of: string; close: number }>;
    expect(payload).toHaveLength(2);
    expect(payload[0]!.as_of).toBe("2026-12-02T02:00:00.000Z");
    expect(result.sourceChannel).toBe("hithink");
    expect(result.coverage).toMatchObject({ indices: 2 });
  });

  it("30m 只取当日，按指数展开成行", async () => {
    const fetchers = createMarketDatasetFetchers(db(["000001.SH"]));
    const result = await fetchers.core_indices_30m({ tradeDate: "2026-12-02", asOf: new Date(), scopeHash: "default", forceRefresh: true });
    // 只保留当日那根（前一开市日的被过滤掉）
    expect((result.payload as unknown[]).length).toBe(1);
    // 已完成 30m 用真实区间结束时刻，含日期与时:分
    expect((result.payload as Array<{ time: string }>)[0]!.time).toContain("2026-12-02T10:00:00");
    expect(result.coverage).toMatchObject({ freq: "30m" });
  });

  it("30m 只保留已完成的区间，正在走的那根不进分析", async () => {
    // 10:50 取数：新浪把 10:30–11:00 这根也返回，并标成它的结束时刻 11:00
    vi.mocked(fetchSina30m).mockResolvedValueOnce([
      { date: "2026-12-02", time: "2026-12-02T10:00:00+08:00", open: 1, high: 2, low: 0.5, close: 1.5, volume: 10, turnover: 100 },
      { date: "2026-12-02", time: "2026-12-02T10:30:00+08:00", open: 1, high: 2, low: 0.5, close: 1.6, volume: 10, turnover: 100 },
      { date: "2026-12-02", time: "2026-12-02T11:00:00+08:00", open: 1, high: 2, low: 0.5, close: 1.7, volume: 10, turnover: 100 },
    ]);
    const fetchers = createMarketDatasetFetchers(db(["000001.SH"]));
    const result = await fetchers.core_indices_30m({
      tradeDate: "2026-12-02", asOf: new Date("2026-12-02T10:50:14+08:00"), scopeHash: "default", forceRefresh: true,
    });
    const bars = result.payload as Array<{ time: string; close: number }>;
    expect(bars.map((bar) => bar.time)).toEqual(["2026-12-02T10:00:00+08:00", "2026-12-02T10:30:00+08:00"]);
    expect(result.rowCount).toBe(2);
  });

  it("板块快照按 .TI 目录取数并带相对前收", async () => {
    const fetchers = createMarketDatasetFetchers(db(["885921.TI", "883985.TI"]));
    const result = await fetchers.all_boards_quote({ tradeDate: "2026-12-02", asOf: new Date(), scopeHash: "default", forceRefresh: true });
    const payload = result.payload as Array<{ code: string; ret_1d: number | null; as_of: string }>;
    expect(payload).toHaveLength(2);
    expect(payload[0]!.code).toBe("885921.TI");
    expect(payload[0]!.ret_1d).not.toBeNull();
    expect(result.coverage).toMatchObject({ requested: 2, received: 2 });
  });

  it("目录为空时报错，不返回空壳冒充成功", async () => {
    const fetchers = createMarketDatasetFetchers(db([]));
    await expect(fetchers.core_indices_quote({ tradeDate: "2026-12-02", asOf: new Date(), scopeHash: "default", forceRefresh: true }))
      .rejects.toThrow("指数目录为空");
  });
});

describe("来源时点缺失", () => {
  it("供应商没给 timestamp 时不写 as_of，由门禁按未知拒绝", async () => {
    const { fetchSnapshot } = await import("../../datasource/hithink.js");
    (fetchSnapshot as unknown as { mockResolvedValueOnce: (v: unknown) => void }).mockResolvedValueOnce([
      { code: "000001.SH", timestampMs: Date.now(), timestampKnown: false,
        open: 1, high: 2, low: 1, close: 1.5, volume: 1, turnover: 2, prevClose: 1.4 },
    ]);
    const fetchers = createMarketDatasetFetchers(db(["000001.SH"]));
    const result = await fetchers.core_indices_quote({ tradeDate: "2026-12-02", asOf: new Date(), scopeHash: "default", forceRefresh: true });
    const payload = result.payload as Array<{ as_of: string | null }>;
    expect(payload[0]!.as_of).toBeNull();
  });
});
