// 大盘按需证据的补充读面：指数分时量价与市场广度。
// 与日线工具同一契约：精确键回放必经 → replay_only 缺证据零取数 → 首次取数先落库再返回。
// 只做“读并落证据”，不改四个重点指数的结论门槛，也不进队预取。
import {
  readEvidenceByKey, recordToolEvidence, type ToolEvidenceRow,
} from "../../../agent/evidence/store.js";
import {
  runEvidenceReadThrough,
} from "../../../agent/evidence/read-through.js";
import type { IntradaySegment, MarketBreadth } from "../../workbench/market-expectation-service.js";
import type {
  IntradayCoverageIndex, PostcloseMessageEvidence, PostcloseMessage, SectorDigestCoverage,
} from "../../workbench/market-facts.js";

export interface IntradayReadData {
  tradeDate: string;
  segments: Array<IntradaySegment & { ref: string }>;
  indices: IntradayCoverageIndex[];
  coverage: {
    covered_indices: number;
    total_indices: number;
    by_freq: Record<"30m" | "60m", { indices: number; covered_bars: number; expected_bars: number }>;
  };
  session_rule: string;
  gaps: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  /** 数据版本的实际可得时刻；拿不到真实抓取时间时退回截止，并在 note 里写明。 */
  availableAt: string;
  availabilityNote: string;
  sourceTimes: { earliest: string | null; latest: string | null };
}

export interface SectorReadData {
  tradeDate: string;
  digest: SectorDigestCoverage;
  gaps: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  availableAt: string;
  availabilityNote: string;
}

export interface MessagesReadData {
  evidence: PostcloseMessageEvidence;
  gaps: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  availableAt: string;
  availabilityNote: string;
}

export interface BreadthReadData {
  tradeDate: string;
  breadth: MarketBreadth;
  gaps: string[];
  source: string;
  dataVersion: string;
  asOf: string;
  availableAt: string;
  availabilityNote: string;
  sourceTimes: { earliest: string | null; latest: string | null } | null;
}

export interface ContextToolDeps {
  /** 复用既有分时服务；测试注入假实现，不连库。 */
  readIntraday?: (input: {
    tradeDate: string; anchorAt: string; cutoffAt: string; codes: readonly string[];
  }) => Promise<IntradayReadData>;
  /** 复用既有广度服务；测试注入假实现，不连库。 */
  readBreadth?: (input: { tradeDate: string; anchorAt: string; cutoffAt: string }) => Promise<BreadthReadData>;
  /** 复用既有板块摘要；测试注入假实现，不连库。 */
  readSector?: (input: { tradeDate: string; cutoffAt: string; limit: number }) => Promise<SectorReadData>;
  /** 复用既有已核消息；返回 null 表示无法确定可信历史截止（工具报缺、不查询）。 */
  readMessages?: (input: { tradeDate: string; runCutoffAt: string; anchorAt: string }) => Promise<MessagesReadData | null>;
  recordEvidence?: typeof recordToolEvidence;
  readEvidence?: typeof readEvidenceByKey;
}

export interface ContextRuntime {
  pool: unknown;
  runId: string;
  branchId: string;
  attempt: number;
  scopeKey: string;
  mode: "first" | "replay_only";
  anchorAt: string;
  cutoffAt: string;
  tradeDate: string;
  authorizedCodes: readonly string[];
}

export interface ContextToolOutcome {
  ok: boolean;
  payload: Record<string, unknown>;
  evidence?: ToolEvidenceRow;
}

export const INTRADAY_TOOL = "read_index_intraday";
export const BREADTH_TOOL = "read_market_breadth";
export const SECTOR_TOOL = "read_sector_digest";
export const MESSAGES_TOOL = "read_postclose_messages";
const INTRADAY_VERSION = "index-intraday@v1";
const BREADTH_VERSION = "market-breadth@v1";
const ALGO_INTRADAY = "intraday-with-volume@v1";
const ALGO_BREADTH = "market-breadth@v1";

/**
 * 指数分时量价：只读目标日 30m/60m，30m 缺失回退 60m 并在段上标明真实频率。
 * 每个存在的段给稳定 ref（含频率与代码）；缺段的指数逐条报缺口，不按平盘补齐。
 */
