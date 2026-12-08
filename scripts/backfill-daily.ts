// 补齐缺失日线（运维工具）：只补落库口径里真正需要的范围（有日线的股票、在册板块、核心指数）。
//
// 为什么不用默认日更范围：workbench 采集的默认范围会把 ETF 与基金也拉进来，而历史落库口径里
// ETF 日线一直是 0 行、基金更不该写；这里按"最近有日线"的标的收口，避免制造无意义请求与缺口。
//
// 用法（正式接管 + collect 能力；只读实例不会放行）：
//   DATABASE_URL=… WORKBENCH_MODE=takeover WORKBENCH_TAKEOVER_DB=stock \
//   WORKBENCH_TAKEOVER_DB_OID=16384 WORKBENCH_TAKEOVER_CONFIRM=1 \
//   WORKBENCH_WRITE_ENABLED=1 WORKBENCH_WRITE_CAPABILITIES=collect \
//     npx tsx scripts/backfill-daily.ts 2026-11-26 [--mode snapshot|historical] [--limit N]
//
// 说明：历史日只走逐标的历史 K 线（限流 3 秒/请求），一次拉取窗口 65 天，
// 因此目标日之前同窗口内的缺口会顺带补上；当日收盘走批量快照。
import pg from "pg";
import { dailyMarketUpdate, type DailyUpdateScope } from "../server/datasource/service.js";
import { withMarketMutationLock } from "../server/datasource/mutation-lock.js";
import { assertWorkbenchWriteAllowed } from "../server/modules/workbench/write-guard.js";
import { CORE_MARKET_INDEX_CODES } from "../server/scheduler/runner.js";

const url = process.env.DATABASE_URL;
if (!url) {
  console.error("缺少 DATABASE_URL。");
  process.exit(1);
}

function flag(name: string): string | undefined {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 ? process.argv[index + 1] : undefined;
}

const dates = process.argv.slice(2).filter((arg) => /^\d{4}-\d{2}-\d{2}$/u.test(arg));
const limit = flag("limit") ? Number(flag("limit")) : 0;
const forcedMode = flag("mode");
if (dates.length === 0) {
  console.error("用法：backfill-daily.ts <YYYY-MM-DD> [...] [--mode snapshot|historical] [--limit N]");
  process.exit(2);
}

function beijingToday(): string {
  const fmt = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  });
  return fmt.format(new Date());
}

async function main(): Promise<void> {
  const pool = new pg.Pool({ connectionString: url, max: 2 });
  try {
    await assertWorkbenchWriteAllowed(pool, "collect");
    const today = beijingToday();

    // 范围跟旧库实际落库口径一致：最近 30 天有日线的股票、有日线的在册板块、八个核心指数。
    // 不写基金/ETF，也不去追从未有日线的板块和指数——那是几百个必然落空的请求。
    const codesResult = await pool.query<{ code: string }>(
      `SELECT DISTINCT i.code
         FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.freq = 'day' AND b.bar_date >= (current_date - interval '30 days')
        UNION
       SELECT i.code FROM market_board b JOIN market_instrument i ON i.id = b.instrument_id
        WHERE b.active
          AND EXISTS (SELECT 1 FROM market_bar mb WHERE mb.instrument_id = i.id AND mb.freq = 'day'
                        AND mb.bar_date >= (current_date - interval '180 days'))
        ORDER BY 1`,
    );
    const codesSet = new Set(codesResult.rows.map((row) => row.code));
    for (const code of CORE_MARKET_INDEX_CODES) codesSet.add(code);
    let codes = [...codesSet].sort();
    if (limit > 0) codes = codes.slice(0, limit);
    console.log(`[backfill] 范围 ${codes.length} 个标的；日期 ${dates.join(", ")}`);

    for (const date of dates) {
      const calendar = await pool.query<{ is_open: boolean | null }>(
        "SELECT is_open FROM market_trading_day WHERE trade_date = $1::date",
        [date],
      );
      if (calendar.rows[0]?.is_open !== true) {
        console.log(`[backfill] ${date} 非开市日，跳过`);
        continue;
      }
      if (date > today) {
        console.log(`[backfill] ${date} 是未来日期，跳过`);
        continue;
      }
      if (date === today && today >= date) {
        const now = new Intl.DateTimeFormat("en-GB", {
          timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hour12: false,
        }).format(new Date());
        if (now < "15:10") {
          console.log(`[backfill] ${date} 尚未收盘（北京时间 ${now}），跳过`);
          continue;
        }
      }
      const mode = (forcedMode as DailyUpdateScope["dayMode"])
        ?? (date === today ? "snapshot" : "historical");
      const started = Date.now();
      const summary = await withMarketMutationLock(pool, "bar", async () => {
        const scope: DailyUpdateScope = {
          codes,
          refetchCodes: codes,
          indicatorCodes: codes,
          futures: [],
          date,
          dayMode: mode,
        };
        return dailyMarketUpdate(pool, scope);
      });
      console.log(JSON.stringify({
        date,
        mode,
        snapshotRows: summary.snapshotRows,
        refetched: summary.refetched.length,
        gaps: summary.gaps.length,
        gapSamples: summary.gaps.slice(0, 3),
        seconds: Math.round((Date.now() - started) / 1000),
      }, null, 1));
    }
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`[backfill] 失败：${(error as Error).message}`);
  process.exit(1);
});
