// D2 首页驾驶舱读面契约（离线，假池）：一次取齐、独立时点、按真实时点展示行情、
// 最近失败不替换历史正文、不读快照/证据/日志、只读（无写 SQL）、三区块独立可读状态。
// 另含“SQL 列必须存在于迁移定义”的结构回归：错用 i.evidence_anchor_at 这类别名会被卡住。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import { readdirSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { readHomeBriefing } from "./home-briefing.js";
import { ENVELOPE_SQL } from "./market-expectation-envelope.js";

const D = "2026-12-04";
const NOW = new Date("2026-12-05T12:00:00.000Z");
const TODAY = "2026-12-05";

interface FakeOptions {
  reportRows?: "pipeline" | "legacy" | "empty-first" | "projected" | "intraday-first" | "placeholder-first" | false;
  lastRunStatus?: "failed" | "success" | "running";
  snapshot?: "today" | "old" | "future" | false;
  anchor?: string | null;
  points?: "full" | "gapped" | "today" | "outside" | false;
  barDate?: string;
  indicesFail?: boolean;
  newsFail?: boolean;
  /** 首页扩展块：日历事实、上一开市日的板块运行与其分支工件。 */
  day?: { is_open: boolean | null; prev_open: string | null } | false;
  sectorRuns?: Array<Record<string, unknown>>;
  sectorArtifact?: unknown;
  /** 当日结果：复盘产物与其任务运行、全池复核工件、自选研究报告与定时父任务。 */
  recap?: Array<{ run_id: string; envelope: Record<string, unknown> }>;
  recapRun?: Record<string, unknown>;
  poolRows?: Array<Record<string, unknown>>;
  poolFail?: boolean;
  watchRows?: Array<Record<string, unknown>>;
  watchParent?: Record<string, unknown>;
}

function reportRow(overrides: Record<string, unknown> = {}) {
  return {
    run_id: "1607", status: "partial", formal: false, trigger_kind: "manual", target_date: D,
    for_date: "2026-12-07", session_phase: "postclose", analysis_at: "2026-12-05T04:40:14.000Z",
    market_as_of: "2026-12-04 15:00:00+08",
    headline: { title: "缩量整理" },
    commentary: { summary: "指数分化，权重护盘", findings: [{ title: "权重护盘" }, { title: "缩量" }, { title: "外资流出" }, { title: "第四条" }] },
    indices: [], data_gaps: ["QUOTE_BACKFILLED：2026-12-04 行情于 2026-12-05 补录"],
    gaps_json: ["agent:2 失败：AGENT_EXECUTION_FAILED：分支执行异常"], source: "pipeline",
    published_at: "2026-12-05T04:41:00.000Z",
    ...overrides,
  };
}

