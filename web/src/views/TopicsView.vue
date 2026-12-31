<script setup lang="ts">
// 周期研究（/topics，原主题研究升级）：
// 自上而下跟踪强周期行业的商品分位、期货期限结构、盘面剪刀差、股商背离与周度周期档案，
// 并将高优先级线索与背景输送至价值研究，前端支持一键加入自选研究。
// 严格遵循根 DESIGN.md（方向 C 交易席驾驶舱 + --hs-* 明暗双主题令牌）。
import { computed, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { apiClient } from "../api/client";
import SideDrawer from "../components/SideDrawer.vue";
import TopicLineChart, { type LineSeries } from "../components/TopicLineChart.vue";
import UiDatePicker from "../components/forms/UiDatePicker.vue";
import { openMarketDrawer } from "../utils/market-drawer";
import { openTaskRunDrawer } from "../utils/task-run-drawer";
import {
  anchorLabel,
  chainRoleLabel,
  CYCLICAL_CATEGORY_LABEL,
  CYCLICAL_CATEGORY_ORDER,
  cycleStageLabel,
  cycleStageTone,
  divergenceLabel,
  divergenceTone,
  driverModeLabel,
  formatPrice,
  formatScore,
  formatSignedPct,
  isRunActive,
  latestChangePct,
  markdownBlocks,
  normalizedPoints,
  runStatusLabel,
  seriesToneClass,
  signedArrow,
  spreadTrendLabel,
  stanceLabel,
  stanceTone,
  termStructureLabel,
  termStructureTone,
  toneOf,
  triggerKindLabel,
  unionDates,
  verdictLabel,
  verdictTone,
  type CyclicalMetricsSummary,
  type CyclicalReportSummary,
  type CyclicalSignal,
  type TopicListRow,
} from "../utils/topic-chart.js";

// ---------------------------------------------------------------------------
// 接口类型（对齐 backend/internal/api/workbench/topics.go & topics_cyclical.go）
// ---------------------------------------------------------------------------

interface PriceWindowStats {
  trade_date: string;
  close: number;
  ret_5d: number | null;
  ret_20d: number | null;
  ret_60d: number | null;
  pct_rank: number | null;
  window_days: number;
  window_low: number | null;
  window_high: number | null;
  ma20: number | null;
  ma60: number | null;
  ma_position: string;
}

interface FuturesContractPoint {
  code: string;
  name: string;
  contract_month: string;
  close: number;
  open_interest: number;
}

interface TermStructureResult {
  structure: string;
  near_code: string;
  near_month: string;
  near_close: number | null;
  far_code: string;
  far_month: string;
  far_close: number | null;
  months_apart: number;
  spread_pct: number | null;
  roll_yield_annual: number | null;
  curve: FuturesContractPoint[];
  note: string;
}

interface SpreadPoint {
  date: string;
  value: number;
}

interface SpreadResult {
  formula: string;
  label: string;
  disclaimer: string;
  trade_date: string;
  value: number | null;
  delta_20d: number | null;
  pct_rank: number | null;
  trend: string;
  window_days: number;
  series: SpreadPoint[];
  data_gaps: string[];
}

interface DivergenceResult {
  state: string;
  stock_ret_20d: number | null;
  commodity_ret_20: number | null;
  spread_20d: number | null;
  stock_ret_60d: number | null;
  commodity_ret_60: number | null;
  spread_60d: number | null;
  note: string;
}

interface ValuationWindowStats {
  as_of_date: string;
  pb: number | null;
  pe_ttm: number | null;
  dividend_yield: number | null;
  pb_pct_rank: number | null;
  min_pb: number | null;
  max_pb: number | null;
  sample_count: number;
  window_start: string;
  window_end: string;
}

interface CyclicalFinancialPoint {
  report_period: string;
  as_of_date: string;
  revenue: number | null;
  net_profit: number | null;
  operating_cashflow: number | null;
  roe: number | null;
  gross_margin: number | null;
  debt_ratio: number | null;
}

interface CyclicalSymbolMetrics {
  symbol_code: string;
  symbol_name: string;
  industry_code: string;
  chain_role: string;
  anchor_type: string;
  anchor_note: string;
  tradable: boolean;
  trade_date: string;
  close: number;
  ret_5d: number | null;
  ret_20d: number | null;
  ret_60d: number | null;
  ma_position: string;
  tech_score: number | null;
  over_range: boolean;
  resistance_target: number | null;
  rr_summary: string;
  divergence: DivergenceResult;
  valuation: ValuationWindowStats;
  financials: CyclicalFinancialPoint[];
  data_gaps: string[];
}

interface IndustryReading {
  indicator: string;
  period: string;
  value: number;
  unit: string;
  source: string;
  source_url: string;
  published_on: string;
  stale: boolean;
  change_label?: string;
  change_pct?: number;
  sources?: number;
  excerpt?: string;
}

interface IndustryEvent {
  value: null;
  source: string;
  source_url: string;
  published_on: string;
  excerpt: string;
}

interface CyclicalFullSnapshot {
  industry_data?: IndustryReading[];
  industry_supplements?: (IndustryReading | IndustryEvent)[] | null;
  industry_gaps?: string[] | null;
  topic_code: string;
  topic_name: string;
  category: string;
  trade_date: string;
  driver_mode: string;
  commodity_code: string;
  commodity_codes: string[];
  industry_index_code: string;
  commodity_stats: PriceWindowStats;
  industry_stats: PriceWindowStats;
  csi300_ret_20d: number | null;
  industry_rel_csi300_20d: number | null;
  term_structure: TermStructureResult;
  spread: SpreadResult;
  divergence: DivergenceResult;
  symbols: CyclicalSymbolMetrics[];
  recent_notices: string[];
  signals: CyclicalSignal[];
  data_gaps: string[];
  computed_at: string;
}

interface TopicSymbol {
  symbol_code: string;
  symbol_name: string;
  industry_code: string;
  anchor_type: string;
  anchor_note: string;
  chain_role?: string;
  tradable: boolean;
}

interface VerdictRow {
  topic_code: string;
  symbol_code: string;
  symbol_name: string;
  trade_date: string;
  run_id: number;
  revision_no: number;
  close_price: number | null;
  ma_position: string;
  tech_score: number | null;
  recommend_score: number | null;
  verdict: string;
  rr_summary: string;
  summary_md: string;
  data_gaps: string[] | null;
  tradable: boolean;
  anchor_type: string;
  anchor_note: string;
}

interface TrendSeries {
  code: string;
  name: string;
  kind: "symbol" | "industry" | "commodity" | string;
  dates: string[];
  close: number[];
  base: number | null;
  norm: number[];
  tradable: boolean;
}

interface HistoryReportItem {
  trade_date: string;
  run_id: string;
  revision_no: number;
  trigger_kind: string;
  cycle_stage: string;
  weekly_delta_md: string;
  created_at: string;
}

interface TopicListResponse {
  date: string;
  metrics_date?: string;
  topics: TopicListRow[];
}

interface TopicDetailResponse {
  current_industry?: { as_of: string; items: (IndustryReading | IndustryEvent)[]; gaps: string[] };
  topic_code: string;
  name: string;
  job_code: string;
  category: string;
  driver_mode?: string;
  spread_formula?: string;
  enabled?: boolean;
  industry_index_code: string;
  commodity_codes: string[] | null;
  focus_prompt: string;
  date: string;
  available_dates: string[];
  symbols: TopicSymbol[];
  verdicts: VerdictRow[];
  run_id: string;
  run_status: string;
  trends: TrendSeries[];
  gaps: string[];
  latest_metrics?: CyclicalFullSnapshot | null;
  metrics_date?: string;
  report?: CyclicalReportSummary | null;
  history_reports?: HistoryReportItem[];
  watch_codes?: string[];
}

// ---------------------------------------------------------------------------
// 状态与取数
// ---------------------------------------------------------------------------

const route = useRoute();
const router = useRouter();

function parseDateQuery(value: unknown): string {
  const s = typeof value === "string" ? value.trim() : "";
  return /^\d{4}-\d{2}-\d{2}$/.test(s) ? s : "";
}

function shanghaiToday(): string {
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
}

const todayStr = ref(shanghaiToday());
const pickedDate = ref(parseDateQuery(route.query.date));
const activeCode = ref(typeof route.query.code === "string" ? route.query.code.trim() : "");
const categoryFilter = ref<string>("all");
const rightChartTab = ref<"curve" | "spread">("curve");

const listLoading = ref(true);
const listError = ref<string | null>(null);
const listData = ref<TopicListResponse | null>(null);

const detailLoading = ref(false);
const detailError = ref<string | null>(null);
const detail = ref<TopicDetailResponse | null>(null);

const refreshingMetrics = ref(false);
const runningTopic = ref(false);
const actionFeedback = ref<{ tone: "ok" | "warn" | "danger"; text: string; runId?: string } | null>(null);

const localWatchAdded = ref<Set<string>>(new Set());
const addingWatchCode = ref<string>("");

let listSeq = 0;
let detailSeq = 0;

const topics = computed<TopicListRow[]>(() => listData.value?.topics ?? []);
const metricsDate = computed(() => listData.value?.metrics_date || listData.value?.date || "");
const activeTopic = computed(() => topics.value.find((item) => item.topic_code === activeCode.value) ?? null);

const filteredTopics = computed(() => {
  if (categoryFilter.value === "all") return topics.value;
  return topics.value.filter((t) => t.category === categoryFilter.value);
});

const categoryCounts = computed(() => {
  const map: Record<string, number> = { all: topics.value.length };
  for (const cat of CYCLICAL_CATEGORY_ORDER) {
    map[cat] = topics.value.filter((t) => t.category === cat).length;
  }
  return map;
});

async function fetchList(): Promise<void> {
  const seq = ++listSeq;
  if (!listData.value) listLoading.value = true;
  listError.value = null;
  const query = pickedDate.value ? `?date=${encodeURIComponent(pickedDate.value)}` : "";
  const res = await apiClient.get<TopicListResponse>(`/api/workbench/topics${query}`);
  if (seq !== listSeq) return;
  if (res.ok) {
    listData.value = res.data;
    if (!activeCode.value && res.data.topics.length > 0) {
      activeCode.value = res.data.topics[0]!.topic_code;
    } else if (activeCode.value && res.data.topics.length > 0 && !res.data.topics.some((t) => t.topic_code === activeCode.value)) {
      activeCode.value = res.data.topics[0]!.topic_code;
    }
  } else {
    listError.value = res.message;
  }
  listLoading.value = false;
}

async function fetchDetail(): Promise<void> {
  if (!activeCode.value) {
    detail.value = null;
    return;
  }
  const seq = ++detailSeq;
  detailLoading.value = true;
  detailError.value = null;
  const query = pickedDate.value ? `?date=${encodeURIComponent(pickedDate.value)}` : "";
  const res = await apiClient.get<TopicDetailResponse>(
    `/api/workbench/topics/${encodeURIComponent(activeCode.value)}${query}`,
  );
  if (seq !== detailSeq) return;
  if (res.ok) {
    detail.value = res.data;
    const hasCurve = (res.data.latest_metrics?.term_structure?.curve?.length ?? 0) >= 2;
    const hasSpread = (res.data.latest_metrics?.spread?.series?.length ?? 0) >= 2;
    if (!hasCurve && hasSpread) rightChartTab.value = "spread";
    else rightChartTab.value = "curve";
  } else {
    detailError.value = res.message;
    detail.value = null;
  }
  detailLoading.value = false;
}

function syncUrlQuery(): void {
  const next: Record<string, string> = {};
  if (activeCode.value) next.code = activeCode.value;
  if (pickedDate.value) next.date = pickedDate.value;
  if ((route.query.code ?? "") === (next.code ?? "") && (route.query.date ?? "") === (next.date ?? "")) return;
  void router.replace({ query: next });
}

function selectTopic(code: string): void {
  if (activeCode.value === code) return;
  activeCode.value = code;
  selectedSymbolCode.value = null;
  selectedLegacyRow.value = null;
  syncUrlQuery();
  void fetchDetail();
}

function changeDate(value: string): void {
  pickedDate.value = value;
  selectedSymbolCode.value = null;
  selectedLegacyRow.value = null;
  syncUrlQuery();
  void fetchList().then(() => fetchDetail());
}

function resetToLatest(): void {
  pickedDate.value = "";
  selectedSymbolCode.value = null;
  selectedLegacyRow.value = null;
  syncUrlQuery();
  void fetchList().then(() => fetchDetail());
}

async function refreshMetricsPanel(): Promise<void> {
  if (refreshingMetrics.value) return;
  refreshingMetrics.value = true;
  actionFeedback.value = null;
  const payload: Record<string, string> = {};
  if (pickedDate.value) payload.date = pickedDate.value;
  const res = await apiClient.post<{ run_id?: string; status?: string }>(
    "/api/workbench/topics/metrics/refresh",
    payload,
  );
  if (res.ok) {
    const runId = res.data.run_id ?? "";
    actionFeedback.value = {
      tone: "ok",
      text: `已提交零 Token 硬算面板刷新（运行 #${runId || "—"}），正在更新数据…`,
      runId,
    };
    // 短暂等待硬算完成并重新拉取
    await waitAndReload(runId, 8, 1200);
  } else {
    actionFeedback.value = { tone: "danger", text: `刷新失败：${res.message}` };
  }
  refreshingMetrics.value = false;
}

async function runCurrentCycle(): Promise<void> {
  if (!activeCode.value || runningTopic.value) return;
  runningTopic.value = true;
  actionFeedback.value = null;
  const payload: Record<string, string> = {};
  if (pickedDate.value) payload.date = pickedDate.value;
  const res = await apiClient.post<{ run_id?: string; status?: string; reused?: boolean }>(
    `/api/workbench/topics/${encodeURIComponent(activeCode.value)}/run`,
    payload,
  );
  if (res.ok) {
    const runId = res.data.run_id ?? "";
    actionFeedback.value = {
      tone: res.data.reused ? "warn" : "ok",
      text: res.data.reused
        ? `复用了已有运行 #${runId}，未重复发起模型调用。`
        : `已启动「${activeTopic.value?.name ?? activeCode.value}」周期研究（运行 #${runId}）。`,
      runId,
    };
    void fetchList().then(() => fetchDetail());
  } else {
    actionFeedback.value = { tone: "danger", text: `启动周期研究失败：${res.message}` };
  }
  runningTopic.value = false;
}

async function waitAndReload(runId: string, tries: number, intervalMs: number): Promise<void> {
  for (let i = 0; i < tries; i++) {
    await new Promise((r) => setTimeout(r, intervalMs));
    if (runId) {
      const statusRes = await apiClient.get<{ status?: string }>(`/api/job-runs/${encodeURIComponent(runId)}`);
      if (statusRes.ok && statusRes.data.status && !isRunActive(statusRes.data.status)) {
        break;
      }
    }
  }
  await fetchList();
  await fetchDetail();
}

function openRun(runId: string | number | null | undefined): void {
  if (!runId) return;
  openTaskRunDrawer({ runId, kind: "agent" });
}

function viewMarket(code: string, name: string): void {
  openMarketDrawer({ code, name: name || code, kind: code.endsWith(".TI") ? "index" : "stock" });
}

// ---------------------------------------------------------------------------
// 周期矩阵与联动双图
// ---------------------------------------------------------------------------

const currentMetrics = computed<CyclicalFullSnapshot | null>(() => detail.value?.latest_metrics ?? null);
const supplements = computed(() => detail.value?.current_industry?.items ?? currentMetrics.value?.industry_supplements ?? []);
const industryGaps = computed(() => detail.value?.current_industry?.gaps ?? currentMetrics.value?.industry_gaps ?? []);
const industryData = computed(() => [
  ...(currentMetrics.value?.industry_data ?? []),
  ...supplements.value.filter((row): row is IndustryReading => row.value != null),
]);
const industryEvents = computed(() => supplements.value.filter((row): row is IndustryEvent => row.value === null));
const industryNumber = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 4 });
const currentReport = computed<CyclicalReportSummary | null>(() => detail.value?.report ?? null);
const isCapacityMode = computed(() => (currentMetrics.value?.driver_mode ?? detail.value?.driver_mode ?? activeTopic.value?.driver_mode) === "capacity");

