// 模型连通性拨测：对"这一行已保存的模型"发一次最小固定文本请求。
// 约束：按 model_id 解析而不是当前激活模型；只发固定探测文本，不带任何业务或用户输入；
// 不切换默认、不写业务表、不记录成功状态；不自动重试；只回脱敏后的类别与耗时。
import type pg from "pg";
import { resolveActiveChatModel } from "./runtime.js";
import { getLlmConfigByModelId } from "./repo.js";
import { ApiError } from "../../http/router.js";

export type ProbeStatus =
  | "ok"
  | "no_key"
  | "auth"
  | "unsupported"
  | "rate_limited"
  | "timeout"
  | "error";

export interface ProbeResult {
  ok: boolean;
  status: ProbeStatus;
  model_key: string | null;
  provider_key: string | null;
  elapsed_ms: number;
  checked_at: string;
}

const PROBE_PROMPT = "ping";
const PROBE_REPLY_LIMIT = "只回复 OK 两个字符。";
export const DEFAULT_PROBE_TIMEOUT_MS = 15_000;

function classify(error: unknown): ProbeStatus {
  const err = error as { status?: number; statusCode?: number; code?: string; name?: string; message?: string };
  const status = err.status ?? err.statusCode;
  const code = (err.code ?? "").toUpperCase();
  const name = err.name ?? "";
  const message = (err.message ?? "").toLowerCase();
  if (name === "AbortError" || code === "ABORT_ERR" || message.includes("timeout")) return "timeout";
  if (status === 401 || status === 403) return "auth";
  if (status === 429) return "rate_limited";
  if (status === 404) return "unsupported";
  if (code === "LLM_NOT_CONFIGURED") return "no_key";
  if (code === "LLM_DISABLED") return "no_key";
  if (status === 400 && (message.includes("model") || message.includes("not found"))) return "unsupported";
  if (message.includes("api key") || message.includes("unauthorized") || message.includes("invalid key")) return "auth";
  return "error";
}

/**
 * 对指定模型做一次拨测。入口不要求单独的写能力/接管能力，但只接受库里已保存的 model_id，
 * 并且实例本身只绑定 127.0.0.1；这里保证"不写库、不重试、不泄露上游正文、不切换默认模型"。
 */
export async function probeModel(
  pool: pg.Pool,
  modelId: string,
  options: { timeoutMs?: number } = {},
): Promise<ProbeResult> {
  const startedAt = Date.now();
  const config = await getLlmConfigByModelId(pool, modelId);
  if (!config) throw new ApiError(404, "MODEL_NOT_FOUND", `模型不存在：${modelId}`);

  const base = {
    model_key: config.model.model_key,
    provider_key: config.provider.provider_key,
    checked_at: new Date().toISOString(),
  };

  if (!config.provider.api_key_configured) {
    return { ...base, ok: false, status: "no_key", elapsed_ms: Date.now() - startedAt };
  }

  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), options.timeoutMs ?? DEFAULT_PROBE_TIMEOUT_MS);
  try {
    const runtime = await resolveActiveChatModel(pool, modelId);
    await runtime.models.completeSimple(
      runtime.model,
      {
        systemPrompt: PROBE_REPLY_LIMIT,
        messages: [{ role: "user", content: [{ type: "text", text: PROBE_PROMPT }], timestamp: Date.now() }],
      },
      { signal: controller.signal, maxRetries: 0 },
    );
    return { ...base, ok: true, status: "ok", elapsed_ms: Date.now() - startedAt };
  } catch (error) {
    // 只回类别与耗时，不带上游错误正文、URL 或凭据。
    return { ...base, ok: false, status: classify(error), elapsed_ms: Date.now() - startedAt };
  } finally {
    clearTimeout(timer);
  }
}
