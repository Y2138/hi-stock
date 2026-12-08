// 盘前消息写入：来源必须是本次运行抓过的 URL；顶层不合格整份拒绝，单条不合格只剔除那一条并记入缺口。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import {
  NEWS_CATEGORIES, NEWS_RELATION_TYPES, NEWS_SCOPES, NEWS_SOURCE_LEVELS,
  shanghaiDate, validateNewsWriteInput, writeMarketNews,
} from "./repo.js";

const TODAY = shanghaiDate();
const NOW = Date.now();

function validItem(overrides: Record<string, unknown> = {}) {
  return {
    title: "示例消息", summary: "摘要", category: "policy", scope: "market",
    direction: "positive", impact_level: "medium", source_level: "professional",
    source_name: "示例来源", source_url: "https://example.com/a",
    published_at: new Date(NOW - 3600_000).toISOString(),
    facts: "事实", impact_note: "影响", codes: [],
    ...overrides,
  };
}

function validPayload(overrides: Record<string, unknown> = {}) {
  return {
    target_date: TODAY, market_bias: "positive", summary: "整体偏多",
    checked_codes: ["600183.SH"], gaps: [], items: [validItem()],
    ...overrides,
  };
}

function fakeDb(options: {
  runTargetDate?: string; targets?: string[]; instruments?: string[]; instrumentError?: Error;
} = {}) {
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  const client = {
    async query(sql: string, params: unknown[] = []) {
      calls.push({ sql, params });
      if (/SELECT r\.target_date::text, r\.status FROM job_run/u.test(sql)) {
        return { rows: [{ target_date: options.runTargetDate ?? TODAY, status: "running" }] };
      }
      if (/FROM workbench_pool_entry/u.test(sql)) {
        return { rows: (options.targets ?? ["600183.SH"]).map((code) => ({ code })) };
      }
      if (/INSERT INTO market_news_snapshot/u.test(sql)) return { rows: [{ id: "7" }] };
      if (/DELETE FROM market_news_item/u.test(sql)) return { rows: [] };
      if (/SELECT id::text FROM market_instrument/u.test(sql)) {
        if (options.instrumentError) throw options.instrumentError;
        const codes = (params[0] as string[]) ?? [];
        const allowed = options.instruments ?? codes;
        return { rows: codes.filter((code) => allowed.includes(code)).map((code) => ({ id: `inst-${code}` })) };
      }
      if (/INSERT INTO market_news_item\b/u.test(sql)) return { rows: [{ id: "11" }] };
      return { rows: [] };
    },
    release() {},
  };
  return {
    calls,
    db: {
      async connect() { return client; },
      async query(sql: string, params: unknown[] = []) { return client.query(sql, params); },
    } as unknown as pg.Pool,
  };
}

const evidence = (url = "https://example.com/a", hasBody = true, fetchedAt = new Date(NOW - 60_000).toISOString()) =>
  new Map([[url, { fetched_at: fetchedAt, has_body: hasBody }]]);

const itemInserts = (calls: Array<{ sql: string }>) => calls.filter((call) => /INSERT INTO market_news_item\b/u.test(call.sql));

/** 单条不合格：不整份拒绝，只剔除那一条、不写条目，原因进 dropped。 */
async function droppedBy(overrides: Record<string, unknown>, ev = evidence()) {
  const { db, calls } = fakeDb();
  const result = await writeMarketNews(db, validPayload({ items: [validItem(overrides)] }), { run_id: "1", evidence: ev });
  expect(result.item_count).toBe(0);
  expect(itemInserts(calls)).toHaveLength(0);
  expect(result.dropped).toHaveLength(1);
  return result;
}

