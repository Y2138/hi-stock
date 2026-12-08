// 结论门禁：只读 runner 已持久化的业务版本（version_id/formal/artifact_class/generator），
// 没有发布产物、非正式、缺件、回放、演练一律不推送；两渠道共用同一判定。

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type pg from "pg";
import { enqueueRunAlert, enqueueRunConclusion, judgeConclusionGate, indexNameOf, subjectsOfRun } from "./task-conclusion.js";
import { buildNotificationTitle, dedupeSubjects, subjectHeading } from "./title.js";

const TODAY = new Intl.DateTimeFormat("en-CA", { timeZone: "Asia/Shanghai" }).format(new Date());
const INDEXES = ["000001.SH", "000300.SH", "399006.SZ", "000688.SH"];

interface FakeOptions {
  finished?: string | null;
  status?: string;
  targetDate?: string;
  code?: string;
  /** runner 产物里的业务版本；null 表示本次运行没有发布版本。 */
  artifact?: Record<string, unknown> | null;
  /** 新闻快照；null 表示没落库。 */
  snapshot?: { id: string; status: string; items: string } | null;
  /** 告警用的运行缺口。 */
  gaps?: string[];
  duplicate?: boolean;
}

const formalMarketArtifact = {
  version_id: "version-abc", formal: true, artifact_class: "formal", generator: "model",
  submissions: { received: INDEXES, missing: [], complete: true },
  indices: INDEXES.map((index) => ({ index_code: index, trend_summary: "当日走势", scenarios: [] })),
  gaps: [], non_formal_reason: null,
};

function fakePool(options: FakeOptions = {}) {
  const calls: Array<{ sql: string; params?: unknown[] }> = [];
  const code = options.code ?? "market_postclose_expectation";
  const key = code === "market_news_preopen" ? "news"
    : code === "workbench_sector_analysis" ? "sector"
      : code === "market_postclose_review" ? "review"
        : code === "market_preopen_adjust" ? "preopen" : "expectation";
  const artifact = options.artifact === undefined ? formalMarketArtifact : options.artifact;
  const artifacts = artifact === null ? [] : [{ [key]: artifact }];
  const pool = {
    async query(sql: string, params?: unknown[]) {
      calls.push({ sql, params });
      if (/FROM job_run r JOIN job_definition d/u.test(sql)) {
        return {
          rows: [{
            status: options.status ?? "success",
            finished_at: options.finished === undefined ? `${TODAY}T07:10:00.000Z` : options.finished,
            target_date: options.targetDate ?? TODAY,
            created_at: `${TODAY}T06:00:00.000Z`, started_at: `${TODAY}T06:00:00.000Z`,
            trigger_kind: "cron", code, name: "盘后大盘预期",
            snapshot: artifacts, gaps: options.gaps ?? [],
            // 门禁读运行用途：缺省按正常运行，专门用例再传 simulation/unknown
            purpose: (options as { purpose?: string | null }).purpose === undefined
              ? "normal" : (options as { purpose?: string | null }).purpose,
          }],
        };
      }
      if (/FROM job_run WHERE id = \$1::bigint/u.test(sql)) return { rows: [{ artifacts }] };
      if (/FROM market_news_snapshot s/u.test(sql)) {
        return { rows: options.snapshot === null ? [] : [options.snapshot ?? { id: "88", status: "success", items: "6" }] };
      }
      if (/count\(\*\)::text AS n FROM task_submission/u.test(sql)) return { rows: [{ n: "4" }] };
      if (/FROM task_submission WHERE run_id/u.test(sql)) return { rows: [] };
      if (/INSERT INTO notification_delivery/u.test(sql)) {
        return { rows: options.duplicate ? [] : [{ id: "1" }], rowCount: options.duplicate ? 0 : 1 };
      }
      if (/SELECT s\.enabled, s\.revision, s\.(job_codes|alert_codes)/u.test(sql)) {
        return { rows: [{ enabled: true, revision: 3, job_codes: [code], alert_codes: [code] }] };
      }
      if (/INSERT INTO email_delivery/u.test(sql)) {
        return { rows: options.duplicate ? [] : [{ id: "2" }], rowCount: options.duplicate ? 0 : 1 };
      }
      return { rows: [], rowCount: 0 };
    },
  } as unknown as pg.Pool;
  return { pool, calls };
}

const TAKEOVER = {
  WORKBENCH_MODE: "takeover", WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384",
  WORKBENCH_TAKEOVER_CONFIRM: "1", WORKBENCH_WRITE_ENABLED: "1", WORKBENCH_WRITE_CAPABILITIES: "settings,plan",
};

