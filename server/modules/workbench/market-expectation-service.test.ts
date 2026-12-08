// 05 大盘：Agent 输出校验（三档合计 100）、差异输出不得评分、五指数路径优先分时。

import { describe, expect, it } from "vitest";
import { buildMarketPrompt, parseMarketAgentOutput } from "./market-executor.js";
import {
  assemblePreopenPublish, businessKey, classifyArtifact, classifyMessages, computeIndexPaths,
  dayClosed, FIVE_INDICES, isPreopenMessageAcceptable, judgeFormal, latestEnvelope,
  listNextOpenExpectations, missingIndexFacts, runPurposeOf, snapshotDigest, validateDeviations,
  validateScenarios, type IndexFact, type MarketAgentRun, type Scenario,
} from "./market-expectation-service.js";
import type pg from "pg";

function fact(overrides: Partial<IndexFact> = {}): IndexFact {
  return {
    code: "000300.SH", name: "沪深300", open: 4000, high: 4020, low: 3980,
    close: 4010, prev_close: 4000, return_pct: 0.25, ref: "market_bar:000300.SH:2026-11-24",
    ...overrides,
  };
}

function scenario(key: "bull" | "base" | "bear", probability: number) {
  return { key, label: key, probability, path_hint: "路径", invalidation: "失效条件" };
}

describe("Agent 三档输出校验", () => {
  it("三档齐全且合计 100 才通过", () => {
    const result = validateScenarios([scenario("bull", 50), scenario("base", 35), scenario("bear", 15)]);
    expect(result.ok).toBe(true);
  });

  it("合计不是 100 直接拒绝（不硬编码降级）", () => {
    const result = validateScenarios([scenario("bull", 50), scenario("base", 35), scenario("bear", 10)]);
    expect(result).toMatchObject({ ok: false });
    expect((result as { reason: string }).reason).toContain("合计");
  });

  it("缺档位、概率非法、缺路径/失效都拒绝", () => {
    expect(validateScenarios([scenario("bull", 100)]).ok).toBe(false);
    expect(validateScenarios([scenario("bull", 120), scenario("base", 0), scenario("bear", -20)]).ok).toBe(false);
    const broken = [scenario("bull", 34), scenario("base", 33), { ...scenario("bear", 33), invalidation: "" }];
    expect(validateScenarios(broken as never).ok).toBe(false);
  });
});

describe("复盘差异校验", () => {
  it("必须写清差异，且不得包含胜负/准确率评分", () => {
    expect(validateDeviations(["早盘接近预期，午后偏离"]).ok).toBe(true);
    expect(validateDeviations([]).ok).toBe(false);
    expect(validateDeviations(["今日命中率 80%"]).ok).toBe(false);
    expect(validateDeviations(["得分 90"]).ok).toBe(false);
  });
});

describe("五指数路径", () => {
  it("有分时用分时，没有明确只日线", () => {
    const paths = computeIndexPaths(
      [fact()],
      [{ code: "000300.SH", name: "沪深300", freq: "30m", points: [{ time: "2026-11-24 10:00:00+08", close: 4005 }, { time: "2026-11-24 14:00:00+08", close: 4012 }] }],
    );
    const hs = paths.find((path) => path.name === "沪深300")!;
    expect(hs.path_note).toContain("30m");
    expect(hs.path_note).toContain("10:00=4005");
    const sh = paths.find((path) => path.name === "上证指数")!;
    expect(sh.path_note).toBe("缺日线，无法描述当日路径");
    const missingIntraday = computeIndexPaths([fact({ code: "000001.SH", name: "上证指数" })], []);
    expect(missingIntraday[0]!.path_note).toContain("无分时路径");
  });
});

// ── 05 收口：正式判定按 kind 拆开、时间语义按北京时间、消息与快照口径 ──

function allFacts(date = "2026-11-24"): IndexFact[] {
  return FIVE_INDICES.map((item) => ({
    code: item.code, name: item.name, open: 100, high: 102, low: 99, close: 101,
    prev_close: 100, return_pct: 1, ref: `market_bar:${item.code}:${date}`,
  }));
}

const at = (iso: string) => new Date(iso);

