// 板块只读工具的授权、分页与截止：越权板块/标的拒绝，分页有上限，行情只看到截止前。

import { describe, expect, it } from "vitest";
import {
  readMarketBars, readSectorDetail, readSectorMembers, registerSummaryEvidence,
  resolveEvidenceRefs, SECTOR_TOOL_LIMITS, type SectorToolScope,
} from "./sector-tools.js";
import { sectorStagePayloadHint } from "./submission-service.js";
import { requestShapeOf } from "./agent-tool-loop.js";
import {
  emptySectorEvidence, freezeSectorSummary, persistSectorEvidence, readSectorEvidence,
  readSectorEvidenceBranch, writeSectorEvidence, type SectorEvidenceArtifact,
} from "./sector-evidence.js";

function scope(): SectorToolScope {
  return {
    date: "2026-11-27",
    cutoff: "2026-11-27T10:30:00Z",
    boards: new Map([
      ["881101.TI", { name: "种植业与林业", coverage: "evaluable" }],
      ["885311.TI", { name: "智能电网", coverage: "evaluable" }],
    ]),
    boardMembers: {
      "881101.TI": ["000001.SZ", "000002.SZ"],
      "885311.TI": ["600001.SH"],
    },
    evidence: new Map(),
    counter: { n: 0 },
  };
}

class FakeDb {
  statements: string[] = [];
  constructor(private readonly rowsFor: (sql: string, params: unknown[]) => unknown[] = () => []) {}
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.statements.push(sql.replace(/\s+/gu, " ").trim());
    return { rows: this.rowsFor(sql, params) };
  }
}

describe("板块只读工具授权", () => {
  it("摘要外的板块直接拒绝，不泄漏其它板块", async () => {
    const db = new FakeDb();
    await expect(readSectorDetail(db as never, scope(), { board_codes: ["999999.TI"] }))
      .rejects.toMatchObject({ code: "BOARD_NOT_IN_SUMMARY" });
  });

  it("单次板块数超上限提示拆分", async () => {
    const db = new FakeDb();
    const codes = Array.from({ length: SECTOR_TOOL_LIMITS.detailBoards + 1 }, (_, i) => `B${i}.TI`);
    await expect(readSectorDetail(db as never, scope(), { board_codes: codes }))
      .rejects.toMatchObject({ code: "TOOL_LIMIT_EXCEEDED" });
  });

  it("读行情只允许该板块的冻结成分", async () => {
    const db = new FakeDb();
    await expect(readMarketBars(db as never, scope(), { codes: ["600519.SH"], board_code: "881101.TI" }))
      .rejects.toMatchObject({ code: "INSTRUMENT_NOT_IN_BOARD" });
  });
});

describe("成分分页与截止", () => {
  it("成分按代码分页，给下一页游标与证据号", async () => {
    const db = new FakeDb((sql) => {
      if (sql.includes("SELECT i.code, i.name, today.close")) {
        return [
          { code: "000002.SZ", name: "乙", close: 11, base_close: 10, turnover: 200 },
          { code: "000001.SZ", name: "甲", close: 10, base_close: 10, turnover: 100 },
        ];
      }
      return [];
    });
    const page = await readSectorMembers(db as never, scope(), { board_code: "881101.TI", limit: 1 });
    expect(page.total).toBe(2);
    expect(page.members).toHaveLength(1);
    expect(page.members[0]!.code).toBe("000001.SZ");
    expect(page.next_cursor).toBe(1);
    expect(Object.keys(page.evidence)).toEqual(["M1"]);
  });

  it("成分与行情查询都带 fetched_at 截止", async () => {
    const db = new FakeDb((sql) => (sql.includes("SELECT i.code, i.name, today.close") ? [] : []));
    await readSectorMembers(db as never, scope(), { board_code: "881101.TI" });
    for (const sql of db.statements.filter((text) => text.includes("market_bar"))) {
      expect(sql).toContain("fetched_at <=");
    }
  });

  it("摘要内但没有冻结成分的板块按缺项拒绝，不返回全部标的", async () => {
    const db = new FakeDb();
    const scoped = scope();
    scoped.boards.set("700000.TI", { name: "无成分板块", coverage: "unevaluable" });
    await expect(readSectorMembers(db as never, scoped, { board_code: "700000.TI" }))
      .rejects.toMatchObject({ code: "NO_FROZEN_MEMBERS" });
  });

  it("摘要外的板块在读成分时先被拒，不泄漏其它板块", async () => {
    const db = new FakeDb();
    await expect(readSectorMembers(db as never, scope(), { board_code: "700001.TI" }))
      .rejects.toMatchObject({ code: "BOARD_NOT_IN_SUMMARY" });
  });
});