function rowPrimaryRet(row: TopicListRow): number | null {
  const m = row.latest_metrics;
  if (!m) return null;
  return m.driver_mode === "capacity" ? m.industry_ret_20d : (m.commodity_ret_20d ?? m.industry_ret_20d);
}

function rowSignalCount(row: TopicListRow): number {
  return Array.isArray(row.latest_metrics?.signals) ? row.latest_metrics!.signals.length : 0;
}

function rowHighSignal(row: TopicListRow): boolean {
  return Array.isArray(row.latest_metrics?.signals) && row.latest_metrics!.signals.some((s) => s.severity === "high");
}

function categoryName(code: string): string {
  return CYCLICAL_CATEGORY_LABEL[code] ?? code;
}

function spreadSummaryText(m: CyclicalMetricsSummary | null | undefined): string {
  if (!m) return "—";
  if (m.spread_value !== null && m.spread_value !== undefined) {
    return `${m.spread_value.toFixed(0)} · ${spreadTrendLabel(m.spread_trend)}`;
  }
  if (m.driver_mode === "capacity" && m.industry_ret_20d !== null && m.industry_ret_20d !== undefined) {
    return `行业 ${formatSignedPct(m.industry_ret_20d)}`;
  }
  return "—";
}

// 左图：近 60 日归一化走势
const trends = computed<TrendSeries[]>(() => detail.value?.trends ?? []);
const trendDates = computed(() => unionDates(trends.value));
const hasTrends = computed(() => trends.value.length > 0 && trendDates.value.length > 0);

const trendSeries = computed<LineSeries[]>(() => {
  const dates = trendDates.value;
  return trends.value.map((item, index) => ({
    key: item.code,
    label: item.name || item.code,
    values: normalizedPoints(dates, item.dates, item.close),
    toneClass: item.kind === "commodity" ? "series-d" : item.kind === "industry" ? "series-f" : seriesToneClass(index),
  }));
});

const trendLegend = computed(() => trends.value.map((item, index) => {
  const change = latestChangePct(item.close);
  return {
    key: item.code,
    label: item.name || item.code,
    code: item.code,
    kind: item.kind,
    toneClass: item.kind === "commodity" ? "series-d" : item.kind === "industry" ? "series-f" : seriesToneClass(index),
    changeText: signedArrow(change),
    tone: toneOf(change),
  };
}));

// 右图：期货期限结构曲线 / 盘面剪刀差历史
const curvePoints = computed<FuturesContractPoint[]>(() => currentMetrics.value?.term_structure?.curve ?? []);
const hasCurve = computed(() => curvePoints.value.length >= 2);
const spreadSeriesRaw = computed<SpreadPoint[]>(() => currentMetrics.value?.spread?.series ?? []);
const hasSpread = computed(() => spreadSeriesRaw.value.length >= 2);

const spreadChartSeries = computed<LineSeries[]>(() => [{
  key: "spread",
  label: currentMetrics.value?.spread?.label || "盘面剪刀差",
  values: spreadSeriesRaw.value.map((p) => p.value),
  toneClass: "series-a",
  emphasis: true,
}]);
const spreadChartDates = computed(() => spreadSeriesRaw.value.map((p) => p.date));

