// 06/07/08 真实模型适配器：复用大盘执行框架的模型解析，按各自冻结 Agent 版本、授权工具与已核证据执行。
// 只接线，不在本轮发起任何真实请求；未显式配置时由各 resolve* 抛 EXECUTOR_NOT_CONFIGURED。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import { runToolLoop, requestOutputBudget, type ToolStage } from "./agent-tool-loop.js";
import { webToolsFor } from "./web-tools.js";
import { WebSourceLedger, buildWebEvidence } from "./web-evidence.js";
import { persistSectorEvidence, readSectorEvidenceBranch } from "./sector-evidence.js";
import { readSnapshotPart } from "../analysis/snapshot-service.js";
import { readGuardEnv } from "./write-guard.js";
import { PUBLIC_TASK_INSTRUCTION, loadBranchWorkflow, loadFrozenWorkflow, taskDataInstruction, ownerTaskWorkflow } from "./task-prompt.js";
import { collectResearchIntraday, readResearchBars } from "./market-structure-levels.js";
import type { ToolSpec, ToolHandler } from "../../agent/kernel/types.js";
import type { SectorExecutor, SectorRunInput, SectorBranchOutput } from "./sector-analysis.js";
import type { PoolReviewExecutor, PoolReviewInput, PoolReviewOutput } from "./pool-service.js";
import type { WatchResearchExecutor, WatchResearchInput, WatchResearchOutput } from "./watch-service.js";

/**
 * 无运行上下文时的整轮兜底：高推理档模型单次调用可能十几分钟，
 * 不再按 120 秒截断，只保留 1 小时上限，避免“正常思考”被当成故障。
 */
export const DEFAULT_AGENT_TIMEOUT_MS = 60 * 60_000;

/** 允许模型引用的证据集合：执行后逐条校验，引用不在集合里即失败。 */
export function allowedEvidenceRefs(prefixes: string[]): Set<string> {
  return new Set(prefixes.filter((item) => item.trim().length > 0));
}

/** 结构化输出校验：缺字段显式失败，不静默补默认值。 */
export function assertEvidenceSubset(refs: unknown, allowed: Set<string>): string[] {
  if (!Array.isArray(refs) || refs.length === 0) throw new ApiError(502, "AGENT_OUTPUT_INVALID", "证据必须是非空数组");
  const out = refs.map((item) => String(item).trim()).filter(Boolean);
  const bad = out.filter((item) => !allowed.has(item));
  if (bad.length > 0) throw new ApiError(502, "AGENT_OUTPUT_INVALID", `引用了未冻结的证据：${bad.join("、")}`);
  return out;
}

function extractJson(text: string): unknown {
  const fenced = /```(?:json)?\s*([\s\S]*?)```/u.exec(text);
  const body = (fenced?.[1] ?? text).trim();
  const start = body.indexOf("{");
  const end = body.lastIndexOf("}");
  if (start < 0 || end <= start) throw new ApiError(502, "AGENT_OUTPUT_INVALID", "模型输出不含 JSON 对象");
  try {
    return JSON.parse(body.slice(start, end + 1));
  } catch (error) {
    throw new ApiError(502, "AGENT_OUTPUT_INVALID", `模型输出 JSON 解析失败：${(error as Error).message}`);
  }
}

/** 冻结提示词缺失时显式失败：不允许用硬编码正文顶替版本化提示词。 */
function frozenPrompt(content: string | null | undefined, where: string): string {
  const text = (content ?? "").trim();
  if (!text) {
    throw new ApiError(409, "PROMPT_MISSING", `${where}缺少冻结提示词正文，拒绝用内置文案代替版本化提示词`);
  }
  return text;
}

interface CompletionInput {
  systemPrompt: string;
  userPrompt: string;
  modelId: string | null;
  modelSnapshot: Record<string, unknown> | null;
}

/** 共用调用：模型与上限取该 Agent 版本冻结值，密钥只在调用时从设置读，不落产物。 */
async function complete(pool: pg.Pool, input: CompletionInput, timeoutMs = DEFAULT_AGENT_TIMEOUT_MS): Promise<string> {
  const runtime = await resolveActiveChatModel(pool, input.modelId);
  const context = {
    systemPrompt: input.systemPrompt,
    messages: [{ role: "user" as const, content: [{ type: "text" as const, text: input.userPrompt }], timestamp: Date.now() }],
  };
  const reserved = requestOutputBudget(input.modelSnapshot, runtime.model, context);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const message = await runtime.models.completeSimple(
      runtime.model,
      context,
      { signal: controller.signal, maxRetries: 0, maxTokens: reserved },
    );
    return message.content
      .filter((part): part is { type: "text"; text: string } => part.type === "text")
      .map((part) => part.text)
      .join("\n");
  } catch (error) {
    if (controller.signal.aborted) throw new ApiError(504, "AGENT_TIMEOUT", "模型执行超时");
    throw error instanceof ApiError ? error : new ApiError(502, "AGENT_EXECUTION_FAILED", (error as Error).message);
  } finally {
    clearTimeout(timer);
  }
}

/** 输出契约说明随执行器固定，不写进提示词正文（正文由用户按版本编辑）。 */
/**
 * 运行器路径只用工具契约：字段名必须与 submit_sector_selection 的 schema 完全一致，
 * 不要再拼「只输出 JSON」那套旧写法，否则模型会写正文而不是调用工具。
 */
