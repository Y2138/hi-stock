// 统一分析入口的读取面：时间点目录、单次回读、冻结数据摘要与分段。
// 触发面在没有域 Handler 时显式拒绝，不建注定失败的运行。

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { evidencePipelineEnabled } from "./switch.js";
import { analysisRunDetail, analysisSnapshotView, analysisTimeline, parseDomain, retryFailedBranches, triggerAnalysisRun } from "./api-service.js";
import { registerAnalysisHandler, registeredAnalysisDomains, resetAnalysisHandlersForTest } from "./registry.js";
import type { AcquiredData, AnalysisTaskHandler, ProcessedData, PromptAssembly } from "./types.js";
import { adoptIntradayCandidate } from "./sector-adopt.js";

const handler = (): AnalysisTaskHandler => ({
  domain: "market",
  async acquire(): Promise<AcquiredData> {
    return { asOf: new Date("2026-12-02T07:45:00Z"), parts: [], gaps: [], requiredGaps: [], coverage: {}, complete: true };
  },
  async process(input): Promise<ProcessedData> { return input; },
  async assemble(): Promise<PromptAssembly> { return { promptRefs: [], payload: {} }; },
  async execute(): Promise<unknown> { return {}; },
  async commit() { return { outcome: "complete" as const }; },
});

afterEach(() => {
  resetAnalysisHandlersForTest();
  vi.unstubAllEnvs();
});

const timelineRows = [
  { id: "11", status: "success", session_phase: "postclose", analysis_at: "2026-12-01T09:45:00.000Z",
    snapshot_id: "1", trigger_kind: "cron", pipeline_protocol: null, published: true, formal: true,
    index_status: "complete", headline_json: { headline: "盘后正式" } },
  { id: "12", status: "success", session_phase: "intraday", analysis_at: "2026-12-02T02:05:00.000Z",
    snapshot_id: "2", trigger_kind: "manual", pipeline_protocol: "analysis_pipeline.v1", published: true,
    formal: false, index_status: "complete", headline_json: { headline: "10:05 盘中" } },
  { id: "13", status: "running", session_phase: "intraday", analysis_at: "2026-12-02T02:30:00.000Z",
    snapshot_id: null, trigger_kind: "manual", pipeline_protocol: "analysis_pipeline.v1", published: false,
    formal: null, index_status: null, headline_json: null },
];

class FakeDb {
  constructor(
    private readonly rows: unknown[] = timelineRows,
    private readonly detail: Record<string, unknown> = {
      id: "12", status: "success", target_date: "2026-12-02", session_phase: "intraday",
      analysis_at: "2026-12-02T02:05:00.000Z", snapshot_id: null, side_effect_policy: "none",
      formal: false, trigger_kind: "manual", scope_key: "global", data_gaps: [], log: "",
      pipeline_protocol: "analysis_pipeline.v1",
    },
    private readonly result: unknown = { kind: "postclose" },
  ) {}
  async query<T>(sql: string): Promise<{ rows: T[] }> {
    if (sql.includes("LEFT JOIN analysis_run_index")) return { rows: this.rows as T[] };
    if (sql.includes("FROM job_run r JOIN job_definition d")) {
      return { rows: [this.detail] as T[] };
    }
    if (sql.includes("FROM market_analysis_result")) return { rows: [this.result] as T[] };
    return { rows: [] };
  }
}

