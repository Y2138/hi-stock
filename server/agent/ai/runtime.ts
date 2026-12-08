import {
  createModels,
  createProvider,
  type Api,
  type Model,
  type MutableModels,
  type ProviderStreams,
} from "@earendil-works/pi-ai";
import { anthropicMessagesApi } from "@earendil-works/pi-ai/api/anthropic-messages.lazy";
import { openAICompletionsApi } from "@earendil-works/pi-ai/api/openai-completions.lazy";
import { openAIResponsesApi } from "@earendil-works/pi-ai/api/openai-responses.lazy";
import type { StreamFn } from "@earendil-works/pi-agent-core";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { DatabaseCredentialStore } from "./credentials.js";
import { getActiveLlmConfig, getLlmConfigByModelId, getLlmConfigByModelKey } from "./repo.js";
import type { ActiveLlmConfig, LlmApiProtocol } from "./types.js";

export type AnyModel = Model<Api>;

export interface ResolvedChatModel {
  models: MutableModels;
  model: AnyModel;
  provider: string;
  providerName: string;
  modelId: string;
}

let injectedRuntime: ResolvedChatModel | null = null;
let injectedFallbackRuntime: ResolvedChatModel | null = null;

export const DEFAULT_LLM_MAX_RETRIES = 2;
export const DEFAULT_LLM_MAX_RETRY_DELAY_MS = 30_000;

/** 模型降级目标（docs/product/智能助手与模型接入.md 第三节）：glm-5.3 优先，不可用时 GLM-5.3-Flash。 */
export const FALLBACK_MODEL_KEYS = ["glm-5.3", "GLM-5.3-Flash"] as const;

/**
 * 统一模型流入口：仅重试供应商适配器判定为可恢复的连接、超时、限流和服务端错误。
 * 已收到响应并开始流式输出后的中断不会重放，避免重复文本或工具调用。
 */
export function resilientChatStream(runtime: ResolvedChatModel, maxRetries?: number): StreamFn {
  return (model, context, options) => runtime.models.streamSimple(model, context, {
    ...options,
    maxRetries: options?.maxRetries ?? maxRetries ?? DEFAULT_LLM_MAX_RETRIES,
    maxRetryDelayMs: options?.maxRetryDelayMs ?? DEFAULT_LLM_MAX_RETRY_DELAY_MS,
  });
}

/** 永久测试使用 faux provider 注入；生产路径始终从数据库组装。fallback 单独注入以便区分降级目标。 */
export function setAiRuntimeForTests(
  runtime: ResolvedChatModel | null,
  fallback: ResolvedChatModel | null = null,
): void {
  injectedRuntime = runtime;
  injectedFallbackRuntime = fallback;
}

function apiFor(protocol: LlmApiProtocol): ProviderStreams {
  switch (protocol) {
    case "openai-completions":
      return openAICompletionsApi();
    case "openai-responses":
      return openAIResponsesApi();
    case "anthropic-messages":
      return anthropicMessagesApi();
  }
}

function toPiModel(config: ActiveLlmConfig): AnyModel {
  return {
    id: config.model.model_key,
    name: config.model.name,
    api: config.provider.api_protocol,
    provider: config.provider.provider_key,
    baseUrl: config.provider.base_url,
    reasoning: config.model.reasoning,
    input: config.model.input_modalities,
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: config.model.context_window,
    maxTokens: config.model.max_tokens,
  };
}

/**
 * AI 层唯一入口：读取会话指定模型；未指定时读取全局当前模型。
 * 构建 pi-ai Provider/Models，并完成凭据检查。
 * core 层只消费统一的 model + streamFn，不感知厂商协议和密钥存储。
 */
export async function resolveActiveChatModel(
  pool: pg.Pool,
  modelId?: string | null,
): Promise<ResolvedChatModel> {
  if (injectedRuntime) return injectedRuntime;

  const config = modelId
    ? await getLlmConfigByModelId(pool, modelId)
    : await getActiveLlmConfig(pool);
  if (!config) {
    throw new ApiError(
      503,
      "LLM_NOT_CONFIGURED",
      modelId
        ? "本会话选择的模型已不存在，请在对话框中重新选择"
        : "尚未选择当前模型，请在设置页配置模型厂商并启用模型",
    );
  }
  return buildChatRuntime(pool, config);
}

/** 模型降级目标：只按固定模型键解析，不跟随用户当前对话模型；不可用时返回 null，由调用方判失败。 */
export async function resolveFallbackChatModel(
  pool: pg.Pool,
  primaryModelKey: string,
): Promise<ResolvedChatModel | null> {
  if (injectedFallbackRuntime) return injectedFallbackRuntime;
  if (injectedRuntime) return injectedRuntime;
  for (const key of FALLBACK_MODEL_KEYS) {
    if (key === primaryModelKey) continue;
    try {
      const config = await getLlmConfigByModelKey(pool, key);
      if (config) return await buildChatRuntime(pool, config);
    } catch {
      // 该候选不可用（停用或缺凭据）时尝试下一个，不向上抛。
    }
  }
  return null;
}

/**
 * 按给定配置构建运行时：正常路径由 resolveActiveChatModel 内部调用。
 * 单独导出给「读 A 库凭据、写 B 库产物」的受控场景（例如真实模型验收脚本）。
 */
export async function buildChatRuntime(
  pool: pg.Pool,
  config: ActiveLlmConfig,
): Promise<ResolvedChatModel> {
  if (!config.provider.enabled || !config.model.enabled) {
    throw new ApiError(503, "LLM_DISABLED", "当前模型或模型厂商已停用，请在设置页重新选择");
  }
  if (!config.provider.api_key_configured) {
    throw new ApiError(
      503,
      "LLM_NOT_CONFIGURED",
      `模型厂商 ${config.provider.name} 尚未配置 API Key，请在设置页补充`,
    );
  }

  const credentialStore = new DatabaseCredentialStore(pool);
  const models = createModels({ credentials: credentialStore });
  const model = toPiModel(config);
  models.setProvider(
    createProvider({
      id: config.provider.provider_key,
      name: config.provider.name,
      baseUrl: config.provider.base_url,
      auth: {
        apiKey: {
          name: `${config.provider.name} API Key`,
          resolve: async ({ credential }) =>
            credential?.key
              ? { auth: { apiKey: credential.key }, source: "PostgreSQL" }
              : undefined,
        },
      },
      models: [model],
      api: apiFor(config.provider.api_protocol),
    }),
  );

  let auth;
  try {
    auth = await models.getAuth(model);
  } catch (err) {
    throw new ApiError(503, "LLM_AUTH_ERROR", `读取数据库凭据失败：${(err as Error).message}`);
  }
  if (!auth) {
    throw new ApiError(503, "LLM_NOT_CONFIGURED", `${config.provider.name} 的数据库凭据不可用`);
  }

  return {
    models,
    model,
    provider: config.provider.provider_key,
    providerName: config.provider.name,
    modelId: config.model.model_key,
  };
}
