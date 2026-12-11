<script setup lang="ts">
// 中央行情抽屉：点列表行打开，图表是首屏主内容，明细放到页签里。
// 只读：股票固定 stored_only=1，与列表同价基；期货按合约/主连取原始价格与结算持仓。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { RouterLink } from "vue-router";
import { apiClient } from "../api/client";
import MarketChart, { type ChartBar } from "./MarketChart.vue";
import { beijingTime, num, price, yi } from "../utils/format";
import { quoteUnitSuffix } from "../api/futures";

export interface DrawerTarget {
  code: string;
  name: string;
  kind: string;
}

interface BarsPayload {
  instrument: { code: string; name: string; kind: string };
  bars: Array<{
    bar_date: string;
    open: number;
    high: number;
    low: number;
    close: number;
    volume: number | null;
    volume_unit: string | null;
    turnover: number | null;
    ma5: number | null;
    ma10: number | null;
    ma20: number | null;
    ma60: number | null;
    dif: number | null;
    dea: number | null;
    macd_hist: number | null;
    adjustment: string | null;
    channel: string;
    fetched_at?: string | null;
  }>;
  data_source: string;
  indicators?: { requested: string[]; source: string; available: boolean; status: string };
}

interface FuturesBar {
  bar_date: string;
  open: string;
  high: string;
  low: string;
  close: string;
  volume: string | null;
  turnover: string | null;
  settlement: string | null;
  open_interest: string | null;
  channel: string;
  fetched_at: string;
}

/** `view=tab` 的日线投影（与独立期货页同一份）；旧响应没有这一项。 */
interface FuturesTabBar { bar_date: string; settlement: number | null; open_interest: number | null }

interface FuturesDetail {
  /** 旧响应按合约；`view=tab` 按所选合约，都带代码与名称。 */
  contract?: {
    commodity_code: string; contract_kind: string; price_unit: string | null; trade_unit: string | null;
    multiplier: string | number | null; exchange: string | null;
  } | null;
  /** 旧响应原样返回的日线（`view=tab` 时为可读空数组）。 */
  bars: FuturesBar[] | { items: FuturesTabBar[] };
  mapping: Array<{ underlying_code: string; roll_reason: string; trade_date: string; continuous_code: string; method_code: string; source: string | null }>;
  /** `view=tab` 的分区日线，与图同一区间。 */
  tab_bars?: FuturesTabBar[];
}

const props = defineProps<{ open: boolean; target: DrawerTarget | null }>();
const emit = defineEmits<{ close: [] }>();

const RANGES = [
  { key: "1M", label: "1月", days: 30 },
  { key: "3M", label: "3月", days: 92 },
  { key: "6M", label: "6月", days: 183 },
  { key: "1Y", label: "1年", days: 366 },
] as const;
type RangeKey = (typeof RANGES)[number]["key"];

const range = ref<RangeKey>("3M");
const showMacd = ref(true);
let requestId = 0;
const maVisible = ref<Record<string, boolean>>({ ma5: true, ma10: false, ma20: true, ma60: false });
const tab = ref<"chart" | "table">("chart");
const bars = ref<ChartBar[]>([]);
const turnoverByDate = ref(new Map<string, number | null>());
const loading = ref(false);
const error = ref<string | null>(null);
const adjustment = ref<string | null>(null);
const futuresDetail = ref<FuturesDetail | null>(null);
const dialogEl = ref<HTMLDivElement | null>(null);
const closeButton = ref<HTMLButtonElement | null>(null);
let previousFocus: HTMLElement | null = null;

const isFutures = computed(() => props.target?.kind === "futures");
const macdAvailable = computed(() =>
  !isFutures.value && bars.value.some((bar) => bar.dif !== null || bar.dea !== null || bar.macd_hist !== null),
);
const meta = ref<{ channel: string; fetched_at: string | null }>({ channel: "", fetched_at: null });
/** 服务端是否真的读了本地指标表：旧进程会忽略 include，只是把指标列留空。 */
const indicatorSource = ref<string | null>(null);
const maAvailable = computed(() => bars.value.some((bar) => bar.ma5 !== null));
const volumeUnit = computed(() => (isFutures.value ? "手" : "股"));
const priceUnit = computed(() => "元");
/** 抽屉里的报价单位只显示元数据里已知的值，缺了就说未记录，不写死「元」。 */
const futuresQuoteUnit = computed(() => futuresDetail.value?.contract?.price_unit ?? "报价单位未记录");
/** 图表上的报价单位后缀同样取自所选合约的元数据（如 /吨、/克）；没有元数据就空着，不写死「元」。 */
const futuresPriceUnit = computed(() => (isFutures.value ? quoteUnitSuffix(futuresDetail.value?.contract?.price_unit) : priceUnit.value));
/** 期货明细按报告日索引所选合约的结算与持仓（与图同一区间的 `view=tab` 投影）。 */
const futuresByDate = computed(() => new Map((futuresDetail.value?.tab_bars ?? []).map((item) => [item.bar_date, item])));

