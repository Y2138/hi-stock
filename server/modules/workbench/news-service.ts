// 盘前消息采集：用冻结的 Agent 版本 + 只读网页工具检索/核验，再通过提交工具落库。
// 只读来源、不留网页正文到库里；采集失败显式失败，不当成"今日无消息"。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { resolveActiveChatModel } from "../../agent/ai/runtime.js";
import { runToolLoop } from "./agent-tool-loop.js";
import { loadBranchWorkflow, loadFrozenWorkflow, taskDataInstruction } from "./task-prompt.js";
import type { NewsEvidenceIndex } from "../market-news/repo.js";

export interface NewsRunInput {
  date: string;
  run_id: string;
  branch_id: string;
  agent: {
    id: string;
    version_id: string;
    version_no: number;
    model_id: string | null;
    prompt_content: string;
    tools: string[];
    model_snapshot: Record<string, unknown> | null;
  };
  /** 关注范围由领域服务在建库时校，这里只给模型看，避免它自己编标的。 */
  targets: string[];
  target_names?: Array<{ code: string; name: string }>;
  gaps: string[];
}

export interface NewsOutcome {
  snapshots: number;
  items: number;
  gaps: string[];
}

export type NewsExecutor = ((input: NewsRunInput) => Promise<NewsOutcome>) & { generator: "model" };

/**
 * 盘前采集的时间窗口：08:45 触发，盘前调整 09:05 就要用这份快照。
 * 结束不靠步数或检索轮数，只靠这个窗口兜底。
 */
export const NEWS_RUN_WINDOW_MS = 20 * 60_000;
/** 窗口末尾留给提交与被拒纠正：到点后只开放提交工具。 */
export const NEWS_CLOSE_RESERVE_MS = 4 * 60_000;

const NEWS_CONTRACT = [
  "只通过 submit_market_news 工具交结论；没有调用该工具就等于没有采集，不要用结束语代替。",
  "每条消息的 source_url 必须是本次运行里 web_search 或 web_fetch 真实取到的地址，不得编造。",
  "来源只接受原始披露或可追溯的专业财经来源；媒体转述与未核来源不能作为结论。",
  "消息必须发表于最近 48 小时内；发布时间未核实的只能标 direction=unknown、impact_level 不为 high。",
  "高影响消息必须先用 web_fetch 核验正文，并把 published_at 写成带时区的完整时间。",
  "关注范围见 targets：每只至多检索一次，已检索无新增可正常记录在 checked_codes 及 summary。",
  // 何时停：不靠步数上限兜底，检索到这些条件就转提交
  "检索条件：同一查询不重复；每只标的通常一次检索就够，只有明确缺证才补一次正文抓取。",
  "停止条件：该查的查过一轮、连续两轮没有新增来源、或工具返回来源不可用，就停止检索去提交。",
  // 如何提交：一次交齐，空结果也要交，但必须写清是哪一类；输出是总结，控制篇幅
  "提交方式：用 submit_market_news 一次交齐 market_bias、summary、checked_codes、items、gaps。"
    + "输出是总结不是转载：每条消息 title 不超过 30 字，summary、facts 各不超过 150 字，impact_note 不超过 80 字；"
    + "同一事件只留一条，通常 5 到 10 条。单条不合格会被系统剔除并记进 gaps，不影响其余条目。",
  "已核查但确实没有可核消息：提交空 items，并在 summary 写明检索结果；来源不可用时在 gaps 标注实际失败范围。",
  "提交被拒时按返回的拒绝码改同一条提交（字段/引用/日期），不要重新检索；空结果不得用来掩盖失败。",
].join("\n");

/** 采集失败的四类说法分开：有没有证据、是否被拒、是否收束、其它技术原因。 */
export function newsFailureMessage(outcome: {
  rejections: Array<{ tool: string; code: string }>;
  search_closed: boolean;
  stopReason: string;
}): string {
  const last = outcome.rejections[outcome.rejections.length - 1];
  if (last) return `提交被拒 ${outcome.rejections.length} 次，最后拒绝码 ${last.code}`;
  if (outcome.search_closed) return "检索已按策略收束，但模型仍未提交";
  return `模型没有调用 submit_market_news（${outcome.stopReason}）`;
}

/**
 * 运行事实 + 本轮要求。withInstructions=false 时只给运行时数据：
 * 任务冻结流程修订已经说明了检索范围与停止条件，代码里不再叠加第二套要求。
 */
export function buildNewsPrompt(input: NewsRunInput, withInstructions = true): string {
  return taskDataInstruction("market_news_preopen") + "\n" + (withInstructions ? NEWS_CONTRACT + "\n" : "") + JSON.stringify({
    date: input.date,
    targets: input.targets,
    target_names: input.target_names ?? [],
    agent: { id: input.agent.id, version_no: input.agent.version_no, tools: input.agent.tools },
    coverage_gaps: input.gaps,
  });
}

