// 消息设置：只读状态、密钥只写不回显、旧订阅不猜映射。
import { beforeAll, describe, expect, it } from "vitest";
import type pg from "pg";
import {
  describeSecretChanges, getEmailSettings, getFeishuSettings, subscriptionStatuses,
  updateEmailSettings, updateFeishuSettings,
} from "./notification-settings.js";

type QueryResult = { rows: Array<Record<string, unknown>> };

// 写守卫按正式接管放行：库名、oid 与实例信息由假连接给出（接管是唯一的可写模式）
beforeAll(() => {
  process.env.WORKBENCH_MODE = "takeover";
  process.env.WORKBENCH_TAKEOVER_DB = "agent_stub";
  process.env.WORKBENCH_TAKEOVER_DB_OID = "1";
  process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
  process.env.WORKBENCH_WRITE_ENABLED = "1";
  process.env.WORKBENCH_WRITE_CAPABILITIES = "settings";
});

const IDENTITY_ROW = {
  database: "agent_stub", database_oid: "1", server_addr: "127.0.0.1",
  server_port: 5432, server_version: "16",
};

function fakeDb(handler: (sql: string, params?: unknown[]) => QueryResult | Promise<QueryResult>): {
  db: Pick<pg.Pool, "query">;
  calls: Array<{ sql: string; params?: unknown[] }>;
} {
  const calls: Array<{ sql: string; params?: unknown[] }> = [];
  const db = {
    query: async (sql: string, params?: unknown[]) => {
      calls.push({ sql, params });
      return handler(sql, params);
    },
  } as unknown as Pick<pg.Pool, "query">;
  return { db, calls };
}

const notifRow = {
  enabled: true,
  webhook_configured: true,
  secret_configured: true,
  revision: 7,
  updated_at: "2026-11-26T10:00:00.000Z",
  personal_enabled: false,
  personal_configured: false,
  personal_secret_configured: false,
  personal_revision: 3,
  strategy_enabled: true,
  strategy_configured: true,
  strategy_secret_configured: true,
  strategy_revision: 5,
  job_codes: ["cross_strategy_selection", "weekly_trading_review", "pre_market_news_scan"],
};