function todayBeijing(): string {
  return new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  }).format(new Date());
}

function shiftDays(date: string, days: number): string {
  const value = new Date(`${date}T00:00:00Z`);
  value.setUTCDate(value.getUTCDate() - days);
  return value.toISOString().slice(0, 10);
}

const ADJUST_LABEL: Record<string, string> = { forward: "前复权", back: "后复权", none: "不复权" };
/** 抽屉一次取满区间：1 年约 250 根交易日，不能被默认根数静默截断。 */
const DRAWER_DETAIL_LIMIT = 1000;

async function load(): Promise<void> {
  const target = props.target;
  if (!target) return;
  const token = ++requestId;
  loading.value = true;
  error.value = null;
  const end = todayBeijing();
  const start = shiftDays(end, RANGES.find((item) => item.key === range.value)!.days);
  if (target.kind === "futures") {
    // 明细与图取同一区间：结算、持仓和图上的每一根对得上，不再固定取最近 120 条。
    const [barsResult, detailResult] = await Promise.all([
      apiClient.get<BarsPayload>(
        `/api/market/bars?code=${encodeURIComponent(target.code)}&freq=futures_day&start=${start}&end=${end}&stored_only=1`,
      ),
      apiClient.get<FuturesDetail>(
        `/api/futures/${encodeURIComponent(target.code)}?view=tab&start=${start}&end=${end}&limit=${DRAWER_DETAIL_LIMIT}`,
      ),
    ]);
    if (token !== requestId) return;
    loading.value = false;
    if (!barsResult.ok) {
      error.value = `${barsResult.message}（${barsResult.code}）`;
      bars.value = [];
      return;
    }
    // 抽屉只按 `view=tab` 取期货详情：分区日线就是图上的同一区间
    futuresDetail.value = detailResult.ok
      ? { ...detailResult.data, tab_bars: (detailResult.data.bars as { items: FuturesTabBar[] }).items }
      : null;
    bars.value = barsResult.data.bars.map((bar) => ({
      date: bar.bar_date,
      open: bar.open,
      high: bar.high,
      low: bar.low,
      close: bar.close,
      volume: bar.volume,
      ma5: null,
      ma10: null,
      ma20: null,
      ma60: null,
      dif: null,
      dea: null,
      macd_hist: null,
    }));
    turnoverByDate.value = new Map(barsResult.data.bars.map((bar) => [bar.bar_date, bar.turnover]));
    adjustment.value = null;
    meta.value = { channel: barsResult.data.bars.at(-1)?.channel ?? "", fetched_at: barsResult.data.bars.at(-1)?.fetched_at ?? null };
    return;
  }
  const result = await apiClient.get<BarsPayload>(
    `/api/market/bars?code=${encodeURIComponent(target.code)}&freq=day&start=${start}&end=${end}&stored_only=1&include=ma,macd`,
  );
  if (token !== requestId) return;
  loading.value = false;
  if (!result.ok) {
    error.value = `${result.message}（${result.code}）`;
    bars.value = [];
    return;
  }
  bars.value = result.data.bars.map((bar) => ({
    date: bar.bar_date,
    open: bar.open,
    high: bar.high,
    low: bar.low,
    close: bar.close,
    volume: bar.volume,
    ma5: bar.ma5,
    ma10: bar.ma10,
    ma20: bar.ma20,
    ma60: bar.ma60,
    dif: bar.dif,
    dea: bar.dea,
    macd_hist: bar.macd_hist,
  }));
  turnoverByDate.value = new Map(result.data.bars.map((bar) => [bar.bar_date, bar.turnover]));
  adjustment.value = result.data.bars.at(-1)?.adjustment ?? null;
  meta.value = {
    channel: result.data.bars.at(-1)?.channel ?? "",
    fetched_at: result.data.bars.at(-1)?.fetched_at ?? null,
  };
  indicatorSource.value = result.data.indicators?.source ?? null;
}

