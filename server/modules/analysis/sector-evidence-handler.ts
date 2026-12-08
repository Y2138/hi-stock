// C · 板块复用：工具按需证据协议的板块 Handler。
// 复用同一 Agent 内核与同一发布事务；板块域只提供工具、阶段回执与完成条件。
// 多分支同运行：每支独立证据归属（run+branch）、独立回执、独立失败；一支失败只记本支，
// 运行按真实回执投影 partial；同号重试只回放原证据并续失败支，已完成分支不再读数/调模型/重写回执。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import type { TransactionDb } from "../../db/transaction.js";
import type { KernelMessage } from "../../agent/kernel/loop.js";
import { loadFrozenBranch, readRunSnapshot } from "../../scheduler/frozen-identity.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import {
  runToolLoop, submitToolsFor, type RunToolContext,
} from "../workbench/agent-tool-loop.js";
import {
  listSubmissions, readSectorStagedSelection,
} from "../workbench/submission-service.js";
import { mapWithLimit, sectorBranchParallelism } from "../workbench/sector-analysis.js";
import {
  BOARD_MEMBERS_TOOL, SECTOR_BOARDS_TOOL, readBoardMembersTool, readSectorBoardsTool,
  sectorReadToolSpecs, type SectorReadDeps, type SectorReadRuntime,
} from "./sector-read/tools.js";
import {
  ANALYSIS_EVIDENCE_SCHEMA,
  type AnalysisTaskHandler, type CommitOutcome, type PipelineRunContext,
} from "./types.js";

const SUBMIT_TOOL = "submit_sector_selection";
const SECTOR_READ_TOOLS = new Set([SECTOR_BOARDS_TOOL, BOARD_MEMBERS_TOOL]);
const MAX_STEPS = 8;

interface SectorToolPayload { refs?: unknown; members?: Array<{ ref?: unknown }> }

/** 本轮模型请求里实际出现的板块证据引用；只认该分支自己的读工具结果。 */
function deliveredSectorRefs(messages: readonly KernelMessage[]): Set<string> {
  const refs = new Set<string>();
  for (const message of messages) {
    if (message.role !== "toolResult") continue;
    const toolName = typeof message.toolName === "string" ? message.toolName : "";
    if (!SECTOR_READ_TOOLS.has(toolName)) continue;
    const text = (message.content ?? []).map((part) => part.text ?? "").join("");
    if (!text) continue;
    let payload: SectorToolPayload | null = null;
    try { payload = JSON.parse(text) as SectorToolPayload; } catch { payload = null; }
    if (Array.isArray(payload?.refs)) {
      for (const ref of payload.refs) if (typeof ref === "string" && ref) refs.add(ref);
    }
    for (const member of payload?.members ?? []) {
      if (typeof member?.ref === "string" && member.ref) refs.add(member.ref);
    }
  }
  return refs;
}

function claimedRefs(args: Record<string, unknown>): string[] {
  const out: string[] = [];
  const push = (value: unknown) => { if (typeof value === "string" && value) out.push(value); };
  for (const board of (args.boards as Array<{ evidence_refs?: unknown }> | undefined) ?? []) {
    for (const ref of (board?.evidence_refs as unknown[] | undefined) ?? []) push(ref);
  }
  for (const pick of (args.candidates as Array<{ evidence_refs?: unknown; indicators?: Array<{ evidence_ref?: unknown }> }> | undefined) ?? []) {
    for (const ref of (pick?.evidence_refs as unknown[] | undefined) ?? []) push(ref);
    for (const indicator of pick?.indicators ?? []) push(indicator?.evidence_ref);
  }
  return [...new Set(out)];
}

