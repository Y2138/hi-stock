// P0 确定性计算：分时指标、结构位、板块代表。全部服务端算，缺项显式。
import { describe, expect, it } from "vitest";
import {
  emaSeries, extractStructureLevels, macdCrosses, macdSeries, sectorHighlights, sma,
} from "./market-structure-levels.js";
import type { IndexDailyBar, SectorDigestRow } from "./market-expectation-service.js";

const bar = (date: string, high: number, low: number, close: number, turnover = 100): IndexDailyBar => ({
  code: "000001.SH", name: "上证指数", date, open: low, high, low, close,
  prev_close: close, return_pct: 0, volume: 1, turnover,
  ma5: null, ma10: null, ma20: 3700, ma60: 3600, ref: `market_bar:000001.SH:${date}`,
});

describe("分时指标", () => {
  it("MA 只在样本够时给值", () => {
    expect(sma([1, 2, 3, 4, 5], 5)).toBe(3);
    expect(sma([1, 2, 3], 5)).toBeNull();
  });

  it("EMA 首值取首样本，长度对齐", () => {
    const values = emaSeries([10, 11, 12], 3);
    expect(values).toHaveLength(3);
    expect(values[0]).toBe(10);
    expect(values[2]).toBeGreaterThan(values[1]!);
  });

  it("MACD 样本不足 26 根时全为 null，不硬凑", () => {
    const short = macdSeries(Array.from({ length: 10 }, (_, i) => 100 + i));
    expect(short.every((point) => point.dif === null && point.dea === null)).toBe(true);
    const enough = macdSeries(Array.from({ length: 40 }, (_, i) => 100 + i));
    expect(enough.at(-1)!.dif).not.toBeNull();
  });

  it("金叉死叉只在样本足够时给出，并带时点", () => {
    const times = ["t1", "t2", "t3"];
    const points = [
      { dif: -1, dea: 0, hist: -2 },
      { dif: 0.5, dea: 0.2, hist: 0.6 },
      { dif: 0.1, dea: 0.3, hist: -0.4 },
    ];
    const crosses = macdCrosses(points, times);
    expect(crosses).toEqual([{ at: "t2", type: "golden" }, { at: "t3", type: "dead" }]);
    expect(macdCrosses([{ dif: null, dea: null, hist: null }, { dif: 1, dea: 0, hist: 2 }], times)).toEqual([]);
  });
});

describe("结构位", () => {
  const bars = [
    bar("2026-11-25", 3600, 3550, 3580),
    bar("2026-11-26", 3700, 3560, 3650, 900),
    bar("2026-11-27", 3680, 3600, 3660),
    bar("2026-11-28", 3690, 3610, 3670),
    bar("2026-12-01", 3667, 3640, 3653),
  ];

  it("前高/前低不含当日，带日期；单日高成交只作可选观察", () => {
    const levels = extractStructureLevels("000001.SH", "上证指数", bars, 3650);
    expect(levels.prior_high).toMatchObject({ price: 3700, date: "2026-11-26" });
    expect(levels.prior_low).toMatchObject({ price: 3550, date: "2026-11-25" });
    expect(levels.volume_center_observation).toMatchObject({ date: "2026-11-26" });
    // 连续放量区要求至少两个相邻开市日，这里只有一根放量，所以标缺
    expect(levels.volume_cluster).toBeNull();
    expect(levels.window).toMatchObject({ days: 5, from: "2026-11-25", to: "2026-12-01" });
    // 盘中观察位取当日高低，与波段位分开
    expect(levels.intraday_watch).toMatchObject({ prev_high: 3667, prev_low: 3640, ma20_30m: 3650 });
    expect(levels.ma).toMatchObject({ ma20: 3700, ma60: 3600 });
  });

  it("没有日线时全部留空并写明缺项，不拿 -1% 凑数", () => {
    const levels = extractStructureLevels("000001.SH", "上证指数", [], null);
    expect(levels.prior_high).toBeNull();
    expect(levels.volume_cluster).toBeNull();
    expect(levels.note).toContain("缺项");
  });
});

