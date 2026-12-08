// 写入口守卫：三种模式（只读/隔离验收/正式接管）的放行与拒绝矩阵。
// 纯判断函数测试，不连数据库；库名由用例直接给出。
import { describe, expect, it } from "vitest";
import {
  checkTakeoverIdentity,
  decideBackupAction,
  decideWorkbenchWrite,
  describeWriteAccess,
  readGuardEnv,
  type GuardEnv,
  type InstanceIdentity,
} from "./write-guard.js";

function env(patch: Partial<GuardEnv> = {}): GuardEnv {
  return {
    mode: "readonly",
    writeEnabled: false,
    takeoverDb: "stock",
    takeoverDbOid: null,
    takeoverConfirmed: false,
    capabilities: [],
    backupEnabled: false,
    restoreEnabled: false,
    ...patch,
  };
}

function failCode(fn: () => unknown): string {
  try {
    fn();
    return "OK";
  } catch (error) {
    return (error as { code?: string }).code ?? "";
  }
}

describe("只读模式", () => {
  it("即使开了写入开关也拒绝，不写任何表", () => {
    const target = env({ mode: "readonly", writeEnabled: true });
    expect(failCode(() => decideWorkbenchWrite(target, "stock_rebuild"))).toBe("WRITE_READONLY");
  });
});

describe("正式接管模式", () => {
  const base = env({
    mode: "takeover",
    writeEnabled: true,
    takeoverDb: "stock",
    capabilities: ["plan", "collect"],
  });

  it("没有能力白名单时拒绝，避免接管变成全库可写", () => {
    expect(failCode(() => decideWorkbenchWrite(env({ ...base, capabilities: [] }), "stock", "plan")))
      .toBe("CAPABILITY_UNSPECIFIED");
  });

  it("写入必须声明具体能力", () => {
    expect(failCode(() => decideWorkbenchWrite(base, "stock"))).toBe("CAPABILITY_UNSPECIFIED");
  });

  it("未授权能力拒绝", () => {
    expect(failCode(() => decideWorkbenchWrite(base, "stock", "settings"))).toBe("CAPABILITY_DENIED");
  });

  it("未显式确认时拒绝", () => {
    expect(failCode(() => decideWorkbenchWrite(base, "stock", "plan"))).toBe("TAKEOVER_UNCONFIRMED");
  });

  it("确认后仍拒绝非声明目标库", () => {
    const confirmed = env({ ...base, takeoverConfirmed: true });
    expect(failCode(() => decideWorkbenchWrite(confirmed, "stock_rebuild", "plan"))).toBe("TAKEOVER_MISMATCH");
  });

  it("模式、确认、目标库与能力都匹配时放行", () => {
    const confirmed = env({ ...base, takeoverConfirmed: true });
    expect(decideWorkbenchWrite(confirmed, "stock", "plan")).toEqual({
      database: "stock",
      mode: "takeover",
      capability: "plan",
    });
  });
});

describe("实例状态描述", () => {
  it("只读实例返回不可写与原因码", () => {
    const access = describeWriteAccess(env(), "stock");
    expect(access.can_write).toBe(false);
    expect(access.code).toBe("WRITE_READONLY");
  });

  it("接管实例在声明库上返回可写", () => {
    const access = describeWriteAccess(
      env({
        mode: "takeover", writeEnabled: true, takeoverDb: "stock",
        takeoverConfirmed: true, capabilities: ["plan"],
      }),
      "stock",
    );
    expect(access.can_write).toBe(true);
    expect(access.mode).toBe("takeover");
  });
});

describe("环境变量解析", () => {
  const keys = [
    "WORKBENCH_MODE",
    "WORKBENCH_WRITE_ENABLED",
    "WORKBENCH_TAKEOVER_DB",
    "WORKBENCH_TAKEOVER_CONFIRM",
    "WORKBENCH_WRITE_CAPABILITIES",
  ] as const;
  const saved = new Map<string, string | undefined>();

  function clear(): void {
    for (const key of keys) delete process.env[key];
  }

  it("没有配置时是只读，并保留正式目标库的声明值", () => {
    for (const key of keys) {
      saved.set(key, process.env[key]);
      delete process.env[key];
    }
    try {
      const parsed = readGuardEnv();
      expect(parsed.mode).toBe("readonly");
      expect(parsed.takeoverDb).toBe("stock");
      expect(parsed.capabilities).toEqual([]);
    } finally {
      clear();
      for (const [key, value] of saved) if (value !== undefined) process.env[key] = value;
    }
  });

  it("已退役的隔离模式不再被接受：声明 isolated 直接报错", () => {
    for (const key of keys) {
      saved.set(key, process.env[key]);
      delete process.env[key];
    }
    try {
      process.env.WORKBENCH_MODE = "isolated";
      expect(failCode(() => readGuardEnv())).toBe("MODE_INVALID");
      // 只设写入开关不再反推可写：默认仍是只读
      delete process.env.WORKBENCH_MODE;
      process.env.WORKBENCH_WRITE_ENABLED = "1";
      expect(readGuardEnv().mode).toBe("readonly");
    } finally {
      clear();
      for (const [key, value] of saved) if (value !== undefined) process.env[key] = value;
    }
  });
});