function sectorPrompt(input: { tradeDate: string; forDate: string; branchId: string; cutoffAt: string }): string {
  return [
    `今天是 ${input.tradeDate}（北京时间）盘后。本次只做板块分析，分支身份 ${input.branchId}。`,
    `结论面向下一开市日 ${input.forDate}，所有证据按本次运行可信截止 ${input.cutoffAt} 取。`,
    "先调用 read_sector_boards 看当日行业/概念概况，再对需要的板块用 read_board_members 看成分。",
    "必须分三步提交：stage=boards 提交入选板块；stage=candidates 分小批提交候选（每批 1–3 只）；stage=complete 显式完成。",
    "候选必须属于本分支入选板块、写明理由、证据引用、指标与介入条件；没有合格候选也要先交空 boards 再 complete 并说明原因。",
    "只能引用本轮工具结果里出现过的证据，不得引用其它分支或未返回的证据；缺数就写缺项，不要补造。",
  ].join("\n");
}

export interface SectorEvidenceHandlerDeps {
  resolveRuntime?: (pool: pg.Pool, modelId: unknown) => Promise<Awaited<ReturnType<typeof resolveActiveChatModel>>>;
  readRunSnapshot?: typeof readRunSnapshot;
  loadFrozenBranch?: typeof loadFrozenBranch;
  runLoop?: typeof runToolLoop;
  submitTools?: typeof submitToolsFor;
  readStaged?: typeof readSectorStagedSelection;
  mapLimit?: typeof mapWithLimit;
  parallelism?: () => number;
  toolDeps?: SectorReadDeps;
}

interface BranchOutcome { branch_id: string; status: "success" | "failed"; error?: string; steps?: number }

/** 分支异常只暴露稳定业务码与安全提示；SQL/传输细节留在后台诊断，不进报告缺项。 */
/** 只在报告缺项里公开这些稳定业务码；文案固定，不转发原始 message。 */
const BRANCH_ERROR_TEXT: Record<string, string> = {
  TOOL_NOT_AUTHORIZED: "该分支的冻结版本没有本次所需的取数/提交能力",
  SUBMIT_TOOL_MISSING: "板块提交工具未装配，分支未执行",
  EVIDENCE_NOT_DELIVERED: "引用了本次模型请求还没拿到的证据，分支未完成",
  EVIDENCE_NOT_RECORDED: "引用的证据不是本分支实际取得并已落账的事实，分支未完成",
  EVIDENCE_NOT_FOUND: "缺少原证据且不允许再取数，分支未完成",
  EVIDENCE_PERSIST_FAILED: "证据落库失败，分支未完成",
  EVIDENCE_READ_FAILED: "原证据读取失败，分支未完成",
  SECTOR_READ_FAILED: "板块数据读取失败，分支未完成",
  BOARD_NOT_AUTHORIZED: "请求的板块不在本次冻结成分范围，未查询",
  BOARD_CODE_REQUIRED: "分支未给出板块代码",
  BRANCH_COMPLETED: "该分支已完成，只能重取相同回执",
  BOARDS_NOT_SUBMITTED: "分支未先提交板块判断",
  BOARD_NOT_SELECTED: "候选所属板块不在本分支入选板块里",
  BOARD_ATTRIBUTION_MISSING: "候选缺少所属板块",
  BOARD_MEMBERSHIP_MISMATCH: "候选不在本次运行冻结的成分名单里",
  SNAPSHOT_MEMBERSHIP_MISSING: "本次运行没有冻结板块成分，无法证明归属",
  CANDIDATE_INCOMPLETE: "候选缺少理由、证据、指标或介入状态",
  TARGET_DATE_MISMATCH: "候选的介入目标日与本次适用日不一致",
  ENTRY_INCOMPLETE: "候选缺少触发或失效条件",
  EMPTY_REASON_INVALID: "空名单与 empty_reason 不一致",
  SECTOR_STAGE_PAYLOAD: "提交只允许本阶段的数据",
  SECTOR_PROTOCOL_MISMATCH: "提交与本运行冻结的板块协议不一致",
  SUBMISSION_CONFLICT: "不能覆盖已接受的板块判断",
  CANDIDATE_ALREADY_RECEIVED: "候选已接收，不能重复补交",
  SECTOR_NO_BRANCH_COMPLETED: "没有任何分支拿到最终完成回执",
  STALE_ATTEMPT: "分支代次已过期，写不进来",
  RUN_NOT_ACTIVE: "运行当前状态不接受新证据",
  RUN_NOT_FOUND: "运行不存在",
};

