// 盘后双段：同一运行、同一上下文，先盘面解读再逐指数预期。
import { readFileSync } from "node:fs";
import { describe, expect, it, vi } from "vitest";
import { buildMarketPrompt } from "./market-executor.js";
import { marketCommentaryTool, marketSubmitTool } from "./agent-tool-loop.js";
import type { MarketAgentRun } from "./market-expectation-service.js";
import { assertMarketLevels } from "./price-levels.js";

const fact = {
  code: "000001.SH", name: "上证指数", open: 3640.41, high: 3667.18, low: 3640.41,
  close: 3653.22, prev_close: 3674.49, return_pct: -0.58, ref: "market_bar:000001.SH:2026-12-01",
};

const run = (over: Partial<MarketAgentRun> = {}) => ({
  kind: "postclose" as const,
  date: "2026-12-01", plan_date: "2026-12-01", for_date: "2026-12-02",
  now: "2026-12-01T15:10:00+08:00",
  facts: [fact], intraday: [], messages: [], memories: [], recap: { count: 0, texts: [] },
  message_status: null, unverified_messages: 0,
  history: [[{
    date: "2026-12-01", open: 3640.41, high: 3667.18, low: 3640.41, close: 3653.22,
    prev_close: 3674.49, return_pct: -0.58, volume: 1, turnover: 1_000,
    ma5: 3660, ma10: 3655, ma20: 3620, ma60: 3580, ref: "market_bar:000001.SH:2026-12-01",
  }]],
  breadth: {
    date: "2026-12-01", advancers: 1200, decliners: 3300, flat: 40, comparable: 4540, missing: 12,
    median_return_pct: -0.62, up_over_3pct: 60, down_over_3pct: 180, note: "母集：当日有日线的 A 股 4540 只",
  },
  structure: {
    date: "2026-12-01", datasets: [{ dataset: "limit_up", status: "success", rows: 42 }],
    limit_up: 42, limit_down: 3, limit_break: 12, ladder: { two_board: 8 },
    note: "四类结构数据均为当日成功回执",
  },
  sectors: [{ code: "881155.TI", name: "银行", type: "industry" as const, ret_1d: 0.4, rel_1d: 0.9, advance_ratio: 0.7, coverage: "evaluable" as const }],
  agent: { id: "1", version_id: "16", version_no: 4, model_id: "11", tools: [], prompt_content: null },
  ...over,
} as unknown as MarketAgentRun);

const withRun = () => run({ run: { run_id: "1", branch_id: "agent:1" } } as never);

describe("盘后双段提示词", () => {
  it("两段都写了，并明确先盘面后预期", () => {
    const prompt = buildMarketPrompt(withRun());
    expect(prompt).toContain("今日盘面解读");
    expect(prompt).toContain("submit_market_commentary");
    expect(prompt).toContain("下一交易日预期");
    expect(prompt).toContain("盘后运行没有先交盘面解读就交预期，会被拒收");
    // 第二段要接着用第一段，不另起一套说法
    expect(prompt).toContain("接着用第一段");
  });

  it("示例里带完整 JSON 契约与拒收条件", () => {
    const prompt = buildMarketPrompt(withRun());
    expect(prompt).toContain('"summary"');
    expect(prompt).toContain('"findings"');
    expect(prompt).toContain('"invalidation"');
    expect(prompt).toContain("不得自造");
  });

  it("事实包下发：近一周日线含量额与 MA、广度、结构、板块紧凑行", () => {
    const prompt = buildMarketPrompt(run());
    expect(prompt).toContain("近一周同口径日线");
    expect(prompt).toContain('"ma60":3580');
    expect(prompt).toContain('"turnover":1000');
    expect(prompt).toContain("市场广度");
    expect(prompt).toContain('"median_return_pct":-0.62');
    expect(prompt).toContain("当日市场结构");
    expect(prompt).toContain('"limit_up":42');
    // 板块降噪：首轮给代表与缩略排名，全量仍在冻结事实包里
    expect(prompt).toContain("板块轮动代表");
    expect(prompt).toContain("已冻结在本次事实包里");
    expect(prompt).toContain('"rel_1d":0.9');
  });

  it("缺事实时写明缺项，不假装有数据", () => {
    const prompt = buildMarketPrompt(run({ breadth: null, structure: null, sectors: [], history: [] }));
    expect(prompt).toContain("本次没有广度数据（缺项）");
    expect(prompt).toContain("本次没有结构数据（缺项）");
  });

  it("当日没有已完成的 30m 时写明缺项，只按取数时点快照分析", () => {
    const prompt = buildMarketPrompt(run({ kind: "intraday" }));
    // 分时为空不能只给模型一个空数组：要写明没有已完成的区间，并指明按快照分析
    expect(prompt).toContain("本次没有已完成的当日 30m 区间");
    expect(prompt).toContain("按取数时点的实时快照分析");
  });

  it("盘前没有盘面段，仍只有逐指数预期", () => {
    const prompt = buildMarketPrompt(run({ kind: "preopen", for_date: "2026-12-02" }));
    expect(prompt).not.toContain("submit_market_commentary");
    expect(prompt).toContain("盘前调整");
  });
});

