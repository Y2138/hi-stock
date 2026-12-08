// 运行快照：创建 job_run 时一次冻结本次要用的配置与身份，之后改配置不影响已排队/已运行的分支。
// 只写非密钥信息：任务配置、Agent 版本、提示词版本号与摘要、模型标识、工具清单、事实截止。
import type pg from "pg";
import { findJobByCode } from "./repo.js";
import { findScheduledTask } from "./task-catalog.js";
import { resolveRunAgents } from "./task-agents.js";
import crypto from "node:crypto";
import { mainAgentStatus } from "../modules/agents/service.js";
import { effectiveTaskPromptRevision } from "../modules/agents/task-prompt-service.js";
import type { Db } from "./types.js";

export const RUN_SNAPSHOT_SCHEMA = "run_snapshot.v1";

export interface RunSnapshot {
  schema: typeof RUN_SNAPSHOT_SCHEMA;
  sector_submission_protocol?: "staged.v1";
  created_at: string;
  task: {
    code: string;
    name: string;
    job_type: string;
    /** 绑定来源：任务的 config 版本（updated_at），用于证明改配置不会回头改这次运行。 */
    config_version: string | null;
    execution_scope: string | null;
  };
  agents: Array<{
    branch_id: string;
    agent_id: string;
    agent_version_id: string;
    version_no: number;
    model_id: string | null;
    /** 提示词版本号与摘要；正文不写入运行记录。 */
    prompt_sha256: string | null;
    tools: string[];
  }>;
  /**
   * 任务工作流版本：来自 job_definition.prompt_id 的当前修订，
   * 入队时冻结编号与摘要；正文按 revision_id 回读，正文不进快照。
   */
  workflow: {
    prompt_id: string | null;
    revision_id: string | null;
    revision_no: number | null;
    sha256: string | null;
  };
  /** 本次运行用途：入队时固化（normal/simulation）；旧运行没有这个字段按 unknown 处理。 */
  purpose?: "normal" | "simulation";
  /** 显式重跑：产物另存一版，不覆盖当天唯一正式版。 */
  rerun?: boolean;
  /** 补跑来源运行号。 */
  backfill_of?: string;
  /** 本次运行是否为模拟用途：入队时从任务配置固化，不读进程全局环境。 */
  simulation: boolean;
  /** 大盘任务额外记录当次的主 Agent 身份，便于回读“谁分析的”。 */
  main_agent: { id: string; name: string } | null;
  facts: {
    /** 事实冻结时刻：只在"就绪+无回执"时写一次，之后补跑沿用。 */
    frozen_at?: string;
    target_date: string;
    /** 事实截止时点：盘前任务用开盘前截止，收盘后任务用 15:10。 */
    cutoff_at: string;
    /** 冻结的证据引用：必须是这里的成员，不接受按日期/编号上界放行的任意引用。 */
    refs: string[];
    /** 每条证据的可得时点，用来证明“本次冻结时刻之前就已经有这个版本”。 */
    ref_times: Record<string, string>;
    /** 目标日的下一开市日：板块介入结论按它落，不按分析当日。 */
    for_date: string | null;
    /** 入队时冻结的板块成分：board_code → member codes（按目标日在效）。 */
    board_members?: Record<string, string[]>;
  };
  /** 本次允许调用的工具（任务与 Agent 授权的交集；数据任务为空）。 */
  tool_grant: string[];
}

