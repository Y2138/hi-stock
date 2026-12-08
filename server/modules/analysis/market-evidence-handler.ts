// B · 大盘手动最小闭环：工具按需证据协议的大盘 Handler。
// 不预冻结全量事实，也不造最终快照：模型经受限日线工具按需取数，证据先落库再回给模型；
// 双段提交（盘面解读、四指数判断）沿用既有提交服务与回执口径，发布仍由流水线同一事务原子完成。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import type { TransactionDb } from "../../db/transaction.js";
import { loadFrozenBranch, readRunSnapshot } from "../../scheduler/frozen-identity.js";
import type { KernelLoopState } from "../../agent/kernel/loop.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import {
  runToolLoop, submitToolsFor, type RunToolContext,
} from "../workbench/agent-tool-loop.js";
import { marketCommentaryOf, marketSubmissionCoverage } from "../workbench/submission-service.js";
import {
  attachLevelsForIndex, submissionContents, submissionReceiptsOf, type IndexFact,
} from "../workbench/market-expectation-service.js";
import type { MarketLevelScope } from "../workbench/price-levels.js";
import { createIndexDailyBarsReadTool } from "../workbench/index-daily-bars-read.js";
import { MARKET_FACT_INDICES } from "../workbench/market-indices.js";
import {
  BREADTH_TOOL, INTRADAY_TOOL, MESSAGES_TOOL, SECTOR_TOOL, createContextReaders,
  readIndexIntradayTool, readMarketBreadthTool, readPostcloseMessagesTool, readSectorDigestTool,
  type ContextRuntime, type ContextToolDeps,
} from "./market-read/context-tools.js";
import {
  ANALYSIS_EVIDENCE_SCHEMA,
  type AnalysisTaskHandler, type CommitOutcome, type PipelineRunContext, type SessionPhase,
} from "./types.js";

const REQUIRED_CODES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"] as const;
const READ_TOOL = "read_index_daily_bars";
const LOOKBACK = 20;

interface EvidenceRow {
  code: string; name?: string; date: string;
  open?: number | null; high?: number | null; low?: number | null;
  close: number | null; prev_close?: number | null; return_pct?: number | null;
  ma5?: number | null; ma10?: number | null; ma20?: number | null; ma60?: number | null;
  ref?: string;
}

/** 从证据行还原指数事实：只认目标交易日、指定分支；前收取不同日期的上一根。 */
export interface EvidenceFactBundle {
  facts: IndexFact[];
  gaps: string[];
  missingCodes: string[];
  asOf: string;
}

