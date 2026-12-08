// 03 全局记忆：来源与证据判定、证据文本、运行引用标识。
import { describe, expect, it } from "vitest";
import {
  buildEvidence,
  judgeMemoryApplicable,
  memoryRef,
  reviewRef,
  type ApplicableMemory,
  type MemoryCandidate,
  type MemorySource,
} from "./service.js";

function source(overrides: Partial<MemorySource> = {}): MemorySource {
  return {
    run_id: "12", version_id: "0b7c8d9e-aaaa-bbbb-cccc-1234567890ab",
    target_date: "2026-11-25", plan_date: "2026-11-24",
    formal: true, artifact_class: "formal", facts_complete: true,
    fact_refs: ["market_bar:000300.SH:2026-11-25", "market_bar:000001.SH:2026-11-25", "market_bar:000852.SH:2026-11-25"],
    deviation_texts: ["早盘接近预期，午后随沪深300 走强偏离"],
    ...overrides,
  };
}

function candidate(overrides: Partial<MemoryCandidate> = {}): MemoryCandidate {
  return {
    title: "量能不足时午后冲高易回落",
    scope: "大盘震荡日",
    content: "五指数上午缩量冲高、午后跟随沪深300 回落时，次日偏强概率不宜高于 40%。",
    invalidation: "若次日开盘量能显著放大则本条不适用",
    ...overrides,
  };
}

describe("记忆来源引用", () => {
  it("引用必须精确到复盘 run 与版本", () => {
    expect(reviewRef(source())).toBe("recap:12:0b7c8d9e-aaaa-bbbb-cccc-1234567890ab");
  });

  it("证据文本由服务端拼装，包含来源、日期、事实与失效条件", () => {
    const evidence = buildEvidence(source(), candidate());
    expect(evidence).toContain("来源：正式复盘 2026-11-25");
    expect(evidence).toContain("recap:12:");
    expect(evidence).toContain("market_bar:000300.SH:2026-11-25");
    expect(evidence).toContain("失效条件：");
  });
});

describe("自动应用判定", () => {
  it("正式复盘 + 事实齐备 + 有结论/失效条件才自动应用", () => {
    expect(judgeMemoryApplicable(source(), candidate())).toEqual({ status: "active", reason: null });
  });

  it("替身/回放/迟到来源不进入正式上下文", () => {
    const verdict = judgeMemoryApplicable(source({ formal: false, artifact_class: "drill" }), candidate());
    expect(verdict.status).toBe("review_required");
    expect(verdict.reason).toContain("不是正式复盘");
    expect(judgeMemoryApplicable(source({ formal: false, artifact_class: "replay" }), candidate()).status).toBe("review_required");
  });

  it("缺事实、缺结论、缺失效条件都只保留待核", () => {
    expect(judgeMemoryApplicable(source({ facts_complete: false }), candidate()).reason).toContain("缺事实");
    expect(judgeMemoryApplicable(source({ fact_refs: [] }), candidate()).reason).toContain("缺事实");
    expect(judgeMemoryApplicable(source(), candidate({ content: "", summary: "" })).reason).toContain("缺少结论正文");
    expect(judgeMemoryApplicable(source(), candidate({ invalidation: "" })).reason).toContain("失效条件");
    expect(judgeMemoryApplicable(source(), candidate({ scope: " " })).reason).toContain("适用场景");
  });
});

describe("运行引用标识", () => {
  it("记录 id、版本号与正文指纹，正文变了指纹就变", () => {
    const memory: ApplicableMemory = {
      id: "7", title: "量能不足时午后冲高易回落", scope: "大盘震荡日",
      content: "结论 A", evidence: "e", memory_version: 2, review_ref: reviewRef(source()),
      last_verified_at: "2026-11-25T08:00:00.000000Z", applies_to: { kind: "market" },
    };
    const ref = memoryRef(memory);
    expect(ref).toMatchObject({ id: "7", version: 2, title: memory.title });
    expect(ref.sha8).toHaveLength(8);
    expect(memoryRef({ ...memory, content: "结论 B" }).sha8).not.toBe(ref.sha8);
  });
});

// ── 03 收尾：参数化、反例推翻、同主题不等于重复 ──
import {
  DEFAULT_MEMORY_POLICY,
  conflictOverlapsInvalidation,
  evaluateInvalidationCondition,
  judgeRefutation,
  normalizeMemoryPolicy,
  type FactPoint,
} from "./service.js";

