// 盘后事实包：每个运行冻结一次，重试沿用同一份。
// 目的：重试或补采后重新查库时，晚到的数据不能改写已经提交过的判断所依据的事实。
// 只存模型真正读到的短结构（日/分时 K、MA、广度、结构回执、板块紧凑行），
// 证据只留短引用，不复制正文；读取接口不把整包透出。
import crypto from "node:crypto";
import type pg from "pg";
import { inServiceTransaction } from "../../db/transaction.js";
import type { Db } from "../../scheduler/types.js";
import type {
  IndexDailyBar, IndexFact, IntradaySegment, MarketBreadth, MarketStructureSummary, SectorDigestRow,
} from "./market-expectation-service.js";
import type { PostcloseMessage } from "./market-facts.js";

export const FACTS_PACK_KIND = "market_facts_pack";

export interface MarketFactsPack {
  kind: typeof FACTS_PACK_KIND;
  schema: "market_facts_pack.v1";
  /** 首次冻结时点（北京时间语义的绝对时刻）：之后补采的数据不进这一份。 */
  captured_at: string;
  digest: string;
  /** 冻结时的截止：各源 fetched_at 不得晚于它。 */
  cutoff_at: string;
  facts: IndexFact[];
  intraday: IntradaySegment[];
  history: IndexDailyBar[][];
  /** 完整窗口供只读下钻，首轮只提供近一周。 */
  index_series?: IndexDailyBar[][];
  breadth: MarketBreadth | null;
  structure: MarketStructureSummary | null;
  sectors: SectorDigestRow[];
  observation_facts?: IndexFact[];
  sentiment?: import("./market-sentiment.js").SentimentTrend | null;
  intraday_digest?: import("./market-structure-levels.js").IntradayDigest[];
  market_turnover?: number | null;
  breadth_history?: import("./market-structure-levels.js").BreadthDayPoint[];
  structure_levels?: import("./market-structure-levels.js").StructureLevels[];
  /** 实际引用清单（短引用），供证据回查时确认命中的是同一版。 */
  refs: string[];
  coverage: { facts: number; intraday_points: number; history_bars: number; sectors: number };
  missing: string[];
}

export function factsPackDigest(
  pack: Pick<MarketFactsPack, "captured_at" | "cutoff_at" | "facts" | "intraday" | "history" | "breadth" | "structure" | "sectors" | "missing">,
): string {
  // 摘要覆盖整包：广度/结构/板块晚到也能从哈希上区分，不会看起来一样
  return crypto.createHash("sha256").update(JSON.stringify({
    captured_at: pack.captured_at, cutoff_at: pack.cutoff_at,
    facts: pack.facts, intraday: pack.intraday, history: pack.history,
    index_series: (pack as MarketFactsPack).index_series ?? null,
    breadth: pack.breadth, structure: pack.structure, sectors: pack.sectors,
    observation_facts: (pack as { observation_facts?: unknown }).observation_facts ?? null,
    sentiment: (pack as { sentiment?: unknown }).sentiment ?? null,
    intraday_digest: (pack as { intraday_digest?: unknown }).intraday_digest ?? null,
    market_turnover: (pack as { market_turnover?: unknown }).market_turnover ?? null,
    breadth_history: (pack as { breadth_history?: unknown }).breadth_history ?? null,
    structure_levels: (pack as { structure_levels?: unknown }).structure_levels ?? null,
    missing: pack.missing,
  })).digest("hex").slice(0, 32);
}