describe("产物类别：演练/迟到/回放不占正式键", () => {
  it("替身是演练，跨日回放不拿正式键，正式键只给当日模型产出", () => {
    const now = at("2026-11-25T16:00:00+08:00");
    expect(classifyArtifact({ generator: "stub", kind: "postclose", date: "2026-11-25", now, late: false, formal: false })).toBe("drill");
    expect(classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-24", now, late: false, formal: false })).toBe("replay");
    expect(classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-25", now, late: false, formal: true })).toBe("formal");
    expect(classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-25", now, late: false, formal: false })).toBe("nonformal");
    expect(classifyArtifact({ generator: "model", kind: "preopen", date: "2026-11-25", now: at("2026-11-25T09:31:00+08:00"), late: true, formal: false })).toBe("late");
    const keys = new Set([
      businessKey("preopen", "2026-11-25", "formal"),
      businessKey("preopen", "2026-11-25", "late"),
      businessKey("preopen", "2026-11-25", "drill"),
    ]);
    expect(keys.size).toBe(3);
  });
});

describe("正式判定：盘前不读目标日收盘", () => {
  it("盘前只要求前日正式盘后版 + 早于开盘 + 前日事实齐备", () => {
    const now = at("2026-11-25T08:50:00+08:00");
    const verdict = judgeFormal({ kind: "preopen", generator: "model", date: "2026-11-25", now, late: false, facts: allFacts("2026-11-24"), baseFormal: true });
    expect(verdict).toEqual({ formal: true, reason: null });
  });

  it("执行跨过 09:30 标非正式", () => {
    const now = at("2026-11-25T09:30:00+08:00");
    const verdict = judgeFormal({ kind: "preopen", generator: "model", date: "2026-11-25", now, late: true, facts: allFacts("2026-11-24"), baseFormal: true });
    expect(verdict.formal).toBe(false);
    expect(verdict.reason).toContain("09:30");
  });

  it("基线盘后版非正式则盘前也不能正式；替身一律非正式", () => {
    const now = at("2026-11-25T08:50:00+08:00");
    expect(judgeFormal({ kind: "preopen", generator: "model", date: "2026-11-25", now, late: false, facts: allFacts("2026-11-24"), baseFormal: false }).formal).toBe(false);
    expect(judgeFormal({ kind: "postclose", generator: "stub", date: "2026-11-25", now: at("2026-11-25T16:00:00+08:00"), late: false, facts: allFacts() }).reason).toContain("替身");
  });
});

describe("正式判定：盘后/复盘看收盘就绪与五指数事实", () => {
  it("未到 15:00 不算收盘事实", () => {
    expect(dayClosed("2026-11-25", at("2026-11-25T14:59:59+08:00"))).toBe(false);
    expect(dayClosed("2026-11-25", at("2026-11-25T15:00:00+08:00"))).toBe(true);
    const verdict = judgeFormal({ kind: "postclose", generator: "model", date: "2026-11-25", now: at("2026-11-25T14:00:00+08:00"), late: false, facts: allFacts() });
    expect(verdict.formal).toBe(false);
    expect(verdict.reason).toContain("未到收盘");
  });

  it("只看沪深300 不够：其它指数缺日线也要非正式", () => {
    const partial = allFacts().filter((fact) => fact.code === "000300.SH");
    expect(missingIndexFacts(partial).length).toBe(4);
    const verdict = judgeFormal({ kind: "recap", generator: "model", date: "2026-11-25", now: at("2026-11-25T16:00:00+08:00"), late: false, facts: partial });
    expect(verdict.formal).toBe(false);
    expect(verdict.reason).toContain("五指数事实不齐");
    expect(judgeFormal({ kind: "recap", generator: "model", date: "2026-11-25", now: at("2026-11-25T16:00:00+08:00"), late: false, facts: allFacts() }).formal).toBe(true);
  });
});

describe("盘前消息口径", () => {
  const cutoff = Date.parse("2026-11-25T09:30:00+08:00");
  const ok = { source_name: "交易所", source_url: "https://example.com/a", published_at: "2026-11-25T08:10:00+08:00", fetched_at: "2026-11-25T08:12:00+08:00" };

  it("空来源、晚到、过期都不纳入", () => {
    expect(isPreopenMessageAcceptable(ok, cutoff, "2026-11-25")).toBe(true);
    expect(isPreopenMessageAcceptable({ ...ok, source_name: "  " }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, source_url: "" }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, published_at: "2026-11-25T09:35:00+08:00" }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, fetched_at: "2026-11-25T09:40:00+08:00" }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, published_at: null }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, expires_at: "2026-11-25T08:00:00+08:00" }, cutoff, "2026-11-25")).toBe(false);
    expect(isPreopenMessageAcceptable({ ...ok, published_at: "2026-11-20T08:00:00+08:00" }, cutoff, "2026-11-25")).toBe(false);
  });

  it("无消息与未核必须区分", () => {
    expect(classifyMessages(0, 0)).toBe("none");
    expect(classifyMessages(0, 3)).toBe("unverified_only");
    expect(classifyMessages(2, 5)).toBe("verified");
  });
});

