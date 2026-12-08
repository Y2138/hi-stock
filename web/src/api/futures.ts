// 期货页的类型与纯规则：目录分组、默认选择、区间日期与行情摘要。
// 这里不发请求、不持有状态；页面与测试共用同一套规则。
// 口径：现行主连 / 已知历史主连 / 真实合约按合约元数据区分；区间是日期而不是固定根数；
// 结算、前结算与收盘分列；前一根收盘缺失时不算涨跌，空值不变零。

export interface FuturesContractRow {
  instrument_id: string;
  exchange: string;
  commodity_code: string;
  contract_kind: "listed" | "main_continuous" | "nearby_continuous";
  contract_month: string | null;
  multiplier: string | number | null;
  price_unit: string | null;
  currency: string | null;
  last_trade_date: string | null;
  source: string;
  tick_size: string | number | null;
  listed_date: string | null;
  end_date: string | null;
  external_code: string | null;
  trade_unit: string | null;
  code: string;
  name: string;
  latest_date: string | null;
}

export interface FuturesCoverageRow {
  product_code: string;
  target_date: string;
  dataset: string;
  status: string;
  expected_count: number | null;
  written_count: number | null;
  latest_date: string | null;
  source: string;
  gaps: string[];
}

/** GET /api/futures：目录一次取回全部合约与最近一批同步水位。 */
export interface FuturesCatalog { contracts: FuturesContractRow[]; coverage: FuturesCoverageRow[] }

export interface FuturesContract {
  code: string; name: string; exchange: string | null; commodity_code: string;
  contract_kind: "listed" | "main_continuous" | "nearby_continuous"; contract_month: string | null;
  multiplier: number | null; tick_size: number | null; price_unit: string | null; trade_unit: string | null;
  currency: string | null; last_trade_date: string | null; listed_date: string | null; end_date: string | null;
  external_code: string | null; source: string | null; latest_bar_date: string | null;
}

export interface FuturesBar {
  bar_date: string; open: number | null; high: number | null; low: number | null; close: number | null;
  volume: number | null; turnover: number | null; open_interest: number | null;
  settlement: number | null; prev_settlement: number | null;
  adjustment: string | null; channel: string | null; fetched_at: string | null;
}

export interface FuturesMappingRow {
  trade_date: string; continuous_code: string; underlying_code: string;
  method_code: string; roll_reason: string | null; adjustment_factor: number | null;
  source: string | null; fetched_at: string | null;
}

export interface FuturesReceiptRow {
  report_date: string; external_code: string; amount: number | null; amount_change: number | null;
  equivalent_lots: number | null; source: string | null; unit: string | null;
  published_at: string | null; fetched_at: string | null;
}

export interface FuturesInventoryPoint {
  period_end: string; value: number; published_at: string; revision_no: number;
  synthetic_initial_published_at: boolean;
}

export interface FuturesInventorySeries {
  series_code: string; market: string | null; metric_code: string; frequency: string; unit: string;
  source: string; revision_policy: string; as_of: string;
  latest_period: string | null; latest_value: number | null; latest_published_at: string | null;
  observations: FuturesInventoryPoint[]; returned: number; truncated: boolean;
  breaks: Array<{ from: string; to: string }>;
}

export type FuturesBlockState = "ok" | "empty" | "error";

/** GET /api/futures/:code?view=tab：所选合约的分区详情，图表与明细共用这一份。 */
export interface FuturesTab {
  generated_at: string;
  contract: FuturesContract;
  coverage: { target_date: string; rows: Array<Omit<FuturesCoverageRow, "product_code" | "target_date">> } | null;
  range: { start: string | null; end: string | null; limit: number };
  bars: {
    state: FuturesBlockState; message: string | null; items: FuturesBar[]; order: "asc";
    returned: number; truncated: boolean; total_in_range: number | null; settlement: "available" | "missing";
  };
  mapping: {
    state: FuturesBlockState; message: string | null; direction: "continuous" | "underlying";
    items: FuturesMappingRow[]; returned: number; truncated: boolean;
    changes: Array<{ trade_date: string; from_code: string; to_code: string }>;
    distinct_underlyings: number; first_date: string | null; last_date: string | null;
  };
  product_receipts: {
    state: FuturesBlockState; message: string | null; product_code: string; items: FuturesReceiptRow[];
    returned: number; truncated: boolean; latest_report_date: string | null; distinct_sources: string[];
  };
  product_inventory: {
    state: FuturesBlockState; message: string | null; series: FuturesInventorySeries | null;
  };
}

