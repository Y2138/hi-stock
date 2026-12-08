// 统一取数：盘中走 intraday_fetch_cache 短缓存（3–5 分钟，午休延到 13:00，上午不跨 11:30），
// 盘后/盘前先查库内终态，缺了才补采。
// 并发冷拉：进程内 Promise 合并 + 数据库按键租约（pg advisory lock 独占连接），
// 保证跨进程同一数据集只外采一次；租约超时或持有者断开时自动可回收。
import crypto from "node:crypto";
import type pg from "pg";
import type { Db } from "../../scheduler/types.js";
import { ApiError } from "../../http/router.js";
import type { AcquiredData, SessionPhase, SnapshotPartInput } from "./types.js";

export type SourceChannel = "hithink" | "sina" | "mixed";

export interface DatasetFetchRequest {
  tradeDate: string;
  asOf: Date;
  scopeHash: string;
  forceRefresh: boolean;
}

export interface DatasetFetchResult {
  payload: unknown;
  rowCount: number;
  coverage?: Record<string, unknown>;
  sourceChannel: SourceChannel;
  /** 处理算法版本，随分段冻结，便于回查“当时怎么算的”。 */
  algoVersion?: string;
}

export type DatasetFetcher = (request: DatasetFetchRequest) => Promise<DatasetFetchResult>;

/** 盘后/盘前：先看持久库当日终态，够用就 0 外采。 */
export type StoredProbe = (
  datasetKey: string,
  tradeDate: string,
) => Promise<{ rows: number; coverage?: Record<string, unknown> } | null>;

/** 盘后补采后落持久库（行情/涨跌停/指标刷新），由域实现。 */
export type StoredPersist = (
  datasetKey: string,
  request: DatasetFetchRequest,
  result: DatasetFetchResult,
) => Promise<void>;

export interface AcquireRequest {
  /** 必需数据集：缺了在调用模型前失败，零 Token。 */
  required?: readonly string[];
  /** 可选数据集：缺项写进快照并随结论披露，不阻断分析。 */
  optional?: readonly string[];
}

export interface AcquireOptions {
  tradeDate: string;
  asOf: Date;
  /** 盘中短缓存有效到；盘后/盘前为 null（终态永久复用）。 */
  expiresAt: Date | null;
  phase: SessionPhase;
  forceRefresh?: boolean;
  scopeHash?: string;
  /** 默认用数据集名做 part_key，域可按需要改名。 */
  partKeyOf?: (datasetKey: string) => string;
}

export interface DataAcquirerDeps {
  fetchers: Record<string, DatasetFetcher>;
  probeStored?: StoredProbe;
  persistStored?: StoredPersist;
  now?: () => Date;
  /** 单调时钟：等锁的 deadline 只能用真实耗时，不能用可回放的业务时钟。 */
  monotonicNow?: () => number;
  /** 传了才启用跨进程按键租约；不传只做进程内合并（隔离测试用）。 */
  pool?: pg.Pool;
  /** 等另一进程采集完成的最长时间。 */
  leaseWaitMs?: number;
}

export function payloadSha256(payload: unknown): string {
  return crypto.createHash("sha256").update(JSON.stringify(payload)).digest("hex");
}

interface CacheRow {
  id: string;
  as_of: string;
  fetched_at: string;
  row_count: number;
  coverage_json: Record<string, unknown> | null;
  payload_json: unknown;
}

const LEASE_POLL_MS = 250;

const CST_OFFSET_MS = 8 * 3600 * 1000;

/**
 * 互斥业务时段：午前 / 午休 / 下午 / 盘前 / 盘后。
 * 锁只按「交易日 + 数据集 + 范围 + 时段」分，不再按请求所在分钟分：
 * 10:15:59 与 10:16:00 属于同一个连续交易时段，必须串行；
 * 11:30 与 13:00 是两个可核截面，不能互相复用缓存。
 */
function windowOf(asOf: Date): { name: string; startMs: number } {
  const wall = asOf.getTime() + CST_OFFSET_MS;
  const dayStartWall = Math.floor(wall / 86_400_000) * 86_400_000;
  const minute = Math.floor((wall - dayStartWall) / 60_000);
  const [name, startMinute]: [string, number] = minute < 9 * 60 + 30 ? ["preopen", 0]
    : minute < 11 * 60 + 30 ? ["morning", 9 * 60 + 30]
    : minute < 13 * 60 ? ["noon", 11 * 60 + 30]
    : minute < 15 * 60 ? ["afternoon", 13 * 60]
    : ["postclose", 15 * 60];
  return { name, startMs: dayStartWall + startMinute * 60_000 - CST_OFFSET_MS };
}

