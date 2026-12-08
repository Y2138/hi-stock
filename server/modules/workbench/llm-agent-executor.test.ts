// 06/07/08 真实模型适配器：prompt 装配与结构/证据校验（不发起任何网络请求）。
import { describe, expect, it } from "vitest";
import {
  assertEvidenceSubset, buildPoolReviewPrompt, buildSectorPrompt, buildSectorSummaryPrompt, buildWatchPrompt, memberRowsBudget,
  parsePoolReviewOutput, parseSectorOutput, parseWatchOutput,
} from "./llm-agent-executor.js";
import type { SectorRunInput } from "./sector-analysis.js";
import { preopenDecisionOf } from "./market-executor.js";

function sectorInput(): SectorRunInput {
  return {
    date: "2026-11-25",
    agent: { id: "1", version_id: "v1", version_no: 1, model_id: "2", tools: ["market_query"] },
    coverage: {
      date: "2026-11-25", prev_open: "2026-11-24",
      cells: [{ board_code: "BK9001", board_name: "行业甲", board_type: "industry", members: 2, with_bar: 2, price_ratio: 1, status: "evaluable", gaps: [] }],
      summary: { total: 1, evaluable: 1, partial: 0, unevaluable: 0 }, gaps: [], excluded: ["资金流：首期不取数"],
    },
    members: {
      BK9001: {
        board_code: "BK9001", board_name: "行业甲", board_type: "industry", date: "2026-11-25",
        status: "ok", summary: { total: 2, with_bar: 2, with_turnover: 2, missing: 0 }, gaps: [], notes: [],
        members: [
          { code: "600101.SH", name: "甲一", kind: "stock", effective_from: "2026-01-01", effective_to: null,
            has_bar: true, close: 10.3, turnover: 1000, channel: "seed", fetched_at: null, shared_with_boards: 0, shared_boards: [] },
        ],
      },
    },
  };
}

describe("板块执行器", () => {
  const input = sectorInput();
  it("prompt 带上当日覆盖与成分事实，且明说不做资金流", () => {
    const prompt = buildSectorPrompt(input);
    expect(prompt).toContain("BK9001");
    expect(prompt).toContain("600101.SH");
    expect(prompt).toContain("资金流");
  });

  it("接受合法输出；引用未冻结证据直接失败", () => {
    const ok = parseSectorOutput(JSON.stringify({
      sectors: [{ board_code: "BK9001", reason: "覆盖完整", evidence: ["sector:BK9001:2026-11-25"], invalidation: "覆盖率跌破 95%" }],
      instruments: [{ code: "600101.SH", sector_code: "BK9001", reason: "成分内", evidence: ["market_bar:600101.SH:2026-11-25"], invalidation: "跌破" }],
      gaps: [],
    }), input);
    expect(ok.sectors).toHaveLength(1);
    expect(ok.instruments[0]!.close).toBe(10.3);
    expect(ok.no_fund_flow).toBe(true);
    expect(() => parseSectorOutput(JSON.stringify({
      sectors: [{ board_code: "BK9001", reason: "r", evidence: ["sector:FAKE:2026-11-25"], invalidation: "i" }],
    }), input)).toThrow(/未冻结的证据/);
  });

  it("引用不存在的板块或非成分标的都拒绝", () => {
    expect(() => parseSectorOutput(JSON.stringify({
      sectors: [{ board_code: "BK0000", reason: "r", evidence: ["sector:BK9001:2026-11-25"], invalidation: "i" }],
    }), input)).toThrow(/不存在的板块/);
    expect(() => parseSectorOutput(JSON.stringify({
      instruments: [{ code: "600999.SH", sector_code: "BK9001", reason: "r", evidence: ["market_bar:600101.SH:2026-11-25"], invalidation: "i" }],
    }), input)).toThrow(/不是当日任何板块的成分/);
  });

  it("空名单是有效结论", () => {
    const empty = parseSectorOutput(JSON.stringify({ sectors: [], instruments: [], gaps: [] }), input);
    expect(empty.empty_list).toBe(true);
    expect(empty.sectors).toHaveLength(0);
  });
});