describe("消息提交结构校验", () => {
  it("缺字段与非法枚举显式失败", () => {
    expect(() => validateNewsWriteInput({ target_date: TODAY, market_bias: "bad", summary: "x", items: [] }))
      .toThrow(/market_bias/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ direction: "bullish" })] })))
      .toThrow(/direction/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ summary: " " })] })))
      .toThrow(/summary/u);
  });

  // 枚举钉在 market_news_item 的 CHECK 约束上：改词必须连同迁移一起改，否则条目会在落库时被剔除。
  it("可写枚举与库约束同值", () => {
    expect(NEWS_CATEGORIES).toEqual(["macro", "policy", "regulation", "industry", "company", "overseas", "risk", "other"]);
    expect(NEWS_RELATION_TYPES).toEqual(["market", "direct", "supply_chain", "sector", "anomaly"]);
    expect(NEWS_SCOPES).toEqual(["market", "sector", "instrument"]);
    expect(NEWS_SOURCE_LEVELS).toEqual(["primary", "professional", "media", "unverified"]);
  });

  it("类别与关联类型不在库约束枚举里就拒绝，并给出可选值", () => {
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ category: "交易所" })] })))
      .toThrow(/category 非法：交易所.*macro/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ relation_type: "直接相关" })] })))
      .toThrow(/relation_type 非法：直接相关.*supply_chain/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ category: " " })] })))
      .toThrow(/category/u);
  });

  it("已发布流程正文里的旧写法归一成库约束的值", () => {
    const input = validateNewsWriteInput(validPayload({ items: [validItem({ scope: "board", source_level: "original" })] }));
    expect(input.items[0]).toMatchObject({ scope: "sector", source_level: "primary" });
  });

  it("长度上限与库约束一致", () => {
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ facts: "长".repeat(3001) })] })))
      .toThrow(/facts 超过 3000/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ impact_note: "长".repeat(1201) })] })))
      .toThrow(/impact_note 超过 1200/u);
    expect(() => validateNewsWriteInput(validPayload({ items: [validItem({ source_name: "长".repeat(121) })] })))
      .toThrow(/source_name 超过 120/u);
    expect(validateNewsWriteInput(validPayload({ items: [validItem({ facts: "长".repeat(3000) })] })).items[0]!.facts)
      .toHaveLength(3000);
  });
});