/** 构造快照：读库但不写库，失败向上抛，不静默生成不完整快照。 */
export async function buildRunSnapshot(
  db: Db,
  input: {
    code: string; targetDate: string; now?: Date;
    /**
     * 是否预取并冻结行情/消息引用。工具按需证据协议传 false：
     * 只冻结身份、提示词、工具授权、交易日历与可信截止，不扫描行情与消息表。
     */
    prefetchFacts?: boolean;
  },
): Promise<RunSnapshot> {
  const def = await findJobByCode(db, input.code);
  if (!def) throw new Error(`任务 ${input.code} 没有定义，无法生成运行快照`);
  const spec = findScheduledTask(input.code);
  const agents = def.job_type === "analysis" ? await resolveRunAgents(db, input.code) : [];
  const main = def.job_type === "analysis" ? await mainAgentStatus(db as pg.Pool) : null;
  // 分支工具：先按阶段允许集收紧，再与 Agent 自身授权求交；不用并集做授权
  // 盘前消息采集单独一套工具：只读网页工具 + 消息提交，不混用大盘结论提交
  const stageKey = spec?.code === "market_news_preopen" ? "news"
    : spec?.category === "market" ? "market" : "sector";
  const stageTools = STAGE_TOOLS[stageKey] ?? [];

  const workflow = (await db.query<{
    prompt_id: string | null; revision_id: string | null; revision_no: number | null; sha256: string | null;
  }>(
    `SELECT p.id::text AS prompt_id, r.id::text AS revision_id, r.revision_no, r.sha256
       FROM job_definition d
       LEFT JOIN job_prompt p ON p.id = d.prompt_id
       LEFT JOIN job_prompt_revision r ON r.id = p.current_revision_id AND r.prompt_id = p.id
      WHERE d.code = $1`, [input.code])).rows[0];

  return {
    schema: RUN_SNAPSHOT_SCHEMA,
    ...(input.code === "workbench_sector_analysis" ? { sector_submission_protocol: "staged.v1" as const } : {}),
    created_at: (input.now ?? new Date()).toISOString(),
    task: {
      code: def.code,
      name: def.name,
      job_type: def.job_type,
      config_version: def.updated_at ?? null,
      execution_scope: spec ? spec.category : null,
    },
    agents: await Promise.all(agents.map(async (agent) => {
      const version = await db.query<{ content: string | null; tools: unknown }>(
        `SELECT r.content, v.tools FROM agent_version v
           LEFT JOIN job_prompt_revision r ON r.id = v.prompt_revision_id
          WHERE v.id = $1::bigint`,
        [agent.version_id],
      );
      const content = version.rows[0]?.content ?? null;
      const owned = Array.isArray(version.rows[0]?.tools)
        ? (version.rows[0]!.tools as unknown[]).map(String) : agent.tools;
      // 每分支冻结自己的任务流程修订：改绑或改覆盖只影响之后入队的运行。
      const perAgentWorkflow = await effectiveTaskPromptRevision(db, {
        agentId: agent.agent_id, taskCode: def.code,
      });
      return {
        // 分支键：大盘按指数代码分支出结论，但执行身份是主 Agent；板块按 Agent 分支
        branch_id: spec?.category === "market" ? `agent:${agent.agent_id}` : `agent:${agent.agent_id}`,
        agent_id: agent.agent_id,
        agent_version_id: agent.version_id,
        version_no: agent.version_no,
        model_id: agent.model_id,
        prompt_sha256: content === null ? null : crypto.createHash("sha256").update(content).digest("hex"),
        workflow_revision_id: perAgentWorkflow?.revision_id ?? workflow?.revision_id ?? null,
        workflow_sha256: perAgentWorkflow?.sha256 ?? workflow?.sha256 ?? null,
        workflow_source: perAgentWorkflow ? "agent" : (workflow?.revision_id ? "inherit" : null),
        tools: owned.filter((tool) => stageTools.includes(tool)),
      };
    })),
    simulation: (def.config as { simulation?: unknown } | null)?.simulation === true,
    workflow: {
      prompt_id: workflow?.prompt_id ?? null,
      revision_id: workflow?.revision_id ?? null,
      revision_no: workflow?.revision_no ?? null,
      sha256: workflow?.sha256 ?? null,
    },
    main_agent: main?.agent ? { id: main.agent.id, name: main.agent.name } : null,
    facts: {
      target_date: input.targetDate,
      // 截止按任务阶段算：盘前任务只能用开盘前可得的证据，收盘后任务才用 15:10
      cutoff_at: cutoffForStage(spec?.category, spec?.code, input.targetDate),
      // 冻结当时的证据引用：重试时新到的消息/行情不得混入。
      // 工具按需证据协议不预冻结引用：证据由模型经受限工具按需取得并单独落账，
      // 这里只留交易日历（适用日），不扫描行情/消息表。
      ...(input.prefetchFacts === false
        ? { refs: [], ref_times: {}, for_date: await nextOpenTradeDate(db, input.targetDate) }
        : await collectFacts(db, {
          targetDate: input.targetDate,
          cutoffAt: cutoffForStage(spec?.category, spec?.code, input.targetDate, input.now),
          preopen: spec?.code === "market_preopen_adjust",
        })),
      // 板块成分是目录身份，不是行情/消息：两种协议都在入队时冻结，
      // 否则工具按需运行无法证明候选归属（发布契约仍按冻结名单校验，不用当前目录补证）。
      ...(spec?.category === "sector"
        ? { board_members: await collectBoardMembers(db, input.targetDate) }
        : {}),
    },
    // 展示用并集；授权按分支各自走 assertBranchTool
    tool_grant: [...new Set(agents.flatMap((agent) => agent.tools))],
  };
}