/** 通用期货日更来源；来自其它来源的连续合约只作历史可核。 */
export const FUTURES_SYNC_SOURCE = "hithink_futures";

export type ContractSeries = "main_continuous" | "legacy_continuous" | "listed";

export const SERIES_LABEL: Record<ContractSeries, string> = {
  main_continuous: "现行主连", legacy_continuous: "历史主连", listed: "真实合约",
};

export function seriesOf(row: { contract_kind: string; source: string | null }): ContractSeries {
  if (row.contract_kind === "listed") return "listed";
  return row.source === FUTURES_SYNC_SOURCE ? "main_continuous" : "legacy_continuous";
}

// 真实年月：YYYYMM（库内现行写法，如 202701）或来源给出的 YYMM；只把明显不是年月的月份位当哨兵值。
const CONTRACT_MONTH_RE = /^(?:\d{2})?\d{2}(0[1-9]|1[0-2])$/u;

/**
 * 月份位不是真实年月的（例如交易所加权序列的 208888）不是可交割合约：
 * 来源把它们登记成 listed，但它们不算真实合约，也不参与品种默认选择。
 */
export function isIndexSeries(row: { contract_kind: string; contract_month: string | null }): boolean {
  const month = row.contract_month ?? "";
  return row.contract_kind === "listed" && month !== "" && !CONTRACT_MONTH_RE.test(month);
}

/** 合约类别文案：加权这类非交割序列如实标注，不冒充真实合约，也不显示哨兵月份。 */
export function seriesLabel(
  row: { contract_kind: string; contract_month: string | null; name: string; source: string | null },
): string {
  if (isIndexSeries(row)) return row.name.trim().endsWith("加权") ? "加权指数（非交割）" : "非月份合约（非交割）";
  const series = seriesOf(row);
  if (series !== "listed" || !row.contract_month) return SERIES_LABEL[series];
  // 同一交割月在库内可能有两套代码（旧来源不带交易所后缀）：标出非现行来源，不让它看起来像重复项
  const origin = row.source && row.source !== FUTURES_SYNC_SOURCE ? ` · ${row.source}` : "";
  return `真实合约 · ${row.contract_month}${origin}`;
}

/** 品类只是浏览分组，按品种码静态映射；不认识的品种归「其它」，不猜归属。 */
const PRODUCT_CATEGORY: Record<string, string> = {
  CU: "有色", AL: "有色", NI: "有色", AU: "贵金属",
  RB: "黑色", I: "黑色", J: "黑色",
  SC: "能化", MA: "能化", TA: "能化", UR: "能化", PP: "能化",
  LH: "农副", LC: "新能源",
};

export const CATEGORY_ORDER = ["全部", "有色", "贵金属", "黑色", "能化", "农副", "新能源", "其它"];

export interface FuturesProduct {
  code: string;
  /** 从连续合约名称去掉「主连 / 主力」得到；去不掉就显示原码。 */
  name: string;
  exchange: string;
  category: string;
  currentMain: FuturesContractRow | null;
  /** 现行主连在前，其后是历史主连，最后是真实合约（月份新的在前）。 */
  contracts: FuturesContractRow[];
  /** 最近一批同步的逐数据集水位；这一批没有该品种的记录时为空对象。 */
  coverage: Record<string, FuturesCoverageRow>;
  targetDate: string | null;
}

export function productName(code: string, contracts: FuturesContractRow[]): string {
  const named = contracts.find((row) => row.contract_kind !== "listed" && row.name?.trim())
    ?? contracts.find((row) => row.name?.trim());
  const base = (named?.name ?? "").replace(/(主连|主力)$/u, "").trim();
  return base || code;
}