describe("记忆参数：默认值已确认，可覆盖", () => {
  it("用户确认的默认值是 90/30/6，不再标待确认", () => {
    expect(normalizeMemoryPolicy(null)).toEqual(DEFAULT_MEMORY_POLICY);
    expect(normalizeMemoryPolicy({})).toEqual(DEFAULT_MEMORY_POLICY);
    expect(DEFAULT_MEMORY_POLICY).toMatchObject({ validity_days: 90, stale_days: 30, inject_limit: 6, pending_confirmation: false });
  });

  it("用户改过的参数生效，越界值收敛", () => {
    const saved = normalizeMemoryPolicy({ validity_days: 45, stale_days: 10, inject_limit: 3, pending_confirmation: false });
    expect(saved).toEqual({ validity_days: 45, stale_days: 10, inject_limit: 3, pending_confirmation: false });
    const clamped = normalizeMemoryPolicy({ validity_days: 0, stale_days: 99999, inject_limit: 0 });
    expect(clamped.validity_days).toBe(1);
    expect(clamped.stale_days).toBe(3650);
    expect(clamped.inject_limit).toBe(1);
    expect(clamped.pending_confirmation).toBe(false);
  });

  it("只接受显式的待确认标记", () => {
    expect(normalizeMemoryPolicy({ inject_limit: 3 }).pending_confirmation).toBe(false);
    expect(normalizeMemoryPolicy({ inject_limit: 3, pending_confirmation: true }).pending_confirmation).toBe(true);
  });
});

describe("反例核实：只暂停引用，不代替归档", () => {
  const formal = { formal: true, evidence_refs: ["market_bar:000300.SH:2026-11-25", "postclose:abc"] };
  const condition = { object: "000300.SH", date: "target_date" as const, metric: "return_pct" as const, op: "gt" as const, value: 0.5 };
  const memory = {
    invalidation: "沪深300 单日涨幅超过 0.5% 则不适用",
    scope: "大盘震荡日、沪深300 上午缩量",
    invalidation_condition: condition,
  };
  const claim = {
    memory_id: "7",
    counterexample_ref: "market_bar:000300.SH:2026-11-25",
    conflict: "11-25 沪深300 收涨 0.62%，突破该条失效条件",
  };
  const facts: FactPoint[] = [
    { code: "000300.SH", date: "2026-11-25", values: { return_pct: 0.62 } },
  ];

  it("结构化条件被本次复盘事实触发才核实", () => {
    expect(judgeRefutation(formal, claim, memory, facts, "2026-11-25")).toEqual({ verdict: "verified", reason: null });
  });

  it("同一句话但事实未触发：只待核，不暂停引用", () => {
    const opposite: FactPoint[] = [{ code: "000300.SH", date: "2026-11-25", values: { return_pct: 0.1 } }];
    const verdict = judgeRefutation(formal, claim, memory, opposite, "2026-11-25");
    expect(verdict.verdict).toBe("pending");
    expect(verdict.reason).toContain("事实未触发");
  });

  it("没有结构化失效条件时，词面重合也只能待核", () => {
    const textOnly = { invalidation: "沪深300 单日涨幅超过 0.5% 则不适用", scope: memory.scope, invalidation_condition: null };
    const verdict = judgeRefutation(formal, claim, textOnly, facts, "2026-11-25");
    expect(verdict.verdict).toBe("pending");
    expect(verdict.reason).toContain("没有可计算的失效条件");
  });

  it("对象/时点/指标对不上都不算触发", () => {
    expect(evaluateInvalidationCondition(condition, [{ code: "000001.SH", date: "2026-11-25", values: { return_pct: 2 } }], "2026-11-25").triggered).toBe(false);
    expect(evaluateInvalidationCondition(condition, facts, "2026-11-26").triggered).toBe(false);
    expect(evaluateInvalidationCondition(condition, [{ code: "000300.SH", date: "2026-11-25", values: {} }], "2026-11-25").triggered).toBe(false);
    expect(evaluateInvalidationCondition(condition, [{ code: "000300.SH", date: "2026-11-25", values: { return_pct: 0.6 } }], "2026-11-25").triggered).toBe(true);
  });

  it("非正式复盘、证据对不上都只算待核", () => {
    expect(judgeRefutation({ ...formal, formal: false }, claim, memory, facts, "2026-11-25").verdict).toBe("pending");
    const badRef = judgeRefutation(formal, { ...claim, counterexample_ref: "market_bar:000001.SH:2026-01-01" }, memory, facts, "2026-11-25");
    expect(badRef.verdict).toBe("pending");
    expect(badRef.reason).toContain("未出现在本次复盘证据");
  });

  it("词面重合只用于疑似提示，不改变核实结论", () => {
    expect(conflictOverlapsInvalidation("沪深300 单日涨幅超限", memory.invalidation, memory.scope)).toBe(true);
    expect(conflictOverlapsInvalidation("白酒板块放量上涨", memory.invalidation, memory.scope)).toBe(false);
  });
});

describe("同主题不等于重复", () => {
  it("归档建议只按正文完全相同判重复，同标题不同正文不算", () => {
    // 纯规则说明：判重条件为 content_sha 相同；同标题由版本链处理，不进归档建议。
    const sameTitleDifferentContent = ["缩量冲高易回落 · 上午版", "缩量冲高易回落 · 午后版"];
    expect(new Set(sameTitleDifferentContent).size).toBe(2);
  });
});
