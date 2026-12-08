// H1 首页「今日关注板块」读面契约（离线，假池）：只按日历找上一开市日、只认适用今天的盘后结果、
// 空名单/部分成功/未发布/失败/在途/缺日历互不混淆、未知计数不填零、只读（无写 SQL）。
// 样本形态取自正式旧板块运行 #1540（2026-11-30 产出、适用 2026-12-01），数值为改写后的合成数据。
import { beforeEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";

const detailMock = vi.hoisted(() => vi.fn());
vi.mock("../analysis/api-service.js", () => ({
  analysisRunDetail: detailMock,
}));

const { readSectorToday } = await import("./home-sector-today.js");
const { ANALYSIS_EVIDENCE_SCHEMA } = await import("../analysis/types.js");

const TODAY = "2026-12-01";
const PREV = "2026-11-30";
const OPEN_DAY = { is_open: true, prev_open: PREV };

type SlotStatus = "success" | "failed" | "running" | "queued";

function output(boards: string[], codes: string[]) {
  return {
    sectors: boards.map((name) => ({ board_code: `${name}.TI`, board_name: name, reason: "r", evidence: [], counter_evidence: [], invalidation: "" })),
    instruments: codes.map((code) => ({ code, name: code, sector_code: `${boards[0]}.TI`, reason: "r", evidence: [], invalidation: "i", close: 10 })),
    empty_list: codes.length === 0, gaps: [], dropped: [], pool_results: [], no_fund_flow: true,
  };
}

function artifact(slots: Array<[string, SlotStatus, ReturnType<typeof output> | null]>) {
  return {
    kind: "agent_branches", business_key: "workbench_sector_analysis:2026-11-30:abc",
    slots: Object.fromEntries(slots.map(([id, status, out]) => [id, {
      agent_id: id, agent_version_id: `v${id}`, version_no: 2, status, attempts: 1, output: out, error: null,
      updated_at: "2026-11-30T09:55:00.000Z",
    }])),
  };
}

/** 六个分支全部成功：形态同 #1540（重复板块与重复标的要被去重）。 */
const FULL = artifact([
  ["2", "success", output(["银行", "煤炭开采加工", "白酒"], ["601166.SH", "601898.SH"])],
  ["3", "success", output(["白色家电", "白酒"], ["000333.SZ", "600519.SH"])],
  ["4", "success", output(["半导体设备", "集成电路封测", "半导体材料"], ["002371.SZ", "600584.SH"])],
  ["5", "success", output(["集成电路封测", "机床工具", "半导体设备", "机器人"], ["600584.SH", "000837.SZ"])],
  ["6", "success", output(["白酒", "白色家电"], ["600519.SH", "000651.SZ"])],
  ["7", "success", output(["半导体设备", "集成电路封测", "半导体", "机器人", "机床工具"], ["002371.SZ", "600584.SH"])],
]);

interface RunOverrides {
  run_id?: string; status?: string; session_phase?: string | null; trigger_kind?: string;
  pipeline_protocol?: string | null; published?: boolean; index_for_date?: string | null;
  facts_for_date?: string | null; has_frozen_facts?: boolean; finished_at?: string | null;
}

function scheduledRun(overrides: RunOverrides = {}) {
  return {
    run_id: "1540", status: "success", session_phase: null, trigger_kind: "cron", pipeline_protocol: null,
    formal: false, finished_at: "2026-11-30T09:56:00.000Z", index_for_date: null,
    facts_for_date: TODAY, has_frozen_facts: true, published: false, ...overrides,
  };
}

interface Options {
  day?: { is_open: boolean | null; prev_open: string | null };
  runs?: ReturnType<typeof scheduledRun>[];
  artifacts?: Record<string, unknown>;
  runsFail?: boolean;
}

function fakePool(options: Options = {}) {
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    queries.push({ sql, params });
    if (sql.includes("FROM market_trading_day")) return { rows: [options.day ?? OPEN_DAY], rowCount: 1 };
    if (sql.includes("i.domain = 'sector'")) {
      if (options.runsFail) throw new Error("connect ECONNREFUSED 127.0.0.1:5432");
      return { rows: options.runs ?? [], rowCount: (options.runs ?? []).length };
    }
    if (sql.includes("jsonb_array_elements(CASE WHEN jsonb_typeof(r.artifacts)")) {
      const artifact = options.artifacts?.[String(params[0])];
      return { rows: artifact ? [{ artifact }] : [], rowCount: artifact ? 1 : 0 };
    }
    throw new Error(`unexpected query: ${sql.slice(0, 80)}`);
  };
  const pool = { query } as unknown as pg.Pool;
  // 日历事实由 briefing 读一次后传入；这里的假池只在误发日历查询时兜底，用例会断言它不出现。
  return { pool, queries, read: (day = options.day ?? OPEN_DAY) => readSectorToday(pool, { today: TODAY, day }) };
}

