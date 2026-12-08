// 分析域 Handler 注册表：公共流水线只认域与运行入队时绑定的协议，不认具体任务的内部逻辑。
// 每个域按协议注册一个工厂；没有注册就不允许触发，避免建出必定失败的在途运行。
import type pg from "pg";
import { ANALYSIS_PIPELINE_SCHEMA, type AnalysisDomain, type AnalysisTaskHandler } from "./types.js";

/** 域默认承载的定时任务 code（触发入口按它找 job_definition 与调度归属）。 */
export const DOMAIN_JOB_CODES: Record<AnalysisDomain, string> = {
  market: "market_postclose_expectation",
  sector: "workbench_sector_analysis",
  pool_review: "workbench_pool_review",
  watch_research: "workbench_watch_daily",
};

const factories = new Map<AnalysisDomain, Map<string, (pool: pg.Pool) => AnalysisTaskHandler>>();

export function registerAnalysisHandler(
  domain: AnalysisDomain,
  factory: (pool: pg.Pool) => AnalysisTaskHandler,
  protocol: string = ANALYSIS_PIPELINE_SCHEMA,
): void {
  const byProtocol = factories.get(domain) ?? new Map();
  byProtocol.set(protocol, factory);
  factories.set(domain, byProtocol);
}

/** 按域 + 入队协议取 Handler；未注册返回 null，由入口显式拒绝。 */
export function resolveAnalysisHandler(
  pool: pg.Pool,
  domain: AnalysisDomain,
  protocol: string = ANALYSIS_PIPELINE_SCHEMA,
): AnalysisTaskHandler | null {
  const factory = factories.get(domain)?.get(protocol);
  return factory ? factory(pool) : null;
}

/** 已注册的域（任一协议）：触发入口据此判断域是否接通过。 */
export function registeredAnalysisDomains(): AnalysisDomain[] {
  return [...factories.keys()];
}

/** 某域在某协议下是否已注册。 */
export function hasAnalysisHandler(domain: AnalysisDomain, protocol: string): boolean {
  return factories.get(domain)?.has(protocol) === true;
}

/** 按任务 code 反查域；不是四大分析域的返回 null（运维/数据任务不参与）。 */
export function domainOfJobCode(code: string): AnalysisDomain | null {
  for (const [domain, jobCode] of Object.entries(DOMAIN_JOB_CODES) as Array<[AnalysisDomain, string]>) {
    if (jobCode === code) return domain;
  }
  return null;
}

/** 仅测试使用：清空注册，避免跨用例互相污染。 */
export function resetAnalysisHandlersForTest(): void {
  factories.clear();
}
