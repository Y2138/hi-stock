// Agent 工具循环：模型只能通过系统提供的提交工具交结论，运行/分支/阶段由运行器绑定。
// 模型无法从参数里指定身份、目标日或入池状态；同一次运行重复提交由提交服务幂等返回原回执。
import fs from "node:fs";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { closeRunMetric, openRunMetric, recordToolCall, runMetricKey } from "./agent-metrics.js";
import { appendRunEvent } from "./agent-timeline.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import { submitMarketCommentary, submitMarketConclusion, submitSectorSelection, type SubmissionReceipt } from "./submission-service.js";
import { assertMarketLevels } from "./price-levels.js";
import { webToolsFor, type WebToolDeps } from "./web-tools.js";
import { acquireModelSlot, MODEL_QUOTA_WAIT_MS, MODEL_SLOT_LEASE_MS } from "./model-quota.js";
import { runKernelLoop, type KernelLoopState } from "../../agent/kernel/loop.js";
import {
  readMarketBars, readMemberFundamentals, readSectorDetail, readSectorMembers, registerSummaryEvidence,
  flushProvidedEvidence, resolveEvidenceRefs, SECTOR_READ_TOOL_SPECS,
} from "./sector-tools.js";
import {
  NEWS_CATEGORIES, NEWS_RELATION_TYPES, NEWS_SCOPES, type NewsEvidenceIndex,
} from "../market-news/repo.js";

export interface RunToolContext {
  /** 板块分支的只读证据账：提交时按短号解析，跨分支/未下发一律拒绝。 */
  sectorScope?: import("./sector-tools.js").SectorToolScope;
  /** 本次调用使用的模型 id：计量表按它归集，未知就不填。 */
  modelId?: unknown;
  run_id: string;
  branch_id: string;
  /**
   * 阶段由任务决定：大盘任务只给大盘提交，板块任务只给板块提交；
   * recap/pool_review/watch 是"先查证再出 JSON"的任务，没有提交工具，计量按各自阶段归集。
   */
  stage: "market" | "sector" | "news" | "recap" | "pool_review" | "watch";
  /** 本分支第几次尝试：计量与时间线按「运行+分支+尝试」唯一，重试不覆盖上一次。 */
  attempt?: number | null;
  /** 冻结的身份版本，只用于审计对账，不能让模型改。 */
  agent_version_id?: string;
  /** 该版本冻结的工具授权：只有列出的工具才会真正给模型。 */
  tools?: readonly string[];
  /** 阶段为 news 时必填：本次运行真实抓取过的来源证据。 */
  evidence?: NewsEvidenceIndex;
  /** 证据协议：指数回执也落到冻结主分支，便于按 (run, branch, version) 统一核对。 */
  frozen_submission_branch?: boolean;
}

// 工具结构由内核定义：工作台只做薄适配，不在这里另立一套 schema。
export type AgentToolSpec = import("../../agent/kernel/types.js").ToolSpec;

export type AgentToolResult = import("../../agent/kernel/types.js").ToolResult;

type ToolHandler = (args: Record<string, unknown>) => Promise<AgentToolResult>;

/**
 * 运行诊断（WORKBENCH_TOOL_DIAG=1）：每次模型请求只记元数据——
 * 发出的工具名、是否带 tool_choice、供应商 stopReason、toolCall 数与处理结果码。
 * 不记提示词正文、不记密钥，也不写业务库。
 */
/** 配额持有者标识：进程 + 阶段 + 运行 + 分支 + 本次步数，便于排查谁占着槽（不含任何密钥）。 */
function modelQuotaHolder(run: RunToolContext, step: number): string {
  return `${process.pid}:${run.stage}:${run.run_id}:${run.branch_id}:${step}`;
}

function diag(entry: Record<string, unknown>): void {
  if (process.env.WORKBENCH_TOOL_DIAG !== "1") return;
  try {
    fs.appendFileSync("/tmp/tool-diag.jsonl", JSON.stringify({ at: new Date().toISOString(), ...entry }) + "\n");
  } catch {
    // 诊断失败不能影响任务
  }
}

/**
 * 适配器边界元数据：请求体里真正发出的工具名与 tool_choice（onPayload），
 * 以及供应商原始响应里的工具调用项数（自定义 fetch 读响应副本）。
 * 只在诊断开关打开时装配；只数条目，不保存响应正文与请求正文。
 */
function createDiagCapture(): {
  options: { onPayload: (payload: unknown) => undefined; fetch: typeof fetch };
  finish: (timeoutMs: number) => Promise<Record<string, unknown>>;
} {
  let requestTools: string[] | null = null;
  let requestToolChoice: string | null = null;
  let requestMaxTokens: number | null = null;
  let rawToolItems = 0;
  let transport = "unknown";
  let parseError: string | null = null;
  let pending: Promise<void> | null = null;

  const countRaw = (body: string, contentType: string): void => {
    try {
      if (contentType.includes("event-stream")) {
        for (const line of body.split("\n")) {
          if (!line.startsWith("data:")) continue;
          const payload = line.slice(5).trim();
          if (!payload || payload === "[DONE]") continue;
          const parsed = JSON.parse(payload) as Record<string, unknown>;
          const choices = (parsed.choices ?? []) as Array<Record<string, unknown>>;
          for (const choice of choices) {
            const delta = (choice.delta ?? choice.message ?? {}) as { tool_calls?: unknown[] };
            if (Array.isArray(delta.tool_calls)) rawToolItems += delta.tool_calls.length;
          }
          if (Array.isArray(parsed.output)) {
            rawToolItems += (parsed.output as Array<{ type?: string }>).filter((item) => item.type === "function_call").length;
          }
        }
      } else if (contentType.includes("json")) {
        const parsed = JSON.parse(body) as Record<string, unknown>;
        const choices = (parsed.choices ?? []) as Array<Record<string, unknown>>;
        for (const choice of choices) {
          const message = (choice.message ?? {}) as { tool_calls?: unknown[] };
          if (Array.isArray(message.tool_calls)) rawToolItems += message.tool_calls.length;
        }
        if (Array.isArray(parsed.output)) {
          rawToolItems += (parsed.output as Array<{ type?: string }>).filter((item) => item.type === "function_call").length;
        }
      }
    } catch (error) {
      parseError = (error as Error).message.slice(0, 120);
    }
  };

  return {
    options: {
      onPayload: (payload: unknown) => {
        const body = (payload ?? {}) as {
          tools?: Array<{ function?: { name?: string }; name?: string }>;
          tool_choice?: unknown;
          max_output_tokens?: number;
          max_tokens?: number;
        };
        requestTools = (body.tools ?? []).map((tool) => tool.function?.name ?? tool.name ?? "?").filter(Boolean);
        const choice = body.tool_choice;
        requestToolChoice = typeof choice === "string" ? choice : choice ? JSON.stringify(choice).slice(0, 80) : null;
        requestMaxTokens = body.max_output_tokens ?? body.max_tokens ?? null;
        return undefined;
      },
      fetch: (async (input: RequestInfo | URL, init?: RequestInit) => {
        const response = await globalThis.fetch(input as never, init as never);
        const contentType = response.headers.get("content-type") ?? "";
        transport = contentType.includes("event-stream") ? "sse" : contentType.includes("json") ? "json" : "other";
        try {
          const copy = response.clone();
          pending = copy.text().then((body) => countRaw(body, contentType)).catch(() => undefined);
        } catch {
          // 拿不到副本不影响主流程
        }
        return response;
      }) as typeof fetch,
    },
    finish: async (timeoutMs: number) => {
      if (pending) {
        await Promise.race([pending, new Promise((resolve) => setTimeout(resolve, timeoutMs))]);
        pending = null;
      }
      return {
        request_tools: requestTools, request_tool_choice: requestToolChoice, request_max_tokens: requestMaxTokens,
        raw_tool_items: rawToolItems, raw_transport: transport, raw_parse_error: parseError,
      };
    },
  };
}