describe("时间点目录与回读", () => {
  it("按 analysis_at 升序；在途标 awaiting_data；默认取最新已发布完成项", async () => {
    const result = await analysisTimeline(new FakeDb() as never, "market", { date: "2026-12-02" });
    const items = result.items as Array<{ run_id: string; awaiting_data: boolean; time_source: string }>;
    expect(items.map((item) => item.run_id)).toEqual(["11", "12", "13"]);
    expect(items[2]!.awaiting_data).toBe(true);
    expect(items[0]!.time_source).toBe("legacy_proxy");
    expect(items[1]!.time_source).toBe("pipeline");
    expect(result.default_run_id).toBe("12");
  });

  it("大盘优先选择最新发布的可读报告，部分完成但已有正文时也可选", async () => {
    const partial = [...timelineRows.slice(0, 2), {
      ...timelineRows[1]!, id: "14", analysis_at: "2026-12-02T03:00:00.000Z", index_status: "partial",
      status: "partial",
    }];
    const result = await analysisTimeline(new FakeDb(partial) as never, "market", { date: "2026-12-02" });
    expect(result.default_run_id).toBe("14");
  });

  it("盘前产物以正文编号入目录，同份调度回执不重复，任务链接指回真实运行", async () => {
    const key = "expectation:preopen:2026-12-08:formal:run:1679";
    const preopen = { ...timelineRows[0]!, session_phase: "preopen", job_code: "market_preopen_adjust",
      target_date: "2026-12-08", analysis_at: "2026-12-08T01:14:14Z", business_key: key };
    const result = await analysisTimeline(new FakeDb([
      { ...preopen, id: "1679", direct: false, shadow: false },
      { ...preopen, id: "1680", direct: true, shadow: true },
      { ...timelineRows[1]!, id: "1685", analysis_at: "2026-12-08T05:25:24Z", target_date: "2026-12-08" },
    ]) as never, "market", { date: "2026-12-08" });
    expect(result.items).toMatchObject([{ run_id: "1680", task_run_id: "1679", session_phase: "preopen" }, { run_id: "1685" }]);
    expect(result.default_run_id).toBe("1685");
  });

  it("单次回读返回运行、快照与结论；快照缺失时显式 null", async () => {
    const db = new FakeDb();
    const detail = await analysisRunDetail(db as never, "market", "12");
    expect((detail.run as { run_id: string }).run_id).toBe("12");
    expect(detail.snapshot).toBeNull();
    expect(detail.result).toEqual({ kind: "postclose" });
  });

  it("工具证据运行：目录标 tool_evidence、不算等待冻结；详情不返回快照或原始载荷", async () => {
    const evidenceRow = {
      id: "15", status: "success", session_phase: "postclose", analysis_at: "2026-12-03T07:50:00.000Z",
      snapshot_id: null, trigger_kind: "manual", pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
      published: true, formal: false, index_status: "complete", data_mode: "tool_evidence",
      headline_json: { data_mode: "tool_evidence" },
    };
    const timeline = await analysisTimeline(new FakeDb([evidenceRow]) as never, "market", { date: "2026-12-03" });
    const item = (timeline.items as Array<Record<string, unknown>>)[0]!;
    expect(item.data_mode).toBe("tool_evidence");
    expect(item.awaiting_data).toBe(false);
    expect(item.time_source).toBe("tool_evidence");

    const detail = await analysisRunDetail(new FakeDb([], {
      ...evidenceRow, target_date: "2026-12-03", scope_key: "global", data_gaps: [], log: "",
      side_effect_policy: "none", pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
    }) as never, "market", "15");
    expect(detail).not.toHaveProperty("snapshot");
    expect(detail).not.toHaveProperty("facts");
    expect(detail).not.toHaveProperty("branches");
    expect(detail).not.toHaveProperty("result");
    expect((detail.run as { data_mode: string }).data_mode).toBe("tool_evidence");
    expect(detail.conclusion).toMatchObject({ as_of: null, for_date: null, gaps: [] });
  });

  it("2.0 详情：17:00 受理与 15:00 行情锚点分开投影", async () => {
    const detail = await analysisRunDetail(new FakeDb([], {
      id: "19", status: "success", target_date: "2026-12-03", session_phase: "postclose",
      analysis_at: "2026-12-03T09:00:00.000Z", snapshot_id: null, side_effect_policy: "none",
      formal: false, trigger_kind: "manual", scope_key: "global", data_gaps: [], log: "",
      pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
    }, {
      kind: "postclose", commentary_json: null, indices_json: [],
      recap_json: { as_of: "2026-12-03T15:00:00+08:00", for_date: "2026-12-04", index_values: [], gaps: [] },
      gaps_json: [],
    }) as never, "market", "19");
    // FakeDb 的 result 固定为空；用数据行验证 run 时点，market_as_of 由 recap 投影。
    expect((detail.run as { analysis_at: string }).analysis_at).toBe("2026-12-03T09:00:00.000Z");
    expect(detail.market_as_of).toBe("2026-12-03T15:00:00+08:00");
    expect((detail.conclusion as { as_of: string }).as_of).toBe("2026-12-03T15:00:00+08:00");
  });

  it("证据协议在途但目录未发布：标 tool_evidence，不显示等待冻结", async () => {
    const running = {
      id: "18", status: "running", session_phase: "postclose", analysis_at: "2026-12-03T09:00:00.000Z",
      snapshot_id: null, trigger_kind: "manual", pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
      published: false, formal: null, index_status: null, data_mode: null, headline_json: null,
    };
    const timeline = await analysisTimeline(new FakeDb([running]) as never, "market", { date: "2026-12-03" });
    const item = (timeline.items as Array<Record<string, unknown>>)[0]!;
    expect(item.data_mode).toBe("tool_evidence");
    expect(item.awaiting_data).toBe(false);
    expect(item.time_source).toBe("tool_evidence");
  });

  it("2.0 失败运行：按原号给错误码与缺项，无正文/日志/快照", async () => {
    const detail = await analysisRunDetail(new FakeDb([], {
      id: "17", status: "failed", target_date: "2026-12-03", session_phase: "postclose",
      analysis_at: "2026-12-03T09:00:00.000Z", snapshot_id: null, side_effect_policy: "none",
      formal: false, trigger_kind: "manual", scope_key: "global",
      data_gaps: ["EVIDENCE_INCOMPLETE：000688.SH 缺目标日 2026-12-03 的必要证据"],
      log: "内部堆栈不应返回", pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
    }) as never, "market", "17");
    expect((detail.run as { status: string }).status).toBe("failed");
    expect(detail.gaps).toEqual(["EVIDENCE_INCOMPLETE：000688.SH 缺目标日 2026-12-03 的必要证据"]);
    expect(detail.error_code).toBe("EVIDENCE_INCOMPLETE");
    expect(detail).not.toHaveProperty("snapshot");
    expect(detail).not.toHaveProperty("facts");
    expect(detail).not.toHaveProperty("result");
    expect(JSON.stringify(detail)).not.toContain("内部堆栈");
  });

  it("按指定运行号读失败结果：不被最新成功项替换", async () => {
    const detail = await analysisRunDetail(new FakeDb([], {
      id: "16", status: "failed", target_date: "2026-12-02", session_phase: "postclose",
      analysis_at: "2026-12-02T07:45:00.000Z", snapshot_id: null, side_effect_policy: "none",
      formal: false, trigger_kind: "manual", scope_key: "global", data_gaps: ["缺证据"],
      log: "", pipeline_protocol: "analysis_pipeline.v1",
    }) as never, "market", "16");
    expect((detail.run as { status: string }).status).toBe("failed");
    expect((detail.run as { run_id: string }).run_id).toBe("16");
    expect(detail.result).toEqual({ kind: "postclose" });
  });

  it("非法 domain / 日期直接拒绝", async () => {
    expect(() => parseDomain("unknown")).toThrow();
    await expect(analysisTimeline(new FakeDb() as never, "market", { date: "2026/12/02" }))
      .rejects.toMatchObject({ httpStatus: 400 });
  });

  it("冻结数据无分段时报 404，不返回空壳", async () => {
    await expect(analysisSnapshotView(new FakeDb() as never, "999"))
      .rejects.toMatchObject({ httpStatus: 404 });
  });
});

