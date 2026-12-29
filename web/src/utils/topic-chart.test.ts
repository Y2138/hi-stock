// 主题研究页面纯函数单测：主题分组、归一化走势、推荐度折线与四面读数解析。
import { describe, expect, it } from "vitest";
import {
  alignSeriesToAxis,
  anchorLabel,
  axisTicks,
  buildPolyline,
  formatPct,
  formatPrice,
  formatScore,
  formatBeijingMinute,
  groupTopics,
  isRunActive,
  latestChangePct,
  mailBadge,
  markdownBlocks,
  markdownPlainText,
  normalizeSeries,
  normalizedPoints,
  parseFourDims,
  parseGaps,
  parseHighlights,
  parseMetrics,
  resistanceKindText,
  runStatusLabel,
  scoreBand,
  seriesToneClass,
  signedArrow,
  singlePoints,
  stepX,
  toneOf,
  unionDates,
  valueRange,
  verdictLabel,
  verdictTone,
  chainRoleLabel,
  cycleStageLabel,
  cycleStageTone,
  divergenceLabel,
  divergenceTone,
  driverModeLabel,
  formatSignedPct,
  spreadTrendLabel,
  stanceLabel,
  stanceTone,
  termStructureLabel,
  termStructureTone,
  triggerKindLabel,
  maPositionText,
  rrText,
  type TopicListRow,
} from "./topic-chart.js";

function row(partial: Partial<TopicListRow> & { topic_code: string }): TopicListRow {
  return {
    name: partial.topic_code,
    job_code: "topic_nonferrous",
    branch_id: partial.topic_code,
    category: "commodity",
    latest_date: "2026-12-09",
    symbol_count: 3,
    top_score: null,
    verdict_counts: { worth_entry: 0, small_try: 0, watch: 0, avoid: 0 },
    verdict_count: 0,
    latest_run_id: "",
    run_status: "",
    ...partial,
  };
}

describe("主题分组", () => {
  it("有色金属四条分支合成一组，其余任务各成一组并保持接口顺序", () => {
    const groups = groupTopics([
      row({ topic_code: "copper", name: "铜" }),
      row({ topic_code: "lithium", name: "锂" }),
      row({ topic_code: "gold", name: "金" }),
      row({ topic_code: "aluminum", name: "铝" }),
      row({ topic_code: "steel", name: "钢铁", job_code: "topic_steel", branch_id: "main" }),
      row({ topic_code: "pv", name: "光伏设备", job_code: "topic_pv", branch_id: "main" }),
      row({ topic_code: "livestock", name: "养殖", job_code: "topic_livestock", branch_id: "main" }),
      row({ topic_code: "electronics", name: "消费电子", job_code: "topic_electronics", branch_id: "main" }),
    ]);
    expect(groups).toHaveLength(5);
    expect(groups[0]!.label).toBe("有色金属");
    expect(groups[0]!.topics.map((t) => t.name)).toEqual(["铜", "锂", "金", "铝"]);
    expect(groups.slice(1).map((g) => g.label)).toEqual(["钢铁", "光伏设备", "养殖", "消费电子"]);
    const total = groups.reduce((sum, g) => sum + g.topics.length, 0);
    expect(total).toBe(8);
  });

  it("空列表返回空分组", () => {
    expect(groupTopics([])).toEqual([]);
  });
});

describe("运行状态", () => {
  it("只有在途状态标点", () => {
    expect(isRunActive("running")).toBe(true);
    expect(isRunActive("PRE CHECKING".replace(" ", ""))).toBe(true);
    expect(isRunActive("prechecking")).toBe(true);
    expect(isRunActive("success")).toBe(false);
    expect(isRunActive("failed")).toBe(false);
    expect(isRunActive("")).toBe(false);
  });

  it("状态中文标签与未知值回退", () => {
    expect(runStatusLabel("")).toBe("未运行");
    expect(runStatusLabel("success")).toBe("已完成");
    expect(runStatusLabel("running")).toBe("执行中");
    expect(runStatusLabel("weird")).toBe("weird");
  });
});