function fakePool(options: FakeOptions = {}) {
  const queries: string[] = [];
  const calls: Array<{ sql: string; params: unknown[] }> = [];
  const query = async (rawSql: string, params: unknown[] = []) => {
    const sql = rawSql.replace(/\s+/g, " ").trim();
    queries.push(sql);
    calls.push({ sql, params });
    // 首页扩展块共用的一次日历读取（AS is_open 是这条查询独有的列别名）
    if (sql.includes("AS is_open")) {
      if (options.day === false) throw new Error("relation market_trading_day does not exist");
      return { rows: [options.day ?? { is_open: true, prev_open: "2026-12-03" }], rowCount: 1 };
    }
    if (sql.includes("i.domain = 'sector'")) return { rows: options.sectorRuns ?? [], rowCount: (options.sectorRuns ?? []).length };
    if (sql.includes("END) a WHERE r.id = $1::bigint AND a->>'kind' = 'agent_branches'")) {
      return { rows: options.sectorArtifact ? [{ artifact: options.sectorArtifact }] : [], rowCount: options.sectorArtifact ? 1 : 0 };
    }
    if (sql.includes("AS envelope FROM job_run WHERE")) {
      return { rows: options.recap ?? [], rowCount: (options.recap ?? []).length };
    }
    if (sql.includes("WHERE x->>'kind' = 'pool_review'")) {
      if (options.poolFail) throw new Error("relation job_run does not exist");
      return { rows: options.poolRows ?? [], rowCount: (options.poolRows ?? []).length };
    }
    if (sql.includes("WHERE x->>'kind' = 'agent_branches'")) {
      return { rows: options.watchRows ?? [], rowCount: (options.watchRows ?? []).length };
    }
    // 当日结果里按任务找最近一次运行：只认这三个任务码
    if (sql.includes("d.code = $1 AND r.target_date = $2::date ORDER BY r.id DESC LIMIT 1")
      || sql.includes("r.pipeline_protocol IS NULL AND r.scope_key = 'global'")) {
      const code = String(params[0]);
      const row = code === "market_postclose_review" ? options.recapRun : code === "workbench_watch_daily" ? options.watchParent : null;
      return { rows: row ? [row] : [], rowCount: row ? 1 : 0 };
    }
    if (sql.includes("max(d)::text AS d")) {
      if (options.indicesFail) throw new Error("connect ECONNREFUSED 127.0.0.1:5432");
      if (options.noMarket) return { rows: [{ d: null }], rowCount: 1 };
      return { rows: [{ d: options.barDate ?? D }], rowCount: 1 };
    }
    if (sql.includes("max(trade_date)") && sql.includes("trade_date <")) return { rows: [{ d: "2026-12-03" }], rowCount: 1 };
    if (sql.includes("max(b.fetched_at)")) {
      return {
        rows: [{ code: "000001.SH", at: "2026-12-04 12:38:50+08" }, { code: "000300.SH", at: "2026-12-04 12:39:00+08" }],
        rowCount: 2,
      };
    }
    if (sql.includes("freq IN ('30m', '60m')")) {
      if (options.points === false) return { rows: [], rowCount: 0 };
      const rows = options.points === "outside"
        ? [
          // 午间/收盘后/未来时点都不是合格分时，必须被过滤
          { code: "000001.SH", freq: "30m", at: "12:00", ts: "2026-12-05T12:00:00+08", price: 3600 },
          { code: "000001.SH", freq: "30m", at: "16:00", ts: "2026-12-05T16:00:00+08", price: 3610 },
          { code: "000001.SH", freq: "30m", at: "10:30", ts: "2026-12-05T10:30:00+08", price: 3620 },
        ]
        : options.points === "today"
          ? [
            { code: "000001.SH", freq: "30m", at: "10:00", ts: "2026-12-05T10:00:00+08", price: 3600 },
            { code: "000001.SH", freq: "30m", at: "10:30", ts: "2026-12-05T10:30:00+08", price: 3610 },
          ]
          : options.points === "gapped"
            ? [
              // 缺 10:30 一段：09:30/10:00 与 13:00/13:30 之间必须断开
              { code: "000001.SH", freq: "30m", at: "09:30", ts: "2026-12-04T09:30:00+08", price: 3600 },
              { code: "000001.SH", freq: "30m", at: "10:00", ts: "2026-12-04T10:00:00+08", price: 3610 },
              { code: "000001.SH", freq: "30m", at: "13:00", ts: "2026-12-04T13:00:00+08", price: 3620 },
              { code: "000001.SH", freq: "30m", at: "13:30", ts: "2026-12-04T13:30:00+08", price: 3630 },
            ]
            : [
              { code: "000001.SH", freq: "30m", at: "10:00", ts: "2026-12-04T10:00:00+08", price: 3600 },
              { code: "000001.SH", freq: "30m", at: "10:30", ts: "2026-12-04T10:30:00+08", price: 3610 },
              { code: "000001.SH", freq: "30m", at: "14:30", ts: "2026-12-04T14:30:00+08", price: 3620 },
              { code: "000001.SH", freq: "30m", at: "15:00", ts: "2026-12-04T15:00:00+08", price: 3630 },
            ];
      return { rows, rowCount: rows.length };
    }
    if (sql.includes("WITH legacy AS")) {
      if (options.reportRows === false) return { rows: [], rowCount: 0 };
      if (options.reportRows === "legacy") {
        return {
          rows: [reportRow({
            run_id: "1500", status: "success", formal: true, trigger_kind: "cron",
            target_date: "2026-11-20", for_date: "2026-11-21", analysis_at: "2026-11-20T07:10:00.000Z",
            market_as_of: null, headline: null,
            commentary: { summary: "旧协议正文：量能不足，维持震荡。" },
            data_gaps: ["QUOTE_BACKFILLED：2026-11-20 行情补录"], gaps_json: null, source: "legacy",
          })], rowCount: 1,
        };
      }
      if (options.reportRows === "empty-first") {
        // 最新一条只有空正文/空 JSON：不能挡住更早的可读报告
        return {
          rows: [
            reportRow({
              run_id: "1610", commentary: { summary: "   " }, indices: [],
              data_gaps: [], gaps_json: [], published_at: "2026-12-05T05:00:00.000Z",
            }),
            reportRow({
              run_id: "1609", commentary: {}, indices: [{ index_code: "000001.SH", trend_summary: "" }],
              data_gaps: [], gaps_json: [], published_at: "2026-12-05T04:55:00.000Z",
            }),
            reportRow({ run_id: "1607", published_at: "2026-12-05T04:41:00.000Z" }),
          ], rowCount: 3,
        };
      }
      if (options.reportRows === "projected") {
        // 没有盘面解读，但有可读的指数判断：投影一句摘要，不下发原始结构
        return {
          rows: [reportRow({
            run_id: "1606", status: "success", formal: true, trigger_kind: "cron",
            commentary: null,
            indices: [
              { index_code: "000001.SH", trend_summary: "缩量回踩 5 日线后企稳。午后看权重能否延续。", scenarios: [{ key: "base" }] },
              { index_code: "000300.SH", trend_summary: "权重偏强", scenarios: [] },
            ],
            data_gaps: [], gaps_json: [],
          })], rowCount: 1,
        };
      }
      if (options.reportRows === "intraday-first") {
        // 同一批里盘中结论比昨天的盘后更近：必须优先盘中
        return {
          rows: [
            reportRow({
              run_id: "1620", status: "success", formal: false, trigger_kind: "manual",
              session_phase: "intraday", target_date: TODAY, for_date: TODAY,
              analysis_at: "2026-12-05T06:40:00.000Z", market_as_of: "2026-12-05T06:40:00+08",
              commentary: { summary: "盘中缩量反弹，尾盘看权重能否封住缺口。" },
              data_gaps: [], gaps_json: [], published_at: "2026-12-05T06:45:00.000Z",
            }),
            reportRow({
              run_id: "1607", session_phase: "postclose",
              commentary: { summary: "昨日盘后：指数分化，权重护盘" },
              published_at: "2026-12-05T04:41:00.000Z",
            }),
          ], rowCount: 2,
        };
      }
      if (options.reportRows === "placeholder-first") {
        // 占位文本不算正文：跳过它，拿更早的真实报告
        return {
          rows: [
            reportRow({ run_id: "1621", commentary: { summary: "-" }, indices: [], published_at: "2026-12-05T05:00:00.000Z" }),
            reportRow({ run_id: "1607", published_at: "2026-12-05T04:41:00.000Z" }),
          ], rowCount: 2,
        };
      }
      return {
        rows: [reportRow({
          market_as_of: options.anchor === undefined ? "2026-12-04 15:00:00+08" : options.anchor,
        })], rowCount: 1,
      };
    }
    // 最新运行（失败只在“最近一次运行本身失败”时才报）
    if (sql.includes("JOIN job_definition d") && sql.includes("ORDER BY r.id DESC LIMIT 1")) {
      const status = options.lastRunStatus ?? "failed";
      return {
        rows: status === "failed"
          ? [{ id: "1609", status, target_date: "2026-12-05", finished_at: "2026-12-05T05:00:00.000Z",
            data_gaps: ["AGENT_EXECUTION_FAILED：本次运行异常结束，未生成报告"] }]
          : [{ id: "1609", status, target_date: "2026-12-05", finished_at: "2026-12-05T05:00:00.000Z", data_gaps: [] }],
        rowCount: 1,
      };
    }
    if (sql.includes("FROM market_news_snapshot s")) {
      if (options.newsFail) throw new Error("relation market_news_snapshot does not exist");
      if (options.snapshot === false) return { rows: [], rowCount: 0 };
      const kind = options.snapshot ?? "today";
      return {
        rows: [{
          id: "9",
          target_date: kind === "today" ? TODAY : "2026-12-04",
          captured_at: kind === "today" ? "2026-12-05T18:00:00+08"
            : kind === "future" ? "2026-12-06T09:00:00+08" : "2026-12-04T09:05:00+08",
          status: "success", market_bias: "mixed_negative", summary: "政策与外围分化，量能约束反弹",
          checked_codes: [], gaps: [],
        }], rowCount: 1,
      };
    }
    if (sql.includes("FROM market_news_item item")) return { rows: [], rowCount: 0 };
    // indexBoard 的行情行（只在 LEFT JOIN market_bar 的取数里命中）
    if (sql.includes("FROM market_instrument i") && sql.includes("LEFT JOIN market_bar")) {
      const codes = (params[0] as string[]) ?? [];
      return {
        rows: codes.map((code, index) => ({
          code, name: code,
          close: options.board ? options.board.close : 100 + index,
          prev_close: options.board ? options.board.prev_close : 99 + index,
        })), rowCount: codes.length,
      };
    }
    return { rows: [], rowCount: 0 };
  };
  return { pool: { query } as unknown as pg.Pool, queries, calls };
}

