// B 端到端离线场景：已注册 Handler + 统一 loop + 真实提交服务 + 真实证据链，
// 只替换模型 transport、行情读取和持久层连接。验证先落证据、真实回执、原子发布、
// 重试只回放证据且零行情读取，以及目录 DTO 的最小投影。
import crypto from "node:crypto";
import { afterEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";
import { executeAnalysisPipeline, enqueueAnalysisRun } from "./pipeline.js";
import { createMarketEvidenceHandler } from "./market-evidence-handler.js";
import {
  registerAnalysisHandler, resetAnalysisHandlersForTest, resolveAnalysisHandler,
} from "./registry.js";
import { analysisRunDetail, retryFailedBranches } from "./api-service.js";
import { submitMarketCommentary, submitMarketConclusion } from "../workbench/submission-service.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "./types.js";

const CODES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];
const TRADE_DATE = "2026-12-03";
const CUTOFF = "2026-12-03T09:00:00.000Z";
const REFS = CODES.map((code) => `market_bar:${code}:2026-12-03`);
const SCENARIOS = [
  { key: "bull", label: "偏强", probability: 30, path_hint: "放量上行", invalidation: "跌回昨收", b_point: { state: "暂无" } },
  { key: "base", label: "基准", probability: 50, path_hint: "震荡", invalidation: "跌破前低", b_point: { state: "暂无" } },
  { key: "bear", label: "偏弱", probability: 20, path_hint: "缩量回落", invalidation: "收复前高", b_point: { state: "暂无" } },
];

function sha(value: string): string {
  return crypto.createHash("sha256").update(value).digest("hex");
}

interface State {
  run: Record<string, unknown>;
  job: { id: string; code: string; job_type: string };
  submissions: Array<{ id: string; branch_id: string; stage: string; content: unknown; version_no: number; digest: string; agent_version_id?: string; agent_branch_id?: string | null }>;
  evidence: Array<{ payload: unknown; gaps: unknown[]; branch_id: string; tool_name?: string }>;
  result: Record<string, unknown> | null;
  index: Record<string, unknown> | null;
  events: string[];
  timeline: Array<{ kind: string; name: string | null; status: string | null; payload: Record<string, unknown> }>;
  queries?: string[];
}

function makeState(): State {
  const prompt = "系统提示";
  return {
    job: { id: "1", code: "market_postclose_expectation", job_type: "analysis" },
    run: {
      id: "1605", job_id: "1", target_date: TRADE_DATE, status: "queued", snapshot_id: null,
      session_phase: "postclose", side_effect_policy: "none",
      pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, formal: false, force_refresh: false,
      scope_key: "global", analysis_at: "2026-12-03T09:00:00.000Z", started_at: null,
      finished_at: null, log: "", data_gaps: [], trigger_kind: "manual", attempt_count: 1,
      evidence_replay_only: false,
      run_snapshot: {
        schema: "run_snapshot.v1", target_date: TRADE_DATE, cutoff_at: CUTOFF,
        // 新协议不预冻结事实引用：这里刻意留空，证明回执准入不依赖旧 facts.refs。
        facts: {
          target_date: TRADE_DATE, cutoff_at: CUTOFF, refs: [], ref_times: {},
          for_date: "2026-12-04",
        },
        agents: [{
          branch_id: "agent:1", agent_id: "1", agent_version_id: "11", version_no: 1,
          model_id: "m1", prompt_sha256: sha(prompt),
          tools: ["market", "submit_market_commentary", "submit_market_conclusion"],
        }],
      },
    },
    submissions: [], evidence: [], result: null, index: null, events: [], timeline: [], queries: [],
  };
}