// 不设盘前专用的调用时限：原先的 180 秒会把长提交掐断（12-01 的 1550），这里沿用工具循环的通用时限，与复盘同一条路径。
export function createLlmNewsExecutor(pool: pg.Pool, options: { maxSteps?: number } = {}): NewsExecutor {
  const run = async (input: NewsRunInput): Promise<NewsOutcome> => {
    const prompt = (input.agent.prompt_content ?? "").trim();
    if (!prompt) throw new ApiError(409, "PROMPT_MISSING", "盘前消息采集缺少冻结提示词正文");
    const evidence: NewsEvidenceIndex = new Map();
    const newsRuntime = await resolveActiveChatModel(pool, input.agent.model_id);
    // 任务冻结流程修订：本次运行冻结的那一份，缺失时退回运行级流程；两者都没有才只用运行时事实
    const branchWorkflow = await loadBranchWorkflow(pool, { runId: input.run_id, branchId: input.branch_id });
    const workflow = branchWorkflow ?? await loadFrozenWorkflow(pool, input.run_id);
    const outcome = await runToolLoop({
      pool,
      run: {
        run_id: input.run_id, branch_id: input.branch_id, stage: "news",
        tools: input.agent.tools, evidence,
      },
      runtime: newsRuntime,
      systemPrompt: prompt,
      userPrompt: workflow
        ? [workflow.content, buildNewsPrompt(input, false)].join("\n\n")
        : buildNewsPrompt(input),
      modelSnapshot: input.agent.model_snapshot,
      // 不按步数、也不按检索轮数收尾：模型查够自己提交，没查到的关注标的如实进缺口；
      // 连续无新来源或临近时间窗口时，由系统切到只提交。
      maxSteps: options.maxSteps ?? Number.POSITIVE_INFINITY,
      searchPolicy: { staleRoundsToStop: 2 },
      totalTimeoutMs: NEWS_RUN_WINDOW_MS,
      closeReserveMs: NEWS_CLOSE_RESERVE_MS,
      expect: { kind: "single" },
      webDeps: { evidence },
    });
    if (outcome.submissions.length === 0) {
      // 四类结果分开报：有证据没提交 / 提交被拒 / 检索无新增 / 其它技术原因
      throw new ApiError(502, "SUBMISSION_REQUIRED",
        `${newsFailureMessage(outcome)}；完成以已接受的提交为准，不以结束语为准`);
    }
    // 条数与缺口以已接受的回执为准：被剔除的单条不在 item_count 里，原因在 gaps
    const final = outcome.submissions[outcome.submissions.length - 1] as { item_count?: unknown; gaps?: unknown };
    return {
      snapshots: 1,
      items: Number(final.item_count ?? 0),
      gaps: [...new Set((Array.isArray(final.gaps) ? final.gaps : []).map(String))],
    };
  };
  return Object.assign(run, { generator: "model" as const });
}

/** 执行器按配置装配：没有可用模型时显式失败，不回落替身。 */
export function resolveNewsExecutor(pool: pg.Pool): NewsExecutor {
  return createLlmNewsExecutor(pool);
}

/**
 * 调度器认领的盘前消息采集：身份取本次运行快照，关注范围取关注池与自选。
 * 重试会覆盖同一运行的快照（writeMarketNews 按 run_id upsert），不会留半份旧结论。
 */
export async function collectPreopenNews(
  db: pg.Pool,
  input: { runId: string; date: string; executor?: NewsExecutor },
): Promise<NewsOutcome & { date: string; targets: string[] }> {
  const executor = input.executor;
  if (!executor) throw new ApiError(409, "EXECUTOR_REQUIRED", "未配置消息采集执行器，拒绝生成（不会用硬编码结论充数）");
  const { readRunSnapshot, loadFrozenBranch } = await import("../../scheduler/frozen-identity.js");
  const snapshot = await readRunSnapshot(db, input.runId);
  const branch = snapshot.agents[0];
  if (!branch) throw new ApiError(409, "BRANCH_NOT_FROZEN", "本次运行没有冻结分支，拒绝按当前绑定执行");
  const identity = await loadFrozenBranch(db, { runId: input.runId, branchId: branch.branch_id });
  const { marketNewsTargets } = await import("../market-news/repo.js");
  const targets = await marketNewsTargets(db);
  const names = await db.query<{ code: string; name: string }>("SELECT code, name FROM market_instrument WHERE code = ANY($1::text[])", [targets.codes]);
  const outcome = await executor({
    date: snapshot.target_date || input.date,
    run_id: input.runId,
    branch_id: identity.branch_id,
    agent: {
      id: identity.agent_id,
      version_id: identity.agent_version_id,
      version_no: identity.version_no,
      model_id: identity.model_id,
      prompt_content: identity.prompt_content ?? "",
      tools: identity.tools,
      model_snapshot: identity.model_snapshot,
    },
    targets: targets.codes,
    target_names: names.rows,
    gaps: targets.gaps,
  });
  return { ...outcome, date: snapshot.target_date || input.date, targets: targets.codes };
}
