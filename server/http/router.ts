// node:http 路由：JSON 解析、静态页面托管、统一错误 {code,message}
// 工作台只保留只读行情/研究读取、任务状态、模型设置、备份恢复与就绪检查。
// 旧策略、持仓、池、聊天、通知和回测路由已退出。
import fs from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import pg from "pg";
import { marketRoutes } from "../modules/market/routes.js";
import { futuresRoutes } from "../modules/market/futures-routes.js";
import { boardRoutes } from "../modules/boards/routes.js";
import { macroRoutes } from "../modules/macro/routes.js";
import { volumeRoutes } from "../volume/routes.js";
import { llmConfigRoutes } from "../agent/ai/routes.js";
import { jobRoutes } from "../scheduler/routes.js";
import { getLatestMarketNews, listNewsSnapshotDates } from "../modules/market-news/repo.js";
import { systemSettingsRoutes } from "../system-settings-routes.js";
import { messageSettingsRoutes } from "../message-settings-routes.js";
import { workbenchRoutes } from "../modules/workbench/routes.js";
import { agentRoutes, agentTaskPromptRoutes } from "../modules/agents/routes.js";
import { agentTaskRoutes } from "../modules/agents/task-routes.js";
import { memoryRoutes } from "../modules/memory/routes.js";
import { listModelCapabilities, recommendModelCapability } from "../modules/workbench/model-capabilities.js";

/** 统一 API 错误：携带 HTTP 状态码与稳定错误码 */
export class ApiError extends Error {
  constructor(
    public readonly httpStatus: number,
    public readonly code: string,
    message: string,
    public readonly extra?: Record<string, unknown>,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

export const apiErrors = {
  badRequest: (message: string, extra?: Record<string, unknown>) =>
    new ApiError(400, "BAD_REQUEST", message, extra),
  notFound: (message: string) => new ApiError(404, "NOT_FOUND", message),
  conflict: (message: string, extra?: Record<string, unknown>) =>
    new ApiError(409, "CONFLICT", message, extra),
  forbidden: (message: string) => new ApiError(403, "FORBIDDEN", message),
  dbUnavailable: (message: string) => new ApiError(503, "DB_UNAVAILABLE", message),
  contractGap: (message: string, extra?: Record<string, unknown>) =>
    new ApiError(409, "SCHEMA_CONTRACT_GAP", message, extra),
};

interface RouteContext {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
  req: http.IncomingMessage;
  res: http.ServerResponse;
}

type Handler = (ctx: RouteContext) => Promise<{ status?: number; data: unknown } | void>;

interface Route {
  method: string;
  pattern: RegExp;
  keys: string[];
  handler: Handler;
  rawBody?: boolean;
}

const here = path.dirname(fileURLToPath(import.meta.url));
/**
 * 前端产物目录：默认是正式静态目录。
 * 另一实例可用 WEB_STATIC_DIR 指到单独构建输出，避免构建覆盖在线页面。
 */
const APP_DIR = (() => {
  const override = process.env.WEB_STATIC_DIR?.trim();
  if (override) return path.isAbsolute(override) ? override : path.resolve(process.cwd(), override);
  return path.join(here, "..", "public", "app");
})();

const STATIC_CONTENT_TYPES: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
  ".webp": "image/webp",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".map": "application/json; charset=utf-8",
};

function compile(pattern: string): { regex: RegExp; keys: string[] } {
  const keys: string[] = [];
  const regex = new RegExp(
    "^" +
      pattern.replace(/:[^/]+/g, (m) => {
        keys.push(m.slice(1));
        return "([^/]+)";
      }) +
      "$",
  );
  return { regex, keys };
}

function route(
  method: string,
  pattern: string,
  handler: Handler,
  opts?: { rawBody?: boolean },
): Route {
  const { regex, keys } = compile(pattern);
  return { method, pattern: regex, keys, handler, rawBody: opts?.rawBody };
}

/** 读取并解析 JSON 请求体（上限 1MB），空体返回 {} */
async function readJsonBody(req: http.IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of req) {
    size += (chunk as Buffer).length;
    if (size > 1024 * 1024) throw apiErrors.badRequest("请求体过大");
    chunks.push(chunk as Buffer);
  }
  if (chunks.length === 0) return {};
  try {
    return JSON.parse(Buffer.concat(chunks).toString("utf8"));
  } catch {
    throw apiErrors.badRequest("请求体不是合法 JSON");
  }
}