describe("两个提交工具都挂在盘后阶段", () => {
  it("盘面工具按运行绑定，缺运行就拒绝", async () => {
    const tool = marketCommentaryTool();
    expect(tool.spec.name).toBe("submit_market_commentary");
    expect(tool.spec.parameters.required).toContain("summary");
    expect(tool.spec.parameters.required).toContain("findings");
    expect(tool.spec.parameters.required).toContain("invalidation");
    const handler = tool.handler({} as never, { run_id: "1", branch_id: "agent:1", stage: "sector" } as never);
    await expect(handler({})).rejects.toMatchObject({ code: "TOOL_NOT_ALLOWED_IN_STAGE" });
  });

  it("预期工具仍在，且两者互不覆盖", () => {
    expect(marketSubmitTool().spec.name).toBe("submit_market_conclusion");
  });

  it("价位口径把事实日与可核结构位写进工具说明，只允许该日 source_date", () => {
    const scope = {
      facts: [fact], bar_date: "2026-12-01", for_date: "2026-12-02",
      cutoff_at: "2026-12-01T07:10:00.000Z",
    };
    const spec = marketSubmitTool(scope as never).spec;
    expect(spec.description).toContain("2026-12-01");
    expect(spec.description).toContain("source_date");
    expect(spec.description).toContain("开3640.41");
  });

  it("1606 同型反例：source_date 不是事实日被拒，改成事实日才通过", () => {
    const scope = {
      facts: [fact], bar_date: "2026-12-01", for_date: "2026-12-02",
      cutoff_at: "2026-12-01T07:10:00.000Z",
    };
    const args = (sourceDate: string) => ({
      index_code: "000001.SH",
      scenarios: [{
        key: "base", path_hint: "震荡", levels: {
          invalidation: { label: "前低", price: 3640.41, source: "bar_low", source_date: sourceDate },
        },
      }],
    });
    expect(() => assertMarketLevels(scope as never, args("2026-11-30")))
      .toThrowError(/LEVEL_SOURCE_DATE_UNKNOWN|2026-12-01/u);
    expect(() => assertMarketLevels(scope as never, args("2026-12-01"))).not.toThrow();
  });
});

describe("顺序与续跑契约", () => {
  const source = readFileSync(new URL("./submission-service.ts", import.meta.url), "utf8");

  it("盘后没交盘面解读就交预期会被拒", () => {
    expect(source).toContain("COMMENTARY_REQUIRED");
    expect(source).toContain("marketCommentaryOf");
    // 只对盘后tasks生效，盘前不受影响
    expect(source).toContain('if (run.task_code === "market_postclose_expectation") {');
    // 前置盘面按同一冻结主分支（证据协议再加同一版本与来源主分支）校验，别支不能许可第二段
    expect(source).toContain("agentVersionId: branch.agent_version_id");
    expect(source).toContain("agentBranchId: branch.branch_id");
  });

  it("盘面解读单独一个阶段，复用同一提交与幂等", () => {
    expect(source).toContain('stage: "market_commentary"');
    expect(source).toContain("export async function submitMarketCommentary");
    // 盘面解读也走冻结引用校验
    expect(source).toContain('assertBranchTool(identity, "submit_market_commentary", STAGE_TOOLS.market)');
  });

  it("工具循环把盘面解读算成一段回执，缺了不算完成", () => {
    const loop = readFileSync(new URL("./agent-tool-loop.ts", import.meta.url), "utf8");
    expect(loop).toContain('kind: "market_postclose"');
    expect(loop).toContain('payload.stage === "market_commentary"');
    expect(loop).toContain("今日盘面解读（submit_market_commentary）");
  });

  it("执行器按任务类型选完成判定：盘后双段，盘前只要四指数", () => {
    const executor = readFileSync(new URL("./market-executor.ts", import.meta.url), "utf8");
    // 盘中同样先盘面后指数：策略段语义务必包含 intraday
    expect(executor).toContain('input.kind === "postclose" || input.kind === "intraday"');
    expect(executor).toContain('kind: "market_postclose"');
  });
});

describe("事实包口径", () => {
  it("均线只在样本够时给值，不够就缺，不拿短窗冒充", async () => {
    const { movingAverage, HISTORY_WINDOW } = await import("./market-facts.js");
    expect(HISTORY_WINDOW).toBe(5);
    expect(movingAverage([1, 2, 3, 4, 5], 5)).toBe(3);
    expect(movingAverage([1, 2], 5)).toBeNull();
    expect(movingAverage([1, null, 3, 4, 5], 5)).toBeNull();
    expect(movingAverage([1, 2, 3, 4, 5, 6], 5)).toBe(4);
  });
});