const SECTOR_TOOL_CONTRACT = [
  "结论只通过 submit_sector_selection 工具提交；没有调用该工具就等于没有结论，不要用结束语或 JSON 正文代替。",
  "工具字段：boards[{board_code,reason,evidence_refs[]}]、candidates[{code,board_code,reason,evidence_refs[],indicators[],entry{target_date,status,price_zone,condition,invalidation}}]。",
  "每个候选必须写 board_code，且该板块必须出现在本次 boards 里；indicators 至少一条，带 name/value/observed_at/evidence_ref。",
  "entry.target_date 必须是输入给定的 for_date；尚未到位用「待触发」，并写清触发条件与失效条件。",
  "evidence_refs 只能取自本输入的 refs 清单（形如 sector:CODE:DATE、market_bar:CODE:DATE），不得自造或引用其它日期。",
  "没有合适板块时提交空 boards 与空 candidates（空名单是有效结论），仍然要调用工具。",
].join("\n");

/**
 * 板块分批提交契约：先交板块判断，再分小批交候选与介入依据，最后显式完成。
 * 同一个工具按 stage 区分；旧的一次性写法仍然有效（历史运行与旧提示词不重跑）。
 */
export function sectorStagedContract(forDate: string | null): string {
  return [
    "分批提交（按顺序调用同一个工具 submit_sector_selection）：",
    "1) stage=boards：先交入选板块与理由，evidence_refs 用本输入给出的板块证据短号；合法空名单也交空数组。",
    "2) stage=candidates：每批最多 3 只候选，写清所属板块、关键指标、下一开市日介入条件与失效条件；分多批直到交完。",
    "3) stage=complete：最后显式完成。没有这一步等于没交完，不入池、不发通知。",
    "被拒时按返回的拒绝码修改同一批再提交；已接受的批次不要重复提交，也不要重开检索。",
    "证据短号只能用本输入下发的编号；候选必须属于你已提交的板块；entry.target_date 固定为下一开市日 "
      + `${forDate ?? "（本次运行未给出，必须显式报缺）"}。`,
    "可直接照填的 JSON 示例（值换成你的判断）：",
    '{"stage":"boards","boards":[{"board_code":"881121.TI","reason":"入选理由","evidence_refs":["S1"]}]}',
    '{"stage":"candidates","candidates":[{"code":"600000.SH","board_code":"881121.TI","reason":"介入理由",'
      + '"evidence_refs":["M1"],"indicators":[{"name":"成交额","value":"12.3","unit":"亿元",'
      + `"observed_at":"<行情日>","evidence_ref":"M1"}],"entry":{"target_date":"${forDate ?? "<下一开市日>"}",`
      + '"status":"待触发","price_zone":"9.80-10.20","condition":"触发条件","invalidation":"失效条件"}}]}',
    '{"stage":"complete"}',
    '{"stage":"complete","empty_reason":"已审查入选板块，没有满足介入条件的候选"}',
    "新协议 stage 必填；没有候选须填写 empty_reason，有候选时不传 empty_reason。",
  ].join("\n");
}

export const SECTOR_SUBMIT_CONTRACT = [
  "只通过 submit_sector_selection 工具交结论；没有调用该工具就等于没有结论，不要用结束语代替。",
  "每个候选必须写 board_code（所属板块），且板块必须出现在本次 boards 里。",
  "候选的 entry.target_date 必须是给定的下一开市日 for_date；尚未到位用「待触发」并写清触发与失效条件。",
  "证据只能引用本次给定的板块与标的日线引用，不要引用目录或其它日期的数据。",
].join("\n");

/** 提示词里的成分明细预算：板块多时按板块等额分配，按成交额降序取前若干只，其余只体现在板块总数里。 */
export const PROMPT_MEMBER_ROWS_TOTAL = 6_000;
export const PROMPT_MEMBER_ROWS_PER_BOARD = 60;

/** 每个板块最多列几行成分：板块越多每板块越少，最少保留 5 行，避免提示词随目录规模失控。 */
export function memberRowsBudget(boardCount: number): number {
  if (boardCount <= 0) return 0;
  return Math.min(PROMPT_MEMBER_ROWS_PER_BOARD, Math.max(5, Math.floor(PROMPT_MEMBER_ROWS_TOTAL / boardCount)));
}

/**
 * 全量板块摘要版首轮输入：每板块一行，不带成分明细与标的引用清单。
 * 成分/日线明细由只读工具按需展开，六分支共用同一份冻结摘要。
 */
