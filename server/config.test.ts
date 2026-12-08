// 启动口径：直接入口声明只读/关调度必须真的生效，自相矛盾的配置一律拒绝启动。
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { loadConfig } from "./config.js";

const KEYS = ["DATABASE_URL", "WORKBENCH_MODE", "WORKBENCH_SCHEDULER", "WORKBENCH_READONLY"] as const;
const saved = new Map<string, string | undefined>();

function setEnv(values: Record<string, string | undefined>): void {
  for (const key of KEYS) {
    const next = key in values ? values[key] : saved.get(key);
    if (next === undefined) delete process.env[key];
    else process.env[key] = next;
  }
}

beforeEach(() => {
  for (const key of KEYS) {
    if (!saved.has(key)) saved.set(key, process.env[key]);
  }
  setEnv({ DATABASE_URL: "postgres://stub/none" });
});

afterEach(() => {
  for (const key of KEYS) {
    const value = saved.get(key);
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
});

describe("只读与调度口径", () => {
  it("WORKBENCH_MODE=readonly 就是只读（直接入口不再忽略它）", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_MODE: "readonly" });
    const config = loadConfig();
    expect(config.readOnly).toBe(true);
    expect(config.readOnlySources).toEqual(["WORKBENCH_MODE=readonly"]);
  });

  it("WORKBENCH_SCHEDULER=off 只关调度，不再等于只读", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_SCHEDULER: "off" });
    const config = loadConfig();
    expect(config.readOnly).toBe(false);
    expect(config.readOnlySources).toEqual([]);
    expect(config.schedulerEnabled).toBe(false);
  });

  it("调度开着且没有只读声明时，调度与写入都按能力位放行", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_SCHEDULER: "on" });
    const config = loadConfig();
    expect(config.readOnly).toBe(false);
    expect(config.schedulerEnabled).toBe(true);
  });

  it("只读与调度关闭可以并存，日志只列只读来源", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_MODE: "readonly", WORKBENCH_SCHEDULER: "off" });
    const config = loadConfig();
    expect(config.readOnlySources).toEqual(["WORKBENCH_MODE=readonly"]);
    expect(config.schedulerEnabled).toBe(false);
  });

  it("什么都没声明时保持原行为（非只读，由预检/接管守卫把关）", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none" });
    expect(loadConfig().readOnly).toBe(false);
    expect(loadConfig().readOnlySources).toEqual([]);
  });

  it("自相矛盾的配置拒绝启动，不猜谁优先", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_MODE: "readonly", WORKBENCH_SCHEDULER: "on" });
    expect(() => loadConfig()).toThrow(/冲突/u);
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_MODE: "readonly", WORKBENCH_READONLY: "0" });
    expect(() => loadConfig()).toThrow(/冲突/u);
  });

  it("非法取值直接拒绝，不当成默认", () => {
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_SCHEDULER: "maybe" });
    expect(() => loadConfig()).toThrow(/WORKBENCH_SCHEDULER 非法/u);
    setEnv({ DATABASE_URL: "postgres://stub/none", WORKBENCH_MODE: "prod" });
    expect(() => loadConfig()).toThrow(/WORKBENCH_MODE 非法/u);
  });
});
