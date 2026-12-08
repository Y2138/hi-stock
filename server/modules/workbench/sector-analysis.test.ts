// 06 板块：覆盖分档、每 Agent 每日新增上限、空名单是有效结论、不引资金流。

import { describe, expect, it } from "vitest";
import { AGENT_DAILY_NEW_LIMIT, applyDailyLimit, classifySectorCells, listSectorRuns } from "./sector-analysis.js";
import type { SectorRadar } from "./sector-radar.js";
import { buildSectorSummary } from "./sector-summary.js";

function radar(rows: Array<Partial<SectorRadar["industries"][number]>>): SectorRadar {
  return {
    date: "2026-11-25", prev_open: "2026-11-24",
    catalog: { total: rows.length, by_type: [{ board_type: "industry", count: rows.length }] },
    industries: rows.map((row) => ({
      board_code: "BK0001", board_name: "行业A", board_type: "industry",
      members: 10, active_members: 10, with_bar: 10, with_turnover: 10,
      price_ratio: 1, turnover_ratio: 1, limit_up: 0, limit_down: 0, dragon_tiger: 0, gaps: [],
      ...row,
    })),
    industry_summary: null,
    concepts: {
      catalog_count: 0, boards_with_members: 0, member_rows: 0, catalog_only: true,
      with_snapshot: 0, snapshot_cutoff: null,
    },
    concept_boards: [],
    proxies: null, gaps: [], notes: [],
  };
}

const pick = (code: string) => ({
  code, name: code, sector_code: "BK0001", reason: "r",
  evidence: [`market_bar:${code}:2026-11-25`], invalidation: "i", close: 10,
});

describe("板块覆盖分档", () => {
  it("按成分与日线覆盖分为可评估/部分/不可评估", () => {
    const cells = classifySectorCells(radar([
      { board_code: "BK1", price_ratio: 1 },
      { board_code: "BK2", with_bar: 8, price_ratio: 0.8 },
      { board_code: "BK3", members: 0, with_bar: 0, price_ratio: 0 },
      { board_code: "BK4", with_bar: 0, price_ratio: 0 },
    ]));
    expect(cells.map((cell) => cell.status)).toEqual(["evaluable", "partial", "unevaluable", "unevaluable"]);
    expect(cells[1]!.gaps.join()).toContain("低于 95%");
    expect(cells[2]!.gaps.join()).toContain("没有成分");
  });

  it("概念板块有成分快照时与行业同一套分档，缺快照的板块不进分档", () => {
    const base = radar([{ board_code: "BK1" }]);
    const cells = classifySectorCells({
      ...base,
      concept_boards: [{
        board_code: "885800.TI", board_name: "消费电子概念", board_type: "concept",
        members: 519, active_members: 519, with_bar: 519, with_turnover: 519,
        price_ratio: 1, turnover_ratio: 1, limit_up: 0, limit_down: 0, dragon_tiger: 0, gaps: [],
      }],
    });
    expect(cells.map((cell) => cell.board_code)).toEqual(["BK1", "885800.TI"]);
    expect(cells[1]!.board_type).toBe("concept");
    expect(cells[1]!.status).toBe("evaluable");
  });
});

describe("每 Agent 每日新增上限", () => {
  const output = {
    sectors: [], instruments: [pick("600000.SH"), pick("600001.SH"), pick("600002.SH")],
    empty_list: false, gaps: [], no_fund_flow: true as const,
  };

  it("当日未用额度时最多保留 2 只，其余记 dropped 原因", () => {
    const result = applyDailyLimit(output, 0);
    expect(AGENT_DAILY_NEW_LIMIT).toBe(2);
    expect(result.instruments.map((item) => item.code)).toEqual(["600000.SH", "600001.SH"]);
    expect(result.dropped).toHaveLength(1);
    expect(result.dropped[0]!.reason).toContain("上限");
  });

  it("已用额度会占用当日上限，全部超额时清单为空但仍成功", () => {
    const used = 2;
    const result = applyDailyLimit(output, used);
    expect(result.instruments).toHaveLength(0);
    expect(result.dropped).toHaveLength(3);
    expect(result.empty_list).toBe(false);
  });

  it("同一分支重复标的只保留一条", () => {
    const dup = { ...output, instruments: [pick("600000.SH"), pick("600000.SH")] };
    const result = applyDailyLimit(dup, 0);
    expect(result.instruments).toHaveLength(1);
    expect(result.dropped[0]!.reason).toContain("重复");
  });

  it("空名单照样返回成功，不因没有标的判失败", () => {
    const empty = { sectors: [], instruments: [], empty_list: true, gaps: [], no_fund_flow: true as const };
    const result = applyDailyLimit(empty, 0);
    expect(result.instruments).toHaveLength(0);
    expect(result.dropped).toHaveLength(0);
    expect(result.no_fund_flow).toBe(true);
  });

  it("六分支并行：并发有上限，只补缺项，成功分支不重跑", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("./sector-analysis.ts", import.meta.url), "utf8");
    const start = source.indexOf("const runBranch = async (branch: BranchBrief)");
    const end = source.indexOf("await mapWithLimit(snapshot.agents, forkLimit, runBranch);");
    expect(start).toBeGreaterThan(0);
    const region = source.slice(start, end);
    // 已成功的分支直接跳过，不重复调用模型
    expect(region).toContain('slot?.status === "success"');
    // 并发上限可配（默认 2），且不超过分支数
    expect(source).toContain("WORKBENCH_SECTOR_BRANCH_PARALLEL");
    expect(source).toContain("snapshot.agents.length || 1");
    // 每个分支只写自己的槽（行锁合并），并发不会互相覆盖
    expect(region).not.toContain("artifact = await writeBranchSlotLocked");
    // 执行阶段串行 for/await 已经拿掉：改为有界并发的 mapWithLimit
    expect(source).toContain("await mapWithLimit(snapshot.agents, forkLimit, runBranch);");
    expect(region.includes("for (const branch of")).toBe(false);
  });
});

