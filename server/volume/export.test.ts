// 工具目标必须显式可核：配了就只认它，不可用直接拒绝，绝不回落其它容器（尤其生产容器）。
import { describe, expect, it } from "vitest";
import { parseToolTarget, resolveConfiguredTool } from "./export.js";

function fakeExec(result: { status: number | null; stdout?: string }) {
  const calls: Array<{ cmd: string; args: string[] }> = [];
  const exec = (cmd: string, args: string[]) => {
    calls.push({ cmd, args });
    return { status: result.status, stdout: result.stdout ?? "", error: result.status === 0 ? undefined : new Error("boom") };
  };
  return { exec: exec as never, calls };
}

describe("工具目标解析", () => {
  it("local 与 docker:<容器> 合法，其它一律判非法", () => {
    expect(parseToolTarget("local")).toEqual({ mode: "local" });
    expect(parseToolTarget("docker:p33-postgres")).toEqual({ mode: "docker", container: "p33-postgres" });
    expect(parseToolTarget(" docker:p33-postgres ")).toEqual({ mode: "docker", container: "p33-postgres" });
    expect(parseToolTarget("")).toBeNull();
    expect(parseToolTarget("docker:")).toMatchObject({ invalid: expect.stringContaining("容器名非法") });
    expect(parseToolTarget("project-postgres-1")).toMatchObject({ invalid: expect.stringContaining("只支持") });
  });

  it("显式 docker 容器可用且版本一致才通过，并记录容器名", () => {
    const fake = fakeExec({ status: 0, stdout: "pg_dump (PostgreSQL) 16.4" });
    const resolved = resolveConfiguredTool({ mode: "docker", container: "p33-postgres" }, "pg_dump", 16, fake.exec);
    expect(resolved).toMatchObject({ tool: { mode: "docker", container: "p33-postgres" } });
    expect(fake.calls[0]?.args).toEqual(["exec", "p33-postgres", "pg_dump", "--version"]);
  });

  it("显式容器不可用时只报原因，不尝试任何其它容器", () => {
    const fake = fakeExec({ status: 125 });
    const resolved = resolveConfiguredTool({ mode: "docker", container: "p33-postgres" }, "pg_dump", 16, fake.exec);
    expect(resolved).toEqual({ reason: expect.stringContaining("不可用") });
    expect(fake.calls.length).toBe(1);
    expect(fake.calls[0]?.args[1]).toBe("p33-postgres");
  });

  it("版本不一致拒绝，即使容器可用", () => {
    const fake = fakeExec({ status: 0, stdout: "pg_dump (PostgreSQL) 15.6" });
    const resolved = resolveConfiguredTool({ mode: "docker", container: "p33-postgres" }, "pg_dump", 16, fake.exec);
    expect(resolved).toEqual({ reason: expect.stringContaining("主版本") });
  });

  it("显式 local 缺失时拒绝，不回落容器", () => {
    const fake = fakeExec({ status: 127 });
    const resolved = resolveConfiguredTool({ mode: "local" }, "pg_dump", 16, fake.exec);
    expect(resolved).toEqual({ reason: expect.stringContaining("不回落容器") });
    expect(fake.calls.length).toBe(1);
  });

  it("非法目标直接拒绝", () => {
    const fake = fakeExec({ status: 0, stdout: "pg_dump (PostgreSQL) 16.4" });
    const resolved = resolveConfiguredTool({ invalid: "无法识别的工具目标：x" }, "pg_dump", 16, fake.exec);
    expect(resolved).toEqual({ reason: expect.stringContaining("无法识别") });
    expect(fake.calls.length).toBe(0);
  });
});
