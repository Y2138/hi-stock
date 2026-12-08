// 盘前发布链路：完整工具回执 → 真实 generatePreopen → 落库内容回读（假库只按 SQL 语义应答，不连真实 PG）。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import { generatePreopen, type Scenario } from "./market-expectation-service.js";
import { WORKBENCH_TASK_TYPES } from "./registry.js";

const FROZEN = {
  agent_id: "1", agent_version_id: "16", version_no: 4,
  prompt_content: "你是大盘主分析师", prompt_sha256: null,
  model_id: "11", model_snapshot: { model_key: "glm-5.4", max_tokens: 16384 }, tools: ["market", "submit_market_conclusion"],
};

// 写入守卫读进程环境：测试进程显式声明接管身份与 plan 能力，才允许生成大盘产物
process.env.WORKBENCH_MODE = "takeover";
process.env.WORKBENCH_TAKEOVER_DB = "stock";
process.env.WORKBENCH_TAKEOVER_DB_OID = "16384";
process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
process.env.WORKBENCH_WRITE_ENABLED = "1";
process.env.WORKBENCH_WRITE_CAPABILITIES = "settings,plan,probe,collect";

const INDEX_CODES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];
const BASE_SCENARIOS: Scenario[] = [
  { key: "bull", label: "偏强", probability: 30, path_hint: "p", hint: "h", invalidation: "i" } as never,
  { key: "base", label: "基准", probability: 45, path_hint: "p", invalidation: "i" },
  { key: "bear", label: "偏弱", probability: 25, path_hint: "p", invalidation: "i" },
];

interface Captured { sql: string; params: unknown[] }