export async function readIndexIntradayTool(
  deps: ContextRuntime, toolDeps: ContextToolDeps,
): Promise<ContextToolOutcome> {
  const request = {
    trade_date: deps.tradeDate,
    codes: [...deps.authorizedCodes].sort(),
    freq_preference: "30m>60m",
  };
  return runEvidenceReadThrough({ ...deps }, toolDeps, {
    readErrorCode: "MARKET_READ_FAILED",
    readErrorMessage: "数据读取失败，未返回事实",
    toolName: INTRADAY_TOOL, toolVersion: INTRADAY_VERSION, algoVersion: ALGO_INTRADAY,
    request,
    fetch: async () => {
      const reader = toolDeps.readIntraday;
      if (!reader) throw new Error("未装配分时读取");
      const data = await reader({
        tradeDate: deps.tradeDate, anchorAt: deps.anchorAt, cutoffAt: deps.cutoffAt,
        codes: deps.authorizedCodes,
      });
      const frequencyNote = "30m 优先，缺失才用 60m；同一指数不混用频率，段上标明实际频率与时段";
      const segments = data.segments.map((segment) => ({
        ...segment,
        ref: segment.ref || `intraday_${segment.freq}:${segment.code}:${data.tradeDate}`,
      }));
      // 引用到具体段：段 ref 含频率与日期，点 ref 再加真实时刻，避免借用日线 ref。
      const refs = [
        ...segments.map((segment) => segment.ref),
        ...segments.flatMap((segment) => segment.points
          .map((point) => point.ref)
          .filter((ref): ref is string => typeof ref === "string" && ref.length > 0)),
      ];
      const payload = {
        as_of: data.asOf,
        source: data.source,
        trade_date: data.tradeDate,
        frequency_note: frequencyNote,
        session_rule: data.session_rule,
        coverage: data.coverage,
        indices: data.indices,
        segments,
        gaps: data.gaps,
        refs,
        source_available_at: data.sourceTimes,
        availability_note: data.availabilityNote,
      };
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source,
        dataVersion: data.dataVersion, payload, gaps: data.gaps,
      };
    },
  });
}

/**
 * 市场广度：只报有当日日线且有可比前收的样本，母集与缺数分开写。
 * 未覆盖或无比前收的个股不计入涨跌家数，也不当平盘。
 */
export async function readMarketBreadthTool(
  deps: ContextRuntime, toolDeps: ContextToolDeps,
): Promise<ContextToolOutcome> {
  const request = { trade_date: deps.tradeDate, scope: "all_a_share_daily" };
  return runEvidenceReadThrough({ ...deps }, toolDeps, {
    readErrorCode: "MARKET_READ_FAILED",
    readErrorMessage: "数据读取失败，未返回事实",
    toolName: BREADTH_TOOL, toolVersion: BREADTH_VERSION, algoVersion: ALGO_BREADTH,
    request,
    fetch: async () => {
      const reader = toolDeps.readBreadth;
      if (!reader) throw new Error("未装配广度读取");
      const data = await reader({
        tradeDate: deps.tradeDate, anchorAt: deps.anchorAt, cutoffAt: deps.cutoffAt,
      });
      const ref = `market_breadth:all:${data.tradeDate}`;
      const breadth = data.breadth;
      const payload = {
        as_of: data.asOf,
        source: data.source,
        trade_date: data.tradeDate,
        breadth,
        scope: "覆盖样本，不是全市场齐全；未覆盖不计涨跌、不当平盘",
        coverage: {
          today_bars: breadth.today_total ?? null,
          comparable: breadth.comparable,
          prev_missing: breadth.prev_missing ?? null,
          prev_late: breadth.prev_late ?? null,
          prev_invalid: breadth.prev_invalid ?? null,
          missing: breadth.missing,
          universe: breadth.universe ?? null,
          universe_comparable: breadth.universe_comparable ?? null,
          ratio: breadth.coverage_ratio ?? null,
        },
        gaps: data.gaps,
        refs: [ref],
        source_available_at: data.sourceTimes,
        availability_note: data.availabilityNote,
      };
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source,
        dataVersion: data.dataVersion, payload, gaps: data.gaps,
      };
    },
  });
}

/**
 * 板块摘要：行业/概念分开，只回有限代表；区分无板块日K与成分覆盖不全。
 * 成分重叠，不做跨板块加总。
 */
