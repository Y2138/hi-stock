// 邮件投递：独立于飞书通道的 SMTP 发送、入队、租约重试与投递记录。
// 只做出站邮件；密码只从 PostgreSQL 读，回调与日志不带主机、账号、收件人或密码。
// 新工作台按「任务结论」入队（event_key 去重），不再依赖旧 job_run_output。
import MarkdownIt from "markdown-it";
import nodemailer from "nodemailer";
import type pg from "pg";
import { ApiError } from "../../http/router.js";
import { shouldEnqueueTaskConclusion } from "./service.js";

export type EmailDb = Pick<pg.Pool | pg.PoolClient, "query">;

const MAX_ATTEMPTS = 3;
const RETRY_DELAYS_SECONDS = [60, 300];
const LEASE_SECONDS = 60;

export const TEST_EMAIL_SUBJECT = "hi-stock 邮件推送测试";
export const TEST_EMAIL_CONTENT = [
  "hi-stock 邮件推送测试",
  "这是一条连接验证消息，不包含持仓、标的池或任务内容。",
  "收到此邮件表示当前 SMTP 配置可用。",
].join("\n");

export interface EmailMessage {
  host: string;
  port: number;
  secure: boolean;
  user: string;
  password: string;
  from: string;
  to: string[];
  subject: string;
  text: string;
  html: string;
}

export type EmailSender = (message: EmailMessage) => Promise<void>;

export interface EmailDeliveryRow {
  id: string;
  task_code: string | null;
  event_key: string | null;
  kind: string;
  subject: string;
  status: string;
  attempts: number;
  error: string | null;
  created_at: string;
  sent_at: string | null;
  next_attempt_at: string;
}

function escapeHtml(text: string): string {
  return text
    .replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}

const EMAIL_BODY_FONT = `-apple-system,BlinkMacSystemFont,'Segoe UI','PingFang SC','Hiragino Sans GB','Microsoft YaHei',sans-serif`;
const EMAIL_ELEMENT_STYLES: Record<string, string> = {
  h1: "margin:22px 0 12px;font-size:20px;font-weight:700;line-height:1.4;color:#3d362e;",
  h2: "margin:20px 0 10px;font-size:17px;font-weight:700;line-height:1.4;color:#3d362e;padding-bottom:6px;border-bottom:1px solid #e7ddcd;",
  h3: "margin:16px 0 8px;font-size:15px;font-weight:600;line-height:1.4;color:#3d362e;",
  p: "margin:8px 0;",
  ul: "margin:8px 0;padding-left:22px;",
  ol: "margin:8px 0;padding-left:22px;",
  li: "margin:4px 0;",
  table: "margin:12px 0;border-collapse:collapse;width:100%;font-size:13px;line-height:1.6;",
  th: "border:1px solid #e7ddcd;background:#f3ede1;padding:6px 10px;text-align:left;font-weight:600;color:#3d362e;",
  td: "border:1px solid #e7ddcd;padding:6px 10px;color:#3d362e;",
  blockquote: "margin:12px 0;padding:10px 14px;border-left:3px solid #e8833a;background:#fdf0e3;color:#6f665a;",
  strong: "font-weight:700;color:#3d362e;",
  em: "font-style:italic;",
  pre: "margin:12px 0;padding:12px 14px;background:#f3ede1;border-radius:8px;overflow-x:auto;",
  code: "font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:#f3ede1;border-radius:4px;padding:1px 5px;font-size:12.5px;color:#8a4d1c;",
};
const EMAIL_LINK_STYLE = "color:#cf6a22;text-decoration:underline;word-break:break-all;";
const emailMarkdown = new MarkdownIt({ html: false, linkify: true, breaks: false, typographer: false });
const styledOpen = (tokens: Array<{ tag: string }>, idx: number): string => {
  const tag = tokens[idx]!.tag;
  const style = EMAIL_ELEMENT_STYLES[tag];
  return style ? `<${tag} style="${style}">` : `<${tag}>`;
};
for (const rule of [
  "heading_open", "paragraph_open", "bullet_list_open", "ordered_list_open", "list_item_open",
  "strong_open", "em_open", "blockquote_open", "table_open", "th_open", "td_open",
]) {
  emailMarkdown.renderer.rules[rule] = styledOpen;
}
emailMarkdown.renderer.rules.hr = () => "<hr style=\"margin:18px 0;border:none;border-top:1px solid #e7ddcd;\">";
emailMarkdown.renderer.rules.code_inline = (tokens, idx) =>
  `<code style="${EMAIL_ELEMENT_STYLES.code}">${escapeHtml(tokens[idx]!.content)}</code>`;