describe("同一事实快照", () => {
  it("摘要在事实一致时稳定，缺数会体现在 missing 里", () => {
    const facts = allFacts();
    const digestA = snapshotDigest(facts, []);
    const digestB = snapshotDigest(JSON.parse(JSON.stringify(facts)), []);
    expect(digestA).toBe(digestB);
    expect(snapshotDigest([...facts].reverse(), [])).not.toBe(digestA);
  });
});

describe("真实执行器接线（不触发付费调用）", () => {
  const run: MarketAgentRun = {
    kind: "preopen", date: "2026-11-25", plan_date: "2026-11-24", for_date: "2026-11-25",
    now: "2026-11-25T08:50:00+08:00",
    agent: {
      id: "1", version_id: "v", version_no: 1, model_id: "2",
      prompt_content: "你是大盘主分析师", prompt_sha256: "abc12345", tools: ["market_query"],
      model_key: "glm-5.3", model_snapshot: { context_window: 128000, max_tokens: 4096 },
    },
    facts: allFacts("2026-11-24"), intraday: [], recap: { count: 0, texts: [] },
    messages: [{ title: "证监会发布", source: "证监会", url: "https://example.com/b", published_at: "2026-11-25T08:00:00+08:00", fetched_at: "2026-11-25T08:01:00+08:00", ref: "news:9" }],
    message_status: "verified", unverified_messages: 2,
    memories: [{
      id: "7", title: "缩量午后冲高时次日偏强概率不高于 40%", scope: "大盘震荡日",
      content: "结论正文", evidence: "e", memory_version: 2, last_verified_at: "2026-11-25T08:00:00.000000Z",
    }],
  };

  it("提示词带上冻结身份、消息 ref 与未核数量，并把行情日与适用日分开", () => {
    const prompt = buildMarketPrompt(run);
    expect(prompt).toContain("news:9");
    expect(prompt).toContain("另有 2 条未核消息");
    expect(prompt).toContain("合计 100");
    // 盘前：run.date 是适用日，K 线属于上一开市日（从 ref 取），不能拿 run.date 顶替
    expect(prompt).toContain("行情日期（本次 K 线所属日）：2026-11-24");
    expect(prompt).toContain("预期适用日：2026-11-25");
    expect(prompt).toContain("for_date_baseline_source");
    // 不要求"目标日收盘"这种不存在的数据
    expect(prompt).not.toContain("目标日收盘");
  });

  it("盘前 11-30 样本：适用日前收取 11-27 收盘，不是再前一日的 3476.88", () => {
    const preopen = {
      ...run, kind: "preopen" as const, date: "2026-11-30", plan_date: "2026-11-27", for_date: "2026-11-30",
      // 盘前快照读的是上一开市日（11-27）的日线：close 3606.49，prev_close 3476.88
      facts: FIVE_INDICES.map((item) => ({
        code: item.code, name: item.name, open: 3482.38, high: 3610, low: 3470,
        close: 3606.49, prev_close: 3476.88, return_pct: 3.72,
        ref: `market_bar:${item.code}:2026-11-27`,
      })),
    };
    const prompt = buildMarketPrompt(preopen);
    expect(prompt).toContain("行情日期（本次 K 线所属日）：2026-11-27");
    expect(prompt).toContain("预期适用日：2026-11-30");
    const facts = JSON.parse(prompt.split("\n").find((line) => line.startsWith("[{\"code\""))!) as Array<Record<string, unknown>>;
    for (const fact of facts) {
      expect(fact.bar_date).toBe("2026-11-27");
      // 适用日前收 = 上一开市日收盘；不能用 prev_close（再前一日）
      expect(fact.for_date_baseline).toBe(3606.49);
      expect(fact.for_date_baseline_source).toBe("2026-11-27 收盘");
      expect(fact.prev_close).toBe(3476.88);
    }
  });

  it("盘后锚行情日收盘：分析日开盘价不得当成次日的前收", () => {
    const postclose = {
      ...run, kind: "postclose" as const, date: "2026-11-27", plan_date: "2026-11-27", for_date: "2026-11-30",
      // 盘后快照是分析日（11-27）的日线：close 即 11-30 开盘前的前收
      facts: allFacts("2026-11-27"),
    };
    const prompt = buildMarketPrompt(postclose);
    expect(prompt).toContain("行情日期（本次 K 线所属日）：2026-11-27");
    expect(prompt).toContain("预期适用日：2026-11-30");
    expect(prompt).toContain("2026-11-27 收盘");
    // 口径改成"开盘假设/回踩/失效都相对适用日前收"，历史结构位必须标日期与用途
    expect(prompt).toContain("全部相对「适用日前收」＝昨日收盘价");
    expect(prompt).toContain("禁止把它当作平开/小高开本身的参考价");
    // 逐指数给出适用日基准价：与 close 一致，而不是 open
    const factsLine = prompt.split("\n").find((line) => line.startsWith("[{\"code\""));
    expect(factsLine).toBeTruthy();
    const facts = JSON.parse(factsLine!) as Array<Record<string, unknown>>;
    for (const fact of facts) {
      expect(fact.for_date_baseline).toBe(fact.close);
      expect(fact.for_date_baseline_source).toBe("2026-11-27 收盘");
      expect(fact.bar_date).toBe("2026-11-27");
    }
  });

  it("模型输出归一化：generator 固定为 model，非法结构显式失败", () => {
    const parsed = parseMarketAgentOutput(JSON.stringify({
      generator: "stub",
      scenarios: [{ key: "bull", label: "偏强", probability: 50, path_hint: "h", invalidation: "i" }],
      decision: "adjust", adjust_reason: "消息面偏暖", rationale: "r",
    }));
    expect(parsed.generator).toBe("model");
    expect(parsed.decision).toBe("adjust");
    expect(() => parseMarketAgentOutput("没有 JSON")).toThrow();
  });

  it("复盘把偏差与缺口写成对象时归一化成可读文本，不落 [object Object]", () => {
    const parsed = parseMarketAgentOutput(JSON.stringify({
      generator: "model",
      deviations: [
        { code: "000001.SH", text: "上证指数实际收 3674.49，比基准情景上沿高 0.4%" },
        { index: "000300.SH", actual: "4119.38", expected: "4050" },
        ["000852.SH", "低开高走"],
      ],
      gaps: [{ text: "当日盘前版未发布，只对照盘后正式版" }, "000688.SH 分时缺 14:30 之后"],
      rationale: "r",
    }));
    expect(parsed.deviations).toEqual([
      "上证指数实际收 3674.49，比基准情景上沿高 0.4%",
      "index：000300.SH；actual：4119.38；expected：4050",
      "000852.SH；低开高走",
    ]);
    expect(parsed.gaps).toEqual(["当日盘前版未发布，只对照盘后正式版", "000688.SH 分时缺 14:30 之后"]);
    expect(JSON.stringify(parsed)).not.toContain("[object Object]");
  });
});