describe("板块运行列表按适用日取数", () => {
  const fakePool = (rows: unknown[]) => {
    const seen: { sql: string; params: unknown[] }[] = [];
    return {
      seen,
      pool: {
        query: async (sql: string, params: unknown[]) => { seen.push({ sql, params }); return { rows }; },
      } as never,
    };
  };

  it("for_date 进 WHERE，先过滤再分页，并把适用日带出来给首页校验", async () => {
    const { seen, pool } = fakePool([{
      run_id: "1540", date: "2026-11-30", for_date: "2026-12-01", status: "success",
      created_at: "2026-11-30T09:55:18.810338Z", artifacts: [],
    }]);
    const rows = await listSectorRuns(pool, { forDate: "2026-12-01", limit: 5 });
    const sql = seen[0]!.sql;
    // 适用日与日期都在 WHERE 里，且都排在 LIMIT 之前
    expect(sql.indexOf("run_snapshot->'facts'->>'for_date'")).toBeGreaterThan(0);
    expect(sql.indexOf("run_snapshot->'facts'->>'for_date'")).toBeLessThan(sql.indexOf("LIMIT"));
    expect(seen[0]!.params).toEqual(["workbench_sector_analysis", "2026-12-01", 5]);
    expect(rows[0]).toMatchObject({ run_id: "1540", date: "2026-11-30", for_date: "2026-12-01" });
  });

  it("只给日期时不带适用日条件；两个条件可同时生效", async () => {
    const a = fakePool([]);
    await listSectorRuns(a.pool, { date: "2026-11-30" });
    const where = a.seen[0]!.sql.slice(a.seen[0]!.sql.indexOf("WHERE"), a.seen[0]!.sql.indexOf("ORDER BY"));
    expect(where).not.toContain("for_date");
    expect(a.seen[0]!.params).toEqual(["workbench_sector_analysis", "2026-11-30", 10]);

    const b = fakePool([]);
    await listSectorRuns(b.pool, { date: "2026-11-30", forDate: "2026-12-01" });
    expect(b.seen[0]!.params).toEqual(["workbench_sector_analysis", "2026-11-30", "2026-12-01", 10]);
  });
});

// 板块摘要的截止口径：所有行情取值都必须带 fetched_at 截止，晚到 K 线不能穿透旧运行。

class CapturingDb {
  statements: string[] = [];

  async query(sql: string): Promise<{ rows: unknown[] }> {
    this.statements.push(sql.replace(/\s+/gu, " ").trim());
    const text = sql.replace(/\s+/gu, " ").trim();
    if (text.includes("FROM market_trading_day") && text.includes("LIMIT $2")) {
      return { rows: Array.from({ length: 21 }, (_, index) => ({ d: `2026-10-${String(index + 1).padStart(2, "0")}` })) };
    }
    return { rows: [] };
  }
}

describe("摘要的行情截止", () => {
  it("板块、基准、成分与前收、逐日成交额的查询都带 fetched_at 截止", async () => {
    const db = new CapturingDb();
    await buildSectorSummary(db as never, "2026-11-27", { cutoff: "2026-11-27T10:30:00Z" });
    const barStatements = db.statements.filter((sql) => sql.includes("market_bar"));
    expect(barStatements.length).toBeGreaterThanOrEqual(3);
    for (const sql of barStatements) {
      expect(sql).toContain("fetched_at <=");
    }
  });

  it("概念成分快照按传入的截止时点选版本", async () => {
    const db = new CapturingDb();
    await buildSectorSummary(db as never, "2026-11-27", { cutoff: "2026-11-27T10:30:00Z" });
    const snapshotSql = db.statements.find((sql) => sql.includes("market_concept_snapshot"));
    expect(snapshotSql).toBeTruthy();
    expect(snapshotSql).toContain("available_at <=");
  });
});