const renderCodeBlock = (tokens: { [index: number]: { content: string } }, idx: number): string =>
  `<pre style="${EMAIL_ELEMENT_STYLES.pre}"><code style="font-family:inherit;background:transparent;padding:0;color:#3d362e">${escapeHtml(tokens[idx]!.content)}</code></pre>`;
emailMarkdown.renderer.rules.fence = renderCodeBlock;
emailMarkdown.renderer.rules.code_block = renderCodeBlock;
emailMarkdown.renderer.rules.link_open = (tokens, idx) =>
  `<a href="${escapeHtml(String(tokens[idx]!.attrGet("href") ?? ""))}" style="${EMAIL_LINK_STYLE}">`;

/** 邮件正文：纯文本保留 Markdown 原文，HTML 用 markdown-it 渲染为内联样式的整页文档。 */
export function renderEmailBody(content: string, footer: string): { text: string; html: string } {
  const body = content.trim();
  const text = `${body}\n\n${footer}`;
  const html = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>hi-stock 工作台</title>
</head>
<body style="margin:0;padding:0;background:#faf6ef;">
<div style="max-width:720px;margin:0 auto;padding:24px 16px;">
<div style="background:#ffffff;border:1px solid #e7ddcd;border-radius:10px;padding:28px 30px;font:14px/1.75 ${EMAIL_BODY_FONT};color:#3d362e;word-break:break-word;">
${emailMarkdown.render(body)}
<div style="margin-top:26px;padding-top:14px;border-top:1px solid #e7ddcd;font-size:12px;line-height:1.7;color:#a2988a;">${escapeHtml(footer).replace(/\n/g, "<br>")}</div>
</div>
</div>
</body>
</html>`;
  return { text, html };
}

function emailFooter(taskCode: string | null, targetDate: string | null): string {
  return [
    "——",
    "本邮件由 hi-stock 工作台自动发送，是系统生成的结论，不代表策略发布或交易执行。",
    ...(taskCode ? [`任务 ${taskCode}｜目标日 ${targetDate ?? "—"}｜详情见本机工作台。`] : []),
  ].join("\n");
}

export const sendSmtpEmail: EmailSender = async (message) => {
  const transport = nodemailer.createTransport({
    host: message.host,
    port: message.port,
    secure: message.secure,
    requireTLS: !message.secure,
    auth: { user: message.user, pass: message.password },
    tls: { minVersion: "TLSv1.2" },
    connectionTimeout: 15_000,
    greetingTimeout: 15_000,
    socketTimeout: 20_000,
    pool: false,
  });
  try {
    await transport.sendMail({
      from: message.from,
      to: message.to.join(", "),
      subject: message.subject,
      text: message.text,
      html: message.html,
    });
  } finally {
    transport.close();
  }
};

class EmailDeliveryError extends Error {
  constructor(message: string, readonly retryable: boolean) { super(message); }
}

/** 失败原因脱敏：只留固定文案与 SMTP 响应码，不回显主机、账号、密码或收件人。 */
export function classifyEmailError(error: unknown): EmailDeliveryError {
  if (error instanceof EmailDeliveryError) return error;
  const code = (error as { code?: unknown } | null)?.code;
  const responseCode = (error as { responseCode?: unknown } | null)?.responseCode;
  if (code === "EAUTH") return new EmailDeliveryError("邮件服务器认证失败，请检查账号与专用密码", false);
  if (code === "EENVELOPE" || code === "EMESSAGE") return new EmailDeliveryError("邮件地址或内容被服务器拒绝", false);
  if (code === "ETLS" || code === "EPROTOCOL" || code === "ERR_TLS_CERT_ALTNAME_INVALID" || code === "CERT_HAS_EXPIRED") {
    return new EmailDeliveryError("邮件服务器 TLS 证书或握手失败", false);
  }
  if (code === "ETIMEDOUT" || code === "ECONNECTION" || code === "ESOCKET" || code === "EDNS") {
    return new EmailDeliveryError("邮件服务器连接超时或不可达", true);
  }
  if (typeof responseCode === "number" && Number.isInteger(responseCode)) {
    return new EmailDeliveryError(`邮件服务器拒绝发送（响应码 ${responseCode}）`, responseCode >= 400 && responseCode < 500);
  }
  return new EmailDeliveryError("邮件发送失败", true);
}

const SMTP_READY = `s.smtp_host IS NOT NULL AND s.smtp_port IS NOT NULL AND s.smtp_user IS NOT NULL
  AND s.smtp_password IS NOT NULL AND s.from_address IS NOT NULL
  AND s.recipients IS NOT NULL AND cardinality(s.recipients) > 0`;

/** 邮件结论订阅资格（与入队判定同一口径）：只回答"现在是否订阅"，不入队。 */
export async function emailConclusionSubscribed(db: EmailDb, taskCode: string): Promise<boolean> {
  const setting = (await db.query<{ enabled: boolean; job_codes: string[] }>(
    `SELECT s.enabled, s.job_codes
       FROM email_notification_setting s WHERE s.singleton AND ${SMTP_READY}`)).rows[0];
  return Boolean(setting?.enabled) && setting!.job_codes.includes(taskCode);
}

export interface EmailConclusionInput {
  /** 事件键：正式产物按「任务 + 目标日 + 摘要」去重。 */
  event_key: string;
  task_code: string;
  subject: string;
  content: string;
  target_date?: string | null;
  /** 与飞书共用同一门禁：两渠道不能一边判一边不判。 */
  generator: "model" | "stub";
  formal: boolean;
}

/**
 * 任务结论入队：只有启用、配置完整、且当前订阅包含该任务码时才入队。
 * 返回是否真的新建了投递行；未订阅/未启用不算失败，也不重试。
 */
export async function enqueueTaskConclusionEmail(db: EmailDb, input: EmailConclusionInput): Promise<boolean> {
  // 与飞书同一门禁：替身/非正式产物不入队
  const decision = shouldEnqueueTaskConclusion({ generator: input.generator, formal: input.formal, summary: input.content });
  if (!decision.queue) return false;
  const setting = (await db.query<{ enabled: boolean; revision: number; job_codes: string[] }>(
    `SELECT s.enabled, s.revision, s.job_codes
       FROM email_notification_setting s WHERE s.singleton AND ${SMTP_READY}`)).rows[0];
  if (!setting || !setting.enabled) return false;
  if (!setting.job_codes.includes(input.task_code)) return false;
  if (!input.content.trim()) return false;
  const inserted = await db.query(
    `INSERT INTO email_delivery (kind, task_code, event_key, subject, content, target_date, channel_revision)
     VALUES ('agent_result', $1, $2, $3, $4, $5::date, $6)
     ON CONFLICT (event_key) WHERE event_key IS NOT NULL DO NOTHING`,
    [input.task_code, input.event_key, input.subject.slice(0, 200), input.content,
      input.target_date ?? null, setting.revision],
  );
  return (inserted.rowCount ?? 0) > 0;
}

/**
 * 失败/缺口告警入队：独立事件（kind=alert），按 alert_codes 订阅判定。
 * 只对真的有缺口的终态入队；事件键含目标日与缺口摘要，重试不重发。
 */
export async function enqueueTaskAlertEmail(
  db: EmailDb,
  input: { code: string; target_date: string; title: string; status: string; gaps: string[] },
): Promise<boolean> {
  if (!input.gaps.length) return false;
  const setting = (await db.query<{ enabled: boolean; revision: number; alert_codes: string[] }>(
    `SELECT s.enabled, s.revision, s.alert_codes
       FROM email_notification_setting s WHERE s.singleton AND ${SMTP_READY}`)).rows[0];
  if (!setting || !setting.enabled) return false;
  if (!setting.alert_codes.includes(input.code)) return false;
  const digest = input.gaps.join("|");
  const eventKey = `alert:${input.code}:${input.target_date}:${input.status}:${digest.length}:${digest.slice(0, 64)}`;
  const content = `${input.title}\n${input.target_date}\n\n状态 ${input.status}\n\n${input.gaps.map((gap) => `- ${gap}`).join("\n")}`;
  const inserted = await db.query(
    `INSERT INTO email_delivery (kind, task_code, event_key, subject, content, target_date, channel_revision)
     VALUES ('alert', $1, $2, $3, $4, $5::date, $6)
     ON CONFLICT (event_key) WHERE event_key IS NOT NULL DO NOTHING`,
    [input.code, eventKey, `任务异常｜${input.title}｜${input.target_date}`, content,
      input.target_date, setting.revision],
  );
  return (inserted.rowCount ?? 0) > 0;
}

/** 一次最多发一封：数据库租约防并发；过期、配置变更、关闭或取消订阅的直接作废。 */
export async function deliverNextEmail(pool: pg.Pool, send: EmailSender = sendSmtpEmail): Promise<boolean> {
  await pool.query(
    `UPDATE email_delivery d SET status = 'cancelled', lease_until = NULL,
       error = '邮件过期、配置变更、邮件通知关闭或已取消订阅'
      FROM email_notification_setting s
     WHERE s.singleton
       AND (d.status IN ('pending', 'failed') OR (d.status = 'sending' AND d.lease_until <= now()))
       AND (
         d.created_at <= now() - interval '1 day'
         OR d.channel_revision <> s.revision
         OR (d.kind IN ('agent_result', 'alert') AND NOT s.enabled)
         OR (d.kind = 'agent_result' AND (d.task_code IS NULL OR NOT (d.task_code = ANY(s.job_codes))))
         OR (d.kind = 'alert' AND (d.task_code IS NULL OR NOT (d.task_code = ANY(s.alert_codes))))
       )`,
  );
  await pool.query(
    `UPDATE email_delivery SET status = 'failed', lease_until = NULL, error = '发送中断且已达到重试上限'
      WHERE status = 'sending' AND lease_until <= now() AND attempts >= $1`,
    [MAX_ATTEMPTS],
  );
  const claimed = await pool.query<{
    id: string; kind: string; subject: string; content: string; attempts: number;
    task_code: string | null; target_date: string | null;
    smtp_host: string; smtp_port: number; smtp_secure: boolean; smtp_user: string; smtp_password: string;
    from_address: string; recipients: string[];
  }>(
    `WITH candidate AS (
       SELECT d.id FROM email_delivery d CROSS JOIN email_notification_setting s
        WHERE s.singleton AND ${SMTP_READY}
          AND d.channel_revision = s.revision AND d.attempts < $1
          AND (d.kind = 'test' OR (d.kind IN ('agent_result', 'alert') AND s.enabled))
          AND ((d.status = 'pending' AND d.next_attempt_at <= now())
            OR (d.status = 'sending' AND d.lease_until <= now()))
        ORDER BY d.next_attempt_at, d.id
        FOR UPDATE OF d SKIP LOCKED LIMIT 1
     )
     UPDATE email_delivery d SET status = 'sending', attempts = d.attempts + 1,
            lease_until = now() + ($2::int * interval '1 second')
       FROM candidate c, email_notification_setting s
      WHERE d.id = c.id AND s.singleton
      RETURNING d.id::text, d.kind, d.subject, d.content, d.attempts, d.task_code,
        d.target_date::text AS target_date,
        s.smtp_host, s.smtp_port, s.smtp_secure, s.smtp_user, s.smtp_password,
        s.from_address, s.recipients`,
    [MAX_ATTEMPTS, LEASE_SECONDS],
  );
  const item = claimed.rows[0];
  if (!item) return false;
  try {
    const body = renderEmailBody(
      item.content,
      item.kind === "test"
        ? "——\n本邮件为 hi-stock 邮件通道连接测试，不含持仓或任务内容。"
        : emailFooter(item.task_code, item.target_date),
    );
    await send({
      host: item.smtp_host, port: item.smtp_port, secure: item.smtp_secure,
      user: item.smtp_user, password: item.smtp_password,
      from: item.from_address, to: item.recipients,
      subject: item.subject, text: body.text, html: body.html,
    });
    await pool.query(
      `UPDATE email_delivery SET status = 'sent', sent_at = now(), lease_until = NULL, error = NULL
        WHERE id = $1 AND status = 'sending' AND attempts = $2`,
      [item.id, item.attempts],
    );
  } catch (error) {
    const failure = classifyEmailError(error);
    const retry = failure.retryable && item.attempts < MAX_ATTEMPTS;
    await pool.query(
      `UPDATE email_delivery SET status = $2, error = $3, lease_until = NULL,
         next_attempt_at = now() + ($4::int * interval '1 second')
       WHERE id = $1 AND status = 'sending' AND attempts = $5`,
      [item.id, retry ? "pending" : "failed", failure.message,
        RETRY_DELAYS_SECONDS[Math.min(item.attempts - 1, RETRY_DELAYS_SECONDS.length - 1)], item.attempts],
    );
  }
  return true;
}

const DELIVERY_COLUMNS = `d.id::text, d.task_code, d.event_key, d.kind, d.subject, d.status,
  d.attempts, d.error, d.created_at, d.sent_at, d.next_attempt_at`;

export async function listEmailDeliveries(
  db: EmailDb,
  query: { before?: string; status?: string; limit?: number } = {},
): Promise<{ items: EmailDeliveryRow[]; next_cursor: string | null }> {
  const limit = Math.min(Math.max(query.limit ?? 20, 1), 50);
  const result = await db.query<EmailDeliveryRow>(
    `SELECT ${DELIVERY_COLUMNS} FROM email_delivery d
      WHERE ($1::bigint IS NULL OR d.id < $1) AND ($2::text IS NULL OR d.status = $2)
      ORDER BY d.id DESC LIMIT $3`,
    [query.before ?? null, query.status ?? null, limit + 1],
  );
  const items = result.rows.slice(0, limit);
  return { items, next_cursor: result.rows.length > limit ? items.at(-1)!.id : null };
}

/** 手动测试邮件：只入队一封 kind=test 的记录，由工作器真的发出。 */
export async function queueTestEmail(db: EmailDb): Promise<EmailDeliveryRow> {
  const inserted = await db.query<{ id: string }>(
    `INSERT INTO email_delivery (kind, subject, content, channel_revision)
     SELECT 'test', $1, $2, revision FROM email_notification_setting s
      WHERE s.singleton AND ${SMTP_READY}
     RETURNING id::text`,
    [TEST_EMAIL_SUBJECT, TEST_EMAIL_CONTENT],
  );
  const id = inserted.rows[0]?.id;
  if (!id) throw new ApiError(400, "EMAIL_NOT_CONFIGURED", "请先保存完整的 SMTP 邮件配置（主机、端口、账号、密码、发件人、收件人）");
  const row = (await db.query<EmailDeliveryRow>(
    `SELECT ${DELIVERY_COLUMNS} FROM email_delivery d WHERE d.id = $1::bigint`, [id])).rows[0]!;
  return row;
}

/** 失败重试：只允许一天内、当前配置版本下、仍然订阅的失败记录。 */
export async function retryEmailDelivery(db: EmailDb, id: string): Promise<EmailDeliveryRow> {
  const result = await db.query(
    `UPDATE email_delivery d SET status = 'pending', attempts = 0,
       next_attempt_at = now(), lease_until = NULL, error = NULL
      FROM email_notification_setting s
     WHERE s.singleton AND d.id = $1::bigint AND d.status = 'failed'
       AND d.channel_revision = s.revision AND d.created_at > now() - interval '1 day'
       AND ${SMTP_READY}
       AND (d.kind = 'test' OR (s.enabled AND d.task_code IS NOT NULL AND d.task_code = ANY(s.job_codes)))
     RETURNING d.id::text`,
    [id],
  );
  if (!result.rows[0]) {
    throw new ApiError(409, "EMAIL_RETRY_NOT_ALLOWED",
      "仅可补发一天内、当前配置下仍然订阅的失败邮件；请检查启用状态、任务订阅与配置版本");
  }
  return (await db.query<EmailDeliveryRow>(
    `SELECT ${DELIVERY_COLUMNS} FROM email_delivery d WHERE d.id = $1::bigint`, [id])).rows[0]!;
}

/** 独立邮件投递工作器：与飞书通知工作器互不阻塞，每 5 秒尝试一封。 */
export class EmailNotificationWorker {
  private timer: ReturnType<typeof setTimeout> | null = null;
  private current: Promise<void> | null = null;
  private stopped = true;
  constructor(private readonly pool: pg.Pool) {}
  start(): void {
    if (this.stopped) {
      this.stopped = false;
      this.schedule(0);
    }
  }
  private schedule(delay = 5_000): void {
    if (this.stopped) return;
    this.timer = setTimeout(() => {
      this.current = deliverNextEmail(this.pool)
        .then(() => {})
        .catch(() => {
          // 不打印异常细节：连接串与凭据都可能出现在错误里
          console.error("[email] 邮件投递失败，请检查数据库连接与 SMTP 配置");
        })
        .finally(() => {
          this.current = null;
          this.schedule();
        });
      this.timer?.unref();
    }, delay);
  }
  async stop(): Promise<void> {
    this.stopped = true;
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    await this.current;
  }
}