// 简易 SVG 期限结构曲线几何（价格折线 + 持仓柱）
const CURVE_W = 640;
const CURVE_H = 190;
const CURVE_PAD = { top: 18, right: 20, bottom: 30, left: 54 };

const curveGeometry = computed(() => {
  const pts = curvePoints.value;
  if (pts.length < 2) return null;
  const closes = pts.map((p) => p.close);
  const ois = pts.map((p) => p.open_interest || 0);
  let minP = Math.min(...closes);
  let maxP = Math.max(...closes);
  if (minP === maxP) {
    minP -= 1;
    maxP += 1;
  }
  const padP = (maxP - minP) * 0.14;
  minP -= padP;
  maxP += padP;
  const maxOI = Math.max(...ois, 1);

  const innerW = CURVE_W - CURVE_PAD.left - CURVE_PAD.right;
  const innerH = CURVE_H - CURVE_PAD.top - CURVE_PAD.bottom;
  const step = innerW / (pts.length - 1);

  const coords = pts.map((p, i) => {
    const x = CURVE_PAD.left + i * step;
    const y = CURVE_PAD.top + (1 - (p.close - minP) / (maxP - minP)) * innerH;
    const barH = (p.open_interest / maxOI) * (innerH * 0.38);
    return { ...p, x, y, barH, barY: CURVE_PAD.top + innerH - barH };
  });
  const path = coords.map((c, i) => `${i === 0 ? "M" : "L"}${c.x.toFixed(1)},${c.y.toFixed(1)}`).join(" ");
  const yTicks = [maxP, (maxP + minP) / 2, minP].map((v, i) => ({
    val: v.toFixed(v >= 1000 ? 0 : 1),
    y: CURVE_PAD.top + (i / 2) * innerH,
  }));
  return { coords, path, yTicks, barW: Math.max(8, Math.min(26, step * 0.48)) };
});

function formatMonthLabel(ym: string): string {
  return ym.length === 6 ? `${ym.slice(2, 4)}-${ym.slice(4, 6)}` : ym;
}

// ---------------------------------------------------------------------------
// 产业链分层标的与抽屉
// ---------------------------------------------------------------------------

interface CombinedSymbolRow {
  symbol_code: string;
  symbol_name: string;
  chain_role: string;
  anchor_type: string;
  anchor_note: string;
  tradable: boolean;
  metrics: CyclicalSymbolMetrics | null;
  verdict: CyclicalReportSummary["symbols"][number] | null;
}

const combinedSymbols = computed<CombinedSymbolRow[]>(() => {
  const byMetrics = new Map<string, CyclicalSymbolMetrics>();
  for (const m of currentMetrics.value?.symbols ?? []) byMetrics.set(m.symbol_code, m);
  const byReport = new Map<string, CyclicalReportSummary["symbols"][number]>();
  for (const v of currentReport.value?.symbols ?? []) byReport.set(v.symbol_code, v);
  const baseList = detail.value?.symbols ?? [];
  if (baseList.length > 0) {
    return baseList.map((s) => ({
      symbol_code: s.symbol_code,
      symbol_name: s.symbol_name,
      chain_role: s.chain_role || byReport.get(s.symbol_code)?.chain_role || byMetrics.get(s.symbol_code)?.chain_role || "integrated_leader",
      anchor_type: s.anchor_type,
      anchor_note: s.anchor_note,
      tradable: s.tradable,
      metrics: byMetrics.get(s.symbol_code) ?? null,
      verdict: byReport.get(s.symbol_code) ?? null,
    }));
  }
  return (currentMetrics.value?.symbols ?? []).map((m) => ({
    symbol_code: m.symbol_code,
    symbol_name: m.symbol_name,
    chain_role: m.chain_role,
    anchor_type: m.anchor_type,
    anchor_note: m.anchor_note,
    tradable: m.tradable,
    metrics: m,
    verdict: byReport.get(m.symbol_code) ?? null,
  }));
});

const ROLE_ORDER = ["upstream_resource", "integrated_leader", "cost_leader", "midstream_smelting", "wind_turbine", "wind_component"];

const groupedSymbols = computed(() => {
  const groups = new Map<string, CombinedSymbolRow[]>();
  for (const row of combinedSymbols.value) {
    const key = row.chain_role || "integrated_leader";
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key)!.push(row);
  }
  const keys = [...groups.keys()].sort((a, b) => {
    const ia = ROLE_ORDER.indexOf(a);
    const ib = ROLE_ORDER.indexOf(b);
    return (ia === -1 ? 99 : ia) - (ib === -1 ? 99 : ib);
  });
  return keys.map((key) => ({ key, label: chainRoleLabel(key), rows: groups.get(key)! }));
});

const watchCodeSet = computed(() => {
  const set = new Set<string>(detail.value?.watch_codes ?? []);
  for (const c of localWatchAdded.value) set.add(c);
  return set;
});

function isInWatch(code: string): boolean {
  return watchCodeSet.value.has(code);
}

async function addToWatch(row: CombinedSymbolRow): Promise<void> {
  if (addingWatchCode.value || isInWatch(row.symbol_code)) return;
  addingWatchCode.value = row.symbol_code;
  const noteParts = [`来自周期研究·${activeTopic.value?.name ?? activeCode.value}`];
  if (currentReport.value?.cycle_stage) noteParts.push(cycleStageLabel(currentReport.value.cycle_stage));
  if (row.verdict?.stance) noteParts.push(stanceLabel(row.verdict.stance));
  const res = await apiClient.post("/api/workbench/watch/items", {
    instrument_code: row.symbol_code,
    note: noteParts.join(" / "),
  });
  if (res.ok) {
    localWatchAdded.value = new Set([...localWatchAdded.value, row.symbol_code]);
    actionFeedback.value = { tone: "ok", text: `已将 ${row.symbol_name}（${row.symbol_code}）加入自选研究。` };
  } else {
    actionFeedback.value = { tone: "danger", text: `加入自选失败：${res.message}` };
  }
  addingWatchCode.value = "";
}

// 抽屉状态
const selectedSymbolCode = ref<string | null>(null);
const selectedLegacyRow = ref<VerdictRow | null>(null);

const drawerSymbol = computed<CombinedSymbolRow | null>(() => {
  if (!selectedSymbolCode.value) return null;
  return combinedSymbols.value.find((s) => s.symbol_code === selectedSymbolCode.value) ?? null;
});

const drawerOpen = computed(() => drawerSymbol.value !== null || selectedLegacyRow.value !== null);

function openSymbolDrawer(row: CombinedSymbolRow): void {
  selectedLegacyRow.value = null;
  selectedSymbolCode.value = row.symbol_code;
}

function openLegacyDrawer(row: VerdictRow): void {
  selectedSymbolCode.value = null;
  selectedLegacyRow.value = row;
}

function closeDrawer(): void {
  selectedSymbolCode.value = null;
  selectedLegacyRow.value = null;
}

function latestFin(m: CyclicalSymbolMetrics | null | undefined): CyclicalFinancialPoint | null {
  return m?.financials && m.financials.length > 0 ? m.financials[0]! : null;
}

function formatNum(v: number | null | undefined, digits = 2, suffix = ""): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  return `${v.toFixed(digits)}${suffix}`;
}

function formatAmountYi(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  if (Math.abs(v) >= 1e8) return `${(v / 1e8).toFixed(1)}亿`;
  if (Math.abs(v) >= 1e4) return `${(v / 1e4).toFixed(0)}万`;
  return v.toFixed(0);
}

// 历史旧版 verdicts 回退
const legacyVerdicts = computed<VerdictRow[]>(() => {
  if (currentReport.value) return [];
  const rows = detail.value?.verdicts ?? [];
  return [...rows].sort((a, b) => (b.recommend_score ?? -1) - (a.recommend_score ?? -1));
});

const reportDeltaBlocks = computed(() => markdownBlocks(currentReport.value?.weekly_delta_md));
const reportTransBlocks = computed(() => markdownBlocks(currentReport.value?.profit_transmission_md));
const reportSummaryBlocks = computed(() => markdownBlocks(currentReport.value?.summary_md));
const legacySummaryBlocks = computed(() => markdownBlocks(selectedLegacyRow.value?.summary_md));

onMounted(async () => {
  await fetchList();
  syncUrlQuery();
  await fetchDetail();
});
</script>