export async function readEvidenceFactBundle(
  db: Pick<pg.Pool, "query">,
  input: { runId: string; branchId: string; tradeDate: string },
): Promise<EvidenceFactBundle> {
  const { rows } = await db.query<{ payload: { rows?: EvidenceRow[]; gaps?: unknown[] } | null; gaps: unknown[] | null }>(
    `SELECT payload_json AS payload, gaps_json AS gaps FROM agent_tool_evidence
      WHERE run_id = $1::bigint AND branch_id = $2 AND tool_name = $3 ORDER BY id`,
    [input.runId, input.branchId, READ_TOOL]);
  const gaps = new Set<string>();
  for (const row of rows) {
    for (const gap of (row.payload?.gaps ?? row.gaps ?? [])) {
      if (typeof gap === "string" && gap.trim()) gaps.add(gap.trim());
    }
  }
  // 上一开市日必须按交易日历核；不能用更早的一根冒充目标日的前收。
  const previousOpen = await db.query<{ d: string | null }>(
    `SELECT max(trade_date)::text AS d FROM market_trading_day
      WHERE is_open AND trade_date < $1::date`, [input.tradeDate]);
  const previousOpenDate = previousOpen.rows[0]?.d ?? null;
  // 正文/详情与目录共用运行已绑定的行情锚点；没有绑定才退回目标日收盘口径。
  const anchorRes = await db.query<{ anchor_at: string | null }>(
    `SELECT evidence_anchor_at::text AS anchor_at FROM job_run WHERE id = $1::bigint`, [input.runId]);
  const boundAsOf = anchorRes.rows[0]?.anchor_at ?? null;
  if (!previousOpenDate) {
    gaps.add(`交易日历缺 ${input.tradeDate} 的上一开市日，无法核前收`);
  }
  // 同代码同日期的多次返回以最后一次为准，避免旧版本覆盖新版本。
  const byKey = new Map<string, EvidenceRow>();
  for (const row of rows) {
    for (const item of row.payload?.rows ?? []) byKey.set(`${item.code}:${item.date}`, item);
  }
  const byCode = new Map<string, EvidenceRow[]>();
  for (const item of byKey.values()) {
    const list = byCode.get(item.code) ?? [];
    list.push(item);
    byCode.set(item.code, list);
  }
  const facts: IndexFact[] = [];
  const missingCodes: string[] = [];
  const positive = (value: unknown): value is number =>
    typeof value === "number" && Number.isFinite(value) && value > 0;
  for (const code of REQUIRED_CODES) {
    const list = (byCode.get(code) ?? []).sort((a, b) => a.date.localeCompare(b.date));
    const latest = list.at(-1);
    if (!latest || latest.date !== input.tradeDate) {
      missingCodes.push(code);
      gaps.add(`${code} 最新日线 ${latest?.date ?? "缺失"} 不是目标日 ${input.tradeDate}`);
      continue;
    }
    const previous = previousOpenDate ? list.find((item) => item.date === previousOpenDate) : undefined;
    const prevClose = positive(latest.prev_close) ? latest.prev_close
      : positive(previous?.close) ? previous!.close : null;
    const invalid: string[] = [];
    for (const field of ["open", "high", "low", "close"] as const) {
      if (!positive(latest[field])) invalid.push(field);
    }
    if (prevClose === null) invalid.push("prev_close");
    if (invalid.length === 0) {
      const open = latest.open as number, high = latest.high as number;
      const low = latest.low as number, close = latest.close as number;
      if (high < low || high < Math.max(open, close) || low > Math.min(open, close)) {
        invalid.push("OHLC 不相容");
      }
    }
    if (invalid.length > 0 || prevClose === null) {
      missingCodes.push(code);
      gaps.add(`${code} 日线不合格：${invalid.join("、") || "prev_close"}`);
      continue;
    }
    const returnPct = Math.round(((latest.close as number) / prevClose - 1) * 10000) / 100;
    facts.push({
      code, name: latest.name ?? code,
      open: latest.open as number, high: latest.high as number, low: latest.low as number,
      close: latest.close as number, prev_close: prevClose,
      return_pct: returnPct,
      ref: latest.ref ?? `market_bar:${code}:${latest.date}`,
    });
  }
  return {
    facts: facts.sort((a, b) => a.code.localeCompare(b.code)),
    gaps: [...gaps],
    missingCodes,
    asOf: boundAsOf ?? `${input.tradeDate}T15:00:00+08:00`,
  };
}

/** 补充读面已落账的缺口：只读本运行本分支的分时/广度证据行。 */
async function readContextEvidenceGaps(
  db: Pick<pg.Pool, "query">,
  input: { runId: string; branchId: string },
): Promise<string[]> {
  const { rows } = await db.query<{ gaps: unknown }>(
    `SELECT gaps_json AS gaps FROM agent_tool_evidence
      WHERE run_id = $1::bigint AND branch_id = $2 AND tool_name = ANY($3::text[])
      ORDER BY id`,
    [input.runId, input.branchId, [INTRADAY_TOOL, BREADTH_TOOL, SECTOR_TOOL, MESSAGES_TOOL]],
  );
  const gaps = new Set<string>();
  for (const row of rows) {
    for (const gap of (Array.isArray(row.gaps) ? row.gaps : [])) {
      if (typeof gap === "string" && gap.trim()) gaps.add(gap.trim());
    }
  }
  return [...gaps];
}