function contractOrder(a: FuturesContractRow, b: FuturesContractRow): number {
  const series: Record<ContractSeries, number> = { main_continuous: 0, legacy_continuous: 1, listed: 2 };
  const bySeries = series[seriesOf(a)] - series[seriesOf(b)];
  if (bySeries !== 0) return bySeries;
  if (seriesOf(a) === "listed") {
    // 加权这类非交割序列排在真实合约之后
    const byIndex = Number(isIndexSeries(a)) - Number(isIndexSeries(b));
    if (byIndex !== 0) return byIndex;
    const byMonth = (b.contract_month ?? "").localeCompare(a.contract_month ?? "");
    if (byMonth !== 0) return byMonth;
    // 同一交割月：现行来源的代码在前
    const bySource = Number(a.source !== FUTURES_SYNC_SOURCE) - Number(b.source !== FUTURES_SYNC_SOURCE);
    return bySource !== 0 ? bySource : a.code.localeCompare(b.code);
  }
  return (b.latest_date ?? "").localeCompare(a.latest_date ?? "") || a.code.localeCompare(b.code);
}

export function buildProducts(catalog: FuturesCatalog | null): FuturesProduct[] {
  const byCode = new Map<string, FuturesContractRow[]>();
  for (const row of catalog?.contracts ?? []) {
    const list = byCode.get(row.commodity_code) ?? [];
    list.push(row);
    byCode.set(row.commodity_code, list);
  }
  const coverageByProduct = new Map<string, FuturesCoverageRow[]>();
  for (const row of catalog?.coverage ?? []) {
    const list = coverageByProduct.get(row.product_code) ?? [];
    list.push(row);
    coverageByProduct.set(row.product_code, list);
  }
  const batchDate = catalog?.coverage?.[0]?.target_date ?? null;
  return [...byCode.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([code, contracts]) => {
      const ordered = [...contracts].sort(contractOrder);
      const rows = coverageByProduct.get(code) ?? [];
      return {
        code,
        name: productName(code, contracts),
        exchange: ordered[0]?.exchange ?? "",
        category: PRODUCT_CATEGORY[code] ?? "其它",
        currentMain: ordered.find((row) => seriesOf(row) === "main_continuous") ?? null,
        contracts: ordered,
        coverage: Object.fromEntries(rows.map((row) => [row.dataset, row])),
        targetDate: rows[0]?.target_date ?? batchDate,
      };
    });
}

/** 品种默认入口：现行主连；没有主连时取最新日线最近的未到期真实合约（不含加权这类非交割序列）。找不到就是 null。 */
export function defaultContractCode(products: FuturesProduct[], product: string, today: string): string | null {
  const group = products.find((item) => item.code === product);
  if (!group) return null;
  if (group.currentMain) return group.currentMain.code;
  const deliverable = group.contracts.filter((row) => row.contract_kind === "listed" && !isIndexSeries(row));
  const live = deliverable.filter((row) => !row.end_date || row.end_date >= today);
  return [...(live.length ? live : deliverable)]
    .sort((a, b) => (b.latest_date ?? "").localeCompare(a.latest_date ?? "")
      || (b.contract_month ?? "").localeCompare(a.contract_month ?? ""))[0]?.code ?? null;
}

export const FUTURES_RANGES = [
  { key: "1M", label: "1月", days: 30 },
  { key: "3M", label: "3月", days: 92 },
  { key: "6M", label: "6月", days: 183 },
  { key: "1Y", label: "1年", days: 366 },
] as const;

export type FuturesRangeKey = (typeof FUTURES_RANGES)[number]["key"];

export function isRangeKey(value: unknown): value is FuturesRangeKey {
  return FUTURES_RANGES.some((item) => item.key === value);
}

export function shiftDays(date: string, days: number): string {
  const value = new Date(`${date}T00:00:00Z`);
  value.setUTCDate(value.getUTCDate() - days);
  return value.toISOString().slice(0, 10);
}

// 报价单位写法：元（人民币）/吨、元/克、元/桶；图表标注只取「元」后面那截计价对象。
const QUOTE_UNIT_RE = /元[（(][^）)]*[）)]\s*\/\s*(.+)$/u;

