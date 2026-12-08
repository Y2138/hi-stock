// 任务目录：新调度「可配置任务」的唯一来源。
//
// 只有这里登记为 scheduled 的任务才会进任务清单、才允许被新调度领取；
// 旧系统的 job_definition 行（含仍启用的旧任务）保留作历史归档，不再靠白名单把它们拉起来。
// manual 一类的产物是业务页手动发起的运行，不是日常调度，不进清单。
import type pg from "pg";
import { inServiceTransaction } from "../db/transaction.js";
import { assertWorkbenchWriteAllowed } from "../modules/workbench/write-guard.js";
import type { DatasourcePipeline } from "./types.js";

export type TaskStage = "scheduled" | "manual";

/** 页面分组：数据 / 大盘 / 板块 / 运维。 */
export type TaskCategory = "data" | "market" | "sector" | "ops";

/**
 * 依赖的就绪口径：
 * - same_day：上游必须在本目标日成功（当日行情、当日结论）；
 * - latest：上游只要最近一次成功仍在有效期内即可（周更成分、目录快照），不要求同日。
 */
export interface TaskDependency {
  code: string;
  /**
   * 就绪口径：
   * - same_day：上游必须在本次目标日成功；
   * - latest：上游最近一次成功在有效期内即可（周更快照、目录），不要求同日；
   * - previous_official：按 target_date 取「上一开市日的正式产物」，跨长休市仍有效；
   * - same_target_optional：同日可选产物（当日盘前版），缺失只记缺口，不阻断。
   */
  mode: "same_day" | "latest" | "previous_official" | "same_target_optional" | "market_facts";
  /** latest 模式的有效期（天）：超过就按未就绪处理。 */
  max_age_days?: number;
  /** 缺失是否阻断本任务：默认阻断；可选产物与首日缺口不阻断。 */
  blocking?: boolean;
}

/** 依赖评估结果：ready 才放行；blocking=false 的缺口只记入复盘/产物说明。 */
export interface DependencyEvaluation {
  ready: boolean;
  blocking: boolean;
  /** 缺口说明，直接给运维看。 */
  reason: string;
}

export interface UpstreamSuccess {
  enabled: boolean;
  /** 最近一次成功的目标日；没有成功记录时为 null。 */
  last_success_date: string | null;
  /** 是否在本次目标日成功过。 */
  success_on_target: boolean;
  /** 严格早于本次目标日的最近一次成功目标日（上一开市日口径）。 */
  previous_success_date: string | null;
}

/**
 * 纯函数：按口径判断依赖是否就绪。不查库，便于单测覆盖边界
 * （09:20–09:30 留裕度、跨长休市取上一正式产物、首日无历史、可选盘前版缺失）。
 */
export function evaluateDependency(
  dep: TaskDependency,
  upstream: UpstreamSuccess,
  targetDate: string,
): DependencyEvaluation {
  const blocking = dep.blocking !== false;
  if (!upstream.enabled) {
    return { ready: false, blocking, reason: "上游任务未启用" };
  }
  switch (dep.mode) {
    case "same_day":
      return upstream.success_on_target
        ? { ready: true, blocking, reason: `目标日 ${targetDate} 已成功` }
        : {
          ready: false, blocking,
          reason: upstream.last_success_date
            ? `目标日 ${targetDate} 还没有成功（最近 ${upstream.last_success_date}）`
            : "上游还没有成功运行",
        };
    case "previous_official": {
      // 按业务键取「上一开市日的正式产物」：只看严格早于本次目标日的记录，跨长休市仍有效
      const previous = upstream.previous_success_date;
      if (!previous) {
        return {
          ready: false, blocking,
          reason: "没有更早的正式产物（首日/新接入）：复盘按缺项标注，不编造历史",
        };
      }
      return { ready: true, blocking, reason: `上一正式产物 ${previous} 可用（跨长休市仍有效）` };
    }
    case "same_target_optional":
      return upstream.success_on_target
        ? { ready: true, blocking, reason: "同日产物已就绪" }
        : { ready: false, blocking, reason: "同日可选产物缺失：按缺口记录，不阻断" };
    case "market_facts":
      return { ready: false, blocking, reason: `需核对 ${targetDate} 已入库的行情` };
    case "latest": {
      const maxAge = dep.max_age_days ?? 7;
      const last = upstream.last_success_date;
      if (!last) return { ready: false, blocking, reason: "上游还没有成功运行" };
      const days = Math.floor(
        (Date.parse(`${targetDate}T00:00:00Z`) - Date.parse(`${last}T00:00:00Z`)) / 86_400_000,
      );
      return days <= maxAge && days >= 0
        ? { ready: true, blocking, reason: `最近成功 ${last}（${maxAge} 天内）` }
        : { ready: false, blocking, reason: `最近成功 ${last}（超过 ${maxAge} 天）` };
    }
    default:
      return { ready: false, blocking, reason: "未知依赖口径" };
  }
}

