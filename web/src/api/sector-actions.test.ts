import { afterEach, describe, expect, it, vi } from "vitest";
import { getFormalRerun, startFormalRerun } from "./sector-actions";

afterEach(() => vi.unstubAllGlobals());

describe("板块正式补跑", () => {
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