/** 只回文字不调用工具时最多提醒几次，避免空转把步数吃光。 */
const MAX_NUDGES = 2;

/**
 * 单次模型调用的时限：分析加提交要在一次调用里完成，120s 会把长分析掐断。
 * 循环总时限另算，避免病态重试把任务拖死。
 */
/**
 * 只把请求规模量化出来（字符/字节/估算 token），绝不返回提示词正文：
 * 超时诊断可以回查输入大小，日志里不出现业务材料。
 */
export function requestShapeOf(context: unknown): { chars: number; bytes: number; tokensEst: number } {
  const json = JSON.stringify(context) ?? "";
  const bytes = Buffer.byteLength(json, "utf8");
  return { chars: json.length, bytes, tokensEst: Math.ceil(bytes / 3) };
}

/** 高推理档模型单次调用可能很久：默认不按单次截断，只保留整轮兜底。 */
export const TOOL_LOOP_CALL_TIMEOUT_MS = Number.POSITIVE_INFINITY;
export const TOOL_LOOP_TOTAL_TIMEOUT_MS = 60 * 60_000;

/**
 * 单次与整轮时限口径（纯函数）：
 * - 未配：单次不建定时器（等模型正常返回或进程侧断开），整轮 60 分钟兜底；
 * - disabled：同未配，显式关闭单次截断；
 * - 显式 timeoutMs：按调用方给的有限值截断单次；
 * - 显式 totalTimeoutMs 优先，但仍必须是有限数值，远大于单次上限时以调用方为准。
 */
export function resolveCallTimeouts(input: {
  maxSteps: number;
  singleCallTimeout?: "default" | "disabled";
  timeoutMs?: number;
  totalTimeoutMs?: number;
}): { callTimeoutMs: number | null; totalMs: number } {
  if (input.singleCallTimeout === "disabled" || input.timeoutMs === undefined) {
    return { callTimeoutMs: null, totalMs: input.totalTimeoutMs ?? TOOL_LOOP_TOTAL_TIMEOUT_MS };
  }
  const callTimeoutMs = input.timeoutMs;
  const totalMs = input.totalTimeoutMs
    ?? Math.max(callTimeoutMs, TOOL_LOOP_TOTAL_TIMEOUT_MS);
  return { callTimeoutMs, totalMs };
}

function positiveLimit(value: unknown): number | undefined {
  return typeof value === "number" && Number.isSafeInteger(value) && value > 0 ? value : undefined;
}

function modelLimit(frozen: unknown, current: unknown, fallback: number): number {
  const a = positiveLimit(frozen), b = positiveLimit(current);
  return a && b ? Math.min(a, b) : a ?? b ?? fallback;
}

export function resolveOutputBudget(snapshot: unknown, modelMaxTokens?: number): number {
  return modelLimit((snapshot as { max_tokens?: unknown } | null)?.max_tokens, modelMaxTokens, 8_192);
}

/** 延用工作台的字符估算；整个请求计入本轮工具 schema、工具结果、历史及重试提示。 */
export function requestOutputBudget(snapshot: unknown, model: { contextWindow?: number; maxTokens?: number }, context: object, cap?: number): number {
  const window = modelLimit((snapshot as { context_window?: unknown } | null)?.context_window, model.contextWindow, 8_192);
  const estimate = Math.ceil(JSON.stringify(context).length / 1.5);
  if (estimate >= window) throw new ApiError(400, "CONTEXT_OVERFLOW", `本轮输入约 ${estimate} token，上下文 ${window} 已无输出余量`);
  return Math.min(resolveOutputBudget(snapshot, model.maxTokens), positiveLimit(cap) ?? Infinity, window - estimate);
}

/** 结构化价位：只填数字，相对前收的幅度由服务端算。 */
const PRICE_LEVEL = {
  type: "object",
  properties: {
    label: { type: "string" },
    price: { type: "number" },
    low: { type: "number" },
    high: { type: "number" },
    source: { type: "string", enum: ["prev_close", "bar_open", "bar_low", "bar_high", "bar_close", "custom"] },
    source_date: { type: "string", description: "source=bar_* 时必填：这个历史结构位属于哪一天" },
    note: { type: "string", description: "用途；引用历史结构位时写清是深回撤观察还是其他用途" },
    direction: { type: "string", enum: ["平开", "高开", "低开"], description: "仅 open 用：明确的开盘方向" },
  },
} as const;
const SCENARIO_LEVELS = {
  type: "object",
  properties: { open: PRICE_LEVEL, pullback: PRICE_LEVEL, invalidation: PRICE_LEVEL },
} as const;

const B_POINT = {
  type: "object",
  properties: {
    state: { type: "string", enum: ["有条件", "暂无", "待核"] },
    trigger: { type: ["string", "null"] },
    missing: { type: ["string", "null"] },
  },
  required: ["state"],
} as const;

/**
 * 只读下钻：按代码翻看冻结板块明细里没进首轮代表之外的板块。
 * 只读冻结事实包，不重新查库，也不改任何结论。
 */
export function marketSectorRowsTool(scope?: import("./price-levels.js").MarketLevelScope): {
  spec: AgentToolSpec;
  handler: ToolHandler;
} {
  const spec: AgentToolSpec = {
    name: "read_sector_rows",
    description: "只读：从本次冻结的板块明细里按代码或关键词翻页查看（首轮只给代表，其余在这里查）。不能写入。",
    parameters: {
      type: "object",
      properties: {
        codes: { type: "array", items: { type: "string" }, description: "要查的板块代码，最多 10 个" },
        keyword: { type: "string", description: "板块名称关键字，最多匹配 10 个" },
      },
    },
  };
  return {
    spec,
    handler: async (args) => {
      const rows = scope?.sectors ?? [];
      if (rows.length === 0) {
        return { ok: false, payload: { error: "NO_SECTOR_FACTS", message: "本次冻结事实里没有板块明细" } };
      }
      const input = args as { codes?: unknown; keyword?: unknown };
      const codes = Array.isArray(input.codes) ? input.codes.map(String).slice(0, 10) : [];
      const keyword = typeof input.keyword === "string" ? input.keyword.trim() : "";
      const picked = rows.filter((row: { code: string; name: string }) =>
        (codes.length > 0 && codes.includes(row.code))
        || (keyword.length > 0 && row.name.includes(keyword))).slice(0, 10);
      if (picked.length === 0) {
        return { ok: false, payload: { error: "SECTOR_NOT_FOUND", message: "冻结事实里没有匹配的板块；请用全量代码清单里的代码" } };
      }
      return { ok: true, payload: { count: picked.length, rows: picked } };
    },
  };
}

/**
 * 只读下钻：按需查某个核心指数更长窗口的日线（含 MA），用于确认结构位。
 * 只读、有上界、按本次冻结截止取数；不改任何状态。
 */