<template>
  <div class="cyc-page">
    <!-- 1. 顶部工具条 -->
    <header class="cyc-topbar">
      <div class="cyc-title-wrap">
        <h1 class="cyc-title">周期研究</h1>
        <span class="cyc-subtitle num">
          硬算截至 {{ metricsDate || "—" }} · {{ listData ? topics.length : "—" }} 个强周期 · 日频零 Token 硬算 + 周五深度档案
        </span>
      </div>
      <div class="cyc-topbar-actions">
        <UiDatePicker
          :model-value="pickedDate || metricsDate || todayStr"
          :max="todayStr"
          aria-label="选择周期研究日期"
          @update:model-value="changeDate"
        />
        <button v-if="pickedDate" type="button" class="cyc-btn" @click="resetToLatest">回到最新</button>
        <button
          type="button"
          class="cyc-btn"
          :disabled="refreshingMetrics"
          @click="refreshMetricsPanel"
        >
          {{ refreshingMetrics ? "刷新中…" : "刷新硬算面板" }}
        </button>
        <button
          type="button"
          class="cyc-btn is-primary"
          :disabled="!activeCode || runningTopic"
          @click="runCurrentCycle"
        >
          {{ runningTopic ? "提交中…" : "运行当前周期研究" }}
        </button>
      </div>
    </header>

    <!-- 操作回执 -->
    <div v-if="actionFeedback" class="cyc-feedback" :class="`tone-${actionFeedback.tone}`" role="status">
      <span>{{ actionFeedback.text }}</span>
      <button
        v-if="actionFeedback.runId"
        type="button"
        class="cyc-run-link num"
        @click="openRun(actionFeedback.runId)"
      >查看运行 #{{ actionFeedback.runId }}</button>
      <button type="button" class="cyc-link-dismiss" @click="actionFeedback = null">关闭</button>
    </div>

    <!-- 列表级错误 -->
    <div v-if="listError" class="cyc-error" role="alert">
      <span class="cyc-pill tone-danger">读取失败</span>
      <span>{{ listError }}</span>
      <button type="button" class="cyc-btn" @click="fetchList().then(() => fetchDetail())">重试</button>
    </div>

    <!-- 2. 跨周期全景矩阵 -->
    <section class="cyc-panel" aria-label="跨周期全景矩阵">
      <header class="cyc-panel-head">
        <div>
          <h2 class="cyc-panel-title">跨周期全景矩阵</h2>
          <p class="cyc-panel-sub">点击任意周期切换下方作战台；无期货品种以产能/资源驱动评估，不误报异常。</p>
        </div>
        <div class="cyc-filter-pills" role="tablist" aria-label="按分组筛选">
          <button
            type="button"
            role="tab"
            class="cyc-filter-pill"
            :class="{ active: categoryFilter === 'all' }"
            :aria-selected="categoryFilter === 'all'"
            @click="categoryFilter = 'all'"
          >全部 <span class="num">{{ categoryCounts.all }}</span></button>
          <button
            v-for="cat in CYCLICAL_CATEGORY_ORDER"
            :key="cat"
            type="button"
            role="tab"
            class="cyc-filter-pill"
            :class="{ active: categoryFilter === cat }"
            :aria-selected="categoryFilter === cat"
            @click="categoryFilter = cat"
          >{{ categoryName(cat) }} <span class="num">{{ categoryCounts[cat] ?? 0 }}</span></button>
        </div>
      </header>

      <div v-if="listLoading && topics.length === 0" class="cyc-skeleton-wrap">
        <div v-for="i in 5" :key="i" class="hs-skeleton is-line"></div>
      </div>

      <div v-else-if="filteredTopics.length === 0" class="cyc-empty">
        <p class="cyc-empty-title">暂无启用的周期主题</p>
        <p class="cyc-empty-desc">请确认后端种子已完成迁移，或点击「刷新硬算面板」后重试。</p>
      </div>

      <template v-else>
        <!-- 桌面紧凑表格 -->
        <div class="cyc-table-wrap cyc-desktop-only">
          <table class="cyc-table">
            <thead>
              <tr>
                <th>周期主题</th>
                <th>驱动模式</th>
                <th class="num">20 日涨跌</th>
                <th>期限结构</th>
                <th>剪刀差 / 相对强弱</th>
                <th>股商背离</th>
                <th>周期象限</th>
                <th class="num">异动</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="row in filteredTopics"
                :key="row.topic_code"
                class="cyc-matrix-row"
                :class="{ active: activeCode === row.topic_code }"
                tabindex="0"
                @click="selectTopic(row.topic_code)"
                @keydown.enter.prevent="selectTopic(row.topic_code)"
                @keydown.space.prevent="selectTopic(row.topic_code)"
              >
                <td>
                  <div class="cyc-topic-cell">
                    <span v-if="isRunActive(row.run_status)" class="cyc-dot" aria-label="任务执行中"></span>
                    <strong>{{ row.name }}</strong>
                    <span class="cyc-muted-tag">{{ categoryName(row.category) }}</span>
                  </div>
                </td>
                <td>
                  <span class="cyc-pill" :class="row.driver_mode === 'capacity' ? 'tone-neutral' : 'tone-accent'">
                    {{ driverModeLabel(row.driver_mode) }}
                  </span>
                </td>
                <td class="num" :class="`tone-${toneOf(rowPrimaryRet(row))}`">
                  {{ formatSignedPct(rowPrimaryRet(row)) }}
                </td>
                <td>
                  <span
                    class="cyc-pill"
                    :class="`tone-${termStructureTone(row.latest_metrics?.term_structure)}`"
                  >{{ termStructureLabel(row.latest_metrics?.term_structure) }}</span>
                </td>
                <td class="num cyc-secondary">{{ spreadSummaryText(row.latest_metrics) }}</td>
                <td>
                  <span
                    class="cyc-pill"
                    :class="`tone-${divergenceTone(row.latest_metrics?.divergence_state)}`"
                  >{{ divergenceLabel(row.latest_metrics?.divergence_state) }}</span>
                </td>
                <td>
                  <span
                    class="cyc-pill"
                    :class="`tone-${cycleStageTone(row.latest_report?.cycle_stage)}`"
                  >{{ cycleStageLabel(row.latest_report?.cycle_stage) }}</span>
                </td>
                <td class="num">
                  <span v-if="rowSignalCount(row) > 0" class="cyc-pill" :class="rowHighSignal(row) ? 'tone-danger' : 'tone-warn'">
                    {{ rowSignalCount(row) }} 条
                  </span>
                  <span v-else class="cyc-muted">—</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- 手机卡片列表 -->
        <div class="cyc-card-list cyc-mobile-only">
          <button
            v-for="row in filteredTopics"
            :key="row.topic_code"
            type="button"
            class="cyc-matrix-card"
            :class="{ active: activeCode === row.topic_code }"
            @click="selectTopic(row.topic_code)"
          >
            <div class="cyc-card-top">
              <div class="cyc-topic-cell">
                <span v-if="isRunActive(row.run_status)" class="cyc-dot"></span>
                <strong>{{ row.name }}</strong>
                <span class="cyc-muted-tag">{{ driverModeLabel(row.driver_mode) }}</span>
              </div>
              <span class="num" :class="`tone-${toneOf(rowPrimaryRet(row))}`">
                {{ formatSignedPct(rowPrimaryRet(row)) }}
              </span>
            </div>
            <div class="cyc-card-badges">
              <span class="cyc-pill" :class="`tone-${cycleStageTone(row.latest_report?.cycle_stage)}`">
                {{ cycleStageLabel(row.latest_report?.cycle_stage) }}
              </span>
              <span v-if="row.driver_mode !== 'capacity'" class="cyc-pill" :class="`tone-${termStructureTone(row.latest_metrics?.term_structure)}`">
                {{ termStructureLabel(row.latest_metrics?.term_structure) }}
              </span>
              <span v-if="row.latest_metrics?.divergence_state && row.latest_metrics.divergence_state !== 'aligned' && row.latest_metrics.divergence_state !== 'unknown'" class="cyc-pill" :class="`tone-${divergenceTone(row.latest_metrics?.divergence_state)}`">
                {{ divergenceLabel(row.latest_metrics?.divergence_state) }}
              </span>
              <span v-if="rowSignalCount(row) > 0" class="cyc-pill" :class="rowHighSignal(row) ? 'tone-danger' : 'tone-warn'">
                异动 {{ rowSignalCount(row) }}
              </span>
            </div>
          </button>
        </div>
      </template>
    </section>

    <!-- 3. 单周期作战台 -->
    <section v-if="activeTopic" class="cyc-desk" :aria-label="`${activeTopic.name} 周期作战台`">
      <div class="cyc-desk-head">
        <div>
          <h2 class="cyc-desk-title">
            {{ activeTopic.name }}
            <span class="cyc-pill" :class="isCapacityMode ? 'tone-neutral' : 'tone-accent'">
              {{ driverModeLabel(currentMetrics?.driver_mode ?? activeTopic.driver_mode) }}
            </span>
            <span v-if="currentReport" class="cyc-pill" :class="`tone-${cycleStageTone(currentReport.cycle_stage)}`">
              {{ cycleStageLabel(currentReport.cycle_stage) }}
            </span>
          </h2>
          <p class="cyc-panel-sub num">
            主行业 {{ detail?.industry_index_code || "—" }}
            <template v-if="(detail?.commodity_codes?.length ?? 0) > 0">
              · 关联主连 {{ detail?.commodity_codes?.join(" / ") }}
            </template>
            · 硬算截至 {{ currentMetrics?.trade_date || detail?.metrics_date || "—" }}
          </p>
        </div>
        <div class="cyc-desk-meta">
          <button
            v-if="detail?.run_id"
            type="button"
            class="cyc-run-link num"
            @click="openRun(detail.run_id)"
          >运行 #{{ detail.run_id }}（{{ runStatusLabel(detail.run_status) }}）</button>
        </div>
      </div>

      <!-- 异动信号提示条 -->
      <div v-if="(currentMetrics?.signals?.length ?? 0) > 0" class="cyc-signals">
        <span class="cyc-signals-title">本日异动信号</span>
        <span
          v-for="(sig, idx) in currentMetrics!.signals"
          :key="idx"
          class="cyc-pill"
          :class="sig.severity === 'high' ? 'tone-danger' : sig.severity === 'medium' ? 'tone-warn' : 'tone-neutral'"
          :title="sig.detail"
        >{{ sig.label }}</span>
      </div>

      <!-- 详情错误 -->
      <div v-if="detailError" class="cyc-error" role="alert">
        <span class="cyc-pill tone-danger">详情读取失败</span>
        <span>{{ detailError }}</span>
        <button type="button" class="cyc-btn" @click="fetchDetail">重试</button>
      </div>

      <!-- 3.1 联动双图 -->
      <div class="cyc-charts">
        <!-- 左图：归一化走势对比 -->
        <article class="cyc-panel">
          <header class="cyc-panel-head">
            <div>
              <h3 class="cyc-panel-title">商品 / 行业与标的归一化走势</h3>
              <p class="cyc-panel-sub num">近 60 个交易日 · 起点归一化 0% · 观察股商背离</p>
            </div>
          </header>
          <div v-if="detailLoading && !detail" class="hs-skeleton" style="height: 196px"></div>
          <template v-else-if="hasTrends">
            <TopicLineChart
              :series="trendSeries"
              :dates="trendDates"
              :format-tick="(v: number) => `${v.toFixed(1)}%`"
              :height="190"
              label="商品与标的归一化走势"
            />
            <ul class="cyc-legend">
              <li v-for="item in trendLegend" :key="item.key" class="cyc-legend-item">
                <span class="cyc-swatch" :class="item.toneClass"></span>
                <span>{{ item.label }}</span>
                <span class="cyc-code num">{{ item.code }}</span>
                <span class="cyc-muted-tag">{{ item.kind === "commodity" ? "商品" : item.kind === "industry" ? "行业" : "标的" }}</span>
                <span class="num" :class="`tone-${item.tone}`">{{ item.changeText }}</span>
              </li>
            </ul>
            <p v-if="currentMetrics?.spread?.disclaimer" class="cyc-note">
              剪刀差口径提示：{{ currentMetrics.spread.disclaimer }}
            </p>
          </template>
          <div v-else class="cyc-empty">
            <p class="cyc-empty-title">暂无可用归一化走势</p>
            <p class="cyc-empty-desc">点击顶部「刷新硬算面板」或检查本地行情覆盖。</p>
          </div>
        </article>

        <!-- 右图：自适应（futures: 期限结构/剪刀差；capacity: PB与毛利率/现金流对比） -->
        <article class="cyc-panel">
          <header class="cyc-panel-head">
            <div>
              <h3 class="cyc-panel-title">
                {{ isCapacityMode ? "估值 PB 与盈利出清对比" : (rightChartTab === "spread" ? "盘面利润剪刀差历史" : "期货期限结构曲线") }}
              </h3>
              <p class="cyc-panel-sub num">
                <template v-if="isCapacityMode">
                  产能/资源驱动周期（无国内期货主连，非数据异常）
                </template>
                <template v-else-if="rightChartTab === 'spread'">
                  {{ currentMetrics?.spread?.label || "盘面价差代理" }}
                  <span v-if="currentMetrics?.spread?.pct_rank !== null && currentMetrics?.spread?.pct_rank !== undefined">
                    · 分位 {{ currentMetrics.spread.pct_rank.toFixed(0) }}%
                  </span>
                </template>
                <template v-else>
                  {{ currentMetrics?.term_structure?.note || "在市合约近月 → 远月收盘与持仓" }}
                </template>
              </p>
            </div>
            <div v-if="!isCapacityMode && (hasCurve || hasSpread)" class="cyc-tabs">
              <button
                v-if="hasCurve"
                type="button"
                class="cyc-tab-btn"
                :class="{ active: rightChartTab === 'curve' }"
                @click="rightChartTab = 'curve'"
              >期限结构</button>
              <button
                v-if="hasSpread"
                type="button"
                class="cyc-tab-btn"
                :class="{ active: rightChartTab === 'spread' }"
                @click="rightChartTab = 'spread'"
              >剪刀差</button>
            </div>
          </header>

          <div v-if="detailLoading && !detail" class="hs-skeleton" style="height: 196px"></div>

          <!-- capacity 驱动：PB 窗口 + 近 4 期毛利率/ROE/OCF -->
          <template v-else-if="isCapacityMode">
            <div v-if="combinedSymbols.length" class="cyc-table-wrap">
              <table class="cyc-table is-compact">
                <thead>
                  <tr>
                    <th>标的</th>
                    <th class="num">PB</th>
                    <th class="num">窗口分位</th>
                    <th class="num">最新毛利率</th>
                    <th class="num">ROE</th>
                    <th class="num">经营现金流</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="row in combinedSymbols" :key="row.symbol_code">
                    <td>{{ row.symbol_name }}</td>
                    <td class="num">{{ formatNum(row.metrics?.valuation?.pb) }}</td>
                    <td class="num">
                      <template v-if="row.metrics?.valuation?.pb_pct_rank !== null && row.metrics?.valuation?.pb_pct_rank !== undefined">
                        {{ row.metrics.valuation.pb_pct_rank.toFixed(0) }}%
                        <span class="cyc-muted">({{ row.metrics.valuation.sample_count }}期)</span>
                      </template>
                      <template v-else>—</template>
                    </td>
                    <td class="num">{{ formatNum(latestFin(row.metrics)?.gross_margin, 1, "%") }}</td>
                    <td class="num">{{ formatNum(latestFin(row.metrics)?.roe, 1, "%") }}</td>
                    <td class="num">{{ formatAmountYi(latestFin(row.metrics)?.operating_cashflow) }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
            <div v-else class="cyc-empty">
              <p class="cyc-empty-title">暂无财务与估值硬算快照</p>
            </div>
          </template>

          <!-- futures 驱动：剪刀差折线 -->
          <template v-else-if="rightChartTab === 'spread' && hasSpread">
            <TopicLineChart
              :series="spreadChartSeries"
              :dates="spreadChartDates"
              :format-tick="(v: number) => v.toFixed(0)"
              :height="190"
              label="盘面利润剪刀差历史"
            />
            <p class="cyc-note">{{ currentMetrics?.spread?.disclaimer }}</p>
          </template>

          <!-- futures 驱动：期限结构 SVG 曲线 + 持仓柱 -->
          <template v-else-if="hasCurve && curveGeometry">
            <svg :viewBox="`0 0 ${CURVE_W} ${CURVE_H}`" class="cyc-curve-svg" role="img" aria-label="期货期限结构曲线">
              <g v-for="(tk, i) in curveGeometry.yTicks" :key="i">
                <line :x1="CURVE_PAD.left" :x2="CURVE_W - CURVE_PAD.right" :y1="tk.y" :y2="tk.y" class="cyc-grid-line" />
                <text :x="CURVE_PAD.left - 8" :y="tk.y + 4" text-anchor="end" class="cyc-axis-text num">{{ tk.val }}</text>
              </g>
              <g v-for="pt in curveGeometry.coords" :key="pt.code">
                <rect
                  :x="pt.x - curveGeometry.barW / 2"
                  :y="pt.barY"
                  :width="curveGeometry.barW"
                  :height="pt.barH"
                  rx="2"
                  class="cyc-oi-bar"
                />
                <text :x="pt.x" :y="CURVE_H - 10" text-anchor="middle" class="cyc-axis-text num">
                  {{ formatMonthLabel(pt.contract_month) }}
                </text>
              </g>
              <path :d="curveGeometry.path" fill="none" class="cyc-curve-path" />
              <circle
                v-for="pt in curveGeometry.coords"
                :key="`dot-${pt.code}`"
                :cx="pt.x"
                :cy="pt.y"
                r="3.5"
                class="cyc-curve-dot"
              >
                <title>{{ pt.code }} 收盘 {{ pt.close }} · 持仓 {{ pt.open_interest }}</title>
              </circle>
            </svg>
            <div class="cyc-curve-foot num">
              <span class="cyc-pill" :class="`tone-${termStructureTone(currentMetrics?.term_structure?.structure)}`">
                {{ termStructureLabel(currentMetrics?.term_structure?.structure) }}
              </span>
              <span v-if="currentMetrics?.term_structure?.near_code">
                近月 {{ currentMetrics.term_structure.near_code }} ({{ formatPrice(currentMetrics.term_structure.near_close) }})
              </span>
              <span v-if="currentMetrics?.term_structure?.far_code">
                远月 {{ currentMetrics.term_structure.far_code }} ({{ formatPrice(currentMetrics.term_structure.far_close) }})
              </span>
              <span v-if="currentMetrics?.term_structure?.roll_yield_annual !== null && currentMetrics?.term_structure?.roll_yield_annual !== undefined">
                年化展期 {{ formatSignedPct(currentMetrics.term_structure.roll_yield_annual) }}
              </span>
            </div>
          </template>

          <div v-else class="cyc-empty">
            <p class="cyc-empty-title">暂无期货期限结构曲线</p>
            <p class="cyc-empty-desc">在市合约不足两个有效到期月，或尚未执行硬算刷新。</p>
          </div>
        </article>
      </div>

      <article v-if="!detailError" class="cyc-panel" aria-label="产业数据">
        <header class="cyc-panel-head">
          <div>
            <h3 class="cyc-panel-title">产业数据</h3>
            <p v-if="detail?.current_industry" class="cyc-panel-sub num">
              补采截至 {{ detail.current_industry.as_of }} · 研究按档案当日取数
            </p>
          </div>
          <div v-if="!pickedDate" class="cyc-desk-meta">
            <RouterLink class="cyc-run-link" to="/tasks?code=data_industry">采集任务</RouterLink>
            <RouterLink class="cyc-run-link" to="/tasks?code=workbench_industry_search">智能补采</RouterLink>
          </div>
        </header>
        <div v-if="detailLoading" class="hs-skeleton is-line" aria-label="正在读取产业数据"></div>
        <p v-else-if="!industryData.length" class="cyc-panel-sub">
          {{ pickedDate ? "该期面板暂无产业数据" : "暂无产业数据，请运行采集任务后刷新硬算面板。" }}
        </p>
        <div v-else class="industry-list">
          <div v-for="item in industryData" :key="item.source + item.indicator" class="industry-row">
            <div>
              <strong>{{ item.indicator }}</strong>
              <span v-if="item.stale" class="cyc-pill tone-warn">已过期</span>
              <div class="cyc-panel-sub num">{{ item.period }}</div>
            </div>
            <div class="industry-value num">
              {{ industryNumber.format(item.value) }} {{ item.unit }}
              <div v-if="item.change_pct != null" class="cyc-panel-sub">
                {{ item.change_label }}
                <span :class="`tone-${toneOf(item.change_pct)}`">{{ formatSignedPct(item.change_pct) }}</span>
              </div>
            </div>
            <div class="industry-origin">
              <a :href="item.source_url" rel="noopener noreferrer" target="_blank">{{ item.source }}</a>
              <span v-if="item.sources">{{ item.sources > 1 ? item.sources + " 家报道一致" : "单一报道" }}</span>
              <span class="num">{{ item.published_on }} 发布</span>
            </div>
            <details v-if="item.excerpt" class="industry-evidence">
              <summary>查看原文摘录</summary>
              {{ item.excerpt }}
            </details>
          </div>
        </div>
        <template v-if="!detailLoading">
          <div v-if="industryEvents.length" class="industry-events">
            <h4 class="cyc-panel-title">产业动态</h4>
            <div v-for="event in industryEvents" :key="event.source_url" class="industry-event">
              <div class="industry-origin">
                <a :href="event.source_url" target="_blank" rel="noopener noreferrer">{{ event.source }}</a>
                <span class="num">{{ event.published_on }} 发布</span>
              </div>
              {{ event.excerpt }}
            </div>
          </div>
          <p v-if="industryGaps.length" class="cyc-panel-sub">
            待核 · {{ industryGaps.join("、") }}
          </p>
        </template>
      </article>

      <!-- 3.2 行业周期档案卡 -->
      <article class="cyc-panel" aria-label="行业周期档案">
        <header class="cyc-panel-head">
          <div>
            <h3 class="cyc-panel-title">行业周期档案</h3>
            <p v-if="currentReport" class="cyc-panel-sub num">
              {{ triggerKindLabel(currentReport.trigger_kind) }} · 档案日 {{ currentReport.trade_date }} · 修订 v{{ currentReport.revision_no }}
            </p>
            <p v-else class="cyc-panel-sub">每周五 19:30 自动更新，也可点击右上角「运行当前周期研究」立即生成。</p>
          </div>
          <div class="cyc-desk-meta">
            <span v-if="currentReport" class="cyc-pill" :class="`tone-${cycleStageTone(currentReport.cycle_stage)}`">
              {{ cycleStageLabel(currentReport.cycle_stage) }}
            </span>
            <button
              v-if="currentReport?.run_id"
              type="button"
              class="cyc-run-link num"
              @click="openRun(currentReport.run_id)"
            >运行 #{{ currentReport.run_id }}</button>
          </div>
        </header>

        <!-- 历史日期快捷切换 -->
        <div v-if="(detail?.history_reports?.length ?? 0) > 1" class="cyc-history-chips">
          <span class="cyc-muted-tag">历史档案：</span>
          <button
            v-for="h in detail!.history_reports"
            :key="`${h.trade_date}-${h.revision_no}`"
            type="button"
            class="cyc-chip num"
            :class="{ active: currentReport?.trade_date === h.trade_date }"
            @click="changeDate(h.trade_date)"
          >
            {{ h.trade_date }} · {{ cycleStageLabel(h.cycle_stage) }}
          </button>
        </div>

        <template v-if="currentReport">
          <div class="cyc-archive-grid">
            <div class="cyc-archive-box">
              <h4 class="cyc-mini-title">本周边际变化</h4>
              <p v-for="(blk, i) in reportDeltaBlocks" :key="i" class="cyc-body-text">{{ blk.text }}</p>
            </div>
            <div class="cyc-archive-box">
              <h4 class="cyc-mini-title">产业链利润分配拆解</h4>
              <p v-for="(blk, i) in reportTransBlocks" :key="i" class="cyc-body-text">{{ blk.text }}</p>
            </div>
            <div class="cyc-archive-box">
              <h4 class="cyc-mini-title">核心假设</h4>
              <p class="cyc-body-text">{{ currentReport.core_hypothesis }}</p>
            </div>
            <div class="cyc-archive-box">
              <h4 class="cyc-mini-title">反证与证伪触发点</h4>
              <p class="cyc-body-text">{{ currentReport.counter_evidence }}</p>
              <ul v-if="(currentReport.falsification_triggers?.length ?? 0) > 0" class="cyc-bullets">
                <li v-for="(t, i) in currentReport.falsification_triggers" :key="i">{{ t }}</li>
              </ul>
            </div>
          </div>

          <div class="cyc-handoff-bar" :class="{ active: currentReport.value_handoff?.recommended }">
            <span class="cyc-pill" :class="currentReport.value_handoff?.recommended ? 'tone-ok' : 'tone-muted'">
              {{ currentReport.value_handoff?.recommended ? "推荐推送价值研究" : "暂不推送价值研究" }}
            </span>
            <span class="cyc-body-text">{{ currentReport.value_handoff?.reason || "—" }}</span>
            <span
              v-for="pc in (currentReport.value_handoff?.priority_codes ?? [])"
              :key="pc"
              class="cyc-code-pill num"
            >{{ pc }}</span>
          </div>

          <div v-if="(currentReport.data_gaps?.length ?? 0) > 0" class="cyc-gaps">
            <h4 class="cyc-mini-title">数据缺口</h4>
            <ul class="cyc-bullets">
              <li v-for="(g, i) in currentReport.data_gaps" :key="i">{{ g }}</li>
            </ul>
          </div>

          <details v-if="reportSummaryBlocks.length" class="cyc-details">
            <summary>展开周期档案摘要全文</summary>
            <div class="cyc-details-body">
              <p v-for="(blk, i) in reportSummaryBlocks" :key="i" class="cyc-body-text">{{ blk.text }}</p>
            </div>
          </details>
        </template>

        <div v-else class="cyc-empty">
          <p class="cyc-empty-title">暂无新版行业周期档案</p>
          <p class="cyc-empty-desc">硬算面板已可直接查看；点击「运行当前周期研究」可立即生成行业象限、利润传导与全标的评估。</p>
        </div>
      </article>

      <!-- 3.3 产业链分层标的区 -->
      <article class="cyc-panel" aria-label="产业链分层标的">
        <header class="cyc-panel-head">
          <div>
            <h3 class="cyc-panel-title">产业链分层标的</h3>
            <p class="cyc-panel-sub">点行展开三层详情抽屉（周期定性 → 估值财务 → 价位风控），支持一键加入自选研究。</p>
          </div>
        </header>

        <div v-if="groupedSymbols.length === 0" class="cyc-empty">
          <p class="cyc-empty-title">暂无映射标的</p>
        </div>

        <div v-for="group in groupedSymbols" :key="group.key" class="cyc-role-group">
          <div class="cyc-role-head">
            <span class="cyc-role-title">{{ group.label }}</span>
            <span class="cyc-muted num">{{ group.rows.length }} 只</span>
          </div>
          <div class="cyc-table-wrap">
            <table class="cyc-table">
              <thead>
                <tr>
                  <th>标的</th>
                  <th class="num">现价</th>
                  <th class="num">20 日涨跌</th>
                  <th class="num">PB（窗口）</th>
                  <th class="num">毛利率 / ROE</th>
                  <th>股商背离</th>
                  <th>周期定性</th>
                  <th class="num">推荐度</th>
                  <th>盈亏比摘要</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="row in group.rows"
                  :key="row.symbol_code"
                  class="cyc-sym-row"
                  tabindex="0"
                  @click="openSymbolDrawer(row)"
                  @keydown.enter.prevent="openSymbolDrawer(row)"
                >
                  <td>
                    <div class="cyc-sym-cell">
                      <strong>{{ row.symbol_name }}</strong>
                      <span class="cyc-code num">{{ row.symbol_code }}</span>
                      <span class="cyc-muted-tag">{{ anchorLabel(row.anchor_type) }}</span>
                      <span v-if="isInWatch(row.symbol_code)" class="cyc-pill tone-ok">已在自选</span>
                    </div>
                  </td>
                  <td class="num">{{ row.metrics?.close ? formatPrice(row.metrics.close) : "—" }}</td>
                  <td class="num" :class="`tone-${toneOf(row.metrics?.ret_20d)}`">
                    {{ formatSignedPct(row.metrics?.ret_20d) }}
                  </td>
                  <td class="num">
                    <template v-if="row.metrics?.valuation?.pb !== null && row.metrics?.valuation?.pb !== undefined">
                      {{ row.metrics.valuation.pb.toFixed(2) }}
                      <span v-if="row.metrics.valuation.pb_pct_rank !== null" class="cyc-muted">
                        ({{ row.metrics.valuation.pb_pct_rank.toFixed(0) }}%)
                      </span>
                    </template>
                    <template v-else>—</template>
                  </td>
                  <td class="num cyc-secondary">
                    {{ formatNum(latestFin(row.metrics)?.gross_margin, 1, "%") }} /
                    {{ formatNum(latestFin(row.metrics)?.roe, 1, "%") }}
                  </td>
                  <td>
                    <span class="cyc-pill" :class="`tone-${divergenceTone(row.metrics?.divergence?.state)}`">
                      {{ divergenceLabel(row.metrics?.divergence?.state) }}
                    </span>
                  </td>
                  <td>
                    <span class="cyc-pill" :class="`tone-${stanceTone(row.verdict?.stance)}`">
                      {{ stanceLabel(row.verdict?.stance) }}
                    </span>
                  </td>
                  <td class="num">
                    {{ row.verdict?.recommend_score !== undefined ? formatScore(row.verdict.recommend_score) : "—" }}
                  </td>
                  <td class="cyc-rr-cell">{{ row.metrics?.rr_summary || "—" }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </article>

      <!-- 3.4 历史旧版结论只读回退 -->
      <article v-if="legacyVerdicts.length > 0" class="cyc-panel" aria-label="历史旧版结论">
        <header class="cyc-panel-head">
          <div>
            <h3 class="cyc-panel-title">历史旧版结论（只读回看）</h3>
            <p class="cyc-panel-sub">所选日期仅留存升级前的旧版主题研究记录，以下原样只读呈现，不补写新字段。</p>
          </div>
        </header>
        <div class="cyc-table-wrap">
          <table class="cyc-table">
            <thead>
              <tr>
                <th>标的</th>
                <th class="num">收盘价</th>
                <th>均线位置</th>
                <th class="num">旧版推荐度</th>
                <th>旧版结论</th>
                <th>盈亏比摘要</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="row in legacyVerdicts"
                :key="`${row.topic_code}-${row.symbol_code}`"
                class="cyc-sym-row"
                @click="openLegacyDrawer(row)"
              >
                <td>
                  <strong>{{ row.symbol_name }}</strong>
                  <span class="cyc-code num">{{ row.symbol_code }}</span>
                </td>
                <td class="num">{{ formatPrice(row.close_price) }}</td>
                <td>{{ row.ma_position || "—" }}</td>
                <td class="num">{{ formatScore(row.recommend_score) }}</td>
                <td><span class="cyc-pill" :class="`tone-${verdictTone(row.verdict)}`">{{ verdictLabel(row.verdict) }}</span></td>
                <td class="cyc-rr-cell">{{ row.rr_summary || "—" }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </article>
    </section>

    <!-- 4. 右侧分层详情抽屉 -->
    <SideDrawer
      v-if="drawerOpen"
      :title="drawerSymbol ? `${drawerSymbol.symbol_name} · ${drawerSymbol.symbol_code}` : (selectedLegacyRow ? `${selectedLegacyRow.symbol_name} · 旧版回看` : '')"
      @close="closeDrawer"
    >
      <template v-if="drawerSymbol">
        <!-- 第 1 层：结论与周期定性 -->
        <section class="cyc-drawer-sec">
          <h4 class="cyc-drawer-title">结论与周期定性</h4>
          <div class="cyc-drawer-badges">
            <span class="cyc-pill tone-neutral">{{ chainRoleLabel(drawerSymbol.chain_role) }}</span>
            <span class="cyc-pill tone-neutral">{{ anchorLabel(drawerSymbol.anchor_type) }}</span>
            <span v-if="drawerSymbol.verdict" class="cyc-pill" :class="`tone-${stanceTone(drawerSymbol.verdict.stance)}`">
              {{ stanceLabel(drawerSymbol.verdict.stance) }} · {{ drawerSymbol.verdict.recommend_score }}
            </span>
          </div>
          <p class="cyc-body-text">{{ drawerSymbol.anchor_note }}</p>
          <div v-if="drawerSymbol.verdict" class="cyc-drawer-kv">
            <p><strong>估值评价：</strong>{{ drawerSymbol.verdict.valuation_note }}</p>
            <p v-if="drawerSymbol.verdict.cost_edge"><strong>成本优势：</strong>{{ drawerSymbol.verdict.cost_edge }}</p>
            <p><strong>价格结构：</strong>{{ drawerSymbol.verdict.price_note }}</p>
            <p v-if="drawerSymbol.verdict.entry_trigger"><strong>观察触发：</strong>{{ drawerSymbol.verdict.entry_trigger }}</p>
            <p><strong>风险提示：</strong>{{ drawerSymbol.verdict.risk_note }}</p>
          </div>
        </section>

        <!-- 第 2 层：估值 / 成本 / 财务快照 -->
        <section class="cyc-drawer-sec">
          <h4 class="cyc-drawer-title">估值与财务快照</h4>
          <div class="cyc-kv-grid num">
            <div><span class="cyc-kv-label">PB</span><strong>{{ formatNum(drawerSymbol.metrics?.valuation?.pb) }}</strong></div>
            <div><span class="cyc-kv-label">PB 窗口分位</span><strong>{{ drawerSymbol.metrics?.valuation?.pb_pct_rank !== null && drawerSymbol.metrics?.valuation?.pb_pct_rank !== undefined ? `${drawerSymbol.metrics.valuation.pb_pct_rank.toFixed(0)}%` : "—" }}</strong></div>
            <div><span class="cyc-kv-label">PE TTM</span><strong>{{ formatNum(drawerSymbol.metrics?.valuation?.pe_ttm) }}</strong></div>
            <div><span class="cyc-kv-label">股息率</span><strong>{{ formatNum(drawerSymbol.metrics?.valuation?.dividend_yield, 2, "%") }}</strong></div>
          </div>
          <p v-if="drawerSymbol.metrics?.valuation?.sample_count" class="cyc-note num">
            估值窗口：{{ drawerSymbol.metrics.valuation.window_start }} 至 {{ drawerSymbol.metrics.valuation.window_end }}（{{ drawerSymbol.metrics.valuation.sample_count }} 期）
          </p>
          <div v-if="(drawerSymbol.metrics?.financials?.length ?? 0) > 0" class="cyc-table-wrap">
            <table class="cyc-table is-compact">
              <thead>
                <tr>
                  <th>报告期</th>
                  <th class="num">毛利率</th>
                  <th class="num">ROE</th>
                  <th class="num">负债率</th>
                  <th class="num">经营现金流</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="fp in drawerSymbol.metrics!.financials" :key="fp.report_period">
                  <td class="num">{{ fp.report_period }}</td>
                  <td class="num">{{ formatNum(fp.gross_margin, 1, "%") }}</td>
                  <td class="num">{{ formatNum(fp.roe, 1, "%") }}</td>
                  <td class="num">{{ formatNum(fp.debt_ratio, 1, "%") }}</td>
                  <td class="num">{{ formatAmountYi(fp.operating_cashflow) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </section>

        <!-- 第 3 层：价位风控与数据缺口 -->
        <section class="cyc-drawer-sec">
          <h4 class="cyc-drawer-title">价位风控与数据缺口</h4>
          <p class="cyc-body-text num">
            最新收盘 {{ formatPrice(drawerSymbol.metrics?.close) }} · 均线 {{ drawerSymbol.metrics?.ma_position || "—" }} ·
            股商 {{ divergenceLabel(drawerSymbol.metrics?.divergence?.state) }}
          </p>
          <p class="cyc-body-text">{{ drawerSymbol.metrics?.rr_summary || "—" }}</p>
          <ul v-if="(drawerSymbol.metrics?.data_gaps?.length ?? 0) > 0" class="cyc-bullets">
            <li v-for="(g, i) in drawerSymbol.metrics!.data_gaps" :key="i">{{ g }}</li>
          </ul>
        </section>

        <footer class="cyc-drawer-foot">
          <button
            type="button"
            class="cyc-btn"
            @click="viewMarket(drawerSymbol.symbol_code, drawerSymbol.symbol_name)"
          >查看行情</button>
          <router-link v-if="isInWatch(drawerSymbol.symbol_code)" to="/watch" class="cyc-btn is-ok">
            已在自选 · 前往查看
          </router-link>
          <button
            v-else
            type="button"
            class="cyc-btn is-primary"
            :disabled="addingWatchCode === drawerSymbol.symbol_code"
            @click="addToWatch(drawerSymbol)"
          >
            {{ addingWatchCode === drawerSymbol.symbol_code ? "加入中…" : "加入自选研究" }}
          </button>
        </footer>
      </template>

      <template v-else-if="selectedLegacyRow">
        <section class="cyc-drawer-sec">
          <h4 class="cyc-drawer-title">旧版结论摘要（只读）</h4>
          <p class="cyc-note num">交易日 {{ selectedLegacyRow.trade_date }} · 推荐度 {{ formatScore(selectedLegacyRow.recommend_score) }}</p>
          <p v-for="(blk, i) in legacySummaryBlocks" :key="i" class="cyc-body-text">{{ blk.text }}</p>
        </section>
        <footer class="cyc-drawer-foot">
          <button type="button" class="cyc-btn" @click="viewMarket(selectedLegacyRow.symbol_code, selectedLegacyRow.symbol_name)">查看行情</button>
          <button v-if="selectedLegacyRow.run_id" type="button" class="cyc-btn" @click="openRun(selectedLegacyRow.run_id)">
            运行 #{{ selectedLegacyRow.run_id }}
          </button>
        </footer>
      </template>
    </SideDrawer>
  </div>
</template>

<style scoped>
.cyc-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding: 4px 0 32px;
  max-width: 100%;
  overflow-x: clip;
}

.cyc-topbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 12px 16px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
}

.cyc-title-wrap {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.cyc-title {
  margin: 0;
  font-size: 18px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.cyc-subtitle {
  font-size: 12px;
  color: var(--hs-text-muted);
}

.cyc-topbar-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.cyc-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  padding: 6px 12px;
  font-size: 12px;
  line-height: 1.4;
  color: var(--hs-text-primary);
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  cursor: pointer;
  text-decoration: none;
  transition: border-color var(--hs-dur-fast) var(--hs-ease-out), background var(--hs-dur-fast) var(--hs-ease-out);
}

.cyc-btn:hover:not(:disabled) {
  border-color: var(--hs-border-strong);
  background: var(--hs-bg-surface-hover);
}

.cyc-btn:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

.cyc-btn.is-primary {
  background: var(--hs-accent);
  color: var(--hs-on-accent);
  border-color: var(--hs-accent);
}

.cyc-btn.is-ok {
  background: var(--hs-ok-soft);
  color: var(--hs-status-ok);
  border-color: var(--hs-status-ok);
}

.cyc-feedback,
.cyc-error {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  padding: 10px 14px;
  font-size: 13px;
  border-radius: var(--hs-radius-inset);
  border: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-surface);
}

.cyc-feedback.tone-ok { border-color: var(--hs-status-ok); background: var(--hs-ok-soft); color: var(--hs-text-primary); }
.cyc-feedback.tone-warn { border-color: var(--hs-status-warn); background: var(--hs-warn-soft); color: var(--hs-text-primary); }
.cyc-feedback.tone-danger,
.cyc-error { border-color: var(--hs-status-danger); background: var(--hs-danger-soft); color: var(--hs-text-primary); }

.cyc-link-dismiss {
  margin-left: auto;
  background: none;
  border: none;
  color: var(--hs-text-muted);
  cursor: pointer;
  font-size: 12px;
}

.cyc-panel {
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}

.cyc-panel-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 10px;
}

.cyc-panel-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.cyc-panel-sub {
  margin: 2px 0 0;
  font-size: 12px;
  color: var(--hs-text-muted);
}

.cyc-filter-pills,
.cyc-tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.cyc-filter-pill,
.cyc-tab-btn,
.cyc-chip {
  padding: 4px 10px;
  font-size: 12px;
  color: var(--hs-text-secondary);
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: 999px;
  cursor: pointer;
}

.cyc-filter-pill.active,
.cyc-tab-btn.active,
.cyc-chip.active {
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
  border-color: var(--hs-accent-border);
  font-weight: 600;
}

.cyc-table-wrap {
  width: 100%;
  overflow-x: auto;
}

.cyc-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 12.5px;
}

.cyc-table th {
  text-align: left;
  padding: 8px 10px;
  font-weight: 500;
  color: var(--hs-text-muted);
  border-bottom: 1px solid var(--hs-border-subtle);
  white-space: nowrap;
}

.cyc-table td {
  padding: 9px 10px;
  color: var(--hs-text-primary);
  border-bottom: 1px solid var(--hs-border-subtle);
  vertical-align: middle;
}

.cyc-table.is-compact th,
.cyc-table.is-compact td {
  padding: 6px 8px;
  font-size: 12px;
}

.cyc-table th.num,
.cyc-table td.num {
  text-align: right;
  white-space: nowrap;
}

.cyc-matrix-row,
.cyc-sym-row {
  cursor: pointer;
  transition: background var(--hs-dur-fast) var(--hs-ease-out);
}

.cyc-matrix-row:hover,
.cyc-sym-row:hover {
  background: var(--hs-bg-surface-hover);
}

.cyc-matrix-row.active {
  background: var(--hs-accent-soft);
}

.cyc-topic-cell,
.cyc-sym-cell {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.cyc-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--hs-accent);
  animation: cyc-pulse 2.2s ease-in-out infinite;
}

