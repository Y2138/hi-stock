// 消息设置路由：只读状态、写只收不收（不回显）；投递历史只读。
import type http from "node:http";
import type pg from "pg";
import { apiErrors } from "./http/router.js";
import { assertWorkbenchWriteAllowed } from "./modules/workbench/write-guard.js";
import {
  deliveryHistory, getEmailSettings, getFeishuSettings, updateEmailSettings, updateFeishuSettings,
  updateTaskSubscriptions, type EmailPatch, type FeishuPatch,
} from "./modules/workbench/notification-settings.js";
import { SCHEDULED_TASK_CODES, findScheduledTask } from "./scheduler/task-catalog.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
  req: http.IncomingMessage;
  res: http.ServerResponse;
}

function asObject(body: unknown): Record<string, unknown> {
  if (!body || typeof body !== "object" || Array.isArray(body)) throw apiErrors.badRequest("请求体必须是对象");
  return body as Record<string, unknown>;
}

function pickBoolean(value: Record<string, unknown>, key: string): boolean | undefined {
  if (!(key in value)) return undefined;
  if (typeof value[key] !== "boolean") throw apiErrors.badRequest(`${key} 必须是布尔值`);
  return value[key] as boolean;
}

const FEISHU_SECRET_KEYS = ["webhook", "sign_secret", "personal_webhook", "personal_sign_secret", "strategy_webhook", "strategy_sign_secret"];

function pickSecret(value: Record<string, unknown>, key: string): string | null | undefined {
  if (!(key in value)) return undefined;
  const raw = value[key];
  if (raw === null) return null;
  if (typeof raw !== "string") throw apiErrors.badRequest(`${key} 必须是字符串或 null`);
  return raw;
}

/** 有结论提交的任务：只有它们在运行结束时会产出可推送的结论，其余只支持失败/缺口告警。 */
export const CONCLUSION_TASK_CODES: readonly string[] = [
  "market_news_preopen", "market_preopen_adjust",
  "market_postclose_review", "market_postclose_expectation",
  "workbench_sector_analysis",
];

/** 可订阅清单：标出当前是否已订阅结论、是否支持结论；告警对所有任务开放。 */
function availableTasks(
  subscriptions: Array<{ old_code: string; status: string }>,
  alerts: string[],
): Array<{ code: string; name: string; subscribed: boolean; alert: boolean; conclusion_supported: boolean }> {
  const subscribed = new Set(subscriptions.filter((item) => item.status === "mapped").map((item) => item.old_code));
  const alertSet = new Set(alerts);
  return [...SCHEDULED_TASK_CODES]
    .map((code) => ({
      code, name: findScheduledTask(code)?.name ?? code,
      subscribed: subscribed.has(code),
      alert: alertSet.has(code),
      conclusion_supported: CONCLUSION_TASK_CODES.includes(code),
    }))
    .sort((a, b) => a.name.localeCompare(b.name, "zh"));
}