describe("归一化走势", () => {
  it("起点归一化为 0%，涨跌幅按首值算", () => {
    expect(normalizeSeries([10, 11, 9])).toEqual([0, 10, -10]);
  });

  it("空序列与非法基准给空数组", () => {
    expect(normalizeSeries([])).toEqual([]);
    expect(normalizeSeries([0, 1])).toEqual([]);
    expect(normalizeSeries([-1, 1])).toEqual([]);
  });

  it("最新涨跌幅取末点，点数不足给 null", () => {
    expect(latestChangePct([100, 102.345])).toBe(2.34);
    expect(latestChangePct([100])).toBe(null);
    expect(latestChangePct([])).toBe(null);
  });

  it("统一日期轴取并集并升序", () => {
    const dates = unionDates([
      { dates: ["2026-12-08", "2026-12-09"] },
      { dates: ["2026-12-07", "2026-12-09"] },
    ]);
    expect(dates).toEqual(["2026-12-07", "2026-12-08", "2026-12-09"]);
  });

  it("按统一日期轴对齐：缺日为 null，保住断点不补零", () => {
    expect(alignSeriesToAxis(["d1", "d2", "d3"], ["d1", "d3"], [10, 12])).toEqual([10, null, 12]);
  });

  it("归一化点按各序列首个非空值做基准", () => {
    expect(normalizedPoints(["d1", "d2", "d3"], ["d2", "d3"], [50, 55])).toEqual([null, 0, 10]);
  });

  it("tone 由相对起点正负决定", () => {
    expect(toneOf(1.2)).toBe("up");
    expect(toneOf(-0.1)).toBe("down");
    expect(toneOf(0)).toBe("flat");
    expect(toneOf(null)).toBe("flat");
  });

  it("折线配色循环取色", () => {
    expect(seriesToneClass(0)).toBe("series-a");
    expect(seriesToneClass(6)).toBe("series-a");
    expect(seriesToneClass(2)).toBe("series-c");
  });
});

describe("折线几何", () => {
  const box = { width: 100, height: 50, padTop: 5, padBottom: 5, padLeft: 0, padRight: 0 };

  it("固定 0–100 域：值 100 落在顶边、0 落在底边", () => {
    const path = buildPolyline([{ x: 0, y: 100 }, { x: 1, y: 0 }], box, { min: 0, max: 100 });
    expect(path).toEqual(["0,5 100,45"]);
  });

  it("缺数处断开成多段，不跨断点连线", () => {
    const path = buildPolyline(
      [{ x: 0, y: 50 }, null, { x: 0.5, y: 60 }, { x: 1, y: 70 }],
      box,
      { min: 0, max: 100 },
    );
    expect(path).toHaveLength(2);
    expect(path[1]).toBe("50,21 100,17");
  });

  it("首尾单点额外产出圆点坐标", () => {
    const dots = singlePoints([{ x: 0, y: 50 }, null, { x: 1, y: 70 }], box, { min: 0, max: 100 });
    expect(dots).toEqual([{ x: 0, y: 25 }, { x: 100, y: 17 }]);
  });

  it("只有一天时横坐标居中", () => {
    expect(stepX(0, 1)).toBe(0.5);
    expect(stepX(0, 3)).toBe(0);
    expect(stepX(2, 3)).toBe(1);
  });

  it("固定域原样返回；自适应域留呼吸位", () => {
    expect(valueRange([1, 2], { min: 0, max: 100 })).toEqual({ min: 0, max: 100 });
    const range = valueRange([10, 20]);
    expect(range.min).toBeLessThan(10);
    expect(range.max).toBeGreaterThan(20);
  });

  it("全平序列给最小跨度，空序列给 -1..1", () => {
    expect(valueRange([5, 5])).toEqual({ min: 3.92, max: 6.08 });
    expect(valueRange([])).toEqual({ min: -1, max: 1 });
    expect(valueRange([null, null])).toEqual({ min: -1, max: 1 });
  });

  it("刻度按档数均分", () => {
    expect(axisTicks({ min: 0, max: 100 }, 4)).toEqual([0, 25, 50, 75, 100]);
  });
});

describe("数值格式化", () => {
  it("价格保留两位，缺数给破折号", () => {
    expect(formatPrice(12.345)).toBe("12.35");
    expect(formatPrice(null)).toBe("—");
    expect(formatPrice(Number.NaN)).toBe("—");
  });

  it("百分比带符号", () => {
    expect(formatPct(1.234)).toBe("+1.23%");
    expect(formatPct(-0.4)).toBe("-0.40%");
    expect(formatPct(0)).toBe("0.00%");
    expect(formatPct(undefined)).toBe("—");
  });

  it("涨跌双编码：方向符号 + 正负号", () => {
    expect(signedArrow(2.1)).toBe("▲ +2.10%");
    expect(signedArrow(-1)).toBe("▼ -1.00%");
    expect(signedArrow(0)).toBe("— 0.00%");
    expect(signedArrow(null)).toBe("—");
  });

  it("推荐度取整，缺数给破折号", () => {
    expect(formatScore(72.4)).toBe("72");
    expect(formatScore(null)).toBe("—");
  });

  it("推荐度分档", () => {
    expect(scoreBand(92)).toBe("high");
    expect(scoreBand(70)).toBe("high");
    expect(scoreBand(45)).toBe("mid");
    expect(scoreBand(44)).toBe("low");
    expect(scoreBand(null)).toBe("none");
  });

  it("均线位置与盈亏比空值给明确缺项文案", () => {
    expect(maPositionText("")).toBe("均线位置缺项");
    expect(maPositionText("20 日线上方")).toBe("20 日线上方");
    expect(rrText("  ")).toBe("盈亏比待算");
  });
});