@keyframes cyc-pulse {
  0%, 100% { opacity: 0.35; }
  50% { opacity: 1; }
}

.cyc-pill {
  display: inline-flex;
  align-items: center;
  padding: 2px 7px;
  font-size: 11px;
  font-weight: 500;
  border-radius: 999px;
  white-space: nowrap;
  border: 1px solid transparent;
}

.cyc-pill.tone-accent { background: var(--hs-accent-soft); color: var(--hs-accent-text); border-color: var(--hs-accent-border); }
.cyc-pill.tone-ok { background: var(--hs-ok-soft); color: var(--hs-status-ok); }
.cyc-pill.tone-warn { background: var(--hs-warn-soft); color: var(--hs-status-warn); }
.cyc-pill.tone-danger { background: var(--hs-danger-soft); color: var(--hs-status-danger); }
.cyc-pill.tone-strong { background: var(--hs-market-up-fill); color: var(--hs-market-up); }
.cyc-pill.tone-neutral { background: var(--hs-bg-inset); color: var(--hs-text-secondary); border-color: var(--hs-border-subtle); }
.cyc-pill.tone-muted { background: var(--hs-bg-inset); color: var(--hs-text-muted); }

.tone-up { color: var(--hs-market-up); }
.tone-down { color: var(--hs-market-down); }
.tone-flat { color: var(--hs-text-muted); }