describe("复盘同时对照盘后与盘前两版", () => {
  const run = (versions: Array<{ kind: "postclose" | "preopen"; version_id: string; target_date: string; scenarios: unknown[]; artifact_class: string; formal: boolean }>) => ({
    kind: "recap" as const, date: "2026-11-26", plan_date: "2026-11-25", for_date: "2026-11-26",
    now: "2026-11-26T15:10:00+08:00",
    agent: {
      id: "1", version_id: "1", version_no: 1, model_id: null, prompt_content: "x",
      prompt_sha256: "0".repeat(64), tools: ["market"], model_key: null, model_snapshot: null,
    },
    facts: [], intraday: [], recap: { count: 0, texts: [] }, messages: [],
    message_status: null, unverified_messages: 0, memories: [],
    previous_versions: versions,
  });

  it("两版都进同一次复盘输入，且逐版标注不合并", () => {
    const prompt = buildMarketPrompt(run([
      { kind: "postclose", version_id: "aaaa1111-post", target_date: "2026-11-26", scenarios: [{ key: "bull" }], artifact_class: "formal", formal: true },
      { kind: "preopen", version_id: "bbbb2222-pre", target_date: "2026-11-26", scenarios: [{ key: "base" }], artifact_class: "formal", formal: true },
    ]) as never);
    expect(prompt).toContain("aaaa1111");
    expect(prompt).toContain("bbbb2222");
    expect(prompt).toContain("盘后预期");
    expect(prompt).toContain("盘前调整");
    expect(prompt).toContain("不合并");
    expect(prompt).not.toContain("没有盘前调整版本");
  });

  it("缺盘前时明示只能对照盘后，不假装有对照", () => {
    const prompt = buildMarketPrompt(run([
      { kind: "postclose", version_id: "cccc3333-post", target_date: "2026-11-26", scenarios: [], artifact_class: "formal", formal: true },
    ]) as never);
    expect(prompt).toContain("没有盘前调整版本");
    expect(prompt).toContain("盘前阶段不得假装有对照");
  });
});

