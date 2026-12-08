// 产物承载行不能冒充一次真实执行：任务页最近运行与依赖聚合都要排除它。
import { afterEach, describe, expect, it, vi } from "vitest";
import { listAllJobRuns, listJobDefinitions, listScheduledTasks, queueManualJob } from "./repo.js";

class CapturingDb {
  statements: string[] = [];
  async query(sql: string): Promise<{ rows: unknown[] }> {
    const text = sql.replace(/\s+/gu, " ").trim();
    this.statements.push(text);
    if (text.includes("latest.id::text AS latest_run_id")) return { rows: [] };
    return { rows: [] };
  }
}

describe("产物承载行", () => {
  it("全任务历史按数值编号倒序分页，下一页从最后一条真实运行接续", async () => {
    const query = vi.fn(async (_sql: string, _params: unknown[]) => ({ rows: [{ id: "101" }, { id: "100" }, { id: "99" }] }));
    expect(await listAllJobRuns({ query } as never, 2, "102")).toEqual({
      items: [{ id: "101" }, { id: "100" }], next_cursor: "100",
    });
    const [sql, params] = query.mock.calls[0]!;
    expect(sql).toContain("r.id < $1::bigint");
    expect(sql).toContain("ORDER BY r.id DESC");
    expect(sql).toContain("shadow_product");
    expect(params).toEqual(["102", 3]);
  });

  it("任务页最近运行排除 shadow_product 行", async () => {
    const db = new CapturingDb();
    await listJobDefinitions(db as never);
    const latest = db.statements.find((sql) => sql.includes("latest.id::text AS latest_run_id"));
    expect(latest).toBeTruthy();
    expect(latest).toContain("shadow_product");
    expect(latest).toContain("<> 'true'");
  });

  it("依赖的成功日期聚合也排除 shadow_product 行", async () => {
    const db = new CapturingDb();
    await listScheduledTasks(db as never);
    const upstream = db.statements.filter((sql) => sql.includes("to_char(r.target_date, 'YYYY-MM-DD') AS d"));
    expect(upstream.length).toBeGreaterThan(0);
    for (const sql of upstream) {
      expect(sql).toContain("shadow_product");
      expect(sql).toContain("<> 'true'");
    }
  });
});

describe("手动补跑", () => {
  const now = new Date("2026-12-07T10:00:00Z");
  const code = "workbench_collect_daily";
  afterEach(() => vi.unstubAllEnvs());

  function manualDb(original: object | null, active: object | null = null) {
    vi.stubEnv("WORKBENCH_MODE", "takeover");
    vi.stubEnv("WORKBENCH_WRITE_ENABLED", "1");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB", "stock");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB_OID", "42");
    vi.stubEnv("WORKBENCH_TAKEOVER_CONFIRM", "1");
    vi.stubEnv("WORKBENCH_WRITE_CAPABILITIES", "collect");
    const query = vi.fn(async (sql: string, _params?: unknown[]) => {
      if (sql.includes("current_database()")) return { rows: [{ database: "stock", database_oid: "42" }] };
      if (sql.includes("FROM job_definition d WHERE d.code")) return { rows: [{ id: "8", code, job_type: "datasource", config: {}, trading_day_only: true }] };
      if (sql.includes("WHERE id = $1::bigint AND job_id")) return { rows: original ? [original] : [] };
      if (sql.includes("AS simulation")) return { rows: active ? [active] : [] };
      if (sql.includes("SELECT is_open FROM market_trading_day")) return { rows: [{ is_open: true }] };
      if (sql.includes("INSERT INTO job_run")) return { rows: [{ id: "74", job_id: "8", target_date: "2026-12-04", status: "queued", trigger_kind: "manual" }] };
      if (sql.includes("nextval")) return { rows: [{ no: "29" }] };
      return { rows: [] };
    });
    return { query, release() {} };
  }

  it("保留原号，以原目标日受理新运行，且只匹配所属任务下的全局真实运行", async () => {
    const db = manualDb({ target_date: "2026-12-04", status: "missed" });
    expect(await queueManualJob(db as never, code, undefined, now, { sourceRunId: "12" })).toMatchObject({
      id: "74", target_date: "2026-12-04", trigger_kind: "manual", backfill_of: "12", reused: false,
    });
    const lookup = db.query.mock.calls.find(([sql]) => sql.includes("WHERE id = $1::bigint AND job_id"))!;
    expect(lookup[0]).toMatch(/scope_key = 'global'[\s\S]*shadow_product/u);
    expect(lookup[1]).toEqual(["12", "8"]);
    const insert = db.query.mock.calls.find(([sql]) => sql.includes("INSERT INTO job_run"))!;
    expect(JSON.parse(String(insert[1]?.[2]))).toMatchObject({ backfill_of: "12" });
    expect(db.query.mock.calls.some(([sql]) => sql.includes("pg_advisory_xact_lock"))).toBe(true);
  });

  it("拒绝其他任务的原号和不一致的目标日，同日在途直接复用", async () => {
    const foreign = manualDb(null);
    await expect(queueManualJob(foreign as never, code, undefined, now, { sourceRunId: "12" })).rejects.toMatchObject({ httpStatus: 404 });
    const original = { target_date: "2026-12-04", status: "failed" };
    const active = manualDb(original, { id: "74", ...original, status: "running", simulation: false });
    await expect(queueManualJob(active as never, code, "2026-12-07", now, { sourceRunId: "12" })).rejects.toMatchObject({ httpStatus: 400 });
    expect(await queueManualJob(active as never, code, undefined, now, { sourceRunId: "12" })).toMatchObject({ id: "74", reused: true });
    await expect(queueManualJob(active as never, code, "2026-12-07", now)).rejects.toMatchObject({ httpStatus: 409 });
    expect(active.query.mock.calls.some(([sql]) => sql.includes("INSERT INTO job_run"))).toBe(false);
  });
});
