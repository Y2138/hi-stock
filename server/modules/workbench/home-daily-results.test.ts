// H2 首页「当日结果」读面契约（离线，假池）：复盘 / 全池关注池复核 / 自选研究只聚合既有读面；
// 无产物不显示零结果、只有真实空产物才说无待复核、单来源手动复核不计入全池、
// 定时父任务不当成一份报告、待产出只依据在途或失败运行。样本为合成数据。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import {
  readPoolReviewResult, readRecapResult, readWatchResearchResult,
} from "./home-daily-results.js";

const TODAY = "2026-12-04";
const OPEN_DAY = { is_open: true, prev_open: "2026-12-03" };

function fakePool(handlers: Array<[string, (params: unknown[]) => unknown]>) {
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    queries.push({ sql, params });
    for (const [marker, respond] of handlers) {
      if (sql.includes(marker)) {
        const result = respond(params);
        if (result instanceof Error) throw result;
        return result;
      }
    }
    throw new Error(`unexpected query: ${sql.slice(0, 100)}`);
  };
  return { pool: { query } as unknown as pg.Pool, queries };
}

const rows = (list: unknown[]) => ({ rows: list, rowCount: list.length });
const writes = (queries: Array<{ sql: string }>) => queries.map((item) => item.sql).join("\n");

// ---------------- 复盘 ----------------

function recapEnvelope(overrides: Record<string, unknown> = {}) {
  return {
    run_id: "1500", kind: "recap", formal: true, artifact_class: "formal",
    target_date: TODAY, deviations: ["上证指数：预期高开震荡，实际低开低走。", "创业板指：偏离主情景。"],
    facts: [{ code: "000001.SH" }, { code: "000300.SH" }, { code: "399006.SZ" }, { code: "000688.SH" }],
    gaps: ["缺北向资金"], created_at: "2026-12-04T11:30:00.000Z", ...overrides,
  };
}

function recapPool(list: unknown[], latestRun?: unknown) {
  return fakePool([
    ["AS envelope FROM job_run WHERE", () => rows(list.map((envelope) => ({ run_id: (envelope as { run_id: string }).run_id, envelope })))],
    [`d.code = $1 AND r.target_date = $2::date ORDER BY r.id DESC LIMIT 1`, (params) => {
      if (params[0] !== "market_postclose_review") throw new Error(`不是复盘任务：${String(params[0])}`);
      return rows(latestRun ? [latestRun] : []);
    }],
  ]);
}