beforeEach(() => detailMock.mockReset());

describe("今日关注板块 · 定位适用结果", () => {
  it("12-01 读到 11-30 产出的 #1540：计数、前三板块、深链与适用日来源", async () => {
    const { read, queries } = fakePool({ runs: [scheduledRun()], artifacts: { "1540": FULL } });
    const data = await read();
    expect(data).toMatchObject({
      status: "published", reason: null, target_date: TODAY, produced_date: PREV,
      run_id: "1540", run_status: "success", trigger_kind: "cron", formal: null,
      for_date: TODAY, for_date_source: "recorded", protocol: "legacy",
      branches_total: 6, branches_done: 6, candidates: 8,
      boards: [
        { board_code: "银行.TI", name: "银行" },
        { board_code: "煤炭开采加工.TI", name: "煤炭开采加工" },
        { board_code: "白酒.TI", name: "白酒" },
      ],
      link: `/sectors?date=${PREV}&run=1540`,
      later_failure: null,
    });
    // 只读：日历由 briefing 读一次传入，这里只有一次运行目录、一次分支工件；没有写 SQL，也不读快照或证据。
    expect(queries.map((item) => item.sql.includes("i.domain = 'sector'") ? "runs" : "artifact")).toEqual(["runs", "artifact"]);
    expect(queries[0]!.params).toEqual(["workbench_sector_analysis", PREV]);
    const all = queries.map((item) => item.sql).join("\n");
    expect(all).not.toMatch(/\b(INSERT|UPDATE|DELETE)\b/u);
    expect(all).not.toMatch(/analysis_snapshot|agent_tool_evidence/iu);
  });

  it("缺日历：交易日未确认，不按工作日推测，也不去翻运行", async () => {
    for (const day of [{ is_open: null, prev_open: PREV }, { is_open: true, prev_open: null }]) {
      const { read, queries } = fakePool({ day: day as never, runs: [scheduledRun()], artifacts: { "1540": FULL } });
      const data = await read();
      expect(data).toMatchObject({ status: "unpublished", reason: "calendar_unconfirmed", run_id: null, candidates: null, link: null });
      expect(data.message).toContain("交易日未确认");
      // 日历没确认就不去翻运行
      expect(queries).toHaveLength(0);
    }
    // 日历本身读失败：交给区块级错误处理，不伪造空态
    await expect(fakePool({ day: null as never }).read(null)).rejects.toThrow("CALENDAR_UNAVAILABLE");
  });

  it("休市：没有当日适用结果，不用上一批顶替", async () => {
    const { read, queries } = fakePool({ day: { is_open: false, prev_open: PREV }, runs: [scheduledRun()], artifacts: { "1540": FULL } });
    const data = await read();
    expect(data).toMatchObject({ status: "unpublished", reason: "market_closed", produced_date: null, branches_done: null, candidates: null });
    expect(queries).toHaveLength(0);
  });

  it("上一开市日没有适用今天的运行：未发布，计数保持未知", async () => {
    const { read, queries } = fakePool({ runs: [] });
    const data = await read();
    expect(data).toMatchObject({ status: "unpublished", reason: "no_run", produced_date: PREV });
    expect(queries).toHaveLength(1);
    expect(data).toMatchObject({ branches_total: null, branches_done: null, candidates: null, boards: [] });
    expect(data.message).toContain(PREV);
    // 不用减一天：周末/节后由日历给出上一开市日
    const holiday = fakePool({ day: { is_open: true, prev_open: "2026-09-30" }, runs: [] });
    await holiday.read();
    expect(holiday.queries[0]!.params[1]).toBe("2026-09-30");
  });

  it("适用日对不上的运行不选：为别的交易日准备的结论不当今日关注", async () => {
    const { read, queries } = fakePool({ runs: [scheduledRun({ facts_for_date: "2026-12-02" })], artifacts: { "1540": FULL } });
    const data = await read();
    expect(data.status).toBe("unpublished");
    expect(data.reason).toBe("no_run");
    // 适用日对不上：不去读它的分支工件
    expect(queries).toHaveLength(1);
  });

  it("今天盘中或今天产出的板块运行不算「为今天准备的盘后结论」", async () => {
    const today = fakePool({ runs: [scheduledRun({ run_id: "1700", session_phase: "intraday", facts_for_date: TODAY })] });
    // 目录查询只按上一开市日产出过滤，今天的运行不会进来；这里再核时段过滤本身
    expect((await today.read()).reason).toBe("no_run");
    const phase = fakePool({ runs: [
      scheduledRun({ run_id: "1699", session_phase: "intraday", facts_for_date: TODAY }),
      scheduledRun({ run_id: "1540" }),
    ], artifacts: { "1540": FULL } });
    expect((await phase.read()).run_id).toBe("1540");
    const preopen = fakePool({ runs: [scheduledRun({ session_phase: "preopen" })], artifacts: { "1540": FULL } });
    expect((await preopen.read()).reason).toBe("no_run");
  });

  it("旧结果没记适用日：带冻结协议才按日历推出并标来源；没有冻结快照的旧手工运行不选", async () => {
    const derived = fakePool({
      runs: [scheduledRun({ facts_for_date: null })], artifacts: { "1540": FULL },
    });
    expect(await derived.read()).toMatchObject({
      run_id: "1540", for_date: TODAY, for_date_source: "calendar", status: "published",
    });
    const unproven = fakePool({
      runs: [scheduledRun({ facts_for_date: null, has_frozen_facts: false, trigger_kind: "manual" })], artifacts: { "1540": FULL },
    });
    expect((await unproven.read()).reason).toBe("no_run");
  });
});

