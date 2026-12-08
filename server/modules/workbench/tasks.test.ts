// P3.3 四项单次任务入口：登记表类型、注入取数、水位、幂等复用、日期与版本绑定、错误模式拒绝。
import { beforeEach, describe, expect, it } from "vitest";
import { WORKBENCH_TASK_TYPES } from "./registry.js";
import {
  isRegisteredTaskCode,
  poolReviewOutcome,
  registeredJobType,
  runWorkbenchTask,
  TASK_REGISTRY,
  watchDueOutcome,
} from "./tasks.js";

class FakeTasksDb {
  release(): void {}
  openDays: Record<string, boolean> = {};
  plans: Array<{ run_id: string; version_id: string; version_no: number }> = [];
  runs: Array<{
    id: number; code: string; date: string; status: string;
    gaps: unknown[]; envelope: Record<string, unknown>;
  }> = [];
  /** 盘后就绪判定用的核心指数日线：默认齐，置空表示当天还没采到。 */
  missingIndexBars: string[] = [];
  inserts = 0;
  private nextId = 700;

  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    if (sql.includes("current_database()")) {
      return {
        rows: [{
          database: "stock", database_oid: "16384",
          server_addr: "172.22.0.2", server_port: 5432, server_version: "16.15",
        }],
      };
    }
    if (sql.includes("INSERT INTO job_definition")) return { rows: [] };
    if (sql.includes("FROM job_definition WHERE code")) {
      const code = String(params[0]);
      return { rows: [{ id: "77", job_type: WORKBENCH_TASK_TYPES[code] ?? "analysis" }] };
    }
    if (sql.includes("artifacts->0->>'schema' = $3")) {
      const [code, date] = [String(params[0]), String(params[1])];
      const hit = this.runs.filter(
        (run) => run.code === code && run.date === date && run.envelope.schema === params[2],
      ).at(-1);
      return { rows: hit ? [{ run_id: String(hit.id), artifacts: hit.envelope }] : [] };
    }
    if (sql.includes("INSERT INTO job_run")) {
      this.inserts += 1;
      const envelope = (JSON.parse(String(params[3])) as Array<Record<string, unknown>>)[0]!;
      const id = this.nextId++;
      this.runs.push({
        id,
        code: String(envelope.task_code),
        date: String(envelope.target_date),
        status: String(params[2]),
        gaps: JSON.parse(String(params[4])) as unknown[],
        envelope,
      });
      return { rows: [{ id: String(id) }] };
    }
    if (sql.includes("SELECT is_open FROM market_trading_day")) {
      const open = this.openDays[String(params[0])];
      return { rows: open === undefined ? [] : [{ is_open: open }] };
    }
    if (sql.includes("max(trade_date)::text AS date FROM market_trading_day")) {
      const prev = Object.keys(this.openDays).filter((day) => this.openDays[day] && day < String(params[0])).sort().at(-1);
      return { rows: [{ date: prev ?? null }] };
    }
    if (sql.includes("b.freq = 'day' AND b.bar_date")) {
      const codes = (params[1] as string[]) ?? [];
      return { rows: codes.filter((code) => !this.missingIndexBars.includes(code)).map((code) => ({ code })) };
    }
    if (sql.includes("min(b.bar_date)::text AS from")) {
      const scope = String(params[0]);
      const rows = { stock: 5000, index: 700, futures: 200 }[scope as "stock" | "index" | "futures"] ?? 0;
      return { rows: [{ from: "2026-11-01", to: "2026-11-25", rows: String(rows) }] };
    }
    return { rows: [] };
  }
}

beforeEach(() => {
  process.env.WORKBENCH_MODE = "takeover";
  process.env.WORKBENCH_WRITE_ENABLED = "1";
  process.env.WORKBENCH_TAKEOVER_DB = "stock";
  process.env.WORKBENCH_TAKEOVER_DB_OID = "16384";
  process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
  process.env.WORKBENCH_WRITE_CAPABILITIES = "plan,collect";
});

const ALL_OPEN = { "2026-11-20": true, "2026-11-23": true };

describe("任务登记表", () => {
  it("采集/指标仍是 datasource，记忆清理是 analysis", () => {
    expect(TASK_REGISTRY.workbench_collect_daily.jobType).toBe("datasource");
    expect(TASK_REGISTRY.workbench_indicators_refresh.jobType).toBe("datasource");
    expect(TASK_REGISTRY.workbench_memory_cleanup.jobType).toBe("analysis");
    expect(registeredJobType("workbench_memory_cleanup")).toBe("analysis");
  });

  it("退役产品（预案/复盘/经验/影子/方向）都不在注册表内", () => {
    for (const code of ["workbench_market_plan", "workbench_replay", "workbench_postclose_plan",
      "workbench_nextday_review", "workbench_experience", "workbench_shadow", "workbench_direction_plan"]) {
      expect(registeredJobType(code)).toBeNull();
    }
    expect(isRegisteredTaskCode("daily_plan_flow")).toBe(false);
  });

  it("未登记 code 直接拒绝", async () => {
    const db = new FakeTasksDb();
    await expect(runWorkbenchTask(db as never, "workbench_market_plan", "2026-11-20"))
      .rejects.toMatchObject({ code: "TASK_NOT_SUPPORTED" });
  });
});