describe("失败受理重试", () => {
  it("证据协议失败运行无快照：重试服务受理并写 replay_only，不要求 snapshot", async () => {
    const calls: Array<{ sql: string; params: unknown[] }> = [];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        calls.push({ sql, params });
        if (sql.includes("current_database()")) {
          return { rows: [{ database: "stock", database_oid: "16384" }] };
        }
        if (sql.startsWith("SELECT r.id::text")) {
          return { rows: [{
            id: "1605", job_id: "1", scope_key: "global", status: "failed", snapshot_id: null,
            attempt_count: 1, pipeline_protocol: "analysis_pipeline.tool_evidence.v1",
            trigger_kind: "manual", side_effect_policy: "none", formal: false,
          }] };
        }
        if (sql.startsWith("UPDATE job_run SET status = 'queued'")) {
          return { rows: [{ attempt_count: 2 }] };
        }
        return { rows: [] };
      },
      connect: async () => ({
        query: async (sql: string, params: unknown[] = []) => pool.query(sql, params),
        release: () => {},
      }),
    };
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    vi.stubEnv("WORKBENCH_MODE", "takeover");
    vi.stubEnv("WORKBENCH_WRITE_ENABLED", "1");
    vi.stubEnv("WORKBENCH_WRITE_CAPABILITIES", "plan");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB", "stock");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB_OID", "16384");
    vi.stubEnv("WORKBENCH_TAKEOVER_CONFIRM", "1");
    const result = await retryFailedBranches(pool as never, "market", "1605");
    expect(result).toMatchObject({ retried: true, attempt: 2 });
    const update = calls.find((call) => call.sql.startsWith("UPDATE job_run SET status = 'queued'"));
    expect(update?.sql).toContain("evidence_replay_only = (pipeline_protocol = $4)");
    expect(update?.params[3]).toBe("analysis_pipeline.tool_evidence.v1");
  });
});

