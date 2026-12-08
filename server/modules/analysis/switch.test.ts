import { afterEach, describe, expect, it, vi } from "vitest";
import {
  enabledPipelineDomains, evidencePipelineEnabled, pipelineEnabled, scheduledAnalysisProtocol,
  SCHEDULED_DOMAINS_ENV, scheduledPipelineDomains, scheduledPipelineEnabled,
} from "./switch.js";

afterEach(() => { vi.unstubAllEnvs(); });

describe("定时协议独立开关", () => {
  it("未配置时沿用旧行为：跟随手工准入开关", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    vi.stubEnv(SCHEDULED_DOMAINS_ENV, undefined);
    expect(scheduledPipelineDomains()).toBeNull();
    expect(scheduledPipelineEnabled("market")).toBe(true);
    expect(scheduledPipelineEnabled("sector")).toBe(false);
    // 定时 17:45 仍按旧规则跟随域开关
    expect(scheduledAnalysisProtocol("market_postclose_expectation", new Date("2026-12-07T09:45:00.000Z")))
      .toMatchObject({ pipelineProtocol: "analysis_pipeline.v1", sessionPhase: "postclose", formal: true });
  });

  it("显式空值：手工 market 仍可受理，但定时全部走原旧链", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    vi.stubEnv(SCHEDULED_DOMAINS_ENV, "");
    // 手工准入不受影响
    expect(pipelineEnabled("market")).toBe(true);
    // 定时切回旧链
    expect(scheduledPipelineEnabled("market")).toBe(false);
    expect(scheduledAnalysisProtocol("market_postclose_expectation", new Date("2026-12-07T09:45:00.000Z"))).toBeNull();
    expect(scheduledAnalysisProtocol("workbench_sector_analysis", new Date("2026-12-07T09:55:00.000Z"))).toBeNull();
  });

  it("显式配置的定时域只按自己判断，不受手工准入影响", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "");
    vi.stubEnv(SCHEDULED_DOMAINS_ENV, "market");
    expect(scheduledPipelineEnabled("market")).toBe(true);
    expect(scheduledPipelineEnabled("sector")).toBe(false);
    expect(scheduledAnalysisProtocol("market_postclose_expectation", new Date("2026-12-07T09:45:00.000Z")))
      .toMatchObject({ sessionPhase: "postclose", formal: true, sideEffectPolicy: "full" });
  });

  it("定时协议按时段给正式/非正式，不改变手工证据准入", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market");
    vi.stubEnv(SCHEDULED_DOMAINS_ENV, "market");
    // 09:05 盘前调整不在域映射里，按旧链
    expect(scheduledAnalysisProtocol("market_preopen_adjust", new Date("2026-12-07T01:05:00.000Z"))).toBeNull();
    // 17:45 盘后为正式
    expect(scheduledAnalysisProtocol("market_postclose_expectation", new Date("2026-12-07T09:45:00.000Z")))
      .toMatchObject({ formal: true, sideEffectPolicy: "full" });
    // 证据准入仍默认关闭，与定时开关互不影响
    vi.stubEnv("WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS", undefined);
    expect(evidencePipelineEnabled("market")).toBe(false);
  });
});

describe("新协议默认关闭", () => {
  it("未配置域名时四个分析域全部关闭", () => {
    expect(enabledPipelineDomains("").size).toBe(0);
    expect(enabledPipelineDomains("unknown,other").size).toBe(0);
    expect(enabledPipelineDomains("market").has("market")).toBe(true);
  });

  it("pipelineEnabled 只认显式配置的环境变量", () => {
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", undefined);
    expect(pipelineEnabled("market")).toBe(false);
    vi.stubEnv("WORKBENCH_ANALYSIS_PIPELINE_DOMAINS", "market,sector");
    expect(pipelineEnabled("market")).toBe(true);
  });
});
