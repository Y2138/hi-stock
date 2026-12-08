// 工作台单次任务的装配：入口用它接调度器，单测用同一份装配只换执行器。
// 大盘与板块一律先读本次运行的冻结身份，再交给领域服务；改绑/改提示词不影响已入队的运行与重试。
import type pg from "pg";
import type { MarketAgentExecutor } from "../modules/workbench/market-expectation-service.js";
import type { SectorExecutor } from "../modules/workbench/sector-analysis.js";
import type { NewsExecutor } from "../modules/workbench/news-service.js";
import type { CollectOutcome, IndicatorOutcome } from "../modules/workbench/tasks.js";
import { readRunSnapshot } from "./frozen-identity.js";
export interface WorkbenchTask {
  /** 采集器可能没装配：没装配就不注入，任务侧显式拒绝，不偷偷打真实供应商。 */
  collect?: (date: string, runId?: string, now?: Date) => Promise<CollectOutcome>;
  indicators: (date: string) => Promise<IndicatorOutcome>;
  valueCandidate?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  backup?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  poolReview: (date: string) => Promise<unknown>;
  watchDue: (date: string) => Promise<unknown>;
  marketReview: (date: string, runId?: string) => Promise<unknown>;
  marketPostclose: (date: string, runId?: string) => Promise<unknown>;
  marketPreopen: (date: string, runId?: string) => Promise<unknown>;
  marketNews: (date: string, runId?: string) => Promise<unknown>;
  sector: (date: string, runId?: string) => Promise<unknown>;
}

export interface WorkbenchTaskOverrides {
  /** 只在单测里注入执行器；生产不传，按环境装配真实执行器，缺执行器就失败。 */
  marketExecutor?: MarketAgentExecutor;
  sectorExecutor?: SectorExecutor;
  newsExecutor?: NewsExecutor;
}

/** 从运行快照取大盘任务冻结的执行身份（单个分支）。 */
export async function frozenBranchOf(pool: pg.Pool, runId: string) {
  const { readRunSnapshot, loadFrozenBranch } = await import("./frozen-identity.js");
  const snapshot = await readRunSnapshot(pool, runId);
  const branch = snapshot.agents[0];
  if (!branch) throw new Error(`运行 ${runId} 没有冻结分支，拒绝按当前绑定执行`);
  return loadFrozenBranch(pool, { runId, branchId: branch.branch_id });
}

export async function createWorkbenchTask(
  pool: pg.Pool,
  overrides: WorkbenchTaskOverrides = {},
): Promise<WorkbenchTask> {
  const adapters = await (await import("../modules/workbench/adapters.js")).resolveTaskAdapters(pool);
  console.log(`[adapters] source=${adapters.source} ${adapters.reasons.join("；")}`);
  return {
    ...(adapters.collect ? { collect: adapters.collect } : {}),
    indicators: adapters.indicators,
    ...(adapters.valueCandidate ? { valueCandidate: adapters.valueCandidate } : {}),
    ...(adapters.backup ? { backup: adapters.backup } : {}),
    poolReview: async (date: string) => {
      const { resumePoolReview, requirePoolReviewExecutor } = await import("../modules/workbench/pool-service.js");
      return resumePoolReview(pool, { date, executor: requirePoolReviewExecutor(pool) });
    },
    watchDue: async (date: string) => {
      const { resumeWatchDue, resolveWatchExecutor } = await import("../modules/workbench/watch-service.js");
      return resumeWatchDue(pool, { date, executor: resolveWatchExecutor(pool) });
    },
    // 大盘三段一律读本次运行的冻结身份：改绑/改提示词不影响已入队的运行与重试
    marketReview: async (date: string, runId?: string) => {
      const { generateRecap, resolveMarketExecutor } = await import("../modules/workbench/market-expectation-service.js");
      const frozen = runId ? await frozenBranchOf(pool, runId) : undefined;
      const allowMemoryWrites = runId ? (await readRunSnapshot(pool, runId)).side_effect_policy !== "none" : true;
      // 透传 runId：复盘正式性按运行用途判定，缺它就会读成 unknown 而永远不是正式产物
      return generateRecap(pool, { date, executor: overrides.marketExecutor ?? resolveMarketExecutor(pool), frozen, runId, allowMemoryWrites });
    },
    marketPostclose: async (date: string, runId?: string) => {
      const { generatePostclose, resolveMarketExecutor } = await import("../modules/workbench/market-expectation-service.js");
      const frozen = runId ? await frozenBranchOf(pool, runId) : undefined;
      // 显式重跑：按运行快照决定是否另存一版，正式版权威不变
      const rerun = runId ? (await readRunSnapshot(pool, runId)).rerun === true : false;
      return generatePostclose(pool, {
        date, executor: overrides.marketExecutor ?? resolveMarketExecutor(pool), frozen, runId,
        ...(rerun ? { publishAsRerun: true } : {}),
      });
    },
    marketPreopen: async (date: string, runId?: string) => {
      const { generatePreopen, resolveMarketExecutor } = await import("../modules/workbench/market-expectation-service.js");
      const frozen = runId ? await frozenBranchOf(pool, runId) : undefined;
      // 传 runId：盘前产物也要读本次运行的模拟标记与提交覆盖
      return generatePreopen(pool, {
        date, executor: overrides.marketExecutor ?? resolveMarketExecutor(pool), frozen,
        ...(runId ? { runId } : {}),
      });
    },
    // 盘前消息：身份取快照，关注范围取关注池与自选；重试覆盖同一运行的快照
    marketNews: async (date: string, runId?: string) => {
      const { collectPreopenNews, resolveNewsExecutor } = await import("../modules/workbench/news-service.js");
      if (!runId) throw new Error("盘前消息采集没有运行 id，拒绝按当前绑定执行");
      return collectPreopenNews(pool, { runId, date, executor: overrides.newsExecutor ?? resolveNewsExecutor(pool) });
    },
    // 板块：分支身份取快照，续跑只补未完成分支，不会因改绑换成别人
    sector: async (date: string, runId?: string) => {
      const { runFrozenSectorAnalysis, resolveSectorExecutor } = await import("../modules/workbench/sector-analysis.js");
      if (!runId) throw new Error("板块分析没有运行 id，拒绝按当前绑定执行");
      return runFrozenSectorAnalysis(pool, {
        runId, date, executor: overrides.sectorExecutor ?? resolveSectorExecutor(pool),
      });
    },
  };
}