describe("新协议准入", () => {
  it("证据协议默认关闭：打开旧域开关不会自动把手动盘后切到新协议", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    vi.stubEnv("WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS", undefined);
    expect(evidencePipelineEnabled("market")).toBe(false);
    vi.stubEnv("WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS", "market");
    expect(evidencePipelineEnabled("market")).toBe(true);
    expect(evidencePipelineEnabled("sector")).toBe(false);
  });
});

describe("触发闸门", () => {
  // 按域开关默认关闭：要验后面的闸门必须先显式开启这个域
  beforeEach(() => { vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market,sector"); });

  it("域未启用统一流水线时明确拒绝，不建运行", async () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "");
    const writes: string[] = [];
    const pool = {
      query: async (sql: string) => { writes.push(sql); return { rows: [] }; },
    } as never;
    await expect(triggerAnalysisRun(pool, "market", { mode: "intraday" }))
      .rejects.toMatchObject({ code: "PIPELINE_DISABLED" });
    expect(writes.some((sql) => sql.includes("INSERT INTO job_run"))).toBe(false);
  });

  it("域未接入 Handler 时拒绝，不建运行", async () => {
    const writes: string[] = [];
    const pool = {
      query: async (sql: string) => { writes.push(sql); return { rows: [] }; },
    } as never;
    expect(registeredAnalysisDomains()).toEqual([]);
    await expect(triggerAnalysisRun(pool, "market", { mode: "intraday" }))
      .rejects.toMatchObject({ code: "DOMAIN_NOT_READY" });
    expect(writes.some((sql) => sql.includes("INSERT INTO job_run"))).toBe(false);
  });

  it("mode 非法时拒绝", async () => {
    registerAnalysisHandler("market", handler);
    const pool = { query: async () => ({ rows: [] }) } as never;
    await expect(triggerAnalysisRun(pool, "market", { mode: "now" }))
      .rejects.toMatchObject({ httpStatus: 400 });
  });
});

/** 入参校验发生在任何查询之前，这里给一个一被调用就失败的连接即可。 */
function unusablePool() {
  const fail = async () => {
    throw new Error("入参非法时不应触库");
  };
  return { query: fail, connect: fail } as never;
}

const valid = {
  runId: "1",
  branchId: "agent:1",
  submissionId: "9",
  instrumentCode: "600000.SH",
  boardCode: "B1",
};

describe("盘中手动采纳入参", () => {
  it("代码必须是 6 位加 .SH/.SZ/.BJ", async () => {
    await expect(adoptIntradayCandidate(unusablePool(), { ...valid, instrumentCode: "600000" }))
      .rejects.toMatchObject({ httpStatus: 400 });
  });

  it("必须给出板块、分支与候选回执 id", async () => {
    await expect(adoptIntradayCandidate(unusablePool(), { ...valid, boardCode: "" }))
      .rejects.toMatchObject({ httpStatus: 400 });
    await expect(adoptIntradayCandidate(unusablePool(), { ...valid, branchId: "" }))
      .rejects.toMatchObject({ httpStatus: 400 });
    await expect(adoptIntradayCandidate(unusablePool(), { ...valid, submissionId: "abc" }))
      .rejects.toMatchObject({ httpStatus: 400 });
  });
});