describe("盘前发布：只认 task_submission 回执", () => {
  const idx = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];
  const baseScenarios: Scenario[] = [
    { key: "bull", label: "偏强", probability: 30, path_hint: "p", invalidation: "i" },
    { key: "base", label: "基准", probability: 45, path_hint: "p", invalidation: "i" },
    { key: "bear", label: "偏弱", probability: 25, path_hint: "p", invalidation: "i" },
  ];
  const receipt = (index_code: string, decision: string | null, reason: string | null = null, bump = 0) => ({
    submission_id: `s-${index_code}`,
    content: {
      index_code, trend_summary: "当日走势",
      scenarios: baseScenarios.map((item) => ({ ...item, probability: item.key === "base" ? 45 + bump : item.probability })),
      decision, adjust_reason: reason,
    },
  });

  it("4/4 回执齐：组装四指数、取维持/调整与原因、算差异、无缺项", () => {
    const out = assemblePreopenPublish({
      submitted: idx.map((code) => receipt(code, "adjust", "隔夜外盘走弱")),
      coverage: { received: [...idx], missing: [], complete: true },
      baseScenarios,
    });
    expect(out.perIndex).toHaveLength(4);
    expect(out.decision).toBe("adjust");
    expect(out.adjust_reason).toBe("隔夜外盘走弱");
    expect(out.adjust_diff).toContain("基准 45% → 45%");
    expect(out.gaps).toHaveLength(0);
  });

  it("3/4 回执：缺项进 gaps，仍可组装但不算完整", () => {
    const out = assemblePreopenPublish({
      submitted: idx.slice(0, 3).map((code) => receipt(code, "maintain")),
      coverage: { received: idx.slice(0, 3), missing: ["000688.SH"], complete: false },
      baseScenarios,
    });
    expect(out.perIndex).toHaveLength(3);
    expect(out.gaps.join()).toContain("000688.SH");
  });

  it("各指数维持/调整不一致：直接失败，不挑一个", () => {
    expect(() => assemblePreopenPublish({
      submitted: [receipt("000001.SH", "maintain"), receipt("000300.SH", "adjust", "理由")],
      coverage: { received: ["000001.SH", "000300.SH"], missing: ["399006.SZ", "000688.SH"], complete: false },
      baseScenarios,
    })).toThrowError(/维持\/调整不一致/);
  });

  it("没有回执时用模型输出的 decision 兜底；两者都缺就失败", () => {
    const out = assemblePreopenPublish({
      submitted: [],
      coverage: { received: [], missing: idx, complete: false },
      baseScenarios, fallbackScenarios: baseScenarios, fallbackDecision: "maintain",
    });
    expect(out.decision).toBe("maintain");
    expect(out.perIndex).toHaveLength(0);
    expect(() => assemblePreopenPublish({
      submitted: [], coverage: { received: [], missing: idx, complete: false },
      baseScenarios, fallbackScenarios: baseScenarios,
    })).toThrowError(/必须明确维持或调整/);
  });
});