function makePool(state: State) {
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    state.queries?.push(sql);
    if (["BEGIN", "COMMIT", "ROLLBACK"].includes(sql)) return { rows: [], rowCount: 0 };
    if (sql.startsWith("SELECT id::text, job_type FROM job_definition")) return { rows: [state.job], rowCount: 1 };
    // 受理链路的真实查询：任务定义、绑定主 Agent 与版本、提示词与工具授权。
    if (sql.startsWith("SELECT d.id::text, d.code, d.name")) {
      return {
        rows: [{
          id: state.job.id, code: state.job.code, name: "大盘盘后预期", cron: null,
          job_type: state.job.job_type, config: { agents: ["1"] }, prompt_id: null,
          model_id: null, purpose: "normal", phase: null, priority: 0, strategy_code: null,
          agent_role: null, trading_day_only: true, execution_scope: null, enabled: true,
          created_at: "2026-12-01T00:00:00.000000Z", updated_at: "2026-12-01T00:00:00.000000Z",
        }], rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT config FROM job_definition")) {
      return { rows: [{ config: { agents: ["1"] } }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text FROM agent WHERE is_main")) return { rows: [{ id: "1" }], rowCount: 1 };
    if (sql.startsWith("SELECT a.id::text, a.name, a.status, a.is_main")) {
      return {
        rows: [{
          id: "1", name: "主 Agent", status: "enabled", is_main: true, preset_key: null,
          created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z",
        }], rowCount: 1,
      };
    }
    if (sql.includes("FROM agent_version v") && sql.includes("v.agent_id = $1::bigint")) {
      const tools = ["market", "submit_market_commentary", "submit_market_conclusion"];
      const row = {
        id: "11", version_no: 1, prompt_revision_id: "7", prompt_code: "market_postclose",
        prompt_revision_no: 1, prompt_content: "系统提示", model_snapshot: {}, model_id: "1",
        model_key: "m1", tools, change_summary: null, created_at: "2026-12-01T00:00:00Z",
      };
      return { rows: [row], rowCount: 1 };
    }
    if (sql.startsWith("SELECT r.content, v.tools FROM agent_version v")) {
      return {
        rows: [{ content: "系统提示", tools: ["market", "submit_market_commentary", "submit_market_conclusion"] }],
        rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT id::text, status FROM agent WHERE id = $1::bigint")) {
      return { rows: [{ id: "1", status: "enabled" }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, name, status FROM agent WHERE id = ANY")) {
      return { rows: [{ id: "1", name: "主 Agent", status: "enabled" }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, name FROM agent WHERE id = ANY")) {
      return { rows: [{ id: "1", name: "主 Agent" }], rowCount: 1 };
    }
    if (sql.includes("count(*)::text AS n FROM job_definition")) return { rows: [{ n: "0" }], rowCount: 1 };
    if (sql.startsWith("INSERT INTO run_timeline_event")) {
      state.timeline.push({
        kind: String(params[5]), name: params[6] === null ? null : String(params[6]),
        status: params[7] === null ? null : String(params[7]),
        payload: JSON.parse(String(params[9] ?? "{}")),
      });
      return { rows: [], rowCount: 1 };
    }
    if (sql.startsWith("INSERT INTO job_run")) {
      const run = {
        id: "1701", job_id: String(params[0]), target_date: String(params[1]), status: "queued",
        snapshot_id: null, session_phase: params[4], side_effect_policy: params[7],
        pipeline_protocol: params[8], formal: params[10] === true, force_refresh: params[9] === true,
        scope_key: params[6], analysis_at: params[3], started_at: null, finished_at: null,
        log: "", data_gaps: [], artifacts: [], trigger_kind: params[2], attempt_count: 1,
        evidence_replay_only: false, pipeline_resume_stage: null,
        run_snapshot: JSON.parse(String(params[11])),
      };
      state.run = run;
      return { rows: [run], rowCount: 1 };
    }
    if (sql.includes("current_database() AS database")) {
      return {
        rows: [{
          database: "fitstock", database_oid: "16385", server_addr: "127.0.0.1",
          server_port: 5432, server_version: "16.0",
        }], rowCount: 1,
      };
    }
    if (sql.includes("FROM job_run r JOIN job_definition d ON d.id = r.job_id")) {
      return { rows: [{ ...state.run, task_code: state.job.code }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, job_id::text") && sql.includes("FROM job_run")) {
      return { rows: [state.run], rowCount: 1 };
    }
    if (sql.startsWith("SELECT NULLIF(run_snapshot")) {
      const facts = (state.run.run_snapshot as { facts?: { for_date?: string } }).facts;
      return { rows: [{ for_date: facts?.for_date ?? null }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT run_snapshot")) return { rows: [{ run_snapshot: state.run.run_snapshot, target_date: TRADE_DATE }], rowCount: 1 };
    if (sql.includes("evidence_anchor_at::text AS anchor_at")) {
      return { rows: [{ anchor_at: state.run.evidence_anchor_at ?? null }], rowCount: 1 };
    }
    if (sql.includes("SELECT data_gaps FROM job_run")) {
      return { rows: [{ data_gaps: state.run.data_gaps ?? [] }], rowCount: 1 };
    }
    if (sql.includes("FROM agent_version v LEFT JOIN job_prompt_revision")) {
      return {
        rows: [{
          prompt_revision_id: null, content: "系统提示", model_id: "m1", model_snapshot: {},
          tools: ["market", "submit_market_commentary", "submit_market_conclusion"],
        }], rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT attempt_count::text, status FROM job_run")) {
      return { rows: [{ attempt_count: String(state.run.attempt_count), status: state.run.status }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT attempt_count, status, pipeline_protocol FROM job_run")) {
      return {
        rows: [{ attempt_count: String(state.run.attempt_count), status: state.run.status, pipeline_protocol: state.run.pipeline_protocol }],
        rowCount: 1,
      };
    }
    if (sql.startsWith("UPDATE job_run SET status = $2")) {
      state.run.status = String(params[1]);
      return { rows: [], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run SET status = 'failed'")) {
      state.run.status = "failed";
      state.run.finished_at = String(params[1]);
      state.run.log = String(params[2]);
      state.run.data_gaps = JSON.parse(String(params[5] ?? "[]"));
      return { rows: [], rowCount: 1 };
    }
    // 显式重试：与 retryFailedBranches 的 SQL 同语义——旧缺项归档进 artifacts，data_gaps 归零。
    if (sql.startsWith("UPDATE job_run") && sql.includes("retry_requested_attempt")) {
      const gaps = Array.isArray(state.run.data_gaps) ? state.run.data_gaps : [];
      if (gaps.length > 0) {
        state.run.artifacts = [...(state.run.artifacts as unknown[] ?? []), {
          kind: "attempt_gaps", attempt: Number(state.run.attempt_count), gaps,
        }];
      }
      state.run.attempt_count = Number(state.run.attempt_count) + 1;
      state.run.status = "queued";
      state.run.data_gaps = [];
      state.run.evidence_replay_only = true;
      state.run.pipeline_resume_stage = null;
      state.run.retry_requested_attempt = state.run.attempt_count;
      return { rows: [{ attempt_count: state.run.attempt_count }], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run SET status = 'queued'")) return { rows: [], rowCount: 1 };
    if (sql.startsWith("UPDATE job_run")) return { rows: [], rowCount: 1 };
    if (sql.startsWith("SELECT id::text, version_no, digest FROM task_submission")) {
      const stage = String(params[2]);
      const branch = String(params[1]);
      const found = [...state.submissions].reverse().find((row) => row.branch_id === branch && row.stage === stage);
      return { rows: found ? [{ id: found.id, version_no: found.version_no, digest: found.digest }] : [], rowCount: found ? 1 : 0 };
    }
    if (sql.startsWith("INSERT INTO task_submission")) {
      const id = String(state.submissions.length + 1);
      const content = JSON.parse(String(params[9]));
      const row = {
        id, branch_id: String(params[2]), stage: String(params[3]), content,
        version_no: Number(params[5]), digest: String(params[10]),
        agent_version_id: String(params[7]), agent_branch_id: params[11] === null ? null : String(params[11]),
      };
      state.submissions.push(row);
      return { rows: [{ id, version_no: row.version_no }], rowCount: 1 };
    }
    if (sql.startsWith("INSERT INTO agent_tool_audit")) return { rows: [], rowCount: 1 };
    if (sql.includes("stage = 'market_commentary'")) {
      const branch = params[1] === null || params[1] === undefined ? null : String(params[1]);
      const version = params[2] === null || params[2] === undefined ? null : String(params[2]);
      const agentBranch = params[3] === null || params[3] === undefined ? null : String(params[3]);
      const row = [...state.submissions].reverse().find((item) => item.stage === "market_commentary"
        && (!branch || item.branch_id === branch)
        && (!version || item.agent_version_id === version)
        && (!agentBranch || item.agent_branch_id === agentBranch));
      return { rows: row ? [{ content: row.content }] : [], rowCount: row ? 1 : 0 };
    }
    if (sql.includes("FROM agent_tool_evidence") && sql.includes("payload_json AS payload")) {
      const branch = String(params[1]);
      return {
        rows: state.evidence.filter((row) => !branch || row.branch_id === branch)
          .map((row) => ({ payload: row.payload })),
        rowCount: state.evidence.length,
      };
    }
    if (sql.includes("SELECT DISTINCT content->>'index_code'")) {
      const version = params[1] === null || params[1] === undefined ? null : String(params[1]);
      const agentBranch = params[2] === null || params[2] === undefined ? null : String(params[2]);
      const codes = [...new Set(state.submissions.filter((row) => row.stage === "market_conclusion"
        && (!version || row.agent_version_id === version)
        && (!agentBranch || row.agent_branch_id === agentBranch))
        .map((row) => String((row.content as { index_code?: string }).index_code)))];
      return { rows: codes.sort().map((index_code) => ({ index_code })), rowCount: codes.length };
    }
    if (sql.includes("FROM task_submission") && sql.includes("stage = 'market_conclusion'") && sql.includes("ORDER BY id")) {
      const version = params[1] === null || params[1] === undefined ? null : String(params[1]);
      const agentBranch = params[2] === null || params[2] === undefined ? null : String(params[2]);
      return {
        rows: state.submissions.filter((row) => row.stage === "market_conclusion"
          && (!version || row.agent_version_id === version)
          && (!agentBranch || row.agent_branch_id === agentBranch))
          .map((row) => ({ id: row.id, content: row.content })),
        rowCount: 1,
      };
    }
    if (sql.includes("stage IN ('market_commentary', 'market_conclusion')")) {
      const branch = params[1] === null || params[1] === undefined ? null : String(params[1]);
      const version = params[2] === null || params[2] === undefined ? null : String(params[2]);
      const agentBranch = params[3] === null || params[3] === undefined ? null : String(params[3]);
      return {
        rows: state.submissions.filter((row) => (row.stage === "market_commentary"
          ? (!branch || row.branch_id === branch)
          : (!version || row.agent_version_id === version) && (!agentBranch || row.agent_branch_id === agentBranch)))
          .map((row) => ({
          submission_id: row.id, run_id: String(state.run.id), branch_id: row.branch_id,
          stage: row.stage, schema_version: "staged.v1", version_no: row.version_no,
          digest: row.digest, index_code: (row.content as { index_code?: string }).index_code ?? null,
          reused: false,
        })), rowCount: state.submissions.length,
      };
    }
    if (sql.includes("FROM market_trading_day")) {
      if (sql.includes("SELECT is_open FROM")) return { rows: [{ is_open: true }], rowCount: 1 };
      if (sql.includes("min(trade_date)")) return { rows: [{ d: "2026-12-04" }], rowCount: 1 };
      return { rows: [{ d: "2026-12-02" }], rowCount: 1 };
    }
    if (sql.includes("FROM agent_tool_evidence")) {
      return {
        rows: state.evidence.map((row) => ({ payload: row.payload, gaps: row.gaps })), rowCount: state.evidence.length,
      };
    }
    if (sql.includes("FROM market_analysis_result")) {
      return { rows: state.result ? [state.result] : [], rowCount: state.result ? 1 : 0 };
    }
    if (sql.includes("INSERT INTO market_analysis_result")) {
      if (!state.result) {
        state.result = {
          run_id: String(params[0]), commentary_json: JSON.parse(String(params[1])),
          indices_json: JSON.parse(String(params[2])), recap_json: JSON.parse(String(params[3])),
          gaps_json: JSON.parse(String(params[4])),
        };
      }
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO analysis_run_index")) {
      state.index = {
        run_id: String(params[0]), snapshot_id: params[10], status: String(params[12]),
        headline_json: JSON.parse(String(params[13])), data_mode: String(params[15]),
      };
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO") || sql.includes("UPDATE") || sql.includes("pg_advisory")) {
      return { rows: [], rowCount: 1 };
    }
    return { rows: [], rowCount: 0 };
  };
  return {
    query,
    connect: async () => ({ query, release: () => {} }),
  } as unknown as pg.Pool;
}

afterEach(() => resetAnalysisHandlersForTest());

function scriptedRuntime(onRead: () => void, mode: "happy" | "retry" = "happy") {
  let round = 0;
  const offered: string[][] = [];
  const completeSimple = vi.fn(async (_model: unknown, context: { tools?: Array<{ name: string }> }) => {
    offered.push((context.tools ?? []).map((tool) => tool.name));
    round += 1;
    if (mode === "retry") {
      if (round === 1) return { content: [{ type: "toolCall", id: "bad1", name: "read_index_history", arguments: { codes: CODES } }], stopReason: "toolUse", usage: { input: 1, output: 1 } };
      if (round === 2) return { content: [{ type: "toolCall", id: "bad2", name: "web_search", arguments: { query: "行情" } }], stopReason: "toolUse", usage: { input: 1, output: 1 } };
      onRead();
      return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } };
    }
    if (round === 1) return { content: [{ type: "toolCall", id: "r1", name: "read_index_daily_bars", arguments: { codes: CODES } }], stopReason: "toolUse", usage: { input: 5, output: 2 } };
    if (round === 2) return {
      content: [{ type: "toolCall", id: "c1", name: "submit_market_commentary", arguments: {
        summary: "缩量整理", findings: [{ title: "量能", detail: "缩量", evidence_refs: [REFS[0]] }],
        invalidation: "放量收复", gaps: [],
      } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
    };
    if (round >= 3 && round <= 6) {
      const index = CODES[round - 3]!;
      return {
        content: [{ type: "toolCall", id: `i${round}`, name: "submit_market_conclusion", arguments: {
          index_code: index, trend_summary: "整理", scenarios: SCENARIOS,
          facts_refs: [`market_bar:${index}:2026-12-03`], evidence_refs: [],
        } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
      };
    }
    onRead();
    return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 3, output: 1 } };
  });
  return {
    model: { id: "stub", api: "openai-completions" },
    models: { completeSimple, complete: completeSimple },
    offered,
  };
}

function dailyRows() {
  return CODES.map((code, index) => ({
    code, name: code, date: TRADE_DATE,
    open: 100 + index, high: 102 + index, low: 99 + index,
    close: 101 + index, prev_close: 100 + index, return_pct: 1,
    ma5: 100, ma10: 99, ma20: 98, ma60: 97,
    ref: `market_bar:${code}:${TRADE_DATE}`,
  }));
}

describe("大盘工具证据端到端", () => {
  it("已注册 Handler + 统一 loop：证据先落账、真实回执、原子发布；重试零行情读取", async () => {
    const state = makeState();
    const pool = makePool(state);
    let readBars = 0;
    let retryMode = false;
    const order: string[] = [];
    const runtimes: Array<{ offered?: string[][] }> = [];

    registerAnalysisHandler("market", () => createMarketEvidenceHandler(pool, {
      resolveRuntime: async () => {
        const runtime = scriptedRuntime(() => order.push("model_end"), retryMode ? "retry" : "happy");
        runtimes.push(runtime as never);
        return runtime;
      },
      toolDeps: {
        readIndexBars: async () => {
          readBars += 1;
          return {
            rows: dailyRows(), gaps: [], source: "market_bar", dataVersion: "v1",
            asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
          };
        },
        recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[]; branchId: string }) => {
          order.push("evidence");
          state.evidence.push({ payload: input.payload, gaps: input.gaps, branch_id: input.branchId });
          return {
            metric_id: String(state.evidence.length), run_id: "1605", branch_id: input.branchId,
            tool_name: "read_index_daily_bars", tool_version: "index-daily-bars@v1",
            algo_version: "index-structure-bars@v1", request_hash: "h", scope_key: `market:${TRADE_DATE}`,
            as_of: `${TRADE_DATE}T15:00:00+08:00`, available_at: CUTOFF, data_kind: "historical_bar",
            source: "market_bar", data_version: "v1", attempt: 1, replayed: false,
            payload: input.payload, gaps: input.gaps,
          };
        },
        readEvidence: async () => {
          const saved = state.evidence[0];
          if (!saved) return null;
          return {
            metric_id: "1", run_id: "1605", branch_id: "agent:1", tool_name: "read_index_daily_bars",
            tool_version: "index-daily-bars@v1", algo_version: "index-structure-bars@v1", request_hash: "h",
            scope_key: `market:${TRADE_DATE}`, as_of: `${TRADE_DATE}T15:00:00+08:00`,
            available_at: CUTOFF, data_kind: "historical_bar", source: "market_bar", data_version: "v1",
            attempt: 1, replayed: true, payload: saved.payload, gaps: saved.gaps,
          };
        },
      },
    }), ANALYSIS_EVIDENCE_SCHEMA);

    const handler = resolveAnalysisHandler(pool, "market", ANALYSIS_EVIDENCE_SCHEMA)!;
    expect(handler).not.toBeNull();
    const result = await executeAnalysisPipeline(pool, { handler, runId: "1605" });
    if (result.status !== "success") console.log("E2E_DEBUG", result, state.submissions.map((r) => [r.stage, r.branch_id]));
    expect(result.status).toBe("success");
    expect(result.status).toBe("success");
    expect(state.evidence).toHaveLength(1);
    expect(order[0]).toBe("evidence");
    expect(state.submissions.filter((row) => row.stage === "market_commentary")).toHaveLength(1);
    expect(state.submissions.filter((row) => row.stage === "market_conclusion")).toHaveLength(4);
    expect(state.result).not.toBeNull();
    expect(state.index).toMatchObject({ data_mode: "tool_evidence", snapshot_id: null });
    expect(readBars).toBe(1);

    // 读面：不返回快照/原始载荷，只给结论、时点和缺项。
    const detail = await analysisRunDetail(pool, "market", "1605");
    expect(detail).not.toHaveProperty("snapshot");
    expect(detail).not.toHaveProperty("facts");
    expect((detail.conclusion as { as_of: string }).as_of).toBe(`${TRADE_DATE}T15:00:00+08:00`);
    expect((detail.conclusion as { index_values: unknown[] }).index_values).toHaveLength(4);

    // 重试：同一运行、attempt+1、只回放原证据；行情读取次数不增加、回执不新增。
    state.run.status = "queued";
    state.run.attempt_count = 2;
    state.run.evidence_replay_only = true;
    retryMode = true;
    const retry = await executeAnalysisPipeline(pool, { handler, runId: "1605" });
    expect(retry.status).toBe("success");
    // 重试时模型请求旧历史/网页工具：只能拿到 TOOL_NOT_AVAILABLE，不能重新取数或外采。
    const retryOffered = runtimes.at(-1)?.offered ?? [];
    expect(retryOffered.flat().every((name) => [
      "read_index_daily_bars", "read_index_intraday", "read_market_breadth",
      "read_sector_digest", "read_postclose_messages",
      "submit_market_commentary", "submit_market_conclusion",
    ].includes(name))).toBe(true);
    expect(retryOffered.flat()).not.toContain("read_index_history");
    expect(retryOffered.flat()).not.toContain("web_search");
    expect(readBars).toBe(1);
    expect(state.evidence).toHaveLength(1);
    expect(state.submissions).toHaveLength(5);

    // 同 run、同版本、不同主分支的第四份回执不能补本支缺口。
    state.submissions = state.submissions.filter((row) => !(row.stage === "market_conclusion"
      && (row.content as { index_code?: string }).index_code === "000688.SH"));
    state.submissions.push({
      id: "other", branch_id: "index:000688.SH", stage: "market_conclusion",
      content: { index_code: "000688.SH", trend_summary: "别支", scenarios: SCENARIOS },
      version_no: 2, digest: "other", agent_version_id: "11", agent_branch_id: "agent:other",
    });
    const ctx = {
      runId: "1605", domain: "market" as const, tradeDate: TRADE_DATE, forDate: "2026-12-04",
      sessionPhase: "postclose" as const, analysisAt: new Date("2026-12-03T09:00:00.000Z"),
      attempt: 2, scopeKey: "global", sideEffectPolicy: "none" as const,
      protocol: ANALYSIS_EVIDENCE_SCHEMA, formal: false, forceRefresh: false,
      evidenceReplayOnly: true, cacheExpiresAt: null, now: () => new Date("2026-12-03T09:20:00.000Z"),
    };
    await expect(handler.commit(pool, null, ctx as never)).rejects.toThrow(/缺 000688\.SH/u);
  });
});

/** 新协议真实受理链路的脚本化模型：只允许三个工具，按相位决定交几份指数回执。 */
function enqueueRuntime(phase: "fail" | "retry", onEnd: () => void) {
  let round = 0;
  const offered: string[][] = [];
  const completeSimple = vi.fn(async (_model: unknown, context: { tools?: Array<{ name: string }> }) => {
    offered.push((context.tools ?? []).map((tool) => tool.name));
    round += 1;
    if (round === 1) {
      return { content: [{ type: "toolCall", id: "r1", name: "read_index_daily_bars", arguments: { codes: CODES } }], stopReason: "toolUse", usage: { input: 5, output: 2 } };
    }
    if (round === 2) {
      return {
        content: [{ type: "toolCall", id: "c1", name: "submit_market_commentary", arguments: {
          summary: "缩量整理", findings: [{ title: "量能", detail: "缩量", evidence_refs: [REFS[0]] }],
          invalidation: "放量收复", gaps: [],
        } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
      };
    }
    const index = CODES[round - 3];
    const limit = phase === "fail" ? 3 : 4;
    if (index && round - 3 < limit) {
      return {
        content: [{ type: "toolCall", id: `i${round}`, name: "submit_market_conclusion", arguments: {
          index_code: index, trend_summary: "整理", scenarios: SCENARIOS,
          facts_refs: [`market_bar:${index}:${TRADE_DATE}`], evidence_refs: [],
        } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
      };
    }
    onEnd();
    return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 2, output: 1 } };
  });
  return {
    model: { id: "stub", api: "openai-completions" },
    models: { completeSimple, complete: completeSimple },
    offered,
  };
}

describe("大盘工具证据：从新协议真实受理开始", () => {
  it("入队不预取行情/消息；未取证与别支引用被拒；失败重试零采集且旧缺项不残留", async () => {
    const state = makeState();
    // 从空运行开始：应由真实受理入口建行，不能用预置旧引用掩盖问题。
    state.run = {};
    state.queries = [];
    const pool = makePool(state);

    const envKeys = [
      "WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "WORKBENCH_MODE", "WORKBENCH_WRITE_ENABLED",
      "WORKBENCH_TAKEOVER_DB", "WORKBENCH_TAKEOVER_DB_OID", "WORKBENCH_TAKEOVER_CONFIRM",
      "WORKBENCH_WRITE_CAPABILITIES",
    ] as const;
    const saved = Object.fromEntries(envKeys.map((key) => [key, process.env[key]]));
    Object.assign(process.env, {
      WORKBENCH_ANALYSIS_PIPELINE_DOMAINS: "market",
      WORKBENCH_MODE: "takeover",
      WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "fitstock",
      WORKBENCH_TAKEOVER_DB_OID: "16385",
      WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "plan",
    });
    try {
      // 1) 真实受理：新协议独立准入，入队只冻结身份/授权/交易日历。
      const accepted = await enqueueAnalysisRun(pool, {
        jobCode: "market_postclose_expectation", domain: "market", mode: "postclose_rerun",
        targetDate: TRADE_DATE, now: new Date("2026-12-04T17:00:00+08:00"),
        protocol: ANALYSIS_EVIDENCE_SCHEMA,
      });
      expect(accepted.status).toBe("queued");
      expect(state.run.pipeline_protocol).toBe(ANALYSIS_EVIDENCE_SCHEMA);
      const snapshot = state.run.run_snapshot as {
        agents: Array<{ branch_id: string; agent_version_id: string }>;
        facts: { refs: string[]; ref_times: Record<string, string>; for_date: string | null; cutoff_at: string };
      };
      expect(snapshot.agents).toHaveLength(1);
      expect(snapshot.facts.refs).toEqual([]);
      expect(snapshot.facts.ref_times).toEqual({});
      expect(snapshot.facts.for_date).toBe("2026-12-04");
      expect(snapshot.facts.cutoff_at).toBeTruthy();
      // 入队阶段不扫描行情、消息与板块成分：证据只能由工具按需取得。
      const scanned = state.queries!.filter((sql) => /market_bar|market_news_item|market_concept|board_member/iu.test(sql));
      expect(scanned).toEqual([]);

      let readBars = 0;
      let phase: "fail" | "retry" = "fail";
      const runtimes: Array<{ offered: string[][] }> = [];
      registerAnalysisHandler("market", () => createMarketEvidenceHandler(pool, {
        resolveRuntime: async () => {
          const runtime = enqueueRuntime(phase, () => {});
          runtimes.push(runtime as never);
          return runtime;
        },
        toolDeps: {
          readIndexBars: async () => {
            readBars += 1;
            return {
              rows: dailyRows(), gaps: [], source: "market_bar", dataVersion: "v1",
              asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
            };
          },
          recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[]; branchId: string }) => {
            state.evidence.push({ payload: input.payload, gaps: input.gaps, branch_id: input.branchId });
            return {
              metric_id: String(state.evidence.length), run_id: String(state.run.id), branch_id: input.branchId,
              tool_name: "read_index_daily_bars", tool_version: "index-daily-bars@v1",
              algo_version: "index-structure-bars@v1", request_hash: "h", scope_key: `market:${TRADE_DATE}`,
              as_of: `${TRADE_DATE}T15:00:00+08:00`, available_at: CUTOFF, data_kind: "historical_bar",
              source: "market_bar", data_version: "v1", attempt: 1, replayed: false,
              payload: input.payload, gaps: input.gaps,
            };
          },
          readEvidence: async () => {
            const savedRow = state.evidence[0];
            if (!savedRow) return null;
            return {
              metric_id: "1", run_id: String(state.run.id), branch_id: "agent:1",
              tool_name: "read_index_daily_bars", tool_version: "index-daily-bars@v1",
              algo_version: "index-structure-bars@v1", request_hash: "h", scope_key: `market:${TRADE_DATE}`,
              as_of: `${TRADE_DATE}T15:00:00+08:00`, available_at: CUTOFF, data_kind: "historical_bar",
              source: "market_bar", data_version: "v1", attempt: 1, replayed: true,
              payload: savedRow.payload, gaps: savedRow.gaps,
            };
          },
        },
      }), ANALYSIS_EVIDENCE_SCHEMA);

      // 2) 未取证就引用：回执准入直接拒绝，不落任何提交。
      state.run.status = "running";
      await expect(submitMarketCommentary(pool, {
        run_id: String(state.run.id), branch_id: "agent:1", attempt: 1,
        summary: "未取证", findings: [{ title: "量能", detail: "缩量", evidence_refs: [REFS[0]] }],
        invalidation: "放量收复", gaps: [],
      } as never)).rejects.toMatchObject({ code: "EVIDENCE_NOT_RECORDED" });
      expect(state.submissions).toHaveLength(0);
      state.run.status = "queued";

      // 3) 首次执行：只交三份指数回执 → 发布被拒，运行转 failed 并留下可读缺项。
      const handler = resolveAnalysisHandler(pool, "market", ANALYSIS_EVIDENCE_SCHEMA)!;
      const first = await executeAnalysisPipeline(pool, { handler, runId: String(state.run.id) });
      expect(first.status).toBe("failed");
      expect(readBars).toBe(1);
      expect(state.evidence).toHaveLength(1);
      expect(state.run.status).toBe("failed");
      const failedGaps = state.run.data_gaps as string[];
      expect(failedGaps.some((gap) => gap.startsWith("EVIDENCE_INCOMPLETE"))).toBe(true);

      // 4) 同号失败受理后显式重试：同一运行只回放原证据，零行情读取。
      const retried = await retryFailedBranches(pool, "market", String(state.run.id));
      expect(retried.attempt).toBe(2);
      expect(state.run.status).toBe("queued");
      expect(state.run.data_gaps).toEqual([]);
      // 旧缺项归档为内部历史，不冒充本次材料缺项。
      const archived = (state.run.artifacts as Array<{ kind?: string; gaps?: string[] }>)
        .filter((item) => item.kind === "attempt_gaps");
      expect(archived).toHaveLength(1);
      expect(archived[0]!.gaps!.some((gap) => gap.startsWith("EVIDENCE_INCOMPLETE"))).toBe(true);

      phase = "retry";
      const second = await executeAnalysisPipeline(pool, { handler, runId: String(state.run.id) });
      expect(second.status).toBe("success");
      expect(readBars).toBe(1);
      expect(state.evidence).toHaveLength(1);
      expect(state.run.status).toBe("success");
      expect(state.run.data_gaps).toEqual([]);
      expect(state.submissions.filter((row) => row.stage === "market_conclusion")).toHaveLength(4);
      // 成功报告不得带上一尝试的错误码。
      expect(JSON.stringify(state.result?.recap_json ?? {})).not.toContain("EVIDENCE_INCOMPLETE");
      // 重试也只开放三个工具。
      const retryOffered = runtimes.at(-1)?.offered ?? [];
      expect(retryOffered.flat().every((name) => [
      "read_index_daily_bars", "read_index_intraday", "read_market_breadth",
      "read_sector_digest", "read_postclose_messages",
      "submit_market_commentary", "submit_market_conclusion",
    ].includes(name))).toBe(true);

      // 5) 别支事实不能补本支：同表存在该引用，但属于另一冻结主分支。
      // 别支只多出一根本支没有的日线；引用本指数目标日 + 这条别支证据时，仍须被拒。
      state.evidence.push({
        payload: { rows: [{ code: "000001.SH", name: "上证指数", date: "2026-12-02", close: 100, ref: "market_bar:000001.SH:2026-12-02" }] },
        gaps: [], branch_id: "agent:other",
      });
      await expect(submitMarketConclusion(pool, {
        run_id: String(state.run.id), branch_id: "agent:1", attempt: 2, index_code: "000001.SH",
        trend_summary: "别支", scenarios: SCENARIOS,
        facts_refs: [`market_bar:000001.SH:${TRADE_DATE}`, "market_bar:000001.SH:2026-12-02"], evidence_refs: [],
      } as never)).rejects.toMatchObject({ code: "EVIDENCE_NOT_RECORDED" });

      // 逐指数结论必须引用本指数目标日的合格证据：只给更早的日线，服务层直接拒。
      await expect(submitMarketConclusion(pool, {
        run_id: String(state.run.id), branch_id: "agent:1", attempt: 2, index_code: "000001.SH",
        trend_summary: "旧日线", scenarios: SCENARIOS,
        facts_refs: ["market_bar:000001.SH:2026-12-02"], evidence_refs: [],
      } as never)).rejects.toMatchObject({ code: "EVIDENCE_INDEX_MISMATCH" });

      // 6) 同分支、错版本的盘面解读不能许可第二段。
      state.submissions = state.submissions.filter((row) => row.stage !== "market_commentary");
      state.submissions.push({
        id: "stale-commentary", branch_id: "agent:1", stage: "market_commentary",
        content: { summary: "旧版本", findings: [], invalidation: "改判条件", gaps: [] },
        version_no: 1, digest: "stale-commentary", agent_version_id: "99", agent_branch_id: "agent:1",
      });
      await expect(submitMarketConclusion(pool, {
        run_id: String(state.run.id), branch_id: "agent:1", attempt: 2, index_code: "000300.SH",
        trend_summary: "错版本", scenarios: SCENARIOS,
        facts_refs: [`market_bar:000300.SH:${TRADE_DATE}`], evidence_refs: [],
      } as never)).rejects.toMatchObject({ code: "COMMENTARY_REQUIRED" });
    } finally {
      for (const key of envKeys) {
        if (saved[key] === undefined) delete process.env[key];
        else process.env[key] = saved[key];
      }
    }
  });
});

describe("大盘工具证据：模型必须真的收到证据才可提交", () => {
  type ScriptStep = "text" | Array<{ name: string; args: Record<string, unknown> }>;

  /** 逐轮脚本化模型：每轮给定工具调用或纯正文，返回实际下发的工具名。 */
  function scripted(script: ScriptStep[]) {
    let round = 0;
    const offered: string[][] = [];
    const completeSimple = vi.fn(async (_model: unknown, context: { tools?: Array<{ name: string }> }) => {
      offered.push((context.tools ?? []).map((tool) => tool.name));
      const step = script[round] ?? "text";
      round += 1;
      if (step === "text") {
        return { content: [{ type: "text", text: "完成" }], stopReason: "stop", usage: { input: 1, output: 1 } };
      }
      return {
        content: step.map((call, index) => ({
          type: "toolCall", id: `t${round}-${index}`, name: call.name, arguments: call.args,
        })),
        stopReason: "toolUse", usage: { input: 5, output: 2 },
      };
    });
    return {
      // 与真实模型一致的上下文/输出上限，避免测试替身把正常证据包误判成溢出。
      model: { id: "stub", api: "openai-completions", contextWindow: 200_000, maxTokens: 8_000 },
      models: { completeSimple, complete: completeSimple },
      offered,
    };
  }

  function harness(script: ScriptStep[], options: {
    evidence?: boolean; replayOnly?: boolean; attempt?: number; failFirstRead?: boolean;
    intraday?: (input: unknown) => Promise<never>;
    breadth?: (input: unknown) => Promise<never>;
    sector?: (input: unknown) => Promise<never>;
    messages?: (input: unknown) => Promise<never>;
  } = {}) {
    const state = makeState();
    state.run.status = "running";
    state.run.attempt_count = options.attempt ?? 1;
    state.run.evidence_replay_only = options.replayOnly === true;
    const pool = makePool(state);
    if (options.evidence) {
      state.evidence.push({
        payload: { rows: dailyRows(), gaps: [] }, gaps: [], branch_id: "agent:1",
        tool_name: "read_index_daily_bars",
      });
    }
    let readBars = 0;
    let reads = 0;
    const runtime = scripted(script);
    registerAnalysisHandler("market", () => createMarketEvidenceHandler(pool, {
      resolveRuntime: async () => runtime as never,
      toolDeps: {
        readIndexBars: async () => {
          readBars += 1;
          reads += 1;
          if (options.failFirstRead === true && reads === 1) throw new Error("行情源不可用");
          return {
            rows: dailyRows(), gaps: [], source: "market_bar", dataVersion: "v1",
            asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
          };
        },
        recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[]; branchId: string; toolName?: string }) => {
          state.evidence.push({
            payload: input.payload, gaps: input.gaps, branch_id: input.branchId,
            tool_name: input.toolName ?? "read_index_daily_bars",
          });
          return {
            metric_id: String(state.evidence.length), run_id: String(state.run.id), branch_id: input.branchId,
            tool_name: input.toolName ?? "read_index_daily_bars", tool_version: "v1",
            algo_version: "v1", request_hash: "h", scope_key: `market:${TRADE_DATE}`,
            as_of: `${TRADE_DATE}T15:00:00+08:00`, available_at: CUTOFF, data_kind: "historical_bar",
            source: "market_bar", data_version: "v1", attempt: 1, replayed: false,
            payload: input.payload, gaps: input.gaps,
          };
        },
        readEvidence: async (_db: unknown, input: { toolName?: string }) => {
          const saved = input.toolName
            ? state.evidence.find((row) => row.tool_name === input.toolName)
            : state.evidence[0];
          if (!saved) return null;
          return {
            metric_id: "1", run_id: String(state.run.id), branch_id: "agent:1",
            tool_name: saved.tool_name ?? "read_index_daily_bars", tool_version: "v1",
            algo_version: "v1", request_hash: "h", scope_key: `market:${TRADE_DATE}`,
            as_of: `${TRADE_DATE}T15:00:00+08:00`, available_at: CUTOFF, data_kind: "historical_bar",
            source: "market_bar", data_version: "v1", attempt: 1, replayed: true,
            payload: saved.payload, gaps: saved.gaps,
          };
        },
        readIntraday: options.intraday,
        readBreadth: options.breadth,
        readSector: options.sector,
        readMessages: options.messages,
      },
    }), ANALYSIS_EVIDENCE_SCHEMA);
    const handler = resolveAnalysisHandler(pool, "market", ANALYSIS_EVIDENCE_SCHEMA)!;
    const ctx = {
      runId: String(state.run.id), domain: "market" as const, tradeDate: TRADE_DATE, forDate: "2026-12-04",
      sessionPhase: "postclose" as const, analysisAt: new Date("2026-12-03T09:00:00.000Z"),
      attempt: options.attempt ?? 1, scopeKey: "global", sideEffectPolicy: "none" as const,
      protocol: ANALYSIS_EVIDENCE_SCHEMA, formal: false, forceRefresh: false,
      evidenceReplayOnly: options.replayOnly === true, cacheExpiresAt: null,
      now: () => new Date("2026-12-03T09:20:00.000Z"),
    };
    return { state, pool, handler, runtime, ctx, reads: () => readBars };
  }

  const commentary = (refs: string[] = []) => ({
    name: "submit_market_commentary",
    args: {
      summary: "缩量整理",
      findings: [{ title: "量能", detail: "缩量", evidence_refs: refs }],
      invalidation: "放量收复", gaps: [],
    },
  });
  const conclusion = (indexCode: string, refs: string[]) => ({
    name: "submit_market_conclusion",
    args: { index_code: indexCode, trend_summary: "整理", scenarios: SCENARIOS, facts_refs: refs, evidence_refs: [] },
  });

  it("首轮只开放读取：空引用盘面提交拿不到回执", async () => {
    const { state, handler, runtime, ctx } = harness([[
      { name: "submit_market_commentary", args: { summary: "未读先交", findings: [{ title: "t", detail: "d", evidence_refs: [] }], invalidation: "x", gaps: [] } },
    ]]);
    await handler.executeEvidence!(ctx as never);
    expect(runtime.offered[0]).toEqual([
      "read_index_daily_bars", "read_index_intraday", "read_market_breadth",
      "read_sector_digest", "read_postclose_messages",
    ]);
    expect(state.submissions).toHaveLength(0);
    expect(state.evidence).toHaveLength(0);
  });

  it("同一响应里先读后交：证据尚未回喂，可预测引用也不放行", async () => {
    // 第一轮读取失败，第二轮在同一次响应里又读又交：这条读取结果还没进入上下文。
    const { state, handler, ctx, reads } = harness([
      [{ name: "read_index_daily_bars", args: { codes: CODES } }],
      [
        { name: "read_index_daily_bars", args: { codes: CODES } },
        commentary([REFS[0]!]),
      ],
    ], { failFirstRead: true });
    const result = await handler.executeEvidence!(ctx as never) as { rejections?: string[] };
    expect(reads()).toBe(2);
    expect(state.evidence).toHaveLength(1);
    expect(state.submissions).toHaveLength(0);
    expect(result.rejections).toContain("EVIDENCE_NOT_DELIVERED");
  });

  it("重启后证据在库但未回放：拿旧 ref 直接提交不给回执；回放后才放行", async () => {
    const stale = harness([[commentary([REFS[0]!])]], { evidence: true, replayOnly: true, attempt: 2 });
    await stale.handler.executeEvidence!(stale.ctx as never);
    expect(stale.state.submissions).toHaveLength(0);

    const replayed = harness([
      [{ name: "read_index_daily_bars", args: { codes: CODES } }],
      [commentary([REFS[0]!])],
    ], { evidence: true, replayOnly: true, attempt: 2 });
    await replayed.handler.executeEvidence!(replayed.ctx as never);
    expect(replayed.state.submissions).toHaveLength(1);
    expect(replayed.state.submissions[0]!.stage).toBe("market_commentary");
  });

  it("分时与广度可按需调用并引用；同轮猜引用被拒；回放不再取数", async () => {
    let intradayReads = 0;
    let breadthReads = 0;
    const intradayRef = `intraday_30m:000001.SH:${TRADE_DATE}`;
    const breadthRef = `market_breadth:all:${TRADE_DATE}`;
    const intraday = async () => {
      intradayReads += 1;
      return {
        tradeDate: TRADE_DATE,
        segments: [{
          code: "000001.SH", name: "上证指数", freq: "30m",
          ref: `intraday_30m:000001.SH:${TRADE_DATE}`,
          points: [{
            time: `${TRADE_DATE} 09:30`, open: 1, high: 2, low: 1, close: 2, volume: 10, turnover: 100,
            ref: `intraday_30m:000001.SH:${TRADE_DATE}:09:30`,
          }],
        }],
        indices: [{
          code: "000001.SH", name: "上证指数", freq: "30m", label_semantics: "end",
          expected_bars: 8, covered_bars: 1, missing_volume: 0, missing_turnover: 0,
          invalid_labels: 0, status: "partial",
        }],
        coverage: {
          covered_indices: 1, total_indices: 8,
          by_freq: { "30m": { indices: 1, covered_bars: 1, expected_bars: 8 }, "60m": { indices: 0, covered_bars: 0, expected_bars: 0 } },
        },
        session_rule: "仅接受交易时段内且不晚于锚点结束的段",
        gaps: [], source: "market_bar", dataVersion: "v1",
        asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
        availabilityNote: "测试注入", sourceTimes: { earliest: CUTOFF, latest: CUTOFF },
      } as never;
    };
    const breadth = async () => {
      breadthReads += 1;
      return {
        tradeDate: TRADE_DATE,
        breadth: {
          date: TRADE_DATE, advancers: 2000, decliners: 2500, flat: 100,
          comparable: 4600, missing: 0, median_return_pct: -0.2,
          up_over_3pct: 50, down_over_3pct: 80, note: "母集 4600",
        },
        gaps: [], source: "market_bar", dataVersion: "v1",
        asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
        availabilityNote: "测试注入", sourceTimes: { earliest: CUTOFF, latest: CUTOFF },
      } as never;
    };
    const { state, handler, ctx } = harness([
      [
        { name: "read_index_daily_bars", args: { codes: CODES } },
        { name: "read_index_intraday", args: {} },
        { name: "read_market_breadth", args: {} },
      ],
      [commentary([REFS[0]!, intradayRef, breadthRef])],
      [conclusion("000001.SH", [`market_bar:000001.SH:${TRADE_DATE}`])],
      [conclusion("000300.SH", [`market_bar:000300.SH:${TRADE_DATE}`])],
      [conclusion("399006.SZ", [`market_bar:399006.SZ:${TRADE_DATE}`])],
      [conclusion("000688.SH", [`market_bar:000688.SH:${TRADE_DATE}`])],
      // 同号回放：第二轮执行只读原证据，模型仍请求两个补充工具。
      [{ name: "read_index_intraday", args: {} }, { name: "read_market_breadth", args: {} }],
      "text",
    ], { intraday, breadth });

    await handler.executeEvidence!(ctx as never);
    expect(intradayReads).toBe(1);
    expect(breadthReads).toBe(1);
    expect(state.evidence.map((row) => row.tool_name)).toEqual([
      "read_index_daily_bars", "read_index_intraday", "read_market_breadth",
    ]);
    const commentaryRow = state.submissions.find((row) => row.stage === "market_commentary");
    expect(commentaryRow).toBeTruthy();
    expect(JSON.stringify(commentaryRow!.content)).toContain(intradayRef);
    expect(JSON.stringify(commentaryRow!.content)).toContain(breadthRef);
    expect(state.submissions.filter((row) => row.stage === "market_conclusion")).toHaveLength(4);

    // 同号重试：replay_only 只读原证据，补充读面零新增取数、零新增证据行。
    state.run.attempt_count = 2;
    state.run.status = "running";
    state.run.evidence_replay_only = true;
    await handler.executeEvidence!({ ...ctx, attempt: 2, evidenceReplayOnly: true } as never);
    expect(intradayReads).toBe(1);
    expect(breadthReads).toBe(1);
    expect(state.evidence).toHaveLength(3);
  });

  it("同轮读取分时后立刻引用：尚未回喂，零回执", async () => {
    let calls = 0;
    const intraday = async () => {
      calls += 1;
      if (calls === 1) throw new Error("今日无分时");
      return {
        tradeDate: TRADE_DATE,
        segments: [{
          code: "000001.SH", name: "上证指数", freq: "30m",
          ref: `intraday_30m:000001.SH:${TRADE_DATE}`,
          points: [{
            time: `${TRADE_DATE} 09:30`, open: 1, high: 2, low: 1, close: 2, volume: 10, turnover: 100,
            ref: `intraday_30m:000001.SH:${TRADE_DATE}:09:30`,
          }],
        }],
        indices: [{
          code: "000001.SH", name: "上证指数", freq: "30m", label_semantics: "end",
          expected_bars: 8, covered_bars: 1, missing_volume: 0, missing_turnover: 0,
          invalid_labels: 0, status: "partial",
        }],
        coverage: {
          covered_indices: 1, total_indices: 8,
          by_freq: { "30m": { indices: 1, covered_bars: 1, expected_bars: 8 }, "60m": { indices: 0, covered_bars: 0, expected_bars: 0 } },
        },
        session_rule: "仅接受交易时段内且不晚于锚点结束的段",
        gaps: [], source: "market_bar", dataVersion: "v1",
        asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
        availabilityNote: "测试注入", sourceTimes: { earliest: CUTOFF, latest: CUTOFF },
      } as never;
    };
    const { state, handler, ctx } = harness([
      [{ name: "read_index_intraday", args: {} }],
      [
        { name: "read_index_intraday", args: {} },
        commentary([`intraday_30m:000001.SH:${TRADE_DATE}`]),
      ],
    ], { intraday });
    const result = await handler.executeEvidence!(ctx as never) as { rejections?: string[] };
    expect(calls).toBe(2);
    expect(state.submissions).toHaveLength(0);
    expect(result.rejections).toContain("EVIDENCE_NOT_DELIVERED");
    // 现有工具事件即可区分“执行失败/没调用”：失败带稳定错误码，未调用的工具没有事件。
    const intradayEvents = state.timeline.filter((event) => event.kind === "tool" && event.name === "read_index_intraday");
    expect(intradayEvents.map((event) => event.status)).toEqual(["error", "ok"]);
    expect(intradayEvents[0]!.payload.error).toBe("MARKET_READ_FAILED");
    expect(state.timeline.some((event) => event.kind === "tool" && event.name === "read_market_breadth")).toBe(false);
    expect(state.evidence).toHaveLength(1);
  });

  it("频率/时段串引：只交付 30m 时引用 60m 或不存在的时段，零回执", async () => {
    const intraday = async () => ({
      tradeDate: TRADE_DATE,
      segments: [{
        code: "000001.SH", name: "上证指数", freq: "30m",
        ref: `intraday_30m:000001.SH:${TRADE_DATE}`,
        points: [{
          time: `${TRADE_DATE} 09:30`, open: 1, high: 2, low: 1, close: 2, volume: 10, turnover: 100,
          ref: `intraday_30m:000001.SH:${TRADE_DATE}:09:30`,
        }],
      }],
      indices: [{
        code: "000001.SH", name: "上证指数", freq: "30m",
        expected_bars: 8, covered_bars: 1, missing_volume: 0, missing_turnover: 0, status: "partial",
      }],
      coverage: { covered_indices: 1, total_indices: 8, expected_bars: 8, covered_bars: 1 },
      session_rule: "仅接受交易时段内且不晚于锚点结束的段",
      gaps: [], source: "market_bar", dataVersion: "v1",
      asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
      availabilityNote: "测试注入", sourceTimes: { earliest: CUTOFF, latest: CUTOFF },
    } as never);
    const { state, handler, ctx } = harness([
      [{ name: "read_index_intraday", args: {} }],
      // 交付的是 30m：引用 60m 或 15:00 这种没交付的时段都必须被拒
      [commentary([
        `intraday_60m:000001.SH:${TRADE_DATE}`,
        `intraday_30m:000001.SH:${TRADE_DATE}:15:00`,
      ])],
    ], { intraday });
    const result = await handler.executeEvidence!(ctx as never) as { rejections?: string[] };
    expect(state.evidence).toHaveLength(1);
    expect(state.submissions).toHaveLength(0);
    expect(result.rejections).toContain("EVIDENCE_NOT_DELIVERED");
  });

  it("板块摘要与已核消息可按需调用并引用；未落账的新闻 ref 不给回执", async () => {
    const sectorRef = `sector:I1:${TRADE_DATE}`;
    const newsRef = "news:1";
    const emptyBucket = {
      total: 0, quoted: 0, quote_missing: 0, coverage_partial: 0, coverage_unevaluable: 0,
      representatives: [], truncated: false,
    };
    const sector = async () => ({
      tradeDate: TRADE_DATE,
      digest: {
        trade_date: TRADE_DATE, representative_limit: 8,
        industry: {
          ...emptyBucket, total: 1, quoted: 1,
          representatives: [{
            code: "I1", name: "行业1", ret_1d: 1.2, rel_1d: 0.3, advance_ratio: 0.6,
            coverage: "evaluable", quote_missing: false, ref: sectorRef,
          }],
        },
        concept: emptyBucket, gaps: [],
      },
      gaps: [], source: "sector_summary", dataVersion: "v1",
      asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF, availabilityNote: "测试注入",
    } as never);
    const messages = async () => ({
      evidence: {
        analysis_date: TRADE_DATE, cutoff_at: CUTOFF, cutoff_source: "day_bound", window_hours: 36,
        messages: [{
          ref: newsRef, title: "盘后公告", source: "交易所",
          published_at: "2026-12-03T20:00:00+08:00", impact_level: "high",
        }],
        unverified_at_cutoff: 0, arrived_late: 0, status: "verified", gaps: [],
      },
      gaps: [], source: "market_news_item", dataVersion: "v1",
      asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF, availabilityNote: "测试注入",
    } as never);
    const { state, pool, handler, ctx } = harness([
      [
        { name: "read_index_daily_bars", args: { codes: CODES } },
        { name: "read_sector_digest", args: {} },
        { name: "read_postclose_messages", args: {} },
      ],
      [commentary([REFS[0]!, sectorRef, newsRef])],
    ], { sector, messages });
    await handler.executeEvidence!(ctx as never);
    expect(state.evidence.map((row) => row.tool_name)).toEqual([
      "read_index_daily_bars", "read_sector_digest", "read_postclose_messages",
    ]);
    const commentaryRow = state.submissions.find((row) => row.stage === "market_commentary")!;
    expect(JSON.stringify(commentaryRow.content)).toContain(sectorRef);
    expect(JSON.stringify(commentaryRow.content)).toContain(newsRef);

    // 未随工具结果交付的新闻 ref：落账门禁仍拒绝（跨 run/未读）
    await expect(submitMarketCommentary(pool, {
      run_id: String(state.run.id), branch_id: "agent:1", attempt: 1,
      summary: "引用未读", findings: [{ title: "消息", detail: "未读", evidence_refs: ["news:2"] }],
      invalidation: "改判", gaps: [],
    } as never)).rejects.toMatchObject({ code: "EVIDENCE_NOT_RECORDED" });
  });

  it("逐指数结论只引其它指数：本指数无证据，零回执", async () => {
    const { state, handler, ctx } = harness([
      [{ name: "read_index_daily_bars", args: { codes: CODES } }],
      [conclusion("000001.SH", [`market_bar:000300.SH:${TRADE_DATE}`])],
    ]);
    const result = await handler.executeEvidence!(ctx as never) as { rejections?: string[] };
    expect(state.evidence).toHaveLength(1);
    expect(state.submissions.filter((row) => row.stage === "market_conclusion")).toHaveLength(0);
    expect(result.rejections).toContain("EVIDENCE_INDEX_MISMATCH");
  });
});