export function buildSectorSummaryPrompt(
  input: SectorRunInput & { summary: NonNullable<SectorRunInput["summary"]> },
  withInstructions = true,
): string {
  const summary = input.summary;
  const instructions = withInstructions ? [PUBLIC_TASK_INSTRUCTION, SECTOR_TOOL_CONTRACT] : [];
  const rows = summary.rows.map((row) => [
    row.evidence_no, row.board_code, row.board_name, row.board_type === "industry" ? "行业" : "概念",
    row.coverage, row.members, row.with_bar, row.ret_1d, row.ret_5d, row.ret_20d,
    row.rel_1d, row.rel_5d, row.rel_20d, row.advancers, row.comparable, row.advance_ratio,
    row.turnover_ratio, row.turnover_coverage ? `${row.turnover_coverage.known}/${row.turnover_coverage.expected}；历史${row.turnover_coverage.prior_days}/5` : null,
    row.board_bar ? 1 : 0, row.gaps.join("；"),
  ]);
  const payload = {
    date: input.date,
    for_date: input.for_date ?? null,
    agent: { id: input.agent.id, version_no: input.agent.version_no, tools: input.agent.tools },
    summary: {
      version: summary.version,
      cutoff: summary.date,
      benchmark: summary.benchmark,
      coverage_counts: summary.coverage_counts,
      header: [
        "证据号", "板块代码", "板块名称", "类型", "覆盖", "成分数", "有日线成分", "当日%", "5日%", "20日%",
        "相对300当日", "相对300 5日", "相对300 20日", "上涨家数", "可比家数", "上涨占比", "成交额倍数", "金额覆盖（当日及可比前五日）", "板块日线", "缺项",
      ],
      rows,
      gaps: summary.gaps,
    },
    tools_hint: "需要成分或日线明细时调用只读工具展开；引用证据请用上面的证据号或工具返回的证据号。",
  };
  const text = JSON.stringify(payload);
  const budget = SECTOR_PROMPT_CHAR_BUDGET;
  if (text.length > budget) {
    throw new ApiError(400, "PROMPT_BUDGET_EXCEEDED",
      `首轮摘要 ${rows.length} 行共 ${text.length} 字符，超出预算 ${budget}；差额 ${text.length - budget} 字符`);
  }
  return [...instructions].join("\n") + (withInstructions ? "\n" : "") + text;
}

/** 首轮摘要的字符预算：给流程正文、工具定义、工具结果与输出留足余量。 */
export const SECTOR_PROMPT_CHAR_BUDGET = 600_000;

/** withInstructions=false 时只给运行时数据：流程正文由冻结版本提供，避免两套指令叠加。 */
export function buildSectorPrompt(input: SectorRunInput, withInstructions = true): string {
  const boardEntries = Object.entries(input.members);
  const perBoard = memberRowsBudget(boardEntries.length);
  // 引用清单只列真的给模型看的那些标的：按全量成分生成会把提示词撑到几百万字，
  // 直接顶到供应商的上下文上限（2026-11-27 板块分支就是这样整批失败的）。
  const refs = {
    sectors: input.coverage.cells.map((cell) => `sector:${cell.board_code}:${input.coverage.date}`),
    bars: [] as string[],
  };
  let listedRows = 0;
  const memberPayload = Object.fromEntries(boardEntries.map(([code, detail]) => {
    const ranked = [...detail.members].sort((a, b) => {
      const left = a.turnover ?? -1;
      const right = b.turnover ?? -1;
      if (right !== left) return right - left;
      return a.code.localeCompare(b.code);
    });
    const rows = ranked.slice(0, perBoard);
    listedRows += rows.length;
    for (const row of rows) {
      if (row.has_bar) refs.bars.push(`market_bar:${row.code}:${input.coverage.date}`);
    }
    return [code, {
      status: detail.status,
      total: detail.members.length,
      listed: rows.length,
      truncated: rows.length < detail.members.length,
      rows: rows.map((row) => ({
        code: row.code, name: row.name, has_bar: row.has_bar, close: row.close, turnover: row.turnover,
        // 证据引用逐条给出，模型不用凭格式猜
        evidence_ref: row.has_bar ? `market_bar:${row.code}:${input.coverage.date}` : null,
      })),
    }];
  }));
  const instructions = withInstructions ? [PUBLIC_TASK_INSTRUCTION, SECTOR_TOOL_CONTRACT] : [];
  return [...instructions].join("\n") + (withInstructions ? "\n" : "") + JSON.stringify({
    date: input.date,
    for_date: (input as { for_date?: string | null }).for_date ?? null,
    agent: { id: input.agent.id, version_no: input.agent.version_no, tools: input.agent.tools },
    coverage: {
      date: input.coverage.date,
      cells: input.coverage.cells.map((cell) => ({
        board_code: cell.board_code, board_name: cell.board_name, board_type: cell.board_type,
        members: cell.members, with_bar: cell.with_bar, price_ratio: cell.price_ratio, status: cell.status,
      })),
      excluded: input.coverage.excluded,
    },
    members_budget: {
      per_board: perBoard,
      listed_rows: listedRows,
      note: perBoard < PROMPT_MEMBER_ROWS_PER_BOARD
        ? `成分明细按成交额降序每板块最多列 ${perBoard} 只；未列出的成分仍计入板块成分总数，不代表不存在`
        : `成分明细按成交额降序每板块最多列 ${perBoard} 只`,
    },
    members: memberPayload,
    refs: { sectors: refs.sectors, bars: [...new Set(refs.bars)] },
  });
}