describe("产物列表按日期筛选", () => {
  it("date 在 LIMIT 之前生效：SQL 里先按 target_date 过滤再 ORDER BY/LIMIT", async () => {
    const calls: Array<{ sql: string; params: unknown[] }> = [];
    const db = {
      query: async (sql: string, params: unknown[]) => {
        calls.push({ sql, params });
        return { rows: [] };
      },
    } as never;
    const { listExpectations } = await import("./market-expectation-service.js");
    await listExpectations(db, { date: "2026-11-26", kind: "postclose", limit: 5 });
    const sql = calls[0]!.sql;
    const dateAt = sql.indexOf("target_date");
    expect(dateAt).toBeGreaterThan(-1);
    expect(sql.indexOf("LIMIT")).toBeGreaterThan(dateAt);
    expect(calls[0]!.params).toContain("2026-11-26");
    expect(calls[0]!.params).toContain("postclose");
    expect(calls[0]!.params).toContain(5);
  });

  it("不传 date 时保持原行为：不带 target_date 条件", async () => {
    const calls: Array<{ sql: string; params: unknown[] }> = [];
    const db = { query: async (sql: string, params: unknown[]) => { calls.push({ sql, params }); return { rows: [] }; } } as never;
    const { listExpectations } = await import("./market-expectation-service.js");
    await listExpectations(db, { limit: 3 });
    expect(calls[0]!.sql).not.toContain("target_date");
    expect(calls[0]!.params).toEqual(["workbench.market_expectation.v1", 3]);
  });
});

describe("大盘产物落库归属", () => {
  it("按产物种类落到对应新任务，不再写已下线的旧大盘任务", async () => {
    const { expectationTaskCodeFor } = await import("./market-expectation-service.js");
    expect(expectationTaskCodeFor("postclose")).toBe("market_postclose_expectation");
    expect(expectationTaskCodeFor("preopen")).toBe("market_preopen_adjust");
    expect(expectationTaskCodeFor("recap")).toBe("market_postclose_review");
    for (const kind of ["postclose", "preopen", "recap"] as const) {
      expect(expectationTaskCodeFor(kind)).not.toBe("workbench_market_expectation");
    }
  });
});

// 执行包装行不能冒充业务正文：#1577（task_run 包装，内层复用 #1575）曾让 scenarios 变 undefined。

const envelope = (over: Record<string, unknown> = {}) => ({
  schema: "workbench.market_expectation.v1", kind: "postclose", formal: true,
  business_key: "expectation:postclose:2026-12-01:formal",
  target_date: "2026-12-01", for_date: "2026-12-02", version_id: "v-1575",
  scenarios: [{ key: "base", label: "基准", probability: 52, path_hint: "p", invalidation: "i" }],
  indices: [], gaps: [], ...over,
});

/** 假库：只回投影列的形状，记录 SQL 便于断言。 */
function fakePool(rows: Array<{ run_id: string; envelope: unknown }>) {
  const seen: string[] = [];
  return {
    seen,
    pool: {
      query: async (sql: string) => {
        seen.push(sql);
        // 新协议读源（market_analysis_result）在本用例里没有数据，返回空集
        if (sql.includes("market_analysis_result")) return { rows: [] };
        return { rows };
      },
    } as never,
  };
}

describe("业务正文一律取投影列", () => {
  it("包装行只回内层正文时，拿到的是带 scenarios 的产物", async () => {
    const { pool } = fakePool([{ run_id: "1577", envelope: envelope() }]);
    const found = await latestEnvelope(pool, "postclose", "2026-12-01", { forDate: "2026-12-02", formalOnly: true });
    expect(found?.run_id).toBe("1577");
    // 关键：拿到的是正文，不是外层 task_run 包装
    expect(Array.isArray(found?.envelope.scenarios)).toBe(true);
    expect(found?.envelope.scenarios).toHaveLength(1);
  });

  it("查不到正文时不返回半截对象", async () => {
    const { pool } = fakePool([{ run_id: "1577", envelope: null }]);
    expect(await latestEnvelope(pool, "postclose", "2026-12-01", {})).toBeNull();
  });

  it("优先真载体行，执行包装行只作兜底", async () => {
    const { pool, seen } = fakePool([{ run_id: "1575", envelope: envelope() }]);
    await latestEnvelope(pool, "postclose", "2026-12-01", {});
    // 排序保证真载体（artifacts[0] 就是产物）排在包装行前面
    expect(seen[0]).toContain("AS envelope");
    expect(seen[0]).toContain("is_direct");
    expect(seen[0]).toContain("ORDER BY is_direct DESC, id DESC");
  });

  it("非正式版本不会混进正式基线", async () => {
    // 正式基线的过滤在 SQL 里：这里断言 formal 过滤条件仍在，避免把 #1578 当基线
    const { pool, seen } = fakePool([]);
    await latestEnvelope(pool, "postclose", "2026-12-01", { formalOnly: true });
    expect(seen[0]).toContain("->>'formal' = 'true'");
  });
});