/**
 * 分支异常只暴露稳定业务码与固定公开文案：不匹配任意大写码、不转发 message。
 * 未知错误统一 AGENT_EXECUTION_FAILED；细节留在后台诊断（沿用既有脱敏）。
 */
export function safeBranchError(error: unknown): string {
  const typed = error && typeof error === "object" ? (error as { code?: unknown }) : null;
  const code = typeof typed?.code === "string" ? typed.code : null;
  if (code && Object.prototype.hasOwnProperty.call(BRANCH_ERROR_TEXT, code)) {
    return `${code}：${BRANCH_ERROR_TEXT[code]}`;
  }
  return "AGENT_EXECUTION_FAILED：分支执行异常";
}

/**
 * 板块证据运行的唯一发布判定与持久入口：正常提交与接管续跑都走这里。
 * 完成与否只看板块服务给出的最终回执；零完成直接拒绝发布，不写可读结果或目录。
 */
async function publishEvidenceBranches(
  client: TransactionDb, ctx: PipelineRunContext, reportedErrors: Map<string, string | undefined>,
  ports: SectorEvidenceHandlerDeps = {},
): Promise<CommitOutcome> {
  const runSnapshot = await (ports.readRunSnapshot ?? readRunSnapshot)(client as never, ctx.runId);
  const branches: Array<{ branch_id: string; status: string; error?: string }> = [];
  for (const branch of runSnapshot.agents) {
    const state = await (ports.readStaged ?? readSectorStagedSelection)(client as never, {
      runId: ctx.runId, branchId: branch.branch_id,
    });
    branches.push(state.completed
      ? { branch_id: branch.branch_id, status: "success" }
      : {
        branch_id: branch.branch_id, status: "failed",
        error: "该分支没有最终完成回执（sector_complete）"
          + (reportedErrors.get(branch.branch_id) ? `；执行报告：${reportedErrors.get(branch.branch_id)}` : ""),
      });
  }
  const failed = branches.filter((branch) => branch.status !== "success");
  if (branches.length > 0 && failed.length === branches.length) {
    throw new ApiError(409, "SECTOR_NO_BRANCH_COMPLETED",
      "没有任何分支拿到最终完成回执，本次不发布板块结果，也不写可读目录");
  }
  const submissions = await listSubmissions(client as never, ctx.runId);
  const gaps = failed.map((branch) => `${branch.branch_id} 失败：${branch.error ?? "未知原因"}`);
  await client.query(
    `INSERT INTO sector_analysis_result (run_id, branches_json, gaps_json)
     VALUES ($1::bigint, $2::jsonb, $3::jsonb)
     ON CONFLICT (run_id) DO UPDATE SET
       branches_json = EXCLUDED.branches_json, gaps_json = EXCLUDED.gaps_json`,
    [ctx.runId, JSON.stringify({ branches, submissions: submissions.length }), JSON.stringify(gaps)],
  );
  return {
    outcome: failed.length === 0 ? "complete" : "partial",
    headline: { branches: branches.length, failed: failed.length },
    gaps,
  };
}