function evidencePrompt(ctx: PipelineRunContext, cutoffAt: string): string {
  return [
    "任务：盘后大盘手动分析（非正式版，只出只读结论）。",
    `行情日：${ctx.tradeDate}；本次可信信息截止：${cutoffAt}。`,
    "本次没有预冻结事实包。必须先调用 read_index_daily_bars 读取以下四个指数的日线：",
    `  ${REQUIRED_CODES.join("、")}。`,
    "四指数必取；另可读上证50/中证500/深证成指作风格背景，观察指数只作背景，不改变四份结论。",
    "该工具只返回截止前已可得的日线，不提供盘中报价；不要把它描述成当日盘中或实时行情。",
    "需要时再调用 read_index_intraday 读目标日分时量价：30m 优先，缺 30m 才给 60m，段上标明真实频率；没有分时不要用日线冒充。",
    "需要时调用 read_market_breadth 读目标日广度：只统计有可比前收的个股，母集与缺数分开给；未覆盖不能当平盘。",
    "需要时调用 read_sector_digest 读行业/概念板块摘要：两类分开，只有有限代表；无板块日K与成分覆盖不全要分开写，成分重叠不加总。",
    "需要时调用 read_postclose_messages 读目标日已核消息：按该日可信盘后截止取数，截止后才入库的不算已核、不得写进正文；工具报无法确定截止时就写缺项，不要猜。",
    "第一轮只提供读取工具；工具结果会在下一轮进入你的上下文，之后才接受提交。",
    "第一段：用 submit_market_commentary 交「今日盘面解读」，说明当天发生了什么、怎么解释、什么证据会改判；必须引用上一轮工具结果里出现过的 ref，空引用会被拒。",
    "第二段：再用 submit_market_conclusion 逐指数交下一交易日预期；四个指数各一份，三种情景合计 100%，写清 B 点；每份必须引用本指数在行情日的 ref。",
    "同一个响应里同时读取和提交无效：那条读取结果还没进入你的下一轮上下文，提交会被拒。",
    "缺项写清来源：工具没开放或本报告未评估（如资金流、衍生品）写「未评估」，不要写成数据缺失；工具已查但无合格数据或覆盖不足，按工具返回的缺口如实写；读取失败写读取失败。历史补跑的适用日已过，不写成缺数。",
    "没有拿到的数据写进 gaps，不要用推测或昨收冒充；没有回执就等于没有结论。",
  ].join("\n");
}

/**
 * 提交参数里模型声称引用的证据：只从结构化字段取，不从自由文本猜。
 * 盘面解读的发现各自带 evidence_refs；结论用 facts_refs/evidence_refs。
 */
function claimedRefsOf(toolName: string, args: Record<string, unknown>): string[] {
  const strings = (value: unknown): string[] =>
    Array.isArray(value) ? value.filter((item): item is string => typeof item === "string" && item.length > 0) : [];
  if (toolName === "submit_market_commentary") {
    const findings = Array.isArray(args.findings) ? args.findings : [];
    return [
      ...strings(args.facts_refs), ...strings(args.evidence_refs),
      ...findings.flatMap((finding) => strings((finding as { evidence_refs?: unknown }).evidence_refs)),
    ];
  }
  return [...strings(args.facts_refs), ...strings(args.evidence_refs)];
}

/**
 * 已经进入模型请求上下文的证据引用：只认读取工具的结果消息。
 * 同批先执行、已落库但尚未回喂给模型的证据不算“模型已收到”。
 */
const READ_TOOLS = new Set([READ_TOOL, INTRADAY_TOOL, BREADTH_TOOL, SECTOR_TOOL, MESSAGES_TOOL]);

