// Token 与工具计量、运行时间线：真实未知值留空，不重复计数，失败可回看。
import { describe, expect, it } from "vitest";
import {
  accumulateUsage, closeRunMetric, openRunMetric, recordToolCall, runMetricKey,
} from "./agent-metrics.js";
import { appendRunEvent, parseTimelineQuery, readRunMetrics, readRunTimeline } from "./agent-timeline.js";

class CapturingDb {
  calls: Array<{ sql: string; params: unknown[] }> = [];
  constructor(private readonly rows: unknown[] = []) {}
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.calls.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
    return { rows: this.rows };
  }
  only(fragment: string) {
    const found = this.calls.find((call) => call.sql.includes(fragment));
    expect(found, `缺少包含 ${fragment} 的语句`).toBeTruthy();
    return found!;
  }
}

/** 按调用顺序返回不同结果集的假库：运行账与 model 事件是两次独立查询。 */
class QueueDb {
  calls: Array<{ sql: string; params: unknown[] }> = [];
  private index = 0;
  constructor(...results: unknown[][]) { this.results = results; }
  private readonly results: unknown[][];
  async query(sql: string, params: unknown[] = []): Promise<{ rows: unknown[] }> {
    this.calls.push({ sql: sql.replace(/\s+/gu, " ").trim(), params });
    const rows = this.results[this.index] ?? [];
    this.index += 1;
    return { rows };
  }
}

describe("Agent 计量", () => {
  it("运行账唯一键按运行+分支+阶段+尝试区分，重试不覆盖上一次", () => {
    const base = { runId: "1511", branchId: "b1", stage: "sector" };
    expect(runMetricKey({ ...base, attempt: 1 })).toBe("job_run:1511:b1:sector:1");
    expect(runMetricKey({ ...base, attempt: 2 })).toBe("job_run:1511:b1:sector:2");
    expect(runMetricKey({ ...base, attempt: 1 })).not.toBe(runMetricKey({ ...base, attempt: 2 }));
    // 缺分支/尝试也各有稳定键，不会互相覆盖
    expect(runMetricKey({ runId: "1", stage: "news" })).toBe("job_run:1:-:news:0");
  });

  it("开账：未知模型不写数字，避免把未知记成某个模型", async () => {
    const db = new CapturingDb([{ id: "77" }]);
    const id = await openRunMetric(db as never, { runKey: "job_run:1:-:news:0", modelId: undefined });
    expect(id).toBe("77");
    const call = db.only("INSERT INTO agent_run_metric");
    expect(call.params).toEqual(["job_run:1:-:news:0", null, null]);
    expect(call.sql).toContain("ON CONFLICT (run_key)");
  });

  it("结账：供应商没给的数字保持原值不变，不用 0 覆盖", async () => {
    const db = new CapturingDb();
    await closeRunMetric(db as never, {
      id: "77", usage: { input: 1200, output: null }, totalMs: 4321, firstTextMs: null, status: "complete",
    });
    const call = db.only("UPDATE agent_run_metric");
    expect(call.params.slice(1, 9)).toEqual([1200, null, null, null, null, 4321, null, "complete"]);
    expect(call.sql).toContain("COALESCE($2, input_tokens)");
  });

  it("工具计量按 (运行账, tool_call_id) 唯一，重复调用只更新", async () => {
    const db = new CapturingDb();
    await recordToolCall(db as never, {
      runMetricId: "77", toolCallId: "call_1", toolName: "read_sector_detail", sequenceNo: 2,
      durationMs: 35, status: "ok", argsBytes: 42, resultBytes: 900,
    });
    const call = db.only("INSERT INTO agent_tool_metric");
    expect(call.sql).toContain("ON CONFLICT (run_metric_id, tool_call_id) DO UPDATE");
    expect(call.params).toEqual([["77"], "call_1", "read_sector_detail", 2, 35, "ok", 42, 900, null, false].flat());
  });

  it("token 累计：一侧未知不会把总量算成已知", () => {
    expect(accumulateUsage({}, { input: 10, output: null })).toEqual({
      input: 10, output: null, cacheRead: null, cacheWrite: null, reasoning: null,
    });
    expect(accumulateUsage({ input: 10, output: null }, { input: 5, output: 3 })).toEqual({
      input: 15, output: 3, cacheRead: null, cacheWrite: null, reasoning: null,
    });
  });
});

