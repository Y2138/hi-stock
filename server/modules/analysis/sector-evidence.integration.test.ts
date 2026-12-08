// C 端到端（离线）：真实受理 → 注册版板块证据 Handler → 统一内核 → 真实板块提交服务 →
// 统一发布事务 → 详情读回 → 真实 retryFailedBranches 原号只回放失败支。
// 只替换模型传输与持久层连接；不替换 Handler、内核、提交服务或发布路径。
import { afterEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";
import { enqueueAnalysisRun, executeAnalysisPipeline } from "./pipeline.js";
import { createSectorEvidenceHandler } from "./sector-evidence-handler.js";
import {
  registerAnalysisHandler, resetAnalysisHandlersForTest, resolveAnalysisHandler,
} from "./registry.js";
import { analysisRunDetail, retryFailedBranches } from "./api-service.js";
import { ANALYSIS_EVIDENCE_SCHEMA } from "./types.js";
import { submitSectorSelection } from "../workbench/submission-service.js";
import { readEvidenceByKey } from "../../agent/evidence/store.js";

const TRADE_DATE = "2026-12-04";
const FOR_DATE = "2026-12-07";
const CUTOFF = "2026-12-04T15:59:59.999Z";
const BOARDS = { "881101.TI": ["000001.SZ", "000002.SZ"], "881274.TI": ["002292.SZ"] };
const BRANCH = {
  "1": { id: "1", version: "11", model: "m1", prompt: "价值派：先看相对强弱与成交额" },
  "2": { id: "2", version: "12", model: "m2", prompt: "趋势派：先看板块斜率与连续放量" },
} as const;

interface State {
  job: { id: string; code: string; job_type: string };
  run: Record<string, unknown>;
  submissions: Array<{ id: string; branch_id: string; stage: string; content: unknown; version_no: number; digest: string; agent_version_id: string; agent_branch_id: string | null }>;
  evidence: Array<Record<string, unknown>>;
  result: Record<string, unknown> | null;
  index: Record<string, unknown> | null;
  timeline: Array<{ kind: string; name: string | null; status: string | null; branch?: string }>;
  queries: string[];
}

function makeState(): State {
  return {
    job: { id: "63", code: "workbench_sector_analysis", job_type: "analysis" },
    run: {
      id: "1701", job_id: "63", target_date: TRADE_DATE, status: "queued", snapshot_id: null,
      session_phase: "postclose", side_effect_policy: "none",
      pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, formal: false, force_refresh: false,
      scope_key: "global", analysis_at: CUTOFF, started_at: null, finished_at: null,
      log: "", data_gaps: [], artifacts: [], trigger_kind: "manual", attempt_count: 1,
      evidence_replay_only: false, pipeline_resume_stage: null, evidence_anchor_at: null,
      run_snapshot: {
        schema: "run_snapshot.v1", target_date: TRADE_DATE, cutoff_at: CUTOFF,
        sector_submission_protocol: "staged.v1",
        facts_refs: [], ref_times: {}, for_date: FOR_DATE, board_members: BOARDS,
        facts: {
          target_date: TRADE_DATE, cutoff_at: CUTOFF, refs: [], ref_times: {},
          for_date: FOR_DATE, board_members: BOARDS,
        },
        agents: (["1", "2"] as const).map((id) => ({
          branch_id: `agent:${id}`, agent_id: id, agent_version_id: BRANCH[id].version,
          version_no: 1, model_id: BRANCH[id].model, prompt_sha256: `h${id}`,
          tools: ["board", "submit_sector_selection"],
        })),
      },
    },
    submissions: [], evidence: [], result: null, index: null, timeline: [], queries: [],
  };
}

function evidenceRow(params: unknown[]) {
  return {
    metric_id: String(params.length),
    run_id: String(params[0]), branch_id: String(params[1]), tool_name: String(params[2]),
    tool_version: String(params[3]), algo_version: String(params[4]), request_hash: String(params[5]),
    request_json: JSON.parse(String(params[6] ?? "{}")), scope_key: String(params[7]),
    as_of: String(params[8]), available_at: String(params[9]), data_kind: String(params[10]),
    source: String(params[11]), data_version: String(params[12]),
    payload: JSON.parse(String(params[13] ?? "null")), gaps: JSON.parse(String(params[14] ?? "[]")),
    attempt: Number(params[15]), created_at: CUTOFF,
  };
}

function makePool(state: State) {
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    state.queries.push(sql);
    if (["BEGIN", "COMMIT", "ROLLBACK"].includes(sql)) return { rows: [], rowCount: 0 };
    if (sql.includes("pg_advisory")) return { rows: [], rowCount: 1 };
    if (sql.includes("current_database() AS database")) {
      return { rows: [{ database: "stock", database_oid: "16384", server_addr: "127.0.0.1", server_port: 55432, server_version: "16.0" }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, job_type FROM job_definition")) return { rows: [state.job], rowCount: 1 };
    if (sql.startsWith("SELECT config FROM job_definition")) return { rows: [{ config: { agents: ["1", "2"] } }], rowCount: 1 };
    if (sql.startsWith("SELECT d.id::text, d.code, d.name")) {
      return {
        rows: [{
          id: state.job.id, code: state.job.code, name: "板块分析", cron: null, job_type: "analysis",
          config: { agents: ["1", "2"] }, prompt_id: null, model_id: null, purpose: "normal",
          phase: null, priority: 0, strategy_code: null, agent_role: null, trading_day_only: true,
          execution_scope: "sector", enabled: true,
          created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z",
        }], rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT id::text FROM agent WHERE is_main")) return { rows: [{ id: "1" }], rowCount: 1 };
    if (sql.startsWith("SELECT a.id::text, a.name, a.status, a.is_main")) {
      const id = String(params[0]);
      return { rows: [{ id, name: `Agent${id}`, status: "enabled", is_main: id === "1", preset_key: null, created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z" }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, status FROM agent WHERE id = $1::bigint")) {
      const id = String(params[0]);
      return { rows: [{ id, status: "enabled" }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, name") && sql.includes("FROM agent WHERE id = ANY")) {
      return { rows: Object.values(BRANCH).map((b) => ({ id: b.id, name: `Agent${b.id}`, status: "enabled" })), rowCount: 2 };
    }
    if (sql.includes("FROM agent_version v") && sql.includes("agent_id = $1::bigint")) {
      const id = String(params[0]);
      const b = BRANCH[id as "1" | "2"];
      return {
        rows: [{
          id: b.version, version_no: 1, prompt_revision_id: `7${id}`, prompt_code: "sector",
          prompt_revision_no: 1, prompt_content: b.prompt, model_snapshot: {}, model_id: b.model,
          model_key: b.model, tools: ["board", "submit_sector_selection"], change_summary: null,
          created_at: "2026-12-01T00:00:00Z",
        }], rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT r.content, v.tools FROM agent_version v")) {
      const version = String(params[0]);
      const id = version === "12" ? "2" : "1";
      const b = BRANCH[id as "1" | "2"];
      return { rows: [{ content: b.prompt, tools: ["board", "submit_sector_selection"] }], rowCount: 1 };
    }
    if (sql.includes("FROM agent_version v LEFT JOIN job_prompt_revision")) {
      const version = String(params[0]);
      const id = version === "12" ? "2" : "1";
      const b = BRANCH[id as "1" | "2"];
      return {
        rows: [{ prompt_revision_id: `7${id}`, content: b.prompt, model_id: b.model, model_snapshot: {}, tools: ["board", "submit_sector_selection"] }],
        rowCount: 1,
      };
    }
    if (sql.includes("count(*)::text AS n FROM job_definition")) return { rows: [{ n: "0" }], rowCount: 1 };
    if (sql.includes("FROM market_board_membership")) {
      const rows = Object.entries(BOARDS).flatMap(([board, members]) => members.map((code) => ({ board_code: board, code })));
      return { rows, rowCount: rows.length };
    }
    if (sql.includes("INSERT INTO run_timeline_event")) {
      state.timeline.push({
        kind: String(params[5]), name: params[6] === null ? null : String(params[6]),
        status: params[7] === null ? null : String(params[7]), branch: String(params[1] ?? ""),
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
    if (sql.includes("r.evidence_anchor_at::text AS evidence_anchor_at") && sql.includes("FROM job_run r JOIN job_definition d")) {
      return { rows: [{ ...state.run, task_code: state.job.code }], rowCount: 1 };
    }
    if (sql.includes("FROM job_run r JOIN job_definition d ON d.id = r.job_id")) {
      return { rows: [{ ...state.run, task_code: state.job.code }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT id::text, job_id::text") && sql.includes("FROM job_run")) return { rows: [state.run], rowCount: 1 };
    if (sql.startsWith("SELECT run_snapshot")) {
      return { rows: [{ run_snapshot: state.run.run_snapshot, target_date: TRADE_DATE }], rowCount: 1 };
    }
    if (sql.includes("SELECT DISTINCT ON (stage) stage, content FROM task_submission")) {
      const branch = String(params[1]);
      const seen = new Map<string, unknown>();
      for (const row of state.submissions.filter((item) => item.branch_id === branch)) seen.set(row.stage, row.content);
      return { rows: [...seen.entries()].map(([stage, content]) => ({ stage, content })), rowCount: seen.size };
    }
    if (sql.startsWith("SELECT id::text, version_no, digest FROM task_submission")) {
      const branch = String(params[1]); const stage = String(params[2]);
      const found = [...state.submissions].reverse().find((row) => row.branch_id === branch && row.stage === stage);
      return { rows: found ? [{ id: found.id, version_no: found.version_no, digest: found.digest }] : [], rowCount: found ? 1 : 0 };
    }
    if (sql.startsWith("INSERT INTO task_submission")) {
      const id = String(state.submissions.length + 1);
      const row = {
        id, branch_id: String(params[2]), stage: String(params[3]), content: JSON.parse(String(params[9])),
        version_no: Number(params[5]), digest: String(params[10]),
        agent_version_id: String(params[7]), agent_branch_id: params[11] === null ? null : String(params[11]),
      };
      state.submissions.push(row);
      return { rows: [{ id, version_no: row.version_no }], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO agent_tool_evidence")) {
      const key = `${params[0]}|${params[1]}|${params[2]}|${params[5]}`;
      if (state.evidence.some((row) => `${row.run_id}|${row.branch_id}|${row.tool_name}|${row.request_hash}` === key)) {
        return { rows: [], rowCount: 0 };
      }
      const row = evidenceRow(params);
      state.evidence.push(row);
      return { rows: [row], rowCount: 1 };
    }
    if (sql.includes("FROM agent_tool_evidence") && sql.includes("request_hash = $6")) {
      const key = `${params[0]}|${params[1]}|${params[2]}|${params[5]}`;
      const found = state.evidence.find((row) => `${row.run_id}|${row.branch_id}|${row.tool_name}|${row.request_hash}` === key);
      return { rows: found ? [found] : [], rowCount: found ? 1 : 0 };
    }
    if (sql.includes("FROM agent_tool_evidence") && sql.includes("tool_name = ANY")) {
      const branch = String(params[1]);
      const tools = (params[2] as string[]) ?? [];
      return {
        rows: state.evidence.filter((row) => row.branch_id === branch && tools.includes(String(row.tool_name)))
          .map((row) => ({ payload: row.payload })), rowCount: 1,
      };
    }
    if (sql.includes("FROM agent_tool_evidence")) {
      const branch = params[1] === undefined ? null : String(params[1]);
      return {
        rows: state.evidence.filter((row) => !branch || row.branch_id === branch)
          .map((row) => ({ payload: row.payload, gaps: row.gaps })), rowCount: state.evidence.length,
      };
    }
    if (sql.includes("evidence_scope_key AS scope_key") && sql.includes("FROM job_run")) {
      return {
        rows: [{
          status: state.run.status, attempt_count: state.run.attempt_count,
          scope_key: state.run.evidence_scope_key ?? null,
          anchor_at: state.run.evidence_anchor_at ? String(state.run.evidence_anchor_at) : null,
          cutoff_at: state.run.evidence_cutoff_at ? String(state.run.evidence_cutoff_at) : null,
          source: state.run.evidence_source ?? null, data_version: null, attempt: null,
        }], rowCount: 1,
      };
    }
    if (sql.startsWith("SELECT") && sql.includes("anchor_at")) return { rows: [{ anchor_at: state.run.evidence_anchor_at ?? null }], rowCount: 1 };
    if (sql.startsWith("UPDATE job_run") && sql.includes("evidence_anchor_at")) {
      state.run.evidence_scope_key = params[1];
      state.run.evidence_anchor_at = params[2];
      state.run.evidence_cutoff_at = params[3];
      state.run.evidence_source = params[4];
      state.run.evidence_attempt = Number(params[6]);
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("SELECT data_gaps FROM job_run")) return { rows: [{ data_gaps: state.run.data_gaps ?? [] }], rowCount: 1 };
    if (sql.startsWith("SELECT attempt_count::text, status FROM job_run")) {
      return { rows: [{ attempt_count: String(state.run.attempt_count), status: state.run.status }], rowCount: 1 };
    }
    if (sql.startsWith("SELECT attempt_count, status, pipeline_protocol FROM job_run")) {
      return { rows: [{ attempt_count: String(state.run.attempt_count), status: state.run.status, pipeline_protocol: state.run.pipeline_protocol }], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run SET status = $2")) {
      state.run.status = String(params[1]);
      return { rows: [], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run SET status = 'failed'")) {
      state.run.status = "failed";
      state.run.data_gaps = JSON.parse(String(params[5] ?? "[]"));
      return { rows: [], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run") && sql.includes("retry_requested_attempt")) {
      state.run.attempt_count = Number(state.run.attempt_count) + 1;
      state.run.status = "queued";
      state.run.data_gaps = [];
      state.run.evidence_replay_only = true;
      return { rows: [{ attempt_count: state.run.attempt_count }], rowCount: 1 };
    }
    if (sql.startsWith("UPDATE job_run")) {
      if (sql.includes("status = '") ) {
        const match = /status = '([a-z_]+)'/u.exec(sql);
        if (match) state.run.status = match[1]!;
      }
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO sector_analysis_result")) {
      state.result = {
        run_id: String(params[0]), branches_json: JSON.parse(String(params[1])),
        gaps_json: JSON.parse(String(params[2])),
      };
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO analysis_run_index")) {
      state.index = {
        run_id: String(params[0]), snapshot_id: params[10], status: String(params[12]),
        data_mode: String(params[15]),
      };
      return { rows: [], rowCount: 1 };
    }
    if (sql.includes("SELECT 1 FROM analysis_run_index")) {
      return { rows: state.index ? [{ "?column?": 1 }] : [], rowCount: state.index ? 1 : 0 };
    }
    if (sql.includes("FROM sector_analysis_result")) {
      return { rows: state.result ? [{ branches: (state.result.branches_json as { branches: unknown }).branches }] : [], rowCount: state.result ? 1 : 0 };
    }
    if (sql.includes("FROM task_submission") && sql.includes("stage = 'sector_candidates'")) {
      const branch = String(params[1]);
      const found = [...state.submissions].reverse().find((row) => row.branch_id === branch && row.stage === "sector_candidates");
      return { rows: found ? [{ id: found.id, version_no: found.version_no }] : [], rowCount: found ? 1 : 0 };
    }
    if (sql.startsWith("SELECT id::text, branch_id, stage, schema_version, version_no, digest, received_at::text, content")) {
      return { rows: state.submissions.map((row) => ({ ...row })), rowCount: state.submissions.length };
    }
    if (sql.includes("FROM market_trading_day")) {
      if (sql.includes("SELECT is_open FROM")) return { rows: [{ is_open: true }], rowCount: 1 };
      if (sql.includes("min(trade_date)")) return { rows: [{ d: FOR_DATE }], rowCount: 1 };
      return { rows: [{ d: "2026-12-03" }], rowCount: 1 };
    }
    if (sql.includes("INSERT INTO") || sql.includes("UPDATE")) return { rows: [], rowCount: 1 };
    return { rows: [], rowCount: 0 };
  };
  return { query, connect: async () => ({ query, release: () => {} }) } as unknown as pg.Pool;
}

const ENV_KEYS = [
  "WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS",
  "WORKBENCH_MODE", "WORKBENCH_WRITE_ENABLED", "WORKBENCH_TAKEOVER_DB",
  "WORKBENCH_TAKEOVER_DB_OID", "WORKBENCH_TAKEOVER_CONFIRM", "WORKBENCH_WRITE_CAPABILITIES",
] as const;

function takeoverEnv(): void {
  Object.assign(process.env, {
    WORKBENCH_ANALYSIS_PIPELINE_DOMAINS: "sector",
    WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS: "sector",
    WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
    WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384",
    WORKBENCH_TAKEOVER_CONFIRM: "1", WORKBENCH_WRITE_CAPABILITIES: "plan",
  });
}

afterEach(() => {
  resetAnalysisHandlersForTest();
  for (const key of ENV_KEYS) delete process.env[key];
});

/** 按分支提示词脚本化的模型：先读板块摘要，再分步提交；失败支在第一步就抛错。 */
function scriptedRuntime(failBranches: Set<string>, counters: Map<string, number>) {
  return {
    model: { id: "stub", api: "openai-completions" },
    models: {
      completeSimple: vi.fn(async (_model: unknown, context: { systemPrompt?: string; tools?: Array<{ name: string }> }) => {
        const prompt = String(context.systemPrompt ?? "");
        const branch = prompt.includes("趋势派") ? "2" : "1";
        const round = (counters.get(branch) ?? 0) + 1;
        counters.set(branch, round);
        // 拿到一次板块摘要后再失败：重试才有原证据可回放（未取到证据的重试语义是另开运行）
        if (failBranches.has(branch) && round === 2) throw new Error("供应商流中断");
        if (round === 1) {
          return { content: [{ type: "toolCall", id: `b${branch}1`, name: "read_sector_boards", arguments: {} }], stopReason: "toolUse", usage: { input: 5, output: 2 } };
        }
        if (round === 2) {
          return {
            content: [{ type: "toolCall", id: `b${branch}2`, name: "submit_sector_selection", arguments: {
              stage: "boards",
              boards: [{ board_code: "881101.TI", reason: "相对强", evidence_refs: [`sector:881101.TI:${TRADE_DATE}`] }],
            } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
          };
        }
        return {
          content: [{ type: "toolCall", id: `b${branch}3`, name: "submit_sector_selection", arguments: {
            stage: "complete", empty_reason: "本批次不凑候选",
          } }], stopReason: "toolUse", usage: { input: 5, output: 2 },
        };
      }),
    },
    // 部分调用走 complete 而不是 completeSimple
    complete: undefined,
  } as never;
}

function boardReads(pool: pg.Pool) {
  return {
    readBoards: async () => ({
      tradeDate: TRADE_DATE,
      industry: { total: 1, quoted: 1, prev_missing: 0, representatives: [
        { code: "881101.TI", name: "种植业", ret_1d: 1.2, rel_1d: 0.3, turnover: 100, coverage: "evaluable", ref: `sector:881101.TI:${TRADE_DATE}` },
      ] },
      concept: { total: 1, quoted: 1, prev_missing: 0, representatives: [
        { code: "881274.TI", name: "影视院线", ret_1d: -2.1, rel_1d: -1.0, turnover: 50, coverage: "evaluable", ref: `sector:881274.TI:${TRADE_DATE}` },
      ] },
      gaps: [], refs: [`sector:881101.TI:${TRADE_DATE}`, `sector:881274.TI:${TRADE_DATE}`],
      source: "sector_summary", dataVersion: "v1",
      asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
    }),
    readMembers: async () => ({
      tradeDate: TRADE_DATE, boardCode: "881101.TI",
      members: [{ code: "000001.SZ", name: "平安银行", close: 10, prev_close: 9.8, ret_1d: 2.04, turnover: 1000, ref: `market_bar:000001.SZ:${TRADE_DATE}` }],
      coverage: { members: 2, with_bar: 2, quoted: 1 }, gaps: [], refs: [`market_bar:000001.SZ:${TRADE_DATE}`],
      source: "market_bar", dataVersion: "v1",
      asOf: `${TRADE_DATE}T15:00:00+08:00`, availableAt: CUTOFF,
    }),
    pool,
  };
}

describe("板块证据读面收口", () => {
  const candidate = {
    code: "000001.SZ", name: "平安银行", board_code: "881101.TI", reason: "相对强",
    evidence_refs: [`market_bar:000001.SZ:${TRADE_DATE}`],
    indicators: [{ name: "量比", value: "1.2", unit: null, observed_at: TRADE_DATE, evidence_ref: `market_bar:000001.SZ:${TRADE_DATE}` }],
    entry: { status: "待触发", target_date: FOR_DATE, condition: "回踩不破", invalidation: "跌破" },
  };

  function dtoState(options: { published: boolean; anchor: string | null; draftOnFailed: boolean }) {
    const state = makeState();
    state.run.status = options.published ? "partial" : "failed";
    state.run.evidence_anchor_at = options.anchor;
    state.run.data_gaps = ["agent:2 失败：AGENT_EXECUTION_FAILED：分支执行异常"];
    state.submissions.push(
      { id: "s1", branch_id: "agent:1", stage: "sector_boards", content: { stage: "boards", boards: [{ board_code: "881101.TI", reason: "相对强", evidence_refs: [] }] }, version_no: 1, digest: "d1", agent_version_id: "11", agent_branch_id: "agent:1" },
      { id: "s2", branch_id: "agent:1", stage: "sector_candidates", content: { stage: "candidates", candidates: [candidate] }, version_no: 1, digest: "d2", agent_version_id: "11", agent_branch_id: "agent:1" },
      { id: "s3", branch_id: "agent:1", stage: "sector_complete", content: { stage: "complete", empty_reason: null }, version_no: 1, digest: "d3", agent_version_id: "11", agent_branch_id: "agent:1" },
    );
    if (options.draftOnFailed) {
      state.submissions.push(
        { id: "s4", branch_id: "agent:2", stage: "sector_boards", content: { stage: "boards", boards: [{ board_code: "881274.TI", reason: "趋势强", evidence_refs: [] }] }, version_no: 1, digest: "d4", agent_version_id: "12", agent_branch_id: "agent:2" },
        { id: "s5", branch_id: "agent:2", stage: "sector_candidates", content: { stage: "candidates", candidates: [{ ...candidate, code: "002292.SZ", board_code: "881274.TI" }] }, version_no: 1, digest: "d5", agent_version_id: "12", agent_branch_id: "agent:2" },
      );
    }
    state.result = { run_id: "1701", branches_json: { branches: [
      { branch_id: "agent:1", status: "success" },
      { branch_id: "agent:2", status: "failed", error: "AGENT_EXECUTION_FAILED：分支执行异常" },
    ] }, gaps_json: [] };
    state.index = options.published ? { run_id: "1701", snapshot_id: null, status: "partial", data_mode: "tool_evidence" } : null;
    return state;
  }

  it("已发布 + 完成支：给真实形状候选；失败支有中间草稿也不返回", async () => {
    const pool = makePool(dtoState({ published: true, anchor: "2026-12-04T07:00:00.000Z", draftOnFailed: true }));
    const detail = await analysisRunDetail(pool, "sector", "1701") as Record<string, unknown>;
    const branches = detail.branches as Array<{ branch_id: string; status: string; completed: boolean; read_only: boolean; boards: unknown[]; candidates: Array<{ instrument_code: string }> }>;
    const done = branches.find((branch) => branch.branch_id === "agent:1")!;
    const failed = branches.find((branch) => branch.branch_id === "agent:2")!;
    expect(done.completed).toBe(true);
    expect(done.candidates.map((item) => item.instrument_code)).toEqual(["000001.SZ"]);
    expect(done.boards).toHaveLength(1);
    // 失败支：状态可读、只读、没有草稿
    expect(failed).toMatchObject({ status: "failed", completed: false, read_only: true, boards: [], candidates: [], empty_reason: null });
    expect((detail.candidates as Array<{ instrument_code: string }>).map((item) => item.instrument_code)).toEqual(["000001.SZ"]);
    // 行情截至用已绑定锚点，适用日与缺项照给，不带内部 refs
    expect(detail.market_as_of).toBe("2026-12-04T07:00:00.000Z");
    expect(detail.for_date).toBe(FOR_DATE);
    expect((detail.gaps as unknown[]).length).toBe(1);
    expect(JSON.stringify(detail)).not.toContain("evidence_refs");
    expect(detail.adopt).toBeNull();
  });

  it("未发布（完成草稿）：一律不给结论与候选，状态标 unpublished", async () => {
    const pool = makePool(dtoState({ published: false, anchor: null, draftOnFailed: true }));
    const detail = await analysisRunDetail(pool, "sector", "1701") as Record<string, unknown>;
    const branches = detail.branches as Array<{ status: string; completed: boolean; boards: unknown[]; candidates: unknown[] }>;
    expect(branches.every((branch) => branch.status === "unpublished")).toBe(true);
    expect(branches.every((branch) => branch.completed === false)).toBe(true);
    expect(branches.every((branch) => branch.boards.length === 0 && branch.candidates.length === 0)).toBe(true);
    expect(detail.candidates).toEqual([]);
    // 没有绑定锚点就不造时间
    expect(detail.market_as_of).toBeNull();
  });
});

describe("板块证据端到端（真实受理/内核/提交/发布/读回）", () => {
  it("两支同运行：先落证据再返回、各自提交，发布后详情只读结论；一支失败则 partial，retry 只回放失败支", async () => {
    takeoverEnv();
    const state = makeState();
    const pool = makePool(state);
    const counters = new Map<string, number>();
    let failing = new Set<string>(["2"]);
    let modelCalls = 0;
    registerAnalysisHandler("sector", () => createSectorEvidenceHandler(pool, {
      resolveRuntime: async (_pool, modelId) => {
        const runtime = scriptedRuntime(failing, counters);
        const models = (runtime as { models: { completeSimple: unknown } }).models;
        const original = models.completeSimple as (...args: unknown[]) => Promise<unknown>;
        models.completeSimple = async (...args: unknown[]) => { modelCalls += 1; return original(...args); };
        void modelId;
        return runtime as never;
      },
      toolDeps: boardReads(pool) as never,
    }), ANALYSIS_EVIDENCE_SCHEMA);
    const handler = resolveAnalysisHandler(pool, "sector", ANALYSIS_EVIDENCE_SCHEMA);
    expect(handler).not.toBeNull();

    const accepted = await enqueueAnalysisRun(pool, {
      jobCode: "workbench_sector_analysis", domain: "sector", mode: "postclose_rerun",
      targetDate: TRADE_DATE, protocol: ANALYSIS_EVIDENCE_SCHEMA,
    });
    expect(accepted.runId).toBe("1701");
    // 入队快照必须真的有两个分支
    const snap = state.run.run_snapshot as { agents: unknown[] };
    expect(snap.agents).toHaveLength(2);

    const first = await executeAnalysisPipeline(pool, { handler: handler!, runId: accepted.runId, now: () => new Date(CUTOFF) });
    expect(first.status).toBe("partial");
    void first;
    // 成功支：先落证据再返给模型；回执按分支落库
    const ev = state.evidence.filter((row) => row.branch_id === "agent:1");
    expect(ev.length).toBeGreaterThan(0);
    expect(ev[0]!.tool_name).toBe("read_sector_boards");
    expect(state.submissions.filter((row) => row.branch_id === "agent:1").map((row) => row.stage))
      .toEqual(["sector_boards", "sector_complete"]);
    expect(state.submissions.filter((row) => row.branch_id === "agent:2")).toHaveLength(0);
    // 失败支拿到过证据（重试才有得回放）
    expect(state.evidence.filter((row) => row.branch_id === "agent:2")).toHaveLength(1);
    expect(state.index?.data_mode).toBe("tool_evidence");
    expect(state.index?.snapshot_id ?? null).toBeNull();

    // 读面：只给完成支候选与结论，无 refs/日志/快照
    const detail = await analysisRunDetail(pool, "sector", "1701") as Record<string, unknown>;
    const branches = detail.branches as Array<{ branch_id: string; status: string; completed: boolean; boards: Array<Record<string, unknown>> }>;
    expect(branches.map((branch) => [branch.branch_id, branch.status, branch.completed]))
      .toEqual([["agent:1", "success", true], ["agent:2", "failed", false]]);
    const serialized = JSON.stringify(detail);
    expect(serialized).not.toContain("evidence_refs");
    expect(serialized).not.toContain("snapshot");
    // 行情截至用运行已绑定的锚点（= 目标日 15:00 北京时间，由证据写入绑定），不是受理时点
    expect(detail.market_as_of).toBe(`${TRADE_DATE}T07:00:00.000Z`);
    expect(detail.for_date).toBe(FOR_DATE);
    expect((detail.candidates as unknown[])).toHaveLength(0);

    // 原号重试：只回放原证据并续失败支；成功支零模型、回执不变
    failing = new Set();
    counters.clear();
    const successSubsBefore = JSON.stringify(state.submissions.filter((row) => row.branch_id === "agent:1"));
    const evidenceBefore = JSON.stringify(state.evidence);
    const modelsBefore = modelCalls;
    await retryFailedBranches(pool, "sector", "1701");
    const second = await executeAnalysisPipeline(pool, { handler: handler!, runId: "1701", now: () => new Date(CUTOFF) });
    expect(second.status).toBe("success");
    // 成功支零模型、回执逐字节不变；失败支只回放原证据，不再新增证据
    expect(modelCalls - modelsBefore).toBe(3);
    expect(JSON.stringify(state.evidence)).toBe(evidenceBefore);
    expect(JSON.stringify(state.submissions.filter((row) => row.branch_id === "agent:1"))).toBe(successSubsBefore);
    expect(state.submissions.filter((row) => row.branch_id === "agent:2").map((row) => row.stage))
      .toEqual(["sector_boards", "sector_complete"]);
  });

  it("提交中断后接管：只复核回执并补写正文与目录，不调模型；零完成则拒绝发布", async () => {
    takeoverEnv();
    const state = makeState();
    const pool = makePool(state);
    let modelCalls = 0;
    registerAnalysisHandler("sector", () => createSectorEvidenceHandler(pool, {
      resolveRuntime: async () => { modelCalls += 1; return scriptedRuntime(new Set(), new Map()) as never; },
      toolDeps: boardReads(pool) as never,
    }), ANALYSIS_EVIDENCE_SCHEMA);
    const handler = resolveAnalysisHandler(pool, "sector", ANALYSIS_EVIDENCE_SCHEMA)!;
    const accepted = await enqueueAnalysisRun(pool, {
      jobCode: "workbench_sector_analysis", domain: "sector", mode: "postclose_rerun",
      targetDate: TRADE_DATE, protocol: ANALYSIS_EVIDENCE_SCHEMA,
    });
    // 模拟提交阶段崩溃：状态停在 committing，分支 1 已有完成回执，分支 2 没有
    state.run.status = "committing";
    state.run.pipeline_resume_stage = "commit";
    state.submissions.push(
      { id: "s1", branch_id: "agent:1", stage: "sector_boards", content: { stage: "boards", boards: [] }, version_no: 1, digest: "d1", agent_version_id: "11", agent_branch_id: "agent:1" },
      { id: "s2", branch_id: "agent:1", stage: "sector_complete", content: { stage: "complete", empty_reason: "空名单" }, version_no: 1, digest: "d2", agent_version_id: "11", agent_branch_id: "agent:1" },
    );
    const resumed = await executeAnalysisPipeline(pool, { handler, runId: accepted.runId, now: () => new Date(CUTOFF) });
    // 不是全完成：按真实回执给 partial，并且只复核、不调模型
    expect(resumed.status).toBe("partial");
    expect(modelCalls).toBe(0);
    expect(state.index?.data_mode).toBe("tool_evidence");
    expect(state.result).not.toBeNull();

    // 再接管一次但清掉所有完成回执：零完成必须拒绝发布，不写目录
    state.index = null; state.result = null;
    state.run.status = "committing"; state.run.pipeline_resume_stage = "commit";
    state.submissions = state.submissions.filter((row) => row.stage !== "sector_complete");
    const refused = await executeAnalysisPipeline(pool, { handler, runId: accepted.runId, now: () => new Date(CUTOFF) });
    expect(refused.status).toBe("failed");
    expect(state.index).toBeNull();
    expect(state.result).toBeNull();
    expect(modelCalls).toBe(0);
  });

  it("两支都失败：不发布、不写可读目录，详情不给候选", async () => {
    takeoverEnv();
    const state = makeState();
    const pool = makePool(state);
    registerAnalysisHandler("sector", () => createSectorEvidenceHandler(pool, {
      resolveRuntime: async () => scriptedRuntime(new Set(["1", "2"]), new Map()) as never,
      toolDeps: boardReads(pool) as never,
    }), ANALYSIS_EVIDENCE_SCHEMA);
    const handler = resolveAnalysisHandler(pool, "sector", ANALYSIS_EVIDENCE_SCHEMA)!;
    const accepted = await enqueueAnalysisRun(pool, {
      jobCode: "workbench_sector_analysis", domain: "sector", mode: "postclose_rerun",
      targetDate: TRADE_DATE, protocol: ANALYSIS_EVIDENCE_SCHEMA,
    });
    const outcome = await executeAnalysisPipeline(pool, { handler: handler!, runId: accepted.runId, now: () => new Date(CUTOFF) });
    expect(outcome.status).toBe("failed");
    expect(state.index).toBeNull();
    expect(state.result).toBeNull();
    const detail = await analysisRunDetail(pool, "sector", accepted.runId) as Record<string, unknown>;
    expect(detail.candidates).toEqual([]);
  });
});