describe("板块代表", () => {
  const row = (code: string, type: "industry" | "concept", ret: number, turnover: number): SectorDigestRow => ({
    code, name: code, type, ret_1d: ret, rel_1d: ret, advance_ratio: 0.5,
    coverage: "evaluable", close: 100, turnover, ref: `sector:${code}:2026-12-01`,
  });
  const sectors = [
    row("A", "industry", 3, 1000), row("B", "industry", -2, 900), row("C", "industry", 1, 800),
    row("X", "concept", 5, 700), row("Y", "concept", -4, 650), row("Z", "concept", 0.5, 50),
  ];

  it("行业与概念各给领涨领跌，缩略排名按成交额", () => {
    const highlights = sectorHighlights(sectors, 2);
    expect(highlights.industry_leaders[0]!.code).toBe("A");
    expect(highlights.industry_laggards[0]!.code).toBe("B");
    expect(highlights.ranking[0]).toBe("A:3");
    expect(highlights.counts).toEqual({ industry: 3, concept: 3 });
  });

  it("高成交概念优先：低成交小板块不占代表位", () => {
    const highlights = sectorHighlights(sectors, 2);
    const conceptCodes = [...highlights.concept_leaders, ...highlights.concept_laggards].map((item) => item.code);
    expect(conceptCodes).toContain("X");
    expect(conceptCodes).toContain("Y");
    expect(highlights.note).toContain("已冻结");
  });
});

describe("连续放量区", () => {
  const series = (turnovers: number[]) => turnovers.map((turnover, i) =>
    bar(`2026-11-${String(20 + i).padStart(2, "0")}`, 3660, 3640, 3650, turnover));

  it("至少两个相邻放量日才成区间，并给起止、口径与引用", async () => {
    const { continuousVolumeCluster } = await import("./market-structure-levels.js");
    // 均值约 100，阈值 120：最后两天 200/180 连续放量
    const cluster = continuousVolumeCluster(series([80, 90, 100, 110, 200, 180]))!;
    expect(cluster).not.toBeNull();
    expect(cluster.days).toBe(2);
    expect(cluster.from).toBe("2026-11-24");
    expect(cluster.to).toBe("2026-11-25");
    expect(cluster.refs).toHaveLength(2);
    expect(cluster.basis).toContain("×1.2");
  });

  it("孤立放量不成区间：退回 null，不拿单日冒充", async () => {
    const { continuousVolumeCluster } = await import("./market-structure-levels.js");
    expect(continuousVolumeCluster(series([80, 90, 500, 100, 110]))).toBeNull();
  });

  it("样本太少或缺量额时标缺", async () => {
    const { continuousVolumeCluster } = await import("./market-structure-levels.js");
    expect(continuousVolumeCluster(series([100, 200]))).toBeNull();
    expect(continuousVolumeCluster(series([0, 0, 0]))).toBeNull();
  });
});

describe("情绪类板块分类", () => {
  it("按名称判定，不按 883 前缀猜", async () => {
    const { isSentimentBoard } = await import("./market-structure-levels.js");
    expect(isSentimentBoard({ code: "883900.TI", name: "昨日涨停", type: "concept" })).toBe(true);
    expect(isSentimentBoard({ code: "883901.TI", name: "昨日连板", type: "concept" })).toBe(true);
    // 883 前缀但不是情绪类：不能误判
    expect(isSentimentBoard({ code: "883001.TI", name: "白酒", type: "industry" })).toBe(false);
    expect(isSentimentBoard({ code: "881155.TI", name: "银行", type: "industry" })).toBe(false);
  });

  it("情绪类单列，不进行业/概念代表", async () => {
    const { sectorHighlights } = await import("./market-structure-levels.js");
    const rows = [
      { code: "S1", name: "昨日涨停", type: "concept" as const, ret_1d: 5, rel_1d: 5, advance_ratio: 1, coverage: "evaluable", close: 1, turnover: 900, ref: "sector:S1" },
      { code: "A1", name: "银行", type: "industry" as const, ret_1d: 1, rel_1d: 1, advance_ratio: 0.6, coverage: "evaluable", close: 1, turnover: 800, ref: "sector:A1" },
    ];
    const highlights = sectorHighlights(rows, 5);
    expect(highlights.sentiment.map((row) => row.code)).toEqual(["S1"]);
    expect(highlights.industry_leaders.every((row) => row.code !== "S1")).toBe(true);
    expect(highlights.note).toContain("情绪类板块");
  });
});