describe("消息设置", () => {
  it("读取飞书设置只返回配置状态，不含 Webhook 或签名密钥", async () => {
    const { db, calls } = fakeDb(() => ({ rows: [notifRow] }));
    const view = await getFeishuSettings(db);
    // 查询列里不能出现密钥本体
    expect(calls[0]!.sql).not.toMatch(/webhook\s*,/u);
    expect(JSON.stringify(view)).not.toMatch(/https?:\/\//u);
    expect(view.main).toMatchObject({ enabled: true, revision: 7, configured: true });
    expect(view.personal).toMatchObject({ enabled: false, configured: false });
    expect(view.strategy).toMatchObject({ enabled: true, revision: 5 });
  });

  it("旧订阅不猜映射：未核实的标 paused，候选只提示不当作已迁移", () => {
    const statuses = subscriptionStatuses([
      "cross_strategy_selection", "weekly_trading_review", "pre_market_news_scan", "copper_inventory_signal_review",
    ]);
    const byCode = new Map(statuses.map((item) => [item.old_code, item]));
    expect(byCode.get("cross_strategy_selection")?.status).toBe("paused");
    expect(byCode.get("weekly_trading_review")?.status).toBe("paused");
    expect(byCode.get("pre_market_news_scan")).toMatchObject({ status: "candidate", new_code: "market_news_preopen" });
    expect(byCode.get("copper_inventory_signal_review")?.status).toBe("paused");
    // 没有任何一项被自动当作已迁移
    expect(statuses.filter((item) => item.status === "mapped")).toHaveLength(0);
  });

  it("邮件设置读取只给状态，不回显密码", async () => {
    const { db, calls } = fakeDb(() => ({
      rows: [{
        enabled: true, revision: 2, updated_at: "2026-10-23T08:10:37.805Z",
        smtp_host: "smtp.example.com", smtp_port: 465, smtp_secure: true,
        smtp_user: "bot@example.com", from_address: "bot@example.com",
        recipients: ["ops@example.com"], job_codes: ["weekly_trading_review"],
        password_configured: true,
      }],
    }));
    const view = await getEmailSettings(db);
    expect(calls[0]!.sql).not.toMatch(/smtp_password\s*,/u);
    expect(JSON.stringify(view)).not.toContain("password\"");
    expect(view).toMatchObject({ enabled: true, configured: true, smtp_port: 465 });
    expect(view.subscriptions[0]).toMatchObject({ old_code: "weekly_trading_review", status: "paused" });
  });

  it("审计描述只写字段名，不带任何取值", () => {
    const text = describeSecretChanges(["webhook", "sign_secret"]);
    expect(text).toBe("webhook,sign_secret");
    expect(text).not.toContain("=");
  });

  it("邮件 PATCH 只改提交的字段：换授权码不动主机/端口/收件人", async () => {
    const statements: Array<{ sql: string; params?: unknown[] }> = [];
    const current = {
      enabled: true, smtp_host: "smtp.example.com", smtp_port: 465, smtp_secure: true,
      smtp_user: "bot@example.com", smtp_password: "old-secret", from_address: "bot@example.com",
      recipients: ["ops@example.com"], revision: 7,
    };
    const client = {
      query: async (sql: string, params?: unknown[]) => {
        statements.push({ sql, params });
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("FOR UPDATE")) return { rows: [current] };
        if (sql.includes("INSERT INTO email_notification_setting")) return { rows: [] };
        if (sql.includes("FROM email_notification_setting WHERE singleton")) {
          return { rows: [{ ...current, password_configured: true, updated_at: "2026-10-23T08:10:37.805Z", job_codes: ["weekly_trading_review"] }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const db = { connect: async () => client, query: client.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    const view = await updateEmailSettings(db as unknown as pg.Pool, { smtp_password: "new-secret", base_revision: 7 });
    const update = statements.find((item) => item.sql.includes("INSERT INTO email_notification_setting"))!;
    // host/port/user/from/recipients 仍是原值，只有密码被替换，订阅字段完全不出现
    expect(update.params).toEqual([true, "smtp.example.com", 465, true, "bot@example.com", "new-secret", "bot@example.com", ["ops@example.com"]]);
    expect(update.sql).not.toContain("job_codes");
    expect(view.subscriptions[0]).toMatchObject({ old_code: "weekly_trading_review", status: "paused" });
  });

  it("邮件 PATCH 的 revision 冲突直接拒绝", async () => {
    const client = {
      query: async (sql: string) => {
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("FOR UPDATE")) {
          return { rows: [{ enabled: true, smtp_host: null, smtp_port: null, smtp_secure: true, smtp_user: null, smtp_password: null, from_address: null, recipients: [], revision: 9 }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const db = { connect: async () => client, query: client.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    await expect(updateEmailSettings(db as unknown as pg.Pool, { smtp_password: "x", base_revision: 8 }))
      .rejects.toMatchObject({ code: "REVISION_CONFLICT" });
  });

  it("飞书 PATCH 没提交的通道开关与密钥保持不变", async () => {
    const statements: Array<{ sql: string; params?: unknown[] }> = [];
    const current = {
      enabled: true, webhook: "https://hook.example.com/old", sign_secret: "old-sign",
      personal_enabled: true, personal_webhook: "https://personal", personal_sign_secret: "p-sign",
      strategy_enabled: false, strategy_webhook: null, strategy_sign_secret: null,
      revision: 4, personal_revision: 2, strategy_revision: 2,
    };
    const client = {
      query: async (sql: string, params?: unknown[]) => {
        statements.push({ sql, params });
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("FOR UPDATE")) return { rows: [current] };
        if (sql.includes("FROM notification_setting")) {
          return { rows: [{
            enabled: true, webhook_configured: true, secret_configured: true, revision: 5,
            updated_at: "2026-11-26T10:00:00.000Z", personal_enabled: true, personal_configured: true,
            personal_secret_configured: true, personal_revision: 3, strategy_enabled: false,
            strategy_configured: false, strategy_secret_configured: false, strategy_revision: 3,
            job_codes: ["weekly_trading_review"],
          }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const db = { connect: async () => client, query: client.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    await updateFeishuSettings(db as unknown as pg.Pool, { sign_secret: "new-sign", base_revision: 4 });
    const update = statements.find((item) => item.sql.includes("INSERT INTO notification_setting"))!;
    // 只改主通道签名：主通道 +1，个人/策略通道不动
    expect(update.params).toEqual([
      true, "https://hook.example.com/old", "new-sign",
      true, "https://personal", "p-sign",
      false, null, null,
      1, 0, 0,
    ]);
  });

  it("空提交或同值提交不推进 revision，直接回当前状态", async () => {
    const { updateEmailSettings: updateEmail, updateFeishuSettings: updateFeishu } =
      await import("./notification-settings.js");
    const emailCurrent = {
      enabled: true, smtp_host: "smtp.example.com", smtp_port: 465, smtp_secure: true,
      smtp_user: "bot@example.com", smtp_password: "secret", from_address: "bot@example.com",
      recipients: ["ops@example.com"], revision: 5,
    };
    const emailStatements: string[] = [];
    const emailClient = {
      query: async (sql: string) => {
        emailStatements.push(sql);
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("FOR UPDATE")) return { rows: [emailCurrent] };
        if (sql.includes("FROM email_notification_setting WHERE singleton")) {
          return { rows: [{ ...emailCurrent, password_configured: true, updated_at: "2026-10-23T08:10:37.805Z", job_codes: [] }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const emailDb = { connect: async () => emailClient, query: emailClient.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    const emailView = await updateEmail(emailDb as unknown as pg.Pool, {});
    expect(emailStatements.some((sql) => sql.includes("INSERT INTO email_notification_setting"))).toBe(false);
    expect(emailView.revision).toBe(5);
    // 提交同值（只换等价写法）也不推进
    await updateEmail(emailDb as unknown as pg.Pool, { smtp_host: "smtp.example.com", recipients: ["ops@example.com"] });
    expect(emailStatements.some((sql) => sql.includes("INSERT INTO email_notification_setting"))).toBe(false);

    const feishuCurrent = {
      enabled: true, webhook: "https://hook", sign_secret: "s1",
      personal_enabled: false, personal_webhook: null, personal_sign_secret: null,
      strategy_enabled: true, strategy_webhook: "https://strategy", strategy_sign_secret: "s2",
      revision: 9, personal_revision: 2, strategy_revision: 4,
    };
    const feishuStatements: string[] = [];
    const feishuClient = {
      query: async (sql: string) => {
        feishuStatements.push(sql);
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("FOR UPDATE")) return { rows: [feishuCurrent] };
        if (sql.includes("FROM notification_setting")) {
          return { rows: [{
            enabled: true, webhook_configured: true, secret_configured: true, revision: 9,
            updated_at: "2026-11-26T10:00:00.000Z", personal_enabled: false, personal_configured: false,
            personal_secret_configured: false, personal_revision: 2, strategy_enabled: true,
            strategy_configured: true, strategy_secret_configured: true, strategy_revision: 4, job_codes: [],
          }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const feishuDb = { connect: async () => feishuClient, query: feishuClient.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    const view = await updateFeishu(feishuDb as unknown as pg.Pool, {});
    expect(feishuStatements.some((sql) => sql.includes("INSERT INTO notification_setting"))).toBe(false);
    expect(view.main.revision).toBe(9);
  });

  it("空库读取不报错，按未配置返回", async () => {
    const { db } = fakeDb(() => ({ rows: [] }));
    await expect(getFeishuSettings(db)).resolves.toMatchObject({ subscriptions: [] });
    await expect(getEmailSettings(db)).resolves.toMatchObject({ configured: false, recipients: [] });
  });
});

describe("任务结论入队与订阅编辑", () => {
  it("替身/演练与非正式产物不入队", async () => {
    const { shouldEnqueueTaskConclusion } = await import("../notifications/service.js");
    expect(shouldEnqueueTaskConclusion({ generator: "stub", formal: true, summary: "正文" }))
      .toMatchObject({ queue: false });
    expect(shouldEnqueueTaskConclusion({ generator: "model", formal: false, summary: "正文" }))
      .toMatchObject({ queue: false });
    expect(shouldEnqueueTaskConclusion({ generator: "model", formal: true, summary: "   " }))
      .toMatchObject({ queue: false });
    expect(shouldEnqueueTaskConclusion({ generator: "model", formal: true, summary: "当日大盘结论" }))
      .toMatchObject({ queue: true, reason: null });
  });

  it("订阅编辑只接受已登记的新任务，旧码原样保留", async () => {
    const { updateTaskSubscriptions } = await import("./notification-settings.js");
    const statements: Array<{ sql: string; params?: unknown[] }> = [];
    const client = {
      query: async (sql: string, params?: unknown[]) => {
        statements.push({ sql, params });
        if (sql.includes("current_database()")) return { rows: [IDENTITY_ROW] };
        if (sql.includes("SELECT job_codes, alert_codes FROM notification_setting")) {
          return { rows: [{ job_codes: ["weekly_trading_review", "market_postclose_expectation"], alert_codes: [] }] };
        }
        return { rows: [] };
      },
      release: () => {},
    };
    const db = { connect: async () => client, query: client.query } as unknown as Pick<pg.Pool, "connect" | "query">;
    const scheduled = new Set(["market_postclose_expectation", "workbench_sector_analysis"]);
    const result = await updateTaskSubscriptions(
      db as unknown as pg.Pool,
      { add: ["workbench_sector_analysis", "auction_opportunity_assessment"] },
      scheduled,
    );
    // 新任务被加入，旧系统任务码被拒
    expect(result.added).toEqual(["workbench_sector_analysis"]);
    expect(result.skipped[0]).toMatchObject({ code: "auction_opportunity_assessment" });
    const update = statements.find((item) => item.sql.includes("UPDATE notification_setting"))!;
    // 旧码 weekly_trading_review 仍在，新码追加，未登记码没有写进去
    expect(update.params![0]).toEqual(["weekly_trading_review", "market_postclose_expectation", "workbench_sector_analysis"]);
  });
});

describe("飞书发送替身", () => {
  // 形状合法但不可用的合成地址：验证器只校验域名与路径形状
  const webhook = "https://open.feishu.cn/open-apis/bot/v2/hook/00000000-0000-0000-0000-000000000000";

  it("成功时带签名并只发一次请求", async () => {
    const { sendFeishu } = await import("../notifications/service.js");
    let calls = 0;
    let body: Record<string, unknown> = {};
    const fetcher = (async (_url: string, init: { body: string }) => {
      calls += 1;
      body = JSON.parse(init.body);
      return { ok: true, status: 200, json: async () => ({ code: 0 }) };
    }) as unknown as typeof fetch;
    await sendFeishu(webhook, "synth-secret", "合成正文", fetcher);
    expect(calls).toBe(1);
    expect(body).toMatchObject({ msg_type: "text", content: { text: "合成正文" } });
    expect(typeof body.sign).toBe("string");
    expect(typeof body.timestamp).toBe("string");
  });

  it("限流与 5xx 标记为可重试，4xx 不可重试", async () => {
    const { sendFeishu } = await import("../notifications/service.js");
    const make = (status: number) => (async () => ({ ok: false, status, json: async () => ({}) })) as unknown as typeof fetch;
    await expect(sendFeishu(webhook, "s", "正文", make(429))).rejects.toMatchObject({ retryable: true });
    await expect(sendFeishu(webhook, "s", "正文", make(503))).rejects.toMatchObject({ retryable: true });
    await expect(sendFeishu(webhook, "s", "正文", make(403))).rejects.toMatchObject({ retryable: false });
  });

  it("业务码非 0 视为拒绝，错误信息不带 Webhook", async () => {
    const { sendFeishu } = await import("../notifications/service.js");
    const fetcher = (async () => ({ ok: true, status: 200, json: async () => ({ code: 19021 }) })) as unknown as typeof fetch;
    await expect(sendFeishu(webhook, "s", "正文", fetcher)).rejects.toSatisfy((error: Error) =>
      !error.message.includes("open.feishu.cn"));
    await expect(sendFeishu(webhook, "s", "正文", fetcher)).rejects.toMatchObject({ retryable: false });
  });

  it("非飞书域名直接拒绝，不发请求", async () => {
    const { sendFeishu } = await import("../notifications/service.js");
    let calls = 0;
    const fetcher = (async () => { calls += 1; return { ok: true, status: 200, json: async () => ({ code: 0 }) }; }) as unknown as typeof fetch;
    await expect(sendFeishu("https://example.invalid/hook", "s", "正文", fetcher)).rejects.toBeTruthy();
    expect(calls).toBe(0);
  });
});

describe("新任务订阅状态", () => {
  it("新目录里的码直接算已订阅，旧码才需要迁移判定", async () => {
    const { subscriptionStatuses } = await import("./notification-settings.js");
    const { SCHEDULED_TASK_CODES } = await import("../../scheduler/task-catalog.js");
    const statuses = subscriptionStatuses(["market_postclose_expectation", "weekly_trading_review"], SCHEDULED_TASK_CODES);
    expect(statuses[0]).toMatchObject({ status: "mapped", new_code: "market_postclose_expectation" });
    expect(statuses[1]).toMatchObject({ status: "paused", new_code: null });
  });
});