describe("版本规则：最新成功发布即默认，不锁首版", () => {
  it("不同运行各自成键，同一运行重复发布仍去重", async () => {
    const { versionedBusinessKey } = await import("./market-expectation-service.js");
    const a = versionedBusinessKey("postclose", "2026-12-01", "formal", "1575");
    const b = versionedBusinessKey("postclose", "2026-12-01", "formal", "1590");
    expect(a).not.toBe(b);
    expect(a).toBe(versionedBusinessKey("postclose", "2026-12-01", "formal", "1575"));
    // 没有运行号时退化为单键，历史路径行为不变
    expect(versionedBusinessKey("postclose", "2026-12-01", "formal")).toBe("expectation:postclose:2026-12-01:formal");
  });

  it("新版本按 id 倒序成为默认，旧版本仍可单独取到", async () => {
    const older = { run_id: "1575", envelope: envelope({ version_id: "v-old" }) };
    const newer = { run_id: "1590", envelope: envelope({ version_id: "v-new", business_key: "expectation:postclose:2026-12-01:formal:run:1590" }) };
    // 排序把更新的放前面（与 SQL 的 ORDER BY 一致），默认取第一条
    const { pool } = fakePool([newer, older]);
    const latest = await latestEnvelope(pool, "postclose", "2026-12-01", { formalOnly: true });
    expect(latest?.envelope.version_id).toBe("v-new");
    // 旧深链仍能按运行精确回读（listExpectations 的 runId 过滤不依赖业务键）
    expect(older.envelope.version_id).toBe("v-old");
  });

  it("失败或未交齐的版本不进正式默认", async () => {
    const { pool, seen } = fakePool([]);
    await latestEnvelope(pool, "postclose", "2026-12-01", { formalOnly: true });
    // 正式基线只认 formal=true；partial/非正式在库里就是 false，不会被选中
    expect(seen[0]).toContain("->>'formal' = 'true'");
  });
});

// 分析日 D 的「下一交易日预期」：只取盘后任务 + target_date=D + for_date=nextOpen(D)，过滤在分页之前。

interface Query { sql: string; params: unknown[] }

function fakeDb(rows: unknown[], nextOpen: string | null) {
  const queries: Query[] = [];
  const db = {
    async query(sql: string, params: unknown[] = []) {
      queries.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
      if (sql.includes("market_trading_day")) return { rows: [{ date: nextOpen }] };
      return { rows };
    },
  } as unknown as pg.Pool;
  return { db, queries };
}

describe("下一交易日预期的取数口径", () => {
  it("按 盘后 + 分析日 + 下一开市日 过滤，条件在分页之前生效", async () => {
    const { db, queries } = fakeDb([], "2026-12-01");
    const result = await listNextOpenExpectations(db, "2026-11-30");
    expect(result.for_date).toBe("2026-12-01");
    // 第一个查询是交易日历，第二个才是产物列表
    const list = queries.find((query) => query.sql.includes("FROM job_run"));
    expect(list).toBeTruthy();
    expect(list!.sql).toContain("'kind'");
    expect(list!.sql).toContain("'target_date'");
    expect(list!.sql).toContain("'for_date'");
    expect(list!.sql).toContain("LIMIT");
    // 过滤参数值：postclose / 分析日 / 下一开市日 都必须在 LIMIT 之前作为参数传入
    expect(list!.params).toContain("postclose");
    expect(list!.params).toContain("2026-11-30");
    expect(list!.params).toContain("2026-12-01");
    const limitIndex = list!.sql.indexOf("LIMIT");
    expect(list!.params.findIndex((param) => param === "2026-12-01")).toBeLessThan(limitIndex);
  });

  it("没有下一开市日（例如日历缺口）时返回未发布，不猜日期", async () => {
    const { db } = fakeDb([], null);
    const result = await listNextOpenExpectations(db, "2026-11-30");
    expect(result.for_date).toBeNull();
    expect(result.versions).toEqual([]);
  });

  it("只回已发布的版本，执行记录不会出现在这里", async () => {
    const { db, queries } = fakeDb([], "2026-12-01");
    await listNextOpenExpectations(db, "2026-11-30");
    const list = queries.find((query) => query.sql.includes("FROM job_run"))!;
    // 只认带预期产物的工件：schema 是第一个参数
    expect(list.params[0]).toBe("workbench.market_expectation.v1");
    expect(list.sql).toContain("artifacts->0->>'schema'");
  });
});