describe("短证据号链路", () => {
  function ledger(): SectorToolScope {
    const scope = scopeBase();
    registerSummaryEvidence(scope, [
      { evidence_no: "S1", board_code: "881101.TI" },
      { evidence_no: "S2", board_code: "885311.TI" },
    ]);
    return scope;
  }
  const scopeBase = () => scope();

  it("摘要 S* 号登记后可解析成 canonical 引用", () => {
    const scope = ledger();
    expect(resolveEvidenceRefs(scope, ["S1"])).toEqual(["sector:881101.TI:2026-11-27"]);
  });

  it("未下发的短号与直接写 canonical 都拒绝", () => {
    const scope = ledger();
    expect(() => resolveEvidenceRefs(scope, ["S99"])).toThrow(/EVIDENCE_NOT_PROVIDED|不在本分支/);
    expect(() => resolveEvidenceRefs(scope, ["sector:881101.TI:2026-11-27"])).toThrow(/只接受/);
  });

  it("两次取证编号不重复，不会被后一次覆盖", async () => {
    const scope = ledger();
    const db = new FakeDb((sql) => (sql.includes("SELECT i.code, i.name, today.close")
      ? [{ code: "000001.SZ", name: "甲", close: 10, base_close: 10, turnover: 100 }]
      : []));
    const first = await readSectorMembers(db as never, scope, { board_code: "881101.TI" });
    const second = await readSectorMembers(db as never, scope, { board_code: "885311.TI" });
    const firstNo = first.members[0]!.evidence_no as string;
    const secondNo = second.members[0]!.evidence_no as string;
    expect(firstNo).not.toBe(secondNo);
    expect(scope.evidence.get(firstNo)).toBe("market_bar:000001.SZ:2026-11-27");
  });
});

// 板块冻结工具与分批提交的消息契约：范围拒绝给出合法配对，阶段错误给出下一合法阶段。

function scopeOf(overrides: Partial<SectorToolScope> = {}): SectorToolScope {
  return {
    date: "2026-12-03",
    cutoff: "2026-12-03T08:35:46.000Z",
    boards: new Map([
      ["881121.TI", { name: "半导体", coverage: 96 }],
      ["881122.TI", { name: "软件服务", coverage: 92 }],
    ]),
    boardMembers: { "881121.TI": ["600000.SH", "600001.SH", "600002.SH"] },
    evidence: new Map(),
    values: new Map(),
    pending: new Set(),
    counter: { n: 0 },
    granted: [],
    owner: 1,
    allowCollect: false,
    live: true,
    ...overrides,
  } as SectorToolScope;
}

const noDb = { query: async () => { throw new Error("范围校验失败时不应查库"); } };

describe("板块工具的消息契约", () => {
  it("标的不在冻结成分里时，返回该板块的合法 board_code/member_code 配对", async () => {
    await expect(readMarketBars(noDb as never, scopeOf(), {
      codes: ["600999.SH"], board_code: "881121.TI",
    })).rejects.toThrow(/600999\.SH.*881121\.TI\/600000\.SH/u);
  });

  it("板块不在本次摘要里时，给出本次可用板块样例而不是空拒绝", async () => {
    await expect(readMarketBars(noDb as never, scopeOf(), {
      codes: ["600000.SH"], board_code: "999999.TI",
    })).rejects.toThrow(/999999\.TI.*881121\.TI/u);
  });

  it("成分分页每条都带 board_code，配对可以直接沿用", async () => {
    const page = await readSectorMembers(noDb as never, scopeOf({
      snapshot: { readPart: async () => [] } as never,
    }), { board_code: "881121.TI", limit: 2 });
    expect(page.board_code).toBe("881121.TI");
    expect(page.members).toHaveLength(2);
    for (const member of page.members) {
      expect(member.board_code).toBe("881121.TI");
      expect(String(member.code)).toMatch(/^60000/u);
    }
  });
});

