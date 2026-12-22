import { afterEach, describe, expect, it, vi } from "vitest";
import { adoptSectorItems, getFormalRerun, getSectorAdoption, initialSelection, startFormalRerun } from "./sector-actions";

const one = { branch_id: "agent:2", board_code: "A", instrument_code: "001", eligible: true, pooled: false, remaining: 2, reason: "" };
const two = { ...one, instrument_code: "002" };
afterEach(() => vi.unstubAllGlobals());

describe("板块候选与正式补跑", () => {
  it("不默认截取超额或重复候选，不选已入池、无资格或零额度候选", () => {
    expect(initialSelection([one, two])).toEqual([one, two]);
    expect(initialSelection([one, two, { ...one, instrument_code: "003" }])).toEqual([]);
    expect(initialSelection([one, { ...one, board_code: "B" }])).toEqual([]);
    expect(initialSelection([{ ...one, remaining: 1 }, { ...two, remaining: 1 }])).toEqual([]);
    expect(initialSelection([{ ...one, remaining: 0 }, { ...one, pooled: true }, { ...one, eligible: false }, two])).toEqual([two]);
    const existing = { ...one, remaining: 0, consumes_quota: false };
    expect(initialSelection([existing, { ...two, remaining: 0 }])).toEqual([existing]);
  });
  it("历史核验只读，按用户选中顺序逐个确认，保留部分失败反馈", async () => {
    const fetch = vi.fn().mockResolvedValueOnce(Response.json({ historical: true, items: [one, two] }))
      .mockResolvedValueOnce(Response.json({ error: { message: "核验失败" } }, { status: 409 }))
      .mockResolvedValueOnce(Response.json({ created: true, instrument_code: "001" }));
    vi.stubGlobal("fetch", fetch);
    await getSectorAdoption("44");
    expect(fetch).toHaveBeenCalledExactlyOnceWith("/api/workbench/sectors/44/adoption", expect.objectContaining({ method: "GET" }));
    const results = await adoptSectorItems("44", [two, one]);
    expect(JSON.parse(fetch.mock.calls[1]![1].body)).toEqual({ branch_id: "agent:2", board_code: "A", instrument_code: "002", confirm: true });
    expect(results).toEqual([{ instrument_code: "002", ok: false, message: "核验失败" }, { instrument_code: "001", ok: true, message: "已加入关注池" }]);
  });
  it("正式补跑按原运行号单独确认，不复用普通手动触发", async () => {
    const fetch = vi.fn().mockResolvedValueOnce(Response.json({ source_run_id: "43", reason: "" }))
      .mockResolvedValueOnce(Response.json({ run_id: 45, status: "running" }));
    vi.stubGlobal("fetch", fetch);
    const status = await getFormalRerun();
    if (!status.ok) throw Error(status.message);
    await startFormalRerun(status.data.source_run_id);
    expect(fetch).toHaveBeenLastCalledWith("/api/workbench/sectors/formal-rerun", expect.objectContaining({ method: "POST", body: JSON.stringify({ source_run_id: "43", confirm: true }) }));
  });
});