/** 图表上的报价单位后缀：能读出计价对象就用它（/吨、/克），读不出就空着，不写死「元」。 */
export function quoteUnitSuffix(priceUnit: string | null | undefined): string {
  const text = (priceUnit ?? "").trim();
  if (!text) return "";
  const hit = QUOTE_UNIT_RE.exec(text);
  if (hit) return `/${hit[1]!.trim()}`;
  return text.startsWith("元") ? text.slice(1) : text;
}

/** 区间按自然日往前推：1 年是 365/366 天的日期区间，不是固定根数。 */
export function rangeDates(key: FuturesRangeKey, today: string): { start: string; end: string } {
  const days = FUTURES_RANGES.find((item) => item.key === key)?.days ?? 92;
  return { start: shiftDays(today, days), end: today };
}

export interface QuoteSummary {
  latest: FuturesBar | null;
  /** 前一根日线；缺它的收盘就不算涨跌。 */
  previous: FuturesBar | null;
  changeAbs: number | null;
  changePct: number | null;
}

function closeOf(bar: FuturesBar | null | undefined): number | null {
  const close = bar?.close;
  return typeof close === "number" && Number.isFinite(close) ? close : null;
}

export function quoteOf(bars: FuturesBar[]): QuoteSummary {
  const latest = bars.at(-1) ?? null;
  const previous = bars.at(-2) ?? null;
  const last = closeOf(latest);
  const prev = closeOf(previous);
  const usable = last !== null && prev !== null && prev > 0;
  return {
    latest, previous,
    changeAbs: usable ? Number((last! - prev!).toFixed(4)) : null,
    changePct: usable ? Number((((last! - prev!) / prev!) * 100).toFixed(2)) : null,
  };
}

/** 每根日线相对前一根收盘的涨跌幅；区间第一根没有前收，不给数值。 */
export function changesByDate(bars: FuturesBar[]): Map<string, number | null> {
  const out = new Map<string, number | null>();
  for (const [index, bar] of bars.entries()) {
    const close = closeOf(bar);
    const prev = closeOf(bars[index - 1]);
    out.set(bar.bar_date, close !== null && prev !== null && prev > 0
      ? Number((((close - prev) / prev) * 100).toFixed(2)) : null);
  }
  return out;
}

/** 行情较旧：合约最新日线早于这一批同步的目标日（或该品种日线的最新可得日）。 */
export function staleBarDate(tab: FuturesTab | null): { latest: string; expected: string } | null {
  const latest = tab?.contract.latest_bar_date;
  if (!latest) return null;
  const expected = tab?.coverage?.rows.find((row) => row.dataset === "daily")?.latest_date
    ?? tab?.coverage?.target_date ?? null;
  return expected && latest < expected ? { latest, expected } : null;
}

export const DATASET_LABEL: Record<string, string> = {
  catalog: "合约目录", daily: "活跃合约日线", continuous: "主连与映射",
  warehouse_warrant: "仓单", settlement: "结算价", inventory: "总库存",
};

export const COVERAGE_STATUS: Record<string, { label: string; tone: "ok" | "warn" | "bad" | "" }> = {
  ok: { label: "正常", tone: "ok" },
  partial: { label: "部分", tone: "warn" },
  stale: { label: "较旧", tone: "warn" },
  missing: { label: "缺失", tone: "bad" },
  upstream_failed: { label: "上游失败", tone: "bad" },
  unsupported: { label: "来源不提供", tone: "" },
};

export function coverageStatus(status: string): { label: string; tone: "ok" | "warn" | "bad" | "" } {
  return COVERAGE_STATUS[status] ?? { label: `状态 ${status}`, tone: "" };
}

/** 稳定深链：品种、合约、区间与页签都写进地址，复制后打开的还是同一份视图。 */
export function futuresDeepLink(
  origin: string,
  state: { product: string | null; code: string; range: FuturesRangeKey; tab: string },
): string {
  const query = new URLSearchParams();
  if (state.product) query.set("product", state.product);
  if (state.code) query.set("code", state.code);
  query.set("range", state.range);
  if (state.tab && state.tab !== "daily") query.set("tab", state.tab);
  return `${origin}/futures?${query.toString()}`;
}