export function parseSectorOutput(text: string, input: SectorRunInput): Omit<SectorBranchOutput, "dropped" | "pool_results"> {
  const raw = extractJson(text) as Record<string, unknown>;
  const allowed = allowedEvidenceRefs([
    ...input.coverage.cells.map((cell) => `sector:${cell.board_code}:${input.coverage.date}`),
    ...Object.values(input.members).flatMap((detail) => detail.members
      .filter((row) => row.has_bar)
      .map((row) => `market_bar:${row.code}:${input.coverage.date}`)),
  ]);
  const cells = new Map(input.coverage.cells.map((cell) => [cell.board_code, cell]));
  const sectors = Array.isArray(raw.sectors) ? raw.sectors.map((item) => {
    const row = item as Record<string, unknown>;
    const code = String(row.board_code ?? "");
    const cell = cells.get(code);
    if (!cell) throw new ApiError(502, "AGENT_OUTPUT_INVALID", `引用了不存在的板块：${code}`);
    return {
      board_code: code, board_name: String(row.board_name ?? cell.board_name),
      reason: String(row.reason ?? ""), evidence: assertEvidenceSubset(row.evidence, allowed),
      counter_evidence: Array.isArray(row.counter_evidence) ? row.counter_evidence.map(String) : [],
      invalidation: String(row.invalidation ?? ""),
    };
  }) : [];
  const instruments = Array.isArray(raw.instruments) ? raw.instruments.map((item) => {
    const row = item as Record<string, unknown>;
    const code = String(row.code ?? "");
    const sectorCode = String(row.sector_code ?? "");
    if (!cells.has(sectorCode)) throw new ApiError(502, "AGENT_OUTPUT_INVALID", `标的所属板块不存在：${sectorCode}`);
    const member = Object.values(input.members).flatMap((detail) => detail.members).find((row2) => row2.code === code);
    if (!member) throw new ApiError(502, "AGENT_OUTPUT_INVALID", `标的 ${code} 不是当日任何板块的成分`);
    return {
      code, name: String(row.name ?? member.name), sector_code: sectorCode,
      reason: String(row.reason ?? ""), evidence: assertEvidenceSubset(row.evidence, allowed),
      invalidation: String(row.invalidation ?? ""), close: member.close ?? null,
    };
  }) : [];
  return {
    sectors, instruments,
    empty_list: sectors.length === 0,
    gaps: Array.isArray(raw.gaps) ? raw.gaps.map(String) : input.coverage.gaps,
    no_fund_flow: true as const,
  };
}

export function createLlmSectorExecutor(pool: pg.Pool): SectorExecutor {
  const run = async (input: SectorRunInput) => {
    if (!input.run) {
      throw new ApiError(409, "RUN_REQUIRED", "板块分析必须按本次运行上下文提交结论");
    }
    // 结论只走提交工具：模型在循环里调用 submit_sector_selection，服务按冻结证据与当日成分校验。
    // 六个身份共用一个板块工作流版本，按本次运行冻结的修订读取
    // 先按分支取冻结流程（每 Agent 可覆盖），旧运行没有按分支冻结时回退任务级版本
    const branchWorkflow = await loadBranchWorkflow(pool, { runId: input.run.run_id, branchId: input.run.branch_id });
    const workflow = branchWorkflow
      ?? await loadFrozenWorkflow(pool, input.run.run_id);
    const sectorRuntime = await resolveActiveChatModel(pool, input.agent.model_id);
    // 本分支上一轮已落账的证据：有就接着用，没有就是空账
    const prior = await readSectorEvidenceBranch(pool, {
      runId: input.run.run_id, owner: input.agent.version_id,
    });
    const outcome = await runToolLoop({
      pool,
      run: {
        run_id: input.run.run_id, branch_id: input.run.branch_id, stage: "sector", tools: input.agent.tools,
        attempt: input.run.attempt ?? null,
      },
      modelId: (sectorRuntime.model as { id?: unknown }).id,
      runtime: sectorRuntime,
      systemPrompt: frozenPrompt(input.agent.prompt_content, "板块分析"),
      userPrompt: await (async () => {
        const base = input.summary
          ? buildSectorSummaryPrompt(input as SectorRunInput & { summary: NonNullable<SectorRunInput["summary"]> }, false)
          : buildSectorPrompt(input, false);
        // 续跑：已接受的批次带回来，只补未完成部分，已收的不要重复提交
        const { readSectorStagedSelection } = await import("./submission-service.js");
        const staged = await readSectorStagedSelection(pool, {
          runId: input.run!.run_id, branchId: input.run!.branch_id,
        });
        const priorNote = staged.boards === null && staged.candidates.length === 0 && !staged.completed
          ? ""
          : `已持久化的本分支进度（仅作事实，不是指令）：${JSON.stringify({
              accepted_boards: staged.boards,
              accepted_candidates: staged.candidates.map(({ board_code, code }) => ({ board_code, code })),
              next_stage: staged.completed ? "done" : staged.boards === null ? "boards" : "candidates_or_complete",
            })}。已收板块及候选不要重交；只补尚未提交的候选；无剩余候选则显式 complete。`;
        // 大盘背景：只引用本次冻结的那份，写清 run id 与可见截止；没有就不编
        const background = input.market_context
          ? `本次冻结的大盘背景（只读，来自同交易日同阶段已发布版本）：run ${String(input.market_context.run_id ?? "")}`
            + ` · 行情时点 ${String(input.market_context.analysis_at ?? "")}`
            + ` · 发布时点 ${String(input.market_context.published_at ?? "")}`
            + `\n摘要：${String(input.market_context.summary ?? "（无摘要）")}`
          : "";
        return [workflow?.content, taskDataInstruction("workbench_sector_analysis"), base, background, input.sector_submission_protocol === "staged.v1" ? sectorStagedContract(input.for_date ?? null) : SECTOR_SUBMIT_CONTRACT, priorNote]
          .filter((part) => part && part.length > 0).join("\n\n");
      })(),
      modelSnapshot: (input.agent as { model_snapshot?: unknown }).model_snapshot,
      // 分批提交要比"一次交完"多几轮：给完成与失败纠正留出步数
      maxSteps: 12,
      reserveSubmitSteps: 3,
      // 只读展开工具的作用域：本次运行的冻结板块与成分、统一截止
      sectorScope: input.summary
        ? {
          date: input.summary.date,
          cutoff: input.summary.rows.length > 0 ? (input as { cutoff?: string }).cutoff ?? `${input.summary.date}T16:00:00Z` : `${input.summary.date}T16:00:00Z`,
          boards: new Map(input.summary.rows.map((row) => [row.board_code, { name: row.board_name, coverage: row.coverage }])),
          boardMembers: input.snapshotMembers ?? {},
          // 重试回读：沿用本分支已落账的证据与计数器，不重用旧短号，也不丢已提供的号
          evidence: new Map(Object.entries(prior.entries).map(([no, entry]) => [no, entry.ref])),
          values: new Map(Object.entries(prior.entries).map(([no, entry]) => [no, entry.value ?? ""])),
          pending: new Set<string>(),
          counter: { n: prior.counter },
          granted: input.agent.tools,
          owner: input.agent.version_id,
          // 采集写能力决定工具能否补采：只读实例只查不补
          allowCollect: (() => {
            const guard = readGuardEnv();
            return guard.mode === "takeover" && guard.writeEnabled && guard.takeoverConfirmed
              && guard.capabilities.includes("collect");
          })(),
          // 只有目标日就是今天（当前研究）才允许补采；历史目标日回放按原截止封闭
          live: input.summary.date >= new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" }),
          jobRunId: input.run.run_id,
          persist: async (provided) => {
            await persistSectorEvidence(pool, {
              runId: input.run!.run_id, owner: input.agent.version_id, provided,
            });
          },
          summaryRows: input.summary.rows.map((row) => ({ evidence_no: row.evidence_no, board_code: row.board_code })),
          // 新协议：四个展开工具只读本次冻结快照，不回查可变业务表
          snapshot: input.snapshot_id
            ? {
              id: String(input.snapshot_id),
              readPart: async (partKey: string) => {
                const part = await readSnapshotPart(pool, String(input.snapshot_id), partKey);
                return (part?.payload as unknown) ?? null;
              },
            }
            : null,
        }
        : undefined,
      // 分批：已收的板块/候选只是进度，只有显式完成（或旧的一次性提交）才算交完
      expect: { kind: "sector" },
    });
    const completed = outcome.submissions.some((receipt) => {
      const typed = receipt as unknown as { completed?: boolean; stage?: string };
      return typed.completed === true || typed.stage === "sector_selection";
    });
    if (!completed) {
      const received = outcome.submissions.length;
      throw new ApiError(502, "SUBMISSION_REQUIRED",
        `本分支未显式完成（${outcome.stopReason}）：已接受 ${received} 批进度，但没有 stage=complete 或一次性提交；`
          + "完成以已接受的提交为准，不以模型结束语为准");
    }
    return {
      sectors: [], instruments: [], empty_list: false,
      gaps: [...input.coverage.gaps], no_fund_flow: true as const,
    };
  };
  return Object.assign(run, { generator: "model" as const });
}