/** 阶段允许的工具：大盘结论与板块选择各自独立，事实查询工具共享。 */
export const STAGE_TOOLS: Record<"market" | "sector" | "news", readonly string[]> = {
  market: ["market", "indicator", "memory", "submit_market_commentary", "submit_market_conclusion", "web_search", "web_fetch"],
  sector: ["market", "indicator", "board", "financial", "valuation", "memory", "submit_sector_selection", "web_search", "web_fetch"],
  news: ["web_search", "web_fetch", "submit_market_news"],
};

/** 盘前任务用开盘前截止（09:20），其余按本次冻结时刻；口径按任务阶段，不统一。 */
export function cutoffForStage(
  category: string | undefined,
  code: string | undefined,
  targetDate: string,
  now: Date = new Date(),
): string {
  if (category === "market" && code === "market_preopen_adjust") {
    // 盘前证据截止 = min(本次冻结时刻, 09:30)；09:20 只是计划时间，不是准入边界
    const hard = new Date(`${targetDate}T09:30:00+08:00`);
    return (now < hard ? now : hard).toISOString();
  }
  const afterClose = new Date(`${targetDate}T15:10:00+08:00`);
  const closeCutoff = afterClose.toISOString();
  if (category === "news") return closeCutoff;
  // 收盘后的复盘/预期/板块按本次实际冻结时刻取证据（不早于 15:10）。
  // 固定 15:10 会把 17:15 日更写入的当日日线（fetched_at 更晚）整体排除，收盘后任务永远拿不到当日收盘事实。
  return now > afterClose ? now.toISOString() : closeCutoff;
}

/**
 * 冻结板块成分归属：入队那一刻按目标日的在效成分抓一次。
 * 之后补录/更正历史成分只影响新运行，旧运行重试仍按这份快照判定。
 */
async function collectBoardMembers(db: Db, targetDate: string): Promise<Record<string, string[]>> {
  const { rows } = await db.query<{ board_code: string; code: string }>(
    `SELECT bi.code AS board_code, mi.code AS code
       FROM market_board_membership mem
       JOIN market_board b ON b.instrument_id = mem.board_instrument_id AND b.active
       JOIN market_instrument bi ON bi.id = mem.board_instrument_id
       JOIN market_instrument mi ON mi.id = mem.member_instrument_id
      WHERE mem.effective_from <= $1::date
        AND (mem.effective_to IS NULL OR mem.effective_to > $1::date)
      ORDER BY bi.code, mi.code`,
    [targetDate],
  );
  const out: Record<string, string[]> = {};
  for (const row of rows) {
    (out[row.board_code] ??= []).push(row.code);
  }
  // 概念走独立成分快照：按入队时点取最近一次已入库快照，与行业名单一起冻结，
  // 否则概念分支的提交会因为「不在冻结名单里」被拒。
  const concepts = await db.query<{ board_code: string; code: string }>(
    `SELECT i.code AS board_code, mi.code AS code
       FROM market_concept c
       JOIN market_instrument i ON i.id = c.instrument_id
       JOIN LATERAL (
         SELECT s.id FROM market_concept_snapshot s
          WHERE s.concept_id = c.id AND s.available_at <= now()
          ORDER BY s.available_at DESC, s.id DESC LIMIT 1
       ) latest ON true
       JOIN market_concept_snapshot_member mem ON mem.snapshot_id = latest.id
       JOIN market_instrument mi ON mi.id = mem.member_instrument_id
      WHERE c.status = 'active'
      ORDER BY i.code, mi.code`,
  );
  for (const row of concepts.rows) {
    (out[row.board_code] ??= []).push(row.code);
  }
  return out;
}