function deliveredRefs(messages: KernelLoopState["messages"]): Set<string> {
  const refs = new Set<string>();
  for (const message of messages) {
    if (message.role !== "toolResult") continue;
    const toolName = typeof message.toolName === "string" ? message.toolName : "";
    if (!READ_TOOLS.has(toolName)) continue;
    const text = (message.content ?? []).map((part) => part.text ?? "").join("");
    if (!text) continue;
    let payload: { rows?: EvidenceRow[]; refs?: unknown } | null = null;
    try {
      payload = JSON.parse(text) as { rows?: EvidenceRow[]; refs?: unknown };
    } catch {
      payload = null;
    }
    if (Array.isArray(payload?.refs)) {
      for (const ref of payload.refs) if (typeof ref === "string" && ref) refs.add(ref);
    }
    for (const row of payload?.rows ?? []) {
      if (!row?.code || !row.date) continue;
      refs.add(row.ref ?? `market_bar:${row.code}:${row.date}`);
    }
  }
  return refs;
}

function toIndexFact(row: EvidenceRow): IndexFact {
  return {
    code: row.code, name: row.name ?? row.code,
    open: row.open ?? null, high: row.high ?? null, low: row.low ?? null,
    close: row.close, prev_close: row.prev_close ?? null,
    return_pct: row.return_pct
      ?? (Number.isFinite(row.close) && Number.isFinite(row.prev_close) && (row.prev_close as number) > 0
        ? Math.round((((row.close as number) / (row.prev_close as number)) - 1) * 10000) / 100
        : null),
    ref: row.ref ?? `market_bar:${row.code}:${row.date}`,
  };
}

export interface MarketEvidenceHandlerDeps {
  /** 测试/受控装配注入模型入口；生产不传，走既有模型配置。 */
  resolveRuntime?: (pool: pg.Pool, modelId: unknown) => Promise<Awaited<ReturnType<typeof resolveActiveChatModel>>>;
  readRunSnapshot?: typeof readRunSnapshot;
  loadFrozenBranch?: typeof loadFrozenBranch;
  /** 测试注入：复用真实日线工具链，只替换取数与证据存取端口。 */
  toolDeps?: {
    readIndexBars?: Parameters<typeof createIndexDailyBarsReadTool>[0]["readIndexBars"];
    recordEvidence?: Parameters<typeof createIndexDailyBarsReadTool>[0]["recordEvidence"];
    readEvidence?: Parameters<typeof createIndexDailyBarsReadTool>[0]["readEvidence"];
    /** 分时/广度读服务（测试注入；生产默认接既有库内读服务）。 */
    readIntraday?: ContextToolDeps["readIntraday"];
    readBreadth?: ContextToolDeps["readBreadth"];
    readSector?: ContextToolDeps["readSector"];
    readMessages?: ContextToolDeps["readMessages"];
  };
}