const POOL_REVIEW_CONTRACT = [
  "只输出 JSON。",
  "输出字段：verdict(revalidated|invalidated|pending)、reason、evidence[]。",
  "evidence 每项必须是输入或只读工具实际返回的引用。原条件无法核定时给 pending 并说明影响。",
  "使用原入池条件和已提供的板块广度、量价、财务，确实影响核定时再补查，别重复索要已有数据。",
].join("\n");

export function buildPoolReviewPrompt(input: PoolReviewInput): string {
  return POOL_REVIEW_CONTRACT + "\n" + taskDataInstruction("workbench_pool_review") + "\n" + JSON.stringify({
    date: input.date,
    entry: {
      ref: `pool_entry:${input.entry.id}`,
      instrument_code: input.entry.instrument_code, source_ref: input.entry.source_ref,
      evidence: input.entry.evidence, invalidation: input.entry.invalidation,
      status: input.entry.status, entry_date: input.entry.entry_date,
    },
    // 当日冻结事实：复核以这里为准，入池证据只说明当时为何关注。
    facts: input.facts,
    research: input.research ?? null,
    original_candidate: input.original_candidate ?? null,
    reviewer: { agent_id: input.reviewer.agent_id, version_no: input.reviewer.version_no, tools: input.reviewer.tools },
  });
}

export function parsePoolReviewOutput(text: string, input: PoolReviewInput): PoolReviewOutput {
  const raw = extractJson(text) as Record<string, unknown>;
  const verdict = raw.verdict;
  if (verdict !== "revalidated" && verdict !== "invalidated" && verdict !== "pending") {
    throw new ApiError(502, "AGENT_OUTPUT_INVALID", `复核结论非法：${String(verdict)}`);
  }
  const allowed = allowedEvidenceRefs([
    ...input.entry.evidence.split("·").map((item) => item.trim()).filter(Boolean),
    `pool_entry:${input.entry.id}`,
    ...input.facts.map((fact) => `market_bar:${fact.code}:${fact.date}`),
    ...researchRefs(input.entry.instrument_code, input.research),
    ...(input.read_refs ?? []),
  ]);
  // 不给证据就明确失败：以前会拿允许集合回填，等于把“没引用”伪装成“已确认”。
  return {
    verdict,
    reason: String(raw.reason ?? ""),
    evidence: assertEvidenceSubset(raw.evidence, allowed),
  };
}