/** 时段名，供租约键与缓存复用判定共用。 */
export function acquireWindowKey(asOf: Date): string {
  return windowOf(asOf).name;
}

/**
 * 租约键：同交易日 + 数据集 + 规范范围 + 互斥时段共用一把锁。
 * 真正重叠（同一连续交易时段）的请求经 PG 串行后复用同一份缓存；
 * 跨时段（如午休 11:30 与下午 13:00）各自一把锁，不会拿上午数据冒充下午截面。
 */
export function acquireLeaseKey(datasetKey: string, options: Pick<AcquireOptions, "tradeDate" | "asOf" | "scopeHash">): string {
  return `${options.tradeDate}|${datasetKey}|${options.scopeHash ?? "default"}|${acquireWindowKey(options.asOf)}`;
}

export class DataAcquirer {
  /** 同实例内同数据集并发冷拉只外采一次。 */
  private readonly inflight = new Map<string, Promise<SnapshotPartInput>>();

  constructor(
    private readonly db: Db,
    private readonly deps: DataAcquirerDeps,
  ) {}

  private now(): Date {
    return this.deps.now?.() ?? new Date();
  }

  private isIntradayCachePhase(phase: SessionPhase, options: AcquireOptions): boolean {
    return phase === "intraday" && options.expiresAt !== null;
  }

  async acquire(request: AcquireRequest, options: AcquireOptions): Promise<AcquiredData> {
    const required = request.required ?? [];
    const optional = request.optional ?? [];
    const parts: SnapshotPartInput[] = [];
    const gaps: string[] = [];
    const requiredGaps: string[] = [];
    const coverage: Record<string, unknown> = {};
    if (required.length + optional.length === 0) gaps.push("取数清单为空：本次没有可冻结的数据集");
    for (const [datasetKey, isRequired] of [
      ...required.map((key) => [key, true] as const),
      ...optional.map((key) => [key, false] as const),
    ]) {
      const partKey = options.partKeyOf?.(datasetKey) ?? datasetKey;
      const fetcher = this.deps.fetchers[datasetKey];
      const noteMissing = (message: string): void => {
        (isRequired ? requiredGaps : gaps).push(message);
      };
      try {
        if (this.isIntradayCachePhase(options.phase, options)) {
          const cached = await this.readIntradayCache(datasetKey, options);
          if (cached) {
            parts.push({ ...cached, partKey });
            coverage[datasetKey] = { source: "cache_reuse", rows: cached.rowCount };
            continue;
          }
          if (!fetcher) {
            noteMissing(`${datasetKey}：盘中缓存未命中且未注册取数器`);
            continue;
          }
          const fetched = await this.fetchIntraday(datasetKey, partKey, options, fetcher);
          parts.push(fetched);
          coverage[datasetKey] = {
            source: fetched.dataSource, rows: fetched.rowCount, cache_id: fetched.sourceCacheId ?? null,
          };
          continue;
        }
        const stored = await this.deps.probeStored?.(datasetKey, options.tradeDate) ?? null;
        if (stored && stored.rows > 0) {
          parts.push({
            partKey, dataSource: "stored_db", asOf: options.asOf, rowCount: stored.rows,
            fetchedAt: this.now().toISOString(),
            payload: { kind: datasetKey, trade_date: options.tradeDate, source: "stored_db" },
          });
          coverage[datasetKey] = stored.coverage ?? { rows: stored.rows };
          continue;
        }
        if (!fetcher) {
          noteMissing(`${datasetKey}：库内终态缺失且未注册取数器`);
          continue;
        }
        const fetchRequest: DatasetFetchRequest = {
          tradeDate: options.tradeDate, asOf: options.asOf,
          scopeHash: options.scopeHash ?? "default", forceRefresh: options.forceRefresh === true,
        };
        const fetched = await fetcher(fetchRequest);
        await this.deps.persistStored?.(datasetKey, fetchRequest, fetched);
        parts.push({
          partKey, dataSource: "live_fetch", asOf: options.asOf, rowCount: fetched.rowCount,
          payload: fetched.payload, algoVersion: fetched.algoVersion ?? null,
        });
        coverage[datasetKey] = fetched.coverage ?? { rows: fetched.rowCount };
      } catch (error) {
        // 带上稳定错误码：超时这类可重试原因不能只剩一段自由文本
        const code = (error as { code?: string }).code;
        noteMissing(`${datasetKey}：取数失败${code ? `（${code}）` : ""}：${(error as Error).message}`);
      }
    }
    return {
      asOf: options.asOf, parts, gaps, requiredGaps, coverage,
      complete: gaps.length === 0 && requiredGaps.length === 0,
    };
  }