describe("续跑与工具选择", () => {
  const loopSource = readFileSync(new URL("./agent-tool-loop.ts", import.meta.url), "utf8");

  it("下一步用哪个提交工具由缺项决定，不锁死第一个 submit_*", () => {
    expect(loopSource).toContain("const nextSubmitTool = (text: string): string | undefined =>");
    expect(loopSource).not.toContain('const submitToolName = tools.find((tool) => tool.name.startsWith("submit_"))?.name');
    // 盘面缺就用盘面工具，指数缺就用预期工具
    expect(loopSource).toContain('tool: "submit_market_commentary"');
    expect(loopSource).toContain('tool: "submit_market_conclusion"');
  });

  it("循环初始就带上已收回执，续跑不重做已交部分", () => {
    expect(loopSource).toContain("initialReceipts?: SubmissionReceipt[]");
    expect(loopSource).toContain("submissions: SubmissionReceipt[] = [...(options.initialReceipts ?? [])]");
    expect(loopSource).toContain("(options.initialReceipts ?? []).map((receipt) => ({ ...receipt }))");
  });

  it("已交盘面正文回带，第二段接着用", () => {
    const executor = readFileSync(new URL("./market-executor.ts", import.meta.url), "utf8");
    expect(executor).toContain("run.existing_commentary");
    expect(executor).toContain("不要重写");
    const service = readFileSync(new URL("./market-expectation-service.ts", import.meta.url), "utf8");
    expect(service).toContain("submissionReceiptsOf");
    expect(service).toContain("received_receipts: priorReceipts, existing_commentary: savedCommentary");
  });

  it("任何提交工具被拒都会收窄到提交，不重开检索", () => {
    // 工具边界收进内核后，判断条件变成"结果不成功且是提交工具"，语义不变
    expect(loopSource).toContain("!outcome.ok && allSubmitTools.includes(call.name)");
    expect(loopSource).toContain("submitOnly = true");
    expect(loopSource).toContain('phase: allSubmitTools.includes(call.name) ? "submit" : "search"');
  });
});

describe("事实包字段口径", () => {
  it("30 分钟段给开高低收、量额与引用；60m 降级单独标周期", () => {
    const facts = readFileSync(new URL("./market-facts.ts", import.meta.url), "utf8");
    expect(facts).toContain("b.open::float8, b.high::float8, b.low::float8, b.close::float8");
    expect(facts).toContain('const freq = has30 ? "30m" : "60m"');
    expect(facts).toContain("ref: `market_bar:${index.code}");
  });

  it("MA60 回看 64 个开市日，前四根不人为缺", () => {
    const facts = readFileSync(new URL("./market-facts.ts", import.meta.url), "utf8");
    expect(facts).toContain("recentOpenDays(db, dateValue, 64)");
    expect(facts).not.toContain("recentOpenDays(db, dateValue, 60)");
  });

  it("广度用精确上一开市日，母集与缺数分开", () => {
    const facts = readFileSync(new URL("./market-facts.ts", import.meta.url), "utf8");
    expect(facts).toContain("prev.bar_date = $2::date");
    // 前收不足按“缺前收行 / 截止后才可得”分开计，不再只报一个合并数
    expect(facts).toContain("prev_late");
    expect(facts).toContain("prev_missing");
    expect(facts).not.toContain("interval '20 days'");
  });

  it("板块紧凑行带当日日 K 与引用，保留全量", () => {
    const facts = readFileSync(new URL("./market-facts.ts", import.meta.url), "utf8");
    expect(facts).toContain("JOIN market_board mb ON mb.instrument_id = b.instrument_id");
    expect(facts).toContain("ref: `sector:${row.board_code}:${dateValue}`");
    expect(facts).toContain("当日无板块日K");
  });
});

describe("事实包装配范围", () => {
  const service = readFileSync(new URL("./market-expectation-service.ts", import.meta.url), "utf8");

  it("盘后预期、复盘与盘前都装配相应交易日事实，盘前截止不晚于开盘", () => {
    const calls = service.match(/await buildSnapshot\(/gu) ?? [];
    expect(calls.length).toBe(3);
    expect((service.match(/commentaryPack: true/gu) ?? []).length).toBe(3);
    expect(service).toContain("prev, preopenCutoff");
  });

  it("摘要覆盖整包事实，广度/结构/板块晚到也能看出来", () => {
    expect(service).toContain("snapshotDigest(facts, intraday, { history, breadth, structure, sectors })");
    expect(service).toContain("export function snapshotDigest(");
    expect(service).toContain("extra: { history?: unknown; breadth?: unknown; structure?: unknown; sectors?: unknown }");
  });
});