export function createSectorEvidenceHandler(
  pool: pg.Pool, deps: SectorEvidenceHandlerDeps = {},
): AnalysisTaskHandler {
  return {
    domain: "sector",
    protocol: ANALYSIS_EVIDENCE_SCHEMA,
    // 本切片只支持盘后手动、零副作用；盘中与自动调度仍走旧 v1。
    supportsPhase: (phase) => phase === "postclose",

    async acquire() { throw new ApiError(409, "EVIDENCE_MODE_NO_ACQUIRE", "工具按需运行不预取全量事实"); },
    async process() { throw new ApiError(409, "EVIDENCE_MODE_NO_PROCESS", "工具按需运行不预加工全量事实"); },
    async assemble() { throw new ApiError(409, "EVIDENCE_MODE_NO_ASSEMBLE", "工具按需运行不组装冻结事实包"); },
    async execute() { throw new ApiError(409, "EVIDENCE_MODE_NO_EXECUTE", "请走 executeEvidence"); },

    async executeEvidence(ctx: PipelineRunContext): Promise<unknown> {
      if (ctx.sessionPhase !== "postclose") {
        throw new ApiError(409, "PHASE_NOT_SUPPORTED", "板块证据协议只支持盘后运行");
      }
      if (ctx.sideEffectPolicy !== "none") {
        throw new ApiError(409, "SIDE_EFFECT_NOT_ALLOWED", "板块证据协议只接受零副作用运行");
      }
      const snapshots = deps.readRunSnapshot ?? readRunSnapshot;
      const branchesOf = deps.loadFrozenBranch ?? loadFrozenBranch;
      const runSnapshot = await snapshots(pool, ctx.runId);
      if (runSnapshot.agents.length < 2) {
        throw new ApiError(409, "SECTOR_BRANCHES_MISSING", "本次运行没有两个以上冻结分支，拒绝假的多分支结果");
      }
      const membership = (runSnapshot.board_members ?? {}) as Record<string, string[]>;
      if (Object.keys(membership).length === 0) {
        throw new ApiError(409, "SNAPSHOT_MEMBERSHIP_MISSING",
          "本次运行没有冻结板块成分：板块结论无法证明归属，请重新入队，不用当前目录补证");
      }
      const authorizedBoards = new Set(Object.keys(membership));
      const cutoffAt = String(runSnapshot.cutoff_at ?? ctx.analysisAt.toISOString());
      const readStaged = deps.readStaged ?? readSectorStagedSelection;
      const outcomes = new Map<string, BranchOutcome>();
      const pending: Array<{ branch_id: string }> = [];

      // 先判完成再决定要不要调模型：已完成分支在重试时不再读数、不再调模型、不重写回执。
      for (const branch of runSnapshot.agents) {
        const staged = await readStaged(pool, { runId: ctx.runId, branchId: branch.branch_id });
        if (staged.completed) {
          outcomes.set(branch.branch_id, { branch_id: branch.branch_id, status: "success" });
          continue;
        }
        pending.push({ branch_id: branch.branch_id });
        outcomes.set(branch.branch_id, { branch_id: branch.branch_id, status: "failed", error: "未执行" });
      }

      const runLoop = deps.runLoop ?? runToolLoop;
      const submitTools = deps.submitTools ?? submitToolsFor;
      const mapLimit = deps.mapLimit ?? mapWithLimit;
      const parallelism = Math.max(1, (deps.parallelism ?? sectorBranchParallelism)());

      await mapLimit(pending, parallelism, async (branch) => {
        try {
          const identity = await branchesOf(pool, { runId: ctx.runId, branchId: branch.branch_id });
          const granted = new Set(identity.tools ?? []);
          if (!granted.has("board")) {
            throw new ApiError(403, "TOOL_NOT_AUTHORIZED", "该冻结版本未授权板块取数能力");
          }
          if (!granted.has(SUBMIT_TOOL)) {
            throw new ApiError(403, "TOOL_NOT_AUTHORIZED", "该冻结版本未授权板块提交能力");
          }
          const runtime = await (deps.resolveRuntime ?? resolveActiveChatModel)(pool, identity.model_id);
          const runtime0: SectorReadRuntime = {
            pool, runId: ctx.runId, branchId: branch.branch_id, attempt: ctx.attempt,
            scopeKey: `sector:${ctx.tradeDate}`,
            mode: ctx.evidenceReplayOnly === true ? "replay_only" : "first",
            anchorAt: `${ctx.tradeDate}T15:00:00+08:00`,
            cutoffAt,
            tradeDate: ctx.tradeDate,
            authorizedBoards,
          };
          const readSpecs = sectorReadToolSpecs() as never[];
          const runCtx: RunToolContext = {
            run_id: ctx.runId, branch_id: branch.branch_id, stage: "sector",
            attempt: ctx.attempt, tools: identity.tools, frozen_submission_branch: true,
          };
          const submit = submitTools(pool, runCtx, {}, undefined, undefined);
          const submitSpecs = submit.specs.filter((spec) => spec.name === SUBMIT_TOOL);
          const submitHandler = submit.handlers[SUBMIT_TOOL];
          if (!submitSpecs.length || !submitHandler) {
            throw new ApiError(409, "SUBMIT_TOOL_MISSING", "板块提交工具未装配，拒绝执行");
          }
          let visibleRefs = new Set<string>();
          const guardSubmit = async (args: Record<string, unknown>) => {
            const refs = claimedRefs(args);
            const unseen = refs.filter((ref) => !visibleRefs.has(ref));
            if (unseen.length > 0) {
              throw new ApiError(400, "EVIDENCE_NOT_DELIVERED",
                `这些证据还没有进入本分支的模型上下文：${unseen.join("、")}；只能引用上一轮工具结果里的 ref`);
            }
            return submitHandler(args);
          };
          const loop = await runLoop({
            pool, run: runCtx, runtime,
            systemPrompt: identity.prompt_content ?? "",
            userPrompt: sectorPrompt({
              tradeDate: ctx.tradeDate, forDate: ctx.forDate,
              branchId: branch.branch_id, cutoffAt,
            }),
            modelSnapshot: identity.model_snapshot,
            maxSteps: MAX_STEPS,
            expect: { kind: "sector" },
            specs: [...readSpecs, ...submitSpecs] as never,
            handlers: {
              [SECTOR_BOARDS_TOOL]: async (args: Record<string, unknown>) =>
                readSectorBoardsTool(runtime0, deps.toolDeps ?? {}, args),
              [BOARD_MEMBERS_TOOL]: async (args: Record<string, unknown>) =>
                readBoardMembersTool(runtime0, deps.toolDeps ?? {}, args),
              [SUBMIT_TOOL]: guardSubmit,
            } as never,
            onRound: ({ step, messages }) => {
              // 每轮按“本次请求真正包含的消息”重算可见证据；同轮刚取到但未回喂的不算。
              visibleRefs = deliveredSectorRefs(messages);
              return step === 1 ? { tools: readSpecs as never } : undefined;
            },
            diagnostics: {
              data_mode: "tool_evidence", branch_id: branch.branch_id,
              trade_date: ctx.tradeDate, mode: runtime0.mode,
            },
          });
          outcomes.set(branch.branch_id, {
            branch_id: branch.branch_id, status: "success", steps: loop.steps,
          });
        } catch (error) {
          // 单支失败只记本支；其它分支与已完成回执保持原样。
          outcomes.set(branch.branch_id, {
            branch_id: branch.branch_id, status: "failed", error: safeBranchError(error),
          });
        }
      });

      // 分支是否真的完成，只看库里最终回执，不信循环自报。
      const final: BranchOutcome[] = [];
      for (const branch of runSnapshot.agents) {
        const staged = await readStaged(pool, { runId: ctx.runId, branchId: branch.branch_id });
        const self = outcomes.get(branch.branch_id);
        if (staged.completed) {
          final.push({ branch_id: branch.branch_id, status: "success", steps: self?.steps });
        } else {
          final.push({
            branch_id: branch.branch_id, status: "failed",
            error: self?.error ?? "该分支没有最终完成回执（sector_complete）",
          });
        }
      }
      return { branches: final, generator: "model" };
    },

    async commit(client: TransactionDb, result: unknown, ctx: PipelineRunContext): Promise<CommitOutcome> {
      const reported = (result as { branches?: BranchOutcome[] } | null)?.branches ?? [];
      const errors = new Map(reported.map((item) => [item.branch_id, item.error]));
      return publishEvidenceBranches(client, ctx, errors, deps);
    },

    async resumeCommit(client: TransactionDb, ctx: PipelineRunContext): Promise<CommitOutcome> {
      // 接管只复核已落回执并补写正文与目录，不重新调模型、不重新取数。
      return publishEvidenceBranches(client, ctx, new Map(), deps);
    },
  };
}
