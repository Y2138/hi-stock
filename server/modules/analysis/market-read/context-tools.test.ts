// 大盘补充读面（分时量价、市场广度）：覆盖/时段/可得时刻与证据回放。
// 分时与广度直接调用生产 accessor（对假库发真实 SQL），再用假证据存取验证落账与回放。

import { describe, expect, it } from "vitest";
import {
  BREADTH_TOOL, INTRADAY_TOOL, MESSAGES_TOOL, createContextReaders, readIndexIntradayTool,
  readMarketBreadthTool, readPostcloseMessagesTool, type ContextRuntime,
} from "./context-tools.js";
import {
  intradayMarketCoverage, marketBreadth, postcloseMessagesAt, resolveHistoricalMessageCutoff,
  summarizeSectorDigest,
} from "../../workbench/market-facts.js";
import { evidenceRequestHash } from "../../../agent/evidence/store.js";

const TRADE_DATE = "2026-12-03";
const CODES = ["000001.SH", "000300.SH", "000852.SH", "399006.SZ", "000688.SH", "000016.SH", "000905.SH", "399001.SZ"];
const ANCHOR = `${TRADE_DATE}T15:00:00+08:00`;
const CUTOFF = "2026-12-04T10:00:00.000Z";
const FETCHED = "2026-12-03T08:30:00+00:00";

function runtime(mode: "first" | "replay_only" = "first"): ContextRuntime {
  return {
    pool: {}, runId: "1", branchId: "agent:1", attempt: 1,
    scopeKey: `market:${TRADE_DATE}`, mode, anchorAt: ANCHOR, cutoffAt: CUTOFF,
    tradeDate: TRADE_DATE, authorizedCodes: CODES,
  };
}

function fakePool(routes: Array<{ match: RegExp; rows: unknown[] }>) {
  return {
    query: async (sql: string) => {
      const route = routes.find((item) => item.match.test(sql.replace(/\s+/g, " ")));
      return { rows: route?.rows ?? [], rowCount: route?.rows.length ?? 0 };
    },
  } as never;
}

function store() {
  const rows: Array<Record<string, unknown>> = [];
  return {
    rows,
    recordEvidence: async (_db: unknown, input: Record<string, unknown>) => {
      const row = {
        metric_id: String(rows.length + 1), replayed: false, ...input,
        requestHash: evidenceRequestHash(input.request as never),
      };
      rows.push(row);
      return row as never;
    },
    readEvidence: async (_db: unknown, input: Record<string, unknown>) =>
      (rows.find((row) => row.toolName === input.toolName && row.requestHash === input.requestHash) as never) ?? null,
  };
}

const intradayRow = (overrides: Record<string, unknown>) => ({
  code: "000001.SH", name: "上证指数", freq: "30m", bar_time: `${TRADE_DATE} 09:30`,
  open: 1, high: 2, low: 1, close: 2, volume: 10, turnover: 100, fetched_at: FETCHED,
  ...overrides,
});

const intradayPool = (rows: unknown[]) => fakePool([
  { match: /freq IN \('30m', '60m'\)/, rows },
]);

const START_LABELS = ["09:30", "10:00", "10:30", "11:00", "13:00", "13:30", "14:00", "14:30"];
const END_LABELS = ["10:00", "10:30", "11:00", "11:30", "13:30", "14:00", "14:30", "15:00"];

const rowsAt = (labels: string[], freq: "30m" | "60m" = "30m") =>
  labels.map((hhmm) => intradayRow({ freq, bar_time: `${TRADE_DATE} ${hhmm}` }));

