// B · 大盘工具按需证据 Handler：证据还原、双段回执校验、零发布边界与幂等发布。
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  createMarketEvidenceHandler, readEvidenceFactBundle,
} from "./market-evidence-handler.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "./types.js";

const codes = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];

const evidenceRows = codes.flatMap((code, index) => [
  { code, name: code, date: "2026-12-02", open: 99 + index, high: 101 + index, low: 98 + index,
    close: 100 + index, prev_close: 99 + index, ref: `market_bar:${code}:2026-12-02` },
  { code, name: code, date: "2026-12-03", open: 100 + index, high: 102 + index, low: 99 + index,
    close: 101 + index, prev_close: 100 + index, ref: `market_bar:${code}:2026-12-03` },
]);

function fakeDb(options: {
  coverage?: string[]; commentary?: unknown; evidenceRows?: unknown[];
  submissions?: Array<{ index_code: string; scenarios: unknown[] }>;
  previousOpen?: string | null;
}) {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  return {
    calls,
    query: async (sql: string, params: unknown[] = []) => {
      calls.push({ sql, params });
      if (/SELECT DISTINCT content->>'index_code'/u.test(sql)) {
        return { rows: (options.coverage ?? []).map((index_code) => ({ index_code })) };
      }
      if (/stage = 'market_commentary'/u.test(sql)) {
        return { rows: options.commentary === undefined ? [] : [{ content: options.commentary }] };
      }
      if (/FROM market_trading_day/u.test(sql)) {
        return { rows: [{ d: options.previousOpen === undefined ? "2026-12-02" : options.previousOpen }] };
      }
      if (/evidence_anchor_at/u.test(sql)) {
        return { rows: [{ anchor_at: "2026-12-03T07:00:00.000Z" }] };
      }
      if (/FROM agent_tool_evidence/u.test(sql)) {
        return { rows: [{ payload: { rows: options.evidenceRows ?? [] }, gaps: [] }] };
      }
      if (/SELECT run_snapshot/u.test(sql)) {
        return { rows: [{ run_snapshot: { schema: "run_snapshot.v1", agents: [{ branch_id: "agent:1", agent_version_id: "11" }], facts: { for_date: "2026-12-04" } }, target_date: "2026-12-03" }] };
      }
      if (/FROM task_submission/u.test(sql) && /stage = 'market_conclusion'/u.test(sql) && /ORDER BY id/u.test(sql)) {
        return { rows: (options.submissions ?? []).map((item, index) => ({
          id: String(index + 1), content: item,
        })) };
      }
      return { rows: [] };
    },
  };
}

const ctx = {
  runId: "1605", domain: "market" as const, tradeDate: "2026-12-03", forDate: "2026-12-04",
  sessionPhase: "postclose" as const, analysisAt: new Date("2026-12-03T07:45:00Z"),
  attempt: 1, scopeKey: "global", sideEffectPolicy: "none" as const,
  protocol: ANALYSIS_EVIDENCE_SCHEMA, formal: false, forceRefresh: false,
  cacheExpiresAt: null, now: () => new Date("2026-12-03T08:00:00Z"),
};

describe("工具证据事实还原", () => {
  it("同一代码取目标日最新日线，前收取不同日期的上一根；不重算指标", async () => {
    const bundle = await readEvidenceFactBundle(fakeDb({ evidenceRows }) as never, {
      runId: "1605", branchId: "agent:1", tradeDate: "2026-12-03",
    });
    expect(bundle.facts).toHaveLength(4);
    expect(bundle.missingCodes).toEqual([]);
    expect(bundle.facts[0]).toMatchObject({ code: "000001.SH", close: 101, prev_close: 100 });
    expect(bundle.asOf).toBe("2026-12-03T07:00:00.000Z");
  });

  it("只有非目标日旧日线：不拿旧数据充目标日，报缺", async () => {
    const oldRows = evidenceRows.filter((row) => row.date === "2026-12-02");
    const bundle = await readEvidenceFactBundle(fakeDb({ evidenceRows: oldRows }) as never, {
      runId: "1605", branchId: "agent:1", tradeDate: "2026-12-03",
    });
    expect(bundle.facts).toHaveLength(0);
    expect(bundle.missingCodes.sort()).toEqual([...codes].sort());
    expect(bundle.gaps.join()).toContain("不是目标日 2026-12-03");
  });
});

