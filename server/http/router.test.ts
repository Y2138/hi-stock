import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { staticCacheHeaders } from "./router.js";

describe("staticCacheHeaders", () => {
  it("带哈希的构建产物长缓存（可 immutable）", () => {
    const headers = staticCacheHeaders("/srv/app/assets/index-CcCvBNXt.css");
    expect(headers["cache-control"]).toContain("immutable");
    expect(headers["cache-control"]).toContain("max-age=31536000");
  });

  it("HTML 每次回源校验，避免旧页面引用已删除的哈希资源", () => {
    expect(staticCacheHeaders("/srv/app/index.html")["cache-control"]).toBe("no-cache");
  });

  it("不带哈希的文件按回源处理", () => {
    expect(staticCacheHeaders("/srv/app/favicon.ico")["cache-control"]).toBe("no-cache");
  });
});

describe("工作台公开路由", () => {
  const router = readFileSync(new URL("./router.ts", import.meta.url), "utf8");

  it("手工触发及失败分支重试保留原请求方法和路径", () => {
    expect(router).toContain('route("POST", "/api/workbench/analysis/:domain/trigger"');
    expect(router).toContain('route("POST", "/api/workbench/analysis/:domain/runs/:runId/retry"');
  });

  it("自选发起与重试、关注池复核与重试保留原入口", () => {
    expect(router).toContain('route("POST", "/api/workbench/watch/items/:id/run"');
    expect(router).toContain('route("POST", "/api/workbench/watch/runs/:runId/retry"');
    expect(router).toContain('route("POST", "/api/workbench/pool/review"');
    expect(router).toContain('route("POST", "/api/workbench/pool/review/retry"');
  });

  it("关注池保留按标的移除的入口", () => {
    expect(router).toContain('route("POST", "/api/workbench/pool/instruments/:code/remove"');
  });

  it("大盘和板块历史仍可按时间线与运行号读取", () => {
    expect(router).toContain('route("GET", "/api/workbench/analysis/:domain/timeline"');
    expect(router).toContain('route("GET", "/api/workbench/analysis/:domain/runs/:runId"');
  });
});
