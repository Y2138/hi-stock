// 04 多 Agent 子结果：分槽互不覆盖、部分成功不冒充全成功、重试只挑失败分支。
import { describe, expect, it } from "vitest";
import {
  failedVersionIds,
  readBranchArtifact,
  summarizeBranches,
  upsertBranchSlot,
  writeBranchArtifact,
  type AgentBranchSlot,
} from "./branches.js";

const businessKey = "board-scan:2026-11-24";

function slot(versionId: string, status: AgentBranchSlot["status"], attempts = 1): AgentBranchSlot {
  return {
    agent_id: "1", agent_version_id: versionId, version_no: 1,
    status, attempts, output: status === "success" ? { conclusion: `结论-${versionId}` } : null,
    error: status === "failed" ? "模型超时" : null,
    updated_at: "2026-11-24T08:00:00.000Z",
  };
}

describe("多 Agent 分槽", () => {
  it("两个分支各写自己的槽，互不覆盖", () => {
    let artifact = readBranchArtifact([], businessKey);
    artifact = upsertBranchSlot(artifact, slot("v-a", "success"));
    artifact = upsertBranchSlot(artifact, slot("v-b", "failed"));
    const stored = writeBranchArtifact([], artifact);
    const read = readBranchArtifact(stored, businessKey);
    expect(read.slots["v-a"]?.status).toBe("success");
    expect(read.slots["v-b"]?.status).toBe("failed");
    expect(read.slots["v-a"]?.output).toMatchObject({ conclusion: "结论-v-a" });
  });

  it("部分成功不被包装成全成功", () => {
    let artifact = readBranchArtifact([{ other: true }], businessKey);
    artifact = upsertBranchSlot(artifact, slot("v-a", "success"));
    artifact = upsertBranchSlot(artifact, slot("v-b", "failed"));
    const summary = summarizeBranches(artifact);
    expect(summary).toMatchObject({ total: 2, success: 1, failed: 1, partial: true, all_success: false });
    expect(writeBranchArtifact([{ other: true }], artifact).length).toBe(2);
  });

  it("重试只挑失败分支，成功分支保持原样", () => {
    let artifact = readBranchArtifact([], businessKey);
    artifact = upsertBranchSlot(artifact, slot("v-a", "success"));
    artifact = upsertBranchSlot(artifact, slot("v-b", "failed"));
    expect(failedVersionIds(artifact)).toEqual(["v-b"]);
    artifact = upsertBranchSlot(artifact, slot("v-b", "success", 2));
    expect(artifact.slots["v-a"]?.attempts).toBe(1);
    expect(artifact.slots["v-b"]?.attempts).toBe(2);
    expect(summarizeBranches(artifact).all_success).toBe(true);
  });

  it("同一业务键只保留一份分槽产物，其它工件不受影响", () => {
    const stored = writeBranchArtifact([{ kind: "other" }], readBranchArtifact([], businessKey));
    const updated = writeBranchArtifact(stored, upsertBranchSlot(readBranchArtifact(stored, businessKey), slot("v-a", "success")));
    expect(updated.filter((item) => (item as { kind?: string }).kind === "agent_branches").length).toBe(1);
    expect(updated.filter((item) => (item as { kind?: string }).kind === "other").length).toBe(1);
  });
});
