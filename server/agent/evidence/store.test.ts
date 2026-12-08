import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  evidenceRequestHash, normalizeEvidenceRequest, readEvidenceByKey, recordToolEvidence,
  recordToolEvidenceInTx, stableEvidenceError, type ToolEvidenceInput,
} from "./store.js";

const base = {
  runId: "1603", branchId: "agent:1", toolName: "read_index_daily_bars",
  toolVersion: "index-daily-bars@v1", algoVersion: "index-structure-bars@v1",
  scopeKey: "2026-12-03",
  asOf: new Date("2026-12-03T07:00:00.000Z"),
  anchorAt: new Date("2026-12-03T07:00:00.000Z"),
  cutoffAt: new Date("2026-12-03T07:05:00.000Z"),
  availableAt: new Date("2026-12-03T07:00:00.000Z"),
  dataKind: "historical_bar" as const,
  source: "market_bar", dataVersion: "v1", payload: { rows: [1] }, gaps: ["缺 30m"], attempt: 3,
  request: { codes: ["000001.SH"], lookback: 20 },
};

const boundRow = {
  status: "running", attempt_count: 3, scope_key: "2026-12-03",
  anchor_at: "2026-12-03T07:00:00+00:00", cutoff_at: "2026-12-03T07:05:00+00:00",
  source: "market_bar", data_version: "v1", attempt: 3,
};

const unboundRow = {
  status: "running", attempt_count: 3, scope_key: null, anchor_at: null, cutoff_at: null,
  source: null, data_version: null, attempt: null,
};

const evidenceRow = {
  metric_id: "1", run_id: "1603", branch_id: "agent:1", tool_name: "read_index_daily_bars",
  tool_version: "index-daily-bars@v1", algo_version: "index-structure-bars@v1", request_hash: "h",
  scope_key: "2026-12-03", as_of: "2026-12-03 07:00:00+00", available_at: "2026-12-03 07:00:00+00",
  data_kind: "historical_bar", source: "market_bar", data_version: "v1", attempt: 3,
  payload: { rows: [1] }, gaps: ["缺 30m"],
};

function fakeClient(plan: {
  run: Record<string, unknown>;
  bind?: boolean;
  evidenceInsert?: unknown[];
  evidenceSelect?: unknown[];
}) {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  return {
    calls,
    query: async (sql: string, params: unknown[] = []) => {
      calls.push({ sql, params });
      if (/FROM job_run WHERE id = \$1::bigint FOR UPDATE/u.test(sql)) return { rows: [plan.run] };
      if (/^UPDATE job_run/u.test(sql)) return { rows: plan.bind === false ? [] : [{ id: 1603 }] };
      if (/INSERT INTO agent_tool_evidence/u.test(sql)) return { rows: plan.evidenceInsert ?? [] };
      return { rows: plan.evidenceSelect ?? [] };
    },
  };
}

