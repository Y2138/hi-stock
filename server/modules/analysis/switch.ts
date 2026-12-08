// 统一分析流水线的按域开关：默认全关，只有显式配置的实例（隔离项目）才让该域走新协议。
// 关闭的域：定时仍走原协议，手工触发明示拒绝——不产生"定时旧、手动新"的两条路。
import { ANALYSIS_DOMAINS, ANALYSIS_PIPELINE_SCHEMA } from "./types.js";
import { domainOfJobCode } from "./registry.js";
import type { AnalysisDomain, SessionPhase, SideEffectPolicy } from "./types.js";

export const PIPELINE_DOMAINS_ENV = "WORKBENCH_ANALYSIS_PIPELINE_DOMAINS";
/**
 * 工具按需证据协议的独立准入，默认全关；与旧 v1 的按域开关分离。
 * 关闭只拒绝“新受理”，已绑定该协议的在途/重试运行仍由 Runner 按运行身份执行。
 */
export const EVIDENCE_DOMAINS_ENV = "WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS";
/**
 * 定时任务走哪套协议：与“手工受理准入”解耦的独立开关。
 * - 未配置（undefined）：沿用旧行为，跟随 WORKBENCH_ANALYSIS_PIPELINE_DOMAINS；
 * - 显式配置（包括空串）：只按它自己判断，空串表示定时全部走原旧链。
 * 这样恢复调度时可以保留旧手工入口，又不把定时任务切换到未验收的新协议。
 */
export const SCHEDULED_DOMAINS_ENV = "WORKBENCH_ANALYSIS_SCHEDULED_DOMAINS";

/** 只认四个分析域名，写错的名字忽略；空值等于全关。 */
export function enabledPipelineDomains(raw = process.env[PIPELINE_DOMAINS_ENV]): Set<AnalysisDomain> {
  const wanted = new Set((raw ?? "").split(",").map((item) => item.trim()).filter(Boolean));
  return new Set(ANALYSIS_DOMAINS.filter((domain) => wanted.has(domain)));
}

export function pipelineEnabled(domain: AnalysisDomain): boolean {
  return enabledPipelineDomains().has(domain);
}

/**
 * 显式配置的“定时新协议域”。返回 null 表示未配置（调用方沿用旧行为）。
 */
export function scheduledPipelineDomains(
  raw = process.env[SCHEDULED_DOMAINS_ENV],
): Set<AnalysisDomain> | null {
  if (raw === undefined) return null;
  const wanted = new Set(raw.split(",").map((item) => item.trim()).filter(Boolean));
  return new Set(ANALYSIS_DOMAINS.filter((domain) => wanted.has(domain)));
}

/** 定时任务是否走统一流水线协议：未配置时跟随手工准入开关，显式空值保持旧定时。 */
export function scheduledPipelineEnabled(
  domain: AnalysisDomain,
  raw = process.env[SCHEDULED_DOMAINS_ENV],
): boolean {
  const explicit = scheduledPipelineDomains(raw);
  return explicit ? explicit.has(domain) : pipelineEnabled(domain);
}

/** 新工具证据协议是否对该域开启新受理；默认关闭，空值等于全关。 */
export function evidencePipelineEnabled(
  domain: AnalysisDomain,
  raw = process.env[EVIDENCE_DOMAINS_ENV],
): boolean {
  const wanted = new Set((raw ?? "").split(",").map((item) => item.trim()).filter(Boolean));
  return ANALYSIS_DOMAINS.includes(domain) && wanted.has(domain);
}

/** 计划行要落的协议字段：与手工受理用同一套列，只是来源不同。 */
export interface ScheduledAnalysisProtocol {
  pipelineProtocol: string;
  sessionPhase: SessionPhase;
  formal: boolean;
  sideEffectPolicy: SideEffectPolicy;
  scopeKey: string;
}

/** 按计划时刻判定交易时段；盘后定时才是正式版（full），其余只出结论。 */
export function phaseOfScheduledTime(at: Date): SessionPhase {
  const clock = new Intl.DateTimeFormat("en-GB", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).format(at);
  const [hour, minute] = clock.split(":").map(Number);
  const minutes = (hour ?? 0) * 60 + (minute ?? 0);
  if (minutes < 9 * 60 + 30) return "preopen";
  if (minutes < 15 * 60) return "intraday";
  return "postclose";
}

/** 域未开启或不是分析任务时返回 null，调用方按原协议入队。 */
export function scheduledAnalysisProtocol(code: string, at: Date): ScheduledAnalysisProtocol | null {
  const domain = domainOfJobCode(code);
  if (!domain || !scheduledPipelineEnabled(domain)) return null;
  const sessionPhase = phaseOfScheduledTime(at);
  const formal = sessionPhase === "postclose";
  return {
    pipelineProtocol: ANALYSIS_PIPELINE_SCHEMA,
    sessionPhase,
    formal,
    sideEffectPolicy: formal ? "full" : "none",
    scopeKey: "global",
  };
}
