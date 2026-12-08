// 备份入口守卫：导出/恢复在调用任何备份命令之前就被拒绝或放行。
// 用替身顶掉 export/restore 实现，确保拒绝路径上不会真的跑 pg_dump / pg_restore。
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fs from "node:fs/promises";
import path from "node:path";
import pg from "pg";

const mocks = vi.hoisted(() => ({
  exportVolume: vi.fn(),
  restoreVolume: vi.fn(),
}));

vi.mock("./export.js", () => ({ exportVolume: mocks.exportVolume }));
vi.mock("./restore.js", () => ({ restoreVolume: mocks.restoreVolume }));

import { volumeRoutes } from "./routes.js";

const GUARD_KEYS = [
  "WORKBENCH_MODE",
  "WORKBENCH_WRITE_ENABLED",
    "WORKBENCH_TAKEOVER_DB",
  "WORKBENCH_TAKEOVER_CONFIRM",
  "WORKBENCH_WRITE_CAPABILITIES",
  "WORKBENCH_BACKUP_ENABLED",
  "WORKBENCH_RESTORE_ENABLED",
  "DATABASE_URL",
] as const;

const saved = new Map<string, string | undefined>();

beforeEach(() => {
  for (const key of GUARD_KEYS) {
    saved.set(key, process.env[key]);
    delete process.env[key];
  }
  process.env.DATABASE_URL = "postgres://stock:placeholder@127.0.0.1:55432/stock_rebuild";
  mocks.exportVolume.mockReset();
  mocks.restoreVolume.mockReset();
  mocks.exportVolume.mockResolvedValue({
    dumpPath: "/tmp/fake.dump",
    manifestPath: "/tmp/fake.json",
    tool: "pg_dump",
    pruned: 0,
    manifest: { exported_at: "2026-11-25T00:00:00.000Z" },
  });
  mocks.restoreVolume.mockResolvedValue({
    dumpPath: "/tmp/fake.dump",
    targetUrl: "postgres://stock:placeholder@127.0.0.1:55432/stock_rebuild",
    tool: "pg_restore",
    diffs: [],
  });
});

afterEach(() => {
  for (const [key, value] of saved) {
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
  saved.clear();
});

function poolFor(database: string, oid = "16384"): pg.Pool {
  return {
    query: async () => ({
      rows: [{ database, database_oid: oid, server_addr: "127.0.0.1", server_port: 55432, server_version: "16.4" }],
    }),
  } as unknown as pg.Pool;
}

async function failCode(fn: () => Promise<unknown>): Promise<string> {
  try {
    await fn();
    return "OK";
  } catch (error) {
    return ((error as { code?: string }).code ?? "") as string;
  }
}

function enableTakeover(): void {
  process.env.WORKBENCH_MODE = "takeover";
  process.env.WORKBENCH_WRITE_ENABLED = "1";
  process.env.WORKBENCH_TAKEOVER_DB = "stock";
  process.env.WORKBENCH_TAKEOVER_DB_OID = "16384";
  process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
  process.env.WORKBENCH_WRITE_CAPABILITIES = "export,restore";
  process.env.WORKBENCH_BACKUP_ENABLED = "1";
  process.env.WORKBENCH_RESTORE_ENABLED = "1";
}

describe("只读实例", () => {
  it("导出直接拒绝，且不调用导出命令", async () => {
    const pool = poolFor("stock");
    const code = await failCode(() => volumeRoutes.exportNow({ pool, body: {} } as never));
    expect(code).toBe("BACKUP_READONLY");
    expect(mocks.exportVolume).not.toHaveBeenCalled();
  });

  it("恢复在参数校验之前就被拒绝，也不调用恢复命令", async () => {
    const pool = poolFor("stock");
    // 路径本身非法（会 400），守卫先跑就应当得到 403，证明顺序正确。
    const code = await failCode(() =>
      volumeRoutes.restore({ pool, body: { path: "../../etc/passwd" } } as never),
    );
    expect(code).toBe("BACKUP_READONLY");
    expect(mocks.restoreVolume).not.toHaveBeenCalled();
  });
});

describe("备份与恢复入口", () => {
  it("未开备份总开关时导出与恢复都拒绝", async () => {
    process.env.WORKBENCH_MODE = "takeover";
    process.env.WORKBENCH_WRITE_ENABLED = "1";
    process.env.WORKBENCH_TAKEOVER_DB = "stock";
    process.env.WORKBENCH_TAKEOVER_DB_OID = "16384";
    process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
    process.env.WORKBENCH_WRITE_CAPABILITIES = "export,restore";
    const pool = poolFor("stock");
    expect(await failCode(() => volumeRoutes.exportNow({ pool, body: {} } as never))).toBe("BACKUP_DISABLED");
    expect(
      await failCode(() => volumeRoutes.restore({ pool, body: { path: "x.dump" } } as never)),
    ).toBe("BACKUP_DISABLED");
    expect(mocks.exportVolume).not.toHaveBeenCalled();
    expect(mocks.restoreVolume).not.toHaveBeenCalled();
  });

  it("接管 + export 能力时导出放行", async () => {
    enableTakeover();
    const pool = poolFor("stock");
    await expect(volumeRoutes.exportNow({ pool, body: {} } as never)).resolves.toBeTruthy();
    expect(mocks.exportVolume).toHaveBeenCalledTimes(1);
  });

  it("运行实例不再提供恢复入口：即使全部授权也拒绝", async () => {
    enableTakeover();
    const pool = poolFor("stock");
    const code = await failCode(() =>
      volumeRoutes.restore({ pool, body: { path: "x.dump" } } as never));
    expect(code).toBe("RESTORE_FORBIDDEN");
    expect(mocks.restoreVolume).not.toHaveBeenCalled();
  });
});

describe("正式接管实例", () => {
  it("恢复一律拒绝，导出按能力放行", async () => {
    process.env.WORKBENCH_MODE = "takeover";
    process.env.WORKBENCH_WRITE_ENABLED = "1";
    process.env.WORKBENCH_TAKEOVER_DB = "stock";
    process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
    process.env.WORKBENCH_WRITE_CAPABILITIES = "export";
    process.env.WORKBENCH_BACKUP_ENABLED = "1";
    process.env.WORKBENCH_RESTORE_ENABLED = "1";
    process.env.WORKBENCH_TAKEOVER_DB_OID = "16384";

    const pool = poolFor("stock");
    expect(
      await failCode(() => volumeRoutes.restore({ pool, body: { path: "x.dump" } } as never)),
    ).toBe("RESTORE_FORBIDDEN");
    expect(mocks.restoreVolume).not.toHaveBeenCalled();
    await expect(volumeRoutes.exportNow({ pool, body: {} } as never)).resolves.toBeTruthy();
    expect(mocks.exportVolume).toHaveBeenCalledTimes(1);
  });

  it("导出未列能力时拒绝", async () => {
    process.env.WORKBENCH_MODE = "takeover";
    process.env.WORKBENCH_WRITE_ENABLED = "1";
    process.env.WORKBENCH_TAKEOVER_DB = "stock";
    process.env.WORKBENCH_TAKEOVER_CONFIRM = "1";
    process.env.WORKBENCH_WRITE_CAPABILITIES = "plan";
    process.env.WORKBENCH_BACKUP_ENABLED = "1";

    const pool = poolFor("stock");
    expect(await failCode(() => volumeRoutes.exportNow({ pool, body: {} } as never))).toBe("CAPABILITY_DENIED");
    expect(mocks.exportVolume).not.toHaveBeenCalled();
  });
});