/** 把底层错误归类为统一 API 错误 */
function normalizeError(err: unknown): ApiError {
  if (err instanceof ApiError) return err;
  const e = err as NodeJS.ErrnoException & { code?: string };
  if (
    e.code === "ECONNREFUSED" ||
    e.code === "ENOTFOUND" ||
    e.code === "ETIMEDOUT" ||
    (typeof e.code === "string" && e.code.startsWith("08"))
  ) {
    return apiErrors.dbUnavailable("数据库不可用，请检查本地 PostgreSQL 是否已启动");
  }
  if (e.code === "23514") return apiErrors.badRequest(`字段取值违反约束：${e.message}`);
  if (e.code === "23505") return apiErrors.conflict("唯一约束冲突：记录已存在");
  return new ApiError(500, "INTERNAL", "服务内部错误");
}

function sendJson(res: http.ServerResponse, status: number, data: unknown): void {
  const body = JSON.stringify(data);
  res.writeHead(status, { "content-type": "application/json; charset=utf-8" });
  res.end(body);
}

function sendError(res: http.ServerResponse, err: ApiError): void {
  sendJson(res, err.httpStatus, {
    error: { code: err.code, message: err.message, ...err.extra },
  });
}

/**
 * 静态资源的缓存口径：带内容哈希的构建产物长缓存，HTML 每次回源校验。
 * 否则重建换了哈希后，浏览器里缓存的旧 HTML 会去取已删除的旧资源，页面直接没有样式。
 */
export function staticCacheHeaders(filePath: string): Record<string, string> {
  const hashedAsset = /\/assets\/.+-[A-Za-z0-9_-]{8,}\.[a-z0-9]+$/u.test(filePath);
  return hashedAsset
    ? { "cache-control": "public, max-age=31536000, immutable" }
    : { "cache-control": "no-cache" };
}

async function readStaticFile(root: string, rel: string): Promise<{ content: Buffer; type: string; path: string } | null> {
  const abs = path.resolve(root, rel.replace(/^\/+/, ""));
  if (abs !== root && !abs.startsWith(root + path.sep)) return null;
  const contentType = STATIC_CONTENT_TYPES[path.extname(abs)];
  if (!contentType) return null;
  try {
    const stat = await fs.stat(abs);
    if (!stat.isFile()) return null;
    return { content: await fs.readFile(abs), type: contentType, path: abs };
  } catch {
    return null;
  }
}

function sendFile(res: http.ServerResponse, file: { content: Buffer; type: string; path: string }): void {
  res.writeHead(200, { "content-type": file.type, ...staticCacheHeaders(file.path) });
  res.end(file.content);
}

