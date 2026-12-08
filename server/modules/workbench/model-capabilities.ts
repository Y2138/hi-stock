// 模型能力推荐：上下文上限与最大输出只来自可核验的厂商官方口径。
// 未收录型号不猜，返回 matched=false 并提示手填；这里的数值是"上限"，
// 任务实际预算由调用方在不超过上限的前提下自行决定。
export interface ModelCapability {
  provider_key: string;
  model_key: string;
  /** 上下文窗口上限（token） */
  context_window: number | null;
  /** 最大输出上限（token）；无可靠来源时为 null，不要猜 */
  max_tokens: number | null;
  /** 口径来源说明（厂商官方文档） */
  source: string;
  /** 是否已核到官方数值；false 时只能作提示，不能当默认值写入 */
  verified: boolean;
  note?: string;
}

const CAPABILITIES: Array<ModelCapability & { aliases?: string[] }> = [
  {
    provider_key: "deepseek",
    model_key: "deepseek-flash",
    context_window: 1_000_000,
    max_tokens: 384_000,
    source: "DeepSeek 官方文档 https://api-docs.deepseek.com/quick_start/pricing/",
    verified: true,
    aliases: ["deepseek-chat", "deepseek-v3"],
  },
  {
    provider_key: "deepseek",
    model_key: "deepseek-v4-pro",
    context_window: 1_000_000,
    max_tokens: 384_000,
    source: "DeepSeek 官方文档 https://api-docs.deepseek.com/quick_start/pricing/",
    verified: true,
    aliases: ["deepseek-reasoner", "deepseek-v4"],
  },
  {
    provider_key: "anthropic",
    model_key: "claude-opus-5.5",
    context_window: 1_000_000,
    max_tokens: null,
    source: "Anthropic 官方模型页（上下文已核，输出上限未核）",
    verified: false,
    note: "上下文 1M 已核；最大输出无可靠官方数值，请手填，不要套用通用默认。",
    aliases: ["claude-opus-5-5", "opus-5.5", "claude-+opus-5.5"],
  },
];

function normalize(value: string): string {
  return value.trim().toLowerCase();
}

/**
 * 按「厂商 + 模型 ID」查能力；厂商未命中时退化到只按模型 ID 匹配，
 * 但结果会标注是按模型 ID 匹配的，避免把别家口径套错。
 */
export function recommendModelCapability(
  providerKey: string,
  modelKey: string,
): ModelCapability & { matched: boolean; matched_by: "provider+model" | "model" | "none" } {
  const provider = normalize(providerKey);
  const model = normalize(modelKey);
  if (!model) {
    return {
      provider_key: provider,
      model_key: model,
      context_window: null,
      max_tokens: null,
      source: "",
      verified: false,
      matched: false,
      matched_by: "none",
      note: "填写模型 ID 后可查询推荐值",
    };
  }
  const exact = CAPABILITIES.find(
    (item) =>
      normalize(item.provider_key) === provider
      && (normalize(item.model_key) === model || (item.aliases ?? []).some((alias) => normalize(alias) === model)),
  );
  if (exact) return { ...exact, matched: true, matched_by: "provider+model" };

  const byModel = CAPABILITIES.find(
    (item) => normalize(item.model_key) === model || (item.aliases ?? []).some((alias) => normalize(alias) === model),
  );
  if (byModel) {
    return {
      ...byModel,
      matched: true,
      matched_by: "model",
      note: `按模型 ID 匹配到 ${byModel.provider_key}/${byModel.model_key} 的口径，请确认是否为同一模型。`,
    };
  }

  return {
    provider_key: provider,
    model_key: model,
    context_window: null,
    max_tokens: null,
    source: "",
    verified: false,
    matched: false,
    matched_by: "none",
    note: "未收录该型号的官方口径，请按供应商文档手填；不要套用通用默认值（如 100M）。",
  };
}

export function listModelCapabilities(): ModelCapability[] {
  return CAPABILITIES.map(({ aliases: _aliases, ...rest }) => rest);
}