export interface ScheduledTaskSpec {
  /** 新任务编码；与旧系统 code 不同，避免把旧定义直接拉起来。 */
  code: string;
  /** 业务中文名，清单只显示这个名字。 */
  name: string;
  group: "data" | "agent" | "ops";
  /** 页面上的业务分类，用于把大盘四段、板块等分组展示。 */
  category: TaskCategory;
  /** 库里只允许 datasource / agent_flow / analysis / worker；运维类用 worker 承载。 */
  job_type: "datasource" | "analysis" | "worker";
  /** 默认执行时点（北京时间，5 段 cron）；沿用原库计划。 */
  cron: string;
  trading_day_only: boolean;
  pipeline?: DatasourcePipeline;
  /** 旧系统对应 code，只作对照与迁移说明，不参与调度。 */
  legacy_code: string | null;
  /** 依赖的上游任务：按 same_day / latest 判就绪，不假装可以跑。 */
  depends_on: TaskDependency[];
  /** 运行前需要的写入/备份能力（如 collect、export）；空表示不需要额外授权。 */
  requires?: string[];
  /** 硬边界：超过即按错过窗口处理，不再写正式版（盘前为 09:30，开盘后不可写）。 */
  deadline?: string;
  /** 期望完成点：计划留裕度用，不是失败判定（如消息采集 09:20）。 */
  expected_by?: string;
  /** 失败后的拥塞提示：上游一次没成功时，这里说明不会因此永久卡死。 */
  congestion_note?: string;
  /** 任务做什么、产物是什么，给详情抽屉用。 */
  purpose: string;
  /** 执行器是否已接入；未接入的任务登记为停用并标注，避免启用后空跑。 */
  executor: "ready" | "pending";
  /** 执行器可按目标日重建事实。其余任务使用当前数据或当前对象。 */
  historical_run?: boolean;
  /** 原库启用意图；pending 执行器的任务一律以停用登记。 */
  legacy_enabled: boolean;
}