.cyc-muted { color: var(--hs-text-muted); font-size: 11px; }
.cyc-secondary { color: var(--hs-text-secondary); }
.cyc-muted-tag { font-size: 11px; color: var(--hs-text-muted); }
.cyc-code { font-size: 11px; color: var(--hs-text-muted); }
.cyc-rr-cell { font-size: 12px; color: var(--hs-text-secondary); max-width: 240px; }

.cyc-run-link {
  background: var(--hs-accent-soft);
  color: var(--hs-accent-text);
  border: 1px solid var(--hs-accent-border);
  border-radius: 999px;
  padding: 2px 9px;
  font-size: 11.5px;
  cursor: pointer;
}

.cyc-desk {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.cyc-desk-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 0 2px;
}

.cyc-desk-title {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  color: var(--hs-text-primary);
}

.cyc-desk-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.cyc-signals {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 10px 14px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-panel);
}

.cyc-signals-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--hs-text-secondary);
}

.cyc-charts {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px;
}

.cyc-legend {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 8px 14px;
  font-size: 12px;
}

.cyc-legend-item {
  display: inline-flex;
  align-items: center;
  gap: 5px;
}

.cyc-swatch {
  width: 10px;
  height: 3px;
  border-radius: 2px;
  background: var(--hs-accent);
}
.cyc-swatch.series-a { background: var(--hs-accent); }
.cyc-swatch.series-b { background: var(--hs-market-up); }
.cyc-swatch.series-c { background: var(--hs-market-down); }
.cyc-swatch.series-d { background: var(--hs-status-warn); }
.cyc-swatch.series-e { background: var(--hs-text-primary); }
.cyc-swatch.series-f { background: var(--hs-text-secondary); }