describe("今日关注板块 · 业务状态不混淆", () => {
  it("已发布的空名单：全部分支完成且零候选才是无候选", async () => {
    const empty = artifact([["2", "success", output([], [])], ["3", "success", output(["白酒"], [])]]);
    const { read } = fakePool({ runs: [scheduledRun({ status: "success" })], artifacts: { "1540": empty } });
    const data = await read();
    expect(data).toMatchObject({ status: "no_candidates", branches_total: 2, branches_done: 2, candidates: 0 });
    expect(data.boards).toEqual([{ board_code: "白酒.TI", name: "白酒" }]);
    expect(data.link).toBe(`/sectors?date=${PREV}&run=1540`);
  });

  it("部分分支完成且有候选：部分成功，候选只按已完成分支去重", async () => {
    const partial = artifact([
      ["2", "success", output(["银行"], ["601166.SH"])],
      ["3", "failed", null],
      ["4", "success", output(["白酒"], ["600519.SH", "601166.SH"])],
      ["5", "running", output(["白酒"], ["000001.SZ"])],
      ["6", "success", null],
    ]);
    const { read } = fakePool({ runs: [scheduledRun({ status: "partial" })], artifacts: { "1540": partial } });
    const data = await read();
    expect(data).toMatchObject({ status: "partial", branches_total: 5, branches_done: 2, candidates: 2, run_status: "partial" });
    expect(data.message).toContain("部分成功");
    // 在途分支的草稿不算结论
    expect(data.candidates).toBe(2);
  });

  it("部分分支完成且零候选：不得称全批无候选", async () => {
    const partial = artifact([["2", "success", output(["银行"], [])], ["3", "failed", null]]);
    const { read } = fakePool({ runs: [scheduledRun({ status: "partial" })], artifacts: { "1540": partial } });
    const data = await read();
    expect(data.status).toBe("partial");
    expect(data).toMatchObject({ branches_done: 1, branches_total: 2, candidates: 0 });
    expect(data.message).toContain("未完成分支可能还有结论");
  });

  it("较晚失败不顶掉可读报告，只附任务链接", async () => {
    const { read } = fakePool({
      runs: [
        scheduledRun({ run_id: "1555", status: "failed", finished_at: "2026-11-30 18:20:00+08" }),
        scheduledRun({ run_id: "1540" }),
      ],
      artifacts: { "1540": FULL },
    });
    const data = await read();
    expect(data).toMatchObject({ status: "published", run_id: "1540", candidates: 8 });
    expect(data.later_failure).toEqual({
      run_id: "1555", status: "failed", finished_at: "2026-11-30T10:20:00.000Z",
      link: "/tasks?code=workbench_sector_analysis&run=1555",
    });
  });

  it("只有失败运行：失败态指向该次运行，不给伪造计数", async () => {
    const { read, queries } = fakePool({ runs: [scheduledRun({ run_id: "1600", status: "failed" })] });
    const data = await read();
    expect(data).toMatchObject({
      status: "failed", reason: "run_failed", run_id: "1600", branches_total: null, branches_done: null,
      candidates: null, link: "/tasks?code=workbench_sector_analysis&run=1600",
    });
    expect(data.message).toContain("1600");
    // 失败运行没有可读分支，不去读它的工件
    expect(queries).toHaveLength(1);
  });

  it("运行在途：待产出，不算失败也不算未发布", async () => {
    for (const status of ["queued", "running", "committing", "acquiring"]) {
      const { read } = fakePool({ runs: [scheduledRun({ run_id: "1610", status, finished_at: null })] });
      const data = await read();
      expect(data.status, status).toBe("pending");
      expect(data.reason, status).toBe("in_flight");
      expect(data.candidates, status).toBeNull();
    }
  });

  it("错过计划时刻、已取消、计划待执行：各说各的原因，不说成「已结束」或「失败」", async () => {
    const cases: Array<[string, Record<string, unknown>, string]> = [
      ["missed", { status: "failed", reason: "missed" }, "未执行"],
      ["cancelled", { status: "failed", reason: "cancelled" }, "已取消"],
      ["planned", { status: "pending", reason: "planned" }, "计划待执行"],
    ];
    for (const [status, expected, text] of cases) {
      const { read, queries } = fakePool({ runs: [scheduledRun({ run_id: "1638", status })] });
      const data = await read();
      expect(data, status).toMatchObject({
        ...expected, run_id: "1638", run_status: status, branches_total: null, branches_done: null, candidates: null,
        boards: [], link: "/tasks?code=workbench_sector_analysis&run=1638",
      });
      expect(data.message, status).toContain(text);
      expect(data.message, status).not.toMatch(/已结束|失败/);
      // 没有可读分支可取，不去读工件
      expect(queries, status).toHaveLength(1);
    }
    // 较晚错过的运行不顶掉更早的可读批次，也不当成「更晚失败」提示
    const earlier = fakePool({
      runs: [scheduledRun({ run_id: "1638", status: "missed" }), scheduledRun({ run_id: "1540" })],
      artifacts: { "1540": FULL },
    });
    expect(await earlier.read()).toMatchObject({ run_id: "1540", status: "published", later_failure: null });
  });

  it("运行结束但没有可读分支（空壳或新链未发布）：说明未发布，并回退到更早的可读批次", async () => {
    const shell = fakePool({ runs: [scheduledRun({ run_id: "1560", status: "success" })], artifacts: {} });
    const data = await shell.read();
    expect(data).toMatchObject({ status: "unpublished", reason: "unreadable", run_id: "1560" });
    // 新链运行任务成功但没进发布目录：不算已发布，不挡住更早的旧链可读批次
    const unpublishedNewer = fakePool({
      runs: [
        scheduledRun({ run_id: "1561", pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, published: false }),
        scheduledRun({ run_id: "1540" }),
      ],
      artifacts: { "1540": FULL },
    });
    expect(await unpublishedNewer.read()).toMatchObject({ run_id: "1540", status: "published" });
    expect(detailMock).not.toHaveBeenCalled();
  });

  it("目录查询失败：抛给区块级处理，不伪造空态", async () => {
    const { read } = fakePool({ runsFail: true });
    await expect(read()).rejects.toThrow("ECONNREFUSED");
  });
});