export function createMarketEvidenceHandler(
  pool: pg.Pool, deps: MarketEvidenceHandlerDeps = {},
): AnalysisTaskHandler {
  return {
    domain: "market",
    protocol: ANALYSIS_EVIDENCE_SCHEMA,
    supportsPhase: (phase: SessionPhase) => phase === "postclose",

    // 工具按需协议不经过预取数/冻结，这几个入口不应被调用；显式拒绝，避免静默造快照。
    async acquire() { throw new ApiError(409, "EVIDENCE_MODE_NO_ACQUIRE", "工具按需运行不预取全量事实"); },
    async process() { throw new ApiError(409, "EVIDENCE_MODE_NO_PROCESS", "工具按需运行不预加工全量事实"); },
    async assemble() { throw new ApiError(409, "EVIDENCE_MODE_NO_ASSEMBLE", "工具按需运行不组装冻结事实包"); },
    async execute() { throw new ApiError(409, "EVIDENCE_MODE_NO_EXECUTE", "请走 executeEvidence"); },

    async executeEvidence(ctx: PipelineRunContext): Promise<unknown> {
      const snapshots = deps.readRunSnapshot ?? readRunSnapshot;
      const branches = deps.loadFrozenBranch ?? loadFrozenBranch;
      const runSnapshot = await snapshots(pool, ctx.runId);
      const branch = runSnapshot.agents[0];
      if (!branch) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的主 Agent 分支");
      const identity = await branches(pool, { runId: ctx.runId, branchId: branch.branch_id });
      if (!(identity.tools ?? []).includes("market")) {
        throw new ApiError(403, "TOOL_NOT_AUTHORIZED", "该冻结版本未授权大盘工具");
      }
      const runtime = await (deps.resolveRuntime ?? resolveActiveChatModel)(pool, identity.model_id);
      const cutoffAt = runSnapshot.cutoff_at || ctx.analysisAt.toISOString();
      const anchorAt = `${ctx.tradeDate}T15:00:00+08:00`;
      const scope: MarketLevelScope = {
        facts: [], bar_date: ctx.tradeDate, for_date: runSnapshot.for_date ?? ctx.forDate,
        cutoff_at: cutoffAt,
      };
      const tool = createIndexDailyBarsReadTool({
        pool, runId: ctx.runId, branchId: branch.branch_id, attempt: ctx.attempt,
        scopeKey: `market:${ctx.tradeDate}`,
        // 重试/恢复由服务端写 evidence_replay_only；缺原证据时工具直接报缺，不补采。
        mode: ctx.evidenceReplayOnly === true ? "replay_only" : "first",
        anchorAt, cutoffAt, tradeDate: ctx.tradeDate, lookback: LOOKBACK,
        readIndexBars: deps.toolDeps?.readIndexBars,
        recordEvidence: deps.toolDeps?.recordEvidence,
        readEvidence: deps.toolDeps?.readEvidence,
      });
      const readSpec = {
        name: READ_TOOL,
        description: "读取大盘指数历史日线（核心四指数必须取；另可读上证50/中证1000/中证500/深证成指作背景，不提供盘中报价）",
        parameters: {
          type: "object",
          properties: {
            codes: {
              type: "array", items: { type: "string", enum: MARKET_FACT_INDICES.map((index) => index.code) },
              description: "四个必交指数 000001.SH/000300.SH/399006.SZ/000688.SH；观察指数 000016.SH/000852.SH/000905.SH/399001.SZ 仅作背景",
            },
          },
          required: ["codes"],
        },
      };
      const readHandler = async (args: Record<string, unknown>) => {
        const codes = Array.isArray(args.codes) ? args.codes.map(String) : [];
        const outcome = await tool({ codes });
        if (!outcome.ok) return outcome;
        const payload = outcome.payload as { rows?: EvidenceRow[] };
        const facts = (payload.rows ?? []).map(toIndexFact);
        if (facts.length > 0) {
          const byCode = new Map(scope.facts.map((fact) => [fact.code, fact]));
          for (const fact of facts) byCode.set(fact.code, fact);
          scope.facts = [...byCode.values()];
          scope.bar_date = (payload.rows ?? []).map((row) => row.date).sort().at(-1) ?? scope.bar_date;
        }
        return outcome;
      };

      // 补充读面：同一实验证与回放契约；只做背景事实，不改四指数门槛。
      const contextRuntime: ContextRuntime = {
        pool, runId: ctx.runId, branchId: branch.branch_id, attempt: ctx.attempt,
        scopeKey: `market:${ctx.tradeDate}`,
        mode: ctx.evidenceReplayOnly === true ? "replay_only" : "first",
        anchorAt, cutoffAt, tradeDate: ctx.tradeDate,
        authorizedCodes: MARKET_FACT_INDICES.map((index) => index.code),
      };
      const defaultReaders = createContextReaders(pool);
      const contextDeps: ContextToolDeps = {
        readIntraday: deps.toolDeps?.readIntraday ?? defaultReaders.readIntraday,
        readBreadth: deps.toolDeps?.readBreadth ?? defaultReaders.readBreadth,
        readSector: deps.toolDeps?.readSector ?? defaultReaders.readSector,
        readMessages: deps.toolDeps?.readMessages ?? defaultReaders.readMessages,
        recordEvidence: deps.toolDeps?.recordEvidence,
        readEvidence: deps.toolDeps?.readEvidence,
      };
      const intradaySpec = {
        name: INTRADAY_TOOL,
        description: "读取目标日指数分时量价：30m 优先，缺 30m 才用 60m 并在段上标明真实频率；不给盘中实时报价",
        parameters: { type: "object", properties: {}, required: [] },
      };
      const breadthSpec = {
        name: BREADTH_TOOL,
        description: "读取目标日市场广度：涨跌家数、可比母集与缺数；覆盖不足如实报，不当平盘",
        parameters: { type: "object", properties: {}, required: [] },
      };
      const sectorSpec = {
        name: SECTOR_TOOL,
        description: "读取目标日行业/概念板块摘要：分开两类、只给有限代表，区分无板块日K与成分覆盖不全；成分重叠不加总",
        parameters: { type: "object", properties: {}, required: [] },
      };
      const messagesSpec = {
        name: MESSAGES_TOOL,
        description: "读取目标分析日的已核盘后消息：按该日可信盘后截止取数，截止后才入库的不算已核、也不进正文；无法确定截止时明确报缺",
        parameters: { type: "object", properties: {}, required: [] },
      };
      const intradayHandler = async () => readIndexIntradayTool(contextRuntime, contextDeps);
      const breadthHandler = async () => readMarketBreadthTool(contextRuntime, contextDeps);
      const sectorHandler = async () => readSectorDigestTool(contextRuntime, contextDeps);
      const messagesHandler = async () => readPostcloseMessagesTool(contextRuntime, contextDeps);
      const readSpecs = [readSpec, intradaySpec, breadthSpec, sectorSpec, messagesSpec];

      const runCtx: RunToolContext = {
        run_id: ctx.runId, branch_id: branch.branch_id, stage: "market",
        attempt: ctx.attempt, tools: identity.tools, frozen_submission_branch: true,
      };
      const submit = submitToolsFor(pool, runCtx, {}, undefined, scope);
      // 本批只开放三个读工具（日线、分时、广度）与两个提交工具。
      // 历史行情/板块展开/网页工具即使被旧工厂装配出来，也不能进入本协议的模型上下文。
      const allowed = new Set([
        READ_TOOL, INTRADAY_TOOL, BREADTH_TOOL, SECTOR_TOOL, MESSAGES_TOOL,
        "submit_market_commentary", "submit_market_conclusion",
      ]);
      const submitSpecs = submit.specs.filter((spec) => allowed.has(spec.name));
      const submitHandlers = Object.fromEntries(
        Object.entries(submit.handlers).filter(([name]) => allowed.has(name)),
      );
      // 本轮模型请求里实际包含的证据引用；只有它才是本轮可提交引用的范围。
      // 初始为空：库中已有证据不算“本次模型已读”，必须先回放并进入下一轮请求。
      let visibleRefs = new Set<string>();
      type SubmitHandler = (args: Record<string, unknown>) => Promise<{ ok: boolean; payload: unknown }>;
      const guardSubmit = (name: string, handler: SubmitHandler): SubmitHandler => async (args) => {
        const refs = claimedRefsOf(name, args);
        if (name === "submit_market_commentary" && refs.length === 0) {
          throw new ApiError(400, "EVIDENCE_REFS_REQUIRED",
            "盘面解读必须引用本轮模型请求里已收到的行情证据，不接受无引用提交");
        }
        const unseen = refs.filter((ref) => !visibleRefs.has(ref));
        if (unseen.length > 0) {
          throw new ApiError(400, "EVIDENCE_NOT_DELIVERED",
            `这些证据还没有进入模型上下文：${unseen.join("、")}；只能引用上一轮工具结果里的 ref`);
        }
        if (name === "submit_market_conclusion") {
          const indexCode = String(args.index_code ?? "");
          if (!refs.some((ref) => ref.startsWith(`market_bar:${indexCode}:`))) {
            throw new ApiError(400, "EVIDENCE_INDEX_MISMATCH",
              `${indexCode} 的结论必须引用本指数的行情证据，不能只引其它指数`);
          }
        }
        return handler(args);
      };
      const guardedHandlers = Object.fromEntries(
        Object.entries(submitHandlers).map(([name, handler]) => [name, guardSubmit(name, handler as SubmitHandler)]),
      );
      const receipts = await submissionReceiptsOf(pool, ctx.runId, { branchId: branch.branch_id, agentVersionId: branch.agent_version_id, agentBranchId: branch.branch_id }) as never;
      const loop = await runToolLoop({
        pool, run: runCtx, runtime,
        systemPrompt: identity.prompt_content ?? "",
        userPrompt: evidencePrompt(ctx, cutoffAt),
        modelSnapshot: identity.model_snapshot,
        maxSteps: 10,
        // 大盘盘后分析是长推理：只取消“单次调用固定截断”，不取消整轮截止、
        // 人工取消、失主回收与 10 次出站上限。
        singleCallTimeout: "disabled",
        expect: { kind: "market_postclose" },
        specs: [...readSpecs, ...submitSpecs] as never,
        handlers: {
          [READ_TOOL]: readHandler,
          [INTRADAY_TOOL]: intradayHandler,
          [BREADTH_TOOL]: breadthHandler,
          [SECTOR_TOOL]: sectorHandler,
          [MESSAGES_TOOL]: messagesHandler,
          ...guardedHandlers,
        } as never,
        marketScope: scope,
        initialReceipts: receipts,
        onRound: ({ step, messages }) => {
          // 每轮按“本次请求真正包含的消息”重算可见证据，不累积同批未回喂的结果。
          visibleRefs = deliveredRefs(messages);
          // 首轮只开放读取：模型必须先拿到工具结果，后续轮次才允许提交。
          return step === 1 ? { tools: readSpecs as never } : undefined;
        },
        diagnostics: { data_mode: "tool_evidence", cutoff_at: cutoffAt, trade_date: ctx.tradeDate },
      });
      return {
        generator: "model", steps: loop.steps, submissions: loop.submissions.length,
        // 只回传被拒码，便于排查“证据没进入模型上下文”这类准入问题；不含正文。
        rejections: loop.rejections.map((item) => item.code),
      };
    },

    async commit(client: TransactionDb, _result: unknown, ctx: PipelineRunContext): Promise<CommitOutcome> {
      // 回执、覆盖、正文、证据全部按同一冻结主分支读；别支回执不能补本支缺口。
      const runSnapshot = await readRunSnapshot(client, ctx.runId);
      const branchId = runSnapshot.agents[0]?.branch_id;
      const agentVersionId = runSnapshot.agents[0]?.agent_version_id;
      if (!branchId || !agentVersionId) {
        throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结的主 Agent 分支");
      }
      const coverage = await marketSubmissionCoverage(client, ctx.runId, { agentVersionId, agentBranchId: branchId });
      if (!coverage.complete) {
        throw new ApiError(409, "EVIDENCE_INCOMPLETE",
          `四指数回执不齐（缺 ${coverage.missing.join("、") || "未提交"}），拒绝发布`,
          { missing_codes: coverage.missing, trade_date: ctx.tradeDate });
      }
      const commentary = await marketCommentaryOf(client, ctx.runId, {
        branchId, agentVersionId, agentBranchId: branchId,
      });
      if (!commentary) {
        throw new ApiError(409, "EVIDENCE_INCOMPLETE", "缺盘面解读回执，拒绝发布",
          { missing_codes: ["market_commentary"], trade_date: ctx.tradeDate });
      }
      const bundle = await readEvidenceFactBundle(client, {
        runId: ctx.runId, branchId, tradeDate: ctx.tradeDate,
      });
      if (bundle.missingCodes.length > 0) {
        throw new ApiError(409, "EVIDENCE_INCOMPLETE",
          `缺目标日 ${ctx.tradeDate} 的必要指数证据（${bundle.missingCodes.join("、")}）：${bundle.gaps.join("；")}`,
          { missing_codes: bundle.missingCodes, trade_date: ctx.tradeDate });
      }
      const facts = bundle.facts;
      const submitted = await submissionContents(client, ctx.runId, { agentVersionId, agentBranchId: branchId });
      // 续跑可能留下同一指数的多版回执：按提交顺序只保留最后一版，避免报告重复。
      const byIndex = new Map<string, {
        index_code: string; trend_summary: string; scenarios: unknown[];
      }>();
      for (const item of submitted) {
        const content = item.content as { index_code?: string; trend_summary?: string; scenarios?: unknown[] };
        const indexCode = String(content.index_code ?? "");
        if (!indexCode) continue;
        byIndex.set(indexCode, {
          index_code: indexCode,
          trend_summary: String(content.trend_summary ?? ""),
          scenarios: attachLevelsForIndex(facts, indexCode, content.scenarios as never ?? []),
        });
      }
      const perIndex = [...byIndex.values()];
      if (perIndex.length < REQUIRED_CODES.length) {
        throw new ApiError(409, "EVIDENCE_INCOMPLETE", "指数结论数量不足四个，拒绝发布");
      }
      // material gaps：证据/盘面/运行已有缺项都要带出去，不能固定写空数组。
      const runGapRes = await client.query<{ data_gaps: unknown }>(
        "SELECT data_gaps FROM job_run WHERE id = $1::bigint", [ctx.runId],
      );
      const runGaps = Array.isArray(runGapRes.rows[0]?.data_gaps)
        ? (runGapRes.rows[0]!.data_gaps as unknown[]).filter((gap): gap is string => typeof gap === "string")
        : [];
      const commentaryGaps = Array.isArray((commentary as { gaps?: unknown }).gaps)
        ? ((commentary as { gaps: unknown[] }).gaps).filter((gap): gap is string => typeof gap === "string")
        : [];
      // 补充读面（分时/广度）已查出的覆盖缺口也要进报告，不能因模型没写就消失。
      const contextGaps = await readContextEvidenceGaps(client, {
        runId: ctx.runId, branchId,
      });
      const gaps = [...new Set([...bundle.gaps, ...contextGaps, ...commentaryGaps, ...runGaps])];
      // 有缺项只发布 partial，不因模型交齐回执就升级为完整结论。
      const outcome = gaps.length > 0 ? "partial" as const : "complete" as const;
      const indexValues = REQUIRED_CODES.map((code) => {
        const fact = facts.find((item) => item.code === code)!;
        return {
          code, name: fact.name, close: fact.close, prev_close: fact.prev_close,
          return_pct: fact.return_pct,
        };
      });
      await client.query(
        `INSERT INTO market_analysis_result
           (run_id, kind, commentary_json, indices_json, recap_json, gaps_json)
         VALUES ($1::bigint, 'postclose', $2::jsonb, $3::jsonb, $4::jsonb, $5::jsonb)
         ON CONFLICT (run_id) DO NOTHING`,
        [
          ctx.runId, JSON.stringify(commentary), JSON.stringify(perIndex),
          JSON.stringify({
            formal: false, non_formal_reason: "manual_tool_evidence",
            as_of: bundle.asOf, for_date: ctx.forDate, index_values: indexValues, gaps,
          }),
          JSON.stringify(gaps),
        ],
      );
      return {
        outcome,
        headline: {
          formal: false, data_mode: "tool_evidence", indices: perIndex.length,
          as_of: bundle.asOf, for_date: ctx.forDate, gaps,
        },
        gaps,
      };
    },

    async resumeCommit(client: TransactionDb, ctx: PipelineRunContext): Promise<CommitOutcome> {
      // 提交阶段崩溃只核对既有回执与证据，不重新调模型。
      return this.commit(client, null, ctx);
    },
  };
}

// 保持与指数清单同源，避免页面或提示词另写一份四指数表。
export const MARKET_EVIDENCE_REQUIRED_NAMES = REQUIRED_CODES.map((code) =>
  MARKET_FACT_INDICES.find((index) => index.code === code)?.name ?? code);
