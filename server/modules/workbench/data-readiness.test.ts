// 数据就绪的持久交接：数据侧发布、Agent 侧消费，晚到数据不能被当成"还没就绪"一直等。
import { describe, expect, it } from "vitest";
import { publishDataReadiness, readDataReadiness } from "./data-readiness.js";

class CapturingDb {
  calls: Array<{ sql: string; params: unknown[] }> = [];
  constructor(private readonly rows: unknown[] = []) {}
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.calls.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
    return { rows: this.rows };
  }
  only(fragment: string) {
    const found = this.calls.find((call) => call.sql.includes(fragment));
    expect(found, `缺少包含 ${fragment} 的语句`).toBeTruthy();
    return found!;
  }
}

/** 按调用顺序返回不同结果集：读记录与现算是两次独立查询。 */
class QueueDb {
  calls: Array<{ sql: string; params: unknown[] }> = [];
  private readonly results: unknown[][];
  private index = 0;
  constructor(...results: unknown[][]) {
    this.results = results;
  }
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.calls.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
    const rows = this.results[this.index] ?? [];
    this.index += 1;
    return { rows };
  }
}

describe("数据就绪发布与消费", () => {
  it("同一日期同一口径只有一行，重复发布把 version 加一", async () => {
    const db = new CapturingDb([{
      target_date: "2026-11-30", scope: "facts", ready: true, ready_count: 5,
      missing: [], gaps: [], source_run_id: "1509", published_by: "data_market_catalog",
      version: "2", published_at: "2026-11-30T01:00:00.000Z",
    }]);
    const record = await publishDataReadiness(db as never, {
      date: "2026-11-30", scope: "facts", ready: true, readyCount: 5,
      sourceRunId: "1509", publishedBy: "data_market_catalog",
    });
    const call = db.only("INSERT INTO data_readiness");
    expect(call.sql).toContain("ON CONFLICT (target_date, scope) DO UPDATE");
    expect(call.sql).toContain("version = data_readiness.version + 1");
    expect(call.params.slice(0, 3)).toEqual(["2026-11-30", "facts", true]);
    expect(record).toMatchObject({ version: 2, ready: true, ready_count: 5, scope: "facts" });
  });

  it("未就绪时把缺项与原因一起发布，不带空数组糊过去", async () => {
    const db = new CapturingDb([{
      target_date: "2026-11-30", scope: "sector_coverage", ready: false, ready_count: 3000,
      missing: [], gaps: ["覆盖 88.00% 低于 95%"], source_run_id: null, published_by: "promote:x",
      version: "1", published_at: "2026-11-30T01:00:00.000Z",
    }]);
    const record = await publishDataReadiness(db as never, {
      date: "2026-11-30", scope: "sector_coverage", ready: false, readyCount: 3000,
      gaps: ["覆盖 88.00% 低于 95%"],
    });
    expect(record.ready).toBe(false);
    expect(record.gaps).toEqual(["覆盖 88.00% 低于 95%"]);
    expect(record.source_run_id).toBeNull();
  });

  it("幂等：结论与来源都没变时不推进版本，重复回调不伪造新就绪", async () => {
    const db = new QueueDb(
      // 第一次：命中 WHERE 守卫，没有 RETURNING 行
      [],
      // 回读现状
      [{
        target_date: "2026-11-30", scope: "facts", ready: true, ready_count: 5,
        missing: [], gaps: [], source_run_id: "1509", published_by: "data_market_catalog",
        version: "4", published_at: "2026-11-30T01:00:00.000Z",
      }],
    );
    const record = await publishDataReadiness(db as never, {
      date: "2026-11-30", scope: "facts", ready: true, readyCount: 5, sourceRunId: "1509",
    });
    expect(record.version).toBe(4);
    const upsert = db.calls.find((call) => call.sql.includes("INSERT INTO data_readiness"));
    expect(upsert?.sql).toContain("IS DISTINCT FROM EXCLUDED.source_run_id");
  });

  it("按日期与口径读回记录，未发布的口径不返回", async () => {
    const db = new CapturingDb([{
      target_date: "2026-11-30", scope: "facts", ready: true, ready_count: 5,
      missing: [], gaps: [], source_run_id: "1510", published_by: "data_board_membership",
      version: "3", published_at: "2026-11-30T01:30:00.000Z",
    }]);
    const records = await readDataReadiness(db as never, { date: "2026-11-30", scopes: ["facts"] });
    expect(records).toHaveLength(1);
    expect(records[0]).toMatchObject({ scope: "facts", version: 3 });
    expect(db.only("FROM data_readiness").params).toEqual(["2026-11-30", ["facts"]]);
  });
});