.cyc-curve-svg {
  width: 100%;
  height: auto;
  display: block;
}

.cyc-grid-line { stroke: var(--hs-chart-grid); stroke-width: 1; }
.cyc-axis-text { fill: var(--hs-text-muted); font-size: 11px; }
.cyc-oi-bar { fill: var(--hs-accent-soft); }
.cyc-curve-path { stroke: var(--hs-accent); stroke-width: 2; }
.cyc-curve-dot { fill: var(--hs-accent); }

.cyc-curve-foot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  font-size: 12px;
  color: var(--hs-text-secondary);
}

.cyc-note {
  margin: 0;
  font-size: 11.5px;
  color: var(--hs-text-muted);
}

.cyc-history-chips {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.cyc-archive-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}

.cyc-archive-box {
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  padding: 10px 12px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cyc-mini-title {
  margin: 0;
  font-size: 12px;
  font-weight: 600;
  color: var(--hs-text-secondary);
}

.cyc-body-text {
  margin: 0;
  font-size: 13px;
  line-height: 1.55;
  color: var(--hs-text-primary);
}

.cyc-bullets {
  margin: 0;
  padding-left: 18px;
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--hs-text-secondary);
}

.cyc-handoff-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 10px 12px;
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
}

.cyc-handoff-bar.active {
  border-color: var(--hs-status-ok);
  background: var(--hs-ok-soft);
}