export async function readSectorDigestTool(
  deps: ContextRuntime, toolDeps: ContextToolDeps,
): Promise<ContextToolOutcome> {
  const limit = 8;
  const request = { trade_date: deps.tradeDate, scope: "industry_concept", representative_limit: limit };
  return runEvidenceReadThrough({ ...deps }, toolDeps, {
    readErrorCode: "MARKET_READ_FAILED",
    readErrorMessage: "数据读取失败，未返回事实",
    toolName: SECTOR_TOOL, toolVersion: "sector-digest@v1", algoVersion: "sector-summary@v1",
    request,
    fetch: async () => {
      const reader = toolDeps.readSector;
      if (!reader) throw new Error("未装配板块摘要");
      const data = await reader({ tradeDate: deps.tradeDate, cutoffAt: deps.cutoffAt, limit });
      const refs = [
        ...data.digest.industry.representatives.map((row) => row.ref),
        ...data.digest.concept.representatives.map((row) => row.ref),
      ];
      const payload = {
        as_of: data.asOf,
        source: data.source,
        trade_date: data.tradeDate,
        representative_limit: data.digest.representative_limit,
        industry: data.digest.industry,
        concept: data.digest.concept,
        scope_note: "行业与概念分开；成分重叠，不做跨板块加总；代表行只是有限样本",
        gaps: data.gaps,
        refs,
        source_available_at: null,
        availability_note: data.availabilityNote,
      };
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source,
        dataVersion: data.dataVersion, payload, gaps: data.gaps,
      };
    },
  });
}

/**
 * 已核消息：以目标分析日真实可信的盘后截止取数，不用次日补跑的入队时间。
 * 发布与入库分别校验；截止后才入库的记录不进正文，也不计未核。
 */
export async function readPostcloseMessagesTool(
  deps: ContextRuntime, toolDeps: ContextToolDeps,
): Promise<ContextToolOutcome> {
  const request = { trade_date: deps.tradeDate, scope: "postclose_verified" };
  const outcome = await runEvidenceReadThrough({ ...deps }, toolDeps, {
    readErrorCode: "MARKET_READ_FAILED",
    readErrorMessage: "数据读取失败，未返回事实",
    toolName: MESSAGES_TOOL, toolVersion: "postclose-messages@v1", algoVersion: "verified-news@v1",
    request,
    fetch: async () => {
      const reader = toolDeps.readMessages;
      if (!reader) throw new Error("未装配消息读取");
      const data = await reader({
        tradeDate: deps.tradeDate, runCutoffAt: deps.cutoffAt, anchorAt: deps.anchorAt,
      });
      if (!data) {
        const gaps = ["MESSAGE_CUTOFF_UNKNOWN：无法确定目标分析日可信的盘后信息截止，本次不取消息"];
        return {
          asOf: deps.anchorAt, availableAt: deps.cutoffAt,
          source: "market_news_item", dataVersion: "unknown",
          payload: {
            as_of: deps.anchorAt, trade_date: deps.tradeDate,
            status: "cutoff_unknown", messages: [], unverified_at_cutoff: 0, arrived_late: 0,
            gaps, refs: [], availability_note: gaps[0],
          },
          gaps,
        };
      }
      const evidence = data.evidence;
      const payload = {
        as_of: deps.anchorAt,
        source: data.source,
        trade_date: evidence.analysis_date,
        status: evidence.status,
        cutoff_at: evidence.cutoff_at,
        cutoff_source: evidence.cutoff_source,
        cutoff_note: evidence.cutoff_source === "day_bound"
          ? "日界为保守回放上界，不是真实冻结时点"
          : "沿用运行冻结时点",
        window_hours: evidence.window_hours,
        messages: evidence.messages,
        unverified_at_cutoff: evidence.unverified_at_cutoff,
        // 晚到条数只留在证据行里供后台排查，不交给模型当材料或报告缺项。
        diagnostics: { arrived_late: evidence.arrived_late },
        gaps: data.gaps,
        refs: evidence.messages.map((message: PostcloseMessage) => message.ref),
        source_available_at: null,
        availability_note: data.availabilityNote,
      };
      return {
        asOf: data.asOf, availableAt: data.availableAt, source: data.source,
        dataVersion: data.dataVersion, payload, gaps: data.gaps,
      };
    },
  });
  // 诊断字段从回给模型的载荷里剔除（首次与回放一致），证据行仍保留原值。
  if (outcome.ok && outcome.payload && "diagnostics" in outcome.payload) {
    const { diagnostics: _diagnostics, ...visible } = outcome.payload as Record<string, unknown>;
    return { ...outcome, payload: visible };
  }
  return outcome;
}

