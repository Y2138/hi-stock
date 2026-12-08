// 批量导入全市场日 K dump（扶摇 market_dump_daily_k_10d 经 hithink-finance 落到本地 DuckDB 后导出）。
//
// 为什么要有它：逐标的历史接口是 3 秒/请求，全市场一轮要好几个小时；dump 是同一份行情的一次性批量文件，
// 原系统的初始化与补数也是走这条（channel=hithink_dump）。日常增量仍由快照采集负责，这里只补缺日。
//
// 口径：dump 给的是未复权成交价，入库按系统既定的前复权口径用 adjustment.ts 计算（锚点默认取 CSV 最新日）；
// 只写库里缺的交易日，已有行一律不覆盖（前复权历史由原链路负责，本脚本不动）。
//
// 用法（正式接管 + collect 能力）：
//   DATABASE_URL=… WORKBENCH_MODE=takeover WORKBENCH_TAKEOVER_DB=stock \
//   WORKBENCH_TAKEOVER_DB_OID=16384 WORKBENCH_TAKEOVER_CONFIRM=1 \
//   WORKBENCH_WRITE_ENABLED=1 WORKBENCH_WRITE_CAPABILITIES=collect \
//     npx tsx scripts/import-market-dump.ts --from /tmp/dump/export [--anchor 2026-11-26] [--dates 2026-11-20,2026-11-25] [--dry-run]
//
// 前置：
//   hithink-finance --db <本地库> data init --kline <daily-k-10d.parquet> --events <adjustment-factors.parquet>
//   hithink-finance --db <本地库> db export --sql "select thscode as code, date, open, high, low, close, prev_close, volume, amount from raw_kline_daily order by thscode, date" --file-format csv --output raw.csv
//   hithink-finance --db <本地库> db export --sql "select thscode as code, ex_date, dividend_per_share, per_share_bonus, rights_ratio, rights_price from stg_adjustment_events order by thscode, ex_date" --file-format csv --output events.csv
import fs from "node:fs";
import path from "node:path";
import pg from "pg";
import { computeForwardOhlc, computeOfficialPrevCloses, type AdjustmentEvent } from "../server/datasource/adjustment.js";
import { assertWorkbenchWriteAllowed } from "../server/modules/workbench/write-guard.js";
import { insertFetchRun, repairDumpTurnover } from "../server/datasource/service.js";
import { withMarketMutationLock } from "../server/datasource/mutation-lock.js";
import crypto from "node:crypto";

const CHANNEL = "hithink_dump";
const BATCH_ROWS = 2000;

function flag(name: string): string | undefined {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 ? process.argv[index + 1] : undefined;
}

interface RawRow {
  date: string;
  open: number;
  high: number;
  low: number;
  close: number;
  prevClose: number | null;
  volume: number | null;
  amount: number | null;
}

interface CodeGroup { code: string; rows: RawRow[] }

const from = flag("from");
const dryRun = process.argv.includes("--dry-run");
const repairAmounts = process.argv.includes("--repair-amounts");
const onlyDates = new Set((flag("dates") ?? "").split(",").map((item) => item.trim()).filter(Boolean));
const url = process.env.DATABASE_URL;

if (!from || !url) {
  console.error("用法：import-market-dump.ts --from <导出目录> [--anchor YYYY-MM-DD] [--dates a,b] [--dry-run]（需要 DATABASE_URL）");
  process.exit(2);
}
const rawCsv = path.join(from, "raw.csv");
const eventsCsv = path.join(from, "events.csv");
for (const file of repairAmounts ? [rawCsv] : [rawCsv, eventsCsv]) {
  if (!fs.existsSync(file)) {
    console.error(`缺少导出文件：${file}`);
    process.exit(2);
  }
}

function readEvents(file: string): Map<string, AdjustmentEvent[]> {
  const events = new Map<string, AdjustmentEvent[]>();
  const lines = fs.readFileSync(file, "utf8").split("\n");
  for (let i = 1; i < lines.length; i += 1) {
    const line = lines[i]!.replace(/\r$/, "");
    if (!line) continue;
    const [code, exDate, dividend, bonus, rights, rightsPrice] = line.split(",");
    if (!code || !exDate) continue;
    const list = events.get(code) ?? [];
    list.push({
      ex_date: exDate,
      dividend: Number(dividend) || 0,
      bonus: Number(bonus) || 0,
      rights_ratio: Number(rights) || 0,
      rights_price: Number(rightsPrice) || 0,
    });
    events.set(code, list);
  }
  return events;
}