describe("观察指数范围", () => {
  it("观察三指数只进事实读取，不进五指数正式门槛", async () => {
    const { FIVE_INDICES, OBSERVATION_INDICES, MARKET_FACT_INDICES } = await import("./market-indices.js");
    expect(OBSERVATION_INDICES.map((item) => item.code)).toEqual(["000016.SH", "000905.SH", "399001.SZ"]);
    expect(MARKET_FACT_INDICES).toHaveLength(FIVE_INDICES.length + OBSERVATION_INDICES.length);
    // 正式门槛仍只看五指数
    expect(FIVE_INDICES.map((item) => item.code)).not.toContain("000016.SH");
    expect(FIVE_INDICES.map((item) => item.code)).not.toContain("000905.SH");
  });
});

describe("情绪趋势与晋级率", () => {
  const up = (id: string, streak: number | null) => ({ instrument_id: id, streak_count: streak, is_st: false });

  it("晋级=次日仍涨停且连续天数恰好 +1，分母是前一日可核标的", async () => {
    const { promotionBetween } = await import("./market-sentiment.js");
    const stat = promotionBetween(
      [up("1", 1), up("2", 2), up("3", 1)],
      [up("1", 2), up("2", 2), up("4", 1)],
      "2026-11-30", "2026-12-01", "success", "success",
    );
    expect(stat.denominator).toBe(3);
    // 只有 1 号晋级：2 号还在名单但天数没变，3 号没在次日名单
    expect(stat.promoted).toBe(1);
    expect(stat.rate_pct).toBe(33.33);
    expect(stat.by_tier?.find((tier) => tier.tier === "首板")).toMatchObject({ denominator: 2, promoted: 1 });
  });

  it("前一日未成功采集时标缺，不按 0 计", async () => {
    const { promotionBetween } = await import("./market-sentiment.js");
    const stat = promotionBetween([], [up("1", 2)], "2026-11-26", "2026-11-27", "missing", "success");
    expect(stat.denominator).toBeNull();
    expect(stat.rate_pct).toBeNull();
    expect(stat.missing).toContain("2026-11-26 涨停名单");
    expect(stat.note).toContain("缺项");
  });

  it("前一日采集成功且确无涨停时，分母为 0 且不是缺项", async () => {
    const { promotionBetween } = await import("./market-sentiment.js");
    const stat = promotionBetween([], [up("1", 1)], "2026-11-28", "2026-12-01", "success", "success");
    expect(stat.denominator).toBe(0);
    expect(stat.rate_pct).toBeNull();
    expect(stat.missing).toHaveLength(0);
    expect(stat.note).toContain("不是缺项");
  });

  it("当日缺涨停名单时，不能将晋级率记成零", async () => {
    const { promotionBetween } = await import("./market-sentiment.js");
    const stat = promotionBetween([up("1", 1)], [], "2026-11-30", "2026-12-01", "success", "failed");
    expect(stat).toMatchObject({ denominator: 1, promoted: null, rate_pct: null, missing: ["2026-12-01 涨停名单"] });
  });

  it("多日梯队快照只提供目标日实际梯队，名单缺失仍保留空值", async () => {
    const { readLimitDay } = await import("./market-sentiment.js");
    const db = { query: async (sql: string) => ({ rows: sql.includes("market_limit_ladder_snapshot")
      ? [{ ladder: { item: [{ date: "2026-12-02", boards: { two_board: [] } },
        { date: "2026-12-01", boards: { two_board: [{ board_num: 2 }], six_board: [] } }] } }]
      : [{ dataset: "limit_up", n: 0, status: "failed" }, { dataset: "limit_down", n: 0, status: "success" }] }) };
    expect(await readLimitDay(db as never, "2026-12-01")).toMatchObject({ limit_up: null, limit_down: 0,
      coverage: { limit_ladder: "success" }, ladder: { two_board: 1, six_board: 0 }, highest_board: 2 });
  });
});