describe("消息写库", () => {
  it("目标日不是当天就整份拒绝（不能用实时检索回填历史）", async () => {
    const { db } = fakeDb();
    await expect(writeMarketNews(db, validPayload({ target_date: "2026-01-02" }), { run_id: "1", evidence: evidence() }))
      .rejects.toThrow(/当天的消息快照/u);
  });

  it("items 不是数组就整份拒绝", async () => {
    const { db } = fakeDb();
    await expect(writeMarketNews(db, validPayload({ items: null }), { run_id: "1", evidence: evidence() }))
      .rejects.toThrow(/items 必须是数组/u);
  });

  it("来源不在本次运行证据里：只剔除该条，原因进缺口", async () => {
    const result = await droppedBy({}, new Map());
    expect(result.dropped[0]!.reason).toMatch(/未在本次运行中获取/u);
    expect(result.gaps.join("\n")).toContain("已剔除不合格消息：示例消息");
  });

  it("抓取超过一小时：只剔除该条", async () => {
    const result = await droppedBy({}, evidence("https://example.com/a", true, new Date(NOW - 2 * 3600_000).toISOString()));
    expect(result.dropped[0]!.reason).toMatch(/超过一小时/u);
  });

  it("高影响消息缺正文或发布时间：只剔除该条", async () => {
    const result = await droppedBy({ impact_level: "high" }, evidence("https://example.com/a", false));
    expect(result.dropped[0]!.reason).toMatch(/高影响/u);
  });

  it("媒体转述与未核来源：只剔除该条", async () => {
    const result = await droppedBy({ source_level: "media" });
    expect(result.dropped[0]!.reason).toMatch(/专业财经来源/u);
  });

  it("老于 48 小时的消息：只剔除该条", async () => {
    const result = await droppedBy({ published_at: new Date(NOW - 72 * 3600_000).toISOString() });
    expect(result.dropped[0]!.reason).toMatch(/48 小时/u);
  });

  // 12-01 的 1555：一条消息带了已过去的过期时间，7 分钟生成的整份提交被拒，随后窗口用尽。
  it("过期消息：只剔除该条", async () => {
    const result = await droppedBy({ expires_at: new Date(NOW - 60_000).toISOString() });
    expect(result.dropped[0]!.reason).toMatch(/已过期/u);
  });

  it("发布时间未确认却标了方向：只剔除该条", async () => {
    const result = await droppedBy({ published_at: null });
    expect(result.dropped[0]!.reason).toMatch(/只能标记方向未知/u);
  });

  it("结构不合格的条目同样只剔除该条", async () => {
    const result = await droppedBy({ category: "交易所", title: "类别乱填" });
    expect(result.dropped[0]).toMatchObject({ index: 0, title: "类别乱填" });
    expect(result.dropped[0]!.reason).toMatch(/category 非法/u);
  });

  it("单条不合格只剔除那一条，其余照常入库，快照按缺口标部分完成", async () => {
    const { db, calls } = fakeDb();
    const fetchedAt = new Date(NOW - 60_000).toISOString();
    const ev = new Map([
      ["https://example.com/ok-1", { fetched_at: fetchedAt, has_body: true }],
      ["https://example.com/ok-2", { fetched_at: fetchedAt, has_body: true }],
    ]);
    const result = await writeMarketNews(db, validPayload({ items: [
      validItem({ source_url: "https://example.com/ok-1", title: "合格一" }),
      validItem({ source_url: "https://example.com/missing", title: "来源没抓过" }),
      validItem({ source_url: "https://example.com/ok-2", title: "合格二" }),
    ] }), { run_id: "1", evidence: ev });
    expect(result.item_count).toBe(2);
    expect(result.dropped).toEqual([
      { index: 1, title: "来源没抓过", reason: expect.stringContaining("未在本次运行中获取") },
    ]);
    expect(itemInserts(calls)).toHaveLength(2);
    const snapshot = calls.find((call) => /INSERT INTO market_news_snapshot/u.test(call.sql))!;
    expect(snapshot.params[6]).toBe("partial");
    expect(String(snapshot.params[5])).toContain("已剔除不合格消息：来源没抓过");
  });

  it("数据库或程序错误不被当成剔除，照常抛出", async () => {
    const { db } = fakeDb({ instrumentError: new Error("connection terminated") });
    await expect(writeMarketNews(db, validPayload({ items: [validItem({ scope: "instrument", codes: ["600183.SH"] })] }), {
      run_id: "1", evidence: evidence(),
    })).rejects.toThrow(/connection terminated/u);
  });

  it("关注池与自选以外的标的：忽略并记缺口，不拖累整份", async () => {
    const { db, calls } = fakeDb({ targets: ["600183.SH"] });
    const result = await writeMarketNews(db, validPayload({ checked_codes: ["600183.SH", "000001.SZ"] }), {
      run_id: "1", evidence: evidence(),
    });
    expect(result.item_count).toBe(1);
    expect(result.gaps.join("\n")).toContain("已忽略关注池与自选以外的标的：000001.SZ");
    const snapshot = calls.find((call) => /INSERT INTO market_news_snapshot/u.test(call.sql))!;
    expect(JSON.parse(snapshot.params[4] as string)).toEqual(["600183.SH"]);
  });

  it("关注范围内未检索的标的记成缺口", async () => {
    const { db } = fakeDb({ targets: ["600183.SH", "600362.SH"] });
    const result = await writeMarketNews(db, validPayload({ checked_codes: ["600183.SH"] }), {
      run_id: "1", evidence: evidence(),
    });
    expect(result.gaps.some((gap) => gap.includes("600362.SH"))).toBe(true);
  });

  it("合法提交写入快照与条目，抓取时刻取运行证据", async () => {
    const { db, calls } = fakeDb();
    const fetchedAt = new Date(NOW - 60_000).toISOString();
    const result = await writeMarketNews(db, validPayload(), {
      run_id: "1", evidence: evidence("https://example.com/a", true, fetchedAt),
    });
    expect(result).toEqual({ snapshot_id: "7", item_count: 1, gaps: [], dropped: [] });
    const itemInsert = itemInserts(calls)[0];
    expect(itemInsert!.params[12]).toBe(fetchedAt);
  });

  it("旧写法落库时写入归一后的值", async () => {
    const { db, calls } = fakeDb();
    await writeMarketNews(db, validPayload({ items: [validItem({ scope: "board", source_level: "original" })] }), {
      run_id: "1", evidence: evidence(),
    });
    const itemInsert = itemInserts(calls)[0];
    expect(itemInsert!.params[4]).toBe("sector");
    expect(itemInsert!.params[8]).toBe("primary");
  });
});