export const messageSettingsRoutes = {
  async getFeishu({ pool }: Ctx) {
    const settings = await getFeishuSettings(pool);
    return { data: { ...settings, available: availableTasks(settings.subscriptions, settings.alerts) } };
  },

  async updateFeishu({ pool, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "settings");
    const value = asObject(body);
    const allowed = new Set([
      "enabled", "job_codes", "base_revision", ...FEISHU_SECRET_KEYS,
      "personal_enabled", "strategy_enabled",
    ]);
    const unknown = Object.keys(value).filter((key) => !allowed.has(key));
    if (unknown.length > 0) throw apiErrors.badRequest(`包含未知字段：${unknown.join(",")}`);
    const patch: FeishuPatch = {};
    const enabled = pickBoolean(value, "enabled");
    if (enabled !== undefined) patch.enabled = enabled;
    const personalEnabled = pickBoolean(value, "personal_enabled");
    if (personalEnabled !== undefined) patch.personal_enabled = personalEnabled;
    const strategyEnabled = pickBoolean(value, "strategy_enabled");
    if (strategyEnabled !== undefined) patch.strategy_enabled = strategyEnabled;
    if ("base_revision" in value) {
      if (typeof value.base_revision !== "number") throw apiErrors.badRequest("base_revision 必须是数字");
      patch.base_revision = value.base_revision;
    }
    for (const key of FEISHU_SECRET_KEYS) {
      const secret = pickSecret(value, key);
      if (secret !== undefined) (patch as Record<string, unknown>)[key] = secret;
    }
    // 订阅迁移不在这里做：旧码需要逐项核对，保存接口不收 job_codes
    if ("job_codes" in value) throw apiErrors.badRequest("订阅迁移需逐项核对，暂不接受直接改 job_codes");
    return { data: await updateFeishuSettings(pool, patch) };
  },

  async getEmail({ pool }: Ctx) {
    const settings = await getEmailSettings(pool);
    return { data: { ...settings, available: availableTasks(settings.subscriptions, settings.alerts) } };
  },

  async updateEmail({ pool, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "settings");
    const value = asObject(body);
    const allowed = new Set([
      "enabled", "smtp_host", "smtp_port", "smtp_secure", "smtp_user", "smtp_password", "from_address", "recipients",
      "base_revision",
    ]);
    const unknown = Object.keys(value).filter((key) => !allowed.has(key));
    if (unknown.length > 0) throw apiErrors.badRequest(`包含未知字段：${unknown.join(",")}`);
    const patch: EmailPatch = {};
    const enabled = pickBoolean(value, "enabled");
    if (enabled !== undefined) patch.enabled = enabled;
    const secure = pickBoolean(value, "smtp_secure");
    if (secure !== undefined) patch.smtp_secure = secure;
    if ("base_revision" in value) {
      if (typeof value.base_revision !== "number") throw apiErrors.badRequest("base_revision 必须是数字");
      patch.base_revision = value.base_revision;
    }
    if ("smtp_host" in value) {
      if (value.smtp_host !== null && typeof value.smtp_host !== "string") throw apiErrors.badRequest("smtp_host 必须是字符串或 null");
      patch.smtp_host = value.smtp_host as string | null;
    }
    if ("smtp_port" in value) {
      if (value.smtp_port !== null && typeof value.smtp_port !== "number") throw apiErrors.badRequest("smtp_port 必须是数字或 null");
      patch.smtp_port = value.smtp_port as number | null;
    }
    if ("smtp_user" in value) {
      if (value.smtp_user !== null && typeof value.smtp_user !== "string") throw apiErrors.badRequest("smtp_user 必须是字符串或 null");
      patch.smtp_user = value.smtp_user as string | null;
    }
    if ("from_address" in value) {
      if (value.from_address !== null && typeof value.from_address !== "string") throw apiErrors.badRequest("from_address 必须是字符串或 null");
      patch.from_address = value.from_address as string | null;
    }
    if ("recipients" in value) {
      if (!Array.isArray(value.recipients) || value.recipients.some((item) => typeof item !== "string")) {
        throw apiErrors.badRequest("recipients 必须是字符串数组");
      }
      patch.recipients = value.recipients as string[];
    }
    const password = pickSecret(value, "smtp_password");
    if (password !== undefined) patch.smtp_password = password;
    return { data: await updateEmailSettings(pool, patch) };
  },

  /** 新任务订阅编辑：只加/删新任务码，旧码保留为历史；按通道分别编辑。 */
  async updateSubscriptions({ pool, body }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "settings");
    const value = asObject(body);
    const unknown = Object.keys(value).filter((key) => key !== "add" && key !== "remove" && key !== "channel" && key !== "event");
    if (unknown.length > 0) throw apiErrors.badRequest(`包含未知字段：${unknown.join(",")}`);
    const readList = (key: "add" | "remove"): string[] => {
      if (!(key in value)) return [];
      const list = value[key];
      if (!Array.isArray(list) || list.some((item) => typeof item !== "string")) {
        throw apiErrors.badRequest(`${key} 必须是字符串数组`);
      }
      return list as string[];
    };
    const channel = value.channel === undefined ? "feishu" : value.channel;
    if (channel !== "feishu" && channel !== "email") throw apiErrors.badRequest("channel 只能是 feishu 或 email");
    const event = value.event === undefined ? "conclusion" : value.event;
    if (event !== "conclusion" && event !== "alert") throw apiErrors.badRequest("event 只能是 conclusion 或 alert");
    const scheduled = new Set<string>(SCHEDULED_TASK_CODES);
    const result = await updateTaskSubscriptions(
      pool, { add: readList("add"), remove: readList("remove"), event }, scheduled, channel);
    return { data: { ...result, channel, event } };
  },

  /** 邮件投递记录（只读）：状态、尝试次数与脱敏错误，不含正文。 */
  async emailDeliveries({ pool, query }: Ctx) {
    const limit = query.get("limit") ? Number(query.get("limit")) : 20;
    const before = query.get("before") ?? undefined;
    const status = query.get("status") ?? undefined;
    const { listEmailDeliveries } = await import("./modules/notifications/email-service.js");
    return { data: await listEmailDeliveries(pool, {
      ...(before ? { before } : {}), ...(status ? { status } : {}),
      limit: Number.isFinite(limit) ? limit : 20,
    }) };
  },

  /**
   * 手动测试邮件：只入队一封 kind=test 的记录。
   * 真正发出需要通知工作器在跑（WORKBENCH_NOTIFY_WORKER=1）；未启动时它会停在 pending。
   */
  async queueTestEmail({ pool }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "settings");
    const { queueTestEmail } = await import("./modules/notifications/email-service.js");
    return { status: 202, data: await queueTestEmail(pool) };
  },

  async retryEmailDelivery({ pool, params }: Ctx) {
    await assertWorkbenchWriteAllowed(pool, "settings");
    const id = params.id ?? "";
    if (!/^\d+$/u.test(id)) throw apiErrors.badRequest("id 必须是数字");
    const { retryEmailDelivery } = await import("./modules/notifications/email-service.js");
    return { data: await retryEmailDelivery(pool, id) };
  },

  async history({ pool, query }: Ctx) {
    const limit = query.get("limit") ? Number(query.get("limit")) : 20;
    return { data: await deliveryHistory(pool, Number.isFinite(limit) ? limit : 20) };
  },
};
