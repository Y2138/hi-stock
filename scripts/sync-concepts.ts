// 概念板块目录与成分快照同步（运维工具）：把旧 market_board 的 391 个概念导进 market_concept，
// 再逐个抓当前成分写成不可变快照。板块日线不走这里（market_board 的在册板块已在日更范围内）。
//
// 用法（正式接管 + plan/collect 能力；只读实例不会放行）：
//   DATABASE_URL=… WORKBENCH_MODE=takeover WORKBENCH_TAKEOVER_DB=stock \
//   WORKBENCH_TAKEOVER_DB_OID=16384 WORKBENCH_TAKEOVER_CONFIRM=1 \
//   WORKBENCH_WRITE_ENABLED=1 WORKBENCH_WRITE_CAPABILITIES=plan,collect \
//     npx tsx scripts/sync-concepts.ts [--limit N] [--catalog-only] [--force] [--interval 3000]
//
// 说明：
// - 每个概念一次成分请求，串行限流（默认 3 秒/请求），391 个概念约 20 分钟。
// - 当天已有快照的概念默认跳过，重跑只补没抓到的；--force 才重抓。
// - 观测时点用供应商给的时间戳，入库时点用本次抓取时间；成分内容按 sha 复用同一快照。
import pg from "pg";
import { RateLimiter } from "../server/datasource/ratelimit.js";
import { fetchBoardConstituents } from "../server/datasource/hithink-boards.js";
import {
  CONCEPT_SOURCE, importConceptCatalogFromLegacy, publishConceptSnapshot,
} from "../server/modules/market/concept-service.js";
import { assertWorkbenchWriteAllowed } from "../server/modules/workbench/write-guard.js";

const url = process.env.DATABASE_URL;
if (!url) {
  console.error("缺少 DATABASE_URL。");
  process.exit(1);
}

function flag(name: string): string | undefined {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 ? process.argv[index + 1] : undefined;
}
const has = (name: string): boolean => process.argv.includes(`--${name}`);

const limit = Number(flag("limit") ?? 0);
const catalogOnly = has("catalog-only");
const force = has("force");
const interval = Number(flag("interval") ?? 3000);

/** 北京时间当天 0 点对应的 UTC 时刻：用来判断「今天是否已抓过」。 */
function beijingDayStart(): string {
  const fmt = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  });
  return `${fmt.format(new Date())}T00:00:00+08:00`;
}

async function main(): Promise<void> {
  const pool = new pg.Pool({ connectionString: url, max: 2 });
  try {
    await assertWorkbenchWriteAllowed(pool, "collect");

    const catalog = await importConceptCatalogFromLegacy(pool, { batch: `sync:${new Date().toISOString()}` });
    console.log(`[concept] 目录导入：新增/更新 ${catalog.imported}，已存在 ${catalog.skipped}`);

    const { rows: concepts } = await pool.query<{ id: string; code: string; name: string; has_today: boolean }>(
      `SELECT c.id::text, i.code, c.name,
              EXISTS (SELECT 1 FROM market_concept_snapshot s
                       WHERE s.concept_id = c.id AND s.available_at >= $1::timestamptz) AS has_today
         FROM market_concept c JOIN market_instrument i ON i.id = c.instrument_id
        WHERE c.status = 'active' AND c.source = $2
        ORDER BY i.code`,
      [beijingDayStart(), CONCEPT_SOURCE],
    );
    const total = concepts.length;
    const pending = concepts.filter((row) => force || !row.has_today);
    const todo = limit > 0 ? pending.slice(0, limit) : pending;
    console.log(`[concept] 目录 ${total} 个；本次待抓 ${todo.length}（今日已抓 ${total - pending.length}，interval ${interval}ms）`);
    if (catalogOnly) return;

    const limiter = new RateLimiter(interval);
    const failures: Array<{ code: string; error: string }> = [];
    let published = 0;
    let reused = 0;
    let memberRows = 0;
    const started = Date.now();

    for (const [index, concept] of todo.entries()) {
      try {
        const members = await fetchBoardConstituents(concept.code, {
          limiter, db: pool as never, priority: "scheduled-low",
        });
        if (members.length === 0) {
          throw new Error("供应商返回空成分，按缺数处理不发布");
        }
        const observedAt = members[0]!.sourceUpdatedAt;
        const result = await publishConceptSnapshot(pool, {
          concept_key: { source: CONCEPT_SOURCE, source_code: concept.code },
          observed_at: observedAt,
          available_at: new Date().toISOString(),
          effective_date: null,
          members: members.map((member) => ({ code: member.code })),
          notes: `sync-concepts 抓取；供应商时间戳 ${observedAt}`,
        });
        if (result.reused) reused += 1;
        else published += 1;
        memberRows += result.member_count;
      } catch (error) {
        failures.push({ code: concept.code, error: (error as Error).message.slice(0, 160) });
      }
      if ((index + 1) % 25 === 0) {
        console.log(`[concept] 进度 ${index + 1}/${todo.length}；快照新增 ${published}、复用 ${reused}、失败 ${failures.length}`);
      }
    }

    console.log(JSON.stringify({
      catalog: total,
      attempted: todo.length,
      snapshots_created: published,
      snapshots_reused: reused,
      member_rows: memberRows,
      failures: failures.length,
      failure_samples: failures.slice(0, 8),
      seconds: Math.round((Date.now() - started) / 1000),
    }, null, 1));
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`[concept] 失败：${(error as Error).message}`);
  process.exit(1);
});
