// 价值候选数据同步：只同步成分、行情、财报、估值与公司行动，不恢复旧排名与策略打分。
// 由工作台 data_value_candidate 定时任务调用，复用既有 datasource 采集与落库服务。
import type pg from "pg";
import { fetchCorporateActions, fetchValuationSnapshots } from "../../datasource/hithink.js";
import { fetchBatchIsolated } from "../../datasource/batch-isolation.js";
import { syncBoardMembership } from "../../datasource/catalog-service.js";
import { fetchAndStore, fetchFinancialAndStore, insertFetchRun, storeCorporateActions } from "../../datasource/service.js";
import { TRADEABLE_STOCK_CODE_PATTERN } from "../market/tradeable.js";

export const VALUE_INDUSTRY_CODES = [
  "881145.TI", "881146.TI", "881148.TI", "881155.TI", "881156.TI", "884154.TI", "884268.TI",
] as const;
const CSI300_CODE = "000300.SH";
const MIN_MEDIAN_TURNOVER = 150_000_000;

type Db = Pick<pg.Pool, "query">;
export interface CandidateRow {
  id: string; code: string; name: string; industryCode: string | null; industryName: string | null;
  inValue: boolean; inCsi300: boolean; medianTurnover60: number | null; formal: boolean;
}

export interface ValueCandidateSyncSummary {
  sourceCount: number; formalCount: number;
  financialSynced: number; valuationSynced: number; corporateActionSynced: number; barSynced: number;
  fetchRunIds: string[];
  gaps: Array<{ code: string; domain: string; reason: string }>;
}

function daysBefore(date: string, days: number): string {
  return new Date(Date.parse(`${date}T00:00:00Z`) - days * 86_400_000).toISOString().slice(0, 10);
}

export async function ensureCsi300Board(db: Db): Promise<void> {
  await db.query(
    `INSERT INTO market_board (instrument_id, board_type, source, active)
     SELECT id, 'special', 'hithink', true FROM market_instrument WHERE code=$1
     ON CONFLICT (instrument_id) DO UPDATE SET board_type='special', source='hithink', active=true, updated_at=now()`,
    [CSI300_CODE],
  );
}

export async function listValueCandidates(db: Db, asOf: string): Promise<CandidateRow[]> {
  const rows = await db.query<{
    id: string; code: string; name: string; industry_code: string | null; industry_name: string | null;
    in_value: boolean; in_csi300: boolean; median_turnover_60: number | null; turnover_count_60: number;
  }>(
    `WITH value_members AS (
       SELECT DISTINCT ON (membership.member_instrument_id)
              membership.member_instrument_id AS instrument_id,
              industry.code AS industry_code, industry.name AS industry_name
         FROM market_board_membership membership
         JOIN market_instrument industry ON industry.id=membership.board_instrument_id
        WHERE industry.code=ANY($1::text[])
          AND membership.effective_from <= $2::date
          AND (membership.effective_to IS NULL OR membership.effective_to > $2::date)
        ORDER BY membership.member_instrument_id,industry.code
     ), csi_members AS (
       SELECT membership.member_instrument_id AS instrument_id
         FROM market_board_membership membership
         JOIN market_instrument board ON board.id=membership.board_instrument_id
        WHERE board.code=$3 AND membership.effective_from <= $2::date
          AND (membership.effective_to IS NULL OR membership.effective_to > $2::date)
     ), universe AS (
       SELECT instrument_id FROM value_members UNION SELECT instrument_id FROM csi_members
     ), turnover AS (
       SELECT universe.instrument_id,
              percentile_cont(0.5) WITHIN GROUP (ORDER BY recent.turnover::float8)::float8 AS median_turnover_60,
              count(recent.turnover)::int AS turnover_count_60
         FROM universe LEFT JOIN LATERAL
           (SELECT bar.turnover FROM market_bar bar
             WHERE bar.instrument_id=universe.instrument_id AND bar.freq='day'
               AND bar.bar_date <= $2::date AND bar.turnover > 0
             ORDER BY bar.bar_date DESC LIMIT 60) recent ON true
        GROUP BY universe.instrument_id
     )
     SELECT instrument.id::text,instrument.code,instrument.name,
            value_members.industry_code,value_members.industry_name,
            value_members.instrument_id IS NOT NULL AS in_value,
            csi_members.instrument_id IS NOT NULL AS in_csi300,
            turnover.median_turnover_60,turnover.turnover_count_60
       FROM universe JOIN market_instrument instrument ON instrument.id=universe.instrument_id
       LEFT JOIN value_members ON value_members.instrument_id=universe.instrument_id
       LEFT JOIN csi_members ON csi_members.instrument_id=universe.instrument_id
       LEFT JOIN turnover ON turnover.instrument_id=universe.instrument_id
      WHERE instrument.kind='stock' AND instrument.lifecycle_status='active'
        AND instrument.name !~* '^\\*?ST'
        AND instrument.code ~ '${TRADEABLE_STOCK_CODE_PATTERN}'
      ORDER BY instrument.code`,
    [[...VALUE_INDUSTRY_CODES], asOf, CSI300_CODE],
  );
  const nonCsiTurnovers = rows.rows.filter((row) => row.in_value && !row.in_csi300 && row.median_turnover_60 !== null && row.turnover_count_60 >= 60)
    .map((row) => Number(row.median_turnover_60)).sort((a, b) => a - b);
  const median = nonCsiTurnovers.length ? nonCsiTurnovers[Math.floor((nonCsiTurnovers.length - 1) * 0.5)]! : MIN_MEDIAN_TURNOVER;
  const threshold = Math.max(MIN_MEDIAN_TURNOVER, median);
  return rows.rows.map((row) => ({
    id: row.id, code: row.code, name: row.name, industryCode: row.industry_code, industryName: row.industry_name,
    inValue: row.in_value, inCsi300: row.in_csi300,
    medianTurnover60: row.median_turnover_60 === null ? null : Number(row.median_turnover_60),
    formal: row.in_csi300 || Boolean(row.in_value && row.turnover_count_60 >= 60 && Number(row.median_turnover_60 ?? 0) >= threshold),
  }));
}