const displayBars = computed(() => [...bars.value].reverse().slice(0, 40));

const latest = computed(() => bars.value.at(-1) ?? null);
const change = computed(() => {
  if (bars.value.length < 2) return null;
  const prev = bars.value.at(-2)!.close;
  return prev > 0 ? latest.value!.close / prev - 1 : null;
});

function toggleMa(key: string): void {
  maVisible.value = { ...maVisible.value, [key]: !maVisible.value[key] };
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === "Escape") {
    event.stopPropagation();
    emit("close");
    return;
  }
  if (event.key !== "Tab" || !dialogEl.value) return;
  const focusable = [...dialogEl.value.querySelectorAll<HTMLElement>(
    'button, [href], input, select, [tabindex]:not([tabindex="-1"])',
  )].filter(el => !el.matches(":disabled") && el.getClientRects().length);
  if (focusable.length === 0) return;
  const first = focusable[0]!;
  const last = focusable[focusable.length - 1]!;
  if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault();
    first.focus();
  } else if (event.shiftKey && document.activeElement === first) {
    event.preventDefault();
    last.focus();
  }
}

async function open(): Promise<void> {
  previousFocus = document.activeElement as HTMLElement | null;
  document.body.style.overflow = "hidden";
  document.addEventListener("keydown", onKeydown, true);
  await nextTick();
  closeButton.value?.focus();
  await load();
}

function close(): void {
  document.body.style.overflow = "";
  document.removeEventListener("keydown", onKeydown, true);
  previousFocus?.focus?.();
}

onMounted(() => {
  // 父组件在打开时才挂载本组件，因此挂载即视为打开。
  if (props.open) void open();
});

watch(
  () => props.open,
  (value) => {
    if (value) void open();
    else close();
  },
);
watch(() => props.target?.code, () => {
  bars.value = [];
  if (props.open) void load();
});
watch(range, () => {
  tab.value = "chart";
  if (props.open) void load();
});

onBeforeUnmount(() => close());
</script>

