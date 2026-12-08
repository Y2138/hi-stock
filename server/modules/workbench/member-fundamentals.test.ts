// 按需补采：已有不出网、越权拒绝、历史日不补采、只读只查不补、
// 当前研究按"现在"回读（新记录不被自己的冻结截止挡住），历史回放晚入库记录不穿透。
import { describe, expect, it, vi } from "vitest";

// 补采要联网：只验证读写口径，把供应商调用换成"落库即由连接侧写出一份新记录"
const vendor = vi.hoisted(() => ({ failActions: false, calls: [] as string[] }));
vi.mock("../../datasource/service.js", () => ({
  fetchFinancialAndStore: async () => { vendor.calls.push("financial"); return { rowsWritten: 2 }; },
  fetchFundamentalHistoryAndStore: async () => { vendor.calls.push("history"); return { rowsWritten: 8 }; },
  storeCorporateActions: async (_db: unknown, _code: string, actions: unknown[]) => {
    vendor.calls.push("store_actions");
    return Array.isArray(actions) ? actions.length : 0;
  },
}));
vi.mock("../../datasource/hithink.js", () => ({
  fetchCorporateActions: async () => {
    vendor.calls.push("actions");
    if (vendor.failActions) throw new Error("扶摇业务错误: code=3002 message=No adjustment events");
    return [];
  },
}));

const { ensureMemberFundamentals, MEMBER_FACTS_LIMIT } = await import(
  "./member-fundamentals.js"
);

type Row = Record<string, unknown>;

class FakeDb {
  queries: Array<{ sql: string; params: unknown[] }> = [];
  connects = 0;
  constructor(public rows: { valuation?: Row[]; fundamental?: Row[]; dividends?: Row[]; name?: unknown[] }) {}
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.queries.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
    const cutoff = typeof params[2] === "string" ? params[2] : null;
    const byCutoff = (rows: Row[] | undefined): Row[] => {
      const list = rows ?? [];
      if (!cutoff) return list;
      return list.filter((row) => typeof row.created_at !== "string" || row.created_at <= cutoff);
    };
    if (sql.includes("FROM valuation_snapshot")) return { rows: byCutoff(this.rows.valuation) };
    if (sql.includes("FROM fundamental_snapshot")) return { rows: byCutoff(this.rows.fundamental) };
    if (sql.includes("FROM market_corporate_action")) return { rows: byCutoff(this.rows.dividends) };
    if (sql.includes("SELECT name FROM market_instrument")) return { rows: this.rows.name ?? [{ name: "东鹏饮料" }] };
    return { rows: [] };
  }
  async connect() { this.connects += 1; throw new Error("不应出网/不应加锁"); }
}

/** 连接被借出时写出新记录：模拟本次补采真的落库（created_at 晚于冻结截止）。 */
class CollectDb extends FakeDb {
  constructor(private readonly seed: () => void) { super({}); }
  async connect() {
    this.connects += 1;
    this.seed();
    return {
      query: async (sql: string) => {
        if (sql.includes("pg_try_advisory_lock")) return { rows: [{ ok: true }] };
        return { rows: [] };
      },
      release: () => undefined,
    };
  }
}

const today = new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
const nowIso = new Date().toISOString();
const readyRows = {
  valuation: [{ as_of_date: "2026-11-27", pe_ttm: 16.39, pb: 4.24, source: "hithink" }],
  fundamental: [{ as_of_date: "2026-10-30", report_period: "2026-09-30", revenue: 1 }],
  dividends: [{ ex_date: "2026-09-24", dividend_per_share: 3 }],
};

const boardScope = {
  kind: "board" as const,
  date: "2026-11-27",
  cutoff: "2026-11-27T16:00:00Z",
  boardCode: "884120.TI",
  boardMembers: ["605499.SH"],
  allowCollect: true,
  needs: { valuation: true, fundamental: true, dividends: true },
};

