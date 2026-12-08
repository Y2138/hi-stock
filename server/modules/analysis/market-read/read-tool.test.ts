// 大盘指数日线链：回放零采集、只回数据库原值、失败不带事实、晚发布修订拒绝。

import { describe, expect, it } from "vitest";
import { readIndexDailyBarsTool, type IndexDailyBarFact, type IndexDailyBarsData } from "./read-tool.js";
import { createIndexDailyBarsReadTool } from "../../workbench/index-daily-bars-read.js";

const fact = (close: number): IndexDailyBarFact => ({
  code: "000001.SH", name: "上证指数", date: "2026-12-03", close,
  ma5: 3600, ma10: 3550, ma20: 3500, ma60: 3400, ref: "market_bar:000001.SH:2026-12-03",
});

const row = (payload: unknown, gaps: unknown[] = []) => ({
  metric_id: "1", run_id: "1603", branch_id: "agent:1", tool_name: "read_index_daily_bars",
  tool_version: "index-daily-bars@v1", algo_version: "index-structure-bars@v1", request_hash: "h",
  scope_key: "2026-12-03", as_of: "2026-12-03T07:00:00.000Z", available_at: "2026-12-03T07:00:00.000Z",
  data_kind: "historical_bar", source: "market_bar", data_version: "v1", attempt: 3, replayed: true,
  payload, gaps,
});

function runtime(overrides: Record<string, unknown> = {}) {
  const calls = { fetch: 0, record: 0, read: 0 };
  const base = {
    pool: {} as never,
    runId: "1603", branchId: "agent:1", attempt: 3, scopeKey: "2026-12-03",
    mode: "first" as const,
    anchorAt: "2026-12-03T07:00:00.000Z", cutoffAt: "2026-12-03T07:05:00.000Z",
    authorizedCodes: ["000001.SH", "000300.SH"], lookback: 20,
    readIndexBars: async () => {
      calls.fetch += 1;
      return {
        rows: [fact(3664.02)], gaps: [], source: "market_bar", dataVersion: "v1",
        asOf: "2026-12-03T07:00:00.000Z", availableAt: "2026-12-03T07:00:00.000Z",
      };
    },
    readEvidence: async () => {
      calls.read += 1;
      return null;
    },
    recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => {
      calls.record += 1;
      return row(input.payload, input.gaps);
    },
    ...overrides,
  };
  return { base, calls };
}

