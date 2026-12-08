// 子 Agent 任务流程：继承/覆盖的并发令牌与读取形态（不写库、不发请求）。

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { getAgentTaskPrompt, versionToken, setAgentTaskPrompt } from "./task-prompt-service.js";

class FakePromptDb {
  constructor(
    private readonly opts: {
      override?: { prompt_id: string } | null;
      versions?: Array<{ revision_id: string; revision_no: number; sha256: string; change_summary: string | null; created_at: string; content: string }>;
      base?: { prompt_id: string; revision_id: string; revision_no: number; sha256: string; content: string } | null;
    },
  ) {}

  async query(sql: string): Promise<{ rows: unknown[] }> {
    if (sql.includes("FROM agent WHERE id")) return { rows: [{ id: "7", name: "A股价值派" }] };
    if (sql.includes("FROM job_definition d")) {
      return { rows: this.opts.base ? [this.opts.base] : [] };
    }
    if (sql.includes("FROM agent_task_prompt WHERE agent_id")) {
      return { rows: this.opts.override ? [this.opts.override] : [] };
    }
    if (sql.includes("FROM job_prompt_revision r")) return { rows: this.opts.versions ?? [] };
    return { rows: [] };
  }
}

const base = {
  prompt_id: "11", revision_id: "101", revision_no: 1, sha256: "a".repeat(64), content: "任务默认流程",
};

describe("任务流程版本令牌", () => {
  it("继承与覆盖用不同前缀，修订号相同也不会被当成同一版", () => {
    expect(versionToken("inherit", "101")).not.toBe(versionToken("agent", "101"));
    expect(versionToken("inherit", "101")).toBe("inherit:101");
    expect(versionToken("agent", "101")).toBe("agent:101");
  });
});

describe("读取子 Agent 任务流程", () => {
  it("没有覆盖时来源是 inherit，并给出继承基线供对照", async () => {
    const view = await getAgentTaskPrompt(new FakePromptDb({ override: null, base }) as never, {
      agentId: "7", taskCode: "workbench_sector_analysis",
    });
    expect(view.effective.source).toBe("inherit");
    expect(view.effective.version_token).toBe("inherit:101");
    expect(view.effective.revision_no).toBe(1);
    expect(view.effective.inherited_from?.revision_id).toBe("101");
    expect(view.versions).toEqual([]);
  });

  it("有覆盖时来源是 agent，版本列表带正文供历史对照", async () => {
    const versions = [{
      revision_id: "205", revision_no: 2, sha256: "b".repeat(64),
      change_summary: "调整双日确认", created_at: "2026-11-27T09:00:00Z", content: "本 Agent 流程 v2",
    }, {
      revision_id: "204", revision_no: 1, sha256: "c".repeat(64),
      change_summary: null, created_at: "2026-11-26T09:00:00Z", content: "本 Agent 流程 v1",
    }];
    const view = await getAgentTaskPrompt(new FakePromptDb({
      override: { prompt_id: "21" }, versions, base,
    }) as never, { agentId: "7", taskCode: "workbench_sector_analysis" });
    expect(view.effective.source).toBe("agent");
    expect(view.effective.version_token).toBe("agent:205");
    expect(view.versions).toHaveLength(2);
    expect(view.versions[1]!.content).toBe("本 Agent 流程 v1");
    // 覆盖时也保留继承基线，页面才能对照"默认流程是什么样"
    expect(view.effective.inherited_from?.revision_id).toBe("101");
  });
});

// 子 Agent 任务流程的真实写入路径：继承 → 自定义 → 恢复继承 → 再自定义，以及并发保存返回 409。
// 用内存假库跑完整服务调用链（含事务内串行锁、版本编号、CAS 令牌），不连真实数据库。

interface Rev { id: string; prompt_id: string; revision_no: number; content: string; sha256: string; change_summary: string | null; created_at: string }

class MemoryPromptDb {
  release(): void {}
  prompts: Array<{ id: string; code: string; name: string; current_revision_id: string | null }> = [
    { id: "11", code: "sector_workflow", name: "板块分析工作流", current_revision_id: "101" },
  ];
  revisions: Rev[] = [
    { id: "101", prompt_id: "11", revision_no: 1, content: "任务默认流程", sha256: "a".repeat(64), change_summary: null, created_at: "2026-11-20T00:00:00Z" },
  ];
  overrides = new Map<string, string>();
  private nextId = 500;