describe("采集与指标：只认注入取数", () => {
  it("没有注入采集器就拒绝，不访问真实供应商", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    await expect(runWorkbenchTask(db as never, "workbench_collect_daily", "2026-11-20"))
      .rejects.toMatchObject({ code: "SOURCE_NOT_INJECTED" });
  });

  it("采集按股票/指数/期货分别记水位，同日重复执行复用不重复写", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const collect = async () => ({
      fetched: true,
      watermarks: [
        { scope: "stock" as const, from: "2026-11-20", to: "2026-11-20", rows: 5200 },
        { scope: "index" as const, from: "2026-11-20", to: "2026-11-20", rows: 766 },
        { scope: "futures" as const, from: "2026-11-20", to: "2026-11-20", rows: 212 },
      ],
    });
    const first = await runWorkbenchTask(db as never, "workbench_collect_daily", "2026-11-20", { collect });
    expect(first.reused).toBe(false);
    expect((first.detail.watermarks as unknown[]).length).toBe(3);
    expect(db.inserts).toBe(1);

    const second = await runWorkbenchTask(db as never, "workbench_collect_daily", "2026-11-20", { collect });
    expect(second.reused).toBe(true);
    expect(second.run_id).toBe(first.run_id);
    expect(db.inserts).toBe(1);
  });

  it("休市日拒绝运行", async () => {
    const db = new FakeTasksDb();
    db.openDays = { "2026-11-21": false };
    await expect(runWorkbenchTask(db as never, "workbench_collect_daily", "2026-11-21", {
      collect: async () => ({ fetched: true, watermarks: [] }),
    })).rejects.toMatchObject({ code: "MARKET_CLOSED" });
  });
});

describe("退役任务入口", () => {
  it("旧预案/复盘任务即使被点名也拒绝", async () => {
    const db = new FakeTasksDb();
    db.openDays = { "2026-11-19": true, "2026-11-20": true };
    await expect(runWorkbenchTask(db as never, "workbench_nextday_review", "2026-11-20"))
      .rejects.toMatchObject({ code: "TASK_NOT_SUPPORTED" });
    await expect(runWorkbenchTask(db as never, "workbench_postclose_plan", "2026-11-20"))
      .rejects.toMatchObject({ code: "TASK_NOT_SUPPORTED" });
  });
});

describe("每日复核状态：不能把未就绪或失败吞成成功", () => {
  it("关注池复核：成功/失败/待复核分别落到 success/partial 或 waiting", () => {
    expect(poolReviewOutcome({ summary: { total: 2, success: 2 } }))
      .toEqual({ status: "success", gaps: [] });
    const partial = poolReviewOutcome({ summary: { total: 2, success: 1, failed: 1 } });
    expect(partial.status).toBe("partial");
    expect(partial.gaps.join()).toContain("1 条来源复核失败");
    const failed = poolReviewOutcome({ summary: { total: 2, failed: 2 } });
    expect(failed.status).toBe("failed");
    // 责任 Agent 不可用：等主 Agent 补齐后再领取，而不是算完成
    const pending = poolReviewOutcome({ summary: { total: 2, success: 1, pending: 1 } });
    expect(pending.status).toBe("waiting");
    expect(pending.gaps.join()).toContain("待复核");
  });

  it("自选研究：缺数算 waiting，失败分支算 partial/failed，成功分支才 success", () => {
    expect(watchDueOutcome({ ran: [{ status: "success", summary: { success: 1, failed: 0 } }], waiting: [] }))
      .toEqual({ status: "success", gaps: [] });
    const waiting = watchDueOutcome({
      ran: [], waiting: [{ instrument_code: "600101.SH", gaps: ["缺 2026-12-01 日线"] }],
    });
    expect(waiting.status).toBe("waiting");
    expect(waiting.gaps[0]).toContain("600101.SH");
    expect(watchDueOutcome({ ran: [{ status: "failed", summary: { success: 0, failed: 1 } }], waiting: [] }).status)
      .toBe("failed");
    const mixed = watchDueOutcome({
      ran: [{ status: "partial", summary: { success: 1, failed: 1 } }],
      waiting: [{ instrument_code: "600201.SH", gaps: ["缺日线"] }],
    });
    expect(mixed.status).toBe("partial");
    expect(mixed.gaps.join()).toContain("1 个研究分支失败");
  });

  it("执行器收到的是认领交易日，不是服务器当天", async () => {
    const db = new FakeTasksDb();
    const seen: string[] = [];
    const result = await runWorkbenchTask(db as never, "workbench_pool_review", "2026-11-24", {
      poolReview: async (date) => {
        seen.push(date);
        return { summary: { total: 1, success: 1 } };
      },
    });
    expect(seen).toEqual(["2026-11-24"]);
    expect(result.date).toBe("2026-11-24");
    expect(result.status).toBe("success");
  });

  it("部分失败落库记 partial 与缺口，不写成 success", async () => {
    const db = new FakeTasksDb();
    const result = await runWorkbenchTask(db as never, "workbench_watch_daily", "2026-11-24", {
      watchDue: async () => ({
        ran: [{ status: "partial", summary: { success: 1, failed: 1 } }],
        waiting: [{ instrument_code: "600201.SH", gaps: ["缺日线"] }],
      }),
    });
    expect(result.status).toBe("partial");
    expect(db.runs[0]!.status).toBe("partial");
    expect(db.runs[0]!.gaps as string[]).toEqual(
      expect.arrayContaining(["600201.SH 数据未就绪：缺日线", "1 个研究分支失败"]),
    );
  });
});