describe("关注池复核执行器", () => {
  const input = {
    date: "2026-11-26",
    entry: {
      id: "7", pool: "attention" as const, instrument_code: "600101.SH", agent_id: "1",
      agent_version_id: "v1", source_run_id: "3", source_ref: "sector:3:1:v1:BK9001:600101.SH",
      entry_date: "2026-11-25", review_owner: "source_agent" as const, status: "active" as const,
      evidence: "market_bar:600101.SH:2026-11-25 · sector:BK9001:2026-11-25", invalidation: "跌破",
      invalidated_by_ref: null, invalidated_reason: null, last_reviewed_at: null,
      reviewed_by_agent_id: null, review_baseline_version_id: null, updated_at: "2026-11-26T00:00:00.000000Z",
    },
    reviewer: {
      agent_id: "1", version_id: "v1", version_no: 1, tools: ["market_query"],
      model_snapshot: null, prompt_content: "你是关注池复核 Agent。",
    },
    facts: [
      { code: "600101.SH", date: "2026-11-26", close: 10.4, prev_close: 10.3, return_pct: 0.97 },
      { code: "600101.SH", date: "2026-11-25", close: 10.3, prev_close: 10.0, return_pct: 3 },
    ],
  };

  it("只接受三种结论，证据须来自来源证据或当日事实", () => {
    expect(parsePoolReviewOutput(JSON.stringify({ verdict: "revalidated", reason: "仍成立", evidence: ["pool_entry:7"] }), input).verdict).toBe("revalidated");
    expect(parsePoolReviewOutput(JSON.stringify({
      verdict: "invalidated", reason: "r", evidence: ["market_bar:600101.SH:2026-11-26"],
    }), input).verdict).toBe("invalidated");
    expect(() => parsePoolReviewOutput(JSON.stringify({ verdict: "maybe", reason: "r" }), input)).toThrow(/结论非法/);
    expect(() => parsePoolReviewOutput(JSON.stringify({ verdict: "invalidated", reason: "r", evidence: ["market_bar:0:0"] }), input)).toThrow(/未冻结的证据/);
  });

  it("不给证据就失败：不再拿允许集合回填当“已确认”", () => {
    expect(() => parsePoolReviewOutput(JSON.stringify({ verdict: "revalidated", reason: "r" }), input))
      .toThrow(/证据必须是非空数组/u);
    expect(() => parsePoolReviewOutput(JSON.stringify({ verdict: "revalidated", reason: "r", evidence: [] }), input))
      .toThrow(/证据必须是非空数组/u);
  });

  it("prompt 带来源引用、失效条件与当日事实", () => {
    const prompt = buildPoolReviewPrompt(input);
    expect(prompt).toContain("sector:3:1:v1:BK9001:600101.SH");
    expect(prompt).toContain("跌破");
    expect(prompt).toContain("2026-11-26");
    expect(prompt).toContain("10.4");
  });
});

describe("自选研究执行器", () => {
  const input = {
    date: "2026-11-25",
    item: { id: "1", instrument_code: "600101.SH", note: null, active: true, daily_enabled: false, daily_agent_ids: [], added_at: "", removed_at: null, updated_at: "" },
    question: "量能怎么看？",
    agent: { id: "1", version_id: "v1", version_no: 1, model_id: "2", tools: ["market_query"] },
    facts: [{ code: "600101.SH", date: "2026-11-25", close: 10.3, prev_close: 10.0, return_pct: 3 }],
  };

  it("要点非空，证据须来自 facts", () => {
    const out = parseWatchOutput(JSON.stringify({
      summary: "放量上行", points: ["收盘 10.3"], evidence: ["market_bar:600101.SH:2026-11-25"],
      counter_evidence: [], invalidation: "跌破 10", gaps: [],
    }), input);
    expect(out.points).toHaveLength(1);
    expect(() => parseWatchOutput(JSON.stringify({ summary: "s", points: [], evidence: ["market_bar:600101.SH:2026-11-25"] }), input)).toThrow(/不能为空/);
    expect(() => parseWatchOutput(JSON.stringify({ summary: "s", points: ["p"], evidence: ["market_bar:600101.SH:2026-01-01"] }), input)).toThrow(/未冻结的证据/);
    expect(buildWatchPrompt(input)).toContain("量能怎么看");
  });

  it("证据集合校验函数本身拒绝空与越界", () => {
    expect(() => assertEvidenceSubset([], new Set(["a"]))).toThrow();
    expect(assertEvidenceSubset(["a"], new Set(["a", "b"]))).toEqual(["a"]);
  });
});

