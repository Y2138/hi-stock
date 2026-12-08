// 事实新闻仓储：读取已落库的消息快照；写入只接受本次运行真实抓取过的来源。
// 旧版的持仓耦合已退出：关注范围取工作台关注池与自选，来源证据由本次运行的网页工具记录。
import type pg from "pg";
import { inServiceTransaction, type TransactionDb } from "../../db/transaction.js";

export type NewsDirection = "positive" | "neutral" | "negative" | "mixed" | "unknown";
export interface MarketNewsItem {
  id: string; title: string; summary: string; category: string; scope: string;
  direction: NewsDirection; impact_level: string; relation_type: string; source_level: string;
  source_name: string; source_url: string; published_at: string | null; fetched_at: string;
  facts: string; impact_note: string; expires_at: string | null; codes: string[];
}
export interface MarketNewsSnapshot {
  id: string; target_date: string; captured_at: string; status: string;
  market_bias: NewsDirection | "mixed_positive" | "mixed_negative"; summary: string; checked_codes: string[]; gaps: string[];
  items: MarketNewsItem[]; stale: boolean;
}

export const shanghaiDate = (now = new Date()) => new Intl.DateTimeFormat("en-CA", { timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit" }).format(now);
const HOUR = 3600_000;

export async function getLatestMarketNews(db: Pick<pg.Pool, "query">, date?: string): Promise<MarketNewsSnapshot | null> {
  const { rows } = await db.query<MarketNewsSnapshot>(
    // 准入看快照自己的状态：写入时就按缺口标 success/partial，运行记录只是来源，不参与准入。
    // 这样旧运行被清理、run_id 置空后，已提交的历史快照仍然可读。
    `SELECT s.id::text,s.target_date::text,s.captured_at::text,s.status,s.market_bias,s.summary,s.checked_codes,s.gaps
     FROM market_news_snapshot s
     WHERE s.target_date <= $1::date AND s.status IN ('success','partial')
     ORDER BY s.target_date DESC,s.captured_at DESC,s.id DESC LIMIT 1`, [date ?? shanghaiDate()]);
  const row = rows[0];
  if (!row || (date && row.target_date !== date)) return null;
  const items = await db.query<MarketNewsItem>(
    `SELECT item.id::text,item.title,item.summary,item.category,item.scope,item.direction,item.impact_level,
       item.relation_type,item.source_level,item.source_name,item.source_url,item.published_at::text,
       item.fetched_at::text,item.facts,item.impact_note,item.expires_at::text,
       COALESCE(array_agg(i.code ORDER BY i.code) FILTER (WHERE i.code IS NOT NULL),ARRAY[]::text[]) AS codes
     FROM market_news_item item LEFT JOIN market_news_item_instrument link ON link.item_id=item.id
     LEFT JOIN market_instrument i ON i.id=link.instrument_id WHERE item.snapshot_id=$1 GROUP BY item.id
     ORDER BY CASE item.impact_level WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END,item.id`, [row.id]);
  return { ...row, items: items.rows, stale: row.target_date !== shanghaiDate() || Date.now() - Date.parse(row.captured_at) > 4 * HOUR };
}

/** 有快照的交易日与条数：页面用它给"真实历史快照"入口，不靠前端猜日期。 */
export async function listNewsSnapshotDates(
  db: Pick<pg.Pool, "query">,
  limit = 30,
): Promise<Array<{ target_date: string; items: number; captured_at: string }>> {
  const { rows } = await db.query<{ target_date: string; items: string; captured_at: string }>(
    `SELECT s.target_date::text, count(i.id)::text AS items, max(s.captured_at)::text AS captured_at
       FROM market_news_snapshot s LEFT JOIN market_news_item i ON i.snapshot_id = s.id
      GROUP BY s.target_date ORDER BY s.target_date DESC LIMIT $1`, [limit]);
  return rows.map((row) => ({ target_date: row.target_date, items: Number(row.items), captured_at: row.captured_at }));
}

export function instrumentNews(snapshot: MarketNewsSnapshot | null, code: string) {
  const items = snapshot?.items.filter((item) => item.codes.includes(code)) ?? [];
  const checked = snapshot?.checked_codes.includes(code) ?? false;
  const eligible = items.filter((item) => item.published_at && item.source_level !== 'unverified'
    && (!item.expires_at || Date.parse(item.expires_at) > Date.now()));
  const directions = new Set(eligible.map((item) => item.direction));
  const direction = directions.has('mixed') || (directions.has('positive') && directions.has('negative')) ? 'mixed'
    : directions.has('negative') ? 'negative' : directions.has('positive') ? 'positive'
      : directions.has('neutral') ? 'neutral' : 'unknown';
  return { items, direction: direction as NewsDirection, captured_at: snapshot?.captured_at ?? null,
    target_date: snapshot?.target_date ?? null,
    status: !snapshot ? 'pending' : snapshot.stale ? 'stale' : !checked ? 'uncovered'
      : !items.length ? 'empty' : !eligible.length ? 'unverified' : 'ready' };
}

// ---------- 采集写入：只接本次运行真实获取过的来源，解耦旧持仓与旧会话 ----------

/** 本次运行里网页工具留下的来源证据：抓取时刻与是否读到正文。 */
export interface NewsSourceEvidence { fetched_at: string; has_body: boolean }
export type NewsEvidenceIndex = Map<string, NewsSourceEvidence>;

export interface NewsWriteItem {
  title: string;
  summary: string;
  category: string;
  scope: string;
  direction: NewsDirection;
  impact_level: "high" | "medium" | "low";
  relation_type?: string;
  source_level: string;
  source_name: string;
  source_url: string;
  published_at?: string | null;
  facts: string;
  impact_note: string;
  expires_at?: string | null;
  codes?: string[];
}

export interface NewsWriteInput {
  target_date: string;
  market_bias: NewsDirection | "mixed_positive" | "mixed_negative";
  summary: string;
  checked_codes: string[];
  gaps: string[];
  items: NewsWriteItem[];
}

const BIAS = new Set(["positive", "negative", "neutral", "mixed", "mixed_positive", "mixed_negative", "unknown"]);
const DIRECTIONS = new Set(["positive", "negative", "neutral", "mixed", "unknown"]);
const LEVELS = new Set(["high", "medium", "low"]);
/** 范围与来源等级同样取自库约束；media / unverified 能过结构校验，落库前另有来源等级拦截。 */
export const NEWS_SCOPES = ["market", "sector", "instrument"] as const;
export const NEWS_SOURCE_LEVELS = ["primary", "professional", "media", "unverified"] as const;
const SCOPES = new Set<string>(NEWS_SCOPES);
const SOURCE_LEVELS = new Set<string>(NEWS_SOURCE_LEVELS);
/** 与 market_news_item 的 CHECK 约束同值；提交工具的 Schema 也从这里取枚举，两边不各写一套。 */
export const NEWS_CATEGORIES = ["macro", "policy", "regulation", "industry", "company", "overseas", "risk", "other"] as const;
export const NEWS_RELATION_TYPES = ["market", "direct", "supply_chain", "sector", "anomaly"] as const;
const CATEGORIES = new Set<string>(NEWS_CATEGORIES);
const RELATION_TYPES = new Set<string>(NEWS_RELATION_TYPES);
/** 已发布流程正文里的旧写法：归一成库约束的值，旧流程修订照常可执行。 */
const SCOPE_ALIASES = new Map<string, string>([["board", "sector"]]);
const SOURCE_LEVEL_ALIASES = new Map<string, string>([["original", "primary"]]);
const WRITE_HOUR = 3600_000;
const PUBLISH_WINDOW = 48 * 3600_000;
const EXPIRE_WINDOW = 4 * 3600_000;

/** 规则不合格：与数据库或程序错误区分开，落库时只有这一类按「剔除该条」处理。 */
class NewsRuleError extends Error {}

function fail(message: string): never {
  throw new NewsRuleError(message);
}

function textOf(value: unknown, field: string, max: number): string {
  if (typeof value !== "string") fail(`${field} 必须是字符串`);
  const trimmed = value.trim();
  if (!trimmed) fail(`${field} 不能为空`);
  if (trimmed.length > max) fail(`${field} 超过 ${max} 字符`);
  return trimmed;
}

/** 顶层字段严格校验：目标日、偏向、摘要不属于某一条消息，错了就是整份不合格。 */
function validateNewsHead(raw: unknown): Omit<NewsWriteInput, "items"> {
  const body = (raw ?? {}) as Record<string, unknown>;
  if (!/^\d{4}-\d{2}-\d{2}$/u.test(String(body.target_date ?? ""))) fail("target_date 必须是 YYYY-MM-DD");
  const marketBias = String(body.market_bias ?? "");
  if (!BIAS.has(marketBias)) fail(`market_bias 非法：${marketBias}`);
  const checked = Array.isArray(body.checked_codes) ? body.checked_codes.map((code) => textOf(code, "checked_codes", 32)) : [];
  const gaps = Array.isArray(body.gaps) ? body.gaps.map((gap) => textOf(gap, "gaps", 300)) : [];
  return {
    target_date: String(body.target_date),
    market_bias: marketBias as NewsWriteInput["market_bias"],
    summary: textOf(body.summary, "summary", 4000),
    checked_codes: [...new Set(checked)],
    gaps,
  };
}

/** 单条消息的结构校验：不合格时抛出带序号的原因，由调用方决定整份拒绝还是只剔除这一条。 */
function validateNewsItem(item: unknown, index: number): NewsWriteItem {
  const row = (item ?? {}) as Record<string, unknown>;
  const where = `items[${index}]`;
  const direction = String(row.direction ?? "");
  if (!DIRECTIONS.has(direction)) fail(`${where}.direction 非法：${direction}`);
  const level = String(row.impact_level ?? "");
  if (!LEVELS.has(level)) fail(`${where}.impact_level 非法：${level}`);
  // 旧流程正文里的 board / original 先归一，再按库约束校验
  const rawScope = String(row.scope ?? "");
  const scope = SCOPE_ALIASES.get(rawScope) ?? rawScope;
  if (!SCOPES.has(scope)) fail(`${where}.scope 非法：${scope}`);
  const rawSourceLevel = String(row.source_level ?? "");
  const sourceLevel = SOURCE_LEVEL_ALIASES.get(rawSourceLevel) ?? rawSourceLevel;
  if (!SOURCE_LEVELS.has(sourceLevel)) fail(`${where}.source_level 非法：${sourceLevel}`);
  // 类别与关联类型在结构校验就按库约束拦下：留到 INSERT 才报的话整份快照回滚，模型只拿得到约束名
  const category = textOf(row.category, `${where}.category`, 100);
  if (!CATEGORIES.has(category)) fail(`${where}.category 非法：${category}（可选 ${NEWS_CATEGORIES.join(" / ")}）`);
  const relation = typeof row.relation_type === "string" ? row.relation_type.trim() : "";
  if (relation && !RELATION_TYPES.has(relation)) {
    fail(`${where}.relation_type 非法：${relation}（可选 ${NEWS_RELATION_TYPES.join(" / ")}）`);
  }
  return {
    title: textOf(row.title, `${where}.title`, 300),
    summary: textOf(row.summary, `${where}.summary`, 2000),
    category,
    scope,
    direction: direction as NewsDirection,
    impact_level: level as NewsWriteItem["impact_level"],
    ...(relation ? { relation_type: relation } : {}),
    source_level: sourceLevel,
    source_name: textOf(row.source_name, `${where}.source_name`, 120),
    source_url: textOf(row.source_url, `${where}.source_url`, 2048),
    published_at: typeof row.published_at === "string" && row.published_at.trim() ? row.published_at.trim() : null,
    facts: textOf(row.facts, `${where}.facts`, 3000),
    impact_note: textOf(row.impact_note, `${where}.impact_note`, 1200),
    expires_at: typeof row.expires_at === "string" && row.expires_at.trim() ? row.expires_at.trim() : null,
    codes: Array.isArray(row.codes) ? [...new Set(row.codes.map((code) => textOf(code, `${where}.codes`, 32)))] : [],
  };
}

/** 严格校验提交体：任一条不合格都显式失败，不补默认值。落库不走这一条，改逐条剔除。 */
export function validateNewsWriteInput(raw: unknown): NewsWriteInput {
  const body = (raw ?? {}) as Record<string, unknown>;
  const items = Array.isArray(body.items) ? body.items : fail("items 必须是数组");
  return { ...validateNewsHead(body), items: items.map((item, index) => validateNewsItem(item, index)) };
}

/** 消息关注范围：工作台关注池的活跃条目 + 自选标的（不再读旧持仓）。 */
export async function marketNewsTargets(
  db: Pick<pg.Pool, "query">,
): Promise<{ codes: string[]; gaps: string[] }> {
  const { rows } = await db.query<{ code: string }>(
    `SELECT DISTINCT instrument_code AS code FROM workbench_pool_entry WHERE status = 'active'
     UNION
     SELECT DISTINCT instrument_code AS code FROM workbench_watch_item WHERE active`,
  );
  const codes = rows.map((row) => row.code).sort();
  return {
    codes,
    gaps: codes.length ? [] : ["关注池与自选当前为空：本次只做市场层面消息，未做逐股检索"],
  };
}

export interface NewsWriteContext {
  run_id: string;
  evidence: NewsEvidenceIndex;
  /** 仅用于测试与重放；生产不传，按真实当前时间判断。 */
  now?: () => number;
}

/** 被剔除的单条消息：序号、标题（可能缺）与原因，写进快照 gaps 供回看。 */
export interface NewsDroppedItem { index: number; title: string | null; reason: string }

/** 一条消息通过准入后落库要用的值：抓取时刻、过期时刻与关联标的。 */
interface NewsAdmission { fetched_at: string; expires: Date; instruments: Array<{ id: string }> }

interface AdmittedNewsItem extends NewsAdmission { item: NewsWriteItem }

/** 单条消息的准入：来源必须是本次运行抓过的 URL，并满足时效、来源等级与关联代码规则；不合格抛出原因。 */
async function admitNewsItem(
  client: pg.PoolClient,
  item: NewsWriteItem,
  context: { evidence: NewsEvidenceIndex; now: number },
): Promise<NewsAdmission> {
  const { evidence, now } = context;
  const source = evidence.get(item.source_url);
  if (!source) fail(`消息来源未在本次运行中获取：${item.source_url}`);
  if (now - Date.parse(source.fetched_at) > WRITE_HOUR) fail("消息来源抓取已超过一小时，不能作为本次结论");
  let url: URL;
  try {
    url = new URL(item.source_url);
  } catch {
    fail(`消息来源 URL 非法：${item.source_url}`);
  }
  if (!["http:", "https:"].includes(url.protocol) || url.username || url.password) fail("消息来源 URL 非法");
  const published = item.published_at ? Date.parse(item.published_at) : null;
  if (published !== null && Number.isNaN(published)) fail(`published_at 非法：${item.published_at}`);
  if (published !== null && (published > now + 5 * 60_000 || now - published > PUBLISH_WINDOW)) {
    fail("消息必须发表于最近 48 小时内，旧闻不能作为新消息");
  }
  if (item.source_level === "unverified" || item.source_level === "media") {
    fail("只接受原始披露或可追溯的专业财经来源");
  }
  if ((published === null || !source.has_body) && item.impact_level === "high") {
    fail("高影响消息必须核验正文和发布时间");
  }
  if (published === null && item.direction !== "unknown") {
    fail("发布时间未确认的消息只能标记方向未知");
  }
  if (item.scope === "instrument" && !item.codes?.length) fail("标的消息必须有关联代码");
  const codes = item.codes ?? [];
  const instruments = codes.length
    ? (await client.query<{ id: string }>(
      "SELECT id::text FROM market_instrument WHERE code = ANY($1::text[])", [codes])).rows
    : [];
  if (instruments.length !== codes.length) fail("消息关联代码不存在，请先消歧，不得猜测代码");
  const requestedExpiry = item.expires_at ? Date.parse(item.expires_at) : Infinity;
  if (Number.isNaN(requestedExpiry)) fail(`expires_at 非法：${item.expires_at}`);
  const expires = Math.min(now + EXPIRE_WINDOW, requestedExpiry);
  if (expires <= now) fail("消息已过期");
  return { fetched_at: source.fetched_at, expires: new Date(expires), instruments };
}

/**
 * 写入消息快照。只有顶层不合格（不是当天、运行对不上、items 不是数组）才整份拒绝；
 * 单条消息不合格只剔除那一条并记进 gaps，其余照常落库：一条坏消息不该在最后时刻拖掉整份快照。
 */
export async function writeMarketNews(
  db: TransactionDb,
  raw: unknown,
  context: NewsWriteContext,
): Promise<{ snapshot_id: string; item_count: number; gaps: string[]; dropped: NewsDroppedItem[] }> {
  const head = validateNewsHead(raw);
  const rawItems = (raw as { items?: unknown } | null)?.items;
  if (!Array.isArray(rawItems)) fail("items 必须是数组");
  const now = (context.now ?? Date.now)();
  if (head.target_date !== shanghaiDate(new Date(now))) {
    fail("只允许写入目标日为当天的消息快照：实时检索不能回填历史");
  }
  return inServiceTransaction(db, async (client) => {
    const run = (await client.query<{ target_date: string; status: string }>(
      `SELECT r.target_date::text, r.status FROM job_run r JOIN job_definition d ON d.id = r.job_id
        WHERE r.id = $1::bigint AND d.code = 'market_news_preopen' FOR UPDATE OF r`, [context.run_id])).rows[0];
    if (!run) fail("运行不存在或不是盘前消息采集任务，拒绝写入");
    if (run.target_date !== head.target_date) fail("运行的目标日与提交的 target_date 不一致");
    const targets = await marketNewsTargets(client);
    const known = new Set(targets.codes);
    // 关注池与自选以外的代码不拖累整份：忽略并记缺口
    const stray = head.checked_codes.filter((code) => !known.has(code));
    const inspected = new Set(head.checked_codes.filter((code) => known.has(code)));
    const uncovered = targets.codes.filter((code) => !inspected.has(code));
    const dropped: NewsDroppedItem[] = [];
    const admitted: AdmittedNewsItem[] = [];
    for (const [index, rawItem] of rawItems.entries()) {
      try {
        const item = validateNewsItem(rawItem, index);
        admitted.push({ item, ...(await admitNewsItem(client, item, { evidence: context.evidence, now })) });
      } catch (error) {
        // 只有规则不合格才剔除；数据库或程序错误照常抛出，不能被当成「剔了一条」
        if (!(error instanceof NewsRuleError)) throw error;
        const title = (rawItem as { title?: unknown } | null)?.title;
        dropped.push({ index, title: typeof title === "string" ? title.slice(0, 60) : null, reason: error.message });
      }
    }
    const gaps = [...new Set([
      ...head.gaps,
      ...targets.gaps,
      ...uncovered.map((code) => `标的未完成消息检索：${code}`),
      ...(stray.length ? [`已忽略关注池与自选以外的标的：${stray.join("、")}`] : []),
      ...dropped.map((item) => `已剔除不合格消息：${item.title ?? `第 ${item.index + 1} 条`}（${item.reason}）`),
    ])];
    const snapshot = (await client.query<{ id: string }>(
      `INSERT INTO market_news_snapshot(target_date, market_bias, summary, run_id, checked_codes, gaps, status)
       VALUES($1::date, $2, $3, $4::bigint, $5::jsonb, $6::jsonb, $7)
       ON CONFLICT (run_id) DO UPDATE SET market_bias = EXCLUDED.market_bias, summary = EXCLUDED.summary,
         checked_codes = EXCLUDED.checked_codes, gaps = EXCLUDED.gaps, status = EXCLUDED.status, captured_at = now()
       RETURNING id::text`,
      [head.target_date, head.market_bias, head.summary, context.run_id,
        JSON.stringify([...inspected]), JSON.stringify(gaps), gaps.length ? "partial" : "success"])).rows[0]!;
    await client.query("DELETE FROM market_news_item WHERE snapshot_id = $1::bigint", [snapshot.id]);
    for (const { item, fetched_at, expires, instruments } of admitted) {
      const row = (await client.query<{ id: string }>(
        `INSERT INTO market_news_item(snapshot_id, title, summary, category, scope, direction, impact_level,
           relation_type, source_level, source_name, source_url, published_at, fetched_at, facts, impact_note, expires_at)
         VALUES($1::bigint, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::timestamptz, $13::timestamptz, $14, $15, $16::timestamptz)
         RETURNING id::text`,
        [snapshot.id, item.title, item.summary, item.category, item.scope, item.direction, item.impact_level,
          item.relation_type ?? "market", item.source_level, item.source_name, item.source_url,
          item.published_at ?? null, fetched_at, item.facts, item.impact_note,
          expires.toISOString()])).rows[0]!;
      for (const instrument of instruments) {
        await client.query("INSERT INTO market_news_item_instrument(item_id, instrument_id) VALUES($1::bigint, $2::bigint)",
          [row.id, instrument.id]);
      }
    }
    return { snapshot_id: snapshot.id, item_count: admitted.length, gaps, dropped };
  });
}