export function marketHistoryTool(pool: pg.Pool, scope?: import("./price-levels.js").MarketLevelScope): {
  spec: AgentToolSpec;
  handler: ToolHandler;
} {
  const spec: AgentToolSpec = {
    name: "read_index_history",
    description: "只读：查核心及观察指数最近若干开市日的日线（含开高低收、量额、均线），用于确认结构位。",
    parameters: {
      type: "object",
      properties: {
        code: { type: "string", description: "本次冻结的核心或观察指数代码" },
        days: { type: "integer", minimum: 1, maximum: 120, description: "最近多少个开市日" },
      },
      required: ["code"],
    },
  };
  return {
    spec,
    handler: async (args) => {
      const input = args as { code?: unknown; days?: unknown };
      const code = String(input.code ?? "");
      const { MARKET_FACT_INDICES } = await import("./market-indices.js");
      const index = MARKET_FACT_INDICES.find((item) => item.code === code);
      if (!index || !scope?.bar_date || !scope.cutoff_at) {
        return { ok: false, payload: { error: "INDEX_NOT_FROZEN", message: "指数或本次事实截止不可用" } };
      }
      const days = Number(input.days ?? 20);
      if (!Number.isInteger(days) || days < 1 || days > 120) throw new ApiError(400, "BAD_REQUEST", "days 必须为 1–120 的整数");
      if (scope.index_series) {
        const series = scope.index_series.find((rows) => rows[0]?.code === code)?.slice(-days) ?? [];
        return { ok: series.length > 0, payload: { code, days: series.length, bars: series, gaps: series.length < days ? ["冻结窗口日线覆盖不足"] : [] } };
      }
      const { indexStructureBars } = await import("./market-structure-levels.js");
      const bars = await indexStructureBars(pool, scope.bar_date, days, scope.cutoff_at, [index]);
      const series = bars.find((item) => item[0]?.code === code);
      if (!series) return { ok: false, payload: { error: "NO_BARS", message: `${code} 在本次冻结截止前没有日线` } };
      return { ok: true, payload: { code, days: series.length, bars: series } };
    },
  };
}

/** 盘后盘面解读：同一次运行的第一次提交，先于逐指数预期。 */
export function marketCommentaryTool(): { spec: AgentToolSpec; handler: (pool: pg.Pool, run: RunToolContext) => ToolHandler } {
  const spec: AgentToolSpec = {
    name: "submit_market_commentary",
    description:
      "提交「今日盘面解读」：今天发生了什么、怎么解释、什么证据会改判。"
      + "每次盘后运行只交一份，必须在 submit_market_conclusion 之前提交；"
      + "运行与分支由系统绑定，不要自己填 run_id/branch_id。",
    parameters: {
      type: "object",
      properties: {
        summary: { type: "string", description: "一段总判断：今天盘面的性质，以及最值得解释的那件事" },
        findings: {
          type: "array",
          description: "挑最值得解释的现象，不必逐根复述 K 线；每条都要能落到具体阶段与数据",
          items: {
            type: "object",
            properties: {
              title: { type: "string", description: "一句话结论，如「缩量与尾段放量同时成立」" },
              detail: { type: "string", description: "关键时段、量价或轮动证据，以及由此得出的解释" },
              evidence_refs: {
                type: "array", items: { type: "string" },
                description: "本次输入给出的引用（market_bar:CODE:DATE、sector:…、news:… 等），不得自造",
              },
              counter: { type: ["string", "null"], description: "反证或可替代解释；没有就填 null" },
            },
            required: ["title", "detail", "evidence_refs"],
          },
        },
        invalidation: { type: "string", description: "什么变化会让你改判，要可观察" },
        gaps: { type: "array", items: { type: "string" }, description: "哪些材料缺失限制了判断，没有就不填" },
      },
      required: ["summary", "findings", "invalidation"],
    },
  };
  return {
    spec,
    handler: (pool, run) => async (args) => {
      if (run.stage !== "market") throw new ApiError(403, "TOOL_NOT_ALLOWED_IN_STAGE", "当前阶段不允许提交盘面解读");
      const receipt = await submitMarketCommentary(pool, {
        ...(args as unknown as Omit<Parameters<typeof submitMarketCommentary>[1], "run_id">),
        run_id: run.run_id,
        attempt: run.attempt ?? null,
      });
      return { ok: true, payload: { ...receipt } };
    },
  };
}