  private cacheParams(datasetKey: string, options: AcquireOptions): unknown[] {
    return [options.tradeDate, datasetKey, options.scopeHash ?? "default", this.now().toISOString()];
  }

  /**
   * 读盘中缓存。forceRefresh 默认跳过；等待并发采集时传 allowConcurrentRefresh，
   * 只接受「本次请求开始之后落库、且时点不早于本次请求」的并发新结果。
   * 普通请求接受同互斥时段内、不早于该时段可核截面的未过期行（午休只认 11:30）。
   */
  private async readIntradayCache(
    datasetKey: string,
    options: AcquireOptions,
    readOptions: { allowConcurrentRefresh?: boolean; watermark?: number } = {},
  ): Promise<SnapshotPartInput | null> {
    if (options.forceRefresh === true && readOptions.allowConcurrentRefresh !== true) return null;
    const { rows } = await this.db.query<CacheRow>(
      `SELECT id::text, as_of, fetched_at::text, row_count, coverage_json, payload_json
         FROM intraday_fetch_cache
        WHERE trade_date = $1::date AND dataset_key = $2 AND scope_hash = $3
          AND expires_at > $4::timestamptz
        ORDER BY fetched_at DESC, id DESC LIMIT 1`,
      this.cacheParams(datasetKey, options),
    );
    const row = rows[0];
    if (!row) return null;
    const at = Date.parse(row.as_of);
    if (!Number.isFinite(at)) return null;
    // 缓存行必须与本次请求同一互斥时段、且不早于该时段的可核截面：
    // 11:25 的上午数据不能经缓存命中冒充午休 11:30，上午数据也不能顶上下午截面。
    const requested = windowOf(options.asOf);
    if (windowOf(new Date(at)).name !== requested.name) return null;
    if (at < requested.startMs) return null;
    if (readOptions.allowConcurrentRefresh === true && options.forceRefresh === true) {
      // 强刷只复用「请求开始之后并发产生」的结果：用开始时的可见缓存 ID 水位区分，
      // 不用可回放的业务时钟，也不用"同一分钟"推断（已完成的旧行仍在同一分钟里）。
      if (Number(row.id) <= (readOptions.watermark ?? 0)) return null;
      if (at < options.asOf.getTime()) return null;
    }
    return {
      partKey: datasetKey, dataSource: "cache_reuse", asOf: row.as_of,
      // 复用缓存时沿用原抓取时刻，不刷新
      fetchedAt: row.fetched_at,
      rowCount: row.row_count, payload: row.payload_json,
      sourceCacheId: Number(row.id),
    };
  }

  /** 请求开始时可见的缓存 ID 水位：之后新落库的行才算「并发新结果」。 */
  private async readCacheWatermark(datasetKey: string, options: AcquireOptions): Promise<number> {
    const { rows } = await this.db.query<{ id: string | null }>(
      `SELECT max(id)::text AS id FROM intraday_fetch_cache
        WHERE trade_date = $1::date AND dataset_key = $2 AND scope_hash = $3`,
      [options.tradeDate, datasetKey, options.scopeHash ?? "default"],
    );
    const id = Number(rows[0]?.id ?? 0);
    return Number.isFinite(id) ? id : 0;
  }

  private async fetchIntraday(
    datasetKey: string,
    partKey: string,
    options: AcquireOptions,
    fetcher: DatasetFetcher,
  ): Promise<SnapshotPartInput> {
    // 锁按业务时段分；强刷是「此刻重新取数」的语义，同一时段内不同截点的强刷不并成一次外采
    const leaseKey = acquireLeaseKey(datasetKey, options);
    const flightKey = options.forceRefresh === true ? `${leaseKey}|force@${options.asOf.toISOString()}` : leaseKey;
    const existing = this.inflight.get(flightKey);
    if (existing) return existing.then((part) => ({ ...part, partKey }));
    // 水位读取放进同一个 flight：先同步登记在途，避免两个同键请求各读一次水位、各采一次
    const flight = (async (): Promise<SnapshotPartInput> => {
      const watermark = await this.readCacheWatermark(datasetKey, options);
      return this.runWithLease(leaseKey, datasetKey, partKey, options, fetcher, watermark);
    })();
    this.inflight.set(flightKey, flight);
    try {
      return await flight;
    } finally {
      this.inflight.delete(flightKey);
    }
  }