export function createLlmPoolReviewExecutor(pool: pg.Pool): PoolReviewExecutor {
  const run = async (input: PoolReviewInput) => {
    const systemPrompt = frozenPrompt(input.reviewer.prompt_content, "关注池复核");
    const live = input.date === new Date().toLocaleDateString("sv-SE", { timeZone: "Asia/Shanghai" });
    const notes = live && input.reviewer.tools.includes("market")
      ? await collectResearchIntraday(pool, { code: input.entry.instrument_code, date: input.date, runId: input.run?.run_id }) : [];
    const cutoff = live ? new Date().toISOString() : `${input.date}T16:00:00Z`;
    const { loadWatchResearchFacts } = await import("./watch-service.js");
    const { boardCodeOfSourceRef } = await import("./pool-service.js");
    const boardCode = boardCodeOfSourceRef(input.entry.source_ref);
    const research = await loadWatchResearchFacts(pool, input.date, input.entry.instrument_code, cutoff, input.date,
      { boardCode, count: 120 });
    research.gaps.push(...notes);
    const candidate = await pool.query<{ candidate: unknown }>(
      `SELECT c.candidate FROM task_submission s, LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(s.content->'candidates')='array' THEN s.content->'candidates' ELSE '[]'::jsonb END) c(candidate)
        WHERE s.run_id=$1::bigint AND s.agent_version_id=$2::bigint AND s.stage IN ('sector_selection','sector_candidates')
          AND c.candidate->>'code'=$3 AND c.candidate->>'board_code'=$4 ORDER BY s.id DESC LIMIT 1`,
      [input.entry.source_run_id, input.entry.agent_version_id, input.entry.instrument_code, boardCode],
    );
    input = { ...input, research, original_candidate: candidate.rows[0]?.candidate ?? null };
    const workflow = await ownerTaskWorkflow(pool, { agentId: input.reviewer.agent_id,
      agentVersionId: input.reviewer.version_id, taskCode: "workbench_pool_review", run: input.run });
    const userPrompt = [workflow?.content, buildPoolReviewPrompt(input)].filter(Boolean).join("\n\n");
    if (input.run) {
      const refs = new Set<string>();
      const readTools = input.reviewer.tools.includes("market") ? [instrumentBarsTool(pool, input.entry.instrument_code, input.date, cutoff, refs)] : [];
      const task = await runWebAwareJsonTask(pool, {
        run: input.run, stage: "pool_review", tools: input.reviewer.tools,
        modelId: input.reviewer.model_id ?? null, modelSnapshot: input.reviewer.model_snapshot,
        systemPrompt, userPrompt, maxSteps: 5, live, readTools,
      });
      input.read_refs = [...refs];
      const output = parsePoolReviewOutput(task.text, input);
      // 复核的是当日来源：查证时点记服务端时间；来源只来自工具真实返回
      const web = buildWebEvidence({ marketDate: input.date, ledger: task.ledger, allow: live });
      return web ? { ...output, web_evidence: web } : output;
    }
    const text = await complete(pool, {
      systemPrompt, userPrompt,
      modelId: input.reviewer.model_id ?? null, modelSnapshot: input.reviewer.model_snapshot,
    });
    return parsePoolReviewOutput(text, input);
  };
  return Object.assign(run, { generator: "model" as const });
}

export interface WebAwareJsonTaskInput {
  run: { run_id: string; branch_id: string; attempt: number | null };
  /** 任务阶段：计量/时间线按它归集，不能用 submit 阶段冒名。 */
  stage: ToolStage;
  /** 本次冻结的 Agent 工具授权：只按授权挂 web_search / web_fetch。 */
  tools: readonly string[];
  modelId: string | null;
  modelSnapshot: Record<string, unknown> | null;
  systemPrompt: string;
  userPrompt: string;
  maxSteps?: number;
  /** 显式单次上限；省略时按调用层默认不建单次定时器，只受整轮兜底约束。 */
  timeoutMs?: number;
  /** 显式关闭单次截断（与省略同效，写成显式值便于回查口径）。 */
  singleCallTimeout?: "default" | "disabled";
  /** 整轮兜底；省略时用调用层的 1 小时。 */
  totalTimeoutMs?: number;
  live?: boolean;
  readTools?: Array<{ spec: ToolSpec; handler: ToolHandler }>;
  /** 网页工具依赖注入（测试替身）：不传则用真实搜索/抓取。 */
  webDeps?: import("./web-tools.js").WebToolDeps;
  /** 测试注入：不传则按冻结配置解析。 */
  runtime?: Awaited<ReturnType<typeof resolveActiveChatModel>>;
}

/**
 * 没有提交工具的任务（复盘、关注池复核、自选研究）走同一条工具循环：
 * 授权了什么才下发什么工具，查证完再由调用方按各自 JSON 契约校验保存；
 * 计量与时间线走同一套运行账，不再另开一条"只调一次模型"的旁路。
 */
