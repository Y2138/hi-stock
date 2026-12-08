// 研究目标日判定：只有"人工默认"允许退到最近已收盘日；定时与显式日期按目标日等待。
// 另含自选列表的行情与板块回读、研究业务键（含重新复核的重跑标记）。
import type pg from "pg";
import { describe, expect, it } from "vitest";
import { listWatchItems, planWatchResearch, watchKey } from "./watch-service.js";

const ready = { ready: true, gaps: [] };
const notReady = { ready: false, gaps: ["605499.SH 缺少 2026-11-30 日线"] };

describe("自选研究目标日", () => {
  it("定时任务当日没行情：按目标日等待，不用前一交易日顶替", () => {
    const plan = planWatchResearch({
      explicitDate: true, requestedDate: "2026-11-30",
      resolved: null, readiness: notReady,
    });
    expect(plan.waiting).toBe(true);
    expect(plan.date).toBe("2026-11-30");
    expect(plan.adjusted).toBe(false);
    expect(plan.gaps.join()).toContain("按目标日等待");
    expect(plan.gaps.join()).toContain("不用前一交易日替代");
  });

  it("当日行情到库后按当天研究，不回退", () => {
    const plan = planWatchResearch({
      explicitDate: true, requestedDate: "2026-11-30",
      resolved: null, readiness: ready,
    });
    expect(plan.waiting).toBe(false);
    expect(plan.date).toBe("2026-11-30");
    expect(plan.adjusted).toBe(false);
  });

  it("人工默认日期：预选上一个合格已收盘日，并带上原因", () => {
    const plan = planWatchResearch({
      explicitDate: false, requestedDate: "2026-11-30",
      resolved: { date: "2026-11-27", adjusted: true, note: "2026-11-30 还没有当日日线，按最近已收盘的 2026-11-27 研究" },
      readiness: ready,
    });
    expect(plan.waiting).toBe(false);
    expect(plan.date).toBe("2026-11-27");
    expect(plan.adjusted).toBe(true);
    expect(plan.note).toContain("2026-11-27");
  });

  it("人工默认但一天日线都没有：按缺数等待，不硬跑", () => {
    const plan = planWatchResearch({
      explicitDate: false, requestedDate: "2010-01-04",
      resolved: { date: "2010-01-04", adjusted: false, note: "605499.SH 在 2010-01-04 及之前没有任何日线，无法研究" },
      readiness: notReady,
    });
    expect(plan.waiting).toBe(true);
    expect(plan.gaps.join()).toContain("没有任何日线");
  });

  it("手动指定历史日：保留原目标，不退到更早也不改到今天", () => {
    const plan = planWatchResearch({
      explicitDate: true, requestedDate: "2026-11-27",
      resolved: null, readiness: ready,
    });
    expect(plan.date).toBe("2026-11-27");
    expect(plan.adjusted).toBe(false);
  });
});

describe("自选研究事实的可得时点口径", () => {
  it("估值/财报表按 created_at 过滤，日线/分红按 fetched_at，不混用字段", async () => {
    const fs = await import("node:fs/promises");
    const research = await fs.readFile(new URL("../market/research.ts", import.meta.url), "utf8");
    // 估值与财报：入库时点是 created_at
    expect(research).toContain("FROM valuation_snapshot WHERE instrument_id = instrument.id");
    expect(research).toContain("AND ($4::timestamptz IS NULL OR created_at <= $4::timestamptz)");
    expect(research).toContain("AND ($3::timestamptz IS NULL OR created_at <= $3::timestamptz)");
    const watch = await fs.readFile(new URL("./watch-service.ts", import.meta.url), "utf8");
    // 日线用 fetched_at
    const bars = await fs.readFile(new URL("./market-structure-levels.ts", import.meta.url), "utf8");
    expect(bars).toContain("b.bar_date <= $3::date");
    expect(bars).toContain("b.fetched_at <= $4::timestamptz");
    expect(watch).toContain("readResearchBars(db, { code, date, cutoff");
    // 分红用 fetched_at
    expect(watch).toContain("a.fetched_at <= $3::timestamptz");
    // 且研究事实把冻结截止传给研究服务
    expect(watch).toContain("{ availableBefore: cutoff }");
  });

  it("行业归属按当日有效，而不是只看当前仍有效", async () => {
    const fs = await import("node:fs/promises");
    const watch = await fs.readFile(new URL("./watch-service.ts", import.meta.url), "utf8");
    expect(watch).toContain("m.effective_from <= $2::date");
    expect(watch).toContain("(m.effective_to IS NULL OR m.effective_to > $2::date)");
  });

  it("自选写路径的 SQL 形态：锁只锁自选表，回读不走 join 别名", async () => {
    // PostgreSQL：带 LEFT JOIN 的查询不能裸 FOR UPDATE，RETURNING 也不能引用 join 别名
    const fs = await import("node:fs/promises");
    const watch = await fs.readFile(new URL("./watch-service.ts", import.meta.url), "utf8");
    expect(watch).not.toContain("FOR UPDATE`");
    expect(watch).toContain("FOR UPDATE OF w`");
    expect(watch).not.toContain("RETURNING ${SELECT}");
  });

  it("解析失败按同一事实定向修正，并把失败类型分开记", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("./llm-agent-executor.ts", import.meta.url), "utf8");
    // 格式契约收口在共用执行层：首轮原样，之后最多再定向修正两次（含 system 硬约束）
    expect(source).toContain("attempt <= 3");
    expect(source).toContain("WATCH_FORMAT_LOCK");
    expect(source).toContain("上一次回答没有返回合法的 JSON 对象");
    // 两类失败码分开给出，最终拼成"（已定向修正两次）"提示
    expect(source).toContain('"模型输出解析失败"');
    expect(source).toContain('"模型输出不合规"');
    expect(source).toContain("（已定向修正两次）");
    // 不在 Agent 角色正文里塞 JSON 规则：首轮 systemPrompt 始终是冻结正文
    expect(source).toContain('const systemPrompt = frozenPrompt(input.agent.prompt_content, "自选研究");');
  });
});