beforeEach(() => {
  for (const [key, value] of Object.entries(TAKEOVER)) vi.stubEnv(key, value);
});
afterEach(() => { vi.unstubAllEnvs(); });

describe("结论门禁读业务版本", () => {
  it("已发布 formal 版本 → formal，事件键绑版本引用", async () => {
    const { pool } = fakePool();
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate).toMatchObject({ artifact_class: "formal", formal: true, generator: "model", digest: "version-abc" });
  });

  it("本次运行没有发布版本 → 不推送", async () => {
    const { pool } = fakePool({ artifact: null });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.formal).toBe(false);
    expect(gate?.reason).toContain("没有发布业务版本");
    const result = await enqueueRunConclusion(pool, { run_id: "1" });
    expect(result.queued_feishu || result.queued_email).toBe(false);
  });

  it("版本缺 version_id → 视为未发布", async () => {
    const { pool } = fakePool({ artifact: { ...formalMarketArtifact, version_id: "" } });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.formal).toBe(false);
    expect(gate?.reason).toContain("version_id");
  });

  it("版本自己声明的 nonformal/drill 不被日期改写", async () => {
    const { pool } = fakePool({
      artifact: { ...formalMarketArtifact, formal: false, artifact_class: "drill", non_formal_reason: "替身产出" },
    });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate).toMatchObject({ artifact_class: "drill", formal: false });
    expect(gate?.reason).toBe("替身产出");
  });

  it("回放版本（artifact_class=replay）不推送", async () => {
    const { pool } = fakePool({
      artifact: { ...formalMarketArtifact, formal: false, artifact_class: "replay", non_formal_reason: "非当日生成" },
    });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.artifact_class).toBe("replay");
    const result = await enqueueRunConclusion(pool, { run_id: "1" });
    expect(result.queued_email).toBe(false);
  });

  it("提交不完整（3/4）即使 formal 也不推送", async () => {
    const { pool } = fakePool({
      artifact: { ...formalMarketArtifact, submissions: { received: INDEXES.slice(0, 3), missing: ["000688.SH"], complete: false } },
    });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.formal).toBe(false);
    expect(gate?.reason).toContain("不完整");
  });

  it("只读实例（非正式接管）→ drill", async () => {
    vi.stubEnv("WORKBENCH_MODE", "readonly");
    const { pool } = fakePool();
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.artifact_class).toBe("drill");
  });

  it("终态未落库 → 不判定为可推送", async () => {
    const { pool } = fakePool({ finished: null });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate).toMatchObject({ formal: false, artifact_class: "nonformal" });
  });
});

describe("门禁按运行用途判", () => {
  it("模拟运行即使产物都是 formal 也不入队", async () => {
    const { pool } = fakePool({ purpose: "simulation" } as never);
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate).toMatchObject({ artifact_class: "drill", formal: false });
    const result = await enqueueRunConclusion(pool, { run_id: "1" });
    expect(result.queued_feishu || result.queued_email).toBe(false);
  });

  it("缺用途标记（旧运行）按未知处理，不入队也不进正式", async () => {
    const { pool } = fakePool({ purpose: null } as never);
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate).toMatchObject({ artifact_class: "nonformal", formal: false });
    expect(gate?.reason).toContain("用途未知");
  });
});

describe("新闻与板块按各自产物判定", () => {
  it("新闻快照 success → formal；缺快照 → 不推送", async () => {
    const ok = fakePool({ code: "market_news_preopen", artifact: { summary: "摘要" } });
    expect((await judgeConclusionGate(ok.pool, { run_id: "1" }))?.formal).toBe(true);

    const missing = fakePool({ code: "market_news_preopen", artifact: { summary: "摘要" }, snapshot: null });
    const gate = await judgeConclusionGate(missing.pool, { run_id: "1" });
    expect(gate?.formal).toBe(false);
    expect(gate?.reason).toContain("没有落库的消息快照");
  });

  it("新闻快照 partial 不算完整结论", async () => {
    const { pool } = fakePool({
      code: "market_news_preopen", artifact: { summary: "摘要" },
      snapshot: { id: "88", status: "partial", items: "3" },
    });
    const gate = await judgeConclusionGate(pool, { run_id: "1" });
    expect(gate?.formal).toBe(false);
    expect(gate?.reason).toContain("partial");
  });

  it("板块带缺口或没有完成分支 → 不推送", async () => {
    const withGaps = fakePool({
      code: "workbench_sector_analysis",
      artifact: { run_id: "5", status: "partial", summary: { success: 1, failed: 1 }, gaps: ["分支失败：agent 3"] },
    });
    expect((await judgeConclusionGate(withGaps.pool, { run_id: "1" }))?.formal).toBe(false);

    const complete = fakePool({
      code: "workbench_sector_analysis",
      artifact: { run_id: "5", status: "success", summary: { success: 2, failed: 0 }, gaps: [] },
    });
    expect((await judgeConclusionGate(complete.pool, { run_id: "1" }))?.formal).toBe(true);
  });
});

