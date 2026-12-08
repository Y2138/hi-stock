// 消息设置：读写旧库已有的 notification_setting / email_notification_setting。
// 规范：读取接口只返回配置状态，任何密钥/Webhook 都不回显；保存接口只接收，不回显。
// 旧订阅保留为历史：只有已核一一对应的新任务才标 mapped，其余标 paused，不猜、不自动发。
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { assertWorkbenchWriteAllowed } from "./write-guard.js";
import { SCHEDULED_TASK_CODES } from "../../scheduler/task-catalog.js";

export type NotificationDb = Pick<pg.Pool | pg.PoolClient, "query">;

/** 旧订阅 → 新任务目录：只登记已核实的对应关系，当前没有可确认的一一对应。 */
export const OLD_TO_NEW_SUBSCRIPTION: Record<string, string> = {};

/** 待核候选：列出来供人工确认，不当作已迁移，也不会据此发送。 */
export const SUBSCRIPTION_CANDIDATES: Record<string, { new_code: string; note: string }> = {
  pre_market_news_scan: { new_code: "market_news_preopen", note: "新任务仍待接入，语义待核" },
  nightly_sector_opportunity_scan: { new_code: "workbench_sector_analysis", note: "机制不同（策略扫描 vs Agent 板块结论），待核" },
};

export interface SubscriptionStatus {
  old_code: string;
  status: "mapped" | "candidate" | "paused";
  new_code: string | null;
  note: string | null;
}

/**
 * 订阅码的迁移状态：新任务目录里的码本身就是 mapped（原生新订阅），
 * 旧码按已核对应关系标 mapped/candidate，其余 paused。
 */
export function subscriptionStatuses(
  codes: string[],
  scheduled: ReadonlySet<string> = SCHEDULED_TASK_CODES,
): SubscriptionStatus[] {
  return codes.map((oldCode) => {
    if (scheduled.has(oldCode)) {
      return { old_code: oldCode, status: "mapped" as const, new_code: oldCode, note: "新任务订阅" };
    }
    const mapped = OLD_TO_NEW_SUBSCRIPTION[oldCode];
    if (mapped) return { old_code: oldCode, status: "mapped" as const, new_code: mapped, note: null };
    const candidate = SUBSCRIPTION_CANDIDATES[oldCode];
    if (candidate) {
      return { old_code: oldCode, status: "candidate" as const, new_code: candidate.new_code, note: candidate.note };
    }
    return { old_code: oldCode, status: "paused" as const, new_code: null, note: "无等价新任务，保留历史、不迁移也不发送" };
  });
}

export interface ChannelStatus {
  enabled: boolean;
  revision: number;
  configured: boolean;
  updated_at: string;
}

export interface FeishuSettingsView {
  main: ChannelStatus;
  personal: ChannelStatus;
  strategy: ChannelStatus;
  subscriptions: SubscriptionStatus[];
  alerts: string[];
}

export interface EmailSettingsView {
  enabled: boolean;
  revision: number;
  configured: boolean;
  smtp_host: string | null;
  smtp_port: number | null;
  smtp_secure: boolean;
  smtp_user: string | null;
  from_address: string | null;
  recipients: string[];
  subscriptions: SubscriptionStatus[];
  alerts: string[];
  updated_at: string;
}

const NOTIF_SAFE = `
  enabled,
  (webhook IS NOT NULL AND length(webhook) > 0) AS webhook_configured,
  (sign_secret IS NOT NULL AND length(sign_secret) > 0) AS secret_configured,
  revision, updated_at,
  personal_enabled,
  (personal_webhook IS NOT NULL AND length(personal_webhook) > 0) AS personal_configured,
  (personal_sign_secret IS NOT NULL AND length(personal_sign_secret) > 0) AS personal_secret_configured,
  personal_revision,
  strategy_enabled,
  (strategy_webhook IS NOT NULL AND length(strategy_webhook) > 0) AS strategy_configured,
  (strategy_sign_secret IS NOT NULL AND length(strategy_sign_secret) > 0) AS strategy_secret_configured,
  strategy_revision,
  job_codes, alert_codes`;

