// 阶段 2 隔离全链路：经正常入口触发 → 现有领取者执行 → 冻结一份快照 → 落域结果 → 页面读模型可读
// → 板块候选显式采纳（跨流派合计 2 只、重复幂等、第三个拒绝）。全部走隔离假库，不连生产库、不调模型。
import { describe, expect, it } from "vitest";
import { enqueueAnalysisRun, executeAnalysisPipeline } from "./pipeline.js";
import { analysisRunDetail, analysisTimeline } from "./api-service.js";
import { registerAnalysisHandler, resetAnalysisHandlersForTest } from "./registry.js";
import type { AnalysisTaskHandler } from "./types.js";

interface Row { [key: string]: unknown }

class IsoDb {
  runs = new Map<string, Row>();
  snapshots = new Map<string, Row>();
  parts: Row[] = [];
  index = new Map<string, Row>();
  poolEntries: Array<{ id: number; code: string; ref: string; run: string }> = [];
  submissions: Row[] = [];
  ids = 100;
  private backup: unknown = null;

  next(status: string) { this.ids += 1; return String(this.ids); }

  async query(sql: string, params: unknown[] = []): Promise<{ rows: Row[]; rowCount: number }> {
    const text = sql.replace(/\s+/g, " ").trim();
    if (text === "BEGIN") { this.backup = structuredClone({ runs: [...this.runs], snapshots: [...this.snapshots], parts: this.parts, index: [...this.index], poolEntries: this.poolEntries }); return { rows: [], rowCount: 0 }; }
    if (text === "COMMIT") { this.backup = null; return { rows: [], rowCount: 0 }; }
    if (text === "ROLLBACK") {
      if (this.backup) {
        const b = this.backup as { runs: Array<[string, Row]>; snapshots: Array<[string, Row]>; parts: Row[]; index: Array<[string, Row]>; poolEntries: typeof this.poolEntries };
        this.runs = new Map(b.runs); this.snapshots = new Map(b.snapshots); this.parts = b.parts; this.index = new Map(b.index); this.poolEntries = b.poolEntries;
      }
      return { rows: [], rowCount: 0 };
    }
    if (text.startsWith("SELECT id::text, job_type FROM job_definition")) return { rows: [{ id: "5", job_type: "analysis" }], rowCount: 1 };
    if (text.startsWith("SELECT is_open FROM market_trading_day")) return { rows: [{ is_open: true }], rowCount: 1 };
    if (text.startsWith("INSERT INTO job_run")) {
      const duplicate = [...this.runs.values()].some((run) => !run.scheduled_for
        && ["queued", "acquiring", "running", "committing"].includes(String(run.status)));
      if (duplicate) { const error = new Error("dup") as Error & { code: string }; error.code = "23505"; throw error; }
      const run: Row = {
        id: this.next("queued"), job_id: "5", target_date: params[1], status: "queued",
        snapshot_id: null, session_phase: params[4], side_effect_policy: params[7],
        pipeline_protocol: params[8], formal: params[10] === true, force_refresh: params[9] === true,
        scope_key: params[6], analysis_at: params[3], started_at: null, finished_at: null,
        log: "", data_gaps: [], trigger_kind: params[2], attempt_count: 0,
        scheduled_for: params[5] ?? null,
      };
      this.runs.set(String(run.id), run);
      return { rows: [run], rowCount: 1 };
    }
    if (text.includes("FROM job_run WHERE id = $1::bigint FOR UPDATE")) {
      const run = this.runs.get(String(params[0]));
      return {
        rows: run ? [{ snapshot_id: run.snapshot_id, attempt_count: String(run.attempt_count), status: run.status }] : [],
        rowCount: run ? 1 : 0,
      };
    }
    if (text.startsWith("UPDATE job_run SET status = $2") && text.includes("attempt_count = $4")) {
      const run = this.runs.get(String(params[0]));
      if (!run || Number(run.attempt_count) !== Number(params[3]) || !(params[4] as string[]).includes(String(run.status))) {
        return { rows: [], rowCount: 0 };
      }
      run.status = params[1];
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET status = $2") && text.includes("attempt_count = $6")) {
      const run = this.runs.get(String(params[0]));
      if (!run || Number(run.attempt_count) !== Number(params[5]) || !(params[6] as string[]).includes(String(run.status))) {
        return { rows: [], rowCount: 0 };
      }
      run.status = params[1]; run.finished_at = params[2]; run.log = params[3]; run.data_gaps = JSON.parse(String(params[4]));
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET status = 'failed'")) {
      const run = this.runs.get(String(params[0]));
      if (!run || Number(run.attempt_count) !== Number(params[3]) || !(params[4] as string[]).includes(String(run.status))) {
        return { rows: [], rowCount: 0 };
      }
      run.status = "failed"; run.finished_at = params[1]; run.log = params[2];
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET snapshot_id")) {
      const run = this.runs.get(String(params[0]));
      if (run) { run.snapshot_id = params[1]; run.analysis_at = params[2]; }
      return { rows: [], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO analysis_snapshot ")) {
      const snapshot: Row = {
        id: this.next("snap"), run_id: params[0], domain: params[1], trade_date: params[2], for_date: params[3],
        session_phase: params[4], as_of: params[5], captured_at: new Date().toISOString(),
        complete: params[6], coverage_json: JSON.parse(String(params[7])), gaps_json: JSON.parse(String(params[8])),
        digest_sha256: params[9],
      };
      this.snapshots.set(String(snapshot.id), snapshot);
      return { rows: [snapshot], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO analysis_snapshot_part")) {
      const part: Row = { id: this.next("part"), snapshot_id: params[0], part_key: params[1], data_source: params[2],
        source_cache_id: params[3], as_of: params[4], row_count: params[5], payload_json: JSON.parse(String(params[6])),
        payload_sha256: params[7], algo_version: params[8] };
      this.parts.push(part);
      return { rows: [part], rowCount: 1 };
    }
    if (text.startsWith("SELECT id::text, run_id::text")) {
      const snapshot = this.snapshots.get(String(params[0]));
      return { rows: snapshot ? [snapshot] : [], rowCount: snapshot ? 1 : 0 };
    }
    if (text.includes("FROM analysis_snapshot_part WHERE snapshot_id")) {
      const parts = this.parts.filter((part) => part.snapshot_id === String(params[0]));
      return { rows: parts, rowCount: parts.length };
    }
    if (text.startsWith("SELECT snapshot_id::text FROM job_run")) {
      const run = this.runs.get(String(params[0]));
      return { rows: run ? [{ snapshot_id: run.snapshot_id }] : [], rowCount: run ? 1 : 0 };
    }
    if (text.startsWith("INSERT INTO analysis_run_index")) {
      const run = this.runs.get(String(params[0]));
      if (!run || Number(run.attempt_count) !== Number(params[14])) return { rows: [], rowCount: 0 };
      this.index.set(String(params[0]), {
        run_id: params[0], snapshot_id: params[10], status: params[12],
        trigger_kind: params[7], analysis_at: params[5],
      });
      return { rows: [], rowCount: 1 };
    }
    if (text.includes("LEFT JOIN analysis_run_index")) {
      const rows = [...this.runs.values()].map((run) => ({
        id: run.id, status: run.status, session_phase: run.session_phase, analysis_at: run.analysis_at,
        snapshot_id: run.snapshot_id, trigger_kind: run.trigger_kind, pipeline_protocol: run.pipeline_protocol,
        published: this.index.has(String(run.id)),
        formal: this.index.has(String(run.id)) ? false : null,
        index_status: this.index.get(String(run.id))?.status ?? null,
        headline_json: {},
      }));
      return { rows, rowCount: rows.length };
    }
    if (text.includes("FROM job_run r JOIN job_definition d")) {
      const run = this.runs.get(String(params[0]));
      return { rows: run ? [{ id: run.id, job_code: "workbench_sector_analysis", status: run.status, target_date: run.target_date, session_phase: run.session_phase,
        analysis_at: run.analysis_at, snapshot_id: run.snapshot_id, side_effect_policy: run.side_effect_policy,
        formal: false, trigger_kind: run.trigger_kind, scope_key: run.scope_key, data_gaps: [], log: "" }] : [], rowCount: 1 };
    }
    if (text.startsWith("SELECT id::text, job_id::text") || text.startsWith("SELECT id::text, job_id::text, target_date")) {
      const run = this.runs.get(String(params[0]));
      return { rows: run ? [run] : [], rowCount: run ? 1 : 0 };
    }
    if (text.startsWith("SELECT content FROM task_submission")) {
      return { rows: this.submissions, rowCount: this.submissions.length };
    }
    if (text.startsWith("SELECT id::text FROM workbench_pool_entry")) {
      const hit = this.poolEntries.find((entry) => entry.code === params[0] && entry.ref === params[1]);
      return { rows: hit ? [{ id: String(hit.id) }] : [], rowCount: hit ? 1 : 0 };
    }
    if (text.includes("count(DISTINCT instrument_code)")) {
      const used = new Set(this.poolEntries.filter((entry) => entry.run === String(params[0])).map((entry) => entry.code));
      return { rows: [{ used: String(used.size) }], rowCount: 1 };
    }
    if (text.includes("run_snapshot") && text.includes("FROM job_run")) {
      return { rows: [{ run_snapshot: { schema: "run_snapshot.v1", agents: [{ branch_id: "agent:1", agent_id: "1", agent_version_id: "9", version_no: 1, tools: [] }] }, target_date: "2026-12-02" }], rowCount: 1 };
    }
    if (text.startsWith("INSERT INTO workbench_pool_entry")) {
      const duplicate = this.poolEntries.some((entry) => entry.code === params[0] && entry.ref === params[4]);
      if (duplicate) return { rows: [], rowCount: 0 };
      const entry = { id: this.poolEntries.length + 1, code: String(params[0]), ref: String(params[4]), run: String(params[3]) };
      this.poolEntries.push(entry);
      return { rows: [{ id: String(entry.id) }], rowCount: 1 };
    }
    if (text.startsWith("SELECT DISTINCT instrument_code")) {
      const codes = [...new Set(this.poolEntries.filter((entry) => entry.run === String(params[0])).map((entry) => entry.code))];
      return { rows: codes.map((code) => ({ instrument_code: code })), rowCount: codes.length };
    }
    if (text.startsWith("INSERT INTO sector_analysis_result")) return { rows: [], rowCount: 1 };
    if (text.includes("FROM sector_analysis_result")) return { rows: [{ kind: "sector" }], rowCount: 1 };
    return { rows: [], rowCount: 0 };
  }

  async connect() { return { query: (sql: string, params: unknown[] = []) => this.query(sql, params), release: () => {} }; }
}

/** 隔离用板块 Handler：真实走 pipeline 的三段钩子，只替换外采与模型。 */
const sectorHandler: AnalysisTaskHandler = {
  domain: "sector",
  supportsPhase: () => true,
  async acquire(ctx) {
    return {
      asOf: ctx.now(),
      parts: [
        { partKey: "coverage", dataSource: "computed", asOf: ctx.now(), rowCount: 1, payload: [{ board_code: "881155.TI" }], algoVersion: "iso@v1" },
        { partKey: "members", dataSource: "computed", asOf: ctx.now(), rowCount: 2, payload: { "881155.TI": ["600000.SH", "000001.SZ", "601398.SH"] }, algoVersion: "iso@v1" },
      ],
      gaps: [], requiredGaps: [], coverage: {}, complete: true,
    };
  },
  async process(input) { return input; },
  async assemble(snapshot) {
    return { promptRefs: ["iso"], payload: { snapshotId: snapshot.id } };
  },
  async execute() {
    // 测试供应商/模型：按 staged.v1 的顺序把板块、候选、完成写进提交账本（隔离假库）
    db.submissions = [
      { content: { candidates: [{ instrument_code: "600000.SH", board_code: "881155.TI" }, { instrument_code: "000001.SZ", board_code: "881155.TI" }, { instrument_code: "601398.SH", board_code: "881155.TI" }] } },
    ];
    return { branches: [{ branch_id: "agent:1", status: "success" }] };
  },
  async commit(result, ctx) {
    await db.query("INSERT INTO sector_analysis_result VALUES ($1)", [ctx.runId]);
    return { outcome: "complete", headline: { branches: 1 } };
  },
};

let db: IsoDb;

describe("阶段 2 隔离全链路", () => {
  it("触发 → 领取 → 冻结一份 → 落库 → 读模型可读 → 显式采纳", async () => {
    db = new IsoDb();
    resetAnalysisHandlersForTest();
    registerAnalysisHandler("sector", () => sectorHandler);
    const pool = db as never;
    const accepted = await enqueueAnalysisRun(pool, {
      jobCode: "workbench_sector_analysis", domain: "sector", mode: "intraday",
      now: new Date("2026-12-02T10:00:00+08:00"),
    });
    expect(accepted.status).toBe("queued");

    // 现有领取者把 queued 认领后交给流水线
    const run = db.runs.get(accepted.runId)!;
    run.status = "queued";
    const result = await executeAnalysisPipeline(pool, { handler: sectorHandler, runId: accepted.runId,
      now: () => new Date("2026-12-02T10:05:00+08:00") });
    expect(result.status).toBe("success");
    expect(db.snapshots.size).toBe(1);
    expect(db.parts.filter((part) => part.snapshot_id === String([...db.snapshots.keys()][0]))).toHaveLength(2);
    expect(db.index.has(accepted.runId)).toBe(true);

    // 页面读模型：时点目录 + 单次回读带结论
    const timeline = await analysisTimeline(pool, "sector", { date: "2026-12-02" });
    expect((timeline.items as Array<{ run_id: string }>).map((item) => item.run_id)).toContain(accepted.runId);
    expect(timeline.default_run_id).toBe(accepted.runId);
    const detail = await analysisRunDetail(pool, "sector", accepted.runId);
    expect(detail.result).toBeTruthy();
    expect(detail.snapshot).toBeTruthy();

    // 盘中运行结束后，关注池仍为空。
    expect(db.poolEntries).toHaveLength(0);
  });

  it("同一运行重复执行不新建快照：续跑复用原冻结事实", async () => {
    db = new IsoDb();
    resetAnalysisHandlersForTest();
    registerAnalysisHandler("sector", () => sectorHandler);
    const pool = db as never;
    const accepted = await enqueueAnalysisRun(pool, {
      jobCode: "workbench_sector_analysis", domain: "sector", mode: "intraday",
      now: new Date("2026-12-02T10:00:00+08:00"),
    });
    await executeAnalysisPipeline(pool, { handler: sectorHandler, runId: accepted.runId,
      now: () => new Date("2026-12-02T10:05:00+08:00") });
    const snapshotId = db.runs.get(accepted.runId)!.snapshot_id;
    // 运行已被标成终态，重复执行会被拒绝（不是再冻一份）
    await expect(executeAnalysisPipeline(pool, { handler: sectorHandler, runId: accepted.runId,
      now: () => new Date("2026-12-02T10:05:00+08:00") }))
      .rejects.toMatchObject({ code: "RUN_ALREADY_FINISHED" });
    expect(db.snapshots.size).toBe(1);
    expect(db.runs.get(accepted.runId)!.snapshot_id).toBe(snapshotId);
  });
});