/** 流式按 code 分组读取（SQL 已 ORDER BY code, date），避免整表进内存。 */
async function forEachCodeGroup(csvPath: string, onGroup: (group: CodeGroup) => Promise<void>): Promise<void> {
  const stream = fs.createReadStream(csvPath, { encoding: "utf8" });
  let buffer = "";
  let index: Record<string, number> | null = null;
  let current: CodeGroup | null = null;

  const flush = async (): Promise<void> => {
    if (current && current.rows.length > 0) await onGroup(current);
    current = null;
  };

  const handleLine = async (line: string): Promise<void> => {
    if (!line) return;
    if (index === null) {
      const header = line.split(",");
      index = Object.fromEntries(header.map((name, i) => [name, i]));
      return;
    }
    const cells = line.split(",");
    const code = cells[index.code!]!;
    if (!current || current.code !== code) {
      await flush();
      current = { code, rows: [] };
    }
    const num = (name: string): number | null => {
      const raw = cells[index![name]!];
      if (raw === undefined || raw === "" || raw === "null") return null;
      const value = Number(raw);
      return Number.isFinite(value) ? value : null;
    };
    current.rows.push({
      date: cells[index.date!]!,
      open: num("open") ?? 0,
      high: num("high") ?? 0,
      low: num("low") ?? 0,
      close: num("close") ?? 0,
      prevClose: num("prev_close"),
      volume: num("volume"),
      amount: num("amount"),
    });
  };

  for await (const chunk of stream) {
    buffer += chunk;
    let newline = buffer.indexOf("\n");
    while (newline >= 0) {
      await handleLine(buffer.slice(0, newline).replace(/\r$/, ""));
      buffer = buffer.slice(newline + 1);
      newline = buffer.indexOf("\n");
    }
  }
  await handleLine(buffer.replace(/\r$/, ""));
  await flush();
}