export const SCHEDULED_TASKS: readonly ScheduledTaskSpec[] = [
  // ---------- 数据采集：沿用原库计划，范围是股票、板块、八个核心指数 ----------
  {
    code: "data_market_catalog",
    name: "标的、板块目录与交易日历",
    group: "data", category: "data", job_type: "datasource",
    cron: "10 7 * * 1-5", trading_day_only: true,
    pipeline: "market_catalog_sync",
    legacy_code: "market_catalog_sync", legacy_enabled: true,
    depends_on: [],
    purpose: "同步股票/指数/板块目录、行业与概念清单、交易日历；上游部分失败时保留上一份有效目录。",
    executor: "ready",
  },
  {
    code: "data_board_membership",
    name: "板块成分（行业与概念）",
    group: "data", category: "data", job_type: "datasource",
    cron: "30 7 * * 1", trading_day_only: true,
    pipeline: "board_membership_sync",
    legacy_code: "board_membership_sync", legacy_enabled: true,
    // 周更：只要求最近一次目录同步仍在有效期内，不要求同日
    depends_on: [{ code: "data_market_catalog", mode: "latest", max_age_days: 10 }],
    purpose: "按有效时点同步行业成分，概念按独立数据链补成分与指数日线水位。",
    executor: "ready",
  },
  {
    code: "workbench_collect_daily",
    name: "股票/指数/板块日线与 30 分钟线",
    group: "data", category: "data", job_type: "datasource",
    cron: "15 17 * * 1-5", trading_day_only: true,
    legacy_code: "daily_data_update", legacy_enabled: true,
    depends_on: [{ code: "data_market_catalog", mode: "latest", max_age_days: 7 }],
    purpose: "收盘后按批量快照写入当日日线，缺口走批量历史文件补写，写 market_bar。",
    executor: "ready",
    historical_run: true,
  },
  {
    code: "data_market_structure",
    name: "市场结构（涨跌停、龙虎榜）",
    group: "data", category: "data", job_type: "datasource",
    cron: "10 17 * * 1-5", trading_day_only: true,
    pipeline: "daily_market_structure",
    legacy_code: "daily_market_structure", legacy_enabled: true,
    // 原计划就在日更之前独立跑；不挂日更依赖，避免 17:10/17:15 排程互锁
    depends_on: [],
    congestion_note: "17:10 早于日更 17:15，两者无依赖：结构数据来自独立数据集，日更晚到不影响本任务执行。",
    purpose: "同步涨跌停、龙虎榜等结构数据集，供板块研判引用，不作为资金净流入。",
    executor: "ready",
    historical_run: true,
  },
  {
    code: "data_futures_daily",
    name: "期货日更（合约、主连、仓单）",
    group: "data", category: "data", job_type: "datasource",
    cron: "10 17,18,20 * * 1-5", trading_day_only: true,
    pipeline: "futures_daily_sync",
    legacy_code: "futures_daily_sync", legacy_enabled: true,
    depends_on: [{ code: "data_market_catalog", mode: "latest", max_age_days: 7 }],
    purpose: "按品种同步真实合约、主连映射、日线与仓单；三轮用于补晚到与失败项。",
    executor: "ready",
    historical_run: true,
  },
  {
    code: "workbench_indicators_refresh",
    name: "行情指标刷新",
    group: "data", category: "data", job_type: "datasource",
    cron: "10 18 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [{ code: "workbench_collect_daily", mode: "market_facts" }],
    purpose: "把当日缺指标的行排队并用真实指标服务重算，写 market_indicator_value。",
    executor: "ready",
    historical_run: true,
  },
  {
    code: "data_full_indicators",
    name: "全市场指标周度重算",
    group: "data", category: "data", job_type: "datasource",
    cron: "30 5 * * 6", trading_day_only: false,
    pipeline: "full_market_indicator_refresh",
    legacy_code: "weekly_full_market_indicators", legacy_enabled: true,
    depends_on: [{ code: "workbench_indicators_refresh", mode: "latest", max_age_days: 10 }],
    purpose: "把全市场日线指标标记为待算，由指标工作器分批重算；入队不等于算完。",
    executor: "ready",
  },
  {
    code: "data_value_candidate",
    name: "价值候选数据（成分、行情、财报、估值）",
    group: "data", category: "data", job_type: "datasource",
    cron: "40 6 * * 6", trading_day_only: false,
    legacy_code: "value_candidate_sync", legacy_enabled: true,
    depends_on: [{ code: "data_market_catalog", mode: "latest", max_age_days: 10 }],
    purpose: "按既有范围同步沪深300等来源成分与行情、财报、估值、公司行动；不生成旧排名与策略打分。",
    executor: "ready",
    requires: ["collect"],
  },
  // ---------- 大盘：盘前采集、盘前调整、盘后复盘、盘后预期四段独立 ----------
  {
    code: "market_news_preopen",
    name: "盘前消息采集",
    group: "agent", category: "market", job_type: "analysis",
    cron: "45 8 * * 1-5", trading_day_only: true,
    legacy_code: "pre_market_news_scan", legacy_enabled: true,
    depends_on: [],
    expected_by: "09:20",
    congestion_note: "09:20 是计划留裕度与消息采集的期望完成点，不是失败判定；消息源故障与正常无可核消息分开记录，正常空结果不阻断盘前。",
    purpose: "开市前用只读网页工具检索并核验公开来源，经消息提交工具落库冻结快照，供盘前调整引用；"
      + "来源必须是本次运行真实抓过的 URL，旧闻与过期消息不落库。执行链已接（web_search/web_fetch + submit_market_news），"
      + "已预留提交步数；是否跑通看最近运行，不用注册代替验收。",
    executor: "ready",
    requires: ["collect"],
  },
  {
    code: "market_preopen_adjust",
    name: "盘前预期调整",
    group: "agent", category: "market", job_type: "analysis",
    cron: "5 9 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [
      // 消息采集失败只记缺口；正常空结果不阻断盘前
      { code: "market_news_preopen", mode: "same_day", blocking: false },
      // 按 target_date 取上一开市日正式预期，跨长休市仍有效；首日缺失只记缺口
      { code: "market_postclose_expectation", mode: "previous_official", blocking: false },
    ],
    expected_by: "09:20",
    deadline: "09:30",
    congestion_note: "硬边界是北京时间 09:30 前完成：09:20–09:30 仍在窗口内、不判错过；开盘后才不可写正式版。首日或缺上一正式预期时按缺口出盘前版，不编造上一版。",
    purpose: "开盘前用盘后预期与已核消息产出盘前版本，固定使用系统主 Agent，写明调整原因。",
    executor: "ready",
  },
  {
    code: "market_postclose_review",
    name: "盘后复盘",
    group: "agent", category: "market", job_type: "analysis",
    cron: "35 17 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [
      { code: "workbench_collect_daily", mode: "market_facts" },
      // 上一开市日的正式产物按 target_date 取，跨春节等长休市仍有效；首日缺失不编造、只标缺项
      { code: "market_postclose_expectation", mode: "previous_official", blocking: false },
      // 当日盘前版按同一 target_date 可选，没跑/缺失按缺口复盘，不借用最近两天的其他盘前版
      { code: "market_preopen_adjust", mode: "same_target_optional", blocking: false },
    ],
    congestion_note: "缺上一正式盘后预期时，只生成非正式盘面复盘；当日盘前版缺失单列缺项。",
    purpose: "对照上一开市日的盘后预期与当日盘前调整复盘全天走势，两版分别引用、缺失明示、不合并。",
    executor: "ready",
    historical_run: true,
  },
  {
    code: "market_postclose_expectation",
    name: "盘后大盘预期",
    group: "agent", category: "market", job_type: "analysis",
    cron: "45 17 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [
      { code: "workbench_collect_daily", mode: "market_facts" },
      // 不挂复盘依赖：避免「没复盘→不出预期→永远没复盘」闭环；复盘缺项在产物里明示
      { code: "market_postclose_review", mode: "same_day", blocking: false },
    ],
    congestion_note: "行情齐备即可产出下一开市日预期；复盘缺失只作缺项标注，不阻断。",
    purpose: "目标日行情就绪后针对下一开市日给出概率预期；缺复盘时照常产出并标注缺项。",
    executor: "ready",
    historical_run: true,
  },

  // ---------- 板块与关注池 / 自选 ----------
  {
    code: "workbench_sector_analysis",
    name: "板块分析与筛选",
    group: "agent", category: "sector", job_type: "analysis",
    cron: "55 17 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [
      { code: "workbench_collect_daily", mode: "market_facts" },
      { code: "market_postclose_expectation", mode: "latest", max_age_days: 2 },
      { code: "data_board_membership", mode: "latest", max_age_days: 10 },
    ],
    purpose: "当日行情与大盘结论、周更成分都就绪后，按所选子 Agent 各出独立结论，合格者入关注池来源。",
    // 调度器已接 runFrozenSectorAnalysis：按运行快照分支执行、只认已接受提交、续跑不重跑成功分支。
    executor: "ready",
    historical_run: true,
  },
  {
    code: "workbench_pool_review",
    name: "系统关注池每日复核",
    group: "agent", category: "sector", job_type: "analysis",
    cron: "20 18 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [],
    purpose: "按目标日行情逐来源复核当前关注；产出智能体优先复核，改版或停用由主智能体接手。",
    executor: "ready",
  },
  {
    code: "workbench_watch_daily",
    name: "自选研究每日复核",
    group: "agent", category: "sector", job_type: "analysis",
    cron: "30 18 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [],
    purpose: "只跑开启每日复核且目标日数据就绪的标的，由其指定智能体出独立研究报告。",
    executor: "ready",
  },

  // ---------- 运维：备份与记忆清理建议，均可配置，不进旧归档 ----------
  {
    code: "ops_private_backup",
    name: "私有备份",
    group: "ops", category: "ops", job_type: "worker",
    cron: "30 2 * * *", trading_day_only: false,
    legacy_code: null, legacy_enabled: false,
    depends_on: [],
    purpose: "按既有频率导出完整私有备份并留校验记录；需要备份开关与 export 能力，失败单独可见，与行情成功与否分开。",
    executor: "ready",
    requires: ["export"],
  },
  {
    code: "workbench_memory_cleanup",
    name: "记忆清理建议",
    group: "ops", category: "ops", job_type: "analysis",
    cron: "40 18 * * 1-5", trading_day_only: true,
    legacy_code: null, legacy_enabled: false,
    depends_on: [],
    purpose: "只生成归档建议与复验提醒，不自动归档；归档需用户确认。",
    executor: "ready",
  },
];