interface NotifRow {
  enabled: boolean;
  webhook_configured: boolean;
  secret_configured: boolean;
  revision: number;
  updated_at: string;
  personal_enabled: boolean;
  personal_configured: boolean;
  personal_secret_configured: boolean;
  personal_revision: number;
  strategy_enabled: boolean;
  strategy_configured: boolean;
  strategy_secret_configured: boolean;
  strategy_revision: number;
  job_codes: string[] | null;
  alert_codes: string[] | null;
}

const EMAIL_SAFE = `
  enabled, revision, updated_at, smtp_host, smtp_port, smtp_secure, smtp_user, from_address,
  recipients, job_codes, alert_codes,
  (smtp_password IS NOT NULL AND length(smtp_password) > 0) AS password_configured`;

interface EmailRow {
  enabled: boolean;
  revision: number;
  updated_at: string;
  smtp_host: string | null;
  smtp_port: number | null;
  smtp_secure: boolean;
  smtp_user: string | null;
  from_address: string | null;
  recipients: string[] | null;
  job_codes: string[] | null;
  alert_codes: string[] | null;
  password_configured: boolean;
}

/** 读取飞书设置：只回状态与订阅迁移状态，Webhook/签名密钥一律不出库。 */
export async function getFeishuSettings(db: NotificationDb): Promise<FeishuSettingsView> {
  const { rows } = await db.query<NotifRow>(`SELECT ${NOTIF_SAFE} FROM notification_setting WHERE singleton = true`);
  const row = rows[0];
  if (!row) {
    const empty: ChannelStatus = { enabled: false, revision: 0, configured: false, updated_at: new Date(0).toISOString() };
    return { main: empty, personal: { ...empty }, strategy: { ...empty }, subscriptions: [], alerts: [] };
  }
  return {
    main: {
      enabled: row.enabled, revision: row.revision,
      configured: row.webhook_configured, updated_at: new Date(row.updated_at).toISOString(),
    },
    personal: {
      enabled: row.personal_enabled, revision: row.personal_revision,
      configured: row.personal_configured, updated_at: new Date(row.updated_at).toISOString(),
    },
    strategy: {
      enabled: row.strategy_enabled, revision: row.strategy_revision,
      configured: row.strategy_configured, updated_at: new Date(row.updated_at).toISOString(),
    },
    subscriptions: subscriptionStatuses(row.job_codes ?? []),
    alerts: row.alert_codes ?? [],
  };
}

export async function getEmailSettings(db: NotificationDb): Promise<EmailSettingsView> {
  const { rows } = await db.query<EmailRow>(`SELECT ${EMAIL_SAFE} FROM email_notification_setting WHERE singleton = true`);
  const row = rows[0];
  if (!row) {
    return {
      enabled: false, revision: 0, configured: false, smtp_host: null, smtp_port: null, smtp_secure: true,
      smtp_user: null, from_address: null, recipients: [], subscriptions: [], alerts: [], updated_at: new Date(0).toISOString(),
    };
  }
  return {
    enabled: row.enabled, revision: row.revision, configured: row.password_configured,
    smtp_host: row.smtp_host, smtp_port: row.smtp_port, smtp_secure: row.smtp_secure,
    smtp_user: row.smtp_user, from_address: row.from_address,
    recipients: row.recipients ?? [],
    subscriptions: subscriptionStatuses(row.job_codes ?? []),
    alerts: row.alert_codes ?? [],
    updated_at: new Date(row.updated_at).toISOString(),
  };
}

const SECRET_FIELD_NAMES = new Set([
  "webhook", "sign_secret", "personal_webhook", "personal_sign_secret",
  "strategy_webhook", "strategy_sign_secret", "smtp_password",
]);

/** 日志/审计只写字段名与动作，不写值。 */
export function describeSecretChanges(names: string[]): string {
  return names.map((name) => {
    if (!SECRET_FIELD_NAMES.has(name)) return name;
    return `${name}`;
  }).join(",");
}

/** 密钥字段：未提交=保留；null=清除；空字符串=保持原值；其它=替换。 */
function resolveSecret(value: string | null | undefined, current: string | null): string | null {
  if (value === undefined) return current;
  if (value === null) return null;
  const text = value.trim();
  return text.length > 0 ? text : current;
}