/** 从短引用里收集：facts/history/分时/板块各自的 ref。 */
export function collectPackRefs(
  pack: Pick<MarketFactsPack, "facts" | "intraday" | "history" | "sectors"> & Partial<MarketFactsPack>,
): string[] {
  const refs = new Set<string>();
  for (const fact of [...pack.facts, ...(pack.observation_facts ?? [])]) if (fact.ref && fact.close !== null) refs.add(fact.ref);
  for (const bars of [...pack.history, ...(pack.index_series ?? [])]) {
    for (const bar of bars) if (bar.ref && bar.close !== null) refs.add(bar.ref);
  }
  for (const segment of pack.intraday) {
    for (const point of segment.points) if (point.ref) refs.add(point.ref);
  }
  for (const row of pack.sectors) if (row.ref && row.close != null) refs.add(row.ref);
  if (pack.breadth && pack.breadth.comparable > 0) refs.add(`market_breadth:all:${pack.breadth.date}`);
  for (const day of pack.breadth_history ?? []) {
    if (day.comparable > 0) refs.add(`market_breadth:all:${day.date}`);
  }
  if (pack.structure?.datasets.some((dataset) => dataset.status === "success")) {
    refs.add(`market_structure:all:${pack.structure.date}`);
  }
  return [...refs].sort();
}

/** 读本次运行冻结的事实包；旧运行没有就是 null（不补造）。 */
export async function readFactsPack(db: Db, runId: string): Promise<MarketFactsPack | null> {
  const { rows } = await db.query<{ artifacts: unknown }>(
    "SELECT artifacts FROM job_run WHERE id = $1::bigint", [runId]);
  const artifacts = rows[0]?.artifacts;
  if (!Array.isArray(artifacts)) return null;
  const pack = artifacts.find((item) => (item as { kind?: string }).kind === FACTS_PACK_KIND);
  return (pack as MarketFactsPack | undefined) ?? null;
}

/**
 * 冻结事实包：只写一次。并发首冻时用行锁串行化，后来者读到已存在的那份直接返回，
 * 不覆盖——晚到的数据不能改已冻结的事实。
 */
export async function freezeFactsPack(
  db: pg.Pool,
  runId: string,
  pack: MarketFactsPack,
): Promise<MarketFactsPack> {
  return inServiceTransaction(db, async (client) => {
    const { rows } = await client.query<{ artifacts: unknown }>(
      "SELECT artifacts FROM job_run WHERE id = $1::bigint FOR UPDATE", [runId]);
    if (rows.length === 0) throw new Error(`运行不存在：${runId}`);
    const artifacts = Array.isArray(rows[0]!.artifacts) ? rows[0]!.artifacts as unknown[] : [];
    const existing = artifacts.find((item) => (item as { kind?: string }).kind === FACTS_PACK_KIND);
    if (existing) return existing as MarketFactsPack;
    await client.query(
      `UPDATE job_run SET artifacts = COALESCE(artifacts, '[]'::jsonb) || $2::jsonb WHERE id = $1::bigint`,
      [runId, JSON.stringify([pack])],
    );
    return pack;
  });
}

/**
 * 读接口脱敏：任务详情不把整包重复透出，只给摘要。
 * 事实包是给模型和证据回查用的，不是页面列表要展示的内容。
 */
export function summarizeFactsPackForRead<T>(artifacts: T): T {
  if (!Array.isArray(artifacts)) return artifacts;
  return artifacts.map((item) => {
    const row = item as { kind?: string } & Record<string, unknown>;
    if (row.kind !== FACTS_PACK_KIND) return item;
    return {
      kind: FACTS_PACK_KIND,
      schema: row.schema,
      captured_at: row.captured_at,
      cutoff_at: row.cutoff_at,
      digest: row.digest,
      coverage: row.coverage,
      frozen: true,
      note: "事实包已落库，内容按运行回查，不在列表里展开",
    };
  }) as unknown as T;
}

/** 盘后消息快照：按运行冻结一批已核消息，重试沿用，不按新 now 重查。 */
export interface FrozenMessages {
  messages: PostcloseMessage[];
  unverified: number;
  status: "verified" | "none" | "unverified_only";
  cutoff_at: string;
  /** 读取失败时置 true：与「确实没有消息」分开表达。 */
  degraded?: boolean;
}