/** 手动发起的产物：留在业务页，不进日常调度清单。记忆清理与备份已进目录，不在此列。 */
export const MANUAL_TASK_CODES = [
  "workbench_attention",
  "workbench_research",
  "workbench_watch_research",
] as const;

/**
 * 旧任务的两种处理，不能混成一张清单：
 * - REPLACED_TASK_CODES：数据采集已被新任务接管，业务仍在用；迁移完成后保留业务、只退役旧定义，
 *   生产库处理前必须先确认新任务已连续跑通，并先导出可校验备份。
 * - CONFIRMED_RETIRED_TASK_CODES：按用户需求指引确认退役的策略/分析/worker 入口，没有业务接管需求。
 */
export const REPLACED_TASK_CODES = [
  "market_catalog_sync", "board_membership_sync", "daily_data_update", "daily_market_structure",
  "futures_daily_sync", "commodity_copper_sync", "commodity_copper_inventory_sync",
  "commodity_copper_macro_sync", "commodity_lithium_warehouse_sync", "value_candidate_sync",
  "weekly_full_market_indicators",
] as const;

export const CONFIRMED_RETIRED_TASK_CODES = [
  // 旧策略/分析入口：按用户需求指引已退役
  "ultra_short_auction_watch", "value_monthly_rank", "cross_strategy_selection", "daily_plan_flow",
  "evening_plan_preview", "first_board_intraday_scan", "limit_up_close_scan",
  "nightly_sector_opportunity_scan", "pre_market_news_scan", "swing_signal_scan",
  "two_year_reversal_scan", "value_anchor_opportunity_scan",
  "copper_inventory_signal_review", "copper_left_launch_signal_scan",
  "lithium_warehouse_signal_review",
  // 旧盘中常驻 worker：新系统不再用 worker 形态跑业务观察
  "position_intraday_watch", "ultra_short_exit_watch", "ultra_short_watch_observe",
  // 旧合并版大盘入口：已拆成四个新任务
  "workbench_market_expectation",
] as const;