/** 提交大盘结论：四个指数各提交一次，三情景概率合计 100。 */
export function marketSubmitTool(
  marketScope?: import("./price-levels.js").MarketLevelScope,
): { spec: AgentToolSpec; handler: (pool: pg.Pool, run: RunToolContext) => ToolHandler } {
  // 把可核的事实日结构位与允许的 source_date 直接写进工具说明：
  // 模型不必猜"哪天算事实日"，也不必自己从长历史里挑更早的一天来当来源。
  const barDate = marketScope?.bar_date ?? null;
  const structure = barDate
    ? (marketScope?.facts ?? [])
      .filter((fact) => fact.open !== null && fact.high !== null && fact.low !== null && fact.close !== null)
      .map((fact) => `${fact.code} 开${fact.open} 高${fact.high} 低${fact.low} 收${fact.close}`)
      .join("；")
    : "";
  const levelRule = barDate
    ? `本次事实日 ${barDate}。levels 里 source=bar_open/bar_low/bar_high/bar_close 只能引用这一天，`
      + `source_date 必须填 ${barDate}（未核可留空，但 bar_* 必须带）。`
      + `更早日期的结构位只能写进 path_hint/note 当观察，不能当价位来源。`
      + (structure ? `事实日结构位：${structure}。` : "")
    : "";
  const spec: AgentToolSpec = {
    name: "submit_market_conclusion",
    description: `提交某个指数当日走势与下一开市日三情景结论。${levelRule}运行与分支由系统绑定，不要自己填写 run_id/branch_id。`,
    parameters: {
      type: "object",
      properties: {
        index_code: { type: "string", enum: ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"] },
        trend_summary: { type: "string" },
        scenarios: {
          type: "array",
          items: {
            type: "object",
            properties: {
              key: { type: "string", enum: ["bull", "base", "bear"] },
              probability: { type: "integer", minimum: 0, maximum: 100 },
              path_hint: { type: "string" },
              invalidation: { type: "string" },
              b_point: B_POINT,
              // 可选：没有可靠价位就不给，页面回落到正文，不拿正文去猜点位
              levels: SCENARIO_LEVELS,
            },
            required: ["key", "probability", "path_hint", "invalidation", "b_point"],
          },
        },
        facts_refs: { type: "array", items: { type: "string" } },
        evidence_refs: { type: "array", items: { type: "string" } },
        // 盘前必须明确维持或调整：由提交服务按任务类型强制校验
        decision: { type: "string", enum: ["maintain", "adjust"] },
        adjust_reason: { type: "string" },
      },
      required: ["index_code", "trend_summary", "scenarios", "facts_refs"],
    },
  };
  return {
    spec,
    handler: (pool, run) => async (args) => {
      if (run.stage !== "market") throw new ApiError(403, "TOOL_NOT_ALLOWED_IN_STAGE", "当前阶段不允许提交大盘结论");
      const receipt = await submitMarketConclusion(pool, {
        ...(args as unknown as Parameters<typeof submitMarketConclusion>[1]),
        run_id: run.run_id, branch_id: run.branch_id, attempt: run.attempt ?? null,
      }, {
        storageBranchId: run.frozen_submission_branch ? run.branch_id : null,
        agentBranchId: run.frozen_submission_branch ? run.branch_id : null,
      });
      // 把本次提交的指数带回归执，循环据此判断"还缺哪几个指数"
      const contributed = args as { index_code?: unknown; decision?: unknown; adjust_reason?: unknown };
      return {
        ok: true,
        payload: {
          ...receipt,
          index_code: String(contributed.index_code ?? ""),
          decision: typeof contributed.decision === "string" ? contributed.decision : null,
          adjust_reason: typeof contributed.adjust_reason === "string" ? contributed.adjust_reason : null,
        },
      };
    },
  };
}

/** 提交板块选择：候选必须带下一开市日、触发与失效条件。 */
export function sectorSubmitTool(): { spec: AgentToolSpec; handler: (pool: pg.Pool, run: RunToolContext) => ToolHandler } {
  const spec: AgentToolSpec = {
    name: "submit_sector_selection",
    description:
      "分批提交本次筛选结论：先 stage=boards 交入选板块，再分小批 stage=candidates 交候选与介入依据，"
      + "最后 stage=complete 显式完成（合法空名单也要先交空 boards 再 complete）。"
      + "仅无新版协议的旧运行不传 stage，一次性交齐。运行与分支由系统绑定，不要自己填写。",
    parameters: {
      type: "object",
      properties: {
        stage: {
          type: "string", enum: ["boards", "candidates", "complete"],
          description: "新版必填；旧运行不传，按原协议一次提交",
        },
        empty_reason: { type: "string", description: "无合格候选时在 complete 说明原因" },
        boards: {
          type: "array",
          items: {
            type: "object",
            properties: {
              board_code: { type: "string" },
              reason: { type: "string" },
              evidence_refs: { type: "array", items: { type: "string" } },
            },
            required: ["board_code", "reason", "evidence_refs"],
          },
        },
        candidates: {
          type: "array",
          items: {
            type: "object",
            properties: {
              code: { type: "string" },
              // 提交服务强校验候选所属板块：schema 里必须有，否则模型不会填
              board_code: { type: "string" },
              reason: { type: "string" },
              evidence_refs: { type: "array", items: { type: "string" } },
              indicators: {
                type: "array",
                items: {
                  type: "object",
                  properties: {
                    name: { type: "string" }, value: { type: "string" },
                    unit: { type: ["string", "null"] }, observed_at: { type: "string" },
                    evidence_ref: { type: "string" },
                  },
                  required: ["name", "value", "observed_at", "evidence_ref"],
                },
              },
              entry: {
                type: "object",
                properties: {
                  target_date: { type: "string" },
                  status: { type: "string", enum: ["到位", "待触发"] },
                  price_zone: { type: ["string", "null"] },
                  condition: { type: "string" },
                  invalidation: { type: "string" },
                },
                required: ["target_date", "status", "condition", "invalidation"],
              },
            },
            required: ["code", "board_code", "reason", "evidence_refs", "indicators", "entry"],
          },
        },
      },
      required: [],
    },
  };
  return {
    spec,
    handler: (pool, run) => async (args) => {
      if (run.stage !== "sector") throw new ApiError(403, "TOOL_NOT_ALLOWED_IN_STAGE", "当前阶段不允许提交板块结论");
      const raw = args as unknown as Parameters<typeof submitSectorSelection>[1];
      // 短号只在服务端解析：模型只写 S*/M*/B*，由本次运行的证据账换成 canonical 引用。
      // 旧执行（没有冻结摘要作用域）保持原样透传，不能因为缺少作用域就崩
      const resolve = (refs: string[] | undefined): string[] | undefined =>
        refs === undefined ? undefined
          : run.sectorScope ? resolveEvidenceRefs(run.sectorScope, refs) : refs;
      const receipt = await submitSectorSelection(pool, {
        ...raw,
        attempt: run.attempt ?? null,
        boards: (raw.boards ?? []).map((board) => ({ ...board, evidence_refs: resolve(board.evidence_refs as string[]) ?? [] })),
        candidates: (raw.candidates ?? []).map((candidate) => {
          type Indicator = Parameters<typeof submitSectorSelection>[1]["candidates"][number]["indicators"][number];
          const indicators = (candidate.indicators ?? []) as Indicator[];
          return {
            ...candidate,
            evidence_refs: resolve(candidate.evidence_refs as string[]) ?? [],
            // 关键指标的单个证据引用同样是短号，必须一起换算
            indicators: indicators.map((indicator) => ({
              ...indicator,
              evidence_ref: indicator.evidence_ref
                ? resolve([indicator.evidence_ref])![0]!
                : indicator.evidence_ref,
            })),
          };
        }),
        run_id: run.run_id, branch_id: run.branch_id,
      });
      return { ok: true, payload: receipt };
    },
  };
}

/** 提交盘前消息快照：来源必须是本次运行抓过的 URL，落库校验在领域服务里。 */
export function newsSubmitTool(pool: pg.Pool, run: RunToolContext): { spec: AgentToolSpec; handler: ToolHandler } {
  const spec: AgentToolSpec = {
    name: "submit_market_news",
    description:
      "提交本次盘前消息快照：整体偏向、摘要、已检索标的、缺口与逐条消息。"
      + "来源必须使用本次运行 web_search 或 web_fetch 真实取到的 URL；运行由系统绑定，不要自己填写 run_id。",
    parameters: {
      type: "object",
      properties: {
        market_bias: { type: "string", enum: ["positive", "negative", "neutral", "mixed", "mixed_positive", "mixed_negative", "unknown"] },
        summary: { type: "string" },
        checked_codes: { type: "array", items: { type: "string" } },
        gaps: { type: "array", items: { type: "string" } },
        items: {
          type: "array",
          items: {
            type: "object",
            properties: {
              title: { type: "string" },
              summary: { type: "string" },
              // 枚举与长度上限同 market_news_item 的库约束：长度写进说明而不是 maxLength（严格 Schema 不支持）
              category: { type: "string", enum: [...NEWS_CATEGORIES] },
              scope: { type: "string", enum: [...NEWS_SCOPES] },
              direction: { type: "string", enum: ["positive", "negative", "neutral", "mixed", "unknown"] },
              impact_level: { type: "string", enum: ["high", "medium", "low"] },
              relation_type: { type: "string", enum: [...NEWS_RELATION_TYPES] },
              source_level: { type: "string", enum: ["primary", "professional"] },
              source_name: { type: "string", description: "来源名称，不超过 120 字" },
              source_url: { type: "string" },
              published_at: { type: ["string", "null"] },
              facts: { type: "string", description: "主要事实，不超过 3000 字" },
              impact_note: { type: "string", description: "可能影响，不超过 1200 字" },
              expires_at: { type: ["string", "null"] },
              codes: { type: "array", items: { type: "string" } },
            },
            required: ["title", "summary", "category", "scope", "direction", "impact_level",
              "source_level", "source_name", "source_url", "facts", "impact_note"],
          },
        },
      },
      required: ["market_bias", "summary", "checked_codes", "items"],
    },
  };
  return {
    spec,
    handler: async (args) => {
      if (run.stage !== "news") throw new ApiError(403, "TOOL_NOT_ALLOWED_IN_STAGE", "当前阶段不允许提交盘前消息");
      if (!run.evidence) throw new ApiError(409, "EVIDENCE_MISSING", "本次运行没有来源证据，拒绝写入消息快照");
      const { writeMarketNews, shanghaiDate } = await import("../market-news/repo.js");
      const payload = { ...(args as Record<string, unknown>), target_date: shanghaiDate() };
      // 不在这里整份预校验：落库逐条准入，单条不合格只剔除那一条（回执里带 dropped 与原因）
      const receipt = await writeMarketNews(pool, payload, { run_id: run.run_id, evidence: run.evidence });
      // submission_id 用快照 id：工具循环据此判定"已有可接受结论"，不以结束语为准
      return { ok: true, payload: { submission_id: receipt.snapshot_id, ...receipt } };
    },
  };
}

/**
 * 按阶段给工具：大盘任务只有大盘提交，板块任务只有板块提交，互不借用。
 * 只读网页工具按该版本冻结的工具授权额外挂上：授权了什么才给什么。
 */
export function submitToolsFor(
  pool: pg.Pool,
  run: RunToolContext,
  webDeps: WebToolDeps = {},
  sectorScope?: import("./sector-tools.js").SectorToolScope,
  marketScope?: import("./price-levels.js").MarketLevelScope,
): {
  specs: AgentToolSpec[]; handlers: Record<string, ToolHandler>;
} {
  let specs: AgentToolSpec[];
  let handlers: Record<string, ToolHandler>;
  if (run.stage === "news") {
    const news = newsSubmitTool(pool, run);
    specs = [news.spec];
    handlers = { [news.spec.name]: news.handler };
  } else {
    // 大盘与板块的提交工具需要绑定本次运行，返回的 handler 是工厂
    if (run.stage === "market") {
      // 盘后双段：同一上下文里先交盘面解读，再交逐指数预期（顺序由提交服务强校验）
      // 另挂一个只读下钻工具：模型发现异常分化时按需补查更长历史，不把上百行塞进首轮
      const commentary = marketCommentaryTool();
      const conclusion = marketSubmitTool(marketScope);
      const commentaryHandler = commentary.handler(pool, run);
      const conclusionHandler = conclusion.handler(pool, run);
      const guardCommentary = marketScope
        ? async (args: Record<string, unknown>) => { assertMarketLevels(marketScope, args); return conclusionHandler(args); }
        : conclusionHandler;
      const historyTool = marketHistoryTool(pool, marketScope);
      const sectorRowsTool = marketSectorRowsTool(marketScope);
      // 按原版本授权装配 web_search/web_fetch：盘后允许按需查证，但历史回放不得取后到网页
      const granted = new Set(run.tools ?? []);
      const web = webToolsFor(pool, marketScope?.allowWeb === false ? [] : ["web_search", "web_fetch"].filter((tool) => granted.has(tool)), webDeps);
      const readTools = run.tools === undefined || granted.has("market") ? [historyTool, sectorRowsTool] : [];
      return {
        specs: [commentary.spec, conclusion.spec, ...readTools.map((tool) => tool.spec), ...web.specs],
        handlers: {
          [commentary.spec.name]: commentaryHandler,
          [conclusion.spec.name]: guardCommentary,
          ...Object.fromEntries(readTools.map((tool) => [tool.spec.name, tool.handler])),
          ...web.handlers,
        },
      };
    }
    const submit = sectorSubmitTool();
    specs = [submit.spec];
    handlers = { [submit.spec.name]: submit.handler(pool, run) };
  }
  // 板块只读展开工具：只在板块阶段、且本次运行带了冻结作用域时提供
  if (run.stage === "sector" && sectorScope) {
    const scope = sectorScope;
    // 摘要里已下发的 S* 号登记进本分支证据账，模型才能按短号提交
    registerSummaryEvidence(scope, scope.summaryRows ?? []);
    // 只挂出本次分支被授权的工具：板块读取要 board 授权，行情要 market 授权
    const granted = new Set(run.tools ?? []);
    const allowed = SECTOR_READ_TOOL_SPECS.filter((spec) => {
      // 行情要 market 授权；估值/财报/分红要 financial 或 valuation 授权；其余读板块
      if (spec.name === "read_market_bars") return granted.has("market");
      if (spec.name === "ensure_member_fundamentals") {
        return granted.has("financial") || granted.has("valuation");
      }
      return granted.has("board");
    });
    specs.push(...allowed.map((spec) => ({
      name: spec.name, description: spec.name, parameters: spec.parameters,
    })) as AgentToolSpec[]);
    handlers.read_sector_detail = async (args) => {
      const input = args as { board_codes?: unknown };
      const codes = Array.isArray(input.board_codes) ? input.board_codes.map(String) : [];
      const result = await readSectorDetail(pool, scope, { board_codes: codes });
      for (const [no, ref] of Object.entries(result.evidence as Record<string, string>)) scope.evidence.set(no, ref);
      return { ok: true, payload: result };
    };
    handlers.read_sector_members = async (args) => {
      const input = args as { board_code?: unknown; sort?: unknown; cursor?: unknown; limit?: unknown };
      const result = await readSectorMembers(pool, scope, {
        board_code: String(input.board_code ?? ""),
        ...(input.sort === "change" || input.sort === "turnover" || input.sort === "code" ? { sort: input.sort } : {}),
        ...(Number.isFinite(Number(input.cursor)) ? { cursor: Number(input.cursor) } : {}),
        ...(Number.isFinite(Number(input.limit)) ? { limit: Number(input.limit) } : {}),
      });
      for (const [no, ref] of Object.entries(result.evidence as Record<string, string>)) scope.evidence.set(no, ref);
      return { ok: true, payload: result };
    };
    handlers.ensure_member_fundamentals = async (args) => {
      const input = args as { codes?: unknown; board_code?: unknown };
      const codes = Array.isArray(input.codes) ? input.codes.map(String) : [];
      // 新协议只读本次冻结的基本面分段；没有就明示未记录，不回查也不补采
      if (scope.snapshot) {
        // 新旧路径共用同一套边界：只认本次冻结板块的成员，空 codes 不返回整段，越界直接拒
        const boardCode = String(input.board_code ?? "");
        const memberCodes = scope.boardMembers[boardCode];
        if (!memberCodes) {
          throw new ApiError(409, "NO_FROZEN_MEMBERS", `板块 ${boardCode} 在本次运行里没有冻结成分，按缺项处理`);
        }
        if (codes.length === 0) {
          return { ok: true, payload: { fundamentals: [], gaps: ["codes 不能为空：需要指定本次冻结成分里的标的"] } };
        }
        const outside = codes.filter((code) => !memberCodes.includes(code));
        if (outside.length > 0) {
          throw new ApiError(400, "TOOL_SCOPE_VIOLATION", `只能查本次冻结的板块成分：${outside.join("、")}`);
        }
        if (codes.length > 50) {
          throw new ApiError(400, "TOOL_LIMIT_EXCEEDED", "每次最多查 50 个标的，请分批");
        }
        const frozen = await scope.snapshot.readPart("tool_fundamentals");
        const rows = Array.isArray(frozen) ? frozen as Array<Record<string, unknown>> : [];
        const picked = rows.filter((row) => codes.includes(String(row.code)));
        return {
          ok: true,
          payload: {
            fundamentals: picked,
            gaps: picked.length === 0 ? ["本次运行没有冻结基本面分段：按本次未记录处理，不补查"] : [],
          },
        };
      }
      const result = await readMemberFundamentals(pool, scope, {
        codes, board_code: String(input.board_code ?? ""),
      });
      return { ok: true, payload: result as unknown as Record<string, unknown> };
    };
    handlers.read_market_bars = async (args) => {
      const input = args as { codes?: unknown; board_code?: unknown; days?: unknown; freq?: unknown };
      const codes = Array.isArray(input.codes) ? input.codes.map(String) : [];
      if (input.freq !== undefined && input.freq !== "day" && input.freq !== "30m" && input.freq !== "60m") {
        throw new ApiError(400, "BAD_REQUEST", "freq 必须为 day、30m 或 60m");
      }
      const result = await readMarketBars(pool, scope, {
        codes, board_code: String(input.board_code ?? ""),
        ...(Number.isFinite(Number(input.days)) ? { days: Number(input.days) } : {}),
        ...(input.freq ? { freq: input.freq } : {}),
      });
      for (const [no, ref] of Object.entries(result.evidence as Record<string, string>)) scope.evidence.set(no, ref);
      return { ok: true, payload: result };
    };
  }
  const web = webToolsFor(pool, sectorScope?.live === false ? [] : run.tools ?? [], webDeps);
  specs.push(...web.specs);
  Object.assign(handlers, web.handlers);
  return { specs, handlers };
}

/** 任务阶段名：调用方按它声明计量与时间线的归集口径。 */
export type ToolStage = RunToolContext["stage"];

export interface ToolLoopMessage {
  role: "user" | "assistant" | "toolResult";
  [key: string]: unknown;
}

export interface ToolLoopOptions {
  pool: pg.Pool;
  run: RunToolContext;
  /** 已按冻结版本解析好的模型入口。 */
  runtime: Awaited<ReturnType<typeof resolveActiveChatModel>>;
  systemPrompt: string;
  userPrompt: string;
  maxTokens?: number;
  modelSnapshot?: unknown;
  timeoutMs?: number;
  maxSteps?: number;
  handlers?: Record<string, ToolHandler>;
  specs?: AgentToolSpec[];
  /** 只回文字时是否允许用 toolChoice=required 强制下一次提交（默认允许）。 */
  requireToolCall?: boolean;
  /**
   * 完成判定：按任务实际需要的回执数判断，不用"模型不再调用"当完成。
   * market_indices：四个指数各一份；single：本分支一份（空名单也算）；
   * text：本次没有提交工具（复盘/关注池/自选这类先查证再出 JSON 的任务），
   *       正文非空即完成，由调用方按各自契约解析后再校验保存。
   */
  expect?:
    | { kind: "market_indices" }
    /** 盘后双段：先交盘面解读，再交四个指数；两段齐了才算完成。 */
    | { kind: "market_postclose" }
    | { kind: "single" }
    | { kind: "text" }
    /** 板块分批：分批回执算进度，只有显式 stage=complete（或旧的一次性提交）才算完成。 */
    | { kind: "sector" };
  /** 网页工具依赖（含来源证据记录）：不传就按默认装配。 */
  webDeps?: WebToolDeps;
  /** 板块只读工具作用域：板块阶段且已冻结摘要时提供。 */
  sectorScope?: import("./sector-tools.js").SectorToolScope;
  /**
   * 大盘价位校验作用域：提交时按冻结事实核对点位口径。
   * 不传就只做原来的结构校验（旧调用点不受影响）。
   */
  marketScope?: import("./price-levels.js").MarketLevelScope;
  /**
   * 只进入诊断事件的脱敏标签（例如缺哪一段回执）：不写提示词正文，
   * 供首请求规模/阶段回查，缺证据时不靠猜。
   */
  diagnostics?: Record<string, unknown>;
  /**
   * 本次运行已经接受的回执（续跑/重启用）：先种进来，
   * 循环才知道盘面或某几个指数已经交过，不会让模型重做，也不会锁死下一步该用的工具。
   */
  initialReceipts?: SubmissionReceipt[];
  /**
   * 每轮组装模型请求前的业务回调（与行业无关）：业务可据此收窄本轮工具，
   * 并按“已进入本轮上下文的消息”记录本轮可见范围；内核不认识业务语义。
   * 返回 tools 时本轮只暴露这些工具，其余按需提交的强制选择沿用原逻辑。
   */
  onRound?: (input: {
    step: number;
    messages: KernelLoopState["messages"];
    tools: AgentToolSpec[];
  }) => { tools?: AgentToolSpec[] } | void;
  /** 本次调用使用的模型 id：计量按它归集，未知就不填。 */
  modelId?: unknown;
  /**
   * 给提交阶段预留的调用次数（默认 1）：检索类任务不能把步数全花在搜索上，
   * 临近上限时强制切到提交工具，有据就交、空结果也交、源故障写缺口。
   */
  reserveSubmitSteps?: number;
  /**
   * 检索任务的收束策略：连续没有新增来源时提前结束检索，把时间留给提交与失败纠正。
   */
  searchPolicy?: {
    /** 最多检索几轮（按发生过 web_search 的轮计数）；不设就不按轮数收束。 */
    maxSearches?: number;
    /** 连续几轮没有新增来源就收束（默认 2）。 */
    staleRoundsToStop?: number;
  };
  /**
   * 单次模型调用计时：默认沿公共上限（600 秒）；
   * "disabled" 表示本次任务不建单次定时器，只受整轮截止、人工取消与出站次数约束。
   * 用于长推理的大盘按需证据路径；旧协议不传，保持原计时。
   */
  singleCallTimeout?: "default" | "disabled";
  /** 整轮时限：不传按「单次时限 × 步数」估算（封顶 30 分钟）；不靠步数收尾的任务用它声明真实的时间窗口。 */
  totalTimeoutMs?: number;
  /** 距整轮时限不足这么多时切到只提交，给提交与被拒纠正留时间；不传就只按步数预留。 */
  closeReserveMs?: number;
}

export interface ToolLoopOutcome {
  text: string;
  /** 检索是否已按策略收束（收束后只开放提交工具）。 */
  search_closed: boolean;
  /** 提交被拒的记录：按具体码有限纠正，不从头重搜。 */
  rejections: Array<{ tool: string; code: string }>;
  /** 最后一次模型返回的停止原因与工具调用数：用于区分适配问题与提示词问题，不含正文。 */
  last_stop_reason: string | null;
  last_tool_calls: number;
  submissions: SubmissionReceipt[];
  steps: number;
  toolCalls: string[];
  stopReason: "done" | "max_steps" | "timeout" | "max_tokens";
}

/**
 * 最小工具循环：调用模型 → 执行它请求的提交工具 → 把回执回喂 → 直到它不再调用工具。
 * 超过步数直接停，不无限循环；超时抛 AGENT_TIMEOUT，不静默返回半成品。
 */
export async function runToolLoop(options: ToolLoopOptions): Promise<ToolLoopOutcome> {
  // ---------------------------------------------------------------- 业务准备
  // 尝试号必须是真的第几次：缺省时从 job_run 读，不能让盘前消息/大盘重试都落在 attempt 0。
  const attemptFromDb = async (): Promise<number> => {
    const query = (options.pool as {
      query?: (sql: string, params: unknown[]) => Promise<{ rows: Array<{ n: number }> }>;
    }).query;
    if (typeof query !== "function") return 0;
    try {
      const result = await query.call(
        options.pool, "SELECT attempt_count AS n FROM job_run WHERE id = $1::bigint", [options.run.run_id]);
      return Number(result.rows[0]?.n ?? 0);
    } catch {
      return 0;
    }
  };
  const attempt = Number.isFinite(options.run.attempt as number)
    ? Number(options.run.attempt)
    : await attemptFromDb();
  const runContext = options.sectorScope
    ? { ...options.run, sectorScope: options.sectorScope }
    : { ...options.run };
  runContext.attempt = attempt;
  const defaulted = submitToolsFor(options.pool, runContext, options.webDeps, options.sectorScope, options.marketScope);
  if (options.sectorScope) {
    try {
      await flushProvidedEvidence(options.sectorScope);
    } catch (error) {
      throw new ApiError(502, "EVIDENCE_PERSIST_FAILED",
        `板块证据短号落账失败，未调用模型：${(error as Error).message}`);
    }
  }
  const tools = options.specs ?? defaulted.specs;
  const handlers = options.handlers ?? defaulted.handlers;
  const maxSteps = options.maxSteps ?? 4;
  // 单次上限与整轮时限：disabled 时单次无定时器，整轮仍用同一有限上限；
  // 两者都是有限数值（或 null），绝不把 Infinity 传给计时器。
  const { callTimeoutMs, totalMs } = resolveCallTimeouts({
    maxSteps,
    singleCallTimeout: options.singleCallTimeout,
    timeoutMs: options.timeoutMs,
    totalTimeoutMs: options.totalTimeoutMs,
  });
  const reserveSubmitSteps = Math.max(1, options.reserveSubmitSteps ?? 1);
  const closeReserveMs = options.closeReserveMs ?? 0;
  const expect = options.expect;
  const requiredIndexes = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];

  // ---------------------------------------------------------------- 业务状态（钩子之间共享）
  const submissions: SubmissionReceipt[] = [...(options.initialReceipts ?? [])];
  const accepted: Array<Record<string, unknown>> = (options.initialReceipts ?? []).map((receipt) => ({ ...receipt }));
  const rejections: Array<{ tool: string; code: string }> = [];
  const toolCalls: string[] = [];
  const seenSources = new Set<string>();
  let searchCalls = 0;
  let staleRounds = 0;
  let newSourcesThisRound = 0;
  let searchClosed = false;
  let nudges = 0;
  let textPhaseForced = false;
  let submitPhaseForced = false;
  let submitOnly = false;
  let forceToolChoice = false;
  /** 内核 step 状态里没有的"已完成口径原因"，由钩子写下、finalize 使用。 */
  let finishReason = "max_steps";

  const allSubmitTools = tools.filter((tool) => tool.name.startsWith("submit_")).map((tool) => tool.name);
  const submitToolFor = (name?: string): string | undefined =>
    (name && allSubmitTools.includes(name) ? name : undefined) ?? allSubmitTools[0];

  interface MissingItem { label: string; tool?: string }
  /** 还缺哪些回执，以及每一项该用哪个提交工具补（业务完成口径）。 */
  const missingOf = (text: string): MissingItem[] => {
    if (!expect) return [];
    if (expect.kind === "text") return text.trim().length > 0 ? [] : [{ label: "本次回答正文" }];
    if (expect.kind === "sector") {
      const done = accepted.some((payload) =>
        payload.completed === true || payload.stage === "sector_selection");
      return done ? [] : [{ label: "显式完成（stage=complete）或一次性提交整份结论" }];
    }
    if (expect.kind === "single") return accepted.length > 0 ? [] : [{ label: "本分支结论" }];
    const got = new Set(accepted.map((payload) => String(payload.index_code ?? "")).filter(Boolean));
    const missingIndexes: MissingItem[] = requiredIndexes
      .filter((code) => !got.has(code))
      .map((code) => ({ label: code, tool: "submit_market_conclusion" }));
    if (expect.kind === "market_postclose") {
      const hasCommentary = accepted.some((payload) => payload.stage === "market_commentary");
      return hasCommentary
        ? missingIndexes
        : [{ label: "今日盘面解读（submit_market_commentary）", tool: "submit_market_commentary" }, ...missingIndexes];
    }
    return missingIndexes;
  };
  const missingLabels = (items: MissingItem[]): string[] => items.map((item) => item.label);
  const nextSubmitTool = (text: string): string | undefined => submitToolFor(missingOf(text)[0]?.tool);
  const satisfied = (text: string): boolean => !!expect && missingOf(text).length === 0;
  const outcomeOf = (state: Pick<KernelLoopState, "text" | "steps" | "lastStopReason" | "lastToolCalls">, reason: string): ToolLoopOutcome => ({
    text: state.text, submissions, steps: state.steps, toolCalls, search_closed: searchClosed, rejections,
    stopReason: reason as ToolLoopOutcome["stopReason"],
    last_stop_reason: state.lastStopReason, last_tool_calls: state.lastToolCalls,
  });

  // ---------------------------------------------------------------- 唯一内核循环的装配
  let eventSeq = 0;
  let metricId: string | null = null;
  const emit = async (event: {
    kind: "model" | "tool" | "failure" | "ready"; name?: string | null; status?: string | null;
    durationMs?: number | null; payload?: Record<string, unknown>;
  }): Promise<void> => {
    eventSeq += 1;
    try {
      await appendRunEvent(options.pool, {
        runId: options.run.run_id, branchId: options.run.branch_id, stage: options.run.stage,
        attempt, seq: eventSeq, ...event,
      });
    } catch {
      // 时间线写失败只丢过程记录，不改变任务结果
    }
  };

  const settings = {
    runtime: options.runtime as never,
    systemPrompt: options.systemPrompt,
    messages: [{ role: "user", content: [{ type: "text", text: options.userPrompt }], timestamp: Date.now() }] as never,
    maxSteps, callTimeoutMs, totalTimeoutMs: totalMs, closeReserveMs,
    outputBudget: (context: { systemPrompt: string; messages: unknown; tools: unknown }) =>
      requestOutputBudget(options.modelSnapshot, options.runtime.model, context, options.maxTokens),
    quota: {
      acquire: (input: { holder: string; waitMs: number; leaseMs: number }) =>
        acquireModelSlot(options.pool, input),
      waitMs: (deadline: number) => Math.max(0, Math.min(
        Number(process.env.WORKBENCH_MODEL_QUOTA_WAIT_MS ?? "") || MODEL_QUOTA_WAIT_MS,
        deadline - Date.now(),
      )),
      holder: (steps: number) => modelQuotaHolder(options.run, steps),
      leaseMs: callTimeoutMs === null
        ? ((remainingMs: number) => Math.max(MODEL_SLOT_LEASE_MS, remainingMs + 60_000))
        : Math.max(MODEL_SLOT_LEASE_MS, callTimeoutMs + 60_000),
    },
    events: { emit },
    metrics: {
      open: async () => {
        metricId = await openRunMetric(options.pool, {
          runKey: runMetricKey({
            runId: options.run.run_id, branchId: options.run.branch_id,
            stage: options.run.stage, attempt,
          }),
          modelId: options.modelId,
        }).catch(() => null);
        return metricId;
      },
      close: async (input: { usage: Record<string, unknown>; totalMs: number; firstTextMs: number | null; status: "complete" | "failed" }) => {
        if (!metricId) return;
        // 内核用量口径：只有每轮都拿到 usage（measured）才写 token 小计；
        // partial/unknown/not_dispatched 写空值，避免把已知小计显示成整次总量。
        const measured = input.usage.status === undefined || input.usage.status === "measured";
        await closeRunMetric(options.pool, {
          id: metricId, usage: (measured ? input.usage : {}) as never, totalMs: input.totalMs,
          firstTextMs: input.firstTextMs, status: input.status,
        }).catch(() => {});
        if (!measured) {
          diag({ stage: options.run.stage, run_id: options.run.run_id, usage_status: input.usage.status, usage_partial: input.usage });
        }
      },
      recordTool: async (input: { toolCallId: string | null; toolName: string; sequenceNo: number; durationMs: number; status: string; argsBytes: number; resultBytes: number }) => {
        if (!metricId) return;
        await recordToolCall(options.pool, {
          runMetricId: metricId, toolCallId: input.toolCallId ?? "", toolName: input.toolName,
          sequenceNo: input.sequenceNo, durationMs: input.durationMs, status: input.status as "ok" | "error",
          argsBytes: input.argsBytes, resultBytes: input.resultBytes,
        }).catch(() => {});
      },
    },
    diag: (entry: Record<string, unknown>) => diag({ stage: options.run.stage, run_id: options.run.run_id, ...entry }),
    toolEventPayload: (_state: unknown, call: { name: string }, outcome: { payload: unknown }) => ({
      args_bytes: JSON.stringify((call as { arguments?: unknown }).arguments ?? {}).length,
      phase: allSubmitTools.includes(call.name) ? "submit" : "search",
      submission_id: (outcome.payload as { submission_id?: unknown } | null)?.submission_id ?? null,
      search_closed: searchClosed,
    }),
    timeoutError: (kind: "call" | "total", detail: string) => new ApiError(
      kind === "call" ? 504 : 504, "AGENT_TIMEOUT",
      kind === "call" ? `${detail}，未收到提交回执` : detail,
    ),
    providerError: (input: { message: { errorMessage?: string }; stopReason: string | null }) => new ApiError(
      502, "AGENT_EXECUTION_FAILED",
      `模型调用失败：${String(input.message.errorMessage ?? "").replace(/sk-[A-Za-z0-9_-]{8,}/gu, "sk-***").slice(0, 200) || "供应商返回错误，无详情"}`,
    ),
  };

  const hooks = {
    beforeRequest: () => {
      if (process.env.WORKBENCH_TOOL_DIAG !== "1") return null;
      const capture = createDiagCapture();
      return { options: capture.options as Record<string, unknown>, finish: () => capture.finish(2_000) };
    },
    prepare: async () => ({
      tools, handlers: handlers as never, ctx: {} as Record<string, never>,
      diagnostics: options.diagnostics,
    }),
    planStep: async (state: KernelLoopState, _ctx: unknown, info: { remainingMs: number; remainingSteps: number }) => {
      const missingNow = missingOf(state.text);
      let nudge: string | undefined;
      if (expect?.kind === "text" && missingNow.length > 0 && info.remainingSteps < 1 && !textPhaseForced) {
        textPhaseForced = true;
        nudge = "检索阶段到此结束，本轮不再提供工具。现在直接输出最终结论："
          + "按任务约定的 JSON 字段作答，不要再调用工具、不要再写检索计划。";
      }
      const bySteps = info.remainingSteps < reserveSubmitSteps;
      const byTime = closeReserveMs > 0 && info.remainingMs < closeReserveMs;
      const wantedTool = nextSubmitTool(state.text);
      if (wantedTool && missingNow.length > 0 && (bySteps || byTime) && !submitPhaseForced) {
        submitPhaseForced = true;
        submitOnly = true;
        forceToolChoice = options.requireToolCall !== false;
        nudge = (byTime && !bySteps
          ? `本次运行只剩不到 ${Math.max(1, Math.ceil(info.remainingMs / 60_000))} 分钟。`
          : `检索阶段到此结束，还剩 ${info.remainingSteps + 1} 次调用。`)
          + `现在直接调用 ${wantedTool} 提交：`
          + "已核到证据就按证据提交；确实没有可用结果就提交空名单并写明 gaps；"
          + "来源不可用也提交并在 gaps 里说明缺什么，不要继续搜索。";
      }
      const forcedTool = nextSubmitTool(state.text);
      const callTools = (submitOnly || forceToolChoice) && forcedTool
        ? tools.filter((tool) => tool.name === forcedTool)
        : textPhaseForced ? [] : tools;
      // 业务按本轮已进入上下文的结果收窄工具（例如首轮只允许读取）；不传则完全保持原行为。
      if (options.onRound) {
        const round = await options.onRound({ step: state.steps, messages: state.messages, tools });
        if (round && Array.isArray(round.tools)) {
          return {
            tools: round.tools, forceToolChoice: false, forcedTool: undefined, nudge,
          };
        }
      }
      return {
        tools: callTools, forceToolChoice: forceToolChoice && !!forcedTool,
        forcedTool, nudge,
      };
    },
    onModel: async (state: KernelLoopState, _ctx: unknown, info: { toolCallCount: number }) => {
      if (info.toolCallCount > 0) return {};
      const truncated = state.lastStopReason === "length";
      const missing = missingOf(state.text);
      const stillNeeded = expect ? missing.length > 0 : submissions.length === 0;
      if (stillNeeded && state.steps < maxSteps && nudges < MAX_NUDGES) {
        nudges += 1;
        if (options.requireToolCall !== false) forceToolChoice = true;
        return {
          nudge: truncated
            ? `正文输出被截断，结论还没提交。还缺：${missingLabels(missing).join("、") || "本分支结论"}。`
              + `现在直接调用 ${tools.map((tool) => tool.name).join(" / ")} 提交已被证据支持的结论，不要再写正文分析。`
            : `还缺这些回执：${missingLabels(missing).join("、") || "本分支结论"}。`
              + `请现在调用 ${tools.map((tool) => tool.name).join(" / ")} 提交缺的部分；`
              + "已收到回执的不要重复提交，也不要在正文里写结论或只解释。",
        };
      }
      finishReason = truncated ? "max_tokens" : (expect ? missingOf(state.text).length > 0 : submissions.length === 0) ? "max_steps" : "done";
      return { done: outcomeOf(state, finishReason) as never };
    },
    onTools: async (state: KernelLoopState, _ctx: unknown, batch: {
      calls: Array<{ name: string; arguments?: unknown }>;
      outcomes: Array<{ ok: boolean; payload: unknown }>;
    }) => {
      newSourcesThisRound = 0;
      batch.calls.forEach((call, index) => {
        toolCalls.push(call.name);
        const outcome = batch.outcomes[index]!;
        const receipt = outcome.payload as SubmissionReceipt | null;
        if (outcome.ok && receipt?.submission_id) {
          submissions.push(receipt);
          accepted.push(outcome.payload as Record<string, unknown>);
        } else if (!outcome.ok && allSubmitTools.includes(call.name)) {
          const code = String((outcome.payload as { error?: unknown } | null)?.error ?? "SUBMIT_REJECTED");
          rejections.push({ tool: call.name, code });
          submitOnly = true;
          forceToolChoice = options.requireToolCall !== false;
        }
        if ((call.name === "web_search" || call.name === "web_fetch") && outcome.ok) {
          const payload = outcome.payload as { sources?: Array<{ url?: unknown }>; url?: unknown };
          const urls: string[] = [];
          if (Array.isArray(payload.sources)) {
            for (const source of payload.sources) if (typeof source?.url === "string") urls.push(source.url);
          }
          if (typeof payload.url === "string") urls.push(payload.url);
          for (const url of urls) {
            if (!seenSources.has(url)) { seenSources.add(url); newSourcesThisRound += 1; }
          }
        }
      });
      const searchPolicy = options.searchPolicy;
      if (searchPolicy && !searchClosed) {
        const searchedThisRound = batch.calls.some((call) => call.name === "web_search" || call.name === "web_fetch");
        if (newSourcesThisRound > 0) staleRounds = 0;
        else if (searchedThisRound) staleRounds += 1;
        if (batch.calls.some((call) => call.name === "web_search")) searchCalls += 1;
        // 只有显式配置的上限才收束：没设轮数上限就按"有没有新增来源"判断，不擅自封顶
        const byBudget = searchPolicy.maxSearches !== undefined && searchCalls >= searchPolicy.maxSearches;
        const byStale = searchPolicy.staleRoundsToStop !== undefined && staleRounds >= searchPolicy.staleRoundsToStop;
        if (byBudget || byStale) {
          searchClosed = true;
          submitOnly = true;
          forceToolChoice = options.requireToolCall !== false;
          state.messages.push({
            role: "user",
            content: [{
              type: "text",
              text: `检索到此结束（${byBudget ? "已到检索轮数预算" : "连续多轮没有新增来源"}）。`
                + "现在只用提交工具交结果：有可核证据就按证据提交；"
                + "已经查过但没有可核消息，就提交空 items 并在 gaps 里写「已核查无可核消息」；"
                + "来源不可用或抓取失败，就在 gaps 里写清哪一类不可用——不要用空结果冒充查过，也不要编造消息。",
            }],
            timestamp: Date.now(),
          } as never);
        }
      }
      if (submissions.length > 0) forceToolChoice = false;
      if (satisfied(state.text)) {
        finishReason = "done";
        return { stop: true };
      }
      return {};
    },
    finalize: (state: KernelLoopState, _ctx: unknown, reason: string) =>
      outcomeOf(state, reason === "max_steps" ? (satisfied(state.text) ? "done" : "max_steps") : finishReason) as never,
    errorCodeOf: (error: unknown) => (error instanceof ApiError ? error.code : "TOOL_FAILED"),
  };

  try {
    return await runKernelLoop(settings as never, hooks as never) as unknown as ToolLoopOutcome;
  } catch (error) {
    throw error instanceof ApiError ? error : new ApiError(502, "AGENT_EXECUTION_FAILED", (error as Error).message);
  }
}