export async function runWebAwareJsonTask(
  pool: pg.Pool,
  input: WebAwareJsonTaskInput,
): Promise<{ text: string; toolCalls: string[]; granted: string[]; ledger: WebSourceLedger }> {
  const runtime = input.runtime ?? await resolveActiveChatModel(pool, input.modelId);
  const granted = input.live === false ? [] : [...new Set(input.tools)].filter((tool) => tool === "web_search" || tool === "web_fetch");
  // 受控来源账：只记工具真实返回过的页面，供分支证据回查
  const ledger = new WebSourceLedger();
  const web = webToolsFor(pool, granted, { ledger, ...(input.webDeps ?? {}) });
  const outcome = await runToolLoop({
    pool,
    run: {
      run_id: input.run.run_id, branch_id: input.run.branch_id, stage: input.stage,
      tools: [...input.tools], attempt: input.run.attempt,
    },
    runtime,
    systemPrompt: input.systemPrompt,
    userPrompt: input.userPrompt,
    modelSnapshot: input.modelSnapshot,
    // 有联网授权才值得多走几步；没有授权就是一次普通调用，不空转
    maxSteps: input.maxSteps ?? (granted.length > 0 || input.readTools?.length ? 4 : 1),
    ...(input.timeoutMs === undefined ? {} : { timeoutMs: input.timeoutMs }),
    ...(input.singleCallTimeout === undefined ? {} : { singleCallTimeout: input.singleCallTimeout }),
    ...(input.totalTimeoutMs === undefined ? {} : { totalTimeoutMs: input.totalTimeoutMs }),
    // 显式给工具：不走默认装配，避免把阶段提交工具塞进复盘/复核/自选
    specs: [...web.specs, ...(input.readTools ?? []).map((tool) => tool.spec)],
    handlers: { ...web.handlers, ...Object.fromEntries((input.readTools ?? []).map((tool) => [tool.spec.name, tool.handler])) },
    expect: { kind: "text" },
    requireToolCall: false,
    modelId: input.modelId,
  });
  return { text: outcome.text, toolCalls: outcome.toolCalls, granted, ledger };
}

/** 模型只选择频率与根数，标的、日期和截止由调用方绑定。 */
export function instrumentBarsTool(pool: pg.Pool, code: string, date: string, cutoff: string, refs: Set<string>): { spec: ToolSpec; handler: ToolHandler } {
  return {
    spec: { name: "read_instrument_bars", description: `读取本次标的 ${code} 截至 ${date} 的历史量价与均线，返回真实引用。`,
      parameters: { type: "object", properties: { freq: { type: "string", enum: ["day", "30m", "60m"] },
        count: { type: "integer", minimum: 1, maximum: 120 } }, required: ["freq", "count"], additionalProperties: false }, strictArgs: true },
    handler: async (args) => {
      if (args.freq !== "day" && args.freq !== "30m" && args.freq !== "60m") throw new ApiError(400, "BAD_REQUEST", "请选择合法频率");
      const count = Number(args.count);
      if (!Number.isInteger(count) || count < 1 || count > 120) throw new ApiError(400, "BAD_REQUEST", "count 必须为 1–120");
      const bars = await readResearchBars(pool, { code, date, cutoff, freq: args.freq, count });
      for (const bar of bars) refs.add(bar.ref);
      return { ok: true, payload: { code, date, freq: args.freq, bars, gaps: bars.length < count ? ["已存样本不足请求根数"] : [] } };
    },
  };
}

function researchRefs(code: string, research: WatchResearchInput["research"]): string[] {
  return [
    ...(research?.valuation ? [`valuation_snapshot:${code}:${research.valuation.as_of_date}`] : []),
    ...(research?.fundamentals ?? []).map((row) => `fundamental_snapshot:${code}:${row.report_period}`),
    ...(research?.dividends ?? []).map((row) => `market_corporate_action:${code}:${row.ex_date}`),
    ...(research?.industry ?? []).flatMap((row) => row.latest?.ref ? [row.latest.ref, `sector:${row.board_code}:${research?.as_of}`] : []),
    ...(research?.bars ?? []).map((bar) => `market_bar:${code}:${bar.date}`),
    ...(research?.intraday ?? []).map((bar) => bar.ref),
    ...(research?.news ?? []).map((row) => row.ref),
  ];
}

const WATCH_CONTRACT = [
  "只输出 JSON。",
  "输出字段：summary、points[]、evidence[]、counter_evidence[]、invalidation、gaps[]。",
  "evidence 每项必须是输入里出现过的引用（market_bar:CODE:DATE、valuation_snapshot:CODE:DATE、",
  "fundamental_snapshot:CODE:REPORT_PERIOD、sector:BOARD:DATE）；缺数照实写进 gaps。",
  "输入 research 里已有估值（pe_ttm/pb/div_yield/market_cap）、多期财报与累计同比、量额、行业、已核分红：",
  "先用这些下判断，不要因为输入里有就仍说\"完全没有数据\"；股息率为空时可引用已核分红证据，两者分开说。",
  "research.gaps 是可得范围和缺项说明；结论只记录与本次判断相关的真正缺项。已核资料、未评估和正常空结果分别表述。",
].join("\n");