describe("运行时间线", () => {
  it("同一事件只推进一次：重复回调不覆盖已记录的过程", async () => {
    const db = new CapturingDb();
    await appendRunEvent(db as never, {
      runId: "1511", branchId: "b1", stage: "news", attempt: 2, seq: 3,
      kind: "model", name: "model-x", status: "max_steps", durationMs: 1200,
      payload: { step: 3, tool_calls: 1 },
    });
    const call = db.only("INSERT INTO run_timeline_event");
    expect(call.sql).toContain("ON CONFLICT (run_id, coalesce(branch_id, ''), attempt, seq, kind) DO NOTHING");
    expect(call.params.slice(0, 9)).toEqual(["1511", "b1", "news", 2, 3, "model", "model-x", "max_steps", 1200]);
    expect(call.params[9]).toBe(JSON.stringify({ step: 3, tool_calls: 1 }));
  });

  it("失败事件单独一类，排障能直接看到错误码", async () => {
    const db = new CapturingDb();
    await appendRunEvent(db as never, {
      runId: "1511", branchId: "b1", stage: "news", attempt: 2, seq: 9,
      kind: "failure", name: "SUBMISSION_REQUIRED", payload: { message: "模型没有调用 submit_market_news" },
    });
    expect(db.only("INSERT INTO run_timeline_event").params[5]).toBe("failure");
  });

  it("读时间线：keyset 游标分页，分支/尝试可筛，多取一条判断下一页", async () => {
    const db = new CapturingDb([
      { id: "11", seq: 1, kind: "model" }, { id: "12", seq: 2, kind: "tool" },
    ]);
    const page = await readRunTimeline(db as never, { runId: "1511", cursor: 10, limit: 1, branchId: "b1", attempt: 2 });
    const call = db.only("FROM run_timeline_event");
    expect(call.params).toEqual(["1511", 10, 2, "b1", 2]);
    expect(call.sql).toContain("AND id > $2::bigint");
    expect(call.sql).toContain("coalesce(branch_id, '') = $4");
    expect(call.sql).toContain("ORDER BY id");
    // 多取到一条说明还有下一页；游标取本页最后一条
    expect(page.events).toHaveLength(1);
    expect(page.next_cursor).toBe(11);
  });

  it("读时间线：最后一页 next_cursor 为 null，limit 有上限", async () => {
    const db = new CapturingDb([{ id: "31", seq: 1, kind: "model" }]);
    const page = await readRunTimeline(db as never, { runId: "1", limit: 5000 });
    expect(page.next_cursor).toBeNull();
    // limit 封顶 500，实际多取一条用于判断下一页
    expect(db.only("FROM run_timeline_event").params[2]).toBe(501);
  });

  it("查询参数解析：不传 attempt 是全部，显式 0 才是只看 attempt=0", () => {
    expect(parseTimelineQuery(new URLSearchParams("")).attempt).toBeNull();
    expect(parseTimelineQuery(new URLSearchParams("attempt=0")).attempt).toBe(0);
    expect(parseTimelineQuery(new URLSearchParams("attempt=2")).attempt).toBe(2);
    // 非法值当没传，不静默变成 0
    expect(parseTimelineQuery(new URLSearchParams("attempt=abc")).attempt).toBeNull();
    // 不传 limit 用默认，传 0/负数也回到默认
    expect(parseTimelineQuery(new URLSearchParams("")).limit).toBeUndefined();
    expect(parseTimelineQuery(new URLSearchParams("limit=0")).limit).toBeUndefined();
    expect(parseTimelineQuery(new URLSearchParams("limit=20")).limit).toBe(20);
    // 不传 branch_id 不过滤；传空串只筛没有分支的事件
    expect(parseTimelineQuery(new URLSearchParams("")).branchId).toBeNull();
    expect(parseTimelineQuery(new URLSearchParams("branch_id=")).branchId).toBe("");
    // cursor 缺省从头开始
    expect(parseTimelineQuery(new URLSearchParams("")).cursor).toBeNull();
    expect(parseTimelineQuery(new URLSearchParams("cursor=11")).cursor).toBe(11);
  });

  it("计量汇总区分「没计量」与「计量为 0」，并给出已计量尝试数", async () => {
    const db = new CapturingDb([
      { id: "1", run_key: "job_run:1511:b1:news:1", status: "complete",
        input_tokens: "1200", output_tokens: "300", cache_read_tokens: null,
        cache_write_tokens: null, reasoning_tokens: null, total_ms: 5000, tool_calls: "2" },
      { id: "2", run_key: "job_run:1511:b1:news:2", status: "failed",
        input_tokens: null, output_tokens: null, cache_read_tokens: null,
        cache_write_tokens: null, reasoning_tokens: null, total_ms: 900, tool_calls: "0" },
    ]);
    const summary = await readRunMetrics(db as never, { runId: "1511" });
    expect(summary.totals.input_tokens).toBe(1200);
    // 两次都没给缓存/推理 token：保持 null，不当 0
    expect(summary.totals.cache_read_tokens).toBeNull();
    expect(summary.totals.reasoning_tokens).toBeNull();
    expect(summary.totals.tool_calls).toBe(2);
    expect(summary.totals.metered_attempts).toBe(2);
    expect(summary.attempts[1]).toMatchObject({ status: "failed", input_tokens: null });
    expect(db.only("FROM agent_run_metric").params).toEqual(["job_run:1511:%"]);
  });

  it("覆盖口径按逐次模型调用：同一分支一次有数一次未知要标部分未知", async () => {
    const db = new QueueDb(
      [
        { id: "1", run_key: "job_run:1511:b1:sector:1", status: "complete",
          input_tokens: "900", output_tokens: "150", cache_read_tokens: null,
          cache_write_tokens: null, reasoning_tokens: null, total_ms: 3000, tool_calls: "1" },
      ],
      [{ input_tokens: "900", output_tokens: "150", metered: "1" }],
      [
        { branch_id: "b1", attempt: 1, calls: "2", metered: "1" },
        { branch_id: "b2", attempt: 1, calls: "1", metered: "0" },
      ],
    );
    const summary = await readRunMetrics(db as never, { runId: "1511" });
    expect(summary.coverage).toMatchObject({
      model_calls: 3, metered_calls: 1, unknown_calls: 2, partial: true,
      unmetered_branches: [],
    });
    expect(summary.coverage.by_branch).toEqual([
      { branch_id: "b1", attempt: 1, model_calls: 2, metered_calls: 1, unknown_calls: 1 },
      { branch_id: "b2", attempt: 1, model_calls: 1, metered_calls: 0, unknown_calls: 1 },
    ]);
    // 合计只加已知值；未知次数单独给，不被读成完整消耗
    expect(summary.totals.input_tokens).toBe(900);
    expect(summary.totals.model_calls).toBe(3);
    expect(summary.totals.unknown_calls).toBe(2);
  });

  it("计量行整批缺数时按逐次事件回读合计，并标注来源", async () => {
    const db = new QueueDb(
      // 计量行：有行但 token 全 NULL（#1516 的实际情况）
      [{ id: "1", run_key: "job_run:1516:agent:2:sector:1", status: "complete",
        input_tokens: null, output_tokens: null, cache_read_tokens: null,
        cache_write_tokens: null, reasoning_tokens: null, total_ms: 306715, tool_calls: "1" }],
      // 逐次事件：20 次调用都有用量
      [{ input_tokens: "745363", output_tokens: "124413", metered: "20" }],
      [{ branch_id: "agent:2", attempt: 1, calls: "20", metered: "20" }],
    );
    const summary = await readRunMetrics(db as never, { runId: "1516" });
    expect(summary.totals.source).toBe("model_events");
    expect(summary.totals.input_tokens).toBe(745363);
    expect(summary.totals.output_tokens).toBe(124413);
    expect(summary.coverage).toMatchObject({ model_calls: 20, metered_calls: 20, partial: false });
    // 计量行本身仍如实显示为未知，不篡改原始记录
    expect(summary.attempts[0]).toMatchObject({ input_tokens: null });
  });

  it("历史运行没有任何计量行：标历史未计量，不返回 0 消耗", async () => {
    const db = new QueueDb([], [{ input_tokens: "0", output_tokens: "0", metered: "0" }],
      [{ branch_id: "", attempt: 0, calls: "2", metered: "0" }]);
    const summary = await readRunMetrics(db as never, { runId: "1468" });
    expect(summary.totals.input_tokens).toBeNull();
    expect(summary.totals.metered_attempts).toBe(0);
    expect(summary.coverage.partial).toBe(false);
    expect(summary.coverage.unmetered_branches).toEqual(["-#0"]);
  });

});
