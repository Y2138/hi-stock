// 大盘域 Handler：接统一流水线，只读本次运行绑定的 analysis_snapshot，不重取数、不写 facts pack。
// 盘后（含当日手动重跑）沿用大盘域既有「回执 → 校验 → 发布」逻辑；盘中推演尚未接入，显式拒绝。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import type { TransactionDb } from "../../db/transaction.js";
import { loadFrozenBranch, readRunSnapshot } from "../../scheduler/frozen-identity.js";
import {
  buildSnapshot,
  prevOpenDay,
  attachLevelsForIndex,
  judgeFormal,
  resolveMarketExecutor,
  runPurposeOf,
  submissionContents,
} from "../workbench/market-expectation-service.js";
import { postcloseMessages } from "../workbench/market-facts.js";
import { marketCommentaryOf, marketSubmissionCoverage } from "../workbench/submission-service.js";
import { DataAcquirer } from "./data-acquirer.js";
import { createMarketDatasetFetchers, fetchLimitPoolsIntraday } from "./market-datasets.js";
import { ensureDailyMarketSelf, probeTerminalCoverage } from "./market-terminal.js";
import { resolveDataAsOf, validateEveryStamp } from "./data-asof.js";
import { INTRADAY_OPEN_MINUTE, shanghaiMoment } from "./time-window.js";
import { MARKET_FACT_INDICES } from "../workbench/market-indices.js";
import { readSnapshotForRun } from "./snapshot-service.js";
import type {
  AcquiredData, AnalysisTaskHandler, FrozenSnapshot, PipelineRunContext, ProcessedData,
  PromptAssembly, SnapshotPartInput,
} from "./types.js";

/** 五指数日线是必需项：缺了不冻结、不调模型。 */
function requiredGapsOf(facts: Array<{ code: string; close: number | null }>): string[] {
  return facts.filter((fact) => fact.close === null).map((fact) => `五指数日线缺：${fact.code}`);
}

/** 事实快照按段拆成冻结载荷：段名稳定，读取按段懒加载。 */
export function partsFromFacts(snapshot: {
  facts: unknown; intraday: unknown; history: unknown; breadth: unknown; structure: unknown;
  sectors: unknown; intraday_digest?: unknown; market_turnover?: unknown; breadth_history?: unknown;
  structure_levels?: unknown; observation_facts?: unknown; sentiment?: unknown;
}, messages: unknown, asOf: Date): SnapshotPartInput[] {
  const rows: Array<[string, unknown]> = [
    ["indices", snapshot.facts],
    ["intraday", snapshot.intraday],
    ["history", snapshot.history],
    ["breadth", snapshot.breadth],
    ["structure", snapshot.structure],
    ["sectors", snapshot.sectors],
    ["intraday_digest", snapshot.intraday_digest ?? []],
    ["market_turnover", snapshot.market_turnover ?? null],
    ["breadth_history", snapshot.breadth_history ?? []],
    ["structure_levels", snapshot.structure_levels ?? []],
    ["observation_facts", snapshot.observation_facts ?? []],
    ["sentiment", snapshot.sentiment ?? null],
    ["messages", messages],
  ];
  return rows.map(([partKey, payload]) => ({
    partKey, dataSource: "computed" as const, asOf,
    rowCount: Array.isArray(payload) ? payload.length : 1,
    payload, algoVersion: "market_handler@v1",
  }));
}

function partOf<T>(snapshot: FrozenSnapshot, partKey: string, fallback: T): T {
  const part = snapshot.parts.find((item) => item.partKey === partKey);
  return (part?.payload as T | undefined) ?? fallback;
}

/** 当天第一根 30m 的收线时刻（开盘后 30 分钟）：此前没有已完成的当日区间。 */
export function first30mEndAt(tradeDate: string): Date {
  return shanghaiMoment(tradeDate, INTRADAY_OPEN_MINUTE + 30);
}