describe("结论与锚定", () => {
  it("四档结论文案与语气", () => {
    expect(verdictLabel("worth_entry")).toBe("值得入场");
    expect(verdictLabel("small_try")).toBe("可小仓试");
    expect(verdictLabel("watch")).toBe("观察");
    expect(verdictLabel("avoid")).toBe("不入场");
    expect(verdictLabel("other")).toBe("未知结论");
    expect(verdictTone("worth_entry")).toBe("strong");
    expect(verdictTone("avoid")).toBe("muted");
    expect(verdictTone("watch")).toBe("neutral");
  });

  it("锚定类型徽章", () => {
    expect(anchorLabel("direct")).toBe("直锚");
    expect(anchorLabel("ref")).toBe("弱锚");
    expect(anchorLabel("")).toBe("无锚");
    expect(anchorLabel("custom")).toBe("custom");
  });
});

describe("四面读数", () => {
  it("按中文与英文键名归一成固定四条顺序", () => {
    const dims = parseFourDims({
      基本面: "矿端加工费回升，冶炼毛利修复",
      技术面: { reading: "站上 MA20，量能温和放大", evidence: ["8 月放量密集区", "MA60 上穿"] },
      消息面: ["铜精矿 TC 连续两周回升", "美元指数回落"],
      盈亏比: "2.3 : 1",
    });
    expect(dims.map((d) => d.label)).toEqual(["基本面", "技术面", "消息面", "盈亏比"]);
    expect(dims[0]!.reading).toContain("加工费");
    expect(dims[1]!.reading).toContain("MA20");
    expect(dims[1]!.evidence).toHaveLength(2);
    expect(dims[2]!.reading).toContain("TC");
    expect(dims[3]!.reading).toBe("2.3 : 1");
  });

  it("未提交的面给空读数，不编造内容", () => {
    const dims = parseFourDims({ fundamental: "中性" });
    expect(dims).toHaveLength(4);
    expect(dims[1]!.reading).toBe("");
    expect(dims[1]!.evidence).toEqual([]);
  });

  it("raw 非法时仍返回四条空读数", () => {
    expect(parseFourDims(null).every((d) => d.reading === "")).toBe(true);
    expect(parseFourDims("oops")).toHaveLength(4);
  });
});

describe("缺项与要点", () => {
  it("缺项字符串与对象混排都归一", () => {
    expect(parseGaps(["缺季度产量", { message: "铜仓单序列待核" }, "", null])).toEqual([
      "缺季度产量",
      "铜仓单序列待核",
    ]);
  });

  it("非数组给空", () => {
    expect(parseGaps(null)).toEqual([]);
    expect(parseGaps("x")).toEqual([]);
  });

  it("简报要点兼容字符串与对象", () => {
    expect(parseHighlights(["铜锂联动", { text: "金价新高" }, { title: "钢铁缺成本" }, ""])).toEqual([
      "铜锂联动",
      "金价新高",
      "钢铁缺成本",
    ]);
  });
});

describe("技术明细", () => {
  it("读取指标字段并保留缺项为破折号", () => {
    const view = parseMetrics({
      trade_date: "2026-12-09",
      ma20: 12.3,
      ma60: 11.9,
      atr14: 0.42,
      high20: 13.5,
      low20: 11.2,
      volume_ratio: 1.83,
      resistance_target: 15.1,
      resistance_kind: "prior_high",
      target_open: false,
      over_range: true,
      resonance: true,
      support_levels: [
        { kind: "confirmed_low", label: "最近确认低点", price: 11.9, rr: 2.31 },
        { kind: "ma60", label: "MA60", price: 11.6, rr: null },
        { kind: "", price: 1 },
      ],
    });
    expect(view.ma20).toBe("12.30");
    expect(view.volumeRatio).toBe("1.83×");
    expect(view.overRange).toBe(true);
    expect(view.supports).toHaveLength(2);
    expect(view.supports[0]!.label).toBe("最近确认低点");
    expect(view.supports[1]!.rr).toBe("—");
  });

  it("空 metrics 不抛错，全部给缺项", () => {
    const view = parseMetrics({});
    expect(view.ma20).toBe("—");
    expect(view.supports).toEqual([]);
    expect(view.tradeDate).toBe("");
  });

  it("强压力位来源文案", () => {
    expect(resistanceKindText("prior_high")).toBe("250 日确认前高");
    expect(resistanceKindText("dense_vwap")).toBe("连续放量密集区中枢");
    expect(resistanceKindText("")).toBe("来源未标注");
  });
});