/** 冻结证据与下一开市日：证据带可得时点，日线按交易日历取，盘前不含目标日收盘数据。 */
async function collectFacts(
  db: Db,
  input: { targetDate: string; cutoffAt: string; preopen: boolean },
): Promise<{ refs: string[]; ref_times: Record<string, string>; for_date: string | null }> {
  const refTimes: Record<string, string> = {};
  const refs: string[] = [];
  const add = (ref: string, at: string | null) => {
    if (!at || at > input.cutoffAt) return;
    if (!refs.includes(ref)) { refs.push(ref); refTimes[ref] = at; }
  };

  // 日线：盘前不能用目标日收盘，只能到上一开市日
  const barCutoffDate = input.preopen
    ? (await db.query<{ d: string | null }>(
      "SELECT max(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date < $1::date",
      [input.targetDate],
    )).rows[0]?.d ?? null
    : input.targetDate;
  if (barCutoffDate) {
    const bars = await db.query<{ code: string; d: string; at: string }>(
      `SELECT i.code, b.bar_date::text AS d, to_char(b.fetched_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') AS at
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.freq = 'day' AND b.bar_date <= $1::date AND b.bar_date >= ($1::date - interval '7 days')
          AND i.code IN ('000001.SH','000300.SH','000852.SH','000016.SH','000688.SH','399006.SZ')`,
      [barCutoffDate],
    );
    for (const row of bars.rows) add(`market_bar:${row.code}:${row.d}`, row.at);
  }

  const news = await db.query<{ id: string; at: string }>(
    `SELECT id::text, to_char(COALESCE(published_at, fetched_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') AS at
       FROM market_news_item
      WHERE COALESCE(published_at, fetched_at) <= $1::timestamptz
      ORDER BY id DESC LIMIT 200`,
    [input.cutoffAt],
  );
  for (const row of news.rows) add(`news:${row.id}`, row.at);

  const next = await db.query<{ d: string | null }>(
    "SELECT min(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date > $1::date",
    [input.targetDate],
  );
  return { refs, ref_times: refTimes, for_date: next.rows[0]?.d ?? null };
}

/** 目标日的下一开市日：入队/冻结与预取事实共用同一口径。 */
async function nextOpenTradeDate(db: Db, targetDate: string): Promise<string | null> {
  const next = await db.query<{ d: string | null }>(
    "SELECT min(trade_date)::text AS d FROM market_trading_day WHERE is_open AND trade_date > $1::date",
    [targetDate],
  );
  return next.rows[0]?.d ?? null;
}


/**
 * 只重冻 facts：行情就绪后、首次调用模型前用一次。
 * 身份、流程版本、运行用途与冻结成分保持入队那一刻的取值，不在这里被改写。
 */
export async function refreshRunFacts(
  db: Db,
  input: { runId: string; code: string; targetDate: string; now?: Date },
): Promise<boolean> {
  const fresh = await buildRunSnapshot(db, {
    code: input.code, targetDate: input.targetDate, now: input.now,
  });
  // 记下冻结时刻：事实只冻一次，之后补跑沿用这份证据，不再混入新数据。
  const facts = { ...fresh.facts, frozen_at: (input.now ?? new Date()).toISOString() };
  const updated = await db.query(
    `UPDATE job_run
        SET run_snapshot = jsonb_set(run_snapshot, '{facts}', $2::jsonb, true)
      WHERE id = $1::bigint AND status IN ('queued', 'running')
        AND run_snapshot->'facts'->>'frozen_at' IS NULL
      RETURNING id`,
    [input.runId, JSON.stringify(facts)],
  );
  return (updated.rowCount ?? 0) > 0;
}

/**
 * 何时允许冻结事实：只有"已确认就绪""本轮还没有任何回执""事实还没冻过"三个条件同时成立才冻。
 * 首次请求异常但 0 回执时 facts 已经冻住，补跑按原证据走，不会换数据。
 */
export function shouldFreezeFacts(input: { ready: boolean; hasReceipts: boolean; alreadyFrozen?: boolean }): boolean {
  return input.ready && !input.hasReceipts && input.alreadyFrozen !== true;
}

/** 本次运行的事实是否已经冻结过。 */
export async function factsFrozenAt(db: Db, runId: string): Promise<string | null> {
  const { rows } = await db.query<{ at: string | null }>(
    "SELECT run_snapshot->'facts'->>'frozen_at' AS at FROM job_run WHERE id = $1::bigint", [runId]);
  return rows[0]?.at ?? null;
}