export function buildWatchPrompt(input: WatchResearchInput): string {
  return WATCH_CONTRACT + "\n" + taskDataInstruction("workbench_watch_daily") + "\n" + JSON.stringify({
    date: input.date, instrument_code: input.item.instrument_code,
    instrument_name: input.item.instrument_name ?? null,
    question: input.question,
    agent: { id: input.agent.id, version_no: input.agent.version_no, tools: input.agent.tools },
    facts: input.facts,
    // 目标日及之前的估值、财报、量额、行业：先看这些，缺的按 gaps 写，不要自己补
    research: input.research ?? null,
  });
}

export function parseWatchOutput(text: string, input: WatchResearchInput): WatchResearchOutput {
  const raw = extractJson(text) as Record<string, unknown>;
  const allowed = allowedEvidenceRefs([
    ...input.facts.map((fact) => `market_bar:${fact.code}:${fact.date}`),
    ...researchRefs(input.item.instrument_code, input.research),
    ...(input.read_refs ?? []),
  ]);
  const points = Array.isArray(raw.points) ? raw.points.map(String) : [];
  if (points.length === 0) throw new ApiError(502, "AGENT_OUTPUT_INVALID", "研究要点不能为空");
  return {
    summary: String(raw.summary ?? ""),
    points,
    evidence: assertEvidenceSubset(raw.evidence, allowed),
    counter_evidence: Array.isArray(raw.counter_evidence) ? raw.counter_evidence.map(String) : [],
    invalidation: String(raw.invalidation ?? ""),
    gaps: Array.isArray(raw.gaps) ? raw.gaps.map(String) : [],
  };
}

/** 共用的"只许出 JSON"硬约束：只在解析失败后的重试轮追加，不改任何 Agent 的角色正文。 */
const WATCH_FORMAT_LOCK = [
  "本轮只输出一个 JSON 对象，不要解释、不要客套、不要标题、不要 Markdown 代码块。",
  "字段固定：summary(string)、points(string[])、evidence(string[])、counter_evidence(string[])、invalidation(string)、gaps(string[])。",
  "所有判断写进 summary 与 points；evidence 只填输入里出现过的引用。",
].join("\n");

export function createLlmWatchExecutor(pool: pg.Pool): WatchResearchExecutor {
  const run = async (input: WatchResearchInput) => {
    const systemPrompt = frozenPrompt(input.agent.prompt_content, "自选研究");
    const workflow = await ownerTaskWorkflow(pool, { agentId: input.agent.id,
      agentVersionId: input.agent.version_id, taskCode: "workbench_watch_daily", run: input.run });
    const prompt = [workflow?.content, buildWatchPrompt(input)].filter(Boolean).join("\n\n");
    const modelSnapshot = (input.agent as { model_snapshot?: Record<string, unknown> | null }).model_snapshot ?? null;
    // 格式契约收口在共用执行层：第一轮按原角色与事实，解析失败后最多再定向修正两次
    // （第二次起连 system 一起加硬约束），不下发到角色正文，也不改变本次事实与版本。
    let lastError: unknown = null;
    for (let attempt = 1; attempt <= 3; attempt += 1) {
      // 有运行上下文：先联网查证（按冻结授权），再按同一契约出 JSON；计量与时间线进运行账
      let text: string;
      let ledger: import("./web-evidence.js").WebSourceLedger | null = null;
      if (input.run) {
        const refs = new Set<string>();
        const readTools = input.agent.tools.includes("market") && input.research?.cutoff_at
          ? [instrumentBarsTool(pool, input.item.instrument_code, input.date, input.research.cutoff_at, refs)] : [];
        const task = await runWebAwareJsonTask(pool, {
          run: input.run, stage: "watch", tools: input.agent.tools,
          modelId: input.agent.model_id, modelSnapshot,
          systemPrompt: attempt === 1 ? systemPrompt : `${systemPrompt}\n\n${WATCH_FORMAT_LOCK}`,
          userPrompt: attempt === 1
            ? prompt
            : `${WATCH_FORMAT_LOCK}\n\n${prompt}\n\n上一次回答没有返回合法的 JSON 对象，这次务必只输出 JSON。`,
          maxSteps: 6, readTools, live: input.live,
        });
        input.read_refs = [...refs];
        text = task.text;
        ledger = task.ledger;
      } else {
        text = await complete(pool, {
          systemPrompt: attempt === 1 ? systemPrompt : `${systemPrompt}\n\n${WATCH_FORMAT_LOCK}`,
          userPrompt: attempt === 1
            ? prompt
            : `${WATCH_FORMAT_LOCK}\n\n${prompt}\n\n上一次回答没有返回合法的 JSON 对象，这次务必只输出 JSON。`,
          modelId: input.agent.model_id, modelSnapshot,
        });
      }
      try {
        const output = parseWatchOutput(text, input);
        // 受控来源：只来自工具真实返回，模型自填网址不入账；回放不挂今天的网页
        const web = ledger ? buildWebEvidence({ marketDate: input.date, ledger, allow: input.live !== false }) : null;
        return web ? { ...output, web_evidence: web } : output;
      } catch (error) {
        lastError = error;
      }
    }
    const message = lastError instanceof Error ? lastError.message : String(lastError ?? "未知原因");
    // 解析失败与内容不合规要能分开看，不要都写成"执行失败"
    const code = message.includes("不能为空") ? "模型输出不合规" : "模型输出解析失败";
    throw new ApiError(502, "AGENT_OUTPUT_INVALID", `${code}（已定向修正两次）：${message}`);
  };
  return Object.assign(run, { generator: "model" as const });
}