describe("备份导出与恢复", () => {
  const takeover = (patch: Partial<GuardEnv> = {}): GuardEnv =>
    env({
      mode: "takeover",
      writeEnabled: true,
      takeoverDb: "stock",
      takeoverConfirmed: true,
      capabilities: ["export", "restore"],
      backupEnabled: true,
      restoreEnabled: true,
      ...patch,
    });

  it("只读实例一律拒绝备份动作", () => {
    const target = env({ backupEnabled: true, restoreEnabled: true });
    expect(failCode(() => decideBackupAction(target, "stock_rebuild", "export"))).toBe("BACKUP_READONLY");
    expect(failCode(() => decideBackupAction(target, "stock_rebuild", "restore"))).toBe("BACKUP_READONLY");
  });

  it("未开备份总开关时导出和恢复都拒绝", () => {
    const target = takeover({ backupEnabled: false });
    expect(failCode(() => decideBackupAction(target, "stock", "export"))).toBe("BACKUP_DISABLED");
    expect(failCode(() => decideBackupAction(target, "stock", "restore"))).toBe("BACKUP_DISABLED");
  });

  it("运行实例不提供恢复入口：恢复命令一律拒绝", () => {
    const target = takeover();
    expect(decideBackupAction(target, "stock", "export").capability).toBe("export");
    expect(failCode(() => decideBackupAction(target, "stock", "restore"))).toBe("RESTORE_FORBIDDEN");
  });

  it("正式接管库禁止恢复备份", () => {
    const target = env({
      mode: "takeover",
      writeEnabled: true,
      takeoverDb: "stock",
      takeoverConfirmed: true,
      capabilities: ["restore", "export"],
      backupEnabled: true,
      restoreEnabled: true,
    });
    expect(failCode(() => decideBackupAction(target, "stock", "restore"))).toBe("RESTORE_FORBIDDEN");
    expect(decideBackupAction(target, "stock", "export").capability).toBe("export");
  });

    });

describe("实例身份（同名库误接防护）", () => {
  const identity = (patch: Partial<InstanceIdentity> = {}): InstanceIdentity => ({
    database: "stock",
    database_oid: "16384",
    server_addr: "127.0.0.1",
    server_port: 55432,
    server_version: "16.4",
    ...patch,
  });
  const takeoverEnv = (patch: Partial<GuardEnv> = {}): GuardEnv =>
    env({
      mode: "takeover",
      writeEnabled: true,
      takeoverDb: "stock",
      takeoverConfirmed: true,
      capabilities: ["plan"],
      ...patch,
    });

  it("未固定 oid 时拒绝接管写入", () => {
    expect(failCode(() => checkTakeoverIdentity(takeoverEnv(), identity())))
      .toBe("TAKEOVER_IDENTITY_MISSING");
  });

  it("同名但 oid 不同的新库被拒绝", () => {
    const target = takeoverEnv({ takeoverDbOid: "16384" });
    expect(failCode(() => checkTakeoverIdentity(target, identity({ database_oid: "999999" }))))
      .toBe("TAKEOVER_IDENTITY_MISMATCH");
  });

  it("oid 一致时通过", () => {
    const target = takeoverEnv({ takeoverDbOid: "16384" });
    expect(failCode(() => checkTakeoverIdentity(target, identity()))).toBe("OK");
  });

  it("实例状态会带上 oid 不一致的原因", () => {
    const access = describeWriteAccess(
      takeoverEnv({ takeoverDbOid: "16384" }),
      "stock",
      identity({ database_oid: "999999" }),
    );
    expect(access.can_write).toBe(false);
    expect(access.code).toBe("TAKEOVER_IDENTITY_MISMATCH");
  });
});