describe("大盘指数日线证据链", () => {
  it("首次取数：先精确键查证据再取数，落库成功后才返回数据库回读的载荷", async () => {
    const { base, calls } = runtime();
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(true);
    expect(calls.read).toBe(1);
    expect(calls.fetch).toBe(1);
    expect(calls.record).toBe(1);
    expect((outcome.payload as { rows: IndexDailyBarFact[] }).rows[0]!.ma5).toBe(3600);
  });

  it("重试命中原证据时原样回放：不取数、不重写", async () => {
    const { base, calls } = runtime({
      readEvidence: async () => {
        calls.read += 1;
        return row({ as_of: "2026-12-03T07:00:00.000Z", rows: [fact(9999)], gaps: ["缺 30m"] }, ["缺 30m"]);
      },
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(true);
    expect(calls.read).toBe(1);
    expect(calls.fetch).toBe(0);
    expect(calls.record).toBe(0);
    expect((outcome.payload as { rows: IndexDailyBarFact[] }).rows[0]!.close).toBe(9999);
  });

  it("回放读取失败立即停止：不按未命中取数", async () => {
    const { base, calls } = runtime({
      readEvidence: async () => { calls.read += 1; throw new Error("connection refused"); },
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("EVIDENCE_READ_FAILED");
    expect((outcome.payload as { message: string }).message).not.toContain("connection");
    expect(calls.fetch).toBe(0);
    expect(calls.record).toBe(0);
  });

  it("replay_only 精确键错配：不同代码请求不回放旧证据，也不重新取数", async () => {
    const saved = row({ rows: [fact(9999)], gaps: [] });
    const { base, calls } = runtime({
      mode: "replay_only",
      readEvidence: async (_db: unknown, input: { request: { codes: string[] } }) => {
        calls.read += 1;
        return input.request.codes.includes("000001.SH") ? saved : null;
      },
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000300.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("EVIDENCE_NOT_FOUND");
    expect(calls.fetch).toBe(0);
    expect(calls.record).toBe(0);
  });

  it("replay_only 无原证据报缺，不取数", async () => {
    const { base, calls } = runtime({ mode: "replay_only" });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("EVIDENCE_NOT_FOUND");
    expect(calls.fetch).toBe(0);
    expect(calls.record).toBe(0);
  });

  it("并发输家不泄漏本次载荷：只回数据库已提交的原值", async () => {
    const { base } = runtime({
      readIndexBars: async () => ({
        rows: [fact(4060)], gaps: [], source: "market_bar", dataVersion: "v1",
        asOf: "2026-12-03T07:00:00.000Z", availableAt: "2026-12-03T07:00:00.000Z",
      }),
      recordEvidence: async () => row({ rows: [fact(3999)] }),
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(true);
    expect((outcome.payload as { rows: IndexDailyBarFact[] }).rows[0]!.close).toBe(3999);
  });

  it("证据落库失败：不返回事实，错误码稳定且不含原始 message", async () => {
    const { base } = runtime({
      recordEvidence: async () => { throw Object.assign(new Error("duplicate key value violates unique constraint"), { code: "CROSS_SECTION_LATE" }); },
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("CROSS_SECTION_LATE");
    expect((outcome.payload as { message: string }).message).not.toContain("duplicate key");
    expect(outcome.payload).not.toHaveProperty("rows");
  });

  it("晚发布修订（可得时间晚于可信截止）被拒绝，模型拿不到该事实", async () => {
    const { base } = runtime({
      readIndexBars: async () => ({
        rows: [fact(3700)], gaps: [], source: "market_bar", dataVersion: "revision",
        asOf: "2026-12-01T07:00:00.000Z", availableAt: "2026-12-03T07:06:00.000Z",
      }),
      recordEvidence: async (_db: unknown, input: { payload: unknown; availableAt: Date; gaps: unknown[] }) => {
        if (new Date(input.availableAt).getTime() > new Date(base.cutoffAt).getTime()) {
          throw Object.assign(new Error("revision after cutoff"), { code: "CROSS_SECTION_LATE" });
        }
        return row(input.payload, input.gaps);
      },
    });
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["000001.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("CROSS_SECTION_LATE");
    expect(outcome.payload).not.toHaveProperty("rows");
  });

  it("不在授权范围的指数直接拒绝，不查证据也不取数", async () => {
    const { base, calls } = runtime();
    const outcome = await readIndexDailyBarsTool(base as never, { codes: ["600000.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("SCOPE_NOT_AUTHORIZED");
    expect(calls.read + calls.fetch).toBe(0);
  });
});

// 大盘指数日线的装配面：只用授权指数、复用 indexStructureBars 的取数与 MA、
// 未启用构造函数可注入依赖；replay_only 不读行情。

const anchorAt = "2026-12-03T07:00:00.000Z";
const cutoffAt = "2026-12-03T07:05:00.000Z";

const barRows = [
  { bar_date: "2026-11-27", open: 3630, high: 3645, low: 3625, close: 3640, prev_close: 3635, volume: 100, turnover: 80 },
  { bar_date: "2026-11-30", open: 3641, high: 3655, low: 3638, close: 3650, prev_close: 3640, volume: 110, turnover: 90 },
  { bar_date: "2026-12-01", open: 3651, high: 3660, low: 3648, close: 3655, prev_close: 3650, volume: 120, turnover: 100 },
  { bar_date: "2026-12-02", open: 3656, high: 3665, low: 3652, close: 3660, prev_close: 3655, volume: 130, turnover: 110 },
  { bar_date: "2026-12-03", open: 3661, high: 3670, low: 3658, close: 3664.02, prev_close: 3660, volume: 120, turnover: 90 },
];

function fakePool() {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  return {
    calls,
    query: async (sql: string, params: unknown[] = []) => {
      calls.push({ sql, params });
      if (/FROM market_trading_day/u.test(sql)) {
        return { rows: barRows.map((row) => ({ d: row.bar_date })).reverse() };
      }
      if (/FROM market_bar b JOIN market_instrument/u.test(sql)) {
        return { rows: params[0] === "000001.SH" ? barRows : [] };
      }
      return { rows: [] };
    },
  };
}

const evidenceRow = (payload: unknown, gaps: unknown[] = []) => ({
  metric_id: "1", run_id: "1603", branch_id: "agent:1", tool_name: "read_index_daily_bars",
  tool_version: "index-daily-bars@v1", algo_version: "index-structure-bars@v1", request_hash: "h",
  scope_key: "2026-12-03", as_of: anchorAt, available_at: cutoffAt, data_kind: "historical_bar",
  source: "market_bar", data_version: "v1", attempt: 3, replayed: false, payload, gaps,
});

const baseOptions = (overrides: Record<string, unknown> = {}) => ({
  pool: fakePool() as never,
  runId: "1603", branchId: "agent:1", attempt: 3, scopeKey: "2026-12-03",
  mode: "first" as const, anchorAt, cutoffAt, tradeDate: "2026-12-03", lookback: 5,
  readEvidence: async () => null,
  recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => evidenceRow(input.payload, input.gaps),
  ...overrides,
});

describe("大盘指数日线装配面", () => {
  it("默认适配器复用 indexStructureBars：只取授权指数，MA 不重算，缺的指数进 gaps", async () => {
    const options = baseOptions();
    const tool = createIndexDailyBarsReadTool(options as never);
    const outcome = await tool({ codes: ["000001.SH", "000300.SH"] });
    expect(outcome.ok).toBe(true);
    const payload = outcome.payload as { rows: Array<{ code: string; ma5: number | null }>; gaps: string[] };
    expect(payload.rows).toHaveLength(5);
    expect(payload.rows.at(-1)!.ma5).toBeCloseTo((3640 + 3650 + 3655 + 3660 + 3664.02) / 5, 4);
    expect(payload.gaps).toContain("000300.SH 日线缺失");
  });

  it("源 prev_close 为空时不把上一条可见日线当目标日前收", async () => {
    const bars = [
      { bar_date: "2026-11-30", open: 100, high: 102, low: 99, close: 101, prev_close: 99, volume: 10, turnover: 20 },
      // 12-01 开市但库中无 K 线；12-02 源 prev_close 为空
      { bar_date: "2026-12-02", open: 102, high: 104, low: 101, close: 103, prev_close: null, volume: 10, turnover: 20 },
    ];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        if (/FROM market_trading_day/u.test(sql)) {
          return { rows: [{ d: "2026-12-02" }, { d: "2026-12-01" }, { d: "2026-11-30" }] };
        }
        if (/FROM market_bar b JOIN market_instrument/u.test(sql)) {
          return { rows: params[0] === "000001.SH" ? bars : [] };
        }
        return { rows: [] };
      },
    };
    let captured: { rows?: Array<{ prev_close?: number | null }> } | null = null;
    const tool = createIndexDailyBarsReadTool({
      pool: pool as never, runId: "1", branchId: "agent:1", attempt: 1,
      scopeKey: "market:2026-12-02", mode: "first",
      anchorAt: "2026-12-02T07:00:00.000Z", cutoffAt: "2026-12-02T09:00:00.000Z",
      tradeDate: "2026-12-02", lookback: 5,
      readEvidence: async () => null,
      recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => {
        captured = input.payload as never;
        return evidenceRow(input.payload, input.gaps);
      },
    } as never);
    const outcome = await tool({ codes: ["000001.SH"] });
    expect(outcome.ok).toBe(true);
    expect(captured!.rows!.at(-1)!.prev_close).toBeNull();
  });

  it("默认适配器真的读全部授权指数：观察三指数有数据时不报缺", async () => {
    const obs = [
      { bar_date: "2026-12-02", open: 2800, high: 2810, low: 2790, close: 2805, prev_close: 2795, volume: 10, turnover: 20 },
      { bar_date: "2026-12-03", open: 2806, high: 2820, low: 2800, close: 2818, prev_close: 2805, volume: 11, turnover: 21 },
    ];
    const codesSeen: string[] = [];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        if (/FROM market_trading_day/u.test(sql)) return { rows: [{ d: "2026-12-03" }, { d: "2026-12-02" }] };
        if (/FROM market_bar b JOIN market_instrument/u.test(sql)) {
          codesSeen.push(String(params[0]));
          const code = String(params[0]);
          return { rows: ["000016.SH", "000905.SH", "399001.SZ"].includes(code) ? obs : barRows.slice(-2) };
        }
        return { rows: [] };
      },
    };
    let captured: { rows?: Array<{ code: string }>; gaps: string[] } | null = null;
    const tool = createIndexDailyBarsReadTool({
      pool: pool as never, runId: "1", branchId: "agent:1", attempt: 1,
      scopeKey: "market:2026-12-03", mode: "first",
      anchorAt, cutoffAt, tradeDate: "2026-12-03", lookback: 5,
      readEvidence: async () => null,
      recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => {
        captured = input.payload as never;
        return evidenceRow(input.payload, input.gaps);
      },
    } as never);
    const outcome = await tool({ codes: ["000001.SH", "000016.SH", "000905.SH", "399001.SZ"] });
    expect(outcome.ok).toBe(true);
    // 底层必须请求授权范围内的观察指数，而不是只读核心五指数
    expect(codesSeen).toEqual(expect.arrayContaining(["000016.SH", "000905.SH", "399001.SZ"]));
    expect(captured!.rows!.some((row) => row.code === "000016.SH")).toBe(true);
    expect(captured!.gaps).not.toContain("000016.SH 日线缺失");
  });

  it("源 prev_close 为空时用交易日历精确上一开市日收盘并标注来源，涨跌幅由服务端复算", async () => {
    const bars = [
      { bar_date: "2026-12-02", open: 100, high: 102, low: 99, close: 101, prev_close: 99, volume: 10, turnover: 20 },
      { bar_date: "2026-12-03", open: 102, high: 106, low: 101, close: 104.02, prev_close: null, volume: 12, turnover: 24 },
    ];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        if (/FROM market_trading_day/u.test(sql)) return { rows: [{ d: "2026-12-03" }, { d: "2026-12-02" }] };
        if (/FROM market_bar b JOIN market_instrument/u.test(sql)) {
          return { rows: params[0] === "000001.SH" ? bars : [] };
        }
        return { rows: [] };
      },
    };
    let captured: { rows?: Array<{ prev_close?: number | null; prev_close_source?: string | null; prev_close_date?: string | null; return_pct?: number | null }>; gaps: string[] } | null = null;
    const tool = createIndexDailyBarsReadTool({
      pool: pool as never, runId: "1", branchId: "agent:1", attempt: 1,
      scopeKey: "market:2026-12-03", mode: "first",
      anchorAt, cutoffAt, tradeDate: "2026-12-03", lookback: 5,
      readEvidence: async () => null,
      recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => {
        captured = input.payload as never;
        return evidenceRow(input.payload, input.gaps);
      },
    } as never);
    await tool({ codes: ["000001.SH"] });
    const target = captured!.rows!.at(-1)!;
    expect(target.prev_close).toBe(101);
    expect(target.prev_close_source).toBe("previous_open");
    expect(target.prev_close_date).toBe("2026-12-02");
    expect(target.return_pct).toBeCloseTo(2.99, 2);
    expect(captured!.gaps.some((gap) => gap.includes("前收缺失"))).toBe(false);
  });

  it("目标日行情在盘后截止之后才入库：明确报事后补数，不冒充当日可得", async () => {
    const bars = [
      { bar_date: "2026-12-03", open: 3600, high: 3620, low: 3590, close: 3618.69, prev_close: 3664.02, volume: 10, turnover: 20, fetched_at: "2026-12-03T08:30:00.000Z" },
      // 12-04 的数据是 12-05 中午才补录入库的
      { bar_date: "2026-12-04", open: 3618, high: 3625, low: 3600, close: 3605, prev_close: 3618.69, volume: 11, turnover: 21, fetched_at: "2026-12-05T04:38:50.856Z" },
    ];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        if (/FROM market_trading_day/u.test(sql)) return { rows: [{ d: "2026-12-04" }, { d: "2026-12-03" }] };
        if (/FROM market_bar b JOIN market_instrument/u.test(sql)) {
          return { rows: params[0] === "000001.SH" ? bars : [] };
        }
        return { rows: [] };
      },
    };
    let captured: { gaps: string[] } | null = null;
    const tool = createIndexDailyBarsReadTool({
      pool: pool as never, runId: "1", branchId: "agent:1", attempt: 1,
      scopeKey: "market:2026-12-04", mode: "first",
      anchorAt: "2026-12-04T07:00:00.000Z", cutoffAt: "2026-12-05T04:40:00.000Z",
      tradeDate: "2026-12-04", lookback: 5,
      readEvidence: async () => null,
      recordEvidence: async (_db: unknown, input: { payload: unknown; gaps: unknown[] }) => {
        captured = input.payload as never;
        return evidenceRow(input.payload, input.gaps);
      },
    } as never);
    await tool({ codes: ["000001.SH"] });
    expect(captured!.gaps.join()).toContain("QUOTE_BACKFILLED");
    expect(captured!.gaps.join()).toContain("2026-12-05T04:38:50.856Z");
  });

  it("证据参数带可信截止与历史日线类型，availableAt 以截止为上界", async () => {
    let recorded: Record<string, unknown> | null = null;
    const options = baseOptions({
      recordEvidence: async (_db: unknown, input: Record<string, unknown>) => {
        recorded = input;
        return evidenceRow(input.payload, input.gaps as unknown[]);
      },
    });
    const tool = createIndexDailyBarsReadTool(options as never);
    await tool({ codes: ["000001.SH"] });
    expect(recorded).not.toBeNull();
    expect((recorded as unknown as { dataKind: string }).dataKind).toBe("historical_bar");
    expect((recorded as unknown as { cutoffAt: Date }).cutoffAt.toISOString()).toBe(cutoffAt);
    expect((recorded as unknown as { availableAt: Date }).availableAt.toISOString()).toBe(cutoffAt);
    expect((recorded as unknown as { toolName: string }).toolName).toBe("read_index_daily_bars");
  });

  it("不在 FIVE_INDICES 的标的被装配面授权范围拒绝", async () => {
    const pool = fakePool();
    const tool = createIndexDailyBarsReadTool(baseOptions({ pool }) as never);
    const outcome = await tool({ codes: ["600000.SH"] });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("SCOPE_NOT_AUTHORIZED");
    expect(pool.calls).toHaveLength(0);
  });

  it("replay_only 命中证据时不触达行情池", async () => {
    const pool = fakePool();
    let fetched = 0;
    const tool = createIndexDailyBarsReadTool(baseOptions({
      pool,
      mode: "replay_only",
      readEvidence: async () => evidenceRow({ rows: [{ code: "000001.SH", close: 3664.02 }], gaps: [] }),
      readIndexBars: async () => { fetched += 1; return {} as IndexDailyBarsData; },
    }) as never);
    const outcome = await tool({ codes: ["000001.SH"] });
    expect(outcome.ok).toBe(true);
    expect(fetched).toBe(0);
    expect(pool.calls).toHaveLength(0);
  });
});