/** 盘中短缓存有效到：午休延到 13:00，其余 4 分钟且不越 15:00。 */
export function intradayCacheExpiry(now: Date): Date {
  const beijing = (date: Date): { minutes: number; date: string } => {
    const parts = new Intl.DateTimeFormat("en-GB", {
      timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
      year: "numeric", month: "2-digit", day: "2-digit",
    }).formatToParts(date);
    const get = (type: string): string => parts.find((part) => part.type === type)?.value ?? "";
    return {
      minutes: Number(get("hour")) * 60 + Number(get("minute")),
      date: `${get("year")}-${get("month")}-${get("day")}`,
    };
  };
  const now24 = beijing(now);
  const lunch = now24.minutes >= 690 && now24.minutes < 780;
  const target = lunch
    ? new Date(`${now24.date}T13:00:00+08:00`)
    : new Date(now.getTime() + 4 * 60_000);
  const close = new Date(`${now24.date}T15:00:00+08:00`);
  return target > close ? close : target;
}

/** 实时广度：只对个股快照算，母集是拿到报价的股票数，缺项如实写。 */
export function deriveBreadth(quotes: Array<{ close: number; prev_close: number | null }>, date: string) {
  const comparable = quotes.filter((quote) => Number.isFinite(quote.close) && quote.prev_close !== null && quote.prev_close! > 0);
  if (comparable.length === 0) return null;
  const returns = comparable.map((quote) => (quote.close / quote.prev_close! - 1) * 100);
  const sorted = [...returns].sort((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  return {
    date,
    advancers: returns.filter((value) => value > 0).length,
    decliners: returns.filter((value) => value < 0).length,
    flat: returns.filter((value) => value === 0).length,
    comparable: comparable.length,
    missing: quotes.length - comparable.length,
    median_return_pct: Math.round((sorted.length % 2 === 0 ? (sorted[mid - 1]! + sorted[mid]!) / 2 : sorted[mid]!) * 100) / 100,
    up_over_3pct: returns.filter((value) => value > 3).length,
    down_over_3pct: returns.filter((value) => value < -3).length,
    note: "盘中实时快照口径，母集为拿到报价的在用个股",
  };
}

/** 30m 原始行 → 分时段结构；名称取八只宽基清单，不按代码猜。 */
export function segmentsFrom30m(bars: Array<{ code: string; time: string; open: number; high: number; low: number; close: number; volume: number | null; turnover: number | null }>) {
  const names = new Map<string, string>(MARKET_FACT_INDICES.map((item) => [item.code as string, item.name]));
  const grouped = new Map<string, typeof bars>();
  for (const bar of bars) {
    const list = grouped.get(bar.code) ?? [];
    list.push(bar);
    grouped.set(bar.code, list);
  }
  return [...grouped.entries()].map(([code, rows]) => ({
    code, name: names.get(code) ?? code, freq: "30m" as const,
    points: rows
      .sort((a, b) => a.time.localeCompare(b.time))
      .map((row) => ({
        time: row.time, open: row.open, high: row.high, low: row.low, close: row.close,
        volume: row.volume, turnover: row.turnover, ref: `intraday:${code}:${row.time}`,
      })),
  }));
}

export interface MarketHandlerDeps {
  /** 单测用的执行器注入；不传时按运行环境解析真实执行器，缺执行器就失败。 */
  executor?: import("../workbench/market-expectation-service.js").MarketAgentExecutor;
  /**
   * 盘后终态自补：本域自己把缺的收盘日线/分时/市场结构补齐，不依赖旧前置采集任务。
   * 返回补齐了哪些数据集；补不齐的写进 gaps，由调用方决定是否缺项失败。
   */
  ensureTerminal?: (input: { tradeDate: string; jobRunId: string }) => Promise<{ filled: string[]; gaps: string[] }>;
  /** 单测用的自补采集器注入；不传就用真实数据服务。 */
  terminalCollectors?: import("./market-terminal.js").TerminalCollectors;
}

export function createMarketAnalysisHandler(
  pool: pg.Pool,
  deps: MarketHandlerDeps = {},
): AnalysisTaskHandler {
  return {
    domain: "market",
    async acquire(ctx: PipelineRunContext): Promise<AcquiredData> {
      if (ctx.sessionPhase === "intraday") {
        // 盘中：只经共享短缓存取实时数据，绝不写收盘日线与指标
        const now = ctx.now();
        const expiresAt = intradayCacheExpiry(now);
        const fetchers = createMarketDatasetFetchers(pool);
        // 盘中输入是已完成的当日 30m 加取数时点的实时快照。当天第一根 30m 收线前没有已完成区间，
        // 这时 30m 不作为必需项，只按快照继续并记缺项
        const noCompleted30mYet = now.getTime() < first30mEndAt(ctx.tradeDate).getTime();
        const requiredDatasets = noCompleted30mYet
          ? ["core_indices_quote"] : ["core_indices_quote", "core_indices_30m"];
        // 只走真实取数：不提供采集替身分支，误配环境变量也不会换掉数据源
        const acquirer = new DataAcquirer(pool, {
          // 涨跌停池和快照一样要带上连接：凭据从设置表读，不传会被当成 Key 未配置
          fetchers: { ...fetchers, limit_pools: (request) => fetchLimitPoolsIntraday(request.tradeDate, { db: pool as never }) },
          pool,
          // 缓存有效期判断必须用同一注入时钟，否则测试/回放时钟与会话时钟不一致会误判过期
          now: ctx.now,
        });
        const acquired = await acquirer.acquire(
          {
            required: requiredDatasets,
            optional: ["all_stocks_quote", "limit_pools"],
          },
          // 强刷必须真进采集层：显式勾选时才穿透短缓存
          { tradeDate: ctx.tradeDate, asOf: now, expiresAt, phase: "intraday", forceRefresh: ctx.forceRefresh === true },
        );
        const payloadOf = <T,>(key: string, fallback: T): T =>
          (acquired.parts.find((part) => part.partKey === key)?.payload as T | undefined) ?? fallback;
        const indexQuotes = payloadOf<Array<{ code: string; open: number; high: number; low: number; close: number; prev_close: number | null; volume: number | null; turnover: number | null }>>("core_indices_quote", []);
        const facts = indexQuotes.map((quote) => {
          const meta = MARKET_FACT_INDICES.find((item) => item.code === quote.code);
          return {
            code: quote.code, name: meta?.name ?? quote.code,
            open: quote.open, high: quote.high, low: quote.low, close: quote.close,
            prev_close: quote.prev_close,
            return_pct: quote.prev_close && quote.prev_close > 0
              ? Math.round((quote.close / quote.prev_close - 1) * 10000) / 100 : null,
            ref: `intraday:${quote.code}:${now.toISOString()}`,
          };
        });
        const stocks = payloadOf<Array<{ close: number; prev_close: number | null; turnover: number | null; as_of?: string }>>("all_stocks_quote", []);
        const breadth = deriveBreadth(stocks, ctx.tradeDate);
        const turnover = stocks.length > 0
          ? stocks.reduce((total, quote) => total + (quote.turnover ?? 0), 0) : null;
        // 行情时点必须来自本次可核数据：未知/过期/跨数据集偏差过大一律拒绝，不拿 now 冒充
        const incomplete: string[] = [];
        // 多批报价不能只看首条：按数据集取全部批次里的最新合法时点，旧的/未知的由门禁判
        const latestOf = (values: Array<string | null | undefined>): string | null => {
          let newest: { raw: string; at: number } | null = null;
          for (const raw of values) {
            if (!raw) continue;
            const at = Date.parse(raw);
            if (!Number.isFinite(at)) continue;
            if (!newest || at > newest.at) newest = { raw, at };
          }
          return newest?.raw ?? null;
        };
        // 全市场快照分批限流拉取，可能拉一分多钟：过期按校验那一刻的时钟判，不按取数开始的时刻
        const checkedAt = ctx.now();
        const barsPart = acquired.parts.find((part) => part.partKey === "core_indices_30m");
        const stamps = [
          { dataset: "core_indices_quote", asOf: latestOf(payloadOf<Array<{ as_of?: string }>>("core_indices_quote", []).map((q) => q.as_of)), fetchedAt: now.toISOString() },
          {
            dataset: "core_indices_30m",
            asOf: latestOf(payloadOf<Array<{ time?: string }>>("core_indices_30m", []).map((b) => b.time)),
            fetchedAt: now.toISOString(),
            // 已完成区间是按取数时点选出来的：判序列是否停更也按那个时点（复用缓存时是缓存行自己的时点）
            selectedAsOf: new Date(barsPart?.asOf ?? now).toISOString(),
          },
        ];
        let dataAsOf: Date;
        try {
          // 先把进入分析的每一批都核一遍：坏批次不能靠 latestOf 取最大值绕过
          const batchCheck = validateEveryStamp({
            tradeDate: ctx.tradeDate, analysisAt: ctx.analysisAt, now: checkedAt,
            requiredDatasets,
            entries: [
              ...payloadOf<Array<{ as_of?: string }>>("core_indices_quote", []).map((q) => ({ dataset: "core_indices_quote", asOf: q.as_of ?? null })),
              ...payloadOf<Array<{ time?: string }>>("core_indices_30m", []).map((b) => ({ dataset: "core_indices_30m", asOf: b.time ?? null })),
              ...stocks.map((q) => ({ dataset: "all_stocks_quote", asOf: (q as { as_of?: string }).as_of ?? null })),
            ],
          });
          // 可选来源的坏批次必须真的剔除：广度与总额只用通过校验的报价
          const badStockStamps = new Set(batchCheck.dropped.filter((item) => item.dataset === "all_stocks_quote").map((item) => item.asOf));
          if (badStockStamps.size > 0) {
            const keep = stocks.filter((q) => !badStockStamps.has((q as { as_of?: string }).as_of ?? null));
            stocks.length = 0;
            stocks.push(...keep);
            if (stocks.length === 0) {
              incomplete.push("全市场个股快照全部未通过时点校验：本次不带广度与成交总额");
            } else {
              incomplete.push(`个股快照剔除 ${badStockStamps.size} 个不合格批次`);
            }
          }
          dataAsOf = resolveDataAsOf({
            tradeDate: ctx.tradeDate,
            analysisAt: ctx.analysisAt, now: checkedAt,
            // 个股时点取通过校验的批次：被剔除的批次不能留在汇总时点里
            stamps: [
              ...stamps,
              ...(stocks.length > 0
                ? [{ dataset: "all_stocks_quote", asOf: latestOf(stocks.map((q) => (q as { as_of?: string }).as_of)), fetchedAt: now.toISOString() }]
                : []),
            ].filter((stamp) => stamp.asOf !== null) as never,
            // 30m 同样是声明必需的来源
            requiredDatasets,
          }).asOf;
        } catch (error) {
          const required = (acquired.requiredGaps ?? []).filter(Boolean);
          if (required.length > 0) {
            throw new ApiError(409, "DATA_NOT_READY",
              `必需数据未就绪：${required.join("；")}${error instanceof Error ? `（原始：${error.message}）` : ""}`);
          }
          throw error;
        }
        const actualSource = (dataset: string): "live_fetch" | "cache_reuse" =>
          (acquired.coverage[dataset] as { source?: string } | undefined)?.source === "live_fetch"
            ? "live_fetch" : "cache_reuse";
        const allGaps: string[] = [
          ...incomplete,
          ...acquired.gaps,
          ...(stocks.length === 0 ? ["全市场个股快照缺失：盘中广度与成交总额不可用"] : []),
          ...(noCompleted30mYet ? ["当日尚无已完成的 30m 区间：本次只按取数时点快照分析"] : []),
        ];
        return {
          asOf: dataAsOf,
          parts: [
            { partKey: "indices", dataSource: actualSource("core_indices_quote"), asOf: dataAsOf, rowCount: facts.length, payload: facts, algoVersion: "market_handler@v1",
              fetchedAt: acquired.parts.find((part) => part.partKey === "core_indices_quote")?.fetchedAt ?? null },
            { partKey: "intraday", dataSource: actualSource("core_indices_30m"), asOf: new Date(latestOf(payloadOf<Array<{ time?: string }>>("core_indices_30m", []).map((b) => b.time)) ?? dataAsOf.toISOString()), rowCount: payloadOf<unknown[]>("core_indices_30m", []).length, payload: segmentsFrom30m(payloadOf("core_indices_30m", [])), algoVersion: "market_handler@v1",
              fetchedAt: acquired.parts.find((part) => part.partKey === "core_indices_30m")?.fetchedAt ?? null },
            { partKey: "breadth", dataSource: "computed" as const, asOf: dataAsOf, rowCount: breadth?.comparable ?? 0, payload: breadth, algoVersion: "market_handler@v1",
              fetchedAt: acquired.parts.find((part) => part.partKey === "all_stocks_quote")?.fetchedAt ?? null },
            { partKey: "market_turnover", dataSource: "computed" as const, asOf: dataAsOf, rowCount: 1, payload: turnover, algoVersion: "market_handler@v1",
              fetchedAt: acquired.parts.find((part) => part.partKey === "all_stocks_quote")?.fetchedAt ?? null },
            { partKey: "limit_pools", dataSource: actualSource("limit_pools"), asOf: dataAsOf, rowCount: payloadOf<unknown[]>("limit_pools", []).length, payload: payloadOf("limit_pools", []), algoVersion: "market_handler@v1",
              fetchedAt: acquired.parts.find((part) => part.partKey === "limit_pools")?.fetchedAt ?? null },
          ],
          gaps: allGaps,
          requiredGaps: acquired.requiredGaps,
          coverage: acquired.coverage,
          complete: acquired.requiredGaps.length === 0 && incomplete.length === 0,
        };
      }
      const runSnapshot = await readRunSnapshot(pool, ctx.runId);
      const prev = await prevOpenDay(pool, ctx.tradeDate);
      const now = ctx.now();
      // 只装配、不冻结：整包只在 analysis_snapshot 里存一份
      const build = () => buildSnapshot(
        pool,
        prev ? [ctx.tradeDate, prev] : [ctx.tradeDate],
        ctx.tradeDate,
        now,
        { commentaryPack: true },
      );
      let facts = await build();
      const filled: string[] = [];
      const selfGaps: string[] = [];
      // 停掉旧前置采集后也要能自己补齐：日线/结构任一缺水位就按需补一次，再重读复用。
      // 只看五指数不够——结构、分时这类独立数据集也要有自己的水位判断。
      const terminalBefore = await probeTerminalCoverage(pool, ctx.tradeDate);
      const needsTerminal = facts.missing.length > 0 || requiredGapsOf(facts.facts).length > 0
        || terminalBefore.structureRows === 0;
      if (needsTerminal) {
        const ensure = deps.ensureTerminal
          ?? ((input: { tradeDate: string; jobRunId: string }) =>
            ensureDailyMarketSelf(pool, input, deps.terminalCollectors));
        const result = await ensure({ tradeDate: ctx.tradeDate, jobRunId: ctx.runId }).catch((error: Error) => ({
          filled: [] as string[], gaps: [`终态自补失败：${error.message}`],
        }));
        filled.push(...result.filled);
        selfGaps.push(...result.gaps);
        if (result.filled.length > 0) facts = await build();
      }
      const terminalAfter = await probeTerminalCoverage(pool, ctx.tradeDate);
      if (terminalAfter.structureRows === 0) selfGaps.push("市场结构（涨跌停/龙虎榜）未就绪：本次不带结构维度");
      const messages = await postcloseMessages(pool, ctx.tradeDate, now.toISOString())
        .catch(() => ({ messages: [], unverified: 0, status: "none" as const, cutoff_at: now.toISOString() }));
      void runSnapshot;
      const asOf = new Date(facts.captured_at);
      // 冻结分段的来源按实际写：派生段是算出来的，事实段取自本次实时拉取或库内终态
      const derivedParts = new Set([
        "breadth", "market_turnover", "breadth_history", "structure_levels", "intraday_digest", "sentiment",
      ]);
      const sourceOf = (partKey: string) =>
        derivedParts.has(partKey) ? "computed" as const
          : filled.length > 0 ? "live_fetch" as const : "stored_db" as const;
      return {
        asOf,
        parts: partsFromFacts(facts, messages, asOf).map((part) => ({
          ...part, dataSource: sourceOf(part.partKey),
        })) as SnapshotPartInput[],
        gaps: [...facts.missing.map((item) => `事实不齐：${item}`), ...selfGaps],
        requiredGaps: requiredGapsOf(facts.facts),
        coverage: {
          facts: facts.facts.length,
          intraday_points: facts.intraday.reduce((total, segment) => total + segment.points.length, 0),
          sectors: facts.sectors.length,
          terminal_filled: filled,
        },
        complete: facts.complete && requiredGapsOf(facts.facts).length === 0,
      };
    },

    async process(acquired: AcquiredData): Promise<ProcessedData> {
      return {
        asOf: acquired.asOf, parts: acquired.parts, gaps: acquired.gaps,
        requiredGaps: acquired.requiredGaps, coverage: acquired.coverage, complete: acquired.complete,
      };
    },

    async assemble(snapshot: FrozenSnapshot, ctx: PipelineRunContext): Promise<PromptAssembly> {
      const runSnapshot = await readRunSnapshot(pool, ctx.runId);
      const branch = runSnapshot.agents[0];
      if (!branch) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的主 Agent 分支");
      const identity = await loadFrozenBranch(pool, { runId: ctx.runId, branchId: branch.branch_id });
      const coverage = await marketSubmissionCoverage(pool, ctx.runId);
      const receipts = coverage.received.length > 0 ? await submissionContents(pool, ctx.runId) : [];
      const existing = await marketCommentaryOf(pool, ctx.runId);
      return {
        promptRefs: [identity.prompt_sha256 ?? `agent_version:${identity.agent_version_id}`],
        payload: {
          kind: (ctx.sessionPhase === "intraday" ? "intraday" : "postclose") as "intraday" | "postclose",
          date: ctx.tradeDate,
          plan_date: ctx.tradeDate,
          for_date: runSnapshot.for_date,
          // 冻结时点取本次快照的 as_of：排队跨时段时不能拿受理时钟冒充行情时点
          now: snapshot.asOf,
          agent: {
            id: identity.agent_id,
            version_id: identity.agent_version_id,
            version_no: identity.version_no,
            model_id: identity.model_id,
            prompt_content: identity.prompt_content ?? "",
            prompt_sha256: identity.prompt_sha256 ?? "",
            tools: identity.tools,
            model_key: null,
            model_snapshot: identity.model_snapshot,
          },
          facts: partOf(snapshot, "indices", []),
          intraday: partOf(snapshot, "intraday", []),
          history: partOf(snapshot, "history", []),
          breadth: partOf(snapshot, "breadth", null),
          structure: partOf(snapshot, "structure", null),
          sectors: partOf(snapshot, "sectors", []),
          intraday_digest: partOf(snapshot, "intraday_digest", []),
          market_turnover: partOf(snapshot, "market_turnover", null),
          breadth_history: partOf(snapshot, "breadth_history", []),
          structure_levels: partOf(snapshot, "structure_levels", []),
          observation_facts: partOf(snapshot, "observation_facts", []),
          sentiment: partOf(snapshot, "sentiment", null),
          facts_pack_cutoff: snapshot.asOf,
          messages: (partOf(snapshot, "messages", { messages: [] }) as {
            messages: Array<{ ref: string; title: string; source: string; published_at: string }>;
          }).messages,
          message_status: null,
          unverified_messages: 0,
          recap: { count: 0, texts: [] },
          memories: [],
          run: { run_id: ctx.runId, branch_id: identity.branch_id, attempt: ctx.attempt },
          received_indexes: coverage.received,
          missing_indexes: coverage.missing,
          received_receipts: receipts.map((item) => ({
            ...item, index_code: (item.content as { index_code?: string }).index_code ?? null,
          })),
          existing_commentary: existing,
        },
      };
    },

    async execute(assembly: PromptAssembly): Promise<unknown> {
      const executor = deps.executor ?? resolveMarketExecutor(pool);
      if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置大盘执行器，拒绝生成");
      const output = await executor(assembly.payload as never);
      return { output, generator: executor.generator };
    },

    async commit(client: TransactionDb, result: unknown, ctx: PipelineRunContext) {
      if (ctx.sessionPhase === "intraday") return publishIntraday(client, result, ctx);
      return publishOutcome(client, result, ctx);
    },

    async deliverAction(intent, ctx: PipelineRunContext) {
      if (intent.kind !== "conclusion_notification") return;
      const eligible = (intent.payload as { eligible?: { feishu?: boolean; email?: boolean } }).eligible;
      // 发布时明确未订阅：只留工作台，不因后来打开订阅补发历史结论
      if (eligible && eligible.feishu === false && eligible.email === false) return;
      // 既有结论订阅：门禁、用途/演练判定、双渠道 event key 去重都在该服务里
      const { enqueueRunConclusion } = await import("../notifications/task-conclusion.js");
      const result = await enqueueRunConclusion(pool, { run_id: ctx.runId });
      // 入队服务把"未订阅/不满足门禁"作为返回值返回；这里区分不了渠道故障就是失败，
      // 所以只有明确不属于入队拒绝时才视为投递失败（抛错让意图记 failed）。
      if (!result.queued_feishu && !result.queued_email && result.reason
        && /失败/.test(result.reason)) {
        throw new Error(result.reason);
      }
    },

    async resumeCommit(client: TransactionDb, ctx: PipelineRunContext) {
      // 提交阶段续发：只核对已有回执，不再调模型
      return ctx.sessionPhase === "intraday"
        ? publishIntraday(client, null, ctx)
        : publishOutcome(client, null, ctx);
    },
  };
}

/**
 * 盘中结论只落本域结果：不写预期版本、不入池、不写记忆、不发通知。
 * 四指数回执齐与否只影响这次运行的状态，不影响任何正式基线。
 */
async function publishIntraday(pool: TransactionDb, _result: unknown, ctx: PipelineRunContext) {
  const snapshot = await readSnapshotForRun(pool, ctx.runId);
  if (!snapshot) throw new ApiError(409, "SNAPSHOT_MISSING", "本次运行没有冻结快照，拒绝落结论");
  const coverage = await marketSubmissionCoverage(pool, ctx.runId);
  const submitted = coverage.received.length > 0 ? await submissionContents(pool, ctx.runId) : [];
  const commentary = await marketCommentaryOf(pool, ctx.runId);
  await pool.query(
    `INSERT INTO market_analysis_result
       (run_id, kind, commentary_json, indices_json, gaps_json)
     VALUES ($1::bigint, 'intraday', $2::jsonb, $3::jsonb, $4::jsonb)
     ON CONFLICT (run_id) DO NOTHING`,
    [
      ctx.runId, JSON.stringify(commentary),
      JSON.stringify(submitted.map((item) => ({
        index_code: (item.content as { index_code?: string }).index_code ?? null,
        trend_summary: (item.content as { trend_summary?: string }).trend_summary ?? "",
        scenarios: (item.content as { scenarios?: unknown }).scenarios ?? [],
      }))),
      JSON.stringify(coverage.complete ? [] : [`缺指数：${coverage.missing.join("、")}`]),
    ],
  );
  return {
    outcome: coverage.complete ? ("complete" as const) : ("partial" as const),
    headline: { session_phase: "intraday", as_of: snapshot.asOf, received: coverage.received.length },
    gaps: coverage.complete ? [] : [`缺指数：${coverage.missing.join("、")}`],
  };
}

/**
 * 新协议发布：只写本域结果（market_analysis_result）+ 时点目录（由流水线写 analysis_run_index）。
 * 不写影子 job_run、不双存 facts pack；正式性走真实判定（用途 + 五指数事实 + 回执完整性）。
 * 同一运行重复执行只保留首条（ON CONFLICT DO NOTHING），重入不产生重复。
 */
/** 发布时点的订阅资格快照：只决定"这条历史结论还能不能入队"，真实投递仍按消费时设置再判定。 */
async function conclusionEligibility(
  db: pg.Pool,
  code: string,
): Promise<{ feishu: boolean; email: boolean }> {
  const { strategyConclusionSubscribed } = await import("../notifications/service.js");
  const { emailConclusionSubscribed } = await import("../notifications/email-service.js");
  return {
    feishu: await strategyConclusionSubscribed(db, code).catch(() => false),
    email: await emailConclusionSubscribed(db, code).catch(() => false),
  };
}

async function publishOutcome(
  pool: TransactionDb,
  result: unknown,
  ctx: PipelineRunContext,
) {
  const runSnapshot = await readRunSnapshot(pool, ctx.runId);
  const snapshot = await readSnapshotForRun(pool, ctx.runId);
  if (!snapshot) throw new ApiError(409, "SNAPSHOT_MISSING", "本次运行没有冻结快照，拒绝发布");
  const coverage = await marketSubmissionCoverage(pool, ctx.runId);
  const submitted = coverage.received.length > 0 ? await submissionContents(pool, ctx.runId) : [];
  const commentary = await marketCommentaryOf(pool, ctx.runId);
  const purpose = await runPurposeOf(pool, ctx.runId);
  const generator = (result as { generator?: "model" | "stub" } | null)?.generator ?? "model";
  const facts = partOf<import("../workbench/market-expectation-service.js").IndexFact[]>(snapshot, "indices", []);
  const verdict = judgeFormal({
    kind: "postclose", generator, date: ctx.tradeDate, now: ctx.now(), late: false,
    facts, purpose: purpose ?? undefined,
  });
  const perIndex = submitted.map((item) => ({
    index_code: String((item.content as { index_code?: string }).index_code ?? ""),
    trend_summary: String((item.content as { trend_summary?: string }).trend_summary ?? ""),
    scenarios: attachLevelsForIndex(
      facts,
      String((item.content as { index_code?: string }).index_code ?? ""),
      (item.content as { scenarios?: unknown[] }).scenarios as never ?? [],
    ),
  })).filter((item) => item.index_code.length > 0);
  // 完整（盘面 + 四指数）且判定通过才算正式；缺任何一项都不顶替
  // 只有"定时正式版"才占正式键：手动补跑只发布，即使事实与回执都齐也不计正式
  const formalProduct = verdict.formal && coverage.complete && commentary !== null
    && ctx.sideEffectPolicy === "full";
  const formal = formalProduct;
  const nonFormalReason = formal ? null
    : (verdict.reason ?? (coverage.complete ? "缺盘面解读" : `回执不齐：缺 ${coverage.missing.join("、")}`));
  await pool.query(
    `INSERT INTO market_analysis_result
       (run_id, kind, commentary_json, indices_json, recap_json, gaps_json)
     VALUES ($1::bigint, 'postclose', $2::jsonb, $3::jsonb, $4::jsonb, $5::jsonb)
     ON CONFLICT (run_id) DO NOTHING`,
    [
      ctx.runId, JSON.stringify(commentary), JSON.stringify(perIndex),
      JSON.stringify({ formal, non_formal_reason: nonFormalReason, for_date: runSnapshot.for_date }),
      JSON.stringify(coverage.complete ? [] : [`缺指数：${coverage.missing.join("、")}`]),
    ],
  );
  return {
    outcome: coverage.complete && commentary !== null ? ("complete" as const) : ("partial" as const),
    // 正式版：原子发布时登记一条结论通知意图，提交后交给既有飞书/邮件订阅入队
    ...(formal
      ? {
        actions: [{
          kind: "conclusion_notification",
          dedupKey: `conclusion:run:${ctx.runId}`,
          // 发布时就固定渠道资格（只记布尔，不存凭据）：之后才打开订阅也不补发这条历史结论
          payload: { run_id: ctx.runId, eligible: await conclusionEligibility(pool as pg.Pool, "market_postclose_expectation") },
        }],
      }
      : {}),
    headline: { formal, non_formal_reason: nonFormalReason, indices: perIndex.length },
    gaps: coverage.complete ? [] : [`缺指数：${coverage.missing.join("、")}`],
  };
}
