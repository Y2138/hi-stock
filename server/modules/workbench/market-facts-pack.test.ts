// 事实包按运行冻结：重试回读同一份、晚到数据不覆盖、并发首冻只写一份。
import { describe, expect, it, vi } from "vitest";
import {
  FACTS_PACK_KIND, collectPackRefs, factsPackDigest, summarizeFactsPackForRead,
  type MarketFactsPack,
} from "./market-facts-pack.js";

const fact = {
  code: "000001.SH", name: "上证指数", open: 3644.2, high: 3667.18, low: 3640.41,
  close: 3653.22, prev_close: 3674.49, return_pct: -0.58, ref: "market_bar:000001.SH:2026-12-01",
};

function draft(close = 3653.22) {
  return {
    captured_at: "2026-12-01T15:10:00.000Z",
    cutoff_at: "2026-12-01T15:10:00.000Z",
    facts: [{ ...fact, close }],
    intraday: [{
      code: "000001.SH", name: "上证指数", freq: "30m",
      points: [{ time: "2026-12-01 10:00", open: 3644.2, high: 3660.9, low: 3640.4, close: 3653.4,
        volume: 18402232100, turnover: 316590194688, ref: "market_bar:000001.SH:2026-12-01" }],
    }],
    history: [[{ ...fact, date: "2026-12-01", volume: 1, turnover: 2, ma5: 1, ma10: 1, ma20: 1, ma60: 1 }]],
    breadth: {
      date: "2026-12-01", advancers: 1532, decliners: 3905, flat: 136, comparable: 5573, missing: 0,
      median_return_pct: -1.1, up_over_3pct: 323, down_over_3pct: 1198, note: "母集 5573 只",
    },
    structure: {
      date: "2026-12-01", datasets: [{ dataset: "limit_up", status: "success", rows: 42 }],
      limit_up: 42, limit_down: 18, limit_break: 37, ladder: { two_board: 8 }, note: "成功回执",
    },
    sectors: [{ code: "881155.TI", name: "银行", type: "industry" as const, ret_1d: 0.4, rel_1d: 0.9,
      advance_ratio: 0.7, coverage: "evaluable", open: 1, high: 2, low: 1, close: 2, volume: 3, turnover: 4,
      ref: "sector:881155.TI:2026-12-01" }],
    missing: [] as string[],
  };
}

const packOf = (close?: number): MarketFactsPack => {
  const d = draft(close);
  return {
    kind: FACTS_PACK_KIND, schema: "market_facts_pack.v1",
    ...d,
    refs: collectPackRefs(d),
    coverage: {
      facts: d.facts.length,
      intraday_points: d.intraday.reduce((total, segment) => total + segment.points.length, 0),
      history_bars: d.history.reduce((total, bars) => total + bars.length, 0),
      sectors: d.sectors.length,
    },
    digest: factsPackDigest(d),
  };
};

// 事务层用假实现：只模拟 job_run 的 artifacts 读取、行锁与追加
const artifactsState: { artifacts: unknown[] } = { artifacts: [] };
// 行锁语义用串行队列模拟：真实库靠 SELECT … FOR UPDATE 串行化，假库只能排队
let lockQueue: Promise<unknown> = Promise.resolve();
const withRowLock = <T>(fn: () => Promise<T>): Promise<T> => {
  const run = lockQueue.then(fn, fn);
  lockQueue = run.catch(() => undefined);
  return run;
};
const fakeClient = {
  query: async (sql: string, params?: unknown[]) => {
    if (sql.includes("SELECT artifacts")) return { rows: [{ artifacts: artifactsState.artifacts }] };
    if (sql.includes("UPDATE job_run")) {
      // 参数是 JSON 字符串（jsonb 追加），按解析后的数组追加
      const appended = JSON.parse(String(params?.[1] ?? "[]")) as unknown[];
      artifactsState.artifacts = [...artifactsState.artifacts, ...appended];
      return { rows: [] };
    }
    throw new Error(`未预期的查询：${sql.slice(0, 40)}`);
  },
};
vi.mock("../../db/transaction.js", () => ({
  inServiceTransaction: async (_db: unknown, fn: (client: unknown) => Promise<unknown>) =>
    withRowLock(() => fn(fakeClient)),
}));

describe("事实包冻结与回读", () => {
  it("摘要覆盖整包：广度/结构/板块变了哈希就变", () => {
    const a = packOf(3653.22);
    const b = packOf(3653.23);
    expect(a.digest).not.toBe(b.digest);
    const moved = packOf();
    moved.sectors = [{ ...moved.sectors[0]!, ret_1d: 9.9 }];
    expect(factsPackDigest({ ...moved })).not.toBe(a.digest);
  });

  it("短引用来自 facts/日线/分时/板块，去重后可直接回查", () => {
    const pack = packOf();
    expect(pack.refs).toContain("market_bar:000001.SH:2026-12-01");
    expect(pack.refs).toContain("sector:881155.TI:2026-12-01");
    expect(new Set(pack.refs).size).toBe(pack.refs.length);
  });

  it("冻结后回读到同一份，晚到数据不覆盖", async () => {
    artifactsState.artifacts = [];
    const { freezeFactsPack } = await import("./market-facts-pack.js");
    const first = await freezeFactsPack({} as never, "1", packOf());
    // 第二次冻结带晚到的不同收盘价：必须拿回第一份，库里也只有一份
    const second = await freezeFactsPack({} as never, "1", packOf(3600));
    expect(second.digest).toBe(first.digest);
    expect(second.facts[0]!.close).toBe(3653.22);
    expect(artifactsState.artifacts).toHaveLength(1);
  });

  it("并发首冻只写一份", async () => {
    artifactsState.artifacts = [];
    const { freezeFactsPack } = await import("./market-facts-pack.js");
    const results = await Promise.all([
      freezeFactsPack({} as never, "1", packOf()),
      freezeFactsPack({} as never, "1", packOf(3600)),
    ]);
    expect(artifactsState.artifacts).toHaveLength(1);
    expect(results[0]!.digest).toBe(results[1]!.digest);
  });

  it("读接口只给摘要，不重复透出整包", () => {
    const summarized = summarizeFactsPackForRead([
      packOf(),
      { kind: "expectation", status: "ok" },
    ]) as Array<Record<string, unknown>>;
    expect(summarized).toHaveLength(2);
    expect(summarized[0]!.frozen).toBe(true);
    expect(summarized[0]!.digest).toBe(packOf().digest);
    // 整包字段不外露
    expect(summarized[0]!.sectors).toBeUndefined();
    expect(summarized[0]!.facts).toBeUndefined();
    // 其它工件原样保留
    expect(summarized[1]).toEqual({ kind: "expectation", status: "ok" });
  });

  it("没有事实包的旧运行返回 null，不补造", async () => {
    const { readFactsPack } = await import("./market-facts-pack.js");
    const empty = { query: async () => ({ rows: [{ artifacts: [{ kind: "expectation" }] }] }) };
    expect(await readFactsPack(empty as never, "1")).toBeNull();
    const noRow = { query: async () => ({ rows: [] }) };
    expect(await readFactsPack(noRow as never, "1")).toBeNull();
  });
});