describe("分时覆盖（生产 accessor）", () => {
  it("完整开始标与完整结束标规范化一致：同样 8 段、同样 ref", async () => {
    const startResult = await intradayMarketCoverage(
      intradayPool(rowsAt(START_LABELS)), TRADE_DATE, "Asia/Shanghai", { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const endResult = await intradayMarketCoverage(
      intradayPool(rowsAt(END_LABELS)), TRADE_DATE, "Asia/Shanghai", { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    for (const result of [startResult, endResult]) {
      const sh = result.indices.find((index) => index.code === "000001.SH")!;
      expect(sh.freq).toBe("30m");
      expect(sh.status).toBe("covered");
      expect(sh.expected_bars).toBe(8);
      expect(sh.covered_bars).toBe(8);
      const points = result.segments.find((segment) => segment.code === "000001.SH")!.points;
      expect(points.map((point) => point.time)).toEqual(
        START_LABELS.map((hhmm) => `${TRADE_DATE} ${hhmm}`),
      );
    }
    // 语义不同但区间相同：ref 一致，且都不借日线
    const startPoints = startResult.segments.find((s) => s.code === "000001.SH")!.points;
    const endPoints = endResult.segments.find((s) => s.code === "000001.SH")!.points;
    expect(endPoints.map((point) => point.ref)).toEqual(startPoints.map((point) => point.ref));
    expect(startResult.indices.find((i) => i.code === "000001.SH")!.label_semantics).toBe("start");
    expect(endResult.indices.find((i) => i.code === "000001.SH")!.label_semantics).toBe("end");
    expect(JSON.stringify(startResult)).not.toContain("market_bar:000001.SH");
  });

  it("结束制 15:00 是合法收盘段；开始制混入 15:00 整组不合格", async () => {
    const endOnly = await intradayMarketCoverage(
      intradayPool(rowsAt(END_LABELS)), TRADE_DATE, "Asia/Shanghai", { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const points = endOnly.segments.find((s) => s.code === "000001.SH")!.points;
    expect(points.at(-1)!.time).toBe(`${TRADE_DATE} 14:30`);
    expect(endOnly.indices.find((i) => i.code === "000001.SH")!.covered_bars).toBe(8);

    const mixed = await intradayMarketCoverage(
      intradayPool(rowsAt([...START_LABELS, "15:00"])), TRADE_DATE, "Asia/Shanghai",
      { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const sh = mixed.indices.find((i) => i.code === "000001.SH")!;
    expect(sh.status).toBe("ambiguous");
    expect(sh.freq).toBeNull();
    expect(mixed.segments).toHaveLength(0);
    expect(mixed.gaps.join()).toContain("LABEL_SEMANTICS_AMBIGUOUS");

    // 反向混标同样不合格：结束标 + 开始独占标 09:30
    const reverse = await intradayMarketCoverage(
      intradayPool(rowsAt([...END_LABELS, "09:30"])), TRADE_DATE, "Asia/Shanghai",
      { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    expect(reverse.indices.find((i) => i.code === "000001.SH")!.status).toBe("ambiguous");
    expect(reverse.segments).toHaveLength(0);
  });

  it("早锚点拒未完成段：结束时刻晚于锚点的段不纳入", async () => {
    const result = await intradayMarketCoverage(
      intradayPool(rowsAt(END_LABELS)), TRADE_DATE, "Asia/Shanghai",
      { anchorAt: `${TRADE_DATE}T14:00:00+08:00`, cutoff: CUTOFF },
    );
    const sh = result.indices.find((i) => i.code === "000001.SH")!;
    // 结束于 14:00 前应有 6 段（10:00/10:30/11:00/11:30/13:30/14:00）
    expect(sh.expected_bars).toBe(6);
    expect(sh.covered_bars).toBe(6);
    const points = result.segments.find((s) => s.code === "000001.SH")!.points;
    // 14:30 结束与 15:00 结束两段未完成，最后纳入的是 13:30 起的段
    expect(points.map((point) => point.time)).not.toContain(`${TRADE_DATE} 14:00`);
    expect(points.at(-1)!.time).toBe(`${TRADE_DATE} 13:30`);
  });

  it("部分且不可判定：只有中间时段标签，整组不写合格证据", async () => {
    const result = await intradayMarketCoverage(
      intradayPool(rowsAt(["10:00", "10:30"])), TRADE_DATE, "Asia/Shanghai",
      { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const sh = result.indices.find((i) => i.code === "000001.SH")!;
    expect(sh.status).toBe("ambiguous");
    expect(sh.freq).toBeNull();
    expect(result.segments).toHaveLength(0);
    expect(result.gaps.join()).toContain("LABEL_SEMANTICS_AMBIGUOUS");
  });

  it("一根 30m 不冒充全天：只有 15:00 时记 1/8 部分覆盖，缺量额单独计", async () => {
    const result = await intradayMarketCoverage(
      intradayPool([intradayRow({ bar_time: `${TRADE_DATE} 15:00`, volume: null, turnover: null })]),
      TRADE_DATE, "Asia/Shanghai", { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const sh = result.indices.find((i) => i.code === "000001.SH")!;
    expect(sh.status).toBe("partial");
    expect(sh.covered_bars).toBe(1);
    expect(sh.missing_volume).toBe(1);
    expect(sh.missing_turnover).toBe(1);
    expect(result.gaps.join()).toContain("COVERAGE_PARTIAL");
    expect(result.gaps.join()).toContain("VOLUME_MISSING");
    expect(result.coverage.total_indices).toBe(CODES.length);
    expect(result.coverage.by_freq["30m"].covered_bars).toBe(1);
    // 没有分时数据的指数是 missing，不是 ambiguous，也不被汇总静默排除
    const untouched = result.indices.filter((index) => index.code !== "000001.SH");
    expect(untouched.length).toBe(CODES.length - 1);
    expect(untouched.every((index) => index.status === "missing" && index.freq === null)).toBe(true);
  });

  it("30m 不合格不遮住合格 60m 回退；汇总按频率分开", async () => {
    // 30m 只有无法判定的中间标签；60m 是完整结束标
    const rows = [
      ...rowsAt(["10:00", "10:30"], "30m"),
      ...["10:30", "11:30", "14:00", "15:00"].map((hhmm) =>
        intradayRow({ freq: "60m", bar_time: `${TRADE_DATE} ${hhmm}` })),
    ];
    const result = await intradayMarketCoverage(
      intradayPool(rows), TRADE_DATE, "Asia/Shanghai", { anchorAt: ANCHOR, cutoff: CUTOFF },
    );
    const sh = result.indices.find((i) => i.code === "000001.SH")!;
    expect(sh.freq).toBe("60m");
    expect(sh.label_semantics).toBe("end");
    expect(sh.covered_bars).toBe(4);
    expect(result.coverage.by_freq["60m"].indices).toBe(1);
    expect(result.coverage.by_freq["60m"].covered_bars).toBe(4);
    expect(result.coverage.by_freq["30m"].indices).toBe(0);
    expect(result.gaps.join()).toContain("LABEL_SEMANTICS_AMBIGUOUS：000001.SH 30m");
    // 缺数据的指数仍计入总数，不静默消失
    expect(result.coverage.total_indices).toBe(CODES.length);
    expect(result.coverage.covered_indices).toBe(1);
  });
});

describe("市场广度（生产 accessor）", () => {
  it("晚到前收计入缺数而非被丢弃：分开返回今日样本、缺前收、晚到与可比", async () => {
    const pool = fakePool([
      { match: /max\(trade_date\)/, rows: [{ d: "2026-12-02" }] },
      {
        match: /AS ret, today\.fetched_at/,
        rows: [
          { ret: 1.2, today_fetched: FETCHED, prev_fetched: FETCHED, prev_close: 100 },
          { ret: null, today_fetched: FETCHED, prev_fetched: "2026-12-04T11:00:00+00:00", prev_close: 100 },
          { ret: null, today_fetched: FETCHED, prev_fetched: null, prev_close: null },
        ],
      },
      { match: /WITH universe AS/, rows: [{ universe: "100", comparable: "40" }] },
    ]);
    const breadth = await marketBreadth(pool, TRADE_DATE, CUTOFF);
    expect(breadth.today_total).toBe(3);
    expect(breadth.comparable).toBe(1);
    expect(breadth.missing).toBe(2);
    expect(breadth.prev_late).toBe(1);
    expect(breadth.prev_missing).toBe(1);
    expect(breadth.flat).toBe(0);
    expect(breadth.universe).toBe(100);
    expect(breadth.coverage_ratio).toBe(0.4);
    expect(breadth.source_available_at).toEqual({ earliest: FETCHED, latest: FETCHED });
    expect(breadth.note).toContain("截止后才可得 1 只");
  });

  it("没有可信母集时不给比例", async () => {
    const pool = fakePool([
      { match: /max\(trade_date\)/, rows: [{ d: "2026-12-02" }] },
      { match: /AS ret, today\.fetched_at/, rows: [{ ret: 0.5, today_fetched: FETCHED, prev_fetched: FETCHED, prev_close: 10 }] },
      { match: /WITH universe AS/, rows: [{ universe: "0", comparable: "0" }] },
    ]);
    const breadth = await marketBreadth(pool, TRADE_DATE, CUTOFF);
    expect(breadth.universe).toBeNull();
    expect(breadth.coverage_ratio).toBeNull();
  });
});

describe("补充工具（生产 accessor + 假证据存取）", () => {
  it("分时：覆盖与缺口进 payload，refs 含段与时刻；先落账", async () => {
    const storeFake = store();
    const readers = createContextReaders(intradayPool([intradayRow({ bar_time: `${TRADE_DATE} 15:00` })]));
    const outcome = await readIndexIntradayTool(runtime(), {
      ...readers,
      recordEvidence: storeFake.recordEvidence as never,
      readEvidence: storeFake.readEvidence as never,
    });
    expect(outcome.ok).toBe(true);
    const payload = outcome.payload as {
      coverage: {
        covered_indices: number; total_indices: number;
        by_freq: Record<"30m" | "60m", { indices: number; covered_bars: number; expected_bars: number }>;
      };
      indices: Array<{ code: string; status: string }>;
      refs: string[];
      session_rule: string;
      source_available_at: { latest: string | null };
      availability_note: string;
    };
    expect(payload.coverage.by_freq["30m"].expected_bars).toBe(8);
    expect(payload.coverage.by_freq["30m"].covered_bars).toBe(1);
    expect(payload.refs).toContain(`intraday_30m:000001.SH:${TRADE_DATE}`);
    expect(payload.refs).toContain(`intraday_30m:000001.SH:${TRADE_DATE}:14:30`);
    expect(payload.session_rule).toContain("09:30-11:30");
    expect(payload.source_available_at.latest).toBe(FETCHED);
    expect(payload.availability_note).toContain("抓取时间");
    expect(storeFake.rows).toHaveLength(1);
    expect((storeFake.rows[0]!.availableAt as Date).toISOString()).toBe(new Date(FETCHED).toISOString());
    expect(storeFake.rows[0]!.toolName).toBe(INTRADAY_TOOL);
  });

  it("广度：覆盖样本口径与晚到前收缺口进 payload", async () => {
    const storeFake = store();
    const pool = fakePool([
      { match: /max\(trade_date\)/, rows: [{ d: "2026-12-02" }] },
      {
        match: /AS ret, today\.fetched_at/,
        rows: [
          { ret: -0.4, today_fetched: FETCHED, prev_fetched: FETCHED, prev_close: 10 },
          { ret: null, today_fetched: FETCHED, prev_fetched: "2026-12-04T11:00:00+00:00", prev_close: 10 },
        ],
      },
      { match: /WITH universe AS/, rows: [{ universe: "100", comparable: "80" }] },
    ]);
    const readers = createContextReaders(pool);
    const outcome = await readMarketBreadthTool(runtime(), {
      ...readers,
      recordEvidence: storeFake.recordEvidence as never,
      readEvidence: storeFake.readEvidence as never,
    });
    const payload = outcome.payload as {
      coverage: { today_bars: number; comparable: number; prev_late: number; universe: number };
      gaps: string[];
      refs: string[];
      scope: string;
    };
    expect(payload.coverage).toMatchObject({ today_bars: 2, comparable: 1, prev_late: 1, universe: 100 });
    expect(payload.gaps.join()).toContain("COVERAGE_PARTIAL");
    expect(payload.refs).toEqual([`market_breadth:all:${TRADE_DATE}`]);
    expect(payload.scope).toContain("不当平盘");
    expect(storeFake.rows[0]!.toolName).toBe(BREADTH_TOOL);
    expect((storeFake.rows[0]!.availableAt as Date).toISOString()).toBe(new Date(FETCHED).toISOString());
  });

  it("回放命中零取数；replay_only 未命中报缺且零取数", async () => {
    const storeFake = store();
    const readers = createContextReaders(intradayPool([intradayRow({ bar_time: `${TRADE_DATE} 15:00` })]));
    const deps = {
      ...readers,
      recordEvidence: storeFake.recordEvidence as never,
      readEvidence: storeFake.readEvidence as never,
    };
    const first = await readIndexIntradayTool(runtime(), deps);
    expect(first.ok).toBe(true);
    const replay = await readIndexIntradayTool(runtime("replay_only"), deps);
    expect(replay.ok).toBe(true);
    expect(storeFake.rows).toHaveLength(1);

    const empty = store();
    const miss = await readIndexIntradayTool(runtime("replay_only"), {
      ...readers, recordEvidence: empty.recordEvidence as never, readEvidence: empty.readEvidence as never,
    });
    expect(miss.ok).toBe(false);
    expect((miss.payload as { error: string }).error).toBe("EVIDENCE_NOT_FOUND");
    expect(empty.rows).toHaveLength(0);
  });

  it("读服务失败：不落证据，返回读取失败", async () => {
    const storeFake = store();
    const outcome = await readMarketBreadthTool(runtime(), {
      readBreadth: async () => { throw new Error("db down"); },
      recordEvidence: storeFake.recordEvidence as never,
      readEvidence: storeFake.readEvidence as never,
    });
    expect(outcome.ok).toBe(false);
    expect((outcome.payload as { error: string }).error).toBe("MARKET_READ_FAILED");
    expect(storeFake.rows).toHaveLength(0);
  });
});

// 大盘 2.0 第二批：板块摘要与已核消息的覆盖/历史截止语义（离线，不连库、不出站）。

const D = "2026-12-03";

function fakeNewsPool(rows: Array<{
  id: string; title: string; source: string; published_at: string | null; fetched_at: string;
  impact?: string; expires_at?: string | null;
}>) {
  return {
    query: async (sql: string, params: unknown[] = []) => {
      const text = sql.replace(/\s+/g, " ");
      // 正文与计数都只传一个截止参数（$1），不再有未定型的 $2
      const main = text.includes("btrim(source_name) <> ''");
      const cutoff = new Date(String(params[0])).getTime();
      if (text.includes("count(*) FILTER")) {
        const unverified = rows.filter((row) => {
          const fetched = new Date(row.fetched_at).getTime();
          // 截止时已入库、但缺发布时间或来源；发布晚于截止的不算“当时未核”
          if (row.published_at !== null && new Date(row.published_at).getTime() > cutoff) return false;
          return fetched <= cutoff && fetched >= cutoff - 36 * 3600_000
            && (row.published_at === null || !row.source);
        }).length;
        const late = rows.filter((row) => {
          const fetched = new Date(row.fetched_at).getTime();
          if (!row.published_at) return false;
          const published = new Date(row.published_at).getTime();
          // 只统计窗口内已发布、满足来源规则、但截止后才入库的记录
          return fetched > cutoff && published <= cutoff && published >= cutoff - 36 * 3600_000
            && Boolean(row.source);
        }).length;
        return { rows: [{ unverified: String(unverified), late: String(late) }] };
      }
      if (main) {
        const verified = rows.filter((row) => {
          if (!row.source || row.published_at === null) return false;
          const published = new Date(row.published_at).getTime();
          const fetched = new Date(row.fetched_at).getTime();
          return published <= cutoff && fetched <= cutoff
            && published >= cutoff - 36 * 3600_000
            && (row.expires_at === null || row.expires_at === undefined || new Date(row.expires_at).getTime() > cutoff);
        }).map((row) => ({
          id: row.id, title: row.title, source_name: row.source,
          published_at: row.published_at!, impact_level: "medium",
        }));
        return { rows: verified };
      }
      if (text.includes("count(*)::text AS total FROM market_news_item")) {
        const pending = rows.filter((row) => row.published_at === null || new Date(row.published_at).getTime() > cutoff
          || new Date(row.fetched_at).getTime() > cutoff).length;
        return { rows: [{ total: String(pending) }] };
      }
      return { rows: [] };
    },
  } as never;
}

describe("历史消息截止", () => {
  it("同日运行沿用冻结时点", () => {
    const resolved = resolveHistoricalMessageCutoff({
      targetDate: D, runCutoffAt: "2026-12-03T18:06:00+08:00",
    });
    expect(resolved?.source).toBe("run_frozen");
    expect(resolved?.cutoffAt).toBe(new Date("2026-12-03T18:06:00+08:00").toISOString());
  });

  it("次日补跑退回目标分析日日界，不用入队时间", () => {
    const resolved = resolveHistoricalMessageCutoff({
      targetDate: D, runCutoffAt: "2026-12-04T18:06:00+08:00",
    });
    expect(resolved?.source).toBe("day_bound");
    // 2026-12-03 24:00+08 = 2026-12-03T16:00:00Z；取 1ms 前，次日 00:00 不属于分析日
    expect(resolved?.cutoffAt).toBe("2026-12-03T15:59:59.999Z");
  });

  it("冻结时点正好等于次日 00:00：按保守回放边界，不当分析日内冻结", () => {
    const resolved = resolveHistoricalMessageCutoff({
      targetDate: D, runCutoffAt: "2026-12-04T00:00:00+08:00",
    });
    expect(resolved?.source).toBe("day_bound");
    expect(resolved?.cutoffAt).toBe("2026-12-03T15:59:59.999Z");
  });

  it("冻结截止缺失或早于分析日：不可确定，直接报缺", () => {
    expect(resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: null })).toBeNull();
    expect(resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "not-a-time" })).toBeNull();
    expect(resolveHistoricalMessageCutoff({
      targetDate: D, runCutoffAt: "2026-12-02T18:00:00+08:00",
    })).toBeNull();
  });
});

describe("已核消息按历史截止剪裁", () => {
  const rows = [
    // 已核：当日盘后发布、当日入库
    { id: "1", title: "已核", source: "交易所", published_at: "2026-12-03T20:00:00+08:00", fetched_at: "2026-12-03T20:05:00+08:00" },
    // 次日消息：不得进入 12-03 的报告
    { id: "2", title: "次日", source: "交易所", published_at: "2026-12-04T09:00:00+08:00", fetched_at: "2026-12-04T09:05:00+08:00" },
    // 发布早、抓取晚（次日入库）：不能进正文，也不算未核
    { id: "3", title: "晚到", source: "交易所", published_at: "2026-12-03T14:00:00+08:00", fetched_at: "2026-12-04T10:00:00+08:00" },
    // 截止前已入库但缺来源：算未核，不进正文
    { id: "4", title: "未核", source: "", published_at: null, fetched_at: "2026-12-03T21:00:00+08:00" },
  ];

  it("次日补跑仍拒后来消息；发布早抓取晚排除；未核单独计数", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-04T18:06:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool(rows), D, resolved.cutoffAt);
    expect(evidence.messages.map((message) => message.ref)).toEqual(["news:1"]);
    // 只有“窗口内已发布、截止后才入库”的那条计入晚到；次日才发布的不算
    expect(evidence.arrived_late).toBe(1);
    expect(evidence.unverified_at_cutoff).toBe(1);
    expect(evidence.status).toBe("verified");
    // 晚到只作后台诊断，不进材料缺项
    expect(evidence.gaps.join()).not.toContain("NEWS_ARRIVED_LATE");
    expect(evidence.messages.map((message) => message.title)).not.toContain("次日");
    expect(evidence.messages.map((message) => message.title)).not.toContain("晚到");
  });

  it("只有未核样本：状态与缺口明确，不注入正文", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-03T21:30:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool([
      { id: "9", title: "未核", source: "", published_at: null, fetched_at: "2026-12-03T21:00:00+08:00" },
    ]), D, resolved.cutoffAt);
    expect(evidence.messages).toHaveLength(0);
    expect(evidence.status).toBe("unverified_only");
    expect(evidence.gaps.join()).toContain("NEWS_UNVERIFIED_ONLY");
  });

  it("窗口为空：明确无合格数据", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-03T20:00:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool([]), D, resolved.cutoffAt);
    expect(evidence.status).toBe("none");
    expect(evidence.gaps.join()).toContain("NO_QUALIFIED_DATA");
  });
});

describe("板块摘要分开行业/概念", () => {
  const base = {
    ret_1d: 1, rel_1d: 0.2, advance_ratio: 0.6, coverage: "evaluable",
    open: 1, high: 2, low: 1, close: 2, volume: 10, turnover: 100,
  };
  const row = (overrides: Record<string, unknown>) => ({
    code: "X", name: "板块", type: "industry" as const, ...base, ...overrides,
  });

  it("只回有限代表，行业/概念分开，成分不跨类加总", () => {
    const rows = [
      ...Array.from({ length: 10 }, (_, index) => row({
        code: `I${index}`, name: `行业${index}`, ret_1d: index, ref: `sector:I${index}:${D}`,
      })),
      row({ code: "C1", name: "概念1", type: "concept", ret_1d: -3, ref: `sector:C1:${D}` }),
    ];
    const digest = summarizeSectorDigest(rows as never, D, 3);
    expect(digest.industry.total).toBe(10);
    expect(digest.industry.representatives).toHaveLength(3);
    expect(digest.industry.truncated).toBe(true);
    expect(digest.concept.total).toBe(1);
    expect(digest.concept.representatives.map((item) => item.code)).toEqual(["C1"]);
    // 代表按涨跌幅绝对值取，不跨类别混算
    expect(digest.industry.representatives.map((item) => item.code)).toEqual(["I9", "I8", "I7"]);
    // 代表带上板块自身成交额（有则给），不用成分相加
    expect(digest.industry.representatives[0]!.turnover).toBe(100);
  });

  it("当日有报价但缺上一开市日收盘：单独计缺，代表为空时给稳定缺项", () => {
    const digest = summarizeSectorDigest([
      row({ code: "A", ret_1d: null, rel_1d: null, ref: `sector:A:${D}` }),
      row({ code: "B", ret_1d: null, rel_1d: null, ref: `sector:B:${D}` }),
    ] as never, D, 8);
    expect(digest.industry.quoted).toBe(2);
    expect(digest.industry.prev_missing).toBe(2);
    expect(digest.industry.representatives).toHaveLength(0);
    const joined = digest.gaps.join();
    expect(joined).toContain("SECTOR_PREV_CLOSE_MISSING");
    expect(joined).toContain("SECTOR_REPRESENTATIVES_EMPTY");
    // 缺前收不等于覆盖不全，也不发可被误当强弱的 ref
    expect(joined).not.toContain("SECTOR_COVERAGE_INCOMPLETE");
  });

  it("全部没有当日报价时只报无日K，不额外报代表为空", () => {
    const digest = summarizeSectorDigest([
      row({ code: "A", close: null, ret_1d: null, rel_1d: null }),
      row({ code: "B", close: null, ret_1d: null, rel_1d: null }),
    ] as never, D, 8);
    expect(digest.industry.quote_missing).toBe(2);
    expect(digest.industry.prev_missing).toBe(0);
    expect(digest.gaps.join()).toContain("SECTOR_QUOTE_MISSING");
    expect(digest.gaps.join()).not.toContain("SECTOR_REPRESENTATIVES_EMPTY");
  });

  it("无板块日K与成分覆盖不全分开计，不当成同一类缺数", () => {
    const digest = summarizeSectorDigest([
      row({ code: "A", coverage: "evaluable", ref: `sector:A:${D}` }),
      row({ code: "B", coverage: "partial", ref: `sector:B:${D}` }),
      row({ code: "C", coverage: "unevaluable", close: null, ret_1d: null, rel_1d: null, ref: `sector:C:${D}` }),
    ] as never, D, 8);
    expect(digest.industry.quote_missing).toBe(1);
    expect(digest.industry.coverage_partial).toBe(1);
    expect(digest.industry.coverage_unevaluable).toBe(1);
    expect(digest.gaps.join()).toContain("SECTOR_QUOTE_MISSING");
    expect(digest.gaps.join()).toContain("SECTOR_COVERAGE_INCOMPLETE");
    // 缺行情的板块只计缺，不占代表名额，也不发可被误当强弱的 ref
    expect(digest.industry.representatives.map((item) => item.code)).not.toContain("C");
    expect(digest.industry.representatives.every((item) => item.quote_missing === false)).toBe(true);
    expect(digest.industry.representatives.every((item) => Number.isFinite(item.ret_1d))).toBe(true);
  });
});


const messageRuntime = () => ({
  pool: {}, runId: "1", branchId: "agent:1", attempt: 1,
  scopeKey: `market:${D}`, mode: "first" as const,
  anchorAt: `${D}T15:00:00+08:00`, cutoffAt: "2026-12-04T10:00:00.000Z",
  tradeDate: D, authorizedCodes: [] as string[],
});

describe("消息工具：可信截止不可确定时明确缺项", () => {
  it("不查询、不编造时间，只留缺口并落一行证据", async () => {
    const rows: Array<Record<string, unknown>> = [];
    const outcome = await readPostcloseMessagesTool({
      pool: {}, runId: "1", branchId: "agent:1", attempt: 1,
      scopeKey: `market:${D}`, mode: "first",
      anchorAt: `${D}T15:00:00+08:00`, cutoffAt: "2026-12-04T10:00:00.000Z",
      tradeDate: D,
      authorizedCodes: [],
    }, {
      readMessages: async () => null,
      recordEvidence: (async (_db: unknown, input: Record<string, unknown>) => {
        const row = { ...input, requestHash: evidenceRequestHash(input.request as never) };
        rows.push(row);
        return row as never;
      }) as never,
      readEvidence: (async () => null) as never,
    });
    expect(outcome.ok).toBe(true);
    const payload = outcome.payload as { status: string; messages: unknown[]; gaps: string[] };
    expect(payload.status).toBe("cutoff_unknown");
    expect(payload.messages).toEqual([]);
    expect(payload.gaps.join()).toContain("MESSAGE_CUTOFF_UNKNOWN");
    expect(rows).toHaveLength(1);
    expect(rows[0]!.toolName).toBe(MESSAGES_TOOL);
  });
});


describe("历史消息边界负例", () => {
  const midnight = {
    id: "m", title: "正午夜", source: "交易所",
    published_at: "2026-12-04T00:00:00+08:00", fetched_at: "2026-12-03T23:59:00+08:00",
  };
  const monthsLater = {
    id: "f", title: "数月后", source: "交易所",
    published_at: "2027-03-01T09:00:00+08:00", fetched_at: "2027-03-01T09:05:00+08:00",
  };
  const windowLate = {
    id: "w", title: "窗口内晚到", source: "交易所",
    published_at: "2026-12-03T14:00:00+08:00", fetched_at: "2026-12-04T10:00:00+08:00",
  };
  const publishedAfterCutoff = {
    id: "p", title: "发布在截止后", source: "交易所",
    published_at: "2026-12-04T09:30:00+08:00", fetched_at: "2026-12-03T22:00:00+08:00",
  };

  it("次日 00:00 不算分析日；数月后新闻不改变同一时点结果", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-04T18:06:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool([midnight, monthsLater, windowLate]), D, resolved.cutoffAt);
    expect(evidence.messages).toHaveLength(0);
    // 只有窗口内已发布、截止后才入库的那条计入晚到；数月后与正午夜都不算
    expect(evidence.arrived_late).toBe(1);
    // 晚到只是后台诊断，不作材料缺项；窗口内确实没有已核消息，明确报缺
    expect(evidence.gaps.join()).toContain("NO_QUALIFIED_DATA");
    expect(evidence.gaps.join()).not.toContain("NEWS_ARRIVED_LATE");
  });

  it("发布晚于截止且缺来源：仍不算当时未核", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-03T21:00:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool([
      { id: "x", title: "未来发布", source: "", published_at: "2026-12-04T09:30:00+08:00", fetched_at: "2026-12-03T20:00:00+08:00" },
    ]), D, resolved.cutoffAt);
    expect(evidence.unverified_at_cutoff).toBe(0);
    expect(evidence.status).toBe("none");
  });

  it("已入库但发布时间晚于截止：不算当时未核", async () => {
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-03T21:00:00+08:00" })!;
    const evidence = await postcloseMessagesAt(fakeNewsPool([publishedAfterCutoff]), D, resolved.cutoffAt);
    expect(evidence.unverified_at_cutoff).toBe(0);
    expect(evidence.status).toBe("none");
    expect(evidence.messages).toHaveLength(0);
  });

  it("SQL 只用一个截止参数，且不再执行旧的全表待核计数", async () => {
    const seen: Array<{ sql: string; params: unknown[] }> = [];
    const pool = {
      query: async (sql: string, params: unknown[] = []) => {
        seen.push({ sql: sql.replace(/\s+/g, " "), params });
        if (sql.includes("count(*) FILTER")) return { rows: [{ unverified: "0", late: "0" }] };
        return { rows: [] };
      },
    } as never;
    const resolved = resolveHistoricalMessageCutoff({ targetDate: D, runCutoffAt: "2026-12-04T18:06:00+08:00" })!;
    await postcloseMessagesAt(pool, D, resolved.cutoffAt);
    expect(seen).toHaveLength(2);
    const body = seen.find((item) => item.sql.includes("btrim(source_name) <> ''"))!;
    expect(body.params).toEqual([resolved.cutoffAt]);
    expect(body.sql).not.toContain("$2");
    expect(body.sql).toContain("$1::timestamptz");
    expect(seen.some((item) => item.sql.includes("count(*)::text AS total FROM market_news_item"))).toBe(false);
  });
});