describe("分批提交的阶段提示", () => {
  it("还没交板块时，下一阶段是 boards 并给出最小载荷", () => {
    const hint = sectorStagePayloadHint({ boards: null, candidates: [], completed: false });
    expect(hint).toContain("boards");
    expect(hint).toContain('"stage":"boards"');
    expect(hint).toContain("board_code");
  });

  it("已收板块时，下一阶段是 candidates，并给出 complete 的合法退路", () => {
    const hint = sectorStagePayloadHint({ boards: [{ board_code: "881121.TI" }], candidates: [], completed: false });
    expect(hint).toContain('"stage":"candidates"');
    expect(hint).toContain('"stage":"complete"');
    expect(hint).toContain("board_code");
  });

  it("已显式完成的分支不再接受新提交", () => {
    expect(sectorStagePayloadHint({ boards: [], candidates: [], completed: true })).toContain("已显式完成");
  });
});

describe("模型请求诊断", () => {
  it("只输出规模数字，不回显提示词正文", () => {
    const shape = requestShapeOf({ systemPrompt: "内部材料 sk-secret-12345678", messages: [] });
    expect(Object.keys(shape).sort()).toEqual(["bytes", "chars", "tokensEst"]);
    expect(JSON.stringify(shape)).not.toContain("sk-secret");
    expect(shape.bytes).toBeGreaterThan(0);
    expect(shape.tokensEst).toBe(Math.ceil(shape.bytes / 3));
  });
});

// 板块证据账必须能重试回读：版本冻结、已提供证据带值带归属、重试接着发号。
// 只在内存里记账会出现「重试后短号指向别的板块」，本用例锁住持久化这一层。

/** 假运行行：只实现证据账用到的 SELECT … FOR UPDATE / UPDATE artifacts。 */
class FakeRunDb {
  updates: string[] = [];
  private artifacts: unknown[];
  constructor(runId: string, artifacts: unknown[] = []) {
    this.artifacts = artifacts.map((item) => ({ ...(item as object) }));
    if (!this.artifacts.some((item) => (item as { run_id?: string }).run_id === runId)) {
      this.artifacts = artifacts;
    }
  }

  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    const text = sql.replace(/\s+/gu, " ").trim();
    if (text.startsWith("SELECT artifacts FROM job_run")) return { rows: [{ artifacts: this.artifacts }] };
    if (text.startsWith("UPDATE job_run SET artifacts")) {
      this.artifacts = typeof params[1] === "string" ? JSON.parse(params[1] as string) as unknown[] : params[1] as unknown[];
      this.updates.push(text);
      return { rows: [] };
    }
    if (text === "BEGIN" || text === "COMMIT" || text === "ROLLBACK") return { rows: [] };
    return { rows: [] };
  }

  async connect(): Promise<unknown> { return this; }
  async release(): Promise<void> { return; }
}

function ledgerOf(db: FakeRunDb, runId: string): SectorEvidenceArtifact {
  const holder = db as unknown as { artifacts: unknown[] };
  return readSectorEvidence(holder.artifacts, runId);
}

function ledgerScope(overrides: Partial<SectorToolScope> = {}): SectorToolScope {
  return {
    date: "2026-11-27",
    cutoff: "2026-11-27T10:30:00Z",
    boards: new Map([["881101.TI", { name: "种植业与林业", coverage: "evaluable" }]]),
    boardMembers: { "881101.TI": ["000001.SZ"] },
    evidence: new Map(),
    counter: { n: 0 },
    ...overrides,
  };
}