describe("当日结果 · 复盘", () => {
  it("读当天 kind=recap 的真实产物：首句摘要、对照计数与原号深链", async () => {
    const { pool, queries } = recapPool([recapEnvelope()]);
    const data = await readRecapResult(pool, { today: TODAY, day: OPEN_DAY });
    expect(data).toMatchObject({
      status: "published", reason: null, run_id: "1500", formal: true, artifact_class: "formal",
      deviations: 2, facts: 4, gaps: 1,
      summary: "上证指数：预期高开震荡，实际低开低走（共 2 条）",
      link: `/expectation?date=${TODAY}&run=1500#recap`,
    });
    expect(queries[0]!.params.slice(0, 3)).toEqual(["workbench.market_expectation.v1", "recap", TODAY]);
    expect(writes(queries)).not.toMatch(/\b(INSERT|UPDATE|DELETE)\b/u);
  });

  it("原文没有偏离时写明对照数或缺项数，不截运行日志当结论", async () => {
    const gaps = await readRecapResult(recapPool([recapEnvelope({ deviations: [] })]).pool, { today: TODAY, day: OPEN_DAY });
    expect(gaps).toMatchObject({ status: "published", deviations: 0, summary: "原文没有记录偏离；记录 1 项缺项" });
    const facts = await readRecapResult(recapPool([recapEnvelope({ deviations: [], gaps: [] })]).pool, { today: TODAY, day: OPEN_DAY });
    expect(facts.summary).toBe("原文没有记录偏离；对照 4 个指数");
  });

  it("同一天有正式版时优先正式版；只有非正式产物也照实标注，不改称正式", async () => {
    const both = await readRecapResult(recapPool([
      recapEnvelope({ run_id: "1510", formal: false, artifact_class: "late", deviations: ["迟到版本。"] }),
      recapEnvelope(),
    ]).pool, { today: TODAY, day: OPEN_DAY });
    expect(both).toMatchObject({ run_id: "1500", formal: true, deviations: 2 });
    const lateOnly = await readRecapResult(recapPool([
      recapEnvelope({ run_id: "1510", formal: false, artifact_class: "late" }),
    ]).pool, { today: TODAY, day: OPEN_DAY });
    expect(lateOnly).toMatchObject({ status: "published", run_id: "1510", formal: false, artifact_class: "late" });
  });

  it("没有产物时只按复盘任务的真实运行说在途或失败；没有运行就说还没有", async () => {
    const cases: Array<[unknown, Record<string, unknown>, string]> = [
      [{ run_id: "1520", status: "running", trigger_kind: "cron" }, { status: "pending", reason: "in_flight", run_id: "1520" }, "复盘进行中（运行 #1520）"],
      [{ run_id: "1520", status: "failed", trigger_kind: "cron" }, { status: "failed", reason: "run_failed", run_id: "1520" }, "最近一次复盘失败（运行 #1520）"],
      // 任务结束却没有当日产物：不说「没有复盘」，只说产物没留下
      [{ run_id: "1520", status: "success", trigger_kind: "cron" }, { status: "unpublished", reason: "no_artifact", run_id: "1520" }, "没有留下当日的复盘产物"],
      // 错过计划时刻、已取消不是「失败」也不是「无产物」；计划待执行是待产出
      [{ run_id: "1520", status: "missed", trigger_kind: "cron" }, { status: "failed", reason: "missed", run_id: "1520" }, `${TODAY} 的复盘错过计划时刻（运行 #1520）`],
      [{ run_id: "1520", status: "cancelled", trigger_kind: "cron" }, { status: "failed", reason: "cancelled", run_id: "1520" }, "最近一次复盘已取消"],
      [{ run_id: "1520", status: "planned", trigger_kind: "cron" }, { status: "pending", reason: "planned", run_id: "1520" }, "复盘计划待执行"],
    ];
    for (const [run, expected, text] of cases) {
      const data = await readRecapResult(recapPool([], run).pool, { today: TODAY, day: OPEN_DAY });
      expect(data).toMatchObject(expected);
      expect(data).toMatchObject({ deviations: null, facts: null, gaps: null, summary: null, formal: null });
      // 每种状态都有一句可读说明和指向该次运行的链接，页面不会落到「暂无说明」
      expect(data.message).toContain(text);
      expect(data.link).toBe(`/tasks?code=market_postclose_review&run=1520`);
    }
    const none = await readRecapResult(recapPool([]).pool, { today: TODAY, day: OPEN_DAY });
    expect(none).toMatchObject({ status: "unpublished", reason: "no_run", run_id: null, link: null });
    expect(none.message).toBe(`${TODAY} 暂无复盘产物。`);
  });

  it("休市：不读运行；日历读失败不影响按产物判断", async () => {
    const closed = recapPool([recapEnvelope()]);
    const data = await readRecapResult(closed.pool, { today: TODAY, day: { is_open: false, prev_open: "2026-12-03" } });
    expect(data).toMatchObject({ status: "unpublished", reason: "market_closed", run_id: null });
    expect(closed.queries).toHaveLength(0);
    const noCalendar = await readRecapResult(recapPool([recapEnvelope()]).pool, { today: TODAY, day: null });
    expect(noCalendar.status).toBe("published");
  });
});

// ---------------- 关注池全池复核 ----------------

function decision(state: string, verdict: string | null = null) {
  return { entry_id: "e", instrument_code: "600519.SH", state, verdict, reason: null, evidence: [], error: null };
}

function fullArtifact(entries: Record<string, unknown>) {
  return { kind: "pool_review", business_key: `pool_review:${TODAY}`, date: TODAY, entries };
}

function poolPool(list: Array<{ run_id: string; status: string; trigger_kind?: string; artifact?: unknown }>) {
  return fakePool([
    ["x->>'kind' = 'pool_review'", (params) => {
      expect(params).toEqual(["workbench_pool_review", `pool_review:${TODAY}`, TODAY]);
      return rows(list.map((row) => ({ run_id: row.run_id, status: row.status, trigger_kind: row.trigger_kind ?? "cron", artifact: row.artifact ?? null })));
    }],
  ]);
}