export async function syncValueCandidates(
  db: pg.Pool,
  targetDate: string,
  deps: { jobRunId?: string } = {},
): Promise<ValueCandidateSyncSummary> {
  await ensureCsi300Board(db);
  const membership = await syncBoardMembership(db, CSI300_CODE, targetDate, { db, jobRunId: deps.jobRunId });
  const candidates = await listValueCandidates(db, targetDate);
  const gaps: ValueCandidateSyncSummary["gaps"] = [];
  let financialSynced = 0;
  let valuationSynced = 0;
  let corporateActionSynced = 0;
  let barSynced = 0;
  let rateLimited = false;
  const latestOpen = await db.query<{ date: string }>(
    `SELECT max(trade_date)::text AS date FROM market_trading_day WHERE is_open AND trade_date <= $1::date`, [targetDate],
  );
  const barDate = latestOpen.rows[0]?.date;
  if (!barDate) gaps.push({ code: "*", domain: "daily_bar", reason: "缺少已确认交易日，无法校验候选日线" });
  else {
    const missingBars = await db.query<{ code: string }>(
      `SELECT instrument.code FROM market_instrument instrument
        WHERE instrument.id=ANY($1::bigint[]) AND (
          NOT EXISTS (SELECT 1 FROM market_bar bar WHERE bar.instrument_id=instrument.id AND bar.freq='day'
            AND bar.bar_date=$2::date AND bar.close>0)
          OR (SELECT count(DISTINCT bar.bar_date) FROM market_bar bar WHERE bar.instrument_id=instrument.id
            AND bar.freq='day' AND bar.bar_date<=$2::date) < 250)
        ORDER BY instrument.code`, [candidates.map((item) => item.id), barDate],
    );
    for (const [index, row] of missingBars.rows.entries()) {
      try {
        const outcome = await fetchAndStore(db, { code: row.code, freq: "day", start: daysBefore(barDate, 400), end: barDate },
          { jobRunId: deps.jobRunId });
        barSynced += outcome.rowsWritten;
        if (outcome.rowsWritten === 0) gaps.push({ code: row.code, domain: "daily_bar", reason: "日线请求没有返回有效数据" });
      } catch (error) {
        gaps.push({ code: row.code, domain: "daily_bar", reason: (error as Error).message });
        if (/429|4001|request limit exceeded/i.test((error as Error).message)) {
          gaps.push({ code: "*", domain: "daily_bar", reason: `数据源限流，剩余 ${missingBars.rows.length - index - 1} 只待下次补齐` });
          rateLimited = true;
          break;
        }
      }
    }
  }
  const staleFundamental = await db.query<{ code: string }>(
    `SELECT instrument.code FROM market_instrument instrument
      WHERE instrument.id=ANY($1::bigint[]) AND NOT EXISTS (
        SELECT 1 FROM fundamental_snapshot snapshot
         WHERE snapshot.instrument_id=instrument.id AND snapshot.source='hithink'
           AND (snapshot.as_of_date >= $2::date OR snapshot.created_at >= $3::date)) ORDER BY instrument.code`,
    [candidates.map((item) => item.id), daysBefore(targetDate, 180), daysBefore(targetDate, 35)],
  );
  for (const row of rateLimited ? [] : staleFundamental.rows) {
    try {
      const result = await fetchFinancialAndStore(db, { code: row.code }, { jobRunId: deps.jobRunId });
      financialSynced += result.fundamentalRows;
    } catch (error) {
      gaps.push({ code: row.code, domain: "fundamental", reason: (error as Error).message });
      if (/429|4001|request limit exceeded/i.test((error as Error).message)) { rateLimited = true; break; }
    }
  }
  for (let offset = 0; !rateLimited && offset < candidates.length; offset += 100) {
    const batch = candidates.slice(offset, offset + 100);
    let quotes: Awaited<ReturnType<typeof fetchValuationSnapshots>> = [];
    try {
      const isolated = await fetchBatchIsolated(batch.map((item) => item.code), (codes) =>
        fetchValuationSnapshots(codes, { db, priority: "scheduled-low" }));
      quotes = isolated.rows;
      for (const code of isolated.skipped) gaps.push({ code, domain: "valuation", reason: "该标的估值快照不可用" });
      const returned = new Set(quotes.map((quote) => quote.code));
      for (const item of batch) {
        if (!returned.has(item.code) && !isolated.skipped.includes(item.code))
          gaps.push({ code: item.code, domain: "valuation", reason: "批量估值未返回该标的" });
      }
    } catch (error) {
      gaps.push({ code: `batch:${offset}`, domain: "valuation", reason: (error as Error).message });
      if (/429|4001|request limit exceeded/i.test((error as Error).message)) rateLimited = true;
      continue;
    }
    for (const quote of quotes) {
      const instrument = batch.find((item) => item.code === quote.code);
      if (!instrument) continue;
      try {
        const result = await db.query(
          `INSERT INTO valuation_snapshot (instrument_id,as_of_date,pe_ttm,pb,ps_ttm,source,raw_summary)
           VALUES ($1,$2,$3,$4,$5,'hithink',$6)
           ON CONFLICT (instrument_id,as_of_date) DO UPDATE SET pe_ttm=EXCLUDED.pe_ttm,pb=EXCLUDED.pb,
             ps_ttm=EXCLUDED.ps_ttm,source=EXCLUDED.source,raw_summary=EXCLUDED.raw_summary`,
          [instrument.id, quote.asOfDate, quote.peTtm, quote.pb, quote.psTtm, JSON.stringify(quote.rawSummary)],
        );
        valuationSynced += result.rowCount ?? 0;
      } catch {
        gaps.push({ code: quote.code, domain: "valuation", reason: "该标的估值落库失败" });
      }
    }
  }
  const dueActions = await db.query<{ id: string; code: string; latest_ex_date: string | null }>(
    `SELECT instrument.id::text,instrument.code,state.latest_ex_date::text
       FROM market_instrument instrument
       LEFT JOIN market_corporate_action_sync_state state ON state.instrument_id=instrument.id
      WHERE instrument.id=ANY($1::bigint[])
        AND (state.last_checked_at IS NULL OR state.last_checked_at < now()-interval '6 days')
      ORDER BY instrument.code`, [candidates.map((item) => item.id)],
  );
  for (const row of rateLimited ? [] : dueActions.rows) {
    try {
      const from = row.latest_ex_date ? daysBefore(row.latest_ex_date, -1) : "2017-01-01";
      const actions = await fetchCorporateActions(row.code, from, targetDate, { db, priority: "scheduled-low" });
      corporateActionSynced += await storeCorporateActions(db, row.code, actions);
    } catch (error) {
      const message = (error as Error).message;
      if (message.includes("No adjustment events")) {
        await db.query(
          `INSERT INTO market_corporate_action_sync_state (instrument_id,last_checked_at,status,last_error)
           VALUES ($1,now(),'empty',NULL) ON CONFLICT (instrument_id) DO UPDATE SET last_checked_at=now(),
             status='empty',last_error=NULL,updated_at=now()`, [row.id],
        );
      } else {
        gaps.push({ code: row.code, domain: "corporate_action", reason: message });
        await db.query(
          `INSERT INTO market_corporate_action_sync_state (instrument_id,last_checked_at,status,last_error)
           VALUES ($1,now(),'failed',$2) ON CONFLICT (instrument_id) DO UPDATE SET last_checked_at=now(),
             status='failed',last_error=EXCLUDED.last_error,updated_at=now()`, [row.id, message],
        );
        if (/429|4001|request limit exceeded/i.test(message)) { rateLimited = true; break; }
      }
    }
  }
  if (rateLimited) gaps.push({ code: "*", domain: "provider", reason: "数据源限流，本次同步提前终止，未完成项目待下次补齐" });
  const fetchRunId = await insertFetchRun(db, {
    jobRunId: deps.jobRunId, channel: "hithink",
    scope: { pipeline: "value_candidate_sync", target_date: targetDate, source_count: candidates.length },
    rowsWritten: barSynced + financialSynced + valuationSynced + corporateActionSynced, gaps,
  });
  return {
    sourceCount: candidates.length, formalCount: candidates.filter((item) => item.formal).length,
    financialSynced, valuationSynced, corporateActionSynced, barSynced,
    fetchRunIds: [membership.fetchRunId, fetchRunId], gaps,
  };
}