describe("板块证据账", () => {
  it("纯函数：按 kind + run_id 读写，其它 element 原样保留", () => {
    const artifact = writeSectorEvidence(
      [{ kind: "agent_branches", business_key: "b" }],
      { ...emptySectorEvidence("9"), version: "v1" },
    );
    expect(artifact).toHaveLength(2);
    expect(readSectorEvidence(artifact, "9").version).toBe("v1");
    expect(readSectorEvidence(artifact, "10").version).toBe("");
    // 重复写入同一个账只替换，不追加
    const again = writeSectorEvidence(artifact, { ...emptySectorEvidence("9"), version: "v2" });
    expect(again).toHaveLength(2);
    expect(readSectorEvidence(again, "9").version).toBe("v2");
  });

  it("首次执行冻结摘要版本，重试沿用同一版本", async () => {
    const db = new FakeRunDb("12");
    const first = await freezeSectorSummary(db as never, {
      runId: "12", date: "2026-11-27", cutoff: "2026-11-27T10:30:00Z", version: "sha256:aaa",
    });
    expect(first).toMatchObject({ version: "sha256:aaa", frozen: true });
    const again = await freezeSectorSummary(db as never, {
      runId: "12", date: "2026-11-27", cutoff: "2026-11-27T10:30:00Z", version: "sha256:aaa",
    });
    expect(again.frozen).toBe(false);
    expect(ledgerOf(db, "12").version).toBe("sha256:aaa");
  });

  it("版本变了显式失败：同一运行不能混用两份事实", async () => {
    const db = new FakeRunDb("13");
    await freezeSectorSummary(db as never, {
      runId: "13", date: "2026-11-27", cutoff: "2026-11-27T10:30:00Z", version: "sha256:aaa",
    });
    await expect(freezeSectorSummary(db as never, {
      runId: "13", date: "2026-11-27", cutoff: "2026-11-27T10:30:00Z", version: "sha256:bbb",
    })).rejects.toMatchObject({ code: "SUMMARY_VERSION_CHANGED" });
    // 失败不落库，冻结版本保持首次值
    expect(ledgerOf(db, "13").version).toBe("sha256:aaa");
  });

  it("已提供的证据带值与归属，重试接着发号且不覆盖旧号", async () => {
    const db = new FakeRunDb("14");
    const branch = await persistSectorEvidence(db as never, {
      runId: "14", owner: "version-a",
      provided: [
        { no: "S5", ref: "sector:881101.TI:2026-11-27", value: "种植业与林业 覆盖 evaluable" },
        { no: "D6", ref: "sector:881101.TI:2026-11-27", value: "收盘 6.03" },
      ],
    });
    expect(branch.counter).toBe(6);
    expect(branch.entries["D6"]).toMatchObject({ owner: "version-a", value: "收盘 6.03" });

    // 重试：同一短号再次上报不改写首次的值
    const again = await persistSectorEvidence(db as never, {
      runId: "14", owner: "version-a",
      provided: [{ no: "D6", ref: "sector:881101.TI:2026-11-27", value: "被改写的值" }],
    });
    expect(again.entries["D6"]!.value).toBe("收盘 6.03");
    expect(again.counter).toBe(6);

    // 重试回读：拿到同一批短号
    const replayed = await readSectorEvidenceBranch(db as never, { runId: "14", owner: "version-a" });
    expect(Object.keys(replayed.entries).sort()).toEqual(["D6", "S5"]);
    expect(replayed.counter).toBe(6);
  });

  it("分支归属隔离：另一个分支读不到本分支的号", async () => {
    const db = new FakeRunDb("15");
    await persistSectorEvidence(db as never, {
      runId: "15", owner: "version-a",
      provided: [{ no: "M1", ref: "market_bar:000001.SZ:2026-11-27", value: null }],
    });
    const other = await readSectorEvidenceBranch(db as never, { runId: "15", owner: "version-b" });
    expect(other.entries).toEqual({});
    expect(other.counter).toBe(0);
  });

  it("工具取证后立即落账：值、引用、归属都写进运行账", async () => {
    const db = new FakeRunDb("16");
    const provided: Array<{ no: string; ref: string; value: string | null }> = [];
    const toolScope = ledgerScope({
      owner: "version-a",
      persist: async (items) => { provided.push(...items); },
    });
    await readSectorDetail({ query: async () => ({ rows: [{ code: "881101.TI", board_type: "industry", close: 6.03 }] }) } as never,
      toolScope, { board_codes: ["881101.TI"] });
    expect(provided).toHaveLength(1);
    expect(provided[0]!.no).toBe("D1");
    expect(provided[0]!.ref).toBe("sector:881101.TI:2026-11-27");
    expect(provided[0]!.value).toContain("种植业与林业");
    // 落账后不再重复上报同一批
    expect(toolScope.pending?.size).toBe(0);
  });

  it("运行落终态时保留证据账：合并只挑 envelope 会把中途写入的账冲掉", async () => {
    const fs = await import("node:fs/promises");
    const source = await fs.readFile(new URL("../../scheduler/runner.ts", import.meta.url), "utf8");
    const start = source.indexOf("function mergedArtifactsSql");
    const end = source.indexOf("本轮是否已有提交回执", start);
    expect(start).toBeGreaterThan(0);
    expect(end).toBeGreaterThan(start);
    const block = source.slice(start, end);
    expect(block).toContain("agent_branches");
    expect(block).toContain("sector_evidence");
  });

  it("未装配持久化时只在内存里有效，旧执行不会因为缺账报错", async () => {
    const toolScope = ledgerScope();
    const out = await readSectorDetail(
      { query: async () => ({ rows: [] }) } as never, toolScope, { board_codes: ["881101.TI"] });
    expect(out.evidence.D1).toBe("sector:881101.TI:2026-11-27");
    expect(toolScope.pending?.size).toBe(1);
  });
});