.cyc-code-pill {
  padding: 2px 7px;
  font-size: 11px;
  background: var(--hs-bg-surface);
  border: 1px solid var(--hs-border-subtle);
  border-radius: 4px;
  color: var(--hs-text-primary);
}

.cyc-gaps {
  padding: 8px 12px;
  border-radius: var(--hs-radius-inset);
  background: var(--hs-warn-soft);
  border: 1px solid var(--hs-status-warn);
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.cyc-details summary {
  font-size: 12px;
  color: var(--hs-text-secondary);
  cursor: pointer;
}

.cyc-details-body {
  margin-top: 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cyc-role-group {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cyc-role-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding-top: 4px;
}

.cyc-role-title {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--hs-text-secondary);
}

.cyc-empty {
  padding: 20px 12px;
  text-align: center;
  color: var(--hs-text-muted);
}

.cyc-empty-title {
  margin: 0 0 4px;
  font-size: 13px;
  color: var(--hs-text-secondary);
}

.cyc-empty-desc {
  margin: 0;
  font-size: 12px;
}

.cyc-skeleton-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.cyc-drawer-sec {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding-bottom: 14px;
  border-bottom: 1px solid var(--hs-border-subtle);
}

.cyc-drawer-title {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  color: var(--hs-text-primary);
}

.cyc-drawer-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.cyc-drawer-kv {
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
  line-height: 1.5;
}

.cyc-drawer-kv p {
  margin: 0;
}

.cyc-kv-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
}

.cyc-kv-grid > div {
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  padding: 8px 10px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.cyc-kv-label {
  font-size: 11px;
  color: var(--hs-text-muted);
}

.cyc-drawer-foot {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  padding-top: 12px;
}

.industry-list {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 390px), 1fr));
  column-gap: 28px;
}
.industry-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: 6px 12px;
  padding: 10px 0;
  font-size: 13px;
  border-top: 1px solid var(--hs-border-subtle);
}
.industry-value { text-align: right; }
.industry-origin {
  grid-column: 1 / -1;
  display: flex;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 4px;
  font-size: 11px;
  color: var(--hs-text-muted);
}
.industry-origin a { color: var(--hs-accent-text); }
.industry-evidence, .industry-event {
  grid-column: 1 / -1;
  color: var(--hs-text-secondary);
  font-size: 12px;
  line-height: 1.65;
  overflow-wrap: anywhere;
}
.industry-evidence summary { color: var(--hs-text-muted); cursor: pointer; }
.industry-events { display: grid; gap: 8px; }
.industry-event { padding-top: 8px; border-top: 1px solid var(--hs-border-subtle); }
.cyc-mobile-only { display: none; }
.cyc-desktop-only { display: block; }

@media (max-width: 900px) {
  .cyc-charts,
  .cyc-archive-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 768px) {
  .cyc-desktop-only { display: none; }
  .cyc-mobile-only { display: flex; flex-direction: column; gap: 8px; }
  .cyc-topbar { padding: 12px; }
  .cyc-panel { padding: 12px; }
}

.cyc-matrix-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  width: 100%;
  text-align: left;
  padding: 10px 12px;
  background: var(--hs-bg-inset);
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  cursor: pointer;
}

.cyc-matrix-card.active {
  border-color: var(--hs-accent);
  background: var(--hs-accent-soft);
}

.cyc-card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 13px;
}

.cyc-card-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

@media (prefers-reduced-motion: reduce) {
  .cyc-dot { animation: none; }
}
</style>
