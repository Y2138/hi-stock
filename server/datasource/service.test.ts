// G1108：历史补缺必须只插缺行、按目标日期裁剪、审计分清供应商/合格/新增/跳过。
// 全部离线：假通道返回宽窗口数据，假池模拟 market_bar 冲突与 market_fetch_run 审计。
import { describe, expect, it } from "vitest";
import {
  fetchAndStore,
  fetchMissingBars,
  storeBars,
  trimBarsToDates,
} from "./service.js";
import type { Bar, FetchRequest } from "./types.js";

const TARGET = "2026-12-04";
const TIMES = ["02:00", "02:30", "03:00", "03:30", "05:00", "05:30", "06:30", "07:00"];

function barsOf(date: string): Bar[] {
  return TIMES.map((clock, index) => ({
    date,
    time: `${date}T${clock}:00Z`,
    open: 3600 + index,
    high: 3610 + index,
    low: 3590 + index,
    close: 3600.5 + index,
    volume: 1000 + index,
  }));
}

interface FakeState {
  rows: Map<string, { close: number; channel: string; fetchedAt: string }>;
  audits: Array<Record<string, unknown>>;
  storeSql: string[];
  updateHits: number;
}

function fakeDb(state: FakeState) {
  const db = {
    query: async (rawSql: string, params: unknown[] = []) => {
      const sql = rawSql.replace(/\s+/g, " ").trim();
      if (sql.startsWith("INSERT INTO market_instrument")) return { rows: [] };
      if (sql.startsWith("SELECT id FROM market_instrument")) return { rows: [{ id: "42" }] };
      if (sql.includes("INSERT INTO market_bar")) {
        state.storeSql.push(sql);
        const dates = (params[3] as string[]) ?? [];
        const times = (params[4] as string[]) ?? [];
        const closes = ((params[8] as number[]) ?? []);
        const channels = params[2] as string;
        const insertOnly = sql.includes("DO NOTHING");
        let written = 0;
        dates.forEach((date, index) => {
          const key = `${date}|${times[index]}`;
          const exists = state.rows.has(key);
          if (insertOnly) {
            if (exists) return;
            state.rows.set(key, { close: closes[index]!, channel: channels, fetchedAt: "inserted-now" });
            written += 1;
            return;
          }
          if (exists) state.updateHits += 1;
          state.rows.set(key, { close: closes[index]!, channel: channels, fetchedAt: "rewritten-now" });
          written += 1;
        });
        return { rows: [{ rows_written: written }] };
      }
      if (sql.includes("INSERT INTO market_fetch_run")) {
        state.audits.push({ scope: JSON.parse(String(params[2])), rowsWritten: params[3] });
        return { rows: [{ id: "9" }] };
      }
      if (sql.includes("market_trading_day") && sql.includes("ANY($1::date[])")) {
        const dates = (params[0] as string[]) ?? [];
        return { rows: dates.map((date) => ({ trade_date: date, is_open: true })) };
      }
      return { rows: [] };
    },
  };
  return db as never;
}

function channelOf(bars: Bar[], calls: { n: number } = { n: 0 }) {
  return {
    name: "fake-hithink",
    supports: (_req: FetchRequest) => true,
    fetch: async (_req: FetchRequest) => { calls.n += 1; return bars; },
  };
}

function seed(state: FakeState, keys: string[]) {
  for (const key of keys) state.rows.set(key, { close: 1, channel: "old", fetchedAt: "old-fetch" });
}