describe("Agent 侧消费就绪记录", () => {
  it("记录已就绪时分直接采信，不再现算五指数", async () => {
    const { marketFactsReadiness } = await import("./tasks.js");
    const db = new QueueDb([{
      target_date: "2026-11-30", scope: "facts", ready: true, ready_count: 5,
      missing: [], gaps: [], source_run_id: "1509", published_by: "data_market_catalog",
      version: "1", published_at: "2026-11-30T01:00:00.000Z",
    }]);
    const readiness = await marketFactsReadiness(db as never, "market_news_preopen", "2026-11-30");
    expect(readiness).toMatchObject({ ready: true, ready_count: 5, source: "persisted" });
    // 只读了记录：没有再查 market_bar
    expect(db.calls).toHaveLength(1);
  });

  it("记录未就绪时仍现算，晚到数据不会被记录卡住", async () => {
    const { marketFactsReadiness } = await import("./tasks.js");
    const db = new QueueDb(
      [{
        target_date: "2026-11-30", scope: "facts", ready: false, ready_count: 2,
        missing: ["000300.SH"], gaps: ["五指数日线未就绪"], source_run_id: "1509",
        published_by: "data_market_catalog", version: "1", published_at: "2026-11-30T01:00:00.000Z",
      }],
      // 现算：只剩 399006.SZ 没有当日日线
      [{ code: "000001.SH" }, { code: "000300.SH" }, { code: "000688.SH" }, { code: "000852.SH" }],
    );
    const readiness = await marketFactsReadiness(db as never, "market_news_preopen", "2026-11-30");
    expect(readiness.source).toBe("live");
    expect(readiness.missing).toEqual(["399006.SZ"]);
  });

  it("没有记录时退回现算，行为与改造前一致", async () => {
    const { marketFactsReadiness } = await import("./tasks.js");
    const db = new QueueDb(
      [],
      [{ code: "000001.SH" }, { code: "000300.SH" }, { code: "000852.SH" }, { code: "399006.SZ" }, { code: "000688.SH" }],
    );
    const readiness = await marketFactsReadiness(db as never, "market_news_preopen", "2026-11-30");
    expect(readiness).toMatchObject({ ready: true, source: "live" });
    expect(db.calls).toHaveLength(2);
  });

  it("两条终态路径都发布就绪：17:15 日更这类已注册任务也在内", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("../../scheduler/runner.ts", import.meta.url), "utf8");
    // 统一出口只放行 success/partial，失败不发布
    const helper = source.slice(source.indexOf("async function publishReadinessAfterRun"), source.indexOf("async function failOrRetry("));
    expect(helper).toContain('status !== "success" && status !== "partial"');
    expect(helper).toContain("sourceRunId: run.id");
    expect(helper).toContain("[readiness]");
    // 已注册任务终态（含 workbench_collect_daily 17:15 日更）与通用数据管道都调用它
    const registered = source.slice(source.indexOf("const finished = await finishRun(deps.pool, run, result, at);"), source.indexOf("const datasourceDone"));
    expect(registered).toContain("await publishReadinessAfterRun(deps, definition.code, run, result.status);");
    const pipeline = source.slice(source.indexOf("const datasourceDone"), source.indexOf("数据任务同样要能被订阅者感知"));
    expect(pipeline).toContain("await publishReadinessAfterRun(deps, definition.code, run, result.status);");
  });
});