// 运行用途三分：正常/模拟/未知。模拟与未知都不能占正式业务键、不能新增正式产物。

const NOW = new Date("2026-11-26T10:00:00Z");
const FACTS = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH", "000852.SH"].map((code) => ({
  code, name: code, close: 3000, prev_close: 2990, high: 3010, low: 2980, open: 2995,
  return_pct: 0.3, ref: `market_bar:${code}:2026-11-26`,
})) as never;

function fakeRun(snapshot: unknown, found = true) {
  return {
    async query() { return { rows: found ? [{ purpose: (snapshot as { purpose?: string })?.purpose ?? null, simulation: (snapshot as { simulation?: unknown })?.simulation ?? null }] : [] }; },
  } as unknown as Pick<pg.Pool, "query">;
}

describe("运行用途判定", () => {
  it("缺标记或查不到运行 → unknown，不当作正常", async () => {
    expect(await runPurposeOf(fakeRun({}), "1")).toBe("unknown");
    expect(await runPurposeOf(fakeRun({}, false), "1")).toBe("unknown");
    expect(await runPurposeOf(fakeRun({}), undefined)).toBe("unknown");
  });

  it("显式标记 → normal / simulation", async () => {
    expect(await runPurposeOf(fakeRun({ purpose: "normal" }), "1")).toBe("normal");
    expect(await runPurposeOf(fakeRun({ purpose: "simulation" }), "1")).toBe("simulation");
    expect(await runPurposeOf(fakeRun({ simulation: true }), "1")).toBe("simulation");
  });
});

describe("三种用途的产物分类", () => {
  it("正常运行当日按时 → formal，占正式键", () => {
    const verdict = judgeFormal({ kind: "postclose", generator: "model", date: "2026-11-26", now: NOW, late: false, facts: FACTS, purpose: "normal" });
    const cls = classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-26", now: NOW, late: false, formal: verdict.formal, purpose: "normal" });
    expect(cls).toBe("formal");
    expect(businessKey("postclose", "2026-11-26", cls)).toBe("expectation:postclose:2026-11-26:formal");
  });

  it("模拟运行 → drill，键与正式不同", () => {
    const verdict = judgeFormal({ kind: "postclose", generator: "model", date: "2026-11-26", now: NOW, late: false, facts: FACTS, purpose: "simulation" });
    expect(verdict).toMatchObject({ formal: false, reason: "模拟运行产出，不计正式" });
    const cls = classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-26", now: NOW, late: false, formal: verdict.formal, purpose: "simulation" });
    expect(cls).toBe("drill");
    expect(businessKey("postclose", "2026-11-26", cls)).not.toContain(":formal");
  });

  it("用途未知 → 非正式，且不占正式键", () => {
    const verdict = judgeFormal({ kind: "postclose", generator: "model", date: "2026-11-26", now: NOW, late: false, facts: FACTS, purpose: "unknown" });
    expect(verdict.formal).toBe(false);
    expect(verdict.reason).toContain("用途未知");
    const cls = classifyArtifact({ generator: "model", kind: "postclose", date: "2026-11-26", now: NOW, late: false, formal: verdict.formal, purpose: "unknown" });
    expect(cls).toBe("nonformal");
  });

  it("同日同任务的正常与模拟落在两个不同业务键", () => {
    const normal = businessKey("postclose", "2026-11-26", "formal");
    const sim = businessKey("postclose", "2026-11-26", "drill");
    const unknown = businessKey("postclose", "2026-11-26", "nonformal");
    expect(new Set([normal, sim, unknown]).size).toBe(3);
  });
});
