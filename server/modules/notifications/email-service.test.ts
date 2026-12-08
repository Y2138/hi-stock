// 邮件投递：订阅与开关决定是否入队；租约领取后按结果标记已发/重试/失败；错误脱敏。
import { describe, expect, it } from "vitest";
import type pg from "pg";
import {
  classifyEmailError, deliverNextEmail, enqueueTaskConclusionEmail, renderEmailBody,
} from "./email-service.js";

function fakePool(options: {
  setting?: Record<string, unknown> | null;
  claim?: Record<string, unknown> | null;
} = {}) {
  const calls: Array<{ sql: string; params?: unknown[] }> = [];
  const pool = {
    async query(sql: string, params?: unknown[]) {
      calls.push({ sql, params });
      if (/SELECT s\.enabled, s\.revision, s\.job_codes/u.test(sql)) {
        return { rows: options.setting === null ? [] : [options.setting ?? { enabled: true, revision: 3, job_codes: ["market_postclose_review"] }] };
      }
      if (/INSERT INTO email_delivery/u.test(sql)) return { rows: [], rowCount: 1 };
      if (/WITH candidate AS/u.test(sql)) return { rows: options.claim ? [options.claim] : [], rowCount: options.claim ? 1 : 0 };
      return { rows: [], rowCount: 0 };
    },
  } as unknown as pg.Pool;
  return { pool, calls };
}

const claimRow = {
  id: "9", kind: "agent_result", subject: "盘后大盘预期｜2026-11-26", content: "## 结论",
  attempts: 1, task_code: "market_postclose_review", target_date: "2026-11-26",
  smtp_host: "smtp.example.com", smtp_port: 465, smtp_secure: true,
  smtp_user: "bot@example.com", smtp_password: "secret", from_address: "bot@example.com",
  recipients: ["user@example.com"],
};

describe("任务结论入队", () => {
  it("未订阅该任务不入队", async () => {
    const { pool, calls } = fakePool({ setting: { enabled: true, revision: 3, job_codes: ["market_news_preopen"] } });
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "run:1:market_postclose_review", task_code: "market_postclose_review",
      subject: "s", content: "c", generator: "model", formal: true,
    });
    expect(queued).toBe(false);
    expect(calls.some((call) => /INSERT INTO email_delivery/u.test(call.sql))).toBe(false);
  });

  it("邮件通道关闭不入队", async () => {
    const { pool } = fakePool({ setting: { enabled: false, revision: 3, job_codes: ["market_postclose_review"] } });
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "run:1:market_postclose_review", task_code: "market_postclose_review",
      subject: "s", content: "c", generator: "model", formal: true,
    });
    expect(queued).toBe(false);
  });

  it("订阅且启用时按 event_key 去重入队", async () => {
    const { pool, calls } = fakePool();
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "run:1:market_postclose_review", task_code: "market_postclose_review",
      subject: "盘后大盘预期", content: "## 结论", target_date: "2026-11-26",
      generator: "model", formal: true,
    });
    expect(queued).toBe(true);
    const insert = calls.find((call) => /INSERT INTO email_delivery/u.test(call.sql));
    expect(insert?.sql).toMatch(/ON CONFLICT \(event_key\)/u);
    expect(insert?.params?.[1]).toBe("run:1:market_postclose_review");
  });

  it("空正文不入队", async () => {
    const { pool } = fakePool();
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "run:1:market_postclose_review", task_code: "market_postclose_review",
      subject: "s", content: "   ", generator: "model", formal: true,
    });
    expect(queued).toBe(false);
  });
});

describe("邮件门禁", () => {
  it("非正式产物即使订阅了也不入队", async () => {
    const { pool, calls } = fakePool();
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "k", task_code: "market_postclose_review", subject: "s", content: "正文",
      generator: "model", formal: false,
    });
    expect(queued).toBe(false);
    expect(calls.some((call) => /INSERT INTO email_delivery/u.test(call.sql))).toBe(false);
  });

  it("替身产物不入队", async () => {
    const { pool } = fakePool();
    const queued = await enqueueTaskConclusionEmail(pool, {
      event_key: "k2", task_code: "market_postclose_review", subject: "s", content: "正文",
      generator: "stub", formal: true,
    });
    expect(queued).toBe(false);
  });
});

describe("邮件投递", () => {
  it("没有可领取的记录时返回 false 且不发送", async () => {
    const { pool } = fakePool({ claim: null });
    let sent = 0;
    const result = await deliverNextEmail(pool, async () => { sent += 1; });
    expect(result).toBe(false);
    expect(sent).toBe(0);
  });

  it("领取成功后发送并标记已发送", async () => {
    const { pool, calls } = fakePool({ claim: claimRow });
    const sent: Array<{ to: string[]; subject: string; text: string }> = [];
    const result = await deliverNextEmail(pool, async (message) => {
      sent.push({ to: message.to, subject: message.subject, text: message.text });
    });
    expect(result).toBe(true);
    expect(sent).toHaveLength(1);
    expect(sent[0]!.to).toEqual(["user@example.com"]);
    expect(sent[0]!.text).toContain("本邮件由 hi-stock 工作台自动发送");
    expect(calls.some((call) => /status = 'sent'/u.test(call.sql))).toBe(true);
  });

  it("失败可重试时回到待发送并带退避", async () => {
    const { pool, calls } = fakePool({ claim: claimRow });
    await deliverNextEmail(pool, async () => {
      throw Object.assign(new Error("timeout"), { code: "ETIMEDOUT" });
    });
    const failure = calls.find((call) => /SET status = \$2, error = \$3/u.test(call.sql));
    expect(failure?.params?.[1]).toBe("pending");
    expect(failure?.params?.[2]).toBe("邮件服务器连接超时或不可达");
    expect(failure?.params?.[3]).toBe(60);
  });

  it("认证失败不重试，直接失败", async () => {
    const { pool, calls } = fakePool({ claim: claimRow });
    await deliverNextEmail(pool, async () => {
      throw Object.assign(new Error("auth"), { code: "EAUTH" });
    });
    const failure = calls.find((call) => /SET status = \$2, error = \$3/u.test(call.sql));
    expect(failure?.params?.[1]).toBe("failed");
    expect(failure?.params?.[2]).toBe("邮件服务器认证失败，请检查账号与专用密码");
  });
});

describe("错误脱敏与正文渲染", () => {
  it("只保留固定文案与响应码，不回显主机或账号", () => {
    const error = Object.assign(new Error("550 5.7.1 rejected by smtp.example.com for bot@example.com"), {
      responseCode: 550,
    });
    const classified = classifyEmailError(error);
    expect(classified.message).toBe("邮件服务器拒绝发送（响应码 550）");
    expect(classified.message).not.toContain("smtp.example.com");
    expect(classified.message).not.toContain("bot@example.com");
  });

  it("Markdown 渲染成内联样式的 HTML，并转义原始 HTML", () => {
    const body = renderEmailBody("## 标题\n\n- 一条\n<script>alert(1)</script>", "页脚");
    expect(body.html).toContain("<h2 style=");
    expect(body.html).toContain("&lt;script&gt;");
    expect(body.html).not.toContain("<script>");
    expect(body.text).toContain("页脚");
  });
});