describe("大盘产物：非正式或带缺口记 partial", () => {
  it("3/4 指数与缺缺口存盘后记 partial，不写成 success", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_expectation", "2026-11-20", {
      marketPostclose: async () => ({
        formal: false, non_formal_reason: "大盘结论缺指数：000688.SH",
        gaps: ["大盘结论缺指数：000688.SH"],
      }),
    });
    expect(result.status).toBe("partial");
    expect(db.runs[0]!.status).toBe("partial");
    expect(db.runs[0]!.gaps as string[]).toEqual(
      expect.arrayContaining(["大盘结论缺指数：000688.SH", "非正式产物：大盘结论缺指数：000688.SH"]),
    );
  });

  it("4/4 且正式才算完成", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_expectation", "2026-11-20", {
      marketPostclose: async () => ({ formal: true, non_formal_reason: null, gaps: [] }),
    });
    expect(result.status).toBe("success");
  });

  it("已完成的报告记录可选缺项，不重复领取", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_expectation", "2026-11-20", {
      marketPostclose: async () => ({ formal: true, submissions: { complete: true }, snapshot: { complete: true }, gaps: ["缺历史炸板名单"] }),
    });
    expect(result).toMatchObject({ status: "partial", retry: false, gaps: ["缺历史炸板名单"] });
  });

  it("复盘同样按正式性判定，非正式记 partial", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_review", "2026-11-20", {
      marketReview: async () => ({ formal: false, non_formal_reason: "运行用途未知（缺用途标记），不得新增正式产物" }),
    });
    expect(result.status).toBe("partial");
    expect(db.runs[0]!.gaps as string[]).toEqual(
      expect.arrayContaining(["非正式产物：运行用途未知（缺用途标记），不得新增正式产物"]),
    );
  });
});

describe("盘后任务等行情就绪", () => {
  it("核心指数日线没采齐时只报 waiting，不调用模型", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    db.missingIndexBars = ["000688.SH"];
    let called = false;
    const result = await runWorkbenchTask(db as never, "market_postclose_expectation", "2026-11-20", {
      marketPostclose: async () => {
        called = true;
        return { formal: true, gaps: [] };
      },
    });
    expect(result.status).toBe("waiting");
    expect(called).toBe(false);
    expect(result.gaps.join()).toContain("五指数日线未就绪（4/5）：000688.SH");
  });

  it("日线齐了才进入执行器", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_review", "2026-11-20", {
      marketReview: async () => ({ formal: true, non_formal_reason: null, gaps: [] }),
    });
    expect(result.status).toBe("success");
  });

  it("缺正式盘后基线时保留非正式复盘，终态为部分完成", async () => {
    const db = new FakeTasksDb();
    db.openDays = ALL_OPEN;
    const result = await runWorkbenchTask(db as never, "market_postclose_review", "2026-11-20", {
      marketReview: async () => ({ formal: false, postclose_baseline_missing: true, gaps: ["缺正式盘后预期"] }),
    });
    expect(result).toMatchObject({ status: "partial", retry: false, envelope: { review: { formal: false } } });
    expect(result.gaps).toContain("缺正式盘后预期");
  });
});

describe("休市日的任务门禁", () => {
  it("备份与价值候选是周度/运维任务，休市日也能跑", async () => {
    const db = new FakeTasksDb();
    db.openDays = { "2026-11-28": false };  // 周六休市
    const backup = await runWorkbenchTask(db as never, "ops_private_backup", "2026-11-28", {
      backup: async () => ({ summary: "备份完成", gaps: [] }),
    });
    expect(backup.status).toBe("success");

    const value = await runWorkbenchTask(db as never, "data_value_candidate", "2026-11-28", {
      valueCandidate: async () => ({ summary: "候选同步完成", gaps: [] }),
    });
    expect(value.status).toBe("success");
  });

  it("开市日限定任务在休市日仍被拒绝", async () => {
    const db = new FakeTasksDb();
    db.openDays = { "2026-11-28": false };
    await expect(runWorkbenchTask(db as never, "market_postclose_expectation", "2026-11-28", {
      marketPostclose: async () => ({ formal: true, gaps: [] }),
    })).rejects.toMatchObject({ code: "MARKET_CLOSED" });
  });
});
