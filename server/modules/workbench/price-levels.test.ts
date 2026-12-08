// 大盘预期的交易日视角与点位口径：#1552 反例、12-01→12-02、周五→周一、盘前两版同前收。
import { describe, expect, it } from "vitest";
import {
  assertMarketLevels, givebackPct, historicalLevels, normalizeLevels,
  pctVsBaseline, priorGain, referenceLadder, validateLevels,
} from "./price-levels.js";
import { buildMarketPrompt } from "./market-executor.js";
import { attachLevelPcts } from "./market-expectation-service.js";
import { requestOutputBudget } from "./agent-tool-loop.js";
import type { IndexFact, MarketAgentRun } from "./market-expectation-service.js";

// 2026-11-30（周五）上证：开 3600.54、低 3592.51、高 3674.49、收 3674.49
const SH = (over: Partial<IndexFact> = {}): IndexFact => ({
  code: "000001.SH", name: "上证指数",
  open: 3600.54, high: 3674.49, low: 3592.51, close: 3674.49, prev_close: 3606.49,
  return_pct: 1.89, ref: "market_bar:000001.SH:2026-11-30", ...over,
});
const fact = SH();

describe("相对前收的幅度与服务端参考阶梯", () => {
  it("幅度按适用日前收算，四舍五入到两位", () => {
    expect(pctVsBaseline(3674.49, 3674.49)).toBe(0);
    expect(pctVsBaseline(3600.54, 3674.49)).toBe(-2.01);
    expect(pctVsBaseline(3592.51, 3674.49)).toBe(-2.23);
    expect(pctVsBaseline(null, 3674.49)).toBeNull();
    expect(pctVsBaseline(100, 0)).toBeNull();
  });

  it("参考阶梯直接给出相对前收的价位，省掉模型自己做除法", () => {
    const ladder = referenceLadder(3674.49)!;
    expect(ladder["0%"]).toBe(3674.49);
    expect(ladder["-1%"]).toBe(3637.75);
    expect(ladder["+1%"]).toBe(3711.23);
  });

  it("历史结构位带日期与相对前收幅度，昨日开盘就是 -2.01%", () => {
    const history = historicalLevels(fact, "2026-11-30", 3674.49) as Record<string, { price: number; source_date: string; pct: number }>;
    expect(history.open).toMatchObject({ price: 3600.54, source_date: "2026-11-30", pct: -2.01 });
    expect(history.low).toMatchObject({ price: 3592.51, pct: -2.23 });
    expect(history.close).toMatchObject({ price: 3674.49, pct: 0 });
  });

  it("归一化只补幅度，不改模型给的文字", () => {
    const levels = normalizeLevels({ pullback: { label: "回踩", low: 3656, high: 3674 } }, 3674.49)!;
    expect(levels.pullback).toMatchObject({ label: "回踩", low: 3656, high: 3674, pct_low: -0.5, pct_high: -0.01 });
    expect(normalizeLevels({ pullback: { label: "空" } }, 3674.49)).toBeUndefined();
  });
});

