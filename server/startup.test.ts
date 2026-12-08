// 启动预检：工作树、构建、显式调度模式与实例身份。
// 全部用替身事实，不连库、不启进程，避免碰真实 stock。

import { describe, expect, it } from "vitest";
import { checkPreflight, preflightSummary, type PreflightFacts } from "./preflight.js";
import { assertStartupSafe, type StartupFacts } from "./startup-guard.js";

function facts(patch: Partial<PreflightFacts> = {}): PreflightFacts {
  return {
    projectRoot: "/work/hi-stock",
    cwd: "/work/hi-stock",
    packageName: "hi-stock",
    database: "stock",
    databaseOid: "16384",
    mode: "readonly",
    scheduler: "off",
    takeoverDb: "stock",
    takeoverDbOid: null,
    takeoverConfirmed: false,
    webBuildPresent: true,
    ...patch,
  };
}

const codes = (patch: Partial<PreflightFacts> = {}): string[] =>
  checkPreflight(facts(patch)).map((item) => item.code);

describe("工作树与构建", () => {
  it("正常只读实例通过", () => {
    expect(codes()).toEqual([]);
  });

  it("从仓库之外启动时拒绝", () => {
    expect(codes({ cwd: "/work" })).toContain("CWD_OUTSIDE_PROJECT");
  });

  it("包名不符时拒绝", () => {
    expect(codes({ packageName: "stock-strategy-evolution" })).toContain("WRONG_PACKAGE");
  });

  it("缺前端构建时拒绝", () => {
    expect(codes({ webBuildPresent: false })).toContain("WEB_BUILD_MISSING");
  });

  it("未显式声明调度模式时拒绝", () => {
    expect(codes({ scheduler: "unset" })).toContain("SCHEDULER_UNSPECIFIED");
  });
});

describe("实例身份", () => {
  it("接管模式没有固定 oid 时拒绝", () => {
    expect(codes({ mode: "takeover", database: "stock", scheduler: "off" })).toContain("IDENTITY_UNPINNED");
  });

  it("同名空库 oid 不同时拒绝", () => {
    expect(
      codes({
        mode: "takeover",
        database: "stock",
        databaseOid: "999999",
        takeoverDbOid: "16384",
        takeoverConfirmed: true,
      }),
    ).toContain("IDENTITY_MISMATCH");
  });

  it("接管模式未确认时拒绝", () => {
    expect(
      codes({ mode: "takeover", database: "stock", databaseOid: "16384", takeoverDbOid: "16384" }),
    ).toContain("TAKEOVER_UNCONFIRMED");
  });

  it("身份、确认、库都匹配时通过", () => {
    expect(
      codes({
        mode: "takeover",
        database: "stock",
        databaseOid: "16384",
        takeoverDbOid: "16384",
        takeoverConfirmed: true,
      }),
    ).toEqual([]);
  });
});

describe("调度模式", () => {
  it("只读模式不允许开调度", () => {
    expect(codes({ mode: "readonly", scheduler: "on" })).toContain("SCHEDULER_IN_READONLY");
  });

  it("未进接管模式却在正式库开调度时拒绝", () => {
    expect(
      codes({ mode: "readonly", database: "stock", scheduler: "on" }),
    ).toContain("SCHEDULER_ON_TARGET_DB");
  });
});

describe("启动摘要", () => {
  it("包含工作目录、库、oid、模式与调度状态", () => {
    const text = preflightSummary(facts());
    expect(text).toContain("database=stock");
    expect(text).toContain("oid=16384");
    expect(text).toContain("mode=readonly");
    expect(text).toContain("scheduler=off");
  });
});

// 启动守护：正式库 stock 上不得在未确认时启动调度。

function startupFacts(patch: Partial<StartupFacts> = {}): StartupFacts {
  return {
    database: "stock",
    readOnly: false,
    mode: "readonly",
    takeoverConfirmed: false,
    log: () => {},
    ...patch,
  };
}

function run(target: StartupFacts): string {
  try {
    assertStartupSafe(target);
    return "OK";
  } catch (error) {
    return (error as Error).message;
  }
}

describe("正式库启动保护", () => {
  it("只读服务允许启动并记录", () => {
    const logs: string[] = [];
    expect(run(startupFacts({ readOnly: true, log: (m) => logs.push(m) }))).toBe("OK");
    expect(logs.length).toBe(1);
  });

  it("只读服务若忘了 WORKBENCH_READONLY，拒绝启动调度", () => {
    expect(run(startupFacts())).toContain("拒绝在正式库 stock 上启动调度");
  });

  it("隔离模式连到 stock 也拒绝", () => {
    expect(run(startupFacts({ mode: "isolated" }))).toContain("拒绝在正式库 stock 上启动调度");
  });

  it("接管模式未确认时拒绝", () => {
    expect(run(startupFacts({ mode: "takeover" }))).toContain("接管模式未确认");
  });

  it("接管模式已确认时允许", () => {
    expect(run(startupFacts({ mode: "takeover", takeoverConfirmed: true }))).toBe("OK");
  });

  it("非正式库不受限制", () => {
    expect(run(startupFacts({ database: "stock_rebuild" }))).toBe("OK");
  });
});