// ---------- 迁移定义 → 表列清单：把“引用了不存在的列”变成可回归的错误 ----------
// 仓库只带增量迁移（job_run / market_bar 等基线表不在其中），所以只对“迁移里完整建过”的表
// 做全列校验；错用 i.evidence_anchor_at 正属于这一类（analysis_run_index 由 0231 建表）。
const MIGRATION_DIR = resolve(__dirname, "../../migrations");

function migrationTables(): Map<string, Set<string>> {
  const tables = new Map<string, Set<string>>();
  for (const file of readdirSync(MIGRATION_DIR).filter((name) => name.endsWith(".sql")).sort()) {
    const sql = readFileSync(join(MIGRATION_DIR, file), "utf8");
    for (const match of sql.matchAll(/create\s+table\s+(?:if\s+not\s+exists\s+)?([a-z_][a-z0-9_]*)\s*\(([\s\S]*?)\)\s*;/giu)) {
      const table = match[1]!.toLowerCase();
      const columns = tables.get(table) ?? new Set<string>();
      for (const line of match[2]!.split("\n")) {
        const hit = /^\s*([a-z_][a-z0-9_]*)\s+/iu.exec(line);
        if (!hit) continue;
        const name = hit[1]!.toLowerCase();
        if (["primary", "foreign", "unique", "check", "constraint", "exclude", "like"].includes(name)) continue;
        columns.add(name);
      }
      tables.set(table, columns);
    }
    for (const match of sql.matchAll(/alter\s+table\s+(?:if\s+exists\s+)?([a-z_][a-z0-9_]*)\s+add\s+column\s+(?:if\s+not\s+exists\s+)?([a-z_][a-z0-9_]*)/giu)) {
      const table = match[1]!.toLowerCase();
      const columns = tables.get(table);
      // 只给“迁移里建过的表”补列；基线表不在这里做全列判断
      if (columns) columns.add(match[2]!.toLowerCase());
    }
  }
  return tables;
}

