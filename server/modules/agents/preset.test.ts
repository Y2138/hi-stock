// 系统主 Agent 预置：正文与产品文档一致；初始化幂等，不覆盖已有主 Agent、不隐式选模。
import { describe, expect, it } from "vitest";
import { MAIN_AGENT_NAME, MAIN_AGENT_PROMPT, MAIN_AGENT_TOOLS } from "./preset.js";
import { listSubagentPresets, SUBAGENT_PRESET_TOOLS } from "./subagent-presets.js";
import { SUBAGENT_PROMPT_TEMPLATES } from "./prompt-templates.js";

describe("系统主 Agent 预置正文", () => {
  it("正文来自源码常量，不再依赖 docs 目录", () => {
    // 提示词已收进 preset.ts：运行与打包都不读 docs/product
    expect(MAIN_AGENT_PROMPT.trim().length).toBeGreaterThan(200);
    expect(MAIN_AGENT_PROMPT).not.toMatch(/^\s*$/u);
  });

  it("身份名与工具是固定的系统身份，不带模型", () => {
    expect(MAIN_AGENT_NAME).toBe("系统主 Agent");
    // 盘后双段：主身份同时持有盘面解读与逐指数预期两把提交工具
    expect([...MAIN_AGENT_TOOLS]).toEqual(["market", "submit_market_commentary", "submit_market_conclusion"]);
    expect([...MAIN_AGENT_TOOLS]).not.toContain("submit_sector_selection");
    expect(MAIN_AGENT_PROMPT).toContain("盘后复盘");
    expect(MAIN_AGENT_PROMPT).toContain("接手系统关注池中的来源");
  });
});

describe("六个预置子 Agent", () => {
  it("正好六份、正文与源码常量逐字一致、带签名", () => {
    const presets = listSubagentPresets();
    // 固定清单顺序（不靠扫描目录），六个都在
    expect(presets.map((item) => item.key)).toEqual([
      "价值一-便宜与预期派", "价值二-企业质量派", "交易一-趋势交易派",
      "交易二-筹码短线派", "A股-价值派", "A股-情绪接力派",
    ]);
    expect(presets).toHaveLength(6);
    for (const preset of presets) {
      const template = SUBAGENT_PROMPT_TEMPLATES.find((item) => item.key === preset.key)!;
      expect(preset.content).toBe(template.content.trim());
      expect(preset.sha256).toMatch(/^[0-9a-f]{64}$/u);
      expect(preset.stance.length).toBeGreaterThan(0);
    }
  });

  it("工具范围是研究型最小集合，不含网页检索", () => {
    // 提交结论是阶段能力：预置 Agent 带上板块提交授权，是否可用仍由任务阶段收紧。
    expect([...SUBAGENT_PRESET_TOOLS]).toEqual([
      "market", "indicator", "board", "financial", "valuation", "memory", "submit_sector_selection",
    ]);
    expect([...SUBAGENT_PRESET_TOOLS]).not.toContain("web_search");
  });

  it("名录显示名用 PRD 短名，文件名只作内部键", () => {
    expect(listSubagentPresets().map((item) => item.name)).toEqual([
      "便宜与预期派", "企业质量派", "趋势交易派", "筹码短线派", "A 股价值派", "A 股情绪接力派",
    ]);
  });
});
