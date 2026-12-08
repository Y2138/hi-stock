// P3.3 适配器装配：取数替身已退役，正式路径不会悄悄退回替身。
// 真实采集要求正式接管身份 + collect 能力；指标刷新只用已存事实，任一模式都不外采。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { dailyMarketUpdate } from "../../datasource/service.js";
import { nextDirtyIndicator, queueMissingDailyIndicators, recomputeIndicatorSeries } from "../../indicators/service.js";
import { resolveDailyUpdateScope } from "../../scheduler/runner.js";
import { dailyMarketGate } from "../../scheduler/time.js";
import { withMarketMutationLock } from "../../datasource/mutation-lock.js";
import { assertBackupAllowed, readGuardEnv } from "./write-guard.js";
import { hasStoredDailyBars } from "./readiness.js";
import { scopeWatermarks, type CollectOutcome, type IndicatorOutcome } from "./tasks.js";
import { syncValueCandidates } from "../value-ranking/service.js";
import { exportVolume } from "../../volume/export.js";

export type AdapterSource = "stub" | "real-collect" | "stored-facts";

export interface AdapterResolution {
  source: AdapterSource;
  collect?: (date: string, runId?: string, now?: Date) => Promise<CollectOutcome>;
  indicators: (date: string) => Promise<IndicatorOutcome>;
  /** 价值候选同步：与 collect 同一道门（正式接管 + collect 能力）。 */
  valueCandidate?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  /** 私有备份：走备份开关与 backup 权限，与写入能力分开。 */
  backup?: (date: string) => Promise<{ summary: string; gaps: string[] }>;
  reasons: string[];
}

/** 指标刷新：把目标日缺指标的序列排队，再用真实指标服务算到 market_indicator_value（indicator_v2 读取口径）。 */
async function realIndicators(db: pg.Pool, date: string): Promise<IndicatorOutcome> {
  if (!(await hasStoredDailyBars(db, date))) throw new ApiError(409, "DAILY_BARS_MISSING", `${date} 缺少已入库日线，无法刷新指标`);
  const queued = await queueMissingDailyIndicators(db, date);
  let updated = 0;
  // 上限保护：异常堆积时也要退出，靠任务本身重试，而不是这里无限循环。
  for (let guard = 0; guard < 5000; guard += 1) {
    const dirty = await nextDirtyIndicator(db);
    if (!dirty) break;
    const result = await recomputeIndicatorSeries(db, dirty);
    if (result.status === "success" || result.status === "untrusted") updated += 1;
  }
  const watermarks = await scopeWatermarks(db, ["stock", "index", "futures"]);
  return { updated: updated + queued, watermarks };
}

/** 真实采集：复用日更领域服务，只在正式接管且声明 collect 能力时装配。 */
function realCollect(db: pg.Pool) {
  return async (date: string, runId?: string, now = new Date()): Promise<CollectOutcome> => {
    const gate = await dailyMarketGate(db, date, now);
    if (gate.action !== "run") throw new ApiError(409, "DAILY_MARKET_UNAVAILABLE", gate.reason);
    return withMarketMutationLock(db, "bar", async () => {
      const scope = await resolveDailyUpdateScope(db, date, gate.mode, { fullMarket: false });
      // 日更自身会返回逐项缺口：日线缺口算 partial，30 分钟线只记 optional_gaps，
      // 避免"没有缺口"只由水位推断，也避免非必需的分钟缺口挡住依赖日线的任务。
      const summary = await dailyMarketUpdate(db, scope, { jobRunId: runId });
      const watermarks = await scopeWatermarks(db, ["stock", "index", "futures"]);
      const describe = (gap: { code?: string; freq?: string; reason?: string }): string =>
        `${gap.code ?? "?"} ${gap.freq ?? ""}: ${gap.reason ?? "未说明"}`.trim();
      const gaps: string[] = [];
      const optionalGaps: string[] = [];
      for (const gap of summary.gaps ?? []) {
        const entry = gap as { code?: string; freq?: string; reason?: string };
        (entry.freq === "30m" ? optionalGaps : gaps).push(describe(entry));
      }
      return { fetched: true, watermarks, gaps, optional_gaps: optionalGaps, fetch_run_ids: summary.fetchRunIds };
    });
  };
}