async function main(): Promise<void> {
  const pool = new pg.Pool({ connectionString: url, max: 2 });
  try {
    await assertWorkbenchWriteAllowed(pool, "collect");
    if (repairAmounts) {
      if (!onlyDates.size) throw new Error("补成交额必须显式指定 --dates");
      const byDate = new Map<string, Parameters<typeof repairDumpTurnover>[1]["rows"]>();
      await forEachCodeGroup(rawCsv, async ({ code, rows }) => {
        for (const row of rows) {
          if (!onlyDates.has(row.date) || row.amount === null || row.volume === null) continue;
          const list = byDate.get(row.date) ?? [];
          list.push({ code, open: row.open, high: row.high, low: row.low, close: row.close, volume: row.volume, amount: row.amount });
          byDate.set(row.date, list);
        }
      });
      for (const date of onlyDates) {
        const rows = byDate.get(date) ?? [];
        const run = async (db: pg.Pool | pg.PoolClient) => {
          const result = await repairDumpTurnover(db, { date, rows, dryRun });
          const receipt = dryRun ? null : await insertFetchRun(db, {
            channel: CHANNEL, scope: { op: "repair_missing_turnover", freq: "day", date, vendor_rows: rows.length,
              file_sha256: crypto.createHash("sha256").update(fs.readFileSync(rawCsv)).digest("hex") },
            rowsWritten: result.written, gaps: [],
          });
          console.log(JSON.stringify({ date, records: rows.length, ...result, receipt, dry_run: dryRun }));
        };
        if (dryRun) await run(pool); else await withMarketMutationLock(pool, "bar", run);
      }
      return;
    }
    const events = readEvents(eventsCsv);
    const anchor = flag("anchor") ?? "";
    let anchorDate = anchor;
    let groups = 0;
    let inserted = 0;
    let skippedExisting = 0;
    let failed = 0;
    const writtenByDate = new Map<string, number>();

    await forEachCodeGroup(rawCsv, async (group) => {
      groups += 1;
      const valid = group.rows.filter((row) =>
        [row.open, row.high, row.low, row.close].every((value) => Number.isFinite(value) && value > 0));
      if (valid.length === 0) return;
      if (!anchorDate) anchorDate = valid[valid.length - 1]!.date;

      const instrument = await pool.query<{ id: string; kind: string }>(
        "SELECT id::text, kind FROM market_instrument WHERE code = $1",
        [group.code],
      );
      const instrumentId = instrument.rows[0]?.id;
      if (!instrumentId) {
        // dump 里的标的一定是 A 股；缺目录就补齐，避免整只标的被静默丢掉
        const created = await pool.query<{ id: string }>(
          `INSERT INTO market_instrument (code, name, kind, ticker, exchange, source_asset_type, lifecycle_status)
           VALUES ($1, $1, 'stock', split_part($1,'.',1),
                   CASE upper(split_part($1,'.',2)) WHEN 'SH' THEN 'SH' WHEN 'SZ' THEN 'SZ' WHEN 'BJ' THEN 'BJ' ELSE NULL END,
                   'a-share', 'active')
           ON CONFLICT (code) DO NOTHING RETURNING id::text`,
          [group.code],
        );
        if (!created.rows[0]) return;
      }
      const id = instrumentId ?? (await pool.query<{ id: string }>("SELECT id::text FROM market_instrument WHERE code = $1", [group.code])).rows[0]?.id;
      if (!id) return;

      const existing = await pool.query<{ d: string }>(
        "SELECT bar_date::text AS d FROM market_bar WHERE instrument_id = $1::bigint AND freq = 'day' AND bar_date >= $2::date",
        [id, valid[0]!.date],
      );
      const have = new Set(existing.rows.map((row) => row.d));
      const targets = valid.filter((row) =>
        !have.has(row.date) && (onlyDates.size === 0 || onlyDates.has(row.date)));
      skippedExisting += valid.length - targets.length;
      if (targets.length === 0) return;

      const forward = computeForwardOhlc(valid, events.get(group.code) ?? [], anchorDate);
      const prevCloses = computeOfficialPrevCloses(
        valid.map((row) => ({ date: row.date, close: row.close })),
        events.get(group.code) ?? [],
      );
      const rows = targets.filter((row) => forward.has(row.date));
      if (rows.length === 0) return;

      try {
        if (!dryRun) {
          for (let offset = 0; offset < rows.length; offset += BATCH_ROWS) {
            const batch = rows.slice(offset, offset + BATCH_ROWS);
            await pool.query(
              `INSERT INTO market_bar
                 (instrument_id, freq, bar_date, bar_time, open, high, low, close,
                  open_raw, high_raw, low_raw, close_raw, prev_close,
                  volume, turnover, adjustment, volume_unit, channel)
               SELECT $1, 'day', d, t, o, h, l, c, orw, hrw, lrw, crw, pcrw, v, amt, 'forward', '股', $2
               FROM unnest(
                 $3::date[], $4::timestamptz[], $5::numeric[], $6::numeric[], $7::numeric[], $8::numeric[],
                 $9::numeric[], $10::numeric[], $11::numeric[], $12::numeric[], $13::numeric[],
                 $14::numeric[], $15::numeric[]
               ) AS u(d, t, o, h, l, c, orw, hrw, lrw, crw, pcrw, v, amt)
               ON CONFLICT (instrument_id, freq, bar_date, bar_time) DO NOTHING`,
              [
                id, CHANNEL,
                batch.map((row) => row.date), batch.map((row) => `${row.date}T00:00:00Z`),
                batch.map((row) => forward.get(row.date)!.open), batch.map((row) => forward.get(row.date)!.high),
                batch.map((row) => forward.get(row.date)!.low), batch.map((row) => forward.get(row.date)!.close),
                batch.map((row) => row.open), batch.map((row) => row.high),
                batch.map((row) => row.low), batch.map((row) => row.close),
                batch.map((row) => prevCloses.get(row.date) ?? row.prevClose),
                batch.map((row) => row.volume), batch.map((row) => row.amount),
              ],
            );
          }
        }
        inserted += rows.length;
        for (const row of rows) writtenByDate.set(row.date, (writtenByDate.get(row.date) ?? 0) + 1);
      } catch (error) {
        failed += 1;
        console.error(`${group.code} 写入失败：${(error as Error).message}`);
      }
    });

    console.log(JSON.stringify({
      anchor: anchorDate || null,
      groups,
      inserted: dryRun ? 0 : inserted,
      planned: inserted,
      skipped_existing: skippedExisting,
      failed,
      dry_run: dryRun,
      by_date: Object.fromEntries([...writtenByDate].sort()),
    }, null, 1));
  } finally {
    await pool.end();
  }
}

main().catch((error) => {
  console.error(`[import-market-dump] 失败：${(error as Error).message}`);
  process.exit(1);
});
