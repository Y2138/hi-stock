// API 客户端：统一 fetch 封装；服务未就绪时返回稳定错误，不抛裸异常。
export interface ApiOk<T> {
  ok: true;
  data: T;
}

export interface ApiFail {
  ok: false;
  code: string;
  message: string;
  status?: number;
  /** 服务端随错误一起返回的上下文（如重复触发时的 active_run_id）。 */
  extra?: Record<string, unknown>;
}

export type ApiResult<T> = ApiOk<T> | ApiFail;

interface ErrorEnvelope {
  error?: { code?: string; message?: string };
}

async function request<T>(method: string, path: string, body?: unknown): Promise<ApiResult<T>> {
  let res: Response;
  try {
    res = await fetch(path, {
      method,
      headers: body === undefined ? undefined : { "content-type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch {
    return { ok: false, code: "NETWORK", message: "无法连接后端服务，请确认服务已启动" };
  }
  const text = await res.text();
  let parsed: unknown = null;
  try {
    parsed = text ? JSON.parse(text) : null;
  } catch {
    parsed = null;
  }
  if (!res.ok) {
    const envelope = (parsed as ErrorEnvelope | null)?.error as
      (NonNullable<ErrorEnvelope["error"]> & Record<string, unknown>) | undefined;
    const { code, message, ...extra } = envelope ?? {};
    return {
      ok: false,
      code: code ?? `HTTP_${res.status}`,
      message: message ?? `请求失败（HTTP ${res.status}）`,
      status: res.status,
      ...(Object.keys(extra).length > 0 ? { extra } : {}),
    };
  }
  return { ok: true, data: parsed as T };
}

export const apiClient = {
  get: <T>(path: string) => request<T>("GET", path),
  post: <T>(path: string, body?: unknown) => request<T>("POST", path, body ?? {}),
  patch: <T>(path: string, body?: unknown) => request<T>("PATCH", path, body ?? {}),
  delete: <T>(path: string) => request<T>("DELETE", path),
};