describe("证据写入的运行级护栏", () => {
  it("代次不符直接拒绝，不绑截面也不写证据", async () => {
    const client = fakeClient({ run: { ...boundRow, attempt_count: 4 } });
    await expect(recordToolEvidenceInTx(client as never, { ...base, request: base.request }))
      .rejects.toMatchObject({ code: "STALE_ATTEMPT" });
    expect(client.calls).toHaveLength(1);
  });

  it("committing 之后不再接受新事实", async () => {
    const client = fakeClient({ run: { ...boundRow, status: "committing" } });
    await expect(recordToolEvidenceInTx(client as never, { ...base, request: base.request }))
      .rejects.toMatchObject({ code: "RUN_NOT_ACTIVE" });
  });

  it("首个有效证据原子绑定运行锚点与可信截止，再写证据", async () => {
    const client = fakeClient({ run: unboundRow, evidenceInsert: [evidenceRow] });
    const row = await recordToolEvidenceInTx(client as never, { ...base, request: base.request });
    expect(row.replayed).toBe(false);
    const sqls = client.calls.map((call) => call.sql);
    expect(sqls[0]).toContain("FOR UPDATE");
    expect(sqls[1]).toContain("UPDATE job_run");
    expect(client.calls[1]!.params[2]).toBe(base.anchorAt.toISOString());
    expect(client.calls[1]!.params[3]).toBe(base.cutoffAt.toISOString());
    expect(sqls[2]).toContain("INSERT INTO agent_tool_evidence");
  });

  it("同运行异截面、异锚点或变更截止都被拒绝", async () => {
    const scope = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(scope as never, { ...base, request: base.request, scopeKey: "2026-12-04" }))
      .rejects.toMatchObject({ code: "CROSS_SECTION_MISMATCH" });

    const anchor = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(anchor as never, {
      ...base, request: base.request, asOf: new Date("2026-12-03T07:30:00.000Z"),
      anchorAt: new Date("2026-12-03T07:30:00.000Z"),
    })).rejects.toMatchObject({ code: "CROSS_SECTION_MISMATCH" });

    const cutoff = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(cutoff as never, {
      ...base, request: base.request, cutoffAt: new Date("2026-12-03T07:06:00.000Z"),
    })).rejects.toMatchObject({ code: "CROSS_SECTION_MISMATCH" });
  });

  it("当前报价必须与运行锚点同一截面", async () => {
    const client = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(client as never, {
      ...base, request: base.request, dataKind: "quote",
      asOf: new Date("2026-12-03T07:30:00.000Z"),
    })).rejects.toMatchObject({ code: "CROSS_SECTION_MISMATCH" });
  });

  it("截止后发布的修订被拒绝，合法旧日线可以通过", async () => {
    const late = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(late as never, {
      ...base, request: base.request, asOf: new Date("2026-12-01T07:00:00.000Z"),
      availableAt: new Date("2026-12-03T07:06:00.000Z"),
    })).rejects.toMatchObject({ code: "CROSS_SECTION_LATE" });

    const old = fakeClient({ run: boundRow, evidenceInsert: [evidenceRow] });
    const row = await recordToolEvidenceInTx(old as never, {
      ...base, request: base.request, asOf: new Date("2026-12-01T07:00:00.000Z"),
      availableAt: new Date("2026-12-03T07:00:00.000Z"),
    });
    expect(row.replayed).toBe(false);
  });

  it("并发冲突返回数据库原行，不用本次载荷覆盖", async () => {
    const stored = { ...evidenceRow, payload: { rows: ["A"] } };
    const client = fakeClient({ run: boundRow, evidenceInsert: [], evidenceSelect: [stored] });
    const row = await recordToolEvidenceInTx(client as never, {
      ...base, request: base.request, payload: { rows: ["B"] },
    });
    expect(row.replayed).toBe(true);
    expect(row.payload).toEqual({ rows: ["A"] });
  });

  it("事务包装：写入失败回滚且调用方拿不到事实，成功时 COMMIT 后才返回", async () => {
    const makeClient = (failInsert: boolean) => {
      const calls: string[] = [];
      const client = {
        calls,
        query: async (sql: string) => {
          calls.push(sql);
          if (/^BEGIN/u.test(sql)) return { rows: [] };
          if (/FROM job_run WHERE id/u.test(sql)) return { rows: [unboundRow] };
          if (/^UPDATE job_run/u.test(sql)) return { rows: [] };
          if (/INSERT INTO agent_tool_evidence/u.test(sql)) {
            if (failInsert) throw Object.assign(new Error("write failed"), { code: "EVIDENCE_PERSIST_FAILED" });
            return { rows: [evidenceRow] };
          }
          if (/^COMMIT/u.test(sql) || /^ROLLBACK/u.test(sql)) return { rows: [] };
          return { rows: [] };
        },
        release: () => { calls.push("release"); },
      };
      return { client, calls, pool: { connect: async () => client } };
    };

    const failed = makeClient(true);
    await expect(recordToolEvidence(failed.pool as never, { ...base, request: base.request }))
      .rejects.toMatchObject({ code: "EVIDENCE_PERSIST_FAILED" });
    expect(failed.calls).toContain("ROLLBACK");
    expect(failed.calls).not.toContain("COMMIT");

    const ok = makeClient(false);
    const row = await recordToolEvidence(ok.pool as never, { ...base, request: base.request });
    expect(row.replayed).toBe(false);
    expect(ok.calls).toContain("COMMIT");
    expect(ok.calls.indexOf("COMMIT")).toBeGreaterThan(ok.calls.findIndex((sql) => /INSERT INTO agent_tool_evidence/u.test(sql)));
  });

  it("历史日线晚于运行锚点被拒绝", async () => {
    const client = fakeClient({ run: boundRow });
    await expect(recordToolEvidenceInTx(client as never, {
      ...base, request: base.request, asOf: new Date("2026-12-03T07:00:30.000Z"),
      availableAt: new Date("2026-12-03T07:00:30.000Z"),
    })).rejects.toMatchObject({ code: "CROSS_SECTION_MISMATCH" });
  });
});

// 工具级证据的写读契约：规范化请求可重放、精确键回放原载荷、失败错误码脱敏。