function fakeDb(options: { submissions: Array<{ content: Record<string, unknown> }>; baseFormal?: boolean }) {
  const captured: Captured[] = [];
  const stored: Array<{ run_id: string; artifacts: unknown[] }> = [];
  const frozenArtifacts = new Map<string, unknown[]>();
  const client = {
    query: async (sql: string, params: unknown[] = []) => handle(sql, params),
    release: () => undefined,
  };
  function handle(sql: string, params: unknown[] = []) {
    captured.push({ sql, params });
    const text = sql.replace(/\s+/gu, " ").trim();
    if (/^BEGIN|^COMMIT|^ROLLBACK/iu.test(text)) return { rows: [], rowCount: 0 };
    if (/pg_advisory_xact_lock/iu.test(text)) return { rows: [{ pg_advisory_xact_lock: null }], rowCount: 1 };
    if (/current_database\(\)/iu.test(text)) {
      return { rows: [{ database: "stock", database_oid: "16384", server_addr: null, server_port: 5432, server_version: "16" }], rowCount: 1 };
    }
    if (/FROM market_trading_day/iu.test(text)) {
      return { rows: [{ is_open: true, date: "2026-11-27" }], rowCount: 1 };
    }
    if (text.startsWith("SELECT artifacts FROM job_run WHERE id = $1::bigint")) {
      return { rows: [{ artifacts: frozenArtifacts.get(String(params[0])) ?? [] }], rowCount: 1 };
    }
    if (text.startsWith("UPDATE job_run SET artifacts = COALESCE(artifacts,")) {
      const id = String(params[0]);
      frozenArtifacts.set(id, [...(frozenArtifacts.get(id) ?? []), ...JSON.parse(String(params[1]))]);
      return { rows: [], rowCount: 1 };
    }
    if (/FROM trading_calendar|is_trading_day/iu.test(text)) {
      return { rows: [{ is_open: true, prev_open: "2026-11-26", next_open: "2026-11-27" }], rowCount: 1 };
    }
    // 产物读取已改为统一表达式（兼容单独产物行与挂在任务回执上的产物）
    if (/FROM job_run/iu.test(text) && /coalesce\(CASE WHEN/iu.test(text)) {
      const key = String(params[1] ?? "");
      if (key.includes("postclose")) {
        if (options.baseFormal === false) return { rows: [], rowCount: 0 };
        // 上一开市日的正式盘后版本：盘前以它为基线
        // 查询按投影列返回正文（不再把 artifacts[0] 当正文）：这里与真实 SQL 保持同形
        return {
          rows: [{
            run_id: "1466",
            is_direct: true,
            envelope: {
              schema: "workbench.market_expectation.v1", business_key: "expectation:postclose:2026-11-26:formal",
              kind: "postclose", version_id: "base-version", target_date: "2026-11-26",
              scenarios: BASE_SCENARIOS, artifact_class: "formal", formal: true,
            },
          }],
          rowCount: 1,
        };
      }
      const hit = stored.find((row) => JSON.stringify(row.artifacts).includes(key));
      if (!hit) return { rows: [], rowCount: 0 };
      return {
        rows: [{ run_id: hit.run_id, is_direct: true, envelope: (hit.artifacts as unknown[])[0] }],
        rowCount: 1,
      };
    }
    if (/INSERT INTO job_definition/iu.test(text)) return { rows: [], rowCount: 0 };
    if (/job_type FROM job_definition WHERE code/iu.test(text)) {
      const code = String(params[0] ?? "");
      return { rows: [{ id: "63", job_type: WORKBENCH_TASK_TYPES[code] ?? "analysis" }], rowCount: 1 };
    }
    if (/FROM job_definition WHERE code/iu.test(text)) return { rows: [{ id: "63" }], rowCount: 1 };
    if (/INSERT INTO job_run/iu.test(text)) {
      const artifacts = JSON.parse(String(params[2] ?? "[]")) as unknown[];
      const row = { run_id: "9001", artifacts };
      stored.push(row);
      return { rows: [{ id: "9001" }], rowCount: 1 };
    }
    if (/SELECT DISTINCT content->>'index_code'/iu.test(text)) {
      return {
        rows: options.submissions.map((item) => ({ index_code: String(item.content.index_code ?? "") })),
        rowCount: options.submissions.length,
      };
    }
    if (/FROM task_submission/iu.test(text)) {
      return {
        rows: options.submissions.map((item, index) => ({ id: String(index + 1), content: item.content, branch_id: `index:${item.content.index_code}` })),
        rowCount: options.submissions.length,
      };
    }
    return { rows: [], rowCount: 0 };
  }
  const pool = {
    query: async (sql: string, params: unknown[] = []) => handle(sql, params),
    connect: async () => client,
  } as unknown as pg.Pool;
  return { pool, captured, stored };
}

const receipt = (index_code: string, decision: string, reason: string | null = null) => ({
  content: {
    index_code,
    trend_summary: "当日走势",
    scenarios: BASE_SCENARIOS,
    decision,
    adjust_reason: reason,
    facts_refs: [`market_bar:${index_code}:2026-11-26`],
    evidence_refs: [],
  },
});

describe("盘前发布：回执驱动", () => {
  it("四份回执齐：按回执组装四指数、decision/原因、算差异并落库", async () => {
    const { pool, captured } = fakeDb({ submissions: INDEX_CODES.map((code) => receipt(code, "adjust", "隔夜外盘走弱")) });
    let modelCalls = 0;
    const executor = Object.assign(
      async () => { modelCalls += 1; return { generator: "model" as const, scenarios: [], gaps: [], rationale: "r" }; },
      { generator: "model" as const },
    );
    const result = await generatePreopen(pool, {
      date: "2026-11-27", runId: "9002", frozen: FROZEN as never, executor: executor as never,
      now: new Date("2026-11-27T09:29:00+08:00"), clock: () => new Date("2026-11-27T09:29:30+08:00"),
    });
    // 4/4 已经全部落库：不再调模型，只做发布
    expect(modelCalls).toBe(0);
    expect(result.decision).toBe("adjust");
    expect(result.adjust_reason).toBe("隔夜外盘走弱");
    expect(result.indices ?? []).toHaveLength(4);
    expect(result.business_key).not.toContain(":partial");
    expect(result.business_key).toContain("preopen:2026-11-27");
    expect(result.submissions?.complete).toBe(true);
    expect(result.adjust_diff).toContain("基准 45% → 45%");
    const inserted = captured.find((item) => /INSERT INTO job_run/iu.test(item.sql));
    expect(inserted).toBeTruthy();
    const body = JSON.parse(String(inserted!.params[2])) as Array<Record<string, unknown>>;
    expect(body[0]!.decision).toBe("adjust");
    expect((body[0]!.indices as unknown[]).length).toBe(4);
  });

  it("3/4 回执：用 partial 业务键、写缺项、不占正式键", async () => {
    const { pool } = fakeDb({ submissions: INDEX_CODES.slice(0, 3).map((code) => receipt(code, "maintain")) });
    let modelCalls = 0;
    const executor = Object.assign(
      async () => { modelCalls += 1; return { generator: "model" as const, scenarios: [], gaps: [], rationale: "r" }; },
      { generator: "model" as const },
    );
    const result = await generatePreopen(pool, {
      date: "2026-11-27", runId: "9003", frozen: FROZEN as never, executor: executor as never,
      now: new Date("2026-11-27T08:50:00+08:00"), clock: () => new Date("2026-11-27T08:55:00+08:00"),
    });
    expect(modelCalls).toBe(1);
    expect(result.submissions?.complete).toBe(false);
    expect(result.business_key).toContain(":partial:3");
    expect(result.formal).toBe(false);
    expect((result.gaps ?? []).join()).toContain("000688.SH");
  });

  // 09:29 开始、09:30:00 完成：按完成时刻判迟到，不能占正式键，也不能改写盘后基线
  it("跨过 09:30 才完成时记 late、不正式，正式键与基线都不受影响", async () => {
    const { pool, captured } = fakeDb({ submissions: INDEX_CODES.map((code) => receipt(code, "maintain")) });
    const executor = Object.assign(async () => ({ generator: "model" as const, scenarios: [], gaps: [], rationale: "r" }), { generator: "model" as const });
    const result = await generatePreopen(pool, {
      date: "2026-11-27", runId: "9004", frozen: FROZEN as never, executor: executor as never,
      now: new Date("2026-11-27T09:29:00+08:00"), clock: () => new Date("2026-11-27T09:30:00+08:00"),
    });
    expect(result.late).toBe(true);
    expect(result.formal).toBe(false);
    expect(result.business_key).toContain(":late");
    expect(result.business_key).not.toBe("expectation:preopen:2026-11-27:formal");
    expect(result.submissions?.complete).toBe(true);
    // 基线仍是上一开市日的正式盘后版本，没有被这次迟到版替换
    expect(result.evidence ?? []).toContain("preopen_based_on:base-version");
    const inserted = captured.find((item) => /INSERT INTO job_run/iu.test(item.sql));
    const body = JSON.parse(String(inserted!.params[2])) as Array<Record<string, unknown>>;
    expect(body[0]!.business_key).toBe(result.business_key);
    expect(body[0]!.formal).toBe(false);
  });

  it("四份已落库后再跑：不再调模型，直接复用原版本", async () => {
    const { pool } = fakeDb({ submissions: INDEX_CODES.map((code) => receipt(code, "adjust", "隔夜外盘走弱")) });
    const executor = Object.assign(async () => ({ generator: "model" as const, scenarios: [], gaps: [], rationale: "r" }), { generator: "model" as const });
    const first = await generatePreopen(pool, {
      date: "2026-11-27", runId: "9002", frozen: FROZEN as never, executor: executor as never,
      now: new Date("2026-11-27T08:50:00+08:00"), clock: () => new Date("2026-11-27T08:55:00+08:00"),
    });
    let secondCalls = 0;
    const lazy = Object.assign(
      async () => { secondCalls += 1; return { generator: "model" as const, scenarios: [], gaps: [], rationale: "r" }; },
      { generator: "model" as const },
    );
    const second = await generatePreopen(pool, {
      date: "2026-11-27", runId: "9002", frozen: FROZEN as never, executor: lazy as never,
      now: new Date("2026-11-27T08:56:00+08:00"), clock: () => new Date("2026-11-27T08:56:00+08:00"),
    });
    expect(secondCalls).toBe(0);
    expect(second.reused).toBe(true);
    expect(second.version_id).toBe(first.version_id);
  });
});