describe("今日关注板块 · 统一流水线结果", () => {
  const branches = (overrides: Array<Partial<{ status: string; completed: boolean; boards: unknown[]; candidates: unknown[] }>>) =>
    overrides.map((item, index) => ({
      branch_id: `b${index}`, agent_id: String(index + 2), agent_name: null, version_no: 2,
      status: item.status ?? "success", completed: item.completed ?? true,
      boards: item.boards ?? [], candidates: item.candidates ?? [],
    }));

  it("按原号取发布目录与已接受分支：只数完成且成功的分支", async () => {
    detailMock.mockResolvedValue({
      branches: branches([
        { boards: [{ board_code: "881155.TI", name: "银行" }], candidates: [{ instrument_code: "601166.SH" }] },
        { status: "failed", completed: false, boards: [{ board_code: "881131.TI", name: "白色家电" }], candidates: [{ instrument_code: "000333.SZ" }] },
        { boards: [{ board_code: "881273.TI", name: "白酒" }, { board_code: "881155.TI", name: "银行" }], candidates: [{ instrument_code: "600519.SH" }, { instrument_code: "601166.SH" }] },
      ]),
    });
    const { read, queries } = fakePool({
      runs: [scheduledRun({ run_id: "1700", pipeline_protocol: ANALYSIS_EVIDENCE_SCHEMA, published: true, formal: false, trigger_kind: "manual", session_phase: "postclose", index_for_date: TODAY, facts_for_date: null })],
    });
    const data = await read();
    // 按原号读新链运行详情，不回落到别的运行
    expect(detailMock).toHaveBeenCalledTimes(1);
    expect(detailMock.mock.calls[0]!.slice(1)).toEqual(["sector", "1700"]);
    expect(data).toMatchObject({
      status: "partial", protocol: "evidence", run_id: "1700", formal: false, trigger_kind: "manual",
      for_date: TODAY, for_date_source: "recorded", branches_total: 3, branches_done: 2, candidates: 2,
      boards: [{ board_code: "881155.TI", name: "银行" }, { board_code: "881273.TI", name: "白酒" }],
      link: `/sectors?date=${PREV}&run=1700`,
    });
    // 新链不另读旧分支工件
    expect(queries).toHaveLength(1);
  });

  it("新链正式版按运行记录标正式；板块缺名称时显示原码", async () => {
    detailMock.mockResolvedValue({
      branches: branches([{ boards: [{ board_code: "881155.TI", name: null }], candidates: [] }]),
    });
    const { read } = fakePool({
      runs: [scheduledRun({ run_id: "1701", pipeline_protocol: "analysis_pipeline.v1", published: true, formal: true })],
    });
    const data = await read();
    expect(data).toMatchObject({
      status: "no_candidates", protocol: "pipeline", formal: true,
      boards: [{ board_code: "881155.TI", name: "881155.TI" }], candidates: 0,
    });
  });
});