describe("#1552 反例：回吐昨日全部涨幅却当成浅回踩", () => {
  const base = (levels: NonNullable<import("./market-expectation-service.js").ScenarioLevels>, key: "base"|"bull"|"bear" = "base", pathHint = "小幅高开或平开后横盘震荡，收盘涨跌幅有限。") => validateLevels({
    levels, scenarioKey: key, pathHint,
    fact, barDate: "2026-11-30", baseline: 3674.49, forDate: "2026-12-01",
  });

  it("3600.54 相对 3674.49 是 -2.01%，回吐昨日涨幅 108.75%", () => {
    expect(pctVsBaseline(3600.54, 3674.49)).toBe(-2.01);
    expect(priorGain(fact)).toBe(68);
    expect(givebackPct(3600.54, fact)).toBe(108.75);
  });

  it("深浅由模型按行情判断：回吐比例只做说明，不拒收", () => {
    // 同一个 3600.54，无论标成回踩还是深回撤，都不再因比例被拦
    expect(base({ pullback: { label: "回踩支撑", price: 3600.54 } })).toEqual([]);
    expect(base({ pullback: { label: "深回撤观察", low: 3592.51, high: 3600.54, source: "bar_low", source_date: "2026-11-30" } })).toEqual([]);
    expect(base({ pullback: { label: "回踩", price: 3592.51 } }, "bear", "低开反抽失败继续走弱。")).toEqual([]);
  });

  it("昨日只涨 0.10% 时，全部回吐也不该被逼成深回撤", () => {
    // 100 → 100.10，回到 100.00 只是距前收 -0.10%
    const thinGain = SH({ prev_close: 100, close: 100.1, open: 100.05, low: 99.9, high: 100.2 });
    expect(priorGain(thinGain)).toBeCloseTo(0.1, 5);
    expect(givebackPct(100, thinGain)).toBe(100);
    expect(pctVsBaseline(100, 100.1)).toBe(-0.1);
    expect(validateLevels({
      levels: { pullback: { label: "回踩", price: 100 } },
      scenarioKey: "base", pathHint: "平开后横盘震荡", fact: thinGain,
      barDate: "2026-11-30", baseline: 100.1, forDate: "2026-12-01",
    })).toEqual([]);
  });

  it("前日没涨时不算回吐比例，也不套规则", () => {
    const downDay = SH({ prev_close: 3700, close: 3674.49, return_pct: -0.69 });
    expect(priorGain(downDay)).toBeNull();
    expect(validateLevels({
      levels: { pullback: { label: "回踩", price: 3600.54 } },
      scenarioKey: "base", pathHint: "横盘", fact: downDay,
      barDate: "2026-11-30", baseline: 3674.49, forDate: "2026-12-01",
    })).toEqual([]);
  });

  it("前收附近的价位任何情景都通过：不套统一幅度门禁", () => {
    expect(base({ pullback: { label: "回踩", low: 3656, high: 3670 } })).toEqual([]);
    expect(base({ pullback: { label: "回踩", price: 3640 } })).toEqual([]);
  });

  it("平开可以之后深跌：只有开盘叙述不会触发拒收", () => {
    expect(base({ open: { label: "平开", direction: "平开", price: 3676 }, pullback: { label: "深回撤观察", price: 3592.51, note: "深回撤" } },
      "base", "平开后盘中大幅回落。")).toEqual([]);
  });

  it("声称引用昨日结构位，数值必须真的是那天的数", () => {
    const fabricated = base({ pullback: { label: "回踩", price: 3650, source: "bar_open", source_date: "2026-11-30" } });
    expect(fabricated.map((i) => i.code)).toContain("LEVEL_SOURCE_VALUE_MISMATCH");
    // 真实的历史位都对得上
    expect(base({ pullback: { label: "深回撤观察", low: 3592.51, high: 3600.54, source: "bar_low", source_date: "2026-11-30" } })).toEqual([]);
  });

  it("开盘假设不能拿昨日开盘当锚；方向和价位符号必须一致", () => {
    expect(base({ open: { label: "平开", price: 3600.54, source: "bar_open", source_date: "2026-11-30" } })
      .map((i) => i.code)).toContain("LEVEL_OPEN_BASIS_INVALID");
    expect(base({ open: { label: "高开", direction: "高开", price: 3600.54 } }).map((i) => i.code))
      .toContain("LEVEL_DIRECTION_MISMATCH");
    expect(base({ open: { label: "低开", direction: "低开", price: 3700 } }).map((i) => i.code))
      .toContain("LEVEL_DIRECTION_MISMATCH");
    // 平开不卡幅度，只要求方向自洽
    expect(base({ open: { label: "平开", direction: "平开", price: 3676 } })).toEqual([]);
    // 区间方向：高开却整段低于前收，或平开区间不跨前收，都算矛盾
    expect(base({ open: { label: "高开", direction: "高开", low: 3600, high: 3650 } }).map((i) => i.code))
      .toContain("LEVEL_DIRECTION_MISMATCH");
    expect(base({ open: { label: "平开", direction: "平开", low: 3700, high: 3720 } }).map((i) => i.code))
      .toContain("LEVEL_DIRECTION_MISMATCH");
    expect(base({ open: { label: "平开", direction: "平开", low: 3660, high: 3690 } })).toEqual([]);
  });

  it("引用历史结构位必须带日期，且不能标成适用日", () => {
    expect(base({ pullback: { label: "回踩", price: 3660, source: "bar_low" } }).map((i) => i.code))
      .toContain("LEVEL_SOURCE_DATE_REQUIRED");
    expect(base({ pullback: { label: "回踩", price: 3660, source: "bar_low", source_date: "2026-12-01" } }).map((i) => i.code))
      .toContain("LEVEL_SOURCE_DATE_FUTURE");
  });

  it("不给 levels 不算错：宁可待核也不编价位", () => {
    expect(base(undefined as never)).toEqual([]);
    expect(() => assertMarketLevels(
      { facts: [fact], bar_date: "2026-11-30", for_date: "2026-12-01" },
      { index_code: "000001.SH", scenarios: [{ key: "base", path_hint: "横盘" }] },
    )).not.toThrow();
  });
});