/** 价值候选：复用既有同步服务，只同步数据，不生成排名与策略打分。 */
function realValueCandidate(db: pg.Pool) {
  return async (date: string): Promise<{ summary: string; gaps: string[] }> => {
    const summary = await syncValueCandidates(db, date);
    const gaps = summary.gaps.map((gap) => `${gap.code} ${gap.domain}: ${gap.reason}`);
    return {
      summary: `候选 ${summary.sourceCount} 只（正式 ${summary.formalCount}）：行情 ${summary.barSynced} 行、财报 ${summary.financialSynced}、`
        + `估值 ${summary.valuationSynced}、公司行动 ${summary.corporateActionSynced}`,
      gaps,
    };
  };
}

/** 私有备份：只导出并校验，不恢复、不删历史、不分发。 */
function realBackup(db: pg.Pool) {
  return async (): Promise<{ summary: string; gaps: string[] }> => {
    await assertBackupAllowed(db, "export");
    const databaseUrl = process.env.DATABASE_URL?.trim();
    if (!databaseUrl) throw new ApiError(409, "DATABASE_URL_MISSING", "缺少 DATABASE_URL，无法导出完整私有备份");
    const exported = await exportVolume(db, databaseUrl, { kind: "scheduled" });
    // 摘要只带可核字段：导出时间、库名、表数、manifest 摘要与清理份数
    return {
      summary: `已导出 ${exported.dumpPath.split("/").pop() ?? "备份"}：库 ${exported.manifest.database}、`
        + `表 ${Object.keys(exported.manifest.tables).length} 张、manifest sha256 ${exported.manifest.sha256.slice(0, 12)}、`
        + `滚动清理 ${exported.pruned} 份`,
      gaps: [],
    };
  };
}

/**
 * 装配规则：
 * 1. 已退役取数替身：声明 WORKBENCH_TASK_STUB=1 直接拒绝，不再有替身装配分支。
 * 2. 指标永远走真实服务（只用已存事实）；采集只有 takeover + collect 能力 + 已确认才装配。
 * 3. 不满足条件时 collect 为空，任务执行会以 SOURCE_NOT_INJECTED 失败，不会悄悄外采或回落替身。
 */
export async function resolveTaskAdapters(db: pg.Pool): Promise<AdapterResolution> {
  const guard = readGuardEnv();
  if (process.env.WORKBENCH_TASK_STUB === "1") {
    // 取数替身已退役：任何模式都不再装配替身，避免演练数据冒充正式
    throw new ApiError(409, "STUB_FORBIDDEN", "取数替身已退役：运行实例只走真实采集（需接管 + collect 能力）");
  }

  const reasons: string[] = [];
  const canRealCollect = guard.mode === "takeover"
    && guard.writeEnabled
    && guard.takeoverConfirmed
    && guard.capabilities.includes("collect");
  // 备份独立开关与独立能力：有 collect 不等于允许导出完整私有备份
  const canPrivateBackup = guard.mode === "takeover"
    && guard.backupEnabled
    && guard.takeoverConfirmed
    && guard.capabilities.includes("export");
  if (!canRealCollect) {
    reasons.push("真实采集需要正式接管身份并声明 collect 能力；未接管时不装配真实采集");
  }
  return {
    source: canRealCollect ? "real-collect" : "stored-facts",
    collect: canRealCollect ? realCollect(db) : undefined,
    indicators: (date: string) => realIndicators(db, date),
    ...(canRealCollect ? { valueCandidate: realValueCandidate(db) } : {}),
    ...(canPrivateBackup ? { backup: realBackup(db) } : {}),
    reasons: [
      ...reasons,
      "指标刷新只读已存事实，不外采",
      canRealCollect ? "价值候选同步走真实采集" : "价值候选同步未装配：需要 collect 能力",
      canPrivateBackup ? "私有备份按备份开关与 backup 能力执行" : "私有备份未装配：需要备份开关与 backup 能力",
    ],
  };
}