/**
 * 新目录里已撤销的专项任务：通用期货日更（data_futures_daily）已覆盖合约、主连与仓单，
 * 铜/锂专项不再单列。这些 code 只用于清掉历史登记行，不再出现在调度目录里。
 */
export const DROPPED_CATALOG_TASK_CODES = [
  "data_copper_contract", "data_copper_inventory", "data_copper_macro", "data_lithium_warehouse",
] as const;

/**
 * 铜/锂专项：期货日更已覆盖合约、主连与仓单，这两类专项不再单独排程。
 * 旧定义里的数据同步与信号分析一并退役（有运行记录的只标退役，不物理删除历史）。
 */
export const COPPER_LITHIUM_TASK_CODES = [
  "commodity_copper_sync", "commodity_copper_inventory_sync", "commodity_copper_macro_sync",
  "commodity_lithium_warehouse_sync",
  "copper_inventory_signal_review", "copper_left_launch_signal_scan", "lithium_warehouse_signal_review",
] as const;

/** 默认只处理确认退役的一类；接管替换类要显式指定 scope。 */
export const RETIRED_TASK_SCOPES = {
  retired: CONFIRMED_RETIRED_TASK_CODES,
  replaced: REPLACED_TASK_CODES,
  dropped: DROPPED_CATALOG_TASK_CODES,
  copper_lithium: COPPER_LITHIUM_TASK_CODES,
  all: [
    ...CONFIRMED_RETIRED_TASK_CODES, ...REPLACED_TASK_CODES,
    ...DROPPED_CATALOG_TASK_CODES, ...COPPER_LITHIUM_TASK_CODES,
  ],
} as const;