describe("落库时补相对前收的幅度", () => {
  it("按该指数前收算，页面直接显示不靠自己算", () => {
    const scenarios = attachLevelPcts([{
      key: "base", label: "基准", probability: 52, path_hint: "p", invalidation: "i",
      levels: {
        open: { label: "小幅高开", price: 3680 },
        pullback: { label: "回踩", low: 3656, high: 3674 },
        invalidation: { label: "失效", price: 3592.51, source: "bar_low", source_date: "2026-11-30" },
      },
    }], fact)!;
    expect(scenarios[0]!.levels!.open).toMatchObject({ pct: 0.15 });
    expect(scenarios[0]!.levels!.pullback).toMatchObject({ pct_low: -0.5, pct_high: -0.01 });
    expect(scenarios[0]!.levels!.invalidation).toMatchObject({ pct: -2.23 });
  });

  it("没有事实或没有 levels 时原样返回，不编数字", () => {
    const base = [{ key: "base" as const, label: "基准", probability: 100, path_hint: "p", invalidation: "i" }];
    expect(attachLevelPcts(base, undefined)).toEqual(base);
    expect(attachLevelPcts([{ ...base[0]!, levels: { open: { label: "x" } } }], fact)![0]!.levels).toBeUndefined();
  });
});

describe("提交前校验入口", () => {
  const scope = { facts: [fact], bar_date: "2026-11-30", for_date: "2026-12-01" };
  const submission = (levels: unknown) => ({
    index_code: "000001.SH",
    scenarios: [{ key: "base", path_hint: "小幅高开后横盘震荡", levels }],
  });

  it("把昨日开盘当适用日开盘锚时按码拒收，模型能据此改", () => {
    try {
      assertMarketLevels(scope, submission({ open: { label: "小幅高开", price: 3600.54, source: "bar_open", source_date: "2026-11-30" } }));
      throw new Error("本应拒收");
    } catch (error) {
      expect((error as { code?: string }).code).toBe("LEVEL_OPEN_BASIS_INVALID");
      // 报错要带上具体数字，模型才知道差多少
      expect((error as Error).message).toContain("3674.49");
    }
  });

  it("缺少该指数事实时不在这里拦（缺指数由提交服务判）", () => {
    expect(() => assertMarketLevels({ ...scope, facts: [] }, submission({ open: { price: 1 } }))).not.toThrow();
  });
});