describe("当日结果 · 全池关注池复核", () => {
  it("按来源归总成功/失败/待复核，并单列判定失效的条数", async () => {
    const { pool, queries } = poolPool([{
      run_id: "1620", status: "partial", artifact: fullArtifact({
        a: decision("success", "revalidated"), b: decision("success", "invalidated"), c: decision("failed"),
        d: decision("pending", "pending"), e: decision("skipped"),
      }),
    }]);
    const data = await readPoolReviewResult(pool, { today: TODAY, day: OPEN_DAY });
    expect(data).toMatchObject({
      status: "partial", reason: null, run_id: "1620", run_status: "partial",
      counts: { total: 5, success: 2, failed: 1, pending: 1, skipped: 1, invalidated: 1 },
      link: `/tasks?code=workbench_pool_review&run=1620`,
    });
    expect(data.message).toContain("成功 2（失效 1）");
    // 只认全池范围的全池工件：单来源手动复核（entry:<id> / pool_entry_review）不进这条查询
    const sql = queries[0]!.sql;
    expect(sql).toContain("r.scope_key = 'global'");
    expect(sql).toContain("x->>'kind' = 'pool_review'");
    expect(sql).not.toContain("pool_entry_review");
    expect(writes(queries)).not.toMatch(/\b(INSERT|UPDATE|DELETE)\b/u);
  });

  it("全部成功才是完成；真实空工件才说无待复核", async () => {
    const done = await readPoolReviewResult(poolPool([{
      run_id: "1620", status: "success", artifact: fullArtifact({ a: decision("success", "revalidated"), b: decision("success", "invalidated") }),
    }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(done).toMatchObject({ status: "published", counts: { total: 2, success: 2, failed: 0, pending: 0, skipped: 0, invalidated: 1 } });
    const empty = await readPoolReviewResult(poolPool([{
      run_id: "1620", status: "success", artifact: fullArtifact({}),
    }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(empty).toMatchObject({ status: "no_work", counts: { total: 0 }, run_id: "1620" });
  });

  it("全部来源失败是失败；运行结束却没有全池工件不能说「无待复核」", async () => {
    const failed = await readPoolReviewResult(poolPool([{
      run_id: "1620", status: "failed", artifact: fullArtifact({ a: decision("failed"), b: decision("failed") }),
    }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(failed).toMatchObject({ status: "failed", counts: { total: 2, failed: 2 } });
    const noArtifact = await readPoolReviewResult(poolPool([{ run_id: "1620", status: "success" }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(noArtifact).toMatchObject({ status: "unpublished", reason: "no_artifact", run_id: "1620", counts: null });
    expect(noArtifact.message).toContain("无待复核");
  });

  it("没有全池工件时按最近一次全池运行说在途/失败；没有运行就说还没有", async () => {
    const active = await readPoolReviewResult(poolPool([{ run_id: "1630", status: "running" }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(active).toMatchObject({ status: "pending", reason: "in_flight", run_id: "1630", counts: null, link: "/tasks?code=workbench_pool_review&run=1630" });
    const none = await readPoolReviewResult(poolPool([]).pool, { today: TODAY, day: OPEN_DAY });
    expect(none).toMatchObject({ status: "unpublished", reason: "no_run", counts: null, link: null });
    const closed = poolPool([]);
    expect(await readPoolReviewResult(closed.pool, { today: TODAY, day: { is_open: false, prev_open: "x" } }))
      .toMatchObject({ status: "unpublished", reason: "market_closed", counts: null });
    expect(closed.queries).toHaveLength(0);
  });

  it("错过计划时刻、已取消、计划待执行：写明各自原因，不并成失败或「无待复核」", async () => {
    const cases: Array<[string, Record<string, unknown>, string]> = [
      ["missed", { status: "failed", reason: "missed" }, `${TODAY} 的全池复核错过计划时刻（运行 #1631）`],
      ["cancelled", { status: "failed", reason: "cancelled" }, "最近一次全池复核已取消"],
      ["planned", { status: "pending", reason: "planned" }, "全池复核计划待执行"],
    ];
    for (const [status, expected, text] of cases) {
      const data = await readPoolReviewResult(poolPool([{ run_id: "1631", status }]).pool, { today: TODAY, day: OPEN_DAY });
      expect(data, status).toMatchObject({ ...expected, run_id: "1631", counts: null, link: "/tasks?code=workbench_pool_review&run=1631" });
      expect(data.message, status).toContain(text);
      expect(data.message, status).not.toMatch(/无待复核|已结束/);
    }
  });
});

// ---------------- 自选研究 ----------------

function watchRun(runId: string, status: string, itemId: string | null, trigger = "manual") {
  return {
    run_id: runId, status, trigger_kind: trigger,
    business_key: itemId ? `workbench_watch_research:${trigger}:${TODAY}:${itemId}:abc123` : null,
    // 服务端口径：带正文的分支才让这份报告可读；只按运行状态判定会误报「已发布」。
    report: {
      kind: "agent_branches",
      slots: {
        v1: { agent_id: "3", status: "success", output: { text: status === "failed" ? "" : "趋势仍在，回踩 MA20 可看。" } },
      },
    },
  };
}

/** 运行成功、分支输出为空（只有空串或用空清单），没有正文。 */
function emptyBodyRun(runId: string, itemId: string, status = "success") {
  return {
    run_id: runId, status, trigger_kind: "manual",
    business_key: `workbench_watch_research:manual:${TODAY}:${itemId}:abc123`,
    report: { kind: "agent_branches", slots: { v1: { agent_id: "3", status: "success", output: { text: "  ", instruments: [] } } } },
  };
}

function watchPool(list: unknown[], parent?: unknown, codes: Record<string, string> = {}) {
  return fakePool([
    ["x->>'kind' = 'agent_branches'", (params) => {
      expect(params).toEqual(["workbench_watch_research", TODAY, JSON.stringify([{ kind: "agent_branches" }])]);
      return rows(list);
    }],
    ["r.pipeline_protocol IS NULL AND r.scope_key = 'global'", (params) => {
      expect(params).toEqual(["workbench_watch_daily", TODAY]);
      return rows(parent ? [parent] : []);
    }],
    ["FROM workbench_watch_item WHERE id", (params) => rows(codes[String(params[0])] ? [{ instrument_code: codes[String(params[0])] }] : [])],
  ]);
}

describe("当日结果 · 自选研究", () => {
  it("按运行号去重计报告数，链接最新可读报告的原标的；不逐个标的翻历史", async () => {
    const { pool, queries } = watchPool(
      [watchRun("1730", "failed", "7"), watchRun("1725", "success", "7"), watchRun("1720", "success", "9", "cron"), watchRun("1710", "partial", "12")],
      undefined, { "7": "600519.SH" },
    );
    const data = await readWatchResearchResult(pool, { today: TODAY, day: OPEN_DAY });
    expect(data).toMatchObject({
      status: "partial", reason: null, run_id: "1725", run_status: "success",
      reports: { total: 4, success: 2, partial: 1, failed: 1, active: 0 },
      item_id: "7", instrument_code: "600519.SH",
      link: `/watch?item=7&date=${TODAY}&run=1725`,
    });
    // 只多一次标的解析，不按报告逐个查历史
    expect(queries.filter((item) => item.sql.includes("workbench_watch_item"))).toHaveLength(1);
    expect(queries[0]!.sql).toContain('d.code = $1 AND r.target_date = $2::date AND r.artifacts @> $3::jsonb');
    expect(writes(queries)).not.toMatch(/\b(INSERT|UPDATE|DELETE)\b/u);
  });

  it("全部成功是已发布；全部失败或在途按真实状态说", async () => {
    expect(await readWatchResearchResult(watchPool([watchRun("1725", "success", "7")], undefined, { "7": "600519.SH" }).pool, { today: TODAY, day: OPEN_DAY }))
      .toMatchObject({ status: "published", reports: { total: 1, success: 1 } });
    expect(await readWatchResearchResult(watchPool([watchRun("1725", "failed", "7")]).pool, { today: TODAY, day: OPEN_DAY }))
      .toMatchObject({ status: "failed", reason: "run_failed", link: null });
    // 在途的那次有正文、其余不再执行：进行中；给出该次运行便于核对进度
    expect(await readWatchResearchResult(watchPool([watchRun("1725", "running", "7")]).pool, { today: TODAY, day: OPEN_DAY }))
      .toMatchObject({ status: "pending", reason: "in_flight", link: `/watch?item=7&date=${TODAY}&run=1725` });
    // 没有正文的在途报告：进行中不编标的
    expect(await readWatchResearchResult(watchPool([emptyBodyRun("1726", "7", "running")]).pool, { today: TODAY, day: OPEN_DAY }))
      .toMatchObject({ status: "pending", reason: "in_flight", link: null });
  });

  it("键里解析不出标的时不编链接", async () => {
    const data = await readWatchResearchResult(watchPool([{ run_id: "1725", status: "success", business_key: null }]).pool, { today: TODAY, day: OPEN_DAY });
    expect(data).toMatchObject({ status: "unpublished", reason: "no_artifact", reports: { total: 1 }, item_id: null, instrument_code: null, link: null });
    expect(data.message).toContain("没有正文");
  });

  it("运行成功但分支没有正文：不算可读，不能标成已发布", async () => {
    const empty = await readWatchResearchResult(
      watchPool([emptyBodyRun("1731", "7")], undefined, { "7": "600519.SH" }).pool, { today: TODAY, day: OPEN_DAY },
    );
    expect(empty).toMatchObject({ status: "unpublished", reason: "no_artifact", run_id: "1731", run_status: "success", item_id: null, link: null });
    expect(empty.message).toContain("没有正文");
    // 有正文的与没有正文的混在一起：只算部分可用，不冒充完整发布
    const mixed = await readWatchResearchResult(
      watchPool([emptyBodyRun("1732", "8"), watchRun("1725", "success", "7")], undefined, { "7": "600519.SH" }).pool,
      { today: TODAY, day: OPEN_DAY },
    );
    expect(mixed).toMatchObject({ status: "partial", run_id: "1725", item_id: "7", reports: { total: 2, success: 2 } });
    expect(mixed.message).toContain("有正文 1");
    expect(mixed.message).toContain("正文为空 1");
    // 全部有正文才是已发布
    expect(await readWatchResearchResult(watchPool([watchRun("1725", "success", "7")], undefined, { "7": "600519.SH" }).pool, { today: TODAY, day: OPEN_DAY }))
      .toMatchObject({ status: "published", run_id: "1725" });
  });

  it("没有报告时只看旧链定时父任务：在途、失败、已执行无报告、没有运行分别说明", async () => {
    const cases: Array<[unknown, Record<string, unknown>]> = [
      [{ run_id: "1700", status: "running", trigger_kind: "cron" }, { status: "pending", reason: "in_flight", run_id: "1700" }],
      [{ run_id: "1700", status: "failed", trigger_kind: "cron" }, { status: "failed", reason: "run_failed", run_id: "1700" }],
      [{ run_id: "1700", status: "success", trigger_kind: "cron" }, { status: "unpublished", reason: "no_artifact", run_id: "1700" }],
    ];
    for (const [parent, expected] of cases) {
      const data = await readWatchResearchResult(watchPool([], parent).pool, { today: TODAY, day: OPEN_DAY });
      expect(data).toMatchObject({ ...expected, reports: null, item_id: null, link: `/tasks?code=workbench_watch_daily&run=1700` });
    }
    const none = await readWatchResearchResult(watchPool([]).pool, { today: TODAY, day: OPEN_DAY });
    expect(none).toMatchObject({ status: "unpublished", reason: "no_run", reports: null, link: null });
  });

  it("错过计划时刻、已取消、计划待执行：写明各自原因，不并成失败或无报告", async () => {
    const cases: Array<[string, Record<string, unknown>, string]> = [
      ["missed", { status: "failed", reason: "missed" }, `${TODAY} 的每日自选研究错过计划时刻（运行 #1701）`],
      ["cancelled", { status: "failed", reason: "cancelled" }, "最近一次每日自选研究已取消"],
      ["planned", { status: "pending", reason: "planned" }, "每日自选研究计划待执行"],
    ];
    for (const [status, expected, text] of cases) {
      const data = await readWatchResearchResult(watchPool([], { run_id: "1701", status, trigger_kind: "cron" }).pool, { today: TODAY, day: OPEN_DAY });
      expect(data, status).toMatchObject({ ...expected, run_id: "1701", reports: null, link: "/tasks?code=workbench_watch_daily&run=1701" });
      expect(data.message, status).toContain(text);
      expect(data.message, status).not.toMatch(/已执行|失败/);
    }
  });
});
