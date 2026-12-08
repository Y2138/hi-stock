// P3.3 适配器装配：取数替身已退役、真实采集需接管+collect 能力、指标永远不靠替身冒充。
import { beforeEach, describe, expect, it } from "vitest";
import { resolveTaskAdapters } from "./adapters.js";

function setEnv(env: Record<string, string | undefined>): void {
  for (const key of [
    "WORKBENCH_MODE", "WORKBENCH_WRITE_ENABLED",
    "WORKBENCH_TAKEOVER_DB", "WORKBENCH_TAKEOVER_DB_OID", "WORKBENCH_TAKEOVER_CONFIRM",
    "WORKBENCH_WRITE_CAPABILITIES", "WORKBENCH_TASK_STUB", "WORKBENCH_BACKUP_ENABLED",
  ]) {
    delete process.env[key];
  }
  for (const [key, value] of Object.entries(env)) {
    if (value !== undefined) process.env[key] = value;
  }
}

beforeEach(() => {
  setEnv({});
});

const fakePool = {} as never;

describe("取数替身已退役", () => {
  it("任何模式声明 STUB=1 都直接拒绝，不再装配替身", async () => {
    setEnv({ WORKBENCH_MODE: "readonly", WORKBENCH_TASK_STUB: "1" });
    await expect(resolveTaskAdapters(fakePool)).rejects.toMatchObject({ code: "STUB_FORBIDDEN" });
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "collect", WORKBENCH_TASK_STUB: "1",
    });
    await expect(resolveTaskAdapters(fakePool)).rejects.toMatchObject({ code: "STUB_FORBIDDEN" });
  });
});

describe("真实适配器装配条件", () => {
  it("未接管时不装配真实采集，任务会以未注入失败而不是悄悄外采", async () => {
    setEnv({ WORKBENCH_MODE: "readonly" });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.source).toBe("stored-facts");
    expect(adapters.collect).toBeUndefined();
    expect(adapters.indicators).toBeTypeOf("function");
    expect(adapters.reasons.join("；")).toContain("不装配真实采集");
  });

  it("接管但没声明 collect 能力 → 仍不装配真实采集", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "plan",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.collect).toBeUndefined();
    expect(adapters.reasons.join("；")).toContain("collect 能力");
  });

  it("接管 + collect 能力 + 已确认 → 才装配真实采集", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "plan,collect",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.source).toBe("real-collect");
    expect(adapters.collect).toBeTypeOf("function");
  });

  it("接管未确认时也不装配", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_WRITE_CAPABILITIES: "collect",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.collect).toBeUndefined();
  });

  it("指标永远走真实服务（只读已存事实），不随模式变化", async () => {
    setEnv({ WORKBENCH_MODE: "readonly" });
    const readonly = await resolveTaskAdapters(fakePool);
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384",
      WORKBENCH_TAKEOVER_CONFIRM: "1", WORKBENCH_WRITE_CAPABILITIES: "collect",
    });
    const takeover = await resolveTaskAdapters(fakePool);
    expect(readonly.indicators).toBeTypeOf("function");
    expect(takeover.indicators).toBeTypeOf("function");
    expect(readonly.reasons.join("；")).toContain("不外采");
    expect(takeover.reasons.join("；")).toContain("不外采");
  });
});

describe("价值候选与私有备份的装配门", () => {
  it("只有 collect 时价值候选接入、备份不接入", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "plan,collect",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.valueCandidate).toBeTypeOf("function");
    expect(adapters.backup).toBeUndefined();
    expect(adapters.reasons.join("；")).toContain("私有备份未装配");
  });

  it("备份要独立开关与 export 能力：只开开关、没有能力仍然不接入", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "collect", WORKBENCH_BACKUP_ENABLED: "1",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.backup).toBeUndefined();
  });

  it("开关 + export 能力齐了才装配备份", async () => {
    setEnv({
      WORKBENCH_MODE: "takeover", WORKBENCH_WRITE_ENABLED: "1",
      WORKBENCH_TAKEOVER_DB: "stock", WORKBENCH_TAKEOVER_DB_OID: "16384", WORKBENCH_TAKEOVER_CONFIRM: "1",
      WORKBENCH_WRITE_CAPABILITIES: "collect,export", WORKBENCH_BACKUP_ENABLED: "1",
    });
    const adapters = await resolveTaskAdapters(fakePool);
    expect(adapters.backup).toBeTypeOf("function");
    expect(adapters.valueCandidate).toBeTypeOf("function");
  });
});