describe("提示词把昨日/当日/前收分开写", () => {
  const run = (over: Partial<MarketAgentRun> = {}) => ({
    kind: "postclose" as const,
    date: "2026-11-30", plan_date: "2026-11-30", for_date: "2026-12-01",
    now: "2026-11-30T15:10:00+08:00", facts: [fact], intraday: [], messages: [],
    memories: [], recap: { texts: [] },
    agent: { id: "1", version_id: "16", version_no: 4, model_id: "11", tools: [], prompt_content: null },
    ...over,
  } as unknown as MarketAgentRun);

  it("盘后：昨日是事实日、当日是适用日，点位相对前收", () => {
    const prompt = buildMarketPrompt(run());
    expect(prompt).toContain("昨日＝事实日 2026-11-30");
    expect(prompt).toContain("当日＝本次预期适用的交易日 2026-12-01");
    expect(prompt).toContain("全部相对「适用日前收」＝昨日收盘价");
    expect(prompt).toContain("系统会算出每个价位相对前收的幅度和回吐昨日涨幅的比例");
    // 直接给阶梯与结构位，避免模型把昨日开盘当近似价位
    expect(prompt).toContain("for_date_reference_prices");
    expect(prompt).toContain("bar_structure");
    expect(prompt).toContain('"pct":-2.01');
  });

  it("盘前：适用日仍是当日，事实锚仍是上一开市日收盘", () => {
    const prompt = buildMarketPrompt(run({ kind: "preopen", date: "2026-12-01", for_date: "2026-12-01" }));
    expect(prompt).toContain("昨日＝事实日 2026-11-30");
    expect(prompt).toContain("当日＝本次预期适用的交易日 2026-12-01");
    expect(prompt).toContain("for_date_baseline");
  });

  it("周五盘后给到周一，跨周末不靠减一天", () => {
    const prompt = buildMarketPrompt(run({ date: "2026-11-27", plan_date: "2026-11-27", for_date: "2026-11-30", facts: [SH({ ref: "market_bar:000001.SH:2026-11-27" })] }));
    expect(prompt).toContain("昨日＝事实日 2026-11-27");
    expect(prompt).toContain("2026-11-30");
  });

  it("复盘不说「当日还没有行情」，也不把复盘日标成适用日", () => {
    const prompt = buildMarketPrompt(run({ kind: "recap", for_date: "2026-12-01" }));
    expect(prompt).toContain("复盘日＝");
    // 复盘当天已经收市，不能沿用预测口径
    expect(prompt).not.toContain("当日＝本次预期适用的交易日");
    expect(prompt).not.toContain("（还没有行情，预期就是对它做的）");
    expect(prompt).toContain("不要把复盘日当成适用日");
    expect(prompt).toContain("当天涨跌按当天的 prev_close 衡量");
    // 复盘不发行预测用的 levels 指令
    expect(prompt).not.toContain("结构化价位（levels）");
    // 行头也不写「预期适用日=复盘日」
    expect(prompt).toContain("复盘日：2026-11-30");
  });

  it("缺 ref 时退到基准日，退不到就标缺项，不把任务日当行情日", () => {
    const broken = buildMarketPrompt(run({ facts: [SH({ ref: "" })], plan_date: "2026-11-30" }));
    expect(broken).toContain("昨日＝事实日 2026-11-30");
    const missing = buildMarketPrompt(run({ facts: [SH({ ref: "" })], plan_date: "" as never }));
    expect(missing).toContain("bar_date_missing");
    expect(missing).toContain("行情日期未记录（缺项）");
  });
});

describe("大盘输出额度只受冻结配置与真实上下文约束", () => {
  it("冻结 128k、上下文充足时直接下发 128000，没有业务侧固定上限", () => {
    const snapshot = { max_tokens: 128_000, context_window: 1_048_576 };
    expect(requestOutputBudget(snapshot, { contextWindow: 1_048_576, maxTokens: 128_000 }, {})).toBe(128_000);
  });

  it("冻结值与供应商配置取较小者，不往上抬", () => {
    expect(requestOutputBudget({ max_tokens: 8_192, context_window: 1_048_576 }, { maxTokens: 128_000 }, {})).toBe(8_192);
    expect(requestOutputBudget({ max_tokens: 128_000, context_window: 1_048_576 }, { maxTokens: 32_000 }, {})).toBe(32_000);
  });

  it("上下文余量不足时按余量收口，挤满则显式拒绝而不是硬塞", () => {
    // 约 100 万 token 的输入，留出的余量已小于冻结的 128k
    const big = { blob: "x".repeat(1_500_000) };
    const budget = requestOutputBudget({ max_tokens: 128_000, context_window: 1_048_576 }, { maxTokens: 128_000 }, big);
    expect(budget).toBeGreaterThan(0);
    expect(budget).toBeLessThan(128_000);
    // 输入直接超过窗口：报 CONTEXT_OVERFLOW，不静默截断
    const tooBig = { blob: "x".repeat(3_000_000) };
    try {
      requestOutputBudget({ max_tokens: 128_000, context_window: 1_048_576 }, { maxTokens: 128_000 }, tooBig);
      throw new Error("本应拒绝");
    } catch (error) {
      expect((error as { code?: string }).code).toBe("CONTEXT_OVERFLOW");
    }
  });

  it("大盘执行器不再传业务输出上限，交给 requestOutputBudget", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("./market-executor.ts", import.meta.url), "utf8");
    expect(source).not.toContain("MARKET_CALL_MAX_OUTPUT_TOKENS");
    expect(source).not.toMatch(/maxTokens:\s*\d/);
  });
});
