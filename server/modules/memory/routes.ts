// 03 · 全局记忆只读与归档路由；写入口走工作台写守卫，归档需要用户原因。
import type pg from "pg";
import { apiErrors } from "../../http/router.js";
import {
  archiveMemories,
  getMemory,
  listArchiveCandidates,
  queryMemories,
  readMemoryPolicy,
  selectApplicableMemories,
  updateMemoryPolicy,
  type MemoryAppliesTo,
  type MemoryStatus,
} from "./service.js";

interface Ctx {
  pool: pg.Pool;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

const STATUSES: MemoryStatus[] = ["active", "review_required", "superseded", "deprecated"];
const KINDS: MemoryAppliesTo["kind"][] = ["market", "agent", "instrument"];

export const memoryRoutes = {
  async list({ pool, query }: Ctx) {
    const status = query.get("status")?.trim();
    if (status && !STATUSES.includes(status as MemoryStatus)) throw apiErrors.badRequest("status 非法");
    const kind = query.get("kind")?.trim();
    if (kind && !KINDS.includes(kind as MemoryAppliesTo["kind"])) throw apiErrors.badRequest("kind 非法");
    return {
      data: await queryMemories(pool, {
        status: (status as MemoryStatus) || undefined,
        kind: (kind as MemoryAppliesTo["kind"]) || undefined,
        keyword: query.get("keyword") ?? undefined,
        limit: query.get("limit") ? Number(query.get("limit")) : 50,
      }),
    };
  },

  async detail({ pool, params }: Ctx) {
    const memory = await getMemory(pool, params.id ?? "");
    if (!memory) throw apiErrors.notFound("记忆不存在");
    return { data: memory };
  },

  /** 系统提出的归档建议，不代替用户归档。 */
  async archiveCandidates({ pool, query }: Ctx) {
    return {
      data: await listArchiveCandidates(pool, {
        limit: query.get("limit") ? Number(query.get("limit")) : 100,
      }),
    };
  },

  /** 预演：某类任务当前会注入哪些记忆（只读，便于核对范围与过期）。 */
  async applicable({ pool, query }: Ctx) {
    const kind = (query.get("kind") ?? "market").trim();
    if (!KINDS.includes(kind as MemoryAppliesTo["kind"])) throw apiErrors.badRequest("kind 非法");
    return { data: await selectApplicableMemories(pool, { kind: kind as MemoryAppliesTo["kind"] }) };
  },

  /** 记忆参数：默认待确认，用户保存后才视为确认。 */
  async policy({ pool }: Ctx) {
    return { data: await readMemoryPolicy(pool) };
  },

  async savePolicy({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    const patch: Record<string, number> = {};
    for (const key of ["validity_days", "stale_days", "inject_limit"] as const) {
      if (value[key] === undefined) continue;
      const parsed = Number(value[key]);
      if (!Number.isFinite(parsed) || parsed <= 0) throw apiErrors.badRequest(`${key} 必须是正整数`);
      patch[key] = parsed;
    }
    if (Object.keys(patch).length === 0) throw apiErrors.badRequest("至少提供一个参数");
    return { data: await updateMemoryPolicy(pool, patch) };
  },

  /** 逐条或批量归档；返回成功与失败对象，重试幂等。 */
  async archive({ pool, body }: Ctx) {
    const value = (body ?? {}) as Record<string, unknown>;
    if (typeof value.reason !== "string" || value.reason.trim() === "") throw apiErrors.badRequest("必须写明归档原因");
    const rawItems = value.items;
    if (!Array.isArray(rawItems) || rawItems.length === 0) throw apiErrors.badRequest("items 必须是非空数组");
    const items = rawItems.map((item) => {
      const row = item as Record<string, unknown>;
      if (typeof row.id !== "string" || row.id.trim() === "") throw apiErrors.badRequest("items[].id 必须提供");
      return {
        id: row.id,
        expected_updated_at: typeof row.expected_updated_at === "string" ? row.expected_updated_at : undefined,
      };
    });
    return { data: await archiveMemories(pool, { items, reason: value.reason }) };
  },
};