<template>
  <Teleport to="body">
    <div class="drawer-backdrop" @click.self="emit('close')">
      <div
        ref="dialogEl"
        class="drawer"
        role="dialog"
        aria-modal="true"
        :aria-label="`${target?.name ?? ''} 行情`"
      >
        <header class="drawer-head">
          <div class="drawer-title">
            <h2>{{ target?.name }}</h2>
            <code class="chip">{{ target?.code }}</code>
            <span v-if="latest" class="pill ok">最新 {{ latest.date }}</span>
            <span v-if="adjustment" class="pill">复权 {{ ADJUST_LABEL[adjustment] ?? adjustment }}</span>
          </div>
          <div class="drawer-actions">
            <RouterLink v-if="isFutures" class="btn ghost" data-testid="drawer-open-futures"
                        :to="{ path: '/futures', query: { code: target?.code ?? '' } }" @click="emit('close')">
              在期货页打开 →
            </RouterLink>
            <button ref="closeButton" class="btn ghost drawer-close" aria-label="关闭行情" @click="emit('close')">
              关闭
            </button>
          </div>
        </header>

        <div v-if="latest" class="drawer-quote">
          <span class="quote-price">{{ price(latest.close) }}</span>
          <span class="quote-change" :class="{down:change !== null && change < 0,up:change !== null && change > 0}">
            {{ change === null ? "缺前收" : `${change > 0 ? "+" : ""}${(change * 100).toFixed(2)}%` }}
          </span>
          <span class="quote-ohlc">开 {{ price(latest.open) }} · 高 {{ price(latest.high) }} · 低 {{ price(latest.low) }}</span>
          <span class="quote-meta">
            {{ meta.channel || "来源未知" }} · {{ adjustment ? (ADJUST_LABEL[adjustment] ?? adjustment) : (isFutures ? "原始价" : "价基未知") }}
            <template v-if="meta.fetched_at"> · 抓取 {{ beijingTime(meta.fetched_at) }}</template>
            <template v-if="isFutures"> · 报价单位 {{ futuresQuoteUnit }}</template>
          </span>
        </div>

        <div class="drawer-toolbar">
          <div class="segmented" role="group" aria-label="区间">
            <button
              v-for="item in RANGES"
              :key="item.key"
              class="seg"
              :class="{ active: range === item.key }"
              :aria-pressed="range === item.key"
              @click="range = item.key"
            >{{ item.label }}</button>
          </div>
          <div v-if="!isFutures" class="ma-toggles" role="group" aria-label="均线">
            <button
              v-for="def in [{ k: 'ma5', l: 'MA5' }, { k: 'ma10', l: 'MA10' }, { k: 'ma20', l: 'MA20' }, { k: 'ma60', l: 'MA60' }]"
              :key="def.k"
              class="chip-toggle"
              :class="{ active: maVisible[def.k] }"
              :aria-pressed="maVisible[def.k]"
              @click="toggleMa(def.k)"
            >{{ def.l }}</button>
          </div>
          <button
            v-if="macdAvailable"
            class="chip-toggle"
            :class="{ active: showMacd }"
            :aria-pressed="showMacd"
            @click="showMacd = !showMacd"
          >MACD</button>
          <div class="tabs-inline" role="tablist" aria-label="视图">
            <button class="seg" :class="{ active: tab === 'chart' }" role="tab" :aria-selected="tab === 'chart'" @click="tab = 'chart'">图表</button>
            <button class="seg" :class="{ active: tab === 'table' }" role="tab" :aria-selected="tab === 'table'" @click="tab = 'table'">明细</button>
          </div>
        </div>

        <div class="drawer-body">
          <div v-if="loading && bars.length === 0" class="empty-box">正在读取库内行情…</div>
          <div v-else-if="error" class="empty-box">
            {{ error }}
            <button class="btn ghost" style="margin-left: 8px" @click="load">重新读取</button>
          </div>
          <div v-else-if="bars.length === 0" class="empty-box">
            该区间没有本地已存日线；本弹窗只读已入库数据，不触发外部采集。
          </div>
          <template v-else>
            <div v-show="tab === 'chart'">
              <MarketChart
                :bars="bars"
                :ma-visible="maVisible"
                :show-macd="macdAvailable && showMacd"
                :price-unit="futuresPriceUnit"
                :volume-unit="volumeUnit"
                :height="420"
              />
              <p class="chart-note">
                <template v-if="isFutures">
                  期货日线 {{ bars.length }} 条；结算与持仓见「明细」（与图同一区间）。本地不提供期货均线与 MACD，缺失不补算。
                </template>
                <template v-else>
                  {{ bars.length }} 个交易日；均线{{ maAvailable ? (indicatorSource === "indicator_v2" ? "来自本地已存指标" : "取自行情表旧字段") : "本地无记录" }}，
                  MACD{{ macdAvailable ? "来自本地已存指标" : indicatorSource === "legacy_ma" ? "当前服务端未加载指标表（需重启服务）" : "本地无记录，未补算" }}。
                </template>
              </p>
            </div>

            <div v-show="tab === 'table'" class="drawer-table">
              <table class="table">
                <thead>
                  <tr v-if="!isFutures"><th>日期</th><th>开盘</th><th>最高</th><th>最低</th><th>收盘</th><th>成交额</th></tr>
                  <tr v-else><th>日期</th><th>开盘</th><th>最高</th><th>最低</th><th>收盘</th><th>结算</th><th>持仓量</th></tr>
                </thead>
                <tbody>
                  <tr v-if="!isFutures" v-for="bar in displayBars" :key="bar.date">
                    <td>{{ bar.date }}</td>
                    <td>{{ price(bar.open) }}</td>
                    <td>{{ price(bar.high) }}</td>
                    <td>{{ price(bar.low) }}</td>
                    <td>{{ price(bar.close) }}</td>
                    <td>{{ yi(turnoverByDate.get(bar.date) ?? null) }}</td>
                  </tr>
                  <tr v-else v-for="bar in displayBars" :key="bar.date">
                    <td>{{ bar.date }}</td>
                    <td>{{ price(bar.open) }}</td>
                    <td>{{ price(bar.high) }}</td>
                    <td>{{ price(bar.low) }}</td>
                    <td>{{ price(bar.close) }}</td>
                    <td>
                      {{ futuresByDate.get(bar.date)?.settlement ?? "—" }}
                    </td>
                    <td>
                      {{ num(futuresByDate.get(bar.date)?.open_interest ?? null) }}
                    </td>
                  </tr>
                </tbody>
              </table>
              <p v-if="isFutures && futuresDetail?.mapping.length" class="chart-note">
                {{ futuresDetail.contract?.contract_kind === 'listed' ? '引用这份合约的连续合约' : '主力映射' }}
                {{ futuresDetail.mapping[0]?.underlying_code }}
                <template v-if="futuresDetail.contract?.contract_kind !== 'listed'">：{{ futuresDetail.mapping[0]?.roll_reason }}</template>
                <template v-else>（记录日 {{ futuresDetail.mapping[0]?.trade_date }}）</template>
              </p>
              <p class="chart-note">
                最近 {{ displayBars.length }} 条；数据来自本地已存行情，抓取时点见行情页。
              </p>
            </div>
          </template>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