describe("结论入队", () => {
  it("正式版本两个通道各入队一次，事件键含版本引用", async () => {
    const { pool, calls } = fakePool();
    const result = await enqueueRunConclusion(pool, { run_id: "1" });
    expect(result).toMatchObject({ queued_feishu: true, queued_email: true, artifact_class: "formal" });
    const keys = calls
      .filter((call) => /INSERT INTO (notification_delivery|email_delivery)/u.test(call.sql))
      .map((call) => String(call.params?.[call.sql.includes("email_delivery") ? 1 : 2]));
    expect(keys).toHaveLength(2);
    expect(keys.every((key) => key.endsWith("version-abc"))).toBe(true);
  });

  it("同一版本已入队 → 两通道都不再新增", async () => {
    const { pool } = fakePool({ duplicate: true });
    const result = await enqueueRunConclusion(pool, { run_id: "1" });
    expect(result).toMatchObject({ queued_feishu: false, queued_email: false });
  });
});

describe("失败与缺口告警", () => {
  it("partial 且有缺口 → 两通道各一条告警", async () => {
    const { pool } = fakePool({ status: "partial", gaps: ["行情缺口：600183.SH"] });
    const result = await enqueueRunAlert(pool, { run_id: "1" });
    expect(result).toMatchObject({ queued_feishu: true, queued_email: true });
  });

  it("成功运行不发告警", async () => {
    const { pool } = fakePool({ status: "success", gaps: [] });
    const result = await enqueueRunAlert(pool, { run_id: "1" });
    expect(result.queued_feishu || result.queued_email).toBe(false);
  });

  it("失败但没有缺口 → 不发（无内容可告）", async () => {
    const { pool } = fakePool({ status: "failed", gaps: [] });
    const result = await enqueueRunAlert(pool, { run_id: "1" });
    expect(result.queued_email).toBe(false);
    expect(result.reason).toContain("没有可告警的缺口");
  });
});

// 通知标题：名称优先、代码次要；只有一个标的才用「名称｜任务名」，多标的沿用任务名。

describe("通知标题口径", () => {
  it("单个标的：名称打头，名称缺才退回代码", () => {
    expect(buildNotificationTitle({
      runName: "自选研究每日复核",
      subjects: [{ code: "605499.SH", name: "东鹏饮料" }],
    })).toBe("东鹏饮料｜自选研究每日复核");
    expect(buildNotificationTitle({
      runName: "自选研究每日复核",
      subjects: [{ code: "605499.SH", name: null }],
    })).toBe("605499.SH｜自选研究每日复核");
  });

  it("多标的或无标的：沿用任务名，不拼一串代码", () => {
    expect(buildNotificationTitle({
      runName: "盘后大盘预期",
      subjects: [{ code: "000001.SH", name: "上证指数" }, { code: "000300.SH", name: "沪深300" }],
    })).toBe("盘后大盘预期");
    expect(buildNotificationTitle({ runName: "期货日更", subjects: [] })).toBe("期货日更");
  });

  it("同一标的重复出现只算一个", () => {
    expect(dedupeSubjects([
      { code: "605499.SH", name: "东鹏饮料" },
      { code: "605499.SH", name: "东鹏饮料" },
    ])).toHaveLength(1);
  });

  it("正文标题：名称（代码）；没有名称时只写代码", () => {
    expect(subjectHeading({ code: "000001.SH", name: "上证指数" })).toBe("上证指数（000001.SH）");
    expect(subjectHeading({ code: "000001.SH", name: null }, indexNameOf("000001.SH"))).toBe("上证指数（000001.SH）");
    expect(subjectHeading({ code: "999999.SH", name: null })).toBe("999999.SH");
  });

  it("大盘任务按五指数走多标的：标题保持任务名", () => {
    const subjects = subjectsOfRun({ code: "market_postclose_expectation" });
    expect(subjects.map((subject) => subject.code)).toEqual([
      "000001.SH", "000300.SH", "000852.SH", "399006.SZ", "000688.SH",
    ]);
    expect(buildNotificationTitle({ runName: "盘后大盘预期", subjects })).toBe("盘后大盘预期");
    // 不是大盘任务就不猜标的
    expect(subjectsOfRun({ code: "data_futures_daily" })).toEqual([]);
  });
});