describe("自选列表的行情与板块", () => {
  const item = {
    id: "9", instrument_code: "605499.SH", note: null, active: true, daily_enabled: true, daily_agent_ids: ["2"],
    instrument_name: "东鹏饮料", instrument_kind: "stock",
    added_at: "2026-12-01T16:00:00.000Z", removed_at: null, updated_at: "2026-12-01T16:00:00.000Z",
  };
  function poolOf(bars: unknown[], boards: unknown[]) {
    const query = async (sql: string): Promise<{ rows: unknown[] }> => {
      if (sql.includes("FROM workbench_watch_item w")) return { rows: [item] };
      if (sql.includes("WITH recent AS")) return { rows: bars };
      if (sql.includes("market_board_membership")) return { rows: boards };
      return { rows: [] };
    };
    return { query } as unknown as pg.Pool;
  }

  it("最新收盘、当日涨跌幅与近 60 日涨跌取自库内最近 61 根日线，行情截至日随价格返回", async () => {
    const rows = await listWatchItems(poolOf(
      [{ instrument_code: "605499.SH", date: "2026-12-07", close: 117.98, prev_close: 110.98, base_close: 117.41, n: 61 }],
      [
        { instrument_code: "605499.SH", code: "881133.TI", name: "饮料制造" },
        { instrument_code: "605499.SH", code: "884120.TI", name: "软饮料" },
      ],
    ), {});
    expect(rows[0]).toMatchObject({
      instrument_code: "605499.SH",
      quote: { close: 117.98, date: "2026-12-07", change_pct: 6.31 },
      change_pct_60d: 0.49,
      boards: [{ code: "881133.TI", name: "饮料制造" }, { code: "884120.TI", name: "软饮料" }],
    });
  });

  it("日线不足 61 根或缺前一根收盘：对应数值缺数，不补零也不用更早的日线凑", async () => {
    const rows = await listWatchItems(poolOf(
      [{ instrument_code: "605499.SH", date: "2026-12-07", close: 117.98, prev_close: null, base_close: null, n: 40 }], [],
    ), {});
    expect(rows[0]).toMatchObject({
      quote: { close: 117.98, date: "2026-12-07", change_pct: null }, change_pct_60d: null, boards: [],
    });
  });

  it("库内没有日线也没有行业归属：行情整体缺数，自选项本身照常返回", async () => {
    const rows = await listWatchItems(poolOf([], []), {});
    expect(rows[0]).toMatchObject({ quote: null, change_pct_60d: null, boards: [] });
  });
});

describe("自选研究的业务键", () => {
  it("同日同标的同版本命中同一键；重跑标记追加新键，且仍能按标的回查、按段解析", () => {
    const item = { id: "9" };
    const base = watchKey("2026-12-07", item, "manual", ["15", "10"]);
    expect(watchKey("2026-12-07", item, "manual", ["10", "15"])).toBe(base);
    const rerun = watchKey("2026-12-07", item, "manual", ["15", "10"], "rerun-abc12345");
    // 同日同配置重新复核必须得到新键，否则会命中去重、直接返回旧运行
    expect(rerun).not.toBe(base);
    expect(rerun.startsWith(`${base}:`)).toBe(true);
    // 历史回查按 “:标的:” 匹配；失败分支重试按第 2、4 段取触发方式与标的
    expect(rerun).toContain(":9:");
    expect(rerun.split(":")[1]).toBe("manual");
    expect(rerun.split(":")[3]).toBe("9");
    // 不带标记的键保持原样：普通发起与每日复核的去重不变
    expect(base.split(":")).toHaveLength(5);
    expect(watchKey("2026-12-07", item, "scheduled", ["15", "10"])).not.toBe(base);
    expect(watchKey("2026-12-08", item, "manual", ["15", "10"])).not.toBe(base);
  });
});