export type RetiredTaskScope = keyof typeof RETIRED_TASK_SCOPES;

const BY_CODE = new Map(SCHEDULED_TASKS.map((task) => [task.code, task]));

export function findScheduledTask(code: string): ScheduledTaskSpec | null {
  return BY_CODE.get(code) ?? null;
}

/**
 * 清理退役任务定义：只删显式清单里的 code，返回实际删掉与本来就缺席的。
 * 正式库执行前必须先有可校验备份，并确认没有旧进程还在排队。
 */
export interface RetireResult {
  /** 没有任何运行记录：真删。
   *  有运行记录：只标退役（停用 + config.retired），保留审计与历史可查。 */
  removed: string[];
  retired: string[];
  absent: string[];
}

export async function retireLegacyTasks(
  db: pg.Pool,
  scope: RetiredTaskScope = "retired",
): Promise<RetireResult> {
  await assertWorkbenchWriteAllowed(db, "plan");
  const codes = RETIRED_TASK_SCOPES[scope];
  return inServiceTransaction(db, async (client) => {
    const removed: string[] = [];
    const retired: string[] = [];
    const absent: string[] = [];
    for (const code of codes) {
      const found = await client.query<{ id: string }>(
        "SELECT id::text FROM job_definition WHERE code = $1", [code]);
      const id = found.rows[0]?.id;
      if (!id) { absent.push(code); continue; }
      const runs = await client.query<{ n: string }>(
        "SELECT count(*)::text AS n FROM job_run WHERE job_id = $1::bigint", [id]);
      if (Number(runs.rows[0]?.n ?? 0) === 0) {
        await client.query("DELETE FROM job_definition WHERE id = $1::bigint", [id]);
        removed.push(code);
        continue;
      }
      // 有历史就只退役：任务页不再显示、新调度不领取，但审计与运行记录保留可查
      await client.query(
        `UPDATE job_definition
            SET enabled = false,
                config = COALESCE(config, '{}'::jsonb) || '{"retired": true}'::jsonb,
                updated_at = now()
          WHERE id = $1::bigint`,
        [id],
      );
      retired.push(code);
    }
    return { removed, retired, absent };
  });
}

/** 新调度白名单：只有目录里登记的任务可被领取，旧系统 code 一律不在内。 */
export const SCHEDULED_TASK_CODES: ReadonlySet<string> = new Set(SCHEDULED_TASKS.map((task) => task.code));

/**
 * 幂等登记任务定义：只补缺失行，不改已有 cron/启停（用户配置优先）。
 * 执行器未接入的任务以停用登记，避免启用后空跑。
 */
export async function ensureScheduledTasks(db: pg.Pool): Promise<{ created: string[]; existing: string[] }> {
  await assertWorkbenchWriteAllowed(db, "plan");
  return inServiceTransaction(db, async (client) => {
    const created: string[] = [];
    const existing: string[] = [];
    for (const task of SCHEDULED_TASKS) {
      const config = task.pipeline ? { pipeline: task.pipeline } : {};
      const inserted = await client.query<{ code: string }>(
        `INSERT INTO job_definition (code, name, cron, job_type, config, enabled, trading_day_only)
         VALUES ($1, $2, $3, $4, $5::jsonb, false, $6)
         ON CONFLICT (code) DO NOTHING
         RETURNING code`,
        [task.code, task.name, task.cron, task.job_type, JSON.stringify(config), task.trading_day_only],
      );
      if (inserted.rows[0]) {
        created.push(task.code);
        continue;
      }
      existing.push(task.code);
      // 还没被用户改过的占位定义（旧登记用的是统一 0 18 * * *）按目录口径校正一次；
      // 一旦用户改过 cron、名称、启停或配置，就不再覆盖。
      await client.query(
        `UPDATE job_definition
            SET cron = $2, name = $3, trading_day_only = $4, updated_at = now()
          WHERE code = $1 AND cron = '0 18 * * *' AND config = '{}'::jsonb AND NOT enabled`,
        [task.code, task.cron, task.name, task.trading_day_only],
      );
    }
    return { created, existing };
  });
}