  taskCode = "workbench_sector_analysis";

  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[]; rowCount?: number }> {
    const text = sql.replace(/\s+/gu, " ").trim();

    if (text.includes("current_database()")) {
      return { rows: [{ database: "stock", database_oid: "16384", server_addr: "127.0.0.1", server_port: 5432, server_version: "16.15" }] };
    }
    if (text.startsWith("SELECT pg_advisory_xact_lock")) return { rows: [] };
    if (text.includes("FROM agent WHERE id")) return { rows: [{ id: "7", name: "A股价值派" }] };
    if (text.includes("FROM job_definition d")) {
      return { rows: [{ prompt_id: "11", revision_id: "101", revision_no: 1, sha256: "a".repeat(64), content: "任务默认流程" }] };
    }
    if (text.startsWith("DELETE FROM agent_task_prompt")) {
      this.overrides.delete(`${params[0]}:${params[1]}`);
      return { rows: [] };
    }
    if (text.includes("FROM agent_task_prompt WHERE agent_id")) {
      const promptId = this.overrides.get(`${params[0]}:${params[1]}`);
      return { rows: promptId ? [{ prompt_id: promptId }] : [] };
    }
    if (text.startsWith("INSERT INTO job_prompt ")) {
      const code = String(params[0]);
      const found = this.prompts.find((row) => row.code === code);
      if (found) return { rows: [{ id: found.id }] };
      const created = { id: String(this.nextId++), code, name: String(params[1]), current_revision_id: null };
      this.prompts.push(created);
      return { rows: [{ id: created.id }] };
    }
    if (text.startsWith("INSERT INTO agent_task_prompt ")) {
      this.overrides.set(`${params[0]}:${params[1]}`, String(params[2]));
      return { rows: [] };
    }
    if (text.startsWith("SELECT max(revision_no)")) {
      const promptId = String(params[0]);
      const max = this.revisions.filter((row) => row.prompt_id === promptId).reduce((top, row) => Math.max(top, row.revision_no), 0);
      return { rows: [{ n: max }] };
    }
    if (text.startsWith("INSERT INTO job_prompt_revision ")) {
      const revision: Rev = {
        id: String(this.nextId++), prompt_id: String(params[0]), revision_no: Number(params[1]),
        content: String(params[2]), sha256: String(params[3]), change_summary: (params[4] as string | null) ?? null,
        created_at: new Date().toISOString(),
      };
      this.revisions.push(revision);
      return { rows: [{ id: revision.id }] };
    }
    if (text.startsWith("UPDATE job_prompt SET current_revision_id")) {
      const prompt = this.prompts.find((row) => row.id === String(params[1]));
      if (prompt) prompt.current_revision_id = String(params[0]);
      return { rows: [] };
    }
    if (text.includes("SELECT r.id::text, r.revision_no FROM job_prompt_revision")) {
      const promptId = String(params[0]);
      const rows = this.revisions.filter((row) => row.prompt_id === promptId)
        .sort((left, right) => right.revision_no - left.revision_no);
      return { rows: rows[0] ? [{ id: rows[0].id, revision_no: rows[0].revision_no }] : [] };
    }
    if (text.includes("FROM job_prompt_revision r")) {
      const promptId = String(params[0]);
      const rows = this.revisions
        .filter((row) => row.prompt_id === promptId)
        .sort((left, right) => right.revision_no - left.revision_no)
        .map((row) => ({
          revision_id: row.id, revision_no: row.revision_no, sha256: row.sha256,
          change_summary: row.change_summary, created_at: row.created_at, content: row.content,
        }));
      return { rows };
    }
    return { rows: [] };
  }
}

const taskCode = "workbench_sector_analysis";

describe("任务流程写入路径", () => {
  beforeEach(() => {
    vi.stubEnv("WORKBENCH_MODE", "takeover");
    vi.stubEnv("WORKBENCH_WRITE_ENABLED", "1");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB", "stock");
    vi.stubEnv("WORKBENCH_TAKEOVER_DB_OID", "16384");
    vi.stubEnv("WORKBENCH_TAKEOVER_CONFIRM", "1");
    vi.stubEnv("WORKBENCH_WRITE_CAPABILITIES", "plan,settings");
  });
  afterEach(() => { vi.unstubAllEnvs(); });

  it("继承 → 自定义 → 恢复继承 → 再自定义，版本号连续且历史正文可读", async () => {
    const db = new MemoryPromptDb();

    const inherit = await getAgentTaskPrompt(db as never, { agentId: "7", taskCode });
    expect(inherit.effective.source).toBe("inherit");
    expect(inherit.effective.version_token).toBe("inherit:101");

    const first = await setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "custom", expected_revision_id: "inherit:101",
      content: "我的板块流程 v1", change_summary: "首次自定义",
    });
    expect(first.effective.source).toBe("agent");
    expect(first.effective.revision_no).toBe(1);
    expect(first.versions).toHaveLength(1);

    const reset = await setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "reset_inherit", expected_revision_id: first.effective.version_token,
    });
    expect(reset.effective.source).toBe("inherit");
    expect(reset.effective.version_token).toBe("inherit:101");

    // 恢复后再自定义：复用同一 prompt，从最大修订号续编，不撞 v1
    const again = await setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "custom", expected_revision_id: "inherit:101",
      content: "我的板块流程 v2", change_summary: "恢复后重改",
    });
    expect(again.effective.source).toBe("agent");
    expect(again.effective.revision_no).toBe(2);
    expect(again.versions.map((row) => row.revision_no)).toEqual([2, 1]);
    expect(again.versions[1]!.content).toBe("我的板块流程 v1");
  });

  it("并发保存：第二次用过期令牌返回 409，并给出当前令牌", async () => {
    const db = new MemoryPromptDb();
    const base = await getAgentTaskPrompt(db as never, { agentId: "7", taskCode });
    const saved = await setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "custom", expected_revision_id: base.effective.version_token,
      content: "第一个保存",
    });
    // 另一个页面还拿着继承令牌提交
    await expect(setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "custom", expected_revision_id: "inherit:101",
      content: "过期的保存",
    })).rejects.toMatchObject({
      code: "AGENT_PROMPT_CONFLICT",
      extra: { current_revision_id: saved.effective.version_token },
    });
  });

  it("非令牌形式的 expected_revision_id 直接 400，不再按纯数字校验", async () => {
    const db = new MemoryPromptDb();
    await expect(setAgentTaskPrompt(db as never, {
      agentId: "7", taskCode, mode: "custom", expected_revision_id: "101",
      content: "纯数字令牌",
    })).rejects.toMatchObject({ code: "BAD_REQUEST" });
  });
});