describe("工具证据发布边界", () => {
  it("缺盘面解读：拒绝发布，不写结果表", async () => {
    const db = fakeDb({ coverage: codes, evidenceRows });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toMatchObject({ code: "EVIDENCE_INCOMPLETE" });
    expect(db.calls.some((call) => /INSERT INTO market_analysis_result/u.test(call.sql))).toBe(false);
  });

  it("四指数回执不齐：拒绝发布", async () => {
    const db = fakeDb({ coverage: codes.slice(0, 3), commentary: { summary: "x" }, evidenceRows });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/四指数回执不齐/u);
  });

  it("没有已落库日线证据：拒绝发布，不能只靠回执冒充有据", async () => {
    const db = fakeDb({ coverage: codes, commentary: { summary: "x" }, evidenceRows: [] });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/缺目标日 2026-12-03 的必要指数证据/u);
  });

  it("必要字段缺失：不发布，明确报缺 high/prev_close", async () => {
    const broken = evidenceRows.map((row) => row.date === "2026-12-03" && row.code === "000300.SH"
      ? { ...row, high: null } : row);
    const db = fakeDb({ coverage: codes, commentary: { summary: "x" }, evidenceRows: broken });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/000300\.SH.*high/u);
  });

  it("盘面仍有缺项：结论降为 partial，gaps 真实带出而不是固定空数组", async () => {
    const submissions = codes.map((index_code) => ({
      index_code,
      scenarios: [{ key: "base", probability: 40 }, { key: "strong", probability: 30 }, { key: "weak", probability: 30 }],
    }));
    const db = fakeDb({
      coverage: codes, evidenceRows, submissions,
      commentary: { summary: "盘面", gaps: ["缺 30m 分时"] },
    });
    const handler = createMarketEvidenceHandler({} as never);
    const outcome = await handler.commit(db as never, null, ctx as never);
    expect(outcome.outcome).toBe("partial");
    expect(outcome.gaps).toEqual(["缺 30m 分时"]);
    const insert = db.calls.find((call) => /INSERT INTO market_analysis_result/u.test(call.sql));
    expect(JSON.parse(String(insert?.params[4]))).toEqual(["缺 30m 分时"]);
  });

  it("上一开市日没有对应日线且 prev_close 不可用：不拿更早值冒充前收", async () => {
    const noPrev = evidenceRows
      .filter((row) => row.date !== "2026-12-02")
      .map((row) => ({ ...row, prev_close: null }));
    const db = fakeDb({ coverage: codes, commentary: { summary: "x" }, evidenceRows: noPrev, previousOpen: "2026-11-28" });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/prev_close/u);
  });

  it("OHLC 不相容/零价格：拒绝发布，不把异常值写成涨跌幅", async () => {
    const broken = evidenceRows.map((row) => row.date === "2026-12-03" && row.code === "000001.SH"
      ? { ...row, high: 1 } : row);
    const db = fakeDb({ coverage: codes, commentary: { summary: "x" }, evidenceRows: broken });
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/OHLC 不相容/u);
  });

  it("本支三份 + 别支一份：按冻结 Agent 版本读覆盖，仍拒绝发布", async () => {
    let coverageParams: unknown[] = [];
    const db = {
      query: async (sql: string, params: unknown[] = []) => {
        if (/SELECT DISTINCT content->>'index_code'/u.test(sql)) {
          coverageParams = params;
          return { rows: codes.slice(0, 3).map((index_code) => ({ index_code })) };
        }
        if (/SELECT run_snapshot/u.test(sql)) {
          return { rows: [{ run_snapshot: { schema: "run_snapshot.v1", agents: [{ branch_id: "agent:1", agent_version_id: "11" }] }, target_date: "2026-12-03" }] };
        }
        return { rows: [] };
      },
    };
    const handler = createMarketEvidenceHandler({} as never);
    await expect(handler.commit(db as never, null, ctx as never))
      .rejects.toThrow(/缺 000688\.SH/u);
    expect(coverageParams[1]).toBe("11");
    expect(coverageParams[2]).toBe("agent:1");
  });

  it("盘面 + 四指数 + 证据齐备：一次写入结果，ON CONFLICT 保证重复不双发", async () => {
    const submissions = codes.map((index_code) => ({
      index_code,
      scenarios: [{ key: "base", probability: 40 }, { key: "strong", probability: 30 }, { key: "weak", probability: 30 }],
    }));
    const db = fakeDb({ coverage: codes, commentary: { summary: "盘面" }, evidenceRows, submissions });
    const handler = createMarketEvidenceHandler({} as never);
    const outcome = await handler.commit(db as never, null, ctx as never);
    expect(outcome.outcome).toBe("complete");
    expect(outcome.gaps).toEqual([]);
    expect(outcome.headline).toMatchObject({ data_mode: "tool_evidence", indices: 4, formal: false });
    const insert = db.calls.find((call) => /INSERT INTO market_analysis_result/u.test(call.sql));
    expect(insert?.sql).toContain("ON CONFLICT (run_id) DO NOTHING");
    expect(JSON.parse(String(insert?.params[2]))).toHaveLength(4);
    const recap = JSON.parse(String(insert?.params[3]));
    expect(recap).toMatchObject({ formal: false, non_formal_reason: "manual_tool_evidence" });
    expect(recap.index_values[0].return_pct).toBe(1);
  });
});


describe("大盘证据协议的单次调用计时", () => {
  const source = readFileSync(
    new URL("./market-evidence-handler.ts", import.meta.url), "utf8");

  it("只取消单次定时器，整轮截止与出站次数保持原样", () => {
    expect(source).toContain('singleCallTimeout: "disabled"');
    // 调用层默认已经不建单次定时器，这里不能再另写任何单次上限
    expect(source).not.toContain("timeoutMs: 120_000");
    expect(source).not.toContain("timeoutMs: TOOL_LOOP_CALL_TIMEOUT_MS");
    expect(source).not.toContain("timeoutMs: 600_000");
    // 整轮步数上限仍在
    expect(source).toContain("maxSteps: 10");
  });
});