const SQL_KEYWORDS = new Set([
  "where", "on", "join", "left", "right", "inner", "outer", "cross", "full", "group", "order",
  "limit", "union", "select", "and", "or", "not", "null", "as", "set", "values", "when", "then",
  "else", "end", "from", "returning", "having", "offset", "using", "distinct",
]);

/** 校验 SQL 里 alias.column：别名指向迁移建过的表时，列必须真实存在。 */
function unknownColumns(sql: string, tables: Map<string, Set<string>>): string[] {
  const aliases = new Map<string, string>();
  const ctes = new Set<string>();
  for (const match of sql.matchAll(/with\s+(?:recursive\s+)?([a-z_][a-z0-9_]*)\s+as\s*\(/giu)) ctes.add(match[1]!.toLowerCase());
  for (const match of sql.matchAll(/\b(?:from|join)\s+([a-z_][a-z0-9_]*)(?:\s+(?:as\s+)?([a-z_][a-z0-9_]*))?/giu)) {
    const table = match[1]!.toLowerCase();
    const alias = (match[2] ?? match[1]!).toLowerCase();
    aliases.set(table, table);
    if (!SQL_KEYWORDS.has(alias)) aliases.set(alias, table);
  }
  const problems: string[] = [];
  for (const match of sql.matchAll(/\b([a-z_][a-z0-9_]*)\.([a-z_][a-z0-9_]*)\b/giu)) {
    const alias = match[1]!.toLowerCase();
    const column = match[2]!.toLowerCase();
    const table = aliases.get(alias);
    if (!table || ctes.has(table)) continue;
    const columns = tables.get(table);
    if (columns && !columns.has(column)) problems.push(`${alias}.${column}（${table} 无此列）`);
  }
  return problems;
}

describe("首页驾驶舱读面", () => {
  it("SQL 引用的列都对得上迁移定义（错用 i.evidence_anchor_at 会被卡住）", async () => {
    const { pool, queries } = fakePool({ points: "gapped" });
    await readHomeBriefing(pool, { now: NOW });
    const tables = migrationTables();
    // 关键事实：锚点列在 job_run（0239），目录表没有；目录表的 data_mode 来自 0240
    expect(tables.get("analysis_run_index")!.has("evidence_anchor_at")).toBe(false);
    expect(tables.get("analysis_run_index")!.has("data_mode")).toBe(true);
    // 校验器不能空转：造一条错用别名的 SQL 必须被抓到
    expect(unknownColumns("SELECT i.evidence_anchor_at FROM analysis_run_index i", tables))
      .toEqual(["i.evidence_anchor_at（analysis_run_index 无此列）"]);

    const problems = queries.flatMap((sql) => unknownColumns(sql, tables));
    expect(problems).toEqual([]);

    const reportSql = queries.find((sql) => sql.includes("WITH legacy AS"))!;
    expect(reportSql).toContain("r.evidence_anchor_at");
    expect(reportSql).not.toContain("i.evidence_anchor_at");
    // 复用域内公共表达式（兼容 artifacts[0] 与任务回执包装两种历史形态）
    expect(reportSql).toContain(ENVELOPE_SQL);
    expect(reportSql).toContain("artifacts->0->'expectation'");
    // 按发布时间 timestamptz 与数值 ID 排序，不转 text 再比较
    expect(reportSql).toMatch(/ORDER BY published_at DESC NULLS LAST, run_id DESC/u);
    expect(reportSql).not.toContain("published_at::text");
  });

  it("最近可读报告与最新失败分开，行情/消息各带自己的时点", async () => {
    const { pool, queries } = fakePool({ anchor: "2026-12-04 15:00:00+08", points: "gapped" });
    const data = await readHomeBriefing(pool, { now: NOW });

    expect(data.blocks.market.state).toBe("ok");
    expect(data.blocks.indices.state).toBe("ok");
    expect(data.blocks.news.state).toBe("ok");

    // 行情：过去的交易日给收盘业务时点，获取时间单列
    expect(data.indices[0]).toMatchObject({
      bar_date: D, as_of: `${D}T15:00:00+08:00`, price_source: "close", freq: "30m",
    });
    expect(data.indices[0]!.fetched_at).toBe("2026-12-04T04:38:50.000Z");
    expect(data.indices[0]!.coverage).toMatchObject({ bars: 4, first_at: "09:30", last_at: "13:30", breaks: 1 });
    expect(data.indices[0]!.segments).toHaveLength(2);
    expect(data.indices[0]!.gap).toContain("缺段不连线");
    expect(data.indices[2]!.points).toHaveLength(0);
    expect(data.main_index_code).toBe("000001.SH");

    expect(data.latest_market).toMatchObject({
      run_id: "1607", status: "partial", formal: false, trigger_kind: "manual",
      target_date: D, for_date: "2026-12-07", session_phase: "postclose",
      analysis_at: "2026-12-05T04:40:14.000Z",
      market_as_of: "2026-12-04T07:00:00.000Z",
      headline: "缩量整理", commentary: "指数分化，权重护盘", source: "pipeline",
      findings: ["权重护盘", "缩量", "外资流出"],
    });
    expect(data.latest_market!.material_gaps).toEqual([
      { code: "QUOTE_BACKFILLED", label: "2026-12-04 行情于 2026-12-05 补录", impact: null },
      { code: "agent:2 失败", label: "AGENT_EXECUTION_FAILED：分支执行异常", impact: null },
    ]);

    // 最新失败单列，带原编号与分析日，不替代最近可读报告
    expect(data.latest_failure).toMatchObject({
      run_id: "1609", status: "failed", target_date: "2026-12-05", code: "AGENT_EXECUTION_FAILED",
    });
    expect(data.latest_market!.run_id).not.toBe(data.latest_failure!.run_id);

    // 消息：当日已发布快照 → 按 market_bias 业务口径，时点是采集时刻
    expect(data.news_bias).toMatchObject({
      label: "偏空分化", as_of: "2026-12-05T10:00:00.000Z", target_date: TODAY, stale: false, previous: null,
    });

    // 只读、无快照/证据/日志、无逐磁贴 N+1
    const all = queries.join("\n");
    expect(all).not.toMatch(/analysis_snapshot|agent_tool_evidence/iu);
    expect(all).not.toMatch(/\b(INSERT|UPDATE|DELETE)\b/u);
    // 查询数是固定上限，不随运行数、标的数增长（防逐磁贴 N+1）：
    // 原三块 9 次 + 日历 1 次 + 板块目录 1 次 + 复盘产物与其任务运行 2 次 + 全池复核 1 次 + 自选报告与父任务 2 次。
    expect(queries.length).toBeLessThanOrEqual(18);
  });

  it("最近的真实盘中结论优先于更早的盘后；适用日与时段按原记录", async () => {
    const { pool } = fakePool({ reportRows: "intraday-first" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market).toMatchObject({
      run_id: "1620", session_phase: "intraday", formal: false, trigger_kind: "manual",
      target_date: TODAY, for_date: TODAY,
      commentary: "盘中缩量反弹，尾盘看权重能否封住缺口。",
      market_as_of: "2026-12-04T22:40:00.000Z",
    });
  });

  it("历史首页以所选日读取各区块并把分时裁到该日收盘", async () => {
    const { pool, calls } = fakePool({ snapshot: "old", lastRunStatus: "success" });
    const data = await readHomeBriefing(pool, { now: NOW, date: D });
    expect(data).toMatchObject({ view_date: D, historical: true, latest_market: { target_date: D }, news_bias: { target_date: D } });
    expect(Object.values(data.daily_results).map((item) => item?.target_date)).toEqual([D, D, D]);
    expect(data.sector_today?.target_date).toBe(D);
    const params = (fragment: string) => calls.find(({ sql }) => sql.includes(fragment))?.params;
    expect(params("WITH legacy AS")?.slice(1)).toEqual([D, true]);
    expect(params("FROM market_news_snapshot s")).toEqual([D]);
    expect(params("b.bar_time <=")?.slice(1)).toEqual([D, new Date(`${D}T15:00:00+08:00`)]);
  });

  it("占位正文不挡更早的真实历史", async () => {
    const { pool } = fakePool({ reportRows: "placeholder-first" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market?.run_id).toBe("1607");
    expect(data.latest_market?.commentary).toBe("指数分化，权重护盘");
  });

  it("空正文/空 JSON 在 SQL 层就被筛掉，再排序取首条（20 条空壳不占窗口）", async () => {
    const { pool, queries } = fakePool({ reportRows: false });
    await readHomeBriefing(pool, { now: NOW });
    const sql = queries.find((item) => item.includes("WITH legacy AS"))!;
    // 只收真实业务类型：盘中/盘后；复盘、盘前调整不混正文
    expect(sql).toContain("m.kind IN ('postclose', 'intraday')");
    expect(sql).toContain("l.envelope->>'kind' IN ('postclose', 'intraday')");
    expect(sql).not.toContain("m.kind = 'postclose' ");
    // 有效正文先筛，再排序取首条；LIMIT 不是窗前的 20 条
    const bodyAt = sql.indexOf("btrim(m.commentary_json->>'summary')");
    const orderAt = sql.indexOf("ORDER BY published_at");
    expect(bodyAt).toBeGreaterThan(0);
    expect(orderAt).toBeGreaterThan(bodyAt);
    expect(sql).toContain("LIMIT 5");
    expect(sql).not.toContain("LIMIT 20");
  });

  it("空正文/空 JSON 不挡次新可读报告", async () => {
    const { pool } = fakePool({ reportRows: "empty-first" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market).toMatchObject({ run_id: "1607", commentary: "指数分化，权重护盘" });
  });

  it("没有盘面解读但有可读指数判断：投影一句摘要，不下发原始结构", async () => {
    const { pool } = fakePool({ reportRows: "projected" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market).toMatchObject({
      run_id: "1606",
      commentary: "上证指数：缩量回踩 5 日线后企稳",
    });
    const json = JSON.stringify(data.latest_market);
    expect(json).not.toContain("trend_summary");
    expect(json).not.toContain("scenarios");
  });

  it("兼容旧协议可读报告：没有统一目录行也能读，行情锚点为空就明示", async () => {
    const { pool } = fakePool({ reportRows: "legacy" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market).toMatchObject({
      run_id: "1500", source: "legacy", formal: true, target_date: "2026-11-20",
      for_date: "2026-11-21", commentary: "旧协议正文：量能不足，维持震荡。", market_as_of: null,
    });
  });

  it("更早已被成功覆盖的失败不再当作当前失败", async () => {
    const { pool } = fakePool({ lastRunStatus: "success" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_failure).toBeNull();
  });

  it("非当日/未来采集的消息快照只按它自己的时点列为历史，当前偏向标未知", async () => {
    for (const kind of ["old", "future"] as const) {
      const { pool } = fakePool({ snapshot: kind });
      const data = await readHomeBriefing(pool, { now: NOW });
      expect(data.news_bias.label, kind).toBe("未知");
      expect(data.news_bias.as_of, kind).toBeNull();
      expect(data.news_bias.previous?.target_date, kind).toBe("2026-12-04");
      expect(data.blocks.news.state, kind).toBe("empty");
    }
    // 未来采集时间不能被当成“当天新鲜”
    const { pool } = fakePool({ snapshot: "future" });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.news_bias.previous?.captured_at).toBe("2026-12-06T01:00:00.000Z");
  });

  it("无可读报告/失败/消息：返回空态而不是造时间或点位", async () => {
    const { pool } = fakePool({ reportRows: false, lastRunStatus: "success", snapshot: false, points: false });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market).toBeNull();
    expect(data.latest_failure).toBeNull();
    expect(data.news_bias).toEqual({ label: "未知", as_of: null, summary: null, target_date: null, stale: true, previous: null });
    expect(data.indices.every((item) => item.points.length === 0)).toBe(true);
    expect(data.main_index_code).toBeNull();
  });

  it("当日行情：价、涨跌、时点都取最后一根合格分时，不混用日线收盘", async () => {
    const intradayNow = new Date("2026-12-05T02:30:00.000Z"); // 上海 10:30
    const { pool } = fakePool({
      barDate: TODAY, points: "today",
      // 日线收盘 4000 与最后分时 3610 不同：必须成对取分时值，并用已核前收 3600 重算涨跌
      board: { close: 4000, prev_close: 3600 },
    });
    const data = await readHomeBriefing(pool, { now: intradayNow });
    expect(data.indices[0]).toMatchObject({
      bar_date: TODAY, price: 3610, price_source: "intraday",
      as_of: "2026-12-05T02:30:00.000Z", change_pct: 0.28,
    });
    // 只有日线、没有真实分时：价照给，但收盘时点未记录，不贴 15:00
    const noPoints = await readHomeBriefing(fakePool({ barDate: TODAY, points: false }).pool, { now: intradayNow });
    expect(noPoints.indices[0]).toMatchObject({
      bar_date: TODAY, price: 100, price_source: "day", as_of: null,
    });
    expect(noPoints.indices[0]!.fetched_at).toBe("2026-12-04T04:38:50.000Z");
  });

  it("只有合格分时、没有日线也能给出同日价格与时点", async () => {
    const { pool } = fakePool({
      barDate: TODAY, points: "today",
      board: { close: null, prev_close: 3600 },
    });
    const data = await readHomeBriefing(pool, { now: new Date("2026-12-05T02:30:00.000Z") });
    expect(data.indices[0]).toMatchObject({
      price: 3610, price_source: "intraday", as_of: "2026-12-05T02:30:00.000Z", change_pct: 0.28,
    });
  });

  it("当前交易日以完整五分钟线为底，追加盘中报价且跳过尚未完成的区间", async () => {
    const { pool } = fakePool({ barDate: TODAY, points: false, board: { close: 4000, prev_close: 3600 } });
    const code = "000001.SH";
    const now = new Date(`${TODAY}T09:42:15+08:00`);
    const data = await readHomeBriefing(pool, { now, live: async () => ({
      bars: ["09:35", "09:40", "09:45"].map((at) => ({ code, freq: "5m", time: `${TODAY}T${at}:00+08:00`, price: 3605 })),
      quotes: [{ code, time: `${TODAY}T09:42:14+08:00`, price: 3610, prev_close: 3600 }],
      fetched_at: now.toISOString(),
    }) });
    expect(data.refresh_indices).toBe(true);
    expect(data.indices[0]).toMatchObject({ bar_date: TODAY, freq: "5m", price_source: "quote", price: 3610,
      points: [{ at: "09:35", price: 3605 }, { at: "09:40", price: 3605 }, { at: "09:42", price: 3610 }],
      coverage: { bars: 2, breaks: 0 }, change_pct: 0.28 });
  });

  it("未来日期与未来分时不参与：行情日不晚于今天，翻页上界是 now", async () => {
    const { pool, queries } = fakePool({ barDate: TODAY, points: "today" });
    await readHomeBriefing(pool, { now: new Date("2026-12-05T02:30:00.000Z") });
    const daySql = queries.find((sql) => sql.includes("max(d)::text AS d"))!;
    // 最新行情日由日线与分时合并后再卡“不晚于今天”
    expect(daySql).toContain("UNION ALL");
    expect(daySql).toContain("WHERE s.d <= $2::date");
    const pointsSql = queries.find((sql) => sql.includes("freq IN ('30m', '60m')") && sql.includes("bar_time <="))!;
    expect(pointsSql).toContain("b.bar_time <= $3::timestamptz");
  });

  it("分时只保留交易时段内的点：午休、收盘后、未来时点都过滤", async () => {
    const data = await readHomeBriefing(fakePool({ barDate: TODAY, points: "outside" }).pool,
      { now: new Date("2026-12-05T02:30:00.000Z") });
    expect(data.indices[0]!.points).toEqual([{ at: "10:30", price: 3620 }]);
    expect(data.indices[0]!.as_of).toBe("2026-12-05T02:30:00.000Z");
  });

  it("缺 price 的指数不给虚假收盘时点", async () => {
    const { pool } = fakePool({ points: false });
    const data = await readHomeBriefing(pool, { now: NOW });
    for (const item of data.indices) {
      if (item.price === null) expect(item.as_of).toBeNull();
    }
  });

  it("单一区块失败不抹掉其它区块：行情查询抛错时报告与消息仍可读", async () => {
    const { pool } = fakePool({ indicesFail: true });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.indices).toEqual({ state: "error", message: "行情区读取失败，可稍后重试" });
    expect(data.indices.every((item) => item.price === null && item.points.length === 0)).toBe(true);
    expect(data.main_index_code).toBeNull();
    expect(data.blocks.market.state).toBe("ok");
    expect(data.latest_market?.run_id).toBe("1607");
    expect(data.blocks.news.state).toBe("ok");
    // 页面文案不携带内部错误细节
    expect(JSON.stringify(data)).not.toContain("ECONNREFUSED");
  });

  it("消息区失败只影响消息区", async () => {
    const { pool } = fakePool({ newsFail: true });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.news).toEqual({ state: "error", message: "消息区读取失败，可稍后重试" });
    expect(data.news_bias).toEqual({ label: "未知", as_of: null, summary: null, target_date: null, stale: true, previous: null });
    expect(data.blocks.market.state).toBe("ok");
    expect(JSON.stringify(data)).not.toContain("market_news_snapshot");
  });

  it("今日关注板块随同一次 briefing 返回：按日历取上一开市日的适用批次，不再发请求", async () => {
    const { pool, queries } = fakePool({
      sectorRuns: [{
        run_id: "1540", status: "success", session_phase: null, trigger_kind: "cron", pipeline_protocol: null,
        formal: false, finished_at: "2026-11-30 17:56:00+08", index_for_date: null, facts_for_date: "2026-12-05",
        has_frozen_facts: true, published: false,
      }],
      sectorArtifact: {
        kind: "agent_branches", business_key: "workbench_sector_analysis:2026-12-03:abc",
        slots: {
          v2: { agent_id: "2", agent_version_id: "v2", version_no: 2, status: "success", attempts: 1, error: null,
            output: { sectors: [{ board_code: "881155.TI", board_name: "银行" }], instruments: [{ code: "601166.SH" }] }, updated_at: "" },
          v3: { agent_id: "3", agent_version_id: "v3", version_no: 1, status: "failed", attempts: 1, output: null, error: "分支失败：x", updated_at: "" },
        },
      },
    });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.sector_today).toEqual({ state: "ok", message: null });
    expect(data.sector_today).toMatchObject({
      status: "partial", target_date: TODAY, produced_date: "2026-12-03", run_id: "1540",
      branches_total: 2, branches_done: 1, candidates: 1, link: "/sectors?date=2026-12-03&run=1540",
    });
    // 日历整次请求只读一次，板块块沿用既有板块分支读法
    expect(queries.filter((sql) => sql.includes("AS is_open"))).toHaveLength(1);
    expect(queries.filter((sql) => sql.includes("i.domain = 'sector'"))).toHaveLength(1);
  });

  it("今日关注板块：日历读失败只影响板块块，报告、行情、消息照常；不把内部错误带进页面", async () => {
    const { pool } = fakePool({ day: false });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.sector_today).toEqual({ state: "error", message: "今日关注板块读取失败，可稍后重试" });
    expect(data.sector_today).toBeNull();
    expect(data.blocks.market.state).toBe("ok");
    expect(data.blocks.indices.state).toBe("ok");
    expect(data.blocks.news.state).toBe("ok");
    expect(JSON.stringify(data)).not.toContain("market_trading_day");
  });

  it("今日关注板块：今天休市或日历未确认时不翻运行，也不拿别的交易日顶替", async () => {
    const runs = [{ run_id: "1540", status: "success", facts_for_date: TODAY, has_frozen_facts: true, published: false }];
    const closed = await readHomeBriefing(fakePool({ day: { is_open: false, prev_open: "2026-12-04" }, sectorRuns: runs }).pool, { now: NOW });
    expect(closed.blocks.sector_today.state).toBe("empty");
    expect(closed.sector_today).toMatchObject({ status: "unpublished", reason: "market_closed", produced_date: null, candidates: null });
    const unconfirmed = await readHomeBriefing(fakePool({ day: { is_open: null, prev_open: "2026-12-04" }, sectorRuns: runs }).pool, { now: NOW });
    expect(unconfirmed.sector_today).toMatchObject({ status: "unpublished", reason: "calendar_unconfirmed", run_id: null });
  });

  it("当日结果：复盘、全池复核、自选研究随同一次 briefing 返回，各带原号链接", async () => {
    const { pool } = fakePool({
      recap: [{ run_id: "1500", envelope: {
        kind: "recap", formal: true, artifact_class: "formal", target_date: TODAY,
        deviations: ["上证指数：预期高开震荡，实际低开低走。"], facts: [{ code: "000001.SH" }], gaps: [],
      } }],
      poolRows: [{
        run_id: "1620", status: "partial", trigger_kind: "cron",
        artifact: { kind: "pool_review", business_key: `pool_review:${TODAY}`, date: TODAY, entries: {
          a: { state: "success", verdict: "revalidated" }, b: { state: "pending", verdict: "pending" },
        } },
      }],
      watchRows: [
        {
          run_id: "1725", status: "success", trigger_kind: "manual", business_key: `workbench_watch_research:manual:${TODAY}:7:abc`,
          // 分支真有正文才算一份可读报告
          report: { kind: "agent_branches", slots: { v1: { agent_id: "3", status: "success", output: { text: "趋势未破，等回踩。" } } } },
        },
        { run_id: "1720", status: "failed", trigger_kind: "cron", business_key: `workbench_watch_research:cron:${TODAY}:9:abc` },
      ],
    });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.recap).toEqual({ state: "ok", message: null });
    expect(data.blocks.pool_review).toEqual({ state: "ok", message: null });
    expect(data.blocks.watch_research).toEqual({ state: "ok", message: null });
    expect(data.daily_results.recap).toMatchObject({
      status: "published", run_id: "1500", deviations: 1, link: `/expectation?date=${TODAY}&run=1500#recap`,
    });
    expect(data.daily_results.pool_review).toMatchObject({
      status: "partial", run_id: "1620", counts: { total: 2, success: 1, pending: 1, failed: 0 },
      link: "/tasks?code=workbench_pool_review&run=1620",
    });
    // 链接按原标的 ID 与原运行号给；假池里没有这条标的记录，代码保持未知而不是编一个
    expect(data.daily_results.watch_research).toMatchObject({
      status: "partial", reports: { total: 2, success: 1, failed: 1 }, item_id: "7", instrument_code: null,
      link: `/watch?item=7&date=${TODAY}&run=1725`,
    });
    expect(JSON.stringify(data)).not.toContain("undefined");
  });

  it("当日结果：一块读失败只影响这一块，其它块与原三区照常", async () => {
    const { pool } = fakePool({ poolFail: true });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.blocks.pool_review).toEqual({ state: "error", message: "关注池复核读取失败，可稍后重试" });
    expect(data.daily_results.pool_review).toBeNull();
    expect(data.blocks.recap.state).toBe("empty");
    expect(data.daily_results.recap).toMatchObject({ status: "unpublished" });
    expect(data.blocks.watch_research.state).toBe("empty");
    expect(data.blocks.market.state).toBe("ok");
    expect(data.blocks.sector_today.state).toBe("empty");
    expect(JSON.stringify(data)).not.toContain("job_run does not exist");
  });

  it("当日结果：没有产物时保持未知计数，不显示成零", async () => {
    const { pool } = fakePool({});
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.daily_results.recap).toMatchObject({ status: "unpublished", deviations: null, summary: null, link: null });
    expect(data.daily_results.pool_review).toMatchObject({ status: "unpublished", counts: null });
    expect(data.daily_results.watch_research).toMatchObject({ status: "unpublished", reports: null });
  });

  it("真实库返回 Date 时 analysis_at 仍转成 ISO，不退化成本地化字符串", async () => {
    const { pool } = fakePool({});
    // pg 的 timestamptz 会给 Date 对象，读面必须统一成 ISO
    const patched = await readHomeBriefing({
      query: async (sql: string, params?: unknown[]) => {
        const result = await (pool as unknown as { query: (s: string, p?: unknown[]) => Promise<{ rows: unknown[]; rowCount: number }> }).query(sql, params);
        if (sql.includes("WITH legacy AS")) {
          result.rows = result.rows.map((row) => ({
            ...(row as Record<string, unknown>),
            analysis_at: new Date("2026-12-05T04:40:14.000Z"),
          }));
        }
        return result;
      },
    } as unknown as pg.Pool, { now: NOW });
    expect(patched.latest_market!.analysis_at).toBe("2026-12-05T04:40:14.000Z");
  });

  it("旧报告没有绑定行情锚点时 market_as_of 为 null，不拿分析时点顶替", async () => {
    const { pool } = fakePool({ anchor: null });
    const data = await readHomeBriefing(pool, { now: NOW });
    expect(data.latest_market!.market_as_of).toBeNull();
    expect(data.latest_market!.analysis_at).toBe("2026-12-05T04:40:14.000Z");
  });
});