describe("盘前维持/调整一致性", () => {
  it("四个指数说法一致时取该结论与原因", () => {
    const only = preopenDecisionOf([
      { decision: "adjust", adjust_reason: "隔夜外盘走弱" },
      { decision: "adjust", adjust_reason: null },
    ]);
    expect(only.decision).toBe("adjust");
    expect(only.adjustReason).toBe("隔夜外盘走弱");
  });

  it("各指数说法不一致直接失败，不挑一个凑结论", () => {
    expect(() => preopenDecisionOf([{ decision: "maintain" }, { decision: "adjust" }]))
      .toThrowError(/盘前各指数提交的维持\/调整不一致/);
  });

  it("全缺 decision 也失败", () => {
    expect(() => preopenDecisionOf([{ decision: null }, { decision: null }])).toThrowError(/不一致/);
  });
});

describe("板块提示词的成分明细预算", () => {
  it("板块多时按板块等额压缩，并写明未列出的成分仍在总数里", () => {
    const input = sectorInput();
    const bigBoard = {
      ...input.members.BK9001!,
      members: Array.from({ length: 80 }, (_, index) => ({
        code: `60${String(index).padStart(4, "0")}.SH`, name: `甲${index}`, kind: "stock",
        effective_from: "2026-01-01", effective_to: null, has_bar: true, close: 10,
        turnover: index, channel: "seed", fetched_at: null, shared_with_boards: 0, shared_boards: [],
      })),
    };
    const many = Object.fromEntries(
      Array.from({ length: 500 }, (_, index) => [`BK${9000 + index}`, { ...bigBoard, board_code: `BK${9000 + index}` }]),
    ) as typeof input.members;
    const prompt = buildSectorPrompt({ ...input, members: many });
    expect(memberRowsBudget(500)).toBe(12);
    expect(prompt).toContain('"per_board":12');
    expect(prompt).toContain("未列出的成分仍计入板块成分总数");
    // 每板块只列成交额最高的 12 只：成交额 79 在其中、0 被挤出
    expect(prompt).toContain('"turnover":79');
    expect(prompt).not.toContain('"turnover":0');
  });

  it("板块少时保留每板块最多 60 行，不额外截断", () => {
    expect(memberRowsBudget(1)).toBe(60);
    expect(memberRowsBudget(0)).toBe(0);
  });
});

describe("板块介入目标日", () => {
  it("冻结的下一开市日会写进提示词，模型不用猜日期", () => {
    const input = { ...sectorInput(), for_date: "2026-11-30" };
    const prompt = buildSectorPrompt(input);
    expect(prompt).toContain('"for_date":"2026-11-30"');
  });

  it("没有冻结日期时给 null，不编一个日期", () => {
    const prompt = buildSectorPrompt(sectorInput());
    expect(prompt).toContain('"for_date":null');
  });
});

describe("板块首轮摘要输入", () => {
  const summary = {
    date: "2026-11-27", prev_open: "2026-11-26", version: "sha256:abc123",
    coverage_counts: {
      industry: { evaluable: 318, partial: 2, unevaluable: 0 },
      concept: { evaluable: 389, partial: 0, unevaluable: 2 },
    },
    benchmark: { code: "000300.SH", ret_1d: 4.17, ret_5d: 2.74, ret_20d: 1.95 },
    gaps: [],
    rows: [{
      board_code: "881101.TI", board_name: "种植业与林业", board_type: "industry" as const,
      coverage: "evaluable" as const, members: 29, with_bar: 29, price_ratio: 1,
      ret_1d: 3.22, ret_5d: 4.23, ret_20d: -2.52, rel_1d: -0.95, rel_5d: 1.49, rel_20d: -4.47,
      advancers: 28, comparable: 29, advance_ratio: 0.9655, turnover_ratio: 1.2,
      board_bar: true, gaps: [], evidence_no: "S1",
    }],
  };
  const input = { ...sectorInput(), for_date: "2026-11-30", summary } as never;

  it("首轮只发摘要行，不带成分明细与标的引用", () => {
    const prompt = buildSectorSummaryPrompt(input as never);
    expect(prompt).toContain("881101.TI");
    expect(prompt).toContain("S1");
    expect(prompt).toContain('"version":"sha256:abc123"');
    // 成分明细不再随首轮下发
    expect(prompt).not.toContain("600101.SH");
    expect(prompt.length).toBeLessThan(20_000);
  });

  it("摘要超预算时显式报行数与差额，不静默截断", () => {
    const rows = Array.from({ length: 8000 }, (_, index) => ({
      ...summary.rows[0]!, board_code: `B${index}.TI`, evidence_no: `S${index + 1}`,
    }));
    expect(() => buildSectorSummaryPrompt({ ...input, summary: { ...summary, rows } } as never))
      .toThrow(/PROMPT_BUDGET_EXCEEDED|超出预算/);
  });
});