  /** 先抢库级按键租约；抢不到就等对方写入缓存，不重复外采。 */
  private async runWithLease(
    flightKey: string,
    datasetKey: string,
    partKey: string,
    options: AcquireOptions,
    fetcher: DatasetFetcher,
    watermark: number,
  ): Promise<SnapshotPartInput> {
    const pool = this.deps.pool;
    if (!pool) return this.doFetch(datasetKey, partKey, options, fetcher);
    const client = await pool.connect();
    let locked = false;
    try {
      const got = await client.query<{ ok: boolean }>(
        "SELECT pg_try_advisory_lock(hashtext($1)) AS ok", [flightKey]);
      locked = got.rows[0]?.ok === true;
      if (!locked) {
        // 另一进程正在采同一数据集：有界等待它落缓存；等不到就有界退出，绝不无锁外采。
        const waited = await this.waitForCache(datasetKey, options, watermark);
        if (waited) return { ...waited, partKey };
        throw new ApiError(503, "ACQUIRE_LOCK_TIMEOUT",
          `${datasetKey} 的并发采集在等待上限内没有完成，本次不重复外采（稍后重试即可复用其缓存）`);
      }
      // 抢到锁后再看一次：可能刚被上一个持有者写完（强刷也接受并发产生的新结果）。
      const rechecked = await this.readIntradayCache(datasetKey, options, { allowConcurrentRefresh: true, watermark });
      if (rechecked) return { ...rechecked, partKey };
      return await this.doFetch(datasetKey, partKey, options, fetcher);
    } finally {
      if (locked) {
        await client.query("SELECT pg_advisory_unlock(hashtext($1))", [flightKey]).catch(() => {});
      }
      client.release();
    }
  }

  /** 单调时钟，不随风控/回放时钟跳变。 */
  private monoNow(): number {
    return this.deps.monotonicNow?.() ?? performance.now();
  }

  /**
   * 等另一进程写完缓存：用真实单调耗时计 deadline，不用可被回放的业务时钟
   * （回放时钟固定时这里会永远等不到上限，或立刻判超时）。
   */
  private async waitForCache(datasetKey: string, options: AcquireOptions, watermark: number): Promise<SnapshotPartInput | null> {
    const deadline = this.monoNow() + (this.deps.leaseWaitMs ?? 15_000);
    while (this.monoNow() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, Math.min(LEASE_POLL_MS, Math.max(0, deadline - this.monoNow()))));
      const hit = await this.readIntradayCache(datasetKey, options, { allowConcurrentRefresh: true, watermark });
      if (hit) return hit;
    }
    return null;
  }

  private async doFetch(
    datasetKey: string,
    partKey: string,
    options: AcquireOptions,
    fetcher: DatasetFetcher,
  ): Promise<SnapshotPartInput> {
    const request: DatasetFetchRequest = {
      tradeDate: options.tradeDate, asOf: options.asOf,
      scopeHash: options.scopeHash ?? "default", forceRefresh: true,
    };
    const fetched = await fetcher(request);
    const payload = fetched.payload;
    const inserted = await this.db.query<{ id: string }>(
      `INSERT INTO intraday_fetch_cache
         (trade_date, dataset_key, scope_hash, as_of, expires_at, source_channel,
          row_count, coverage_json, payload_json, payload_sha256)
       VALUES ($1::date, $2, $3, $4::timestamptz, $5::timestamptz, $6, $7, $8::jsonb, $9::jsonb, $10)
       RETURNING id::text`,
      [
        options.tradeDate, datasetKey, options.scopeHash ?? "default",
        options.asOf.toISOString(), (options.expiresAt ?? options.asOf).toISOString(),
        fetched.sourceChannel, fetched.rowCount,
        JSON.stringify(fetched.coverage ?? {}), JSON.stringify(payload), payloadSha256(payload),
      ],
    );
    return {
      partKey, dataSource: "live_fetch", asOf: options.asOf,
      fetchedAt: this.now().toISOString(),
      rowCount: fetched.rowCount, payload,
      sourceCacheId: inserted.rows[0] ? Number(inserted.rows[0].id) : null,
      algoVersion: fetched.algoVersion ?? null,
    };
  }
}