/** 生产装配：把既有库内读服务接到工具上；不采集、不外采。 */
export function createContextReaders(pool: unknown): Required<Pick<ContextToolDeps, "readIntraday" | "readBreadth" | "readSector" | "readMessages">> {
  return {
    readIntraday: async ({ tradeDate, anchorAt, cutoffAt, codes }) => {
      const { intradayMarketCoverage } = await import("../../workbench/market-facts.js");
      const data = await intradayMarketCoverage(pool as never, tradeDate, "Asia/Shanghai", {
        anchorAt, cutoff: cutoffAt, codes,
      });
      // 真实抓取时刻优先；拿不到才退回可信截止，并明确是上界而非事实时刻。
      const availableAt = data.source_times.latest ?? cutoffAt;
      return {
        tradeDate,
        segments: data.segments,
        indices: data.indices,
        coverage: data.coverage,
        session_rule: data.session_rule,
        gaps: data.gaps,
        source: "market_bar",
        dataVersion: `market_bar:30m/60m:fetched_at<=${cutoffAt}`,
        asOf: anchorAt,
        availableAt,
        availabilityNote: data.source_times.latest
          ? `数据实际抓取时间 ${data.source_times.earliest ?? "?"} ~ ${data.source_times.latest}`
          : "未取到真实抓取时间，只有可信截止上界",
        sourceTimes: data.source_times,
      };
    },
    readBreadth: async ({ tradeDate, anchorAt, cutoffAt }) => {
      const { marketBreadth } = await import("../../workbench/market-facts.js");
      const breadth = await marketBreadth(pool as never, tradeDate, cutoffAt);
      const gaps: string[] = [];
      if (breadth.comparable === 0) {
        gaps.push(`NO_QUALIFIED_DATA：${tradeDate} 无双可比个股，广度无样本`);
      }
      const prevMissing = breadth.prev_missing ?? 0;
      const prevLate = breadth.prev_late ?? 0;
      const prevInvalid = breadth.prev_invalid ?? 0;
      if (prevMissing + prevLate + prevInvalid > 0) {
        gaps.push(`COVERAGE_PARTIAL：前收不足 ${prevMissing + prevLate + prevInvalid} 只`
          + `（缺前收 ${prevMissing}、截止后才可得 ${prevLate}、前收无效 ${prevInvalid}），未计入涨跌家数`);
      }
      if (breadth.universe === null || breadth.universe === undefined) {
        gaps.push("COVERAGE_UNKNOWN：未取到可信母集，不给覆盖比例");
      }
      const availableAt = breadth.source_available_at?.latest ?? cutoffAt;
      return {
        tradeDate,
        breadth,
        gaps,
        source: "market_bar",
        dataVersion: `market_bar:day:fetched_at<=${cutoffAt}`,
        asOf: anchorAt,
        availableAt,
        availabilityNote: breadth.source_available_at?.latest
          ? `数据实际抓取时间 ${breadth.source_available_at.earliest} ~ ${breadth.source_available_at.latest}`
          : "未取到真实抓取时间，只有可信截止上界",
        sourceTimes: breadth.source_available_at ?? null,
      };
    },
    readSector: async ({ tradeDate, cutoffAt, limit }) => {
      const { sectorDigestCoverage } = await import("../../workbench/market-facts.js");
      const digest = await sectorDigestCoverage(pool as never, tradeDate, cutoffAt, { limit });
      return {
        tradeDate,
        digest,
        gaps: digest.gaps,
        source: "sector_summary",
        dataVersion: `sector_summary:fetched_at<=${cutoffAt}`,
        asOf: `${tradeDate}T15:00:00+08:00`,
        availableAt: cutoffAt,
        availabilityNote: "板块摘要未逐条暴露抓取时间，只有可信截止上界",
      };
    },
    readMessages: async ({ tradeDate, runCutoffAt, anchorAt }) => {
      const { postcloseMessagesAt, resolveHistoricalMessageCutoff } = await import("../../workbench/market-facts.js");
      const resolved = resolveHistoricalMessageCutoff({ targetDate: tradeDate, runCutoffAt });
      if (!resolved) return null;
      const evidence = await postcloseMessagesAt(pool as never, tradeDate, resolved.cutoffAt);
      return {
        evidence: { ...evidence, cutoff_source: resolved.source },
        gaps: evidence.gaps,
        source: "market_news_item",
        dataVersion: `market_news_item:published_at<=${resolved.cutoffAt}&fetched_at<=${resolved.cutoffAt}`,
        asOf: anchorAt,
        availableAt: resolved.cutoffAt,
        availabilityNote: (resolved.source === "run_frozen"
          ? "信息截止沿用运行冻结时点（真实分析时点）"
          : "信息截止取目标分析日日界前 1ms：这是保守回放上界，不是真实冻结时点，也不用次日补跑入队时间")
          + "；消息逐条给出发布时间，入库时间只校验不晚于该截止",
      };
    },
  };
}