@media(max-width:560px) {
  .drawer-backdrop { padding:0 }
  .drawer { width:100vw;max-height:100vh;height:100vh;border-radius:0 }
  .drawer-quote { display:flex;align-items:baseline;gap:12px;flex-wrap:wrap;padding:10px 18px 0 }
  .quote-price { font-size:22px;font-weight:600 }
  .quote-change.up { color:var(--hs-status-danger) }
  .quote-change.down { color:var(--hs-status-ok) }
  .quote-ohlc,.quote-meta { font-size:12px;color:var(--hs-text-muted) }
  .quote-ohlc,.quote-meta { font-size:12px;color:var(--hs-text-muted) }
  .drawer-toolbar { overflow-x:auto }
}
.drawer-table :is(td,th):not(:first-child) { text-align:right;font-variant-numeric:tabular-nums }
.drawer-backdrop { position:fixed;inset:0;background:#2821186b;display:flex;align-items:center;justify-content:center;padding:24px;z-index:60 }
.drawer { width:min(1120px,92vw);max-height:88vh;background:var(--hs-bg-surface);border:1px solid var(--hs-border-subtle);border-radius:14px;box-shadow:0 18px 50px #3c302038;display:flex;flex-direction:column;overflow:hidden }
.drawer-head { display:flex;align-items:center;justify-content:space-between;gap:12px;padding:14px 18px;border-bottom:1px solid var(--hs-bg-inset) }
.drawer-title { display:flex;align-items:center;gap:8px;flex-wrap:wrap;min-width:0 }
.drawer-title h2 { margin:0;font-size:17px }
.drawer-actions { display:flex; align-items:center; gap:8px; flex-shrink:0 }
.drawer-quote { display:flex;align-items:baseline;gap:12px;flex-wrap:wrap;padding:10px 18px 0 }
.quote-price { font-size:22px;font-weight:600 }
.quote-change.up { color:var(--hs-status-danger) }
.quote-change.down { color:var(--hs-status-ok) }
.quote-ohlc,.quote-meta { font-size:12px;color:var(--hs-text-muted) }
.quote-ohlc,.quote-meta { font-size:12px;color:var(--hs-text-muted) }
.drawer-toolbar { display:flex;align-items:center;gap:12px;flex-wrap:wrap;padding:10px 18px;border-bottom:1px solid var(--hs-bg-inset) }
.segmented,.tabs-inline,.ma-toggles { display:inline-flex;gap:4px;background:var(--hs-bg-surface-hover);padding:3px;border-radius:10px }
.segmented,.tabs-inline,.ma-toggles { display:inline-flex;gap:4px;background:var(--hs-bg-surface-hover);padding:3px;border-radius:10px }
.segmented,.tabs-inline,.ma-toggles { display:inline-flex;gap:4px;background:var(--hs-bg-surface-hover);padding:3px;border-radius:10px }
.seg,.chip-toggle { border:none;background:transparent;padding:5px 12px;border-radius:8px;font-size:13px;color:var(--hs-text-secondary);cursor:pointer }
.seg,.chip-toggle { border:none;background:transparent;padding:5px 12px;border-radius:8px;font-size:13px;color:var(--hs-text-secondary);cursor:pointer }
.seg.active,.chip-toggle.active { background:var(--hs-bg-surface);color:var(--hs-text-primary);box-shadow:0 1px 3px #604e3729 }
.seg.active,.chip-toggle.active { background:var(--hs-bg-surface);color:var(--hs-text-primary);box-shadow:0 1px 3px #604e3729 }
.drawer-body { padding:12px 18px 18px;overflow:auto }
.chart-note { margin:8px 0 0;font-size:12px;color:var(--hs-text-muted) }
.drawer-table .table { margin-top:4px }
</style>