export interface FeishuPatch {
  enabled?: boolean;
  webhook?: string | null;
  sign_secret?: string | null;
  personal_enabled?: boolean;
  personal_webhook?: string | null;
  personal_sign_secret?: string | null;
  strategy_enabled?: boolean;
  strategy_webhook?: string | null;
  strategy_sign_secret?: string | null;
  /** 乐观并发：带上读到的 revision，冲突就拒绝，避免覆盖别人的修改。 */
  base_revision?: number;
}

interface FeishuRow {
  enabled: boolean;
  webhook: string | null;
  sign_secret: string | null;
  personal_enabled: boolean;
  personal_webhook: string | null;
  personal_sign_secret: string | null;
  strategy_enabled: boolean;
  strategy_webhook: string | null;
  strategy_sign_secret: string | null;
  revision: number;
  personal_revision: number;
  strategy_revision: number;
}

/**
 * 飞书设置 PATCH：没提交的字段一律保留。
 * 显式清除用 null；空字符串按“保持原值”处理，避免前端空输入框把配置清空。
 */
export async function updateFeishuSettings(db: NotificationDb, patch: FeishuPatch): Promise<FeishuSettingsView> {
  await assertWorkbenchWriteAllowed(db as pg.Pool, "settings");
  const client = await (db as pg.Pool).connect();
  try {
    await client.query("BEGIN");
    const current = (await client.query<FeishuRow>(
      `SELECT enabled, webhook, sign_secret, personal_enabled, personal_webhook, personal_sign_secret,
              strategy_enabled, strategy_webhook, strategy_sign_secret, revision, personal_revision, strategy_revision
         FROM notification_setting WHERE singleton = true FOR UPDATE`)).rows[0];
    if (patch.base_revision !== undefined) {
      const now = current?.revision ?? 0;
      if (now !== patch.base_revision) {
        throw new ApiError(409, "REVISION_CONFLICT", `飞书设置已被修改（当前 revision ${now}），请刷新后重试`);
      }
    }
    const next = {
      enabled: patch.enabled ?? current?.enabled ?? false,
      webhook: resolveSecret(patch.webhook, current?.webhook ?? null),
      sign_secret: resolveSecret(patch.sign_secret, current?.sign_secret ?? null),
      personal_enabled: patch.personal_enabled ?? current?.personal_enabled ?? false,
      personal_webhook: resolveSecret(patch.personal_webhook, current?.personal_webhook ?? null),
      personal_sign_secret: resolveSecret(patch.personal_sign_secret, current?.personal_sign_secret ?? null),
      strategy_enabled: patch.strategy_enabled ?? current?.strategy_enabled ?? false,
      strategy_webhook: resolveSecret(patch.strategy_webhook, current?.strategy_webhook ?? null),
      strategy_sign_secret: resolveSecret(patch.strategy_sign_secret, current?.strategy_sign_secret ?? null),
    };
    // 只在对应通道真的变了才推进版本：空提交或同值提交直接返回当前状态，
    // 避免把旧 worker 用 channel_revision 锁定的排队项冲掉。
    const personalChanged = next.personal_enabled !== (current?.personal_enabled ?? false)
      || next.personal_webhook !== (current?.personal_webhook ?? null)
      || next.personal_sign_secret !== (current?.personal_sign_secret ?? null);
    const strategyChanged = next.strategy_enabled !== (current?.strategy_enabled ?? false)
      || next.strategy_webhook !== (current?.strategy_webhook ?? null)
      || next.strategy_sign_secret !== (current?.strategy_sign_secret ?? null);
    const mainChanged = next.enabled !== (current?.enabled ?? false)
      || next.webhook !== (current?.webhook ?? null)
      || next.sign_secret !== (current?.sign_secret ?? null);
    if (!personalChanged && !strategyChanged && !mainChanged) {
      await client.query("COMMIT");
      client.release();
      return getFeishuSettings(db);
    }
    // 旧订阅 job_codes 不在这里改：迁移需要逐项核对，页面只展示状态。
    await client.query(
      `INSERT INTO notification_setting
         (singleton, enabled, webhook, sign_secret, personal_enabled, personal_webhook, personal_sign_secret,
          strategy_enabled, strategy_webhook, strategy_sign_secret, revision, personal_revision, strategy_revision, updated_at)
       VALUES (true, $1, $2, $3, $4, $5, $6, $7, $8, $9, 1, 1, 1, now())
       ON CONFLICT (singleton) DO UPDATE SET
         enabled = EXCLUDED.enabled, webhook = $2, sign_secret = $3,
         personal_enabled = EXCLUDED.personal_enabled, personal_webhook = $5, personal_sign_secret = $6,
         strategy_enabled = EXCLUDED.strategy_enabled, strategy_webhook = $8, strategy_sign_secret = $9,
         revision = notification_setting.revision + $10,
         personal_revision = notification_setting.personal_revision + $11,
         strategy_revision = notification_setting.strategy_revision + $12,
         updated_at = now()`,
      [
        next.enabled, next.webhook, next.sign_secret,
        next.personal_enabled, next.personal_webhook, next.personal_sign_secret,
        next.strategy_enabled, next.strategy_webhook, next.strategy_sign_secret,
        mainChanged ? 1 : 0, personalChanged ? 1 : 0, strategyChanged ? 1 : 0,
      ],
    );
    // 凭据变更只作废该通道的排队项，不影响另一通道（与旧实现一致）。
    if (personalChanged) {
      await client.query(`UPDATE notification_delivery SET status='cancelled', lease_until=NULL,
        error='个人消息凭据已变更，请等待新的结果' WHERE channel='personal' AND status IN ('pending','failed')`);
    }
    if (strategyChanged) {
      await client.query(`UPDATE notification_delivery SET status='cancelled', lease_until=NULL,
        error='策略通道凭据已变更，请等待新的任务结果' WHERE channel='strategy' AND status IN ('pending','failed')`);
    }
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
  return getFeishuSettings(db);
}

export interface EmailPatch {
  enabled?: boolean;
  smtp_host?: string | null;
  smtp_port?: number | null;
  smtp_secure?: boolean;
  smtp_user?: string | null;
  smtp_password?: string | null;
  from_address?: string | null;
  recipients?: string[];
  base_revision?: number;
}

function textPatch(value: string | null | undefined, current: string | null): string | null {
  if (value === undefined) return current;
  if (value === null) return null;
  const text = value.trim();
  // 空字符串按“保持原值”，要清除请显式传 null
  return text.length > 0 ? text : current;
}

/** 邮件设置 PATCH：同样只改提交的字段，旧订阅与未提交配置保持不变。 */
export async function updateEmailSettings(db: NotificationDb, patch: EmailPatch): Promise<EmailSettingsView> {
  await assertWorkbenchWriteAllowed(db as pg.Pool, "settings");
  if (patch.smtp_port !== undefined && patch.smtp_port !== null
    && (!Number.isInteger(patch.smtp_port) || patch.smtp_port <= 0 || patch.smtp_port > 65535)) {
    throw new ApiError(400, "BAD_REQUEST", "smtp_port 必须是 1–65535 的整数");
  }
  if (patch.recipients) {
    for (const address of patch.recipients) {
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/u.test(address)) {
        throw new ApiError(400, "BAD_REQUEST", `收件人地址不合法：${address}`);
      }
    }
  }
  const client = await (db as pg.Pool).connect();
  try {
    await client.query("BEGIN");
    const current = (await client.query<{
      enabled: boolean; smtp_host: string | null; smtp_port: number | null; smtp_secure: boolean;
      smtp_user: string | null; smtp_password: string | null; from_address: string | null;
      recipients: string[] | null; revision: number;
    }>(`SELECT enabled, smtp_host, smtp_port, smtp_secure, smtp_user, smtp_password, from_address, recipients, revision
          FROM email_notification_setting WHERE singleton = true FOR UPDATE`)).rows[0];
    if (patch.base_revision !== undefined) {
      const nowRevision = current?.revision ?? 0;
      if (nowRevision !== patch.base_revision) {
        throw new ApiError(409, "REVISION_CONFLICT", `邮件设置已被修改（当前 revision ${nowRevision}），请刷新后重试`);
      }
    }
    const recipients = patch.recipients
      ? [...new Set(patch.recipients.map((item) => item.trim()).filter((item) => item.length > 0))]
      : (current?.recipients ?? []);
    const resolved = {
      enabled: patch.enabled ?? current?.enabled ?? false,
      smtp_host: textPatch(patch.smtp_host, current?.smtp_host ?? null),
      smtp_port: patch.smtp_port === undefined ? (current?.smtp_port ?? null) : patch.smtp_port,
      smtp_secure: patch.smtp_secure ?? current?.smtp_secure ?? true,
      smtp_user: textPatch(patch.smtp_user, current?.smtp_user ?? null),
      smtp_password: resolveSecret(patch.smtp_password, current?.smtp_password ?? null),
      from_address: textPatch(patch.from_address, current?.from_address ?? null),
      recipients,
    };
    // 空提交或同值提交：直接回当前状态，不动 revision（否则会冲掉旧 worker 锁定的排队项）
    const changed = resolved.enabled !== (current?.enabled ?? false)
      || resolved.smtp_host !== (current?.smtp_host ?? null)
      || resolved.smtp_port !== (current?.smtp_port ?? null)
      || resolved.smtp_secure !== (current?.smtp_secure ?? true)
      || resolved.smtp_user !== (current?.smtp_user ?? null)
      || resolved.smtp_password !== (current?.smtp_password ?? null)
      || resolved.from_address !== (current?.from_address ?? null)
      || JSON.stringify(resolved.recipients) !== JSON.stringify(current?.recipients ?? []);
    if (!changed) {
      await client.query("COMMIT");
      client.release();
      return getEmailSettings(db);
    }
    await client.query(
      `INSERT INTO email_notification_setting
         (singleton, enabled, smtp_host, smtp_port, smtp_secure, smtp_user, smtp_password, from_address, recipients, revision, updated_at)
       VALUES (true, $1, $2, $3, $4, $5, $6, $7, $8::text[], 1, now())
       ON CONFLICT (singleton) DO UPDATE SET
         enabled = EXCLUDED.enabled, smtp_host = $2, smtp_port = $3, smtp_secure = $4,
         smtp_user = $5, smtp_password = $6, from_address = $7, recipients = $8::text[],
         revision = email_notification_setting.revision + 1, updated_at = now()`,
      [
        resolved.enabled, resolved.smtp_host, resolved.smtp_port, resolved.smtp_secure,
        resolved.smtp_user, resolved.smtp_password, resolved.from_address, resolved.recipients,
      ],
    );
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
  return getEmailSettings(db);
}

/** 投递历史：只读，用于确认旧通道确实在工作；不触发任何发送。 */
export interface DeliveryRecord {
  channel: "feishu_main" | "feishu_personal" | "feishu_strategy" | "email";
  status: string;
  sent_at: string | null;
  output_id: string | null;
  /** 邮件有主题，飞书没有。 */
  subject: string | null;
}

const FEISHU_CHANNEL_LABEL: Record<string, DeliveryRecord["channel"]> = {
  main: "feishu_main",
  personal: "feishu_personal",
  strategy: "feishu_strategy",
};

/**
 * 投递历史：飞书走 notification_delivery，邮件走 email_delivery，两张表合并按时间倒序。
 * 只读，不触发发送。
 */
export async function deliveryHistory(db: NotificationDb, limit = 20): Promise<DeliveryRecord[]> {
  const capped = Math.min(Math.max(limit, 1), 100);
  const feishu = await db.query<{ channel: string | null; status: string; sent_at: string | null; output_id: string | null; created_at: string }>(
    `SELECT channel, status, sent_at::text, output_id::text, created_at::text
       FROM notification_delivery ORDER BY id DESC LIMIT $1`, [capped]);
  const email = await db.query<{ status: string; sent_at: string | null; output_id: string | null; subject: string | null; created_at: string }>(
    `SELECT status, sent_at::text, output_id::text, subject, created_at::text
       FROM email_delivery ORDER BY id DESC LIMIT $1`, [capped]);
  const merged: Array<DeliveryRecord & { sort_at: string }> = [
    ...feishu.rows.map((row) => ({
      channel: FEISHU_CHANNEL_LABEL[row.channel ?? "main"] ?? "feishu_main",
      status: row.status,
      sent_at: row.sent_at,
      output_id: row.output_id,
      subject: null,
      sort_at: row.sent_at ?? row.created_at,
    })),
    ...email.rows.map((row) => ({
      channel: "email" as const,
      status: row.status,
      sent_at: row.sent_at,
      output_id: row.output_id,
      subject: row.subject,
      sort_at: row.sent_at ?? row.created_at,
    })),
  ];
  merged.sort((a, b) => (a.sort_at < b.sort_at ? 1 : a.sort_at > b.sort_at ? -1 : 0));
  return merged.slice(0, capped).map(({ sort_at: _sortAt, ...rest }) => rest);
}

/** 供字段级校验复用的密钥字段名。 */
export function isSecretField(name: string): boolean {
  return SECRET_FIELD_NAMES.has(name);
}

/** 允许订阅推送的新任务：只认登记过的新任务 + 已核对应关系（当前为空）。 */
function isSubscribableTaskCode(code: string, scheduled: Set<string>): boolean {
  if (scheduled.has(code)) return true;
  return Object.values(OLD_TO_NEW_SUBSCRIPTION).includes(code);
}

export interface SubscriptionUpdateInput {
  add?: string[];
  remove?: string[];
  /** conclusion=任务结论订阅（job_codes）；alert=失败/缺口告警订阅（alert_codes）。 */
  event?: "conclusion" | "alert";
}

export interface SubscriptionUpdateResult {
  added: string[];
  removed: string[];
  skipped: Array<{ code: string; reason: string }>;
  subscriptions: SubscriptionStatus[];
  /** 告警订阅当前值（event=alert 时返回，否则为空数组）。 */
  alerts: string[];
}

/**
 * 新任务订阅编辑：只接受新任务目录里的 code；旧码（未映射）原样保留为历史，既不删也不发。
 * 订阅匹配在投递时按 task code 判定，未订阅的任务不会发送。
 */
export async function updateTaskSubscriptions(
  db: NotificationDb,
  input: SubscriptionUpdateInput,
  scheduled: Set<string>,
  channel: "feishu" | "email" = "feishu",
): Promise<SubscriptionUpdateResult> {
  await assertWorkbenchWriteAllowed(db as pg.Pool, "settings");
  const table = channel === "email" ? "email_notification_setting" : "notification_setting";
  const event = input.event ?? "conclusion";
  const columns = event === "alert" ? "alert_codes" : "job_codes";
  const current = (await db.query<{ job_codes: string[] | null; alert_codes: string[] | null }>(
    `SELECT job_codes, alert_codes FROM ${table} WHERE singleton = true`)).rows[0];
  const existing = (event === "alert" ? current?.alert_codes : current?.job_codes) ?? [];
  const add = [...new Set((input.add ?? []).map((code) => code.trim()).filter(Boolean))];
  const remove = new Set((input.remove ?? []).map((code) => code.trim()).filter(Boolean));
  const skipped: Array<{ code: string; reason: string }> = [];
  const added: string[] = [];
  for (const code of add) {
    if (!isSubscribableTaskCode(code, scheduled)) {
      skipped.push({ code, reason: "不是已登记的新任务，不能订阅" });
      continue;
    }
    if (existing.includes(code)) continue;
    added.push(code);
  }
  // 旧码保留：未映射的订阅不删除，只是永远不会匹配到新任务
  const preserved = existing.filter((code) => !scheduled.has(code) || !remove.has(code));
  const next = [...new Set([...preserved, ...added])];
  const removed = [...remove].filter((code) => existing.includes(code));
  await db.query(
    `UPDATE ${table} SET ${columns} = $1::text[], updated_at = now() WHERE singleton = true`,
    [next],
  );
  // 取消订阅只作废该通道里被移除任务的排队项：不推进 revision，其他任务的待发记录不受影响
  if (removed.length > 0) {
    if (channel === "email") {
      // 告警与结论各自作废：取消结论订阅不影响已排队的失败告警，反之亦然
      await db.query(
        `UPDATE email_delivery SET status = 'cancelled', lease_until = NULL,
           error = '已取消该任务的邮件订阅'
         WHERE status IN ('pending', 'failed') AND task_code = ANY($1::text[])
           AND kind = $2`,
        [removed, event === "alert" ? "alert" : "agent_result"],
      );
    } else {
      await db.query(
        `UPDATE notification_delivery SET status = 'cancelled', lease_until = NULL,
           error = '已取消该任务的消息订阅'
         WHERE status IN ('pending', 'failed')
           AND CASE WHEN $2::text = 'alert' THEN kind = 'alert:' || ANY($1::text[])
                    ELSE kind = ANY($1::text[]) END`,
        [removed, event]);
    }
  }
  return {
    added, removed, skipped,
    subscriptions: event === "alert" ? [] : subscriptionStatuses(next),
    alerts: event === "alert" ? next : [],
  };
}

export interface LegacyCleanupReport {
  apply: boolean;
  feishu: { deliveries: Record<string, number>; total: number };
  email: { deliveries: Record<string, number>; total: number };
  subscriptions: {
    feishu_before: string[]; feishu_after: string[];
    email_before: string[]; email_after: string[];
  };
}

/**
 * 清理旧订阅的投递历史与已退役订阅关系（用户明确不再需要旧消息历史）。
 * 只动两类对象：两个投递表的旧记录、订阅数组里不在新任务目录中的旧任务码。
 * 通道配置（Webhook/签名/SMTP/收件人/启停）与 revision 一律不动，新任务订阅原样保留。
 */
export async function cleanupLegacyNotifications(
  db: NotificationDb,
  scheduled: ReadonlySet<string>,
  options: { apply: boolean },
): Promise<LegacyCleanupReport> {
  await assertWorkbenchWriteAllowed(db as pg.Pool, "settings");
  const countOf = async (table: "notification_delivery" | "email_delivery") => {
    const groupColumn = table === "notification_delivery" ? "channel" : "kind";
    const rows = (await db.query<{ key: string; n: string }>(
      `SELECT ${groupColumn} AS key, count(*)::text AS n FROM ${table} GROUP BY 1 ORDER BY 1`)).rows;
    const deliveries: Record<string, number> = {};
    let total = 0;
    for (const row of rows) { deliveries[row.key] = Number(row.n); total += Number(row.n); }
    return { deliveries, total };
  };
  const feishu = await countOf("notification_delivery");
  const email = await countOf("email_delivery");
  const feishuRow = (await db.query<{ job_codes: string[] | null }>(
    "SELECT job_codes FROM notification_setting WHERE singleton = true")).rows[0];
  const emailRow = (await db.query<{ job_codes: string[] | null }>(
    "SELECT job_codes FROM email_notification_setting WHERE singleton = true")).rows[0];
  const keep = (codes: string[] | null | undefined) => (codes ?? []).filter((code) => scheduled.has(code)).sort();
  const feishuBefore = feishuRow?.job_codes ?? [];
  const emailBefore = emailRow?.job_codes ?? [];
  const feishuAfter = keep(feishuBefore);
  const emailAfter = keep(emailBefore);
  const report: LegacyCleanupReport = {
    apply: options.apply,
    feishu, email,
    subscriptions: {
      feishu_before: feishuBefore, feishu_after: feishuAfter,
      email_before: emailBefore, email_after: emailAfter,
    },
  };
  if (!options.apply) return report;
  const client = options.apply ? await (db as pg.Pool).connect() : null;
  if (!client) return report;
  try {
    await client.query("BEGIN");
    await client.query("DELETE FROM notification_delivery");
    await client.query("DELETE FROM email_delivery");
    if (feishuBefore.length !== feishuAfter.length) {
      await client.query("UPDATE notification_setting SET job_codes = $1::text[], updated_at = now() WHERE singleton = true", [feishuAfter]);
    }
    if (emailBefore.length !== emailAfter.length) {
      await client.query("UPDATE email_notification_setting SET job_codes = $1::text[], updated_at = now() WHERE singleton = true", [emailAfter]);
    }
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK").catch(() => {});
    throw error;
  } finally {
    client.release();
  }
  return report;
}