describe("日期与简报", () => {
  it("邮件状态徽章", () => {
    expect(mailBadge("sent")).toEqual({ label: "邮件已发送", tone: "ok" });
    expect(mailBadge("failed").tone).toBe("danger");
    expect(mailBadge("pending").tone).toBe("warn");
    expect(mailBadge("").label).toBe("邮件状态未记录");
  });

  it("Markdown 转纯文本", () => {
    expect(markdownPlainText("## 今日结论\n**铜** 走强")).toBe("今日结论\n铜 走强");
    expect(markdownPlainText("")).toBe("");
  });

  it("Markdown 切段保留标题与列表层级", () => {
    const blocks = markdownBlocks("## 一、结论\n- **铜**走强\n补充说明");
    expect(blocks).toEqual([
      { kind: "heading", text: "一、结论" },
      { kind: "bullet", text: "铜走强" },
      { kind: "text", text: "补充说明" },
    ]);
  });

  it("时间戳按北京时间截到分钟", () => {
    expect(formatBeijingMinute("2026-12-10T13:05:00Z")).toBe("2026-12-10 21:05");
    expect(formatBeijingMinute(null)).toBe("—");
  });
});

describe("周期研究分组与格式化", () => {
  it("新版周期主题按 category 归为 4 大分组", () => {
    const groups = groupTopics([
      row({ topic_code: "copper", name: "铜", job_code: "workbench_cyclical_weekly", category: "metals" }),
      row({ topic_code: "aluminum", name: "铝", job_code: "workbench_cyclical_weekly", category: "metals" }),
      row({ topic_code: "steel", name: "黑色钢铁", job_code: "workbench_cyclical_weekly", category: "energy" }),
      row({ topic_code: "potash", name: "钾肥", job_code: "workbench_cyclical_weekly", category: "agri" }),
      row({ topic_code: "pv", name: "光伏", job_code: "workbench_cyclical_weekly", category: "capacity" }),
    ]);
    expect(groups.map((g) => g.label)).toEqual(["有色与能源金属", "能源与黑色", "农化与农牧", "产能与运价周期"]);
    expect(groups[0]!.topics.map((t) => t.name)).toEqual(["铜", "铝"]);
  });

  it("周期象限、期限结构、背离、角色、定性与触发标签准确", () => {
    expect(driverModeLabel("capacity")).toBe("产能驱动");
    expect(driverModeLabel("futures")).toBe("期货驱动");
    expect(cycleStageLabel("bottoming")).toBe("左侧筑底");
    expect(cycleStageTone("bottoming")).toBe("accent");
    expect(cycleStageLabel("recovery")).toBe("右侧复苏");
    expect(cycleStageTone("overheating")).toBe("danger");
    expect(termStructureLabel("backwardation")).toBe("Back 升水");
    expect(termStructureTone("backwardation")).toBe("danger");
    expect(termStructureLabel("contango")).toBe("Contango 贴水");
    expect(termStructureTone("contango")).toBe("ok");
    expect(divergenceLabel("bottom_divergence")).toBe("底部抗跌");
    expect(divergenceTone("bottom_divergence")).toBe("accent");
    expect(divergenceLabel("top_divergence")).toBe("高位滞涨");
    expect(spreadTrendLabel("expanding")).toBe("扩张");
    expect(chainRoleLabel("cost_leader")).toBe("低成本龙头");
    expect(stanceLabel("left_watch")).toBe("左侧跟踪");
    expect(stanceTone("right_entry")).toBe("strong");
    expect(triggerKindLabel("weekly")).toBe("周度研究");
    expect(formatSignedPct(3.456)).toBe("▲ +3.46%");
    expect(formatSignedPct(-2.1)).toBe("▼ -2.10%");
    expect(formatSignedPct(null)).toBe("—");
  });
});