describe("按需补采估值/财报", () => {
  it("库内已有数据：直接复用，不出网也不加锁", async () => {
    const db = new FakeDb(readyRows);
    const [item] = await ensureMemberFundamentals(db as never, boardScope, ["605499.SH"]);
    expect(item!.state).toBe("cached");
    expect(item!.valuation).toMatchObject({ pe_ttm: 16.39 });
    expect(item!.dividends).toHaveLength(1);
    expect(db.connects).toBe(0);
  });

  it("越权标的被拒：不属于本次冻结成分", async () => {
    const db = new FakeDb(readyRows);
    await expect(ensureMemberFundamentals(db as never, boardScope, ["600519.SH"]))
      .rejects.toMatchObject({ code: "INSTRUMENT_NOT_IN_FROZEN_SCOPE" });
  });

  it("超过 5 只直接拒绝，避免一次把预算打光", async () => {
    const db = new FakeDb(readyRows);
    const many = Array.from({ length: MEMBER_FACTS_LIMIT + 1 }, (_, index) => `60000${index}.SH`);
    await expect(ensureMemberFundamentals(db as never, { ...boardScope, boardMembers: many }, many))
      .rejects.toMatchObject({ code: "TOOL_LIMIT_EXCEEDED" });
  });

  it("历史回放不补采：晚入库的记录也不穿透", async () => {
    // 记录确实在库里，但 created_at 晚于这次回放的冻结截止
    const db = new FakeDb({
      valuation: [{ ...readyRows.valuation[0], created_at: nowIso }],
      fundamental: [{ ...readyRows.fundamental[0], created_at: nowIso }],
      name: [{ name: "盛合晶微" }],
    });
    const [item] = await ensureMemberFundamentals(
      db as never,
      { ...boardScope, date: "2026-06-02", live: false, boardMembers: ["688469.SH"] },
      ["688469.SH"]);
    expect(item!.state).toBe("unavailable");
    expect(item!.valuation).toBeNull();
    expect(item!.gaps.join()).toContain("历史日期，不补采");
    expect(db.connects).toBe(0);
  });

  it("当前研究缺数：补采后按现在回读，并标注真实可得时点", async () => {
    const db = new CollectDb(() => {
      // 本次补采写出的新记录：事实日=今天，入库时点=现在（晚于冻结截止）
      db.rows.valuation = [{ as_of_date: today, pe_ttm: 12.3, pb: 1.1, created_at: nowIso }];
      db.rows.fundamental = [{ as_of_date: today, report_period: "2026-09-30", revenue: 9, created_at: nowIso }];
    });
    const [item] = await ensureMemberFundamentals(
      db as never,
      // 行情日回退到上一收盘日，但这是"当前研究"：事实按今天取
      { ...boardScope, live: true, needs: { valuation: true, fundamental: true, dividends: true } },
      ["605499.SH"]);
    expect(db.connects).toBe(1);
    expect(item!.state).toBe("fetched");
    expect(item!.valuation).toMatchObject({ pe_ttm: 12.3 });
    expect(item!.available_at?.valuation).toBe(nowIso);
    expect(item!.gaps).toEqual([]);
    // 当前研究两次读都按"现在"，不会被研究日的旧截止挡住
    const cutoffs = db.queries.filter((q) => q.sql.includes("FROM valuation_snapshot")).map((q) => String(q.params[2]));
    expect(cutoffs.every((value) => value > "2026-11-27T16:00:00Z")).toBe(true);
    // 事实日期下界按今天取，而不是按上一收盘日
    const factDates = db.queries.filter((q) => q.sql.includes("FROM valuation_snapshot")).map((q) => q.params[1]);
    expect(factDates[0]).toBe(today);
  });

  it("当前研究里库内已补到的数据：估值/财报复用，不再重复请求", async () => {
    vendor.calls.length = 0;
    // 记录晚于研究日（11-27）入库，但本次是当前研究：按"现在"读就该看到
    const db = new CollectDb(() => undefined);
    Object.assign(db.rows, {
      valuation: [{ as_of_date: today, pe_ttm: 11.45, pb: 0.77, created_at: nowIso }],
      fundamental: [{ as_of_date: "2026-10-30", report_period: "2026-09-30", revenue: 3, created_at: nowIso }],
      dividends: [],
    });
    const [item] = await ensureMemberFundamentals(
      db as never,
      { ...boardScope, live: true, needs: { valuation: true, fundamental: true, dividends: true } },
      ["605499.SH"]);
    expect(item!.state).toBe("cached");
    expect(item!.collected).toBe(false);
    // 只缺分红才出网，估值与财报不重复请求
    expect(vendor.calls).not.toContain("financial");
    expect(vendor.calls).not.toContain("history");
    expect(vendor.calls).toContain("actions");
    // 前置读一次 + 补分红后回读一次，但中间不再请求估值/财报
    const valuationQueries = db.queries.filter((q) => q.sql.includes("FROM valuation_snapshot")).length;
    expect(valuationQueries).toBe(2);
  });

  it("分红补采失败不影响已落库的估值/财报：仍算补过、照实记缺项", async () => {
    vendor.failActions = true;
    try {
      const db = new CollectDb(() => {
        db.rows.valuation = [{ as_of_date: today, pe_ttm: 11.45, pb: 0.77, created_at: nowIso }];
        db.rows.fundamental = [{ as_of_date: "2026-10-30", report_period: "2026-09-30", revenue: 3, created_at: nowIso }];
      });
      const [item] = await ensureMemberFundamentals(
        db as never,
        { ...boardScope, live: true, needs: { valuation: true, fundamental: true, dividends: true } },
        ["605499.SH"]);
      expect(item!.collected).toBe(true);
      expect(item!.state).toBe("fetched");
      expect(item!.valuation).toMatchObject({ pe_ttm: 11.45 });
      expect(item!.gaps.join()).toContain("分红补采失败");
    } finally {
      vendor.failActions = false;
    }
  });

  it("只读实例只查不补，并说明未补采", async () => {
    const db = new FakeDb({ name: [{ name: "华虹宏力" }] });
    const [item] = await ensureMemberFundamentals(
      db as never, { ...boardScope, allowCollect: false, date: today, live: true, boardMembers: ["688347.SH"] },
      ["688347.SH"]);
    expect(item!.state).toBe("unavailable");
    expect(item!.gaps.join()).toContain("没有采集写能力");
    expect(db.connects).toBe(0);
  });
});