describe("消息工具：晚到计数只留后台", () => {
  it("回给模型的载荷没有 diagnostics，证据行仍保留晚到条数", async () => {
    const stored: Array<Record<string, unknown>> = [];
    const outcome = await readPostcloseMessagesTool(messageRuntime(), {
      readMessages: (async () => ({
        evidence: {
          analysis_date: D, cutoff_at: "2026-12-03T15:59:59.999Z", cutoff_source: "day_bound",
          window_hours: 36,
          messages: [{
            ref: "news:1", title: "公告", source: "交易所",
            published_at: "2026-12-03T20:00:00+08:00", impact_level: "high",
          }],
          unverified_at_cutoff: 0, arrived_late: 3, status: "verified", gaps: [],
        },
        gaps: [], source: "market_news_item", dataVersion: "v1",
        asOf: `${D}T15:00:00+08:00`, availableAt: "2026-12-03T15:59:59.999Z",
        availabilityNote: "测试注入",
      })) as never,
      recordEvidence: (async (_db: unknown, input: Record<string, unknown>) => {
        const row = { ...input, requestHash: evidenceRequestHash(input.request as never) };
        stored.push(row);
        return row as never;
      }) as never,
      readEvidence: (async () => null) as never,
    });
    expect(outcome.ok).toBe(true);
    expect(outcome.payload).not.toHaveProperty("diagnostics");
    expect(outcome.payload).not.toHaveProperty("arrived_late");
    const persisted = stored[0]!.payload as { diagnostics?: { arrived_late?: number } };
    expect(persisted.diagnostics?.arrived_late).toBe(3);
  });
});