const readKey: { request: unknown } & ToolEvidenceInput = {
  runId: "1603", branchId: "agent:1", toolName: "read_index_daily_bars",
  toolVersion: "index-daily-bars@v1", algoVersion: "index-structure-bars@v1",
  scopeKey: "2026-12-03", asOf: new Date("2026-12-03T07:00:00.000Z"),
  anchorAt: new Date("2026-12-03T07:00:00.000Z"), cutoffAt: new Date("2026-12-03T07:05:00.000Z"),
  availableAt: new Date("2026-12-03T07:00:00.000Z"), dataKind: "historical_bar",
  source: "market_bar", dataVersion: "v1", payload: { rows: [] }, gaps: [], attempt: 3,
  request: { codes: ["000001.SH"], lookback: 20 },
};

function fakePool(rows: unknown[]) {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  return {
    calls,
    query: async (sql: string, params: unknown[] = []) => {
      calls.push({ sql, params });
      return { rows };
    },
  };
}

describe("证据请求的规范化与指纹", () => {
  it("键顺序与 undefined 不影响规范化结果", () => {
    const a = normalizeEvidenceRequest({ b: 1, a: { d: 2, c: [1, 2] }, x: undefined });
    const b = normalizeEvidenceRequest({ a: { c: [1, 2], d: 2 }, b: 1 });
    expect(a).toBe(b);
    expect(a).toBe('{"a":{"c":[1,2],"d":2},"b":1}');
  });

  it("同一语义请求得到同一指纹，不同请求得到不同指纹", () => {
    expect(evidenceRequestHash({ codes: ["000001.SH"], lookback: 20 }))
      .toBe(evidenceRequestHash({ lookback: 20, codes: ["000001.SH"] }));
    expect(evidenceRequestHash({ codes: ["000001.SH"] })).not.toBe(evidenceRequestHash({ codes: ["000300.SH"] }));
  });

  it("指纹只覆盖请求，不把时点或载荷算进去", () => {
    const h1 = evidenceRequestHash(readKey.request);
    const h2 = evidenceRequestHash({ codes: ["000001.SH"], lookback: 20 });
    expect(h1).toBe(h2);
    expect(h1).toMatch(/^[0-9a-f]{64}$/u);
  });
});

describe("精确键回放", () => {
  it("按 run/分支/工具与版本/算法版本/请求指纹/截面查原载荷，不按时间戳猜", async () => {
    const pool = fakePool([{
      metric_id: "9", payload: { rows: ["A"] }, gaps: ["缺 000300.SH"], replayed: true,
    }]);
    const requestHash = evidenceRequestHash(readKey.request);
    const row = await readEvidenceByKey(pool as never, { ...readKey, requestHash });
    expect(row?.payload).toEqual({ rows: ["A"] });
    expect(row?.gaps).toEqual(["缺 000300.SH"]);
    expect(row?.replayed).toBe(true);
    const sql = pool.calls[0]!.sql;
    expect(sql).toContain("request_hash = $6");
    expect(sql).toContain("scope_key = $7");
    expect(pool.calls[0]!.params[5]).toBe(requestHash);
    expect(pool.calls[0]!.params[6]).toBe("2026-12-03");
  });

  it("无记录返回 null，由调用方决定报缺或首次取数", async () => {
    const row = await readEvidenceByKey(fakePool([]) as never, { ...readKey, requestHash: "h" });
    expect(row).toBeNull();
  });
});

describe("证据失败对模型只暴露稳定、脱敏的错误", () => {
  it("已知业务码原样保留，附带说明不含原始 message", () => {
    const stable = stableEvidenceError(Object.assign(new Error("duplicate key value violates ..."), { code: "CROSS_SECTION_LATE" }));
    expect(stable.code).toBe("CROSS_SECTION_LATE");
    expect(stable.message).toContain("CROSS_SECTION_LATE");
    expect(stable.message).not.toContain("duplicate key");
  });

  it("未知错误统一为 EVIDENCE_PERSIST_FAILED", () => {
    expect(stableEvidenceError(new Error("connect ECONNREFUSED 127.0.0.1:55432")).code)
      .toBe("EVIDENCE_PERSIST_FAILED");
  });
});

it("证据表迁移保留历史快照和已有数据", () => {
  const sql = readFileSync(new URL("../../migrations/0239_agent_tool_evidence.sql", import.meta.url), "utf8");
  expect(sql).toContain("CREATE TABLE IF NOT EXISTS agent_tool_evidence");
  expect(sql).not.toMatch(/DROP TABLE|\bDELETE\s+FROM\b|TRUNCATE/iu);
  expect(sql).toContain("LATE_ATTEMPT");
});