describe("历史补缺：只插缺行、按目标日裁剪、审计可核", () => {
  it("目标日缺 8 段：新增 8 行，冲突走 DO NOTHING 不改已有行", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    const calls = { n: 0 };
    const out = await fetchMissingBars(
      fakeDb(state),
      { code: "000001.SH", freq: "30m", dates: [TARGET] },
      { channels: [channelOf(barsOf(TARGET), calls)] as never },
    );
    expect(calls.n).toBe(1);
    expect(out).toMatchObject({ vendorRows: 8, qualifiedRows: 8, rowsWritten: 8, insertedRows: 8, skippedExisting: 0 });
    expect(state.rows.size).toBe(8);
    // 写入语句必须是 DO NOTHING，且不得给已有行写值/来源/fetched_at
    expect(state.storeSql[0]).toMatch(/INSERT INTO market_bar[\s\S]*?ON CONFLICT \(instrument_id, freq, bar_date, bar_time\) DO NOTHING/u);
    expect(state.storeSql[0]).not.toContain("ON CONFLICT (instrument_id, freq, bar_date, bar_time) DO UPDATE");
    // 指标脏队列自己的 upsert 与行情写入无关，不能据此误判
    expect(state.storeSql[0]).toContain("INSERT INTO market_indicator_dirty");
    expect(state.audits[0]!.scope).toMatchObject({
      op: "missing_only", allowed_dates: [TARGET], vendor_rows: 8, qualified_rows: 8,
      inserted_rows: 8, skipped_existing: 0,
    });
  });

  it("供应商返回宽窗口：入库前裁剪到目标日，旧日期不被写入", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    const wide = ["2026-12-01", "2026-12-02", "2026-12-03", TARGET].flatMap((date) => barsOf(date));
    const out = await fetchMissingBars(
      fakeDb(state),
      { code: "000001.SH", freq: "30m", dates: [TARGET] },
      { channels: [channelOf(wide)] as never },
    );
    expect(out).toMatchObject({ vendorRows: 32, qualifiedRows: 8, insertedRows: 8, skippedExisting: 0 });
    expect([...state.rows.keys()].every((key) => key.startsWith(`${TARGET}|`))).toBe(true);
    expect(state.audits[0]!.scope).toMatchObject({ vendor_rows: 32, qualified_rows: 8, inserted_rows: 8 });
  });

  it("同日已有部分：只补缺的行，已有 3 行原样保留", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    // 已有前 3 段（含旧来源与旧获取时间）
    seed(state, TIMES.slice(0, 3).map((clock) => `${TARGET}|${TARGET}T${clock}:00Z`));
    const before = new Map(state.rows);
    const out = await fetchMissingBars(
      fakeDb(state),
      { code: "000001.SH", freq: "30m", dates: [TARGET] },
      { channels: [channelOf(barsOf(TARGET))] as never },
    );
    expect(out).toMatchObject({ insertedRows: 5, skippedExisting: 3, rowsWritten: 5 });
    for (const [key, value] of before) expect(state.rows.get(key)).toEqual(value);
    expect(state.updateHits).toBe(0);
  });

  it("冲突与重复执行：第二次新增 0、跳过 8，行数与来源不变", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    const db = fakeDb(state);
    const deps = { channels: [channelOf(barsOf(TARGET))] as never };
    await fetchMissingBars(db, { code: "000001.SH", freq: "30m", dates: [TARGET] }, deps);
    const snapshot = new Map(state.rows);
    const second = await fetchMissingBars(db, { code: "000001.SH", freq: "30m", dates: [TARGET] }, deps);
    expect(second).toMatchObject({ insertedRows: 0, skippedExisting: 8, rowsWritten: 0 });
    expect(state.rows).toEqual(snapshot);
    expect(state.audits[1]!.scope).toMatchObject({ inserted_rows: 0, skipped_existing: 8 });
  });

  it("正常增量语义不变：没有 insertOnly 时仍按原逻辑更新并记 fetched_at", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    seed(state, TIMES.map((clock) => `${TARGET}|${TARGET}T${clock}:00Z`));
    const out = await fetchAndStore(
      fakeDb(state),
      { code: "000001.SH", freq: "30m", start: TARGET, end: TARGET },
      { channels: [channelOf(barsOf(TARGET))] as never },
    );
    expect(out).toMatchObject({ rowsWritten: 8, insertedRows: 8, skippedExisting: 0 });
    expect(state.storeSql[0]).toContain("DO UPDATE SET");
    expect(state.storeSql[0]).toContain("fetched_at = now()");
    expect(state.updateHits).toBe(8);
  });

  it("storeBars 不伪造获取时间：插入语句不写 fetched_at 列，新增数由 RETURNING 统计", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    const written = await storeBars(fakeDb(state), "42", "30m", barsOf(TARGET), "fake-hithink", {
      markIndicator: false, insertOnly: true,
    });
    expect(written).toBe(8);
    const insert = state.storeSql[0]!;
    expect(insert).not.toMatch(/fetched_at\s*=\s*now\(\)/u);
    expect(insert).not.toContain("(instrument_id, freq, bar_date, bar_time, open, high, low, close, volume, turnover, adjustment, volume_unit, channel, fetched_at)");
    expect(state.rows.get(`${TARGET}|${TARGET}T02:00:00Z`)!.fetchedAt).toBe("inserted-now");
  });

  it("日线补缺也走同一套裁剪与仅插语义", async () => {
    const state: FakeState = { rows: new Map(), audits: [], storeSql: [], updateHits: 0 };
    seed(state, [`${TARGET}|${TARGET}T00:00:00Z`]);
    const out = await fetchMissingBars(
      fakeDb(state),
      { code: "000001.SH", freq: "day", dates: [TARGET] },
      { channels: [channelOf([{ date: TARGET, open: 1, high: 2, low: 0.5, close: 1.5, volume: 10 }])] as never },
    );
    expect(out).toMatchObject({ vendorRows: 1, qualifiedRows: 1, insertedRows: 0, skippedExisting: 1 });
    expect(state.rows.get(`${TARGET}|${TARGET}T00:00:00Z`)!.fetchedAt).toBe("old-fetch");
  });

  it("裁剪只保留目标日期；同一日的多个分时点全部保留", () => {
    const bars = [...barsOf("2026-12-03"), ...barsOf(TARGET)];
    const trimmed = trimBarsToDates(bars, [TARGET]);
    expect(trimmed).toHaveLength(8);
    expect(new Set(trimmed.map((bar) => bar.date))).toEqual(new Set([TARGET]));
  });

  it("没有合法目标日期时拒绝，不发起采集", async () => {
    const calls = { n: 0 };
    await expect(fetchMissingBars(
      fakeDb({ rows: new Map(), audits: [], storeSql: [], updateHits: 0 }),
      { code: "000001.SH", freq: "30m", dates: ["2026/12/04", ""] },
      { channels: [channelOf([], calls)] as never },
    )).rejects.toThrow(/目标日期/u);
    expect(calls.n).toBe(0);
  });
});