function sendBuildGuide(res: http.ServerResponse): void {
  const html = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>资产配置与投资研究工作台 · 前端未构建</title>
  <style>
    body { font-family: -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif;
           background: #faf6ef; color: #3d362e; display: flex; justify-content: center;
           align-items: center; min-height: 100vh; margin: 0; }
    .card { background: #fffdf8; border: 1px solid #e7ddcd; border-radius: 14px;
            padding: 32px 40px; max-width: 520px; box-shadow: 0 2px 10px rgba(96,78,55,.08); }
    code { background: #f3ede1; border-radius: 6px; padding: 2px 8px;
           font-family: ui-monospace, Menlo, monospace; }
  </style>
</head>
<body>
  <div class="card">
    <h1>前端产物尚未构建</h1>
    <p>工作台前端（Vue 3）需要先构建才能访问。请在仓库根目录运行：</p>
    <p><code>npm run web:build:prod</code></p>
    <p>构建完成后刷新本页即可；API 在 <code>/api/*</code> 下正常工作。</p>
  </div>
</body>
</html>`;
  res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
  res.end(html);
}

async function serveStatic(reqPath: string, res: http.ServerResponse): Promise<void> {
  const appIndex = await fs.stat(path.join(APP_DIR, "index.html")).catch(() => null);
  if (!appIndex || !appIndex.isFile()) {
    sendBuildGuide(res);
    return;
  }

  if (reqPath !== "/") {
    const file = await readStaticFile(APP_DIR, reqPath);
    if (file) {
      sendFile(res, file);
      return;
    }
    if (path.extname(reqPath) !== "") {
      sendError(res, apiErrors.notFound("资源不存在"));
      return;
    }
  }

  const index = await readStaticFile(APP_DIR, "index.html");
  if (!index) {
    sendError(res, apiErrors.notFound("资源不存在"));
    return;
  }
  sendFile(res, index);
}

/** 组装 HTTP 服务：/api/* 走 JSON 路由，其余路径走静态页面 */
export function createApiServer(deps: { pool: pg.Pool }): http.Server {
  const { pool } = deps;

  const routes: Route[] = [
    route("GET", "/api/health", async () => {
      await pool.query("SELECT 1");
      return { data: { status: "ok" } };
    }),
    // 工作台就绪与数据覆盖（只读）
    route("GET", "/api/agents/options", agentRoutes.options),
    route("GET", "/api/agents/main", agentRoutes.main),
    route("POST", "/api/agents/main/preset", agentRoutes.ensureMain),
    route("GET", "/api/agents/presets", agentRoutes.presets),
    route("POST", "/api/agents/presets/subagents", agentRoutes.ensurePresets),
    route("POST", "/api/agents/:id/main", agentRoutes.designateMain),
    route("GET", "/api/agent-tasks", agentTaskRoutes.list),
    route("POST", "/api/agent-tasks", agentTaskRoutes.create),
    route("POST", "/api/agent-tasks/:id/run", agentTaskRoutes.run),
    route("GET", "/api/agent-tasks/runs/:runId", agentTaskRoutes.runDetail),
    route("POST", "/api/agent-tasks/runs/:runId/retry-failed", agentTaskRoutes.retry),
    route("GET", "/api/agents/tools", agentRoutes.tools),
    route("GET", "/api/agents", agentRoutes.list),
    route("POST", "/api/agents", agentRoutes.create),
    route("GET", "/api/agents/:id", agentRoutes.detail),
    route("POST", "/api/agents/:id/versions", agentRoutes.addVersion),
    route("GET", "/api/agents/:id/task-prompts/:taskCode", agentTaskPromptRoutes.get),
    route("PATCH", "/api/agents/:id/task-prompts/:taskCode", agentTaskPromptRoutes.patch),
    route("POST", "/api/agents/:id/status", agentRoutes.changeStatus),
    route("POST", "/api/workbench/expectations/postclose", workbenchRoutes.expectationPostclose),
    route("POST", "/api/workbench/expectations/preopen", workbenchRoutes.expectationPreopen),
    route("POST", "/api/workbench/expectations/recap", workbenchRoutes.expectationRecap),
    route("GET", "/api/workbench/expectations", workbenchRoutes.expectationList),
    route("GET", "/api/workbench/expectations/next-open", workbenchRoutes.expectationNextOpen),
    route("GET", "/api/memory", memoryRoutes.list),
    route("GET", "/api/memory/applicable", memoryRoutes.applicable),
    route("GET", "/api/memory/policy", memoryRoutes.policy),
    route("POST", "/api/memory/policy", memoryRoutes.savePolicy),
    route("GET", "/api/memory/archive-candidates", memoryRoutes.archiveCandidates),
    route("GET", "/api/memory/:id", memoryRoutes.detail),
    route("POST", "/api/memory/archive", memoryRoutes.archive),
    route("GET", "/api/workbench/instance", workbenchRoutes.instance),
    // 首页驾驶舱：只读一次取齐，独立时点，不读快照/证据
    route("GET", "/api/workbench/home/briefing", workbenchRoutes.homeBriefing),
    route("GET", "/api/workbench/home/indices", workbenchRoutes.homeIndices),
    // 统一分析入口：按域触发、按天查时点、按 run 回读、按 part 看冻结数据
    route("POST", "/api/workbench/analysis/:domain/trigger", workbenchRoutes.analysisTrigger),
    route("POST", "/api/workbench/analysis/:domain/runs/:runId/retry", workbenchRoutes.analysisRetryFailedBranches),
    route("GET", "/api/workbench/analysis/:domain/timeline", workbenchRoutes.analysisTimeline),
    route("GET", "/api/workbench/analysis/:domain/runs/:runId", workbenchRoutes.analysisRun),
    route("POST", "/api/workbench/analysis/runs/:runId/adopt", workbenchRoutes.analysisAdopt),
    route("GET", "/api/workbench/analysis/runs/:runId/adopt", workbenchRoutes.analysisAdoptQuota),
    route("GET", "/api/workbench/analysis/snapshots/:snapshotId", workbenchRoutes.analysisSnapshot),
    route("GET", "/api/workbench/readiness", workbenchRoutes.readiness),
    route("GET", "/api/workbench/index-board", workbenchRoutes.indexBoard),
    route("GET", "/api/workbench/coverage", workbenchRoutes.coverage),
    route("GET", "/api/workbench/watch", workbenchRoutes.watchList),
    route("POST", "/api/workbench/watch/items", workbenchRoutes.watchAdd),
    route("POST", "/api/workbench/watch/items/:id/remove", workbenchRoutes.watchRemove),
    route("POST", "/api/workbench/watch/items/:id/daily", workbenchRoutes.watchDaily),
    route("POST", "/api/workbench/watch/items/:id/run", workbenchRoutes.watchRun),
    route("GET", "/api/workbench/watch/items/:id/history", workbenchRoutes.watchHistoryRoute),
    route("POST", "/api/workbench/watch/runs/:runId/retry", workbenchRoutes.watchRetry),
    route("POST", "/api/workbench/watch/due", workbenchRoutes.watchDue),
    route("GET", "/api/workbench/pool", workbenchRoutes.pool),
    route("POST", "/api/workbench/pool/entries", workbenchRoutes.poolAdd),
    route("POST", "/api/workbench/pool/entries/:id/invalidate", workbenchRoutes.poolInvalidate),
    route("POST", "/api/workbench/pool/instruments/:code/remove", workbenchRoutes.poolInstrumentRemove),
    route("POST", "/api/workbench/pool/entries/:id/handover", workbenchRoutes.poolHandover),
    route("POST", "/api/workbench/pool/entries/:id/review", workbenchRoutes.poolEntryReview),
    route("GET", "/api/workbench/pool/entries/:id/reviews", workbenchRoutes.poolEntryReviewRead),
    route("POST", "/api/workbench/pool/entries/:id/reviews/:runId/confirm-invalidation", workbenchRoutes.poolEntryConfirmInvalidation),
    route("POST", "/api/workbench/pool/review", workbenchRoutes.poolReview),
    route("POST", "/api/workbench/pool/review/retry", workbenchRoutes.poolRetry),
    route("GET", "/api/workbench/sectors", workbenchRoutes.sectors),
    route("POST", "/api/workbench/sectors/analyze", workbenchRoutes.sectorsAnalyze),
    route("GET", "/api/workbench/sectors/runs", workbenchRoutes.sectorsRuns),
    route("POST", "/api/workbench/sectors/runs/:runId/resume-pool", workbenchRoutes.sectorsResumePool),
    route("GET", "/api/workbench/sector-radar", workbenchRoutes.sectorRadar),
    route("GET", "/api/workbench/sector-members", workbenchRoutes.sectorMembers),
    route("GET", "/api/workbench/research", workbenchRoutes.researchList),
    route("POST", "/api/workbench/research/save", workbenchRoutes.researchSave),
    route("GET", "/api/workbench/research/:runId/:versionId", workbenchRoutes.researchVersion),
    route("GET", "/api/workbench/research/:runId/:versionId/verify", workbenchRoutes.researchVerify),
    route("GET", "/api/workbench/research/:objectType/:code/history", workbenchRoutes.researchHistoryRoutes),
    route("GET", "/api/workbench/attention", workbenchRoutes.attentionList),
    route("POST", "/api/workbench/attention/change", workbenchRoutes.attentionChange),
    route("GET", "/api/workbench/attention/:objectType/:code", workbenchRoutes.attentionDetail),
    route("GET", "/api/workbench/attention/:objectType/:code/history", workbenchRoutes.attentionHistoryRoutes),
    // 任务与运行状态（只读；写入口仅限白名单数据任务）
    route("GET", "/api/jobs", jobRoutes.list),
    route("GET", "/api/jobs/legacy", jobRoutes.legacy),
    route("POST", "/api/tasks/register", jobRoutes.register),
    route("POST", "/api/tasks/retire", jobRoutes.retire),
    route("PATCH", "/api/jobs/:code/control", jobRoutes.control),
    route("PATCH", "/api/jobs/:code/schedule", jobRoutes.schedule),
    route("GET", "/api/jobs/:code/agents", jobRoutes.agents),
    route("PATCH", "/api/jobs/:code/agents", jobRoutes.setAgents),
    route("POST", "/api/jobs/:code/trigger", jobRoutes.trigger),
    route("GET", "/api/jobs/:code/prompt", jobRoutes.prompt),
    route("GET", "/api/jobs/:code/runs", jobRoutes.runs),
    route("GET", "/api/jobs/:code/outputs", jobRoutes.outputs),
    route("GET", "/api/job-runs", jobRoutes.allRuns),
    route("GET", "/api/job-runs/:id", jobRoutes.runDetail),
    route("GET", "/api/job-runs/:id/timeline", jobRoutes.runTimeline),
    route("GET", "/api/job-outputs/:id", jobRoutes.outputDetail),
    // 标的、板块与行情读取
    route("GET", "/api/instruments", marketRoutes.search),
    route("GET", "/api/instruments/search", marketRoutes.searchV2),
    route("GET", "/api/concepts", marketRoutes.concepts),
    route("GET", "/api/concepts/:code", marketRoutes.conceptDetail),
    route("GET", "/api/concepts/:code/members", marketRoutes.conceptMembers),
    route("GET", "/api/boards", boardRoutes.list),
    route("GET", "/api/boards/:code/constituents", boardRoutes.constituents),
    route("GET", "/api/futures", futuresRoutes.list),
    route("GET", "/api/futures/:code", futuresRoutes.detail),
    route("GET", "/api/market/bars", marketRoutes.bars),
    route("GET", "/api/market/calendar", marketRoutes.calendar),
    route("GET", "/api/market/research", marketRoutes.research),
    route("GET", "/api/market/structure", marketRoutes.structure),
    route("GET", "/api/market/coverage", marketRoutes.coverage),
    route("GET", "/api/market/fetch-runs", marketRoutes.fetchRuns),
    route("GET", "/api/macro/factors", macroRoutes.factors),
    route("GET", "/api/market-news/dates", async () => {
      return { data: await listNewsSnapshotDates(pool) };
    }),
    route("GET", "/api/market-news", async ({ query }) => {
      const date = query.get("date") ?? undefined;
      if (date && !/^\d{4}-\d{2}-\d{2}$/u.test(date)) throw apiErrors.badRequest("date 必须是 YYYY-MM-DD");
      return { data: await getLatestMarketNews(pool, date) };
    }),
    // 备份与恢复（恢复不做 DDL，要求目标库已有结构）
    route("GET", "/api/volume/snapshots", volumeRoutes.listSnapshots),
    route("POST", "/api/volume/export", volumeRoutes.exportNow),
    route("POST", "/api/volume/restore", volumeRoutes.restore),
    // 模型配置与系统设置
    // 模型能力推荐：只读，设置页与 CLI 共用同一口径。
    route("GET", "/api/llm/model-capabilities", async ({ query }) => {
      const providerKey = query.get("provider_key") ?? "";
      const modelKey = query.get("model_key") ?? "";
      if (!modelKey) return { data: { items: listModelCapabilities() } };
      return { data: recommendModelCapability(providerKey, modelKey) };
    }),
    route("GET", "/api/llm/providers", llmConfigRoutes.list),
    route("POST", "/api/llm/providers", llmConfigRoutes.createProvider),
    route("PATCH", "/api/llm/providers/:id", llmConfigRoutes.updateProvider),
    route("DELETE", "/api/llm/providers/:id", llmConfigRoutes.deleteProvider),
    route("POST", "/api/llm/providers/:id/models", llmConfigRoutes.createModel),
    route("PATCH", "/api/llm/models/:id", llmConfigRoutes.updateModel),
    route("DELETE", "/api/llm/models/:id", llmConfigRoutes.deleteModel),
    route("POST", "/api/llm/models/:id/activate", llmConfigRoutes.activateModel),
    route("POST", "/api/llm/models/:id/probe", llmConfigRoutes.probeModel),
    route("GET", "/api/system/settings", systemSettingsRoutes.get),
    route("PATCH", "/api/system/settings", systemSettingsRoutes.update),
    route("GET", "/api/settings/messages/feishu", messageSettingsRoutes.getFeishu),
    route("PATCH", "/api/settings/messages/feishu", messageSettingsRoutes.updateFeishu),
    route("GET", "/api/settings/messages/email", messageSettingsRoutes.getEmail),
    route("PATCH", "/api/settings/messages/email", messageSettingsRoutes.updateEmail),
    route("PATCH", "/api/settings/messages/subscriptions", messageSettingsRoutes.updateSubscriptions),
    route("GET", "/api/settings/messages/history", messageSettingsRoutes.history),
    route("GET", "/api/settings/messages/email/deliveries", messageSettingsRoutes.emailDeliveries),
    route("POST", "/api/settings/messages/email/test", messageSettingsRoutes.queueTestEmail),
    route("POST", "/api/settings/messages/email/deliveries/:id/retry", messageSettingsRoutes.retryEmailDelivery),
  ];

  return http.createServer(async (req, res) => {
    try {
      const url = new URL(req.url ?? "/", "http://127.0.0.1");
      const pathname = decodeURIComponent(url.pathname);

      if (pathname.startsWith("/api/")) {
        const matched = routes.find(
          (r) => r.method === req.method && r.pattern.test(pathname),
        );
        if (!matched) throw apiErrors.notFound("接口不存在");
        const m = matched.pattern.exec(pathname)!;
        const params: Record<string, string> = {};
        matched.keys.forEach((k, i) => {
          params[k] = m[i + 1] ?? "";
        });
        const body =
          (req.method === "POST" || req.method === "PATCH") && !matched.rawBody
            ? await readJsonBody(req)
            : {};
        const result = await matched.handler({ pool, params, query: url.searchParams, body, req, res });
        if (result === undefined) return;
        sendJson(res, result.status ?? 200, result.data);
        return;
      }

      if (req.method === "GET") {
        await serveStatic(pathname, res);
        return;
      }
      throw apiErrors.notFound("资源不存在");
    } catch (err) {
      sendError(res, normalizeError(err));
    }
  });
}
